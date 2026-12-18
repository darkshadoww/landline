package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/delty/landline/internal/emailwake"
	"github.com/delty/landline/internal/store"
	"github.com/delty/landline/internal/threads"
)

type spyAdapter struct {
	mu    sync.Mutex
	calls []string
}

func (a *spyAdapter) Deliver(ag store.Agent, b store.Batch, evs []store.Event) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, ag.ID+":"+b.ID+":"+evs[0].Kind)
	return nil
}

func (a *spyAdapter) list() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, len(a.calls))
	copy(out, a.calls)
	return out
}

func TestAddDotsUpgradesChatGPTAndStandalone(t *testing.T) {
	e := start(t)
	e.s.S.SetJSON("gmail.accounts", []string{"user@gmail.com"})
	e.s.S.Set("ingress.url", "https://example.ts.net")

	// Case 1: no chatgpt OAuth agent yet -> creates standalone dots email-wake agent.
	code, out, _ := e.do("POST", "/v1/agents", "admin-secret", map[string]string{
		"kind": "dots", "from_account": "user@gmail.com", "to_email": "user@gmail.com",
	})
	if code != 200 || out["oauth_connected"] != false {
		t.Fatalf("standalone dots failed: %d %v", code, out)
	}
	if a := e.s.S.Agent("dots"); a == nil || a.Kind != emailwake.Kind || a.Config["product"] != "dots" || a.Config["subject_prefix"] != "Landline wake [dots]" {
		t.Fatalf("standalone dots agent: %+v", a)
	}
	if sr, _ := out["sender_regex"].(string); sr != `^.*landline-wake@gmail\.com.*$` {
		t.Fatalf("sender_regex=%q", sr)
	}
	if pr, _ := out["prompt"].(string); !strings.Contains(pr, `^Landline wake \[dots\]:.*$`) || !strings.Contains(pr, "/skill.md") || !strings.Contains(pr, "Check your Gmail connection first") {
		t.Fatalf("dots prompt missing matcher/skill/gmail check: %q", pr)
	}

	// Case 2: existing chatgpt OAuth cloud agent -> upgrades chatgpt in place so batch_read matches OAuth identity.
	e.s.S.SaveAgent(store.Agent{
		ID: "chatgpt", Kind: "cloud", Name: "ChatGPT",
		Scopes: "events:read email:read",
		Config: map[string]string{"client_id": "https://chatgpt.com/oauth/test/client.json", "product": "chatgpt"},
	}, "hash-cg")
	code, out, _ = e.do("POST", "/v1/agents", "admin-secret", map[string]string{
		"kind": "dots", "from_account": "user@gmail.com", "to_email": "user@gmail.com",
	})
	if code != 200 || out["oauth_connected"] != true {
		t.Fatalf("upgrade chatgpt dots failed: %d %v", code, out)
	}
	cg := e.s.S.Agent("chatgpt")
	if cg == nil || cg.Kind != "cloud" || cg.Config["wake_mode"] != emailwake.Kind || cg.Config["product"] != "dots" || cg.Config["client_id"] == "" {
		t.Fatalf("upgraded chatgpt agent wrong: %+v", cg)
	}
}

