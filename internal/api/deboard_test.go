package api

// Deboarding tests. Each one runs the real handler on a real store, the real installers on real files in a
// temp folder (LANDLINE_AGENT_HOME, LANDLINE_CLAUDE_DESKTOP_CONFIG), and, for Codex, Claude Code and Gemini
// CLI, the real programs with their homes redirected to that folder. Nothing in the user's own configs,
// Keychain service or WhatsApp store is read or changed.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/delty/landline/internal/agents"
	"github.com/delty/landline/internal/gmailapi"
	"github.com/delty/landline/internal/gmailapi/gmailtest"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
	"github.com/delty/landline/internal/wa"
)

type deboardEnv struct {
	*env
	home    string // the redirected agent home
	desktop string // the Claude desktop config of this test
}

func startDeboard(t *testing.T, prepare func(*Server)) *deboardEnv {
	t.Helper()
	home := t.TempDir()
	desktop := filepath.Join(t.TempDir(), "Claude", "claude_desktop_config.json")
	t.Setenv("LANDLINE_AGENT_HOME", home)
	t.Setenv("LANDLINE_CLAUDE_DESKTOP_CONFIG", desktop)
	// The entry an installer writes starts this program. In a test that would be the test program, and the
	// health check of an agent CLI would start it. /usr/bin/true stands in for it.
	t.Setenv("LANDLINE_SELF", "/usr/bin/true")
	e := startWith(t, prepare)
	t.Setenv("LANDLINE_KEYCHAIN", fmt.Sprintf("landline-gotest-deboard-%d", os.Getpid()))
	t.Cleanup(func() { osx.DeleteAllSecrets() })
	return &deboardEnv{e, home, desktop}
}

func (e *deboardEnv) admin(method, path string, body any) (int, map[string]any) {
	code, out, _ := e.do(method, path, "admin-secret", body)
	return code, out
}

// remove deletes an agent over HTTP and returns its receipt. It checks the shape every receipt has.
func (e *deboardEnv) remove(id string) Receipt {
	e.t.Helper()
	code, out := e.admin("DELETE", "/v1/agents/"+id, nil)
	if code != 200 || out["ok"] != true {
		e.t.Fatalf("remove %s: HTTP %d %v", id, code, out)
	}
	raw, _ := json.Marshal(out["receipt"])
	for _, key := range []string{`"agent":`, `"kind":`, `"automated_steps":[`, `"manual_links":[`, `"cleanup_prompt":"`} {
		if !strings.Contains(string(raw), key) {
			e.t.Fatalf("the receipt of %s has no %s: %s", id, key, raw)
		}
	}
	noUpperKeys(e.t, "DELETE /v1/agents/"+id, out)
	var rc Receipt
	if err := json.Unmarshal(raw, &rc); err != nil {
		e.t.Fatal(err)
	}
	if rc.Agent != id || len(rc.AutomatedSteps) == 0 {
		e.t.Fatalf("receipt of %s: %s", id, raw)
	}
	for _, st := range rc.AutomatedSteps {
		if st.Step == "" || st.Detail == "" {
			e.t.Errorf("a step of %s has no name or no detail: %+v", id, st)
		}
	}
	if e.s.S.Agent(id) != nil {
		e.t.Fatalf("agent %s is still in the store", id)
	}
	return rc
}

func allStepsOK(t *testing.T, rc Receipt) {
	t.Helper()
	for _, st := range rc.AutomatedSteps {
		if !st.OK {
			t.Errorf("%s: step %q failed: %s", rc.Agent, st.Step, st.Detail)
		}
	}
}

func stepOf(steps []agents.Step, part string) *agents.Step {
	for i := range steps {
		if strings.Contains(steps[i].Step, part) {
			return &steps[i]
		}
	}
	return nil
}

// tokenKinds lists the kinds of the rows that still belong to an agent or to one of its grants.
func (e *deboardEnv) tokenKinds(agentID, clientID string, families []string) []string {
	e.t.Helper()
	kinds := []string{}
	rows, err := e.s.S.DB.Query("SELECT kind, agent_id, client_id, COALESCE(family,'') FROM oauth_tokens")
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, agent, client, family string
		rows.Scan(&kind, &agent, &client, &family)
		mine := agent == agentID || (clientID != "" && client == clientID)
		for _, f := range families {
			mine = mine || (f != "" && family == f)
		}
		if mine {
			kinds = append(kinds, kind)
		}
	}
	return kinds
}

func (e *deboardEnv) families(agentID string) []string {
	out := []string{}
	rows, err := e.s.S.DB.Query("SELECT DISTINCT COALESCE(family,'') FROM oauth_tokens WHERE agent_id=?", agentID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var f string
		rows.Scan(&f)
		out = append(out, f)
	}
	return out
}