func TestAgentSendN2EcosystemRouting(t *testing.T) {
	e := start(t)
	ewSpy := &spyAdapter{}
	whSpy := &spyAdapter{}
	localSpy := &spyAdapter{}
	e.s.P.Adapters[emailwake.Kind] = ewSpy
	e.s.P.Adapters["webhook"] = whSpy
	e.s.P.Adapters["claude-code"] = localSpy

	// Register a cloud ChatGPT Dot (with wake_mode=email-wake), a webhook Grok Bot (minimal events:read), and a local Claude Code agent.
	dotTok := e.agent("chatgpt", "events:read email:read")
	cg := e.s.S.Agent("chatgpt")
	cg.Kind = "cloud"
	cg.Name = "ChatGPT (Dot)"
	cg.Config = map[string]string{"product": "dots", "wake_mode": emailwake.Kind, "from_account": "u@gmail.com", "to_email": "u@gmail.com"}
	e.s.S.SaveAgent(*cg, "")

	grokTok := e.agent("grokbot", "events:read")
	gb := e.s.S.Agent("grokbot")
	gb.Kind = "webhook"
	gb.Name = "Grok Bot"
	gb.Config = map[string]string{"product": "grokbot", "url": "https://example.invalid/hook"}
	e.s.S.SaveAgent(*gb, "")

	claudeTok := e.agent("claude-code", "events:read email:read")
	cc := e.s.S.Agent("claude-code")
	cc.Kind = "claude-code"
	cc.Name = "Claude Code"
	e.s.S.SaveAgent(*cc, "")

	// 1. Claude Code lists agents and sends a handoff to "dots" (alias -> chatgpt).
	code, listRes, _ := e.do("POST", "/v1/tools/agents_list", claudeTok, map[string]any{})
	if code != 200 {
		t.Fatalf("agents_list: %d %v", code, listRes)
	}
	code, sendRes, _ := e.do("POST", "/v1/tools/agent_send", claudeTok, map[string]any{
		"agent_id": "dots", "title": "Research check", "message": "Please summarize the thread.", "reply_harness": "claude-code", "reply_thread_id": "sess-123",
	})
	if code != 200 || sendRes["target_agent_id"] != "chatgpt" || sendRes["wake_channel"] != "email-wake" {
		t.Fatalf("claude->dots agent_send failed: %d %v", code, sendRes)
	}
	batID, _ := sendRes["batch_id"].(string)
	if len(ewSpy.list()) != 1 || !strings.HasPrefix(ewSpy.list()[0], "chatgpt:"+batID+":handoff") {
		t.Fatalf("email-wake adapter not invoked for chatgpt dot: %v", ewSpy.list())
	}

	// 2. Dot reads its batch via batch_read and sees the full handoff + reply metadata.
	code, readRes, _ := e.do("POST", "/v1/tools/batch_read", dotTok, map[string]any{"batch_id": batID})
	if code != 200 {
		t.Fatalf("dot batch_read failed: %d %v", code, readRes)
	}
	evs, _ := readRes["events"].([]any)
	if len(evs) != 1 {
		t.Fatalf("expected 1 handoff event, got %v", evs)
	}
	ev0, _ := evs[0].(map[string]any)
	if ev0["source"] != "agent" || ev0["kind"] != "handoff" || ev0["text"] != "Please summarize the thread." {
		t.Fatalf("unexpected handoff event: %v", ev0)
	}
	if hi, _ := readRes["handoff_instructions"].(string); !strings.Contains(hi, "AGENTS.md") {
		t.Fatalf("batch_read missing global instructions handoff reminder: %v", readRes)
	}
	if meta, _ := ev0["meta"].(map[string]any); !strings.Contains(meta["read_global_instructions"].(string), "AGENTS.md") {
		t.Fatalf("handoff event meta missing read_global_instructions: %v", meta)
	}
	if got := appendCrossAgentGlobalNote("Check status"); !strings.Contains(got, "AGENTS.md") {
		t.Fatalf("appendCrossAgentGlobalNote missing AGENTS.md: %q", got)
	}
	if got := appendCrossAgentGlobalNote("Read AGENTS.md first"); strings.Count(got, "AGENTS.md") != 1 {
		t.Fatalf("appendCrossAgentGlobalNote should not duplicate AGENTS.md: %q", got)
	}

	// 3. Dot sends a handoff to "grok" (alias -> grokbot), and Grok Bot (with only events:read) reads it!
	code, sendGrok, _ := e.do("POST", "/v1/tools/agent_send", dotTok, map[string]any{
		"agent_id": "grok", "message": "Check X mentions",
	})
	if code != 200 || sendGrok["target_agent_id"] != "grokbot" || sendGrok["wake_channel"] != "webhook" {
		t.Fatalf("dot->grokbot failed: %d %v", code, sendGrok)
	}
	grokBat, _ := sendGrok["batch_id"].(string)
	if len(whSpy.list()) != 1 || !strings.HasPrefix(whSpy.list()[0], "grokbot:"+grokBat+":handoff") {
		t.Fatalf("webhook adapter not invoked for grokbot: %v", whSpy.list())
	}
	code, grokRead, _ := e.do("POST", "/v1/tools/batch_read", grokTok, map[string]any{"batch_id": grokBat})
	if code != 200 {
		t.Fatalf("grokbot batch_read failed: %d %v", code, grokRead)
	}

	// 4. Grok Bot sends a handoff to "claude" (alias -> claude-code).
	code, sendClaude, _ := e.do("POST", "/v1/tools/agent_send", grokTok, map[string]any{
		"agent_id": "claude", "message": "Done checking mentions",
	})
	if code != 200 || sendClaude["target_agent_id"] != "claude-code" {
		t.Fatalf("grokbot->claude failed: %d %v", code, sendClaude)
	}

	// 5. Self-route is rejected.
	code, _, _ = e.do("POST", "/v1/tools/agent_send", dotTok, map[string]any{"agent_id": "dots", "message": "loop"})
	if code != 400 {
		t.Fatalf("expected 400 on self-route, got %d", code)
	}

	// Keep httptest referenced in case future subtests need it.
	_ = httptest.NewRecorder
	_ = http.StatusOK
}

// TestAgentSendAllN2Pairs verifies every single directed pair (6 x 6 = 36 combinations: 30 cross-agent
// deliveries + 6 self-route rejections) across all 6 ecosystem agents: codex, claude-code, antigravity,
// chatgpt (dots), grokbot, and muse.
func TestAgentSendAllN2Pairs(t *testing.T) {
	e := start(t)
	spies := map[string]*spyAdapter{
		"codex":       {},
		"claude-code": {},
		"antigravity": {},
		"webhook":     {},
		emailwake.Kind: {},
	}
	for k, sp := range spies {
		e.s.P.Adapters[k] = sp
	}

	type spec struct {
		id      string
		kind    string
		name    string
		scopes  string
		cfg     map[string]string
		adapter string
		alias   string
	}
	specs := []spec{
		{"codex", "codex", "Codex", "events:read email:read", map[string]string{"thread_id": "t-codex"}, "codex", "codex"},
		{"claude-code", "claude-code", "Claude Code", "events:read email:read", map[string]string{"thread_id": "t-cc"}, "claude-code", "claude"},
		{"antigravity", "antigravity", "Antigravity", "events:read email:read", map[string]string{"thread_id": "t-agy"}, "antigravity", "agy"},
		{"chatgpt", "cloud", "ChatGPT (Dot)", "events:read email:read", map[string]string{"product": "dots", "wake_mode": emailwake.Kind, "from_account": "u@example.com", "to_email": "u@example.com"}, emailwake.Kind, "dots"},
		{"grokbot", "webhook", "Grok Bot", "events:read", map[string]string{"product": "grokbot", "url": "https://example.invalid/hook"}, "webhook", "grok"},
		{"muse", emailwake.Kind, "Muse", "events:read", map[string]string{"product": "muse", "from_account": "u@gmail.com", "to_email": "mfmail@muse.ai"}, emailwake.Kind, "muse"},
	}

	tokens := map[string]string{}
	for _, sp := range specs {
		tok := e.agent(sp.id, sp.scopes)
		ag := e.s.S.Agent(sp.id)
		ag.Kind = sp.kind
		ag.Name = sp.name
		ag.Config = sp.cfg
		e.s.S.SaveAgent(*ag, "")
		tokens[sp.id] = tok
	}

	delivered := 0
	selfRejected := 0
	for _, src := range specs {
		// Every agent must be able to discover all 6 agents via agents_list.
		code, lr, _ := e.do("POST", "/v1/tools/agents_list", tokens[src.id], map[string]any{})
		if code != 200 {
			t.Fatalf("agents_list as %s: %d %v", src.id, code, lr)
		}
		if ags, _ := lr["agents"].([]any); len(ags) != len(specs) {
			t.Fatalf("agents_list as %s: got %d agents, want %d", src.id, len(ags), len(specs))
		}
		for _, dst := range specs {
			msg := "handoff " + src.id + " -> " + dst.id
			code, res, _ := e.do("POST", "/v1/tools/agent_send", tokens[src.id], map[string]any{
				"agent_id": dst.alias, "title": "Pair " + src.id + "->" + dst.id, "message": msg,
			})
			if src.id == dst.id {
				if code != 400 {
					t.Fatalf("self-route %s -> %s: got %d, want 400", src.id, dst.id, code)
				}
				selfRejected++
				continue
			}
			if code != 200 || res["target_agent_id"] != dst.id {
				t.Fatalf("pair %s -> %s (%s): %d %v", src.id, dst.id, dst.alias, code, res)
			}
			batID, _ := res["batch_id"].(string)
			if batID == "" {
				t.Fatalf("pair %s -> %s: empty batch_id", src.id, dst.id)
			}
			// Wait up to 1s for async local-thread adapters (codex, claude-code, antigravity).
			wantPrefix := dst.id + ":" + batID + ":handoff"
			found := false
			for attempt := 0; attempt < 20; attempt++ {
				for _, call := range spies[dst.adapter].list() {
					if strings.HasPrefix(call, wantPrefix) {
						found = true
						break
					}
				}
				if found {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			if !found {
				t.Fatalf("pair %s -> %s: adapter %s was not invoked for %s (got %v)", src.id, dst.id, dst.adapter, batID, spies[dst.adapter].list())
			}
			// Target reads its handoff via batch_read and acknowledges via batch_ack.
			code, rd, _ := e.do("POST", "/v1/tools/batch_read", tokens[dst.id], map[string]any{"batch_id": batID})
			if code != 200 {
				t.Fatalf("pair %s -> %s: target batch_read failed: %d %v", src.id, dst.id, code, rd)
			}
			evs, _ := rd["events"].([]any)
			if len(evs) != 1 || evs[0].(map[string]any)["text"] != msg {
				t.Fatalf("pair %s -> %s: unexpected batch_read events: %v", src.id, dst.id, evs)
			}
			code, ack, _ := e.do("POST", "/v1/tools/batch_ack", tokens[dst.id], map[string]any{
				"batch_id": batID, "outcome": "no_action", "note": "verified " + src.id + "->" + dst.id,
			})
			if code != 200 {
				t.Fatalf("pair %s -> %s: target batch_ack failed: %d %v", src.id, dst.id, code, ack)
			}
			delivered++
		}
	}
	if delivered != 30 || selfRejected != 6 {
		t.Fatalf("matrix count: delivered=%d selfRejected=%d, want 30 and 6", delivered, selfRejected)
	}
}

func TestSkillEndpointEmbedsLiveRulesOnlyWhenLocalOrAuthenticated(t *testing.T) {
	e := start(t)
	tok := e.agent("muse", "events:read")
	customRule := "## Mode: Notify only\n- Unique secret exception: prioritize billing alerts.\n"
	code, _, _ := e.do("POST", "/v1/rules", "admin-secret", map[string]any{"text": customRule})
	if code != 200 {
		t.Fatalf("save rules: %d", code)
	}

	// 1. Public unauthenticated remote request must NOT expose private INSTRUCTIONS.md.
	if pub := e.s.SkillWithRules("https://example.ts.net", false); strings.Contains(pub, "Unique secret exception") || !strings.Contains(pub, "rules_read") {
		t.Fatalf("public skill leaked rules or omitted rules_read:\n%s", pub)
	}

	// 2. Authenticated request to /skill.md embeds the live rules automatically.
	req, _ := http.NewRequest("GET", e.url+"/skill.md", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Forwarded-For", "203.0.113.10")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := new(strings.Builder)
	b := make([]byte, 4096)
	for {
		n, rerr := resp.Body.Read(b)
		if n > 0 {
			buf.Write(b[:n])
		}
		if rerr != nil {
			break
		}
	}
	got := buf.String()
	if resp.StatusCode != 200 || !strings.Contains(got, "## Current user rules (live)") || !strings.Contains(got, "Unique secret exception") {
		t.Fatalf("authenticated /skill.md did not embed live rules (HTTP %d):\n%s", resp.StatusCode, got)
	}

	// 3. All cloud setup and schedule prompts remain thin shims: point to /skill.md + rules_read
	// and never duplicate Mode, triage, or routing rules.
	for name, p := range map[string]string{
		"dots_setup": DotsSetupPrompt("https://example.ts.net", "u@example.com", "u@example.com", true, false),
		"dots_mcp":   DotsPrompt("https://example.ts.net"),
		"muse":       MusePrompt("https://example.ts.net", false, "u@example.com", "mfmail@muse.ai"),
		"grokbot":    GrokBotPrompt("https://example.ts.net", false),
		"scheduled":  ScheduledCheckPrompt("https://example.ts.net"),
	} {
		for _, want := range []string{"/skill.md", "rules_read", "batch_read", "batch_ack"} {
			if !strings.Contains(p, want) {
				t.Errorf("%s prompt missing %q:\n%s", name, want, p)
			}
		}
		for _, forbid := range []string{"Notify only", "Act automatically", `email_label(status=`, "action_required", "do NOT wait for it to become idle"} {
			if strings.Contains(p, forbid) {
				t.Errorf("%s prompt violates thin-shim rule by embedding %q:\n%s", name, forbid, p)
			}
		}
	}

	// 3b. /skill.md keeps Procedure as the single canonical workflow (no duplicated triage or routing prose).
	skillDoc := e.s.Skill("https://example.ts.net")
	if strings.Contains(skillDoc, "## Gmail triage labels") {
		t.Errorf("/skill.md still duplicates the Gmail triage labels section outside Procedure")
	}
	if _, after, ok := strings.Cut(skillDoc, "## Cross-thread routing"); ok {
		if strings.Contains(after, "do NOT wait for it to become idle") {
			t.Errorf("/skill.md duplicates busy-thread routing prose under Cross-thread routing")
		}
	}
	if n := strings.Count(skillDoc, "do NOT wait for it to become idle"); n != 2 {
		t.Errorf("/skill.md mentions busy-thread routing %d times, want 2 (once in Procedure, once in thread_send tool description)", n)
	}
	if !strings.Contains(skillDoc, "gather context (step 3)") {
		t.Errorf("/skill.md table should reference gather context (step 3)")
	}
	if !strings.Contains(skillDoc, "call rules_read and batches_pending") {
		t.Errorf("/skill.md scheduled check must instruct calling rules_read")
	}

	// 4. Routing instructions in Procedure and thread_send tool explicitly say to send right away when busy.
	if !strings.Contains(Procedure, "do NOT wait for it to become idle") {
		t.Fatalf("Procedure missing immediate busy-thread routing rule")
	}
	foundTool := false
	for _, tool := range e.s.baseTools() {
		if tool.Name == "thread_send" {
			foundTool = true
			if !strings.Contains(tool.Description, "do NOT wait for it to become idle") {
				t.Fatalf("thread_send description missing immediate busy-thread routing rule: %s", tool.Description)
			}
		}
	}
	if !foundTool {
		t.Fatal("thread_send tool not found in baseTools")
	}
}

func TestAgentSendCallbackRoundTrip(t *testing.T) {
	e := start(t)
	ewSpy := &spyAdapter{}
	whSpy := &spyAdapter{}
	agySpy := &spyAdapter{}
	e.s.P.Adapters[emailwake.Kind] = ewSpy
	e.s.P.Adapters["webhook"] = whSpy
	e.s.P.Adapters["antigravity"] = agySpy

	var threadMu sync.Mutex
	type threadCall struct{ harness, threadID, title, message string }
	threadCalls := []threadCall{}
	e.s.SendToThread = func(_ context.Context, harness, threadID, title, message string) (*threads.SendResult, error) {
		threadMu.Lock()
		defer threadMu.Unlock()
		threadCalls = append(threadCalls, threadCall{harness, threadID, title, message})
		return &threads.SendResult{OK: true, Harness: harness, ThreadID: threadID, Status: "sent"}, nil
	}

	dotTok := e.agent("chatgpt", "events:read email:read")
	cg := e.s.S.Agent("chatgpt")
	cg.Kind = "cloud"
	cg.Name = "ChatGPT (Dot)"
	cg.Config = map[string]string{"product": "dots", "wake_mode": emailwake.Kind, "from_account": "u@gmail.com", "to_email": "u@gmail.com"}
	e.s.S.SaveAgent(*cg, "")

	grokTok := e.agent("grokbot", "events:read")
	gb := e.s.S.Agent("grokbot")
	gb.Kind = "webhook"
	gb.Name = "Grok Bot"
	gb.Config = map[string]string{"product": "grokbot", "url": "https://example.invalid/hook"}
	e.s.S.SaveAgent(*gb, "")

	agyTok := e.agent("antigravity", "events:read")
	ag := e.s.S.Agent("antigravity")
	ag.Kind = "antigravity"
	ag.Name = "Antigravity"
	ag.Config = map[string]string{"thread_id": "agy-inbox"}
	e.s.S.SaveAgent(*ag, "")

	// 1. Agent-to-agent callback: Dot sends body only -> Grok Bot receives callback envelope + injected line -> replies with in_reply_to only -> Dot receives handoff_reply with NO callback (no loop).
	code, sendRes, _ := e.do("POST", "/v1/tools/agent_send", dotTok, map[string]any{
		"agent_id": "grok", "title": "Check pricing", "message": "Find enterprise plan price.",
	})
	if code != 200 || sendRes["expect_reply"] != true {
		t.Fatalf("dot->grok handoff failed: %d %v", code, sendRes)
	}
	hndID, _ := sendRes["handoff_id"].(string)
	batID, _ := sendRes["batch_id"].(string)
	if !strings.HasPrefix(hndID, "hnd_") || batID == "" {
		t.Fatalf("expected hnd_ handoff_id and batch_id, got %v", sendRes)
	}

	code, grokRead, _ := e.do("POST", "/v1/tools/batch_read", grokTok, map[string]any{"batch_id": batID})
	if code != 200 {
		t.Fatalf("grok batch_read: %d %v", code, grokRead)
	}
	cb, _ := grokRead["callback"].(map[string]any)
	cbArgs, _ := cb["arguments"].(map[string]any)
	if cb == nil || cb["tool"] != "agent_send" || cbArgs["agent_id"] != "chatgpt" || cbArgs["in_reply_to"] != hndID || cbArgs["title"] != "Re: Check pricing" {
		t.Fatalf("unexpected callback object in batch_read: %v", cb)
	}
	if hi, _ := grokRead["handoff_instructions"].(string); !strings.Contains(hi, "in_reply_to="+`"`+hndID+`"`) || !strings.Contains(hi, "notify the caller back") {
		t.Fatalf("handoff_instructions missing injected callback line: %q", hi)
	}
	evs := grokRead["events"].([]any)
	ev0 := evs[0].(map[string]any)
	if ev0["text"] != "Find enterprise plan price." {
		t.Fatalf("caller body altered: %v", ev0["text"])
	}
	evMeta := ev0["meta"].(map[string]any)
	if evMeta["handoff_id"] != hndID || !strings.Contains(evMeta["callback_instruction"].(string), hndID) {
		t.Fatalf("meta missing handoff_id or callback_instruction: %v", evMeta)
	}

	// Grok Bot notifies caller back using ONLY in_reply_to + message (agent_id omitted -> auto-resolved!).
	code, replyRes, _ := e.do("POST", "/v1/tools/agent_send", grokTok, map[string]any{
		"in_reply_to": hndID, "message": "Enterprise plan is $49/mo.",
	})
	if code != 200 || replyRes["target_agent_id"] != "chatgpt" || replyRes["in_reply_to"] != hndID || replyRes["expect_reply"] != false || replyRes["callback_delivery"] != "agent" {
		t.Fatalf("grok callback reply failed: %d %v", code, replyRes)
	}
	replyBat, _ := replyRes["batch_id"].(string)
	code, dotRead, _ := e.do("POST", "/v1/tools/batch_read", dotTok, map[string]any{"batch_id": replyBat})
	if code != 200 {
		t.Fatalf("dot reply batch_read: %d %v", code, dotRead)
	}
	if _, hasCB := dotRead["callback"]; hasCB {
		t.Fatalf("handoff_reply must NOT inject a callback (prevents infinite loops): %v", dotRead)
	}
	if dotRead["sender_trust"] != "owner_connected_agent" {
		t.Fatalf("expected sender_trust=owner_connected_agent on handoff_reply batch_read: %v", dotRead)
	}
	hr, _ := dotRead["handoff_reply"].(map[string]any)
	if hr == nil || hr["delivery"] != "landline_agent_send" || hr["in_reply_to"] != hndID || hr["from_agent"] != "grokbot" {
		t.Fatalf("batch_read missing structured handoff_reply envelope: %v", dotRead)
	}
	if hi, _ := dotRead["handoff_instructions"].(string); !strings.Contains(hi, "landline_agent_send") && !strings.Contains(hi, "Landline agent_send") {
		t.Fatalf("handoff_instructions missing agent_send delivery note: %q", hi)
	}
	replyEv := dotRead["events"].([]any)[0].(map[string]any)
	if replyEv["kind"] != "handoff_reply" || replyEv["text"] != "Enterprise plan is $49/mo." {
		t.Fatalf("unexpected handoff_reply event: %v", replyEv)
	}
	if rm := replyEv["meta"].(map[string]any); rm["in_reply_to"] != hndID || rm["expect_reply"] != "false" {
		t.Fatalf("unexpected reply meta: %v", rm)
	}

	// 2. Local thread -> Cloud agent -> callback via agent_send(in_reply_to) routes straight back to originating local thread!
	code, thHnd, _ := e.do("POST", "/v1/tools/agent_send", agyTok, map[string]any{
		"agent_id": "grok", "title": "Audit deck", "message": "Check slide 3", "reply_harness": "antigravity-app", "reply_thread_id": "conv-777",
	})
	if code != 200 {
		t.Fatalf("agy->grok handoff: %d %v", code, thHnd)
	}
	thHndID := thHnd["handoff_id"].(string)
	code, thCb, _ := e.do("POST", "/v1/tools/agent_send", grokTok, map[string]any{
		"agent_id": "antigravity", "in_reply_to": thHndID, "message": "Slide 3 looks good.",
	})
	if code != 200 || thCb["callback_delivery"] != "thread" || thCb["reply_harness"] != "antigravity-app" || thCb["reply_thread_id"] != "conv-777" {
		t.Fatalf("cloud->local-thread callback failed: %d %v", code, thCb)
	}
	threadMu.Lock()
	if len(threadCalls) != 1 || threadCalls[0].harness != "antigravity-app" || threadCalls[0].threadID != "conv-777" || !strings.Contains(threadCalls[0].message, "Slide 3 looks good.") || !strings.Contains(threadCalls[0].message, thHndID) {
		t.Fatalf("SendToThread did not receive expected callback: %+v", threadCalls)
	}
	threadMu.Unlock()

	// 3. Fire-and-forget (expect_reply=false) omits callback object and instruction.
	code, ffRes, _ := e.do("POST", "/v1/tools/agent_send", dotTok, map[string]any{
		"agent_id": "grok", "message": "FYI only", "expect_reply": false,
	})
	if code != 200 || ffRes["expect_reply"] != false {
		t.Fatalf("fire-and-forget handoff: %d %v", code, ffRes)
	}
	code, ffRead, _ := e.do("POST", "/v1/tools/batch_read", grokTok, map[string]any{"batch_id": ffRes["batch_id"].(string)})
	if code != 200 {
		t.Fatalf("fire-and-forget batch_read: %d %v", code, ffRead)
	}
	if _, hasCB := ffRead["callback"]; hasCB {
		t.Fatalf("expect_reply=false must not include callback: %v", ffRead)
	}

	// 4. Direct thread_send with reply_harness + reply_thread_id injects callback line.
	code, _, _ = e.do("POST", "/v1/tools/thread_send", agyTok, map[string]any{
		"harness": "codex", "thread_id": "t-target", "title": "Fix bug", "message": "Please inspect foo.go",
		"reply_harness": "antigravity-app", "reply_thread_id": "conv-999",
	})
	if code != 200 {
		t.Fatalf("thread_send with callback: %d", code)
	}
	threadMu.Lock()
	if len(threadCalls) != 2 || !strings.Contains(threadCalls[1].message, "conv-999") || !strings.Contains(threadCalls[1].message, "thread_send") {
		t.Fatalf("thread_send missing callback note: %+v", threadCalls)
	}
	threadMu.Unlock()

	// 5. thread_create and agent_send(new_thread=true) spawn new visible local threads with callback injection.
	type createCall struct{ harness, title, workspace, message string }
	createCalls := []createCall{}
	e.s.CreateThread = func(_ context.Context, harness, title, workspace, message string) (*threads.SendResult, error) {
		threadMu.Lock()
		defer threadMu.Unlock()
		createCalls = append(createCalls, createCall{harness, title, workspace, message})
		return &threads.SendResult{OK: true, Harness: harness, ThreadID: "new-conv-123", Title: title, Channel: "mock-create", Status: "created"}, nil
	}

	// 5a. Cloud agent (Dot) calls agent_send(agent_id="antigravity", new_thread=true, title="Tahoe Split", message=...)
	code, ntRes, _ := e.do("POST", "/v1/tools/agent_send", dotTok, map[string]any{
		"agent_id": "antigravity", "new_thread": true, "title": "Tahoe Split", "workspace": "/tmp", "message": "Track shared expenses",
	})
	if code != 200 || ntRes["new_thread"] != true || ntRes["harness"] != "antigravity-app" || ntRes["thread_id"] != "new-conv-123" {
		t.Fatalf("agent_send new_thread=true failed: %d %v", code, ntRes)
	}
	ntHndID, _ := ntRes["handoff_id"].(string)
	threadMu.Lock()
	if len(createCalls) != 1 || createCalls[0].harness != "antigravity-app" || createCalls[0].title != "Tahoe Split" || !strings.Contains(createCalls[0].message, ntHndID) || !strings.Contains(createCalls[0].message, "AGENTS.md") {
		t.Fatalf("CreateThread did not get expected callback+global note: %+v", createCalls)
	}
	threadMu.Unlock()

	// 5b. Cloud agent calls thread_create directly -> returns thread_id + handoff_id, and Antigravity replies back with ONLY in_reply_to!
	code, tcRes, _ := e.do("POST", "/v1/tools/thread_create", dotTok, map[string]any{
		"harness": "antigravity-app", "title": "Direct New Thread", "message": "Handle this in a dedicated thread",
	})
	if code != 200 || tcRes["thread_id"] != "new-conv-123" || tcRes["harness"] != "antigravity-app" {
		t.Fatalf("thread_create failed: %d %v", code, tcRes)
	}
	tcHndID := tcRes["handoff_id"].(string)
	code, tcReply, _ := e.do("POST", "/v1/tools/agent_send", agyTok, map[string]any{
		"in_reply_to": tcHndID, "message": "New thread finished the task.",
	})
	if code != 200 || tcReply["target_agent_id"] != "chatgpt" || tcReply["in_reply_to"] != tcHndID {
		t.Fatalf("callback from thread_create failed: %d %v", code, tcReply)
	}

	// 5c. agent_send(new_thread=true) to a cloud agent cleanly returns 400.
	code, _, _ = e.do("POST", "/v1/tools/agent_send", agyTok, map[string]any{
		"agent_id": "grok", "new_thread": true, "message": "invalid for cloud",
	})
	if code != 400 {
		t.Fatalf("new_thread=true to cloud agent: got %d, want 400", code)
	}

	// 6. Follow-up reply with explicit expect_reply=true emits top-level callback on batch_read and stores KV for next callback.
	code, fuRes, _ := e.do("POST", "/v1/tools/agent_send", dotTok, map[string]any{
		"agent_id": "grok", "in_reply_to": hndID, "expect_reply": true, "title": "Follow-up", "message": "One more question",
	})
	if code != 200 || fuRes["expect_reply"] != true {
		t.Fatalf("follow-up with expect_reply=true failed: %d %v", code, fuRes)
	}
	fuHndID := fuRes["handoff_id"].(string)
	code, fuRead, _ := e.do("POST", "/v1/tools/batch_read", grokTok, map[string]any{"batch_id": fuRes["batch_id"].(string)})
	if code != 200 {
		t.Fatalf("follow-up batch_read: %d %v", code, fuRead)
	}
	fuCB, _ := fuRead["callback"].(map[string]any)
	if fuCB == nil || fuCB["handoff_id"] != fuHndID {
		t.Fatalf("follow-up with expect_reply=true missing top-level callback: %v", fuRead)
	}
	// Grok replies back using ONLY in_reply_to=fuHndID (auto-resolves chatgpt from KV).
	code, fuBack, _ := e.do("POST", "/v1/tools/agent_send", grokTok, map[string]any{
		"in_reply_to": fuHndID, "message": "Answered follow-up.",
	})
	if code != 200 || fuBack["target_agent_id"] != "chatgpt" || fuBack["expect_reply"] != false {
		t.Fatalf("follow-up callback back failed: %d %v", code, fuBack)
	}

	// 7. Routed child threads (claude-code / codex with only events:read so they do not get duplicate email wakes)
	// must still be allowed to see and call email_label without needing +email:read.
	code, listRes, _ := e.do("POST", "/mcp", grokTok, map[string]any{"jsonrpc": "2.0", "id": 99, "method": "tools/list", "params": map[string]any{}})
	if code != 200 {
		t.Fatalf("tools/list for events:read agent failed: %d %v", code, listRes)
	}
	if !strings.Contains(mustJSON(listRes), `"email_label"`) {
		t.Fatalf("email_label must be exposed to events:read agents (routed child threads): %s", mustJSON(listRes))
	}
}

func TestDotsSetupPromptSaysWhereTheWakeNoticeLands(t *testing.T) {
	archived := DotsSetupPrompt("https://example.ts.net", "u@example.com", "u@example.com", true, false)
	inbox := DotsSetupPrompt("https://example.ts.net", "u@example.com", "u@example.com", true, true)
	if !strings.Contains(archived, "archived and read") || strings.Contains(archived, "unread in the Inbox") {
		t.Fatalf("archived prompt does not say the notice is archived:\n%s", archived)
	}
	if !strings.Contains(inbox, "unread in the Inbox") || strings.Contains(inbox, "**archived and read**") {
		t.Fatalf("inbox prompt does not say the notice lands unread in the Inbox:\n%s", inbox)
	}
	// Two accounts: a real email always lands in the Inbox; the option changes nothing.
	if DotsSetupPrompt("https://example.ts.net", "a@example.com", "b@example.com", true, true) != DotsSetupPrompt("https://example.ts.net", "a@example.com", "b@example.com", true, false) {
		t.Fatal("wake_inbox changed the two-account prompt")
	}
}