// pair runs the device flow and returns both tokens and the agent.
func (e *deboardEnv) pair(name, ip string) (access, refresh string, a *store.Agent) {
	e.t.Helper()
	_, dev, _ := e.do("POST", "/oauth/device", "", map[string]string{"client_name": name}, "X-Forwarded-For", ip)
	dc, _ := dev["device_code"].(string)
	if dc == "" {
		e.t.Fatalf("the device flow for %s did not start: %v", name, dev)
	}
	for i := 0; i < 200; i++ {
		code, tok, _ := e.do("POST", "/oauth/token", "", map[string]string{"grant_type": "urn:ietf:params:oauth:grant-type:device_code", "device_code": dc})
		if code == 200 {
			access, refresh = tok["access_token"].(string), tok["refresh_token"].(string)
			_, who, _ := e.do("POST", "/v1/tools/whoami", access, nil)
			return access, refresh, e.s.S.Agent(fmt.Sprint(who["agent"]))
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.t.Fatalf("the device flow for %s was never approved", name)
	return
}

func TestDeboardCloudAgentRevokesEveryTokenAndGivesACleanupPrompt(t *testing.T) {
	e := startDeboard(t, nil)
	access, refresh, a := e.pair("Muse", "198.51.100.61")
	if a == nil || a.ID != "muse" || a.Kind != "cloud" {
		t.Fatalf("the Muse agent: %+v", a)
	}
	clientID := a.Config["client_id"]
	// One token of every kind: a rotated refresh token (the used one stays as a marker), a signal token, an
	// unused authorization code, the OAuth client row, and a second pairing that is approved and not yet fetched.
	code, tok, _ := e.do("POST", "/oauth/token", "", map[string]string{"grant_type": "refresh_token", "refresh_token": refresh})
	if code != 200 {
		t.Fatalf("refresh: %d %v", code, tok)
	}
	access2, refresh2 := tok["access_token"].(string), tok["refresh_token"].(string)
	_, minted, _ := e.do("POST", "/v1/signal-token", access2, nil)
	signal, _ := minted["signal_token"].(string)
	if signal == "" {
		t.Fatalf("no signal token: %v", minted)
	}
	e.s.S.PutToken("code_gotest", store.OAuthToken{Kind: "code", AgentID: "muse", ClientID: clientID, Scopes: a.Scopes, Family: "fam_gotest"}, 5*time.Minute)
	e.s.S.SaveClient(store.OAuthClient{ID: clientID, Name: "Muse"})
	families := e.families("muse")
	before := e.tokenKinds("muse", clientID, families)
	for _, want := range []string{"access", "refresh", "refresh_used", "signal", "code"} {
		if !strings.Contains(" "+strings.Join(before, " ")+" ", " "+want+" ") {
			t.Fatalf("the test did not make a %s row: %v", want, before)
		}
	}
	// A second pairing that is approved and whose tokens were not fetched yet. It is its own client, so the
	// device flow makes agent muse-2.
	_, dev, _ := e.do("POST", "/oauth/device", "", map[string]string{"client_name": "Muse"}, "X-Forwarded-For", "198.51.100.62")
	dc := dev["device_code"].(string)
	for i := 0; i < 200 && e.s.S.Agent("muse-2") == nil; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if e.s.S.Agent("muse-2") == nil {
		t.Fatal("the second pairing was never approved")
	}

	rc := e.remove("muse")
	allStepsOK(t, rc)
	if rc.Kind != "muse" || len(rc.ManualLinks) != 0 {
		t.Errorf("receipt: kind %q, links %v", rc.Kind, rc.ManualLinks)
	}
	for _, want := range []string{"~/hooks/definitions/landline.json", "~/hooks/scripts/landline.sh", "~/hooks/state/landline.json", "hook named landline", "landline-inbox", "token", "tailnet"} {
		if !strings.Contains(rc.CleanupPrompt, want) {
			t.Errorf("the Muse cleanup prompt does not name %q:\n%s", want, rc.CleanupPrompt)
		}
	}
	if strings.Contains(rc.CleanupPrompt, "ll_") || strings.Contains(rc.CleanupPrompt, access2) {
		t.Error("the cleanup prompt holds a token")
	}
	for _, name := range []string{"tokens", "pairing requests", "OAuth client", "event subscriptions", "Keychain"} {
		if stepOf(rc.AutomatedSteps, name) == nil {
			t.Errorf("the receipt has no %q step: %+v", name, rc.AutomatedSteps)
		}
	}
	if left := e.tokenKinds("muse", clientID, families); len(left) != 0 {
		t.Errorf("token rows left after the removal: %v", left)
	}
	if e.s.S.Client(clientID) != nil {
		t.Error("the OAuth client row is still there")
	}
	for name, token := range map[string]string{"first access": access, "access": access2, "signal": signal} {
		if code, _, _ := e.do("POST", "/v1/tools/whoami", token, nil); code != 401 {
			t.Errorf("the %s token still answers whoami: %d", name, code)
		}
	}
	if code, _, _ := e.do("GET", "/v1/batches/wait?timeout=1", signal, nil); code != 401 {
		t.Errorf("the signal token still works: %d", code)
	}
	for name, rt := range map[string]string{"used refresh": refresh, "refresh": refresh2} {
		if code, _, _ := e.do("POST", "/oauth/token", "", map[string]string{"grant_type": "refresh_token", "refresh_token": rt}); code == 200 {
			t.Errorf("the %s token still gives new tokens", name)
		}
	}
	// The other pairing belongs to muse-2 and still works; after muse-2 is removed its device code is dead.
	e.remove("muse-2")
	if code, out, _ := e.do("POST", "/oauth/token", "", map[string]string{"grant_type": "urn:ietf:params:oauth:grant-type:device_code", "device_code": dc}); code == 200 {
		t.Errorf("a device code of a removed agent still gives tokens: %v", out)
	}
	var n int
	e.s.S.DB.QueryRow("SELECT COUNT(*) FROM oauth_tokens WHERE kind<>'revoked'").Scan(&n)
	if n != 0 {
		t.Errorf("%d token rows are left in the store", n)
	}
}

func TestDeboardDotDropsItsSubscriptions(t *testing.T) {
	t.Setenv("LANDLINE_TEST_EVENTS_LOOPBACK", "1")
	e := startDeboard(t, nil)
	t.Cleanup(func() { eventPushes.Wait() })
	access, _, a := e.pair("Work Dot", "198.51.100.63")
	hook := newHookReceiver(t)
	subID, _ := e.subscribe(access, hook.URL+"/landline", nil)
	if len(e.s.Subscriptions(a.ID)) != 1 {
		t.Fatal("the subscription was not stored")
	}
	if _, err := osx.GetSecret("sub:" + subID); err != nil {
		t.Fatal("the signing secret of the subscription is not in the test Keychain")
	}
	rc := e.remove(a.ID)
	allStepsOK(t, rc)
	if rc.Kind != "dots" || len(rc.ManualLinks) != 0 {
		t.Errorf("receipt: kind %q, links %v", rc.Kind, rc.ManualLinks)
	}
	for _, want := range []string{"MCP connector", "webhook callback", EventBatchReady, "signing secret"} {
		if !strings.Contains(rc.CleanupPrompt, want) {
			t.Errorf("the Dots cleanup prompt does not name %q:\n%s", want, rc.CleanupPrompt)
		}
	}
	if st := stepOf(rc.AutomatedSteps, "event subscriptions"); st == nil || !strings.Contains(st.Detail, "1 subscription") {
		t.Errorf("the subscription step: %+v", st)
	}
	if len(e.s.Subscriptions(a.ID)) != 0 || strings.Contains(e.s.S.Get(subsKey), subID) {
		t.Error("the subscription is still stored")
	}
	if _, err := osx.GetSecret("sub:" + subID); err == nil {
		t.Error("the signing secret of the subscription is still in the Keychain")
	}
	if code, _, _ := e.do("POST", "/mcp", access, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "events/list"}); code != 401 {
		t.Errorf("the removed Dot can still call MCP: HTTP %d", code)
	}
}

func TestDeboardWebConnectorsGiveTheSettingsPage(t *testing.T) {
	e := startDeboard(t, nil)
	pages := map[string]string{"ChatGPT": "https://chatgpt.com/plugins", "Claude": "https://claude.ai/settings/connectors", "Gemini": "https://gemini.google.com/devmode", "Grok": "https://grok.com"}
	i := 0
	for name, page := range pages {
		i++
		access, _, a := e.pair(name, fmt.Sprintf("198.51.100.7%d", i))
		kind := strings.ToLower(name)
		if a == nil || a.ID != kind {
			t.Fatalf("%s paired as %+v", name, a)
		}
		rc := e.remove(a.ID)
		allStepsOK(t, rc)
		if rc.Kind != kind || rc.CleanupPrompt != "" || len(rc.ManualLinks) != 1 || rc.ManualLinks[0].URL != page || !strings.Contains(rc.ManualLinks[0].Label, name) {
			t.Errorf("%s receipt: kind %q, prompt %q, links %+v", name, rc.Kind, rc.CleanupPrompt, rc.ManualLinks)
		}
		if code, _, _ := e.do("POST", "/v1/tools/whoami", access, nil); code != 401 {
			t.Errorf("the %s token still works: %d", name, code)
		}
		if left := e.tokenKinds(a.ID, a.Config["client_id"], nil); len(left) != 0 {
			t.Errorf("%s token rows left: %v", name, left)
		}
	}
}

func TestDeboardGrokBotHookAgentsAndWebhooks(t *testing.T) {
	e := startDeboard(t, nil)
	code, out := e.admin("POST", "/v1/agents", map[string]string{"kind": "grokbot", "webhook_url": "https://example.com/trigger", "secret": "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"})
	token, _ := out["token"].(string)
	if code != 200 || token == "" {
		t.Fatalf("add grokbot: %d %v", code, out)
	}
	rc := e.remove("grokbot")
	allStepsOK(t, rc)
	if rc.Kind != "grokbot" || !strings.Contains(rc.CleanupPrompt, "Webhook Trigger") || !strings.Contains(rc.CleanupPrompt, "MCP server named landline") || strings.Contains(rc.CleanupPrompt, "whsec_") {
		t.Errorf("grokbot receipt: kind %q\n%s", rc.Kind, rc.CleanupPrompt)
	}
	for _, k := range []string{"agent:grokbot", "hook:grokbot"} {
		if _, err := osx.GetSecret(k); err == nil {
			t.Errorf("Keychain item %s is still there", k)
		}
	}
	if code, _, _ := e.do("POST", "/v1/tools/whoami", token, nil); code != 401 {
		t.Errorf("the Grok Bot token still works: %d", code)
	}

	// A hook agent (OpenClaw) and a Claude routine: their wake secrets and the fire state file go as well.
	for id, kind := range map[string]string{"openclaw": "hook-agent", "claude-routine": "claude-routine"} {
		tok := NewToken()
		e.s.S.SaveAgent(store.Agent{ID: id, Kind: kind, Name: id, Scopes: "events:read", Config: map[string]string{"product": id, "url": "http://127.0.0.1:9/hooks/agent"}}, store.Hash(tok))
		for _, k := range []string{"agent:", "hookagent:", "fire:"} {
			if err := osx.SetSecret(k+id, "gotest-secret-value"); err != nil {
				t.Fatal(err)
			}
		}
		os.WriteFile(fireStatePath(id), []byte("{}"), 0o600)
		rc := e.remove(id)
		allStepsOK(t, rc)
		for _, k := range []string{"agent:", "hookagent:", "fire:"} {
			if _, err := osx.GetSecret(k + id); err == nil {
				t.Errorf("Keychain item %s%s is still there", k, id)
			}
		}
		if _, err := os.Stat(fireStatePath(id)); err == nil {
			t.Errorf("the fire state file of %s is still there", id)
		}
		if code, _, _ := e.do("POST", "/v1/tools/whoami", tok, nil); code != 401 {
			t.Errorf("the %s token still works: %d", id, code)
		}
		switch id {
		case "openclaw":
			if rc.Kind != "openclaw" || !strings.Contains(rc.CleanupPrompt, "MCP server named landline") {
				t.Errorf("openclaw receipt: %+v", rc)
			}
		case "claude-routine":
			if rc.Kind != "claude-routine" || len(rc.ManualLinks) != 1 || !strings.HasPrefix(rc.ManualLinks[0].URL, "https://claude.ai/") {
				t.Errorf("claude-routine receipt: %+v", rc)
			}
		}
	}

	code, out = e.admin("POST", "/v1/agents", map[string]string{"kind": "webhook", "id": "hook-9", "url": "https://example.com/landline"})
	if code != 200 {
		t.Fatalf("add a webhook: %d %v", code, out)
	}
	rc = e.remove("hook-9")
	allStepsOK(t, rc)
	if st := stepOf(rc.AutomatedSteps, "webhook"); st == nil || !strings.Contains(st.Detail, "https://example.com/landline") || rc.CleanupPrompt != "" {
		t.Errorf("webhook receipt: %+v", rc)
	}
	if _, err := osx.GetSecret("hook:hook-9"); err == nil {
		t.Error("the signing secret of the webhook is still in the Keychain")
	}
}

// localKind is one agent program with a local MCP entry.
type localKind struct {
	id, installer string
	create        map[string]string // the body of POST /v1/agents
	config        string            // the file that holds its MCP entries, under the agent home
	skill         string            // its skill folder, under the agent home
}

var localKinds = []localKind{
	{"codex", "codex", map[string]string{"kind": "codex"}, ".codex/config.toml", ".agents/skills/landline-inbox"},
	{"claude-code", "claude-code", map[string]string{"kind": "claude-code"}, ".claude/.claude.json", ".claude/skills/landline-inbox"},
	{"gemini-cli", "gemini", map[string]string{"kind": "local", "id": "gemini-cli", "name": "Gemini CLI", "product": "gemini-cli"}, ".gemini/settings.json", ".gemini/skills/landline-inbox"},
	{"antigravity", "antigravity", map[string]string{"kind": "local", "id": "antigravity", "name": "Antigravity", "product": "antigravity"}, ".gemini/config/mcp_config.json", ".gemini/config/skills/landline-inbox"},
}

// entryInFile reads an agent program's own config file and reports whether it holds an MCP server named
// landline: the table mcp_servers.landline in Codex's TOML, the key mcpServers.landline in the JSON files.
func entryInFile(path string) bool {
	if strings.HasSuffix(path, ".toml") {
		b, _ := os.ReadFile(path)
		return strings.Contains(string(b), "mcp_servers.landline")
	}
	return agents.HasMCPEntry(path)
}

// install adds one local agent the way `landline agents add` does: the agent through the API, then the entry
// and the skill with the installer. It skips the test when the agent program is not on this Mac.
func (e *deboardEnv) install(t *testing.T, k localKind) {
	t.Helper()
	if k.installer == "antigravity" {
		os.MkdirAll(filepath.Join(e.home, ".gemini", "config"), 0o755)
	} else if agents.Kinds[k.installer].Bin() == "" {
		t.Skipf("%s is not installed on this Mac, so its own add, list and remove commands cannot run", agents.Kinds[k.installer].Label)
	}
	if code, out := e.admin("POST", "/v1/agents", k.create); code != 200 {
		t.Fatalf("create %s: %d %v", k.id, code, out)
	}
	for _, r := range agents.Install(e.s.S, k.installer, k.id, "# landline-inbox\ntest skill\n") {
		if !r.OK {
			t.Fatalf("install into %s: %s", k.id, r.Detail)
		}
	}
	if !entryInFile(filepath.Join(e.home, k.config)) {
		t.Fatalf("the installer did not write Landline's entry to %s under the test home: the redirect is not in effect", k.config)
	}
	if n, why := agents.MCPEntries(k.installer); n != 1 {
		t.Fatalf("%s lists %d Landline entries after the install (%s)", k.id, n, why)
	}
	if _, err := os.Stat(filepath.Join(e.home, k.skill, "SKILL.md")); err != nil {
		t.Fatalf("the skill was not written: %v", err)
	}
}

// gone checks that nothing of Landline is left in one agent program.
func (e *deboardEnv) gone(t *testing.T, k localKind) {
	t.Helper()
	if n, why := agents.MCPEntries(k.installer); n != 0 {
		t.Errorf("%s lists %d Landline entries after the removal (%s)", k.id, n, why)
	}
	if path := filepath.Join(e.home, k.config); entryInFile(path) {
		b, _ := os.ReadFile(path)
		t.Errorf("%s still has Landline's entry:\n%s", k.config, b)
	}
	if agents.HasMCPEntry(filepath.Join(e.home, k.config) + agents.BackupSuffix) {
		t.Errorf("the saved copy of %s still holds Landline's entry", k.config)
	}
	if _, err := os.Lstat(filepath.Join(e.home, k.skill)); err == nil {
		t.Errorf("the skill folder %s is still there", k.skill)
	}
	if dirs := agents.SkillDirs(e.s.S, k.installer); len(dirs) != 0 {
		t.Errorf("skill folders left: %v", dirs)
	}
	if e.s.S.Get("installed."+k.installer+".mcp") != "" || e.s.S.Get("installed."+k.installer+".skill") != "" {
		t.Errorf("the store still says Landline is installed in %s", k.id)
	}
}

func TestDeboardLocalCLIsRemovesEntryAndSkillAndVerifies(t *testing.T) {
	for _, k := range localKinds {
		t.Run(k.id, func(t *testing.T) {
			e := startDeboard(t, nil)
			e.install(t, k)
			token, err := osx.GetSecret("agent:" + k.id)
			if err != nil {
				t.Fatal("the agent token is not in the test Keychain")
			}
			if code, _, _ := e.do("POST", "/v1/tools/whoami", token, nil); code != 200 {
				t.Fatalf("the token of %s does not work before the removal: %d", k.id, code)
			}
			rc := e.remove(k.id)
			allStepsOK(t, rc)
			if rc.Kind != k.id || rc.CleanupPrompt != "" || len(rc.ManualLinks) != 0 {
				t.Errorf("receipt: kind %q, prompt %q, links %v", rc.Kind, rc.CleanupPrompt, rc.ManualLinks)
			}
			mcp, skill := stepOf(rc.AutomatedSteps, "MCP entry"), stepOf(rc.AutomatedSteps, "skill")
			if mcp == nil || !strings.Contains(mcp.Detail, "verified") || !strings.Contains(mcp.Detail, "0 Landline entries") {
				t.Errorf("the MCP step does not report the check: %+v", mcp)
			}
			if skill == nil || !strings.Contains(skill.Detail, "0 skill folders") {
				t.Errorf("the skill step does not report the check: %+v", skill)
			}
			e.gone(t, k)
			if code, _, _ := e.do("POST", "/v1/tools/whoami", token, nil); code != 401 {
				t.Errorf("the token of %s still works: %d", k.id, code)
			}
			if _, err := osx.GetSecret("agent:" + k.id); err == nil {
				t.Error("the agent token is still in the Keychain")
			}
			if left := e.tokenKinds(k.id, "", nil); len(left) != 0 {
				t.Errorf("token rows left: %v", left)
			}
		})
	}
}

func TestDeboardClaudeDesktopRemovesOnlyItsKey(t *testing.T) {
	e := startDeboard(t, nil)
	os.MkdirAll(filepath.Dir(e.desktop), 0o755)
	os.WriteFile(e.desktop, []byte(`{"theme":"dark","mcpServers":{"other":{"command":"/bin/other","args":["x"]}}}`), 0o600)
	if code, out := e.admin("POST", "/v1/agents", map[string]string{"kind": "claude-desktop"}); code != 200 {
		t.Fatalf("add claude-desktop: %d %v", code, out)
	}
	if !agents.HasMCPEntry(e.desktop) {
		t.Fatal("the entry was not written")
	}
	rc := e.remove("claude-desktop")
	allStepsOK(t, rc)
	st := stepOf(rc.AutomatedSteps, "Claude desktop MCP entry")
	if rc.Kind != "claude-desktop" || st == nil || !strings.Contains(st.Detail, "0 Landline entries") {
		t.Errorf("receipt: kind %q, step %+v", rc.Kind, st)
	}
	if saved, err := os.ReadFile(e.desktop + agents.BackupSuffix); err != nil || strings.Contains(string(saved), "landline") {
		t.Errorf("the copy of the user's earlier config must stay, without Landline: %s (%v)", saved, err)
	}
	b, _ := os.ReadFile(e.desktop)
	var cfg struct {
		Theme   string                     `json:"theme"`
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal(b, &cfg) != nil || cfg.Theme != "dark" || len(cfg.Servers) != 1 || cfg.Servers["other"] == nil || agents.HasMCPEntry(e.desktop) {
		t.Errorf("the config after the removal: %s", b)
	}
}

func TestDeboardLeavesAnEntryItDidNotWriteAndSaysSo(t *testing.T) {
	e := startDeboard(t, nil)
	cfg := filepath.Join(e.home, ".gemini", "config", "mcp_config.json")
	os.MkdirAll(filepath.Dir(cfg), 0o755)
	const other = `{"mcpServers":{"landline":{"command":"/other/install/landline","args":["mcp","--agent","someone-else"]}}}`
	os.WriteFile(cfg, []byte(other), 0o600)
	if code, out := e.admin("POST", "/v1/agents", map[string]string{"kind": "local", "id": "antigravity", "name": "Antigravity", "product": "antigravity"}); code != 200 {
		t.Fatalf("create: %d %v", code, out)
	}
	rc := e.remove("antigravity")
	st := stepOf(rc.AutomatedSteps, "MCP entry")
	if st == nil || st.OK || !strings.Contains(st.Detail, "did not add") || !strings.Contains(st.Detail, "mcpServers.landline") {
		t.Errorf("the step for an entry of another install: %+v", st)
	}
	if b, _ := os.ReadFile(cfg); string(b) != other {
		t.Errorf("the file was changed: %s", b)
	}
	if stepOf(rc.AutomatedSteps, "tokens") == nil || !stepOf(rc.AutomatedSteps, "tokens").OK {
		t.Error("the server side was not revoked")
	}
}

// ---- full reset ----

// testLaunchAgent points the start-at-login file at a test label and writes one for the given data folder.
// The job is never loaded: only the file exists, for the length of the test.
func testLaunchAgent(t *testing.T, landlineHome string) string {
	t.Helper()
	old := osx.Label
	osx.Label = fmt.Sprintf("com.landline.gotest-reset-%d", os.Getpid())
	path := osx.AgentFile()
	t.Cleanup(func() { os.Remove(path); osx.Label = old })
	if !strings.Contains(filepath.Base(path), "com.landline.gotest-reset-") {
		t.Fatalf("the test would write %s", path)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>Label</key><string>` + osx.Label + `</string>
<key>EnvironmentVariables</key><dict><key>LANDLINE_HOME</key><string>` + landlineHome + `</string></dict></dict></plist>
`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func resetResult(t *testing.T, out map[string]any) ResetResult {
	t.Helper()
	raw, _ := json.Marshal(out)
	for _, key := range []string{`"receipts":[`, `"steps":[`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("the reset answer has no %s: %s", key, raw)
		}
	}
	noUpperKeys(t, "POST /v1/reset", out)
	var res ResetResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func TestResetRemovesEverythingOfThisInstance(t *testing.T) {
	quit := make(chan bool, 1)
	var client *wa.Client
	e := startDeboard(t, func(s *Server) {
		var err error
		// The real WhatsApp client on this test's own empty session store: no phone is linked and nothing connects.
		if client, err = wa.New(store.Home(), func(*store.Event) (bool, error) { return false, nil }, nil); err != nil {
			t.Fatal(err)
		}
		s.WA = client
		s.Quit = func(bootout bool) { quit <- bootout }
	})
	t.Cleanup(func() { client.Close() })
	home := store.Home()
	plist := testLaunchAgent(t, home)

	// What a used instance holds: two local agents with entries and skills, the Claude desktop entry, a cloud
	// agent with tokens, a webhook, an entry left by setup without an agent, Keychain items and a tunnel setting.
	anti := localKinds[3]
	e.install(t, anti)
	os.MkdirAll(filepath.Dir(e.desktop), 0o755)
	os.WriteFile(e.desktop, []byte(`{"mcpServers":{"other":{"command":"/bin/other"}}}`), 0o600)
	if code, out := e.admin("POST", "/v1/agents", map[string]string{"kind": "claude-desktop"}); code != 200 {
		t.Fatalf("add claude-desktop: %d %v", code, out)
	}
	access, _, muse := e.pair("Muse", "198.51.100.81")
	if code, out := e.admin("POST", "/v1/agents", map[string]string{"kind": "webhook", "id": "hook-1", "url": "https://example.com/landline"}); code != 200 {
		t.Fatalf("add a webhook: %d %v", code, out)
	}
	for _, k := range []string{"imap:me@example.com", "gate:key", "ingress:cloudflare"} {
		if err := osx.SetSecret(k, "gotest-secret-value"); err != nil {
			t.Fatal(err)
		}
	}
	if !osx.SecretsLeft() {
		t.Fatal("the test Keychain service is empty before the reset")
	}
	e.publish("imessage", "hello")

	// The reset needs the admin token, this Mac and the confirmation.
	if code, _, _ := e.do("POST", "/v1/reset", access, map[string]string{"confirm": "reset"}); code != 401 {
		t.Errorf("reset with an agent token: %d", code)
	}
	if code, _, _ := e.do("POST", "/v1/reset", "admin-secret", map[string]string{"confirm": "reset"}, outside, "203.0.113.9"); code == 200 {
		t.Error("reset from outside this Mac was accepted")
	}
	if code, out := e.admin("POST", "/v1/reset", map[string]string{"confirm": "yes"}); code != 400 || out["fix"] == nil {
		t.Errorf("reset without the confirmation: %d %v", code, out)
	}
	if code, _ := e.admin("GET", "/v1/reset", nil); code != 405 {
		t.Errorf("GET /v1/reset: %d", code)
	}
	if e.s.S.Agent("muse") == nil || !agents.HasMCPEntry(e.desktop) {
		t.Fatal("a refused reset removed something")
	}

	code, out := e.admin("POST", "/v1/reset", map[string]string{"confirm": "reset"})
	if code != 200 || out["ok"] != true {
		t.Fatalf("reset: %d %v", code, out)
	}
	res := resetResult(t, out)
	byAgent := map[string]Receipt{}
	for _, rc := range res.Receipts {
		byAgent[rc.Agent] = rc
		allStepsOK(t, rc)
	}
	if len(res.Receipts) != 4 || byAgent["antigravity"].Kind != "antigravity" || byAgent["claude-desktop"].Kind != "claude-desktop" || byAgent[muse.ID].CleanupPrompt == "" || byAgent["hook-1"].Agent == "" {
		t.Fatalf("receipts: %+v", res.Receipts)
	}
	for _, st := range res.Steps {
		if !st.OK {
			t.Errorf("reset step %q failed: %s", st.Step, st.Detail)
		}
	}
	for name, want := range map[string]string{"Google account access": GooglePermissionsURL, "WhatsApp": "no phone was linked", "public address": "nothing to stop", "start at login": "the file is gone",
		"Keychain": "0 left", "data folder": "the folder is gone", "Full Disk Access": "Privacy_AllFiles"} {
		if st := stepOf(res.Steps, name); st == nil || !strings.Contains(st.Detail, want) {
			t.Errorf("step %q should say %q: %+v", name, want, st)
		}
	}
	// Nothing of this instance is left.
	e.gone2(t, anti)
	if agents.HasMCPEntry(e.desktop) {
		t.Error("the Claude desktop config still lists Landline")
	}
	if b, _ := os.ReadFile(e.desktop); !strings.Contains(string(b), "/bin/other") {
		t.Errorf("the other Claude desktop entry is gone: %s", b)
	}
	if _, err := os.Stat(plist); err == nil {
		t.Error("the start-at-login file is still there")
	}
	if osx.SecretsLeft() {
		t.Error("Keychain items of the test service are left")
	}
	if _, err := os.Stat(home); err == nil {
		t.Errorf("the data folder %s is still there", home)
	}
	if client.Paired() {
		t.Error("WhatsApp is paired after the reset")
	}
	select {
	case bootout := <-quit:
		if !bootout {
			t.Error("the daemon was not told to stop its own launchd job")
		}
	case <-time.After(5 * time.Second):
		t.Error("the daemon was not told to stop after the reset")
	}
	if code, _, _ := e.do("POST", "/v1/tools/whoami", access, nil); code == 200 {
		t.Error("a token still works after the reset")
	}
}

// gone2 is gone for a store whose data folder no longer exists: it reads the files only.
func (e *deboardEnv) gone2(t *testing.T, k localKind) {
	t.Helper()
	if path := filepath.Join(e.home, k.config); entryInFile(path) {
		b, _ := os.ReadFile(path)
		t.Errorf("%s still has Landline's entry:\n%s", k.config, b)
	}
	if _, err := os.Lstat(filepath.Join(e.home, k.skill)); err == nil {
		t.Errorf("the skill folder %s is still there", k.skill)
	}
}

func TestResetLeavesTheStartFileOfAnotherInstance(t *testing.T) {
	quit := make(chan bool, 1)
	e := startDeboard(t, func(s *Server) { s.Quit = func(bootout bool) { quit <- bootout } })
	plist := testLaunchAgent(t, "/another/landline/home")
	code, out := e.admin("POST", "/v1/reset", map[string]string{"confirm": "reset"})
	if code != 200 {
		t.Fatalf("reset: %d %v", code, out)
	}
	res := resetResult(t, out)
	if st := stepOf(res.Steps, "start at login"); st == nil || !st.OK || !strings.Contains(st.Detail, "another Landline instance") {
		t.Errorf("the start-at-login step: %+v", st)
	}
	if st := stepOf(res.Steps, "WhatsApp"); st == nil || !st.OK {
		t.Errorf("the WhatsApp step without a client: %+v", st)
	}
	if len(res.Receipts) != 0 {
		t.Errorf("receipts with no agent: %+v", res.Receipts)
	}
	if _, err := os.Stat(plist); err != nil {
		t.Error("the start-at-login file of another instance was removed")
	}
	if bootout := <-quit; bootout {
		t.Error("the daemon was told to stop a launchd job that is not its own")
	}
}

func TestResetStopsTheGmailWatchAndDeletesItsSubscriptions(t *testing.T) {
	const email = "reset@example.com"
	t.Setenv("LANDLINE_AGENT_HOME", t.TempDir())
	e := startGmail(t, email, "")
	t.Cleanup(func() { osx.DeleteAllSecrets() }) // the service landline-gotest-gmail
	code, out := e.setup(map[string]any{"email": email, "project": "p1", "client_json": gmailtest.ClientJSON})
	if code != 200 {
		t.Fatalf("setup: HTTP %d %v", code, out)
	}
	if err := gmailtest.Browse(out["authorize_url"].(string)); err != nil {
		t.Fatal(err)
	}
	e.progress(email, "done")
	if gmailapi.Running(email) == nil || e.g.Count("watch") != 1 {
		t.Fatal("the mailbox is not watched before the reset")
	}
	before := len(gmailtest.Calls(e.calls))
	code, out, _ = e.do("POST", "/v1/reset", "admin-secret", map[string]string{"confirm": "reset"})
	if code != 200 {
		t.Fatalf("reset: %d %v", code, out)
	}
	res := resetResult(t, out)
	for _, st := range res.Steps {
		if !st.OK {
			t.Errorf("reset step %q failed: %s", st.Step, st.Detail)
		}
	}
	if st := stepOf(res.Steps, "Gmail "+email+": stop the Gmail watch"); st == nil {
		t.Errorf("no step for the Gmail watch: %+v", res.Steps)
	}
	if st := stepOf(res.Steps, "Google account access"); st == nil || !strings.Contains(st.Detail, GooglePermissionsURL) || !strings.Contains(st.Detail, "sign-in is deleted") {
		t.Errorf("the Google step: %+v", st)
	}
	if e.g.Count("stop") != 1 {
		t.Errorf("users.stop calls = %d", e.g.Count("stop"))
	}
	if calls := gmailtest.Calls(e.calls)[before:]; !gmailtest.Has(calls, "--project p1 pubsub subscriptions delete landline-gmail-pull-"+gmailapi.AccountHash(email)+" --quiet") {
		t.Errorf("the pull subscription was not deleted: %v", calls)
	}
	if gmailapi.Running(email) != nil {
		t.Error("the Gmail source still runs")
	}
	if osx.SecretsLeft() {
		t.Error("Keychain items of the test service are left (the Gmail sign-in)")
	}
	if _, err := os.Stat(store.Home()); err == nil {
		t.Error("the data folder is still there")
	}
}
