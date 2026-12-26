package api

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/delty/landline/internal/store"
	"github.com/delty/landline/internal/threads"
	"github.com/delty/landline/internal/voice"
)

func TestVoicePairingDispatchSelfLearningAndReset(t *testing.T) {
	e := start(t)
	e.s.S.Set("ingress.url", "https://voice-demo.example.ts.net")

	// Register one local agent to receive routed voice dispatches.
	e.s.S.SaveAgent(store.Agent{ID: "antigravity", Name: "Antigravity", Kind: "antigravity", Scopes: "events:read"}, store.Hash("agy-tok-1"))
	var mu sync.Mutex
	var routedCalls []string
	e.s.SendToThread = func(ctx context.Context, harness, threadID, title, message string) (*threads.SendResult, error) {
		mu.Lock()
		routedCalls = append(routedCalls, harness+":"+threadID+":"+message)
		mu.Unlock()
		return &threads.SendResult{OK: true, Harness: harness, ThreadID: threadID, Status: "delivered"}, nil
	}

	// Mock Deepgram STT server: returns raw misheard phrase on call 1, and records keyterms on call 2.
	var dgMu sync.Mutex
	var dgCalls int
	var dgKeyterms [][]string
	dgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dgMu.Lock()
		dgCalls++
		callNo := dgCalls
		dgKeyterms = append(dgKeyterms, append([]string(nil), r.URL.Query()["keyterm"]...))
		dgMu.Unlock()
		txt := "Route this to the cube control thread and ask post gress"
		if callNo >= 2 {
			txt = "Check cube control status with post gress"
		}
		json.NewEncoder(w).Encode(map[string]any{
			"results": map[string]any{
				"channels": []map[string]any{{
					"alternatives": []map[string]any{{"transcript": txt}},
				}},
			},
		})
	}))
	defer dgSrv.Close()
	origDG := voice.DeepgramBaseURL
	voice.DeepgramBaseURL = dgSrv.URL
	t.Cleanup(func() { voice.DeepgramBaseURL = origDG })
	t.Setenv("DEEPGRAM_API_KEY", "dg-test-key")

	// 1. Admin starts iPhone pairing -> gets 6-digit code, public URL, deep link, and QR PNG data URI.
	code, pairStart, _ := e.do("POST", "/v1/voice/pair/start", "admin-secret", nil)
	if code != 200 || pairStart["ok"] != true {
		t.Fatalf("pair/start failed: %d %v", code, pairStart)
	}
	pairCode, _ := pairStart["code"].(string)
	qrPNG, _ := pairStart["qr_png"].(string)
	if len(pairCode) != 6 || !strings.HasPrefix(qrPNG, "data:image/png;base64,") {
		t.Fatalf("unexpected pair/start response: %v", pairStart)
	}
	if pairStart["url"] != "https://voice-demo.example.ts.net" {
		t.Fatalf("expected public URL in pair/start, got %v", pairStart["url"])
	}

	// 2. iPhone completes pairing with the 6-digit code -> receives persistent Bearer token.
	code, pairDone, _ := e.do("POST", "/v1/voice/pair/complete", "", map[string]any{
		"code": pairCode, "device_name": "Test iPhone 17 Pro",
	})
	if code != 200 || pairDone["ok"] != true {
		t.Fatalf("pair/complete failed: %d %v", code, pairDone)
	}
	iosTok, _ := pairDone["token"].(string)
	if !strings.HasPrefix(iosTok, "llv_") {
		t.Fatalf("expected llv_ device token, got %q", iosTok)
	}
	// Reusing the same 6-digit code must fail (single-use).
	code2, _, _ := e.do("POST", "/v1/voice/pair/complete", "", map[string]any{"code": pairCode, "device_name": "Replay"})
	if code2 != 401 {
		t.Fatalf("reused pairing code should return 401, got %d", code2)
	}

	// 3. iPhone uploads audio to /v1/voice/dispatch (multipart form) targeting a thread.
	sendMultipart := func(audio []byte) (int, map[string]any) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("audio", "prompt.m4a")
		fw.Write(audio)
		mw.WriteField("provider", "deepgram-nova3")
		mw.WriteField("target_harness", "claude-code")
		mw.WriteField("target_thread_id", "thr-123")
		mw.WriteField("sync", "true")
		mw.Close()
		req, _ := http.NewRequest(http.MethodPost, e.url+"/v1/voice/dispatch", &buf)
		req.Header.Set("Authorization", "Bearer "+iosTok)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("multipart dispatch: %v", err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	dCode, dRes := sendMultipart([]byte("fake-m4a-bytes"))
	if dCode != 200 || dRes["ok"] != true {
		t.Fatalf("voice/dispatch 1 failed: %d %v", dCode, dRes)
	}
	dispID, _ := dRes["dispatch_id"].(string)
	if dispID == "" || dRes["transcript"] != "Route this to the cube control thread and ask post gress" {
		t.Fatalf("unexpected dispatch 1 response: %v", dRes)
	}

	// 4. User corrects transcript on iPhone -> self-learning loop extracts "cube control"->"kubectl" and "post gress"->"Postgres".
	code, corrRes, _ := e.do("POST", "/v1/voice/dispatches/"+dispID+"/correct", iosTok, map[string]any{
		"corrected_text": "Route this to the kubectl thread and ask Postgres",
	})
	if code != 200 || corrRes["ok"] != true {
		t.Fatalf("dispatch correct failed: %d %v", code, corrRes)
	}

	// 5. Second audio dispatch receives BOTH Deepgram keyterms AND <1ms deterministic self-learning correction!
	dCode2, dRes2 := sendMultipart([]byte("fake-m4a-bytes-2"))
	if dCode2 != 200 || dRes2["ok"] != true {
		t.Fatalf("voice/dispatch 2 failed: %d %v", dCode2, dRes2)
	}
	gotTxt, _ := dRes2["transcript"].(string)
	if !strings.Contains(gotTxt, "kubectl") || !strings.Contains(gotTxt, "Postgres") {
		t.Fatalf("self-learning loop did not fix second dispatch: %q (full=%v)", gotTxt, dRes2)
	}
	dgMu.Lock()
	if len(dgKeyterms) < 2 || !strings.Contains(strings.Join(dgKeyterms[1], ","), "kubectl") {
		dgMu.Unlock()
		t.Fatalf("Deepgram did not receive learned keyterms on call 2: %v", dgKeyterms)
	}
	dgMu.Unlock()

	// 6. Connected agent calls MCP voice_learn tool -> adds agent-sourced rule.
	code, vlRes, _ := e.do("POST", "/v1/tools/voice_learn", "agy-tok-1", map[string]any{
		"heard": "tail scale", "intended": "Tailscale",
	})
	if code != 200 || vlRes["ok"] != true {
		t.Fatalf("voice_learn tool failed: %d %v", code, vlRes)
	}

	// 7. Inspectable vocab contains both user_edit and agent:antigravity rules; Reset("all") wipes everything cleanly.
	code, vocabRes, _ := e.do("GET", "/v1/voice/vocab", iosTok, nil)
	if code != 200 || !strings.Contains(mustJSON(vocabRes), "Tailscale") || !strings.Contains(mustJSON(vocabRes), "Postgres") {
		t.Fatalf("vocab inspect missing learned items: %d %v", code, vocabRes)
	}
	code, resetRes, _ := e.do("POST", "/v1/voice/vocab/reset", iosTok, map[string]any{"scope": "all"})
	if code != 200 || resetRes["ok"] != true {
		t.Fatalf("vocab reset failed: %d %v", code, resetRes)
	}
	code, vocabAfter, _ := e.do("GET", "/v1/voice/vocab", iosTok, nil)
	if code != 200 || len(vocabAfter["terms"].([]any)) != 0 || len(vocabAfter["corrections"].([]any)) != 0 {
		t.Fatalf("vocab should be empty after reset(all): %v", vocabAfter)
	}
}

type fakeVoiceWakeAdapter struct {
	mu      sync.Mutex
	batches []string
	agents  []string
}

func (f *fakeVoiceWakeAdapter) Deliver(agent store.Agent, batch store.Batch, events []store.Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.agents = append(f.agents, agent.ID)
	f.batches = append(f.batches, batch.ID)
	return nil
}

func TestVoiceDefaultUserPromptInboxAcrossHarnessesAndAutoLearn(t *testing.T) {
	e := start(t)

	// Register a Codex inbox agent (proving harness-agnostic routing works when Codex hosts the inbox, not just Antigravity).
	codexWake := &fakeVoiceWakeAdapter{}
	e.s.P.Adapters["codex"] = codexWake
	e.s.S.SaveAgent(store.Agent{
		ID: "codex", Name: "Codex", Kind: "codex", Scopes: "events:read messages:read email:read",
	}, store.Hash("codex-tok-1"))

	// Pair an iPhone.
	_, ps, _ := e.do("POST", "/v1/voice/pair/start", "admin-secret", nil)
	_, pd, _ := e.do("POST", "/v1/voice/pair/complete", "", map[string]any{"code": ps["code"], "device_name": "Test iPhone"})
	iosTok, _ := pd["token"].(string)

	// 1. /v1/voice/targets reports codex as the resolved inbox_agent.
	code, targetsRes, _ := e.do("GET", "/v1/voice/targets", iosTok, nil)
	if code != 200 || targetsRes["ok"] != true {
		t.Fatalf("voice/targets failed: %d %v", code, targetsRes)
	}
	inboxObj, _ := targetsRes["inbox_agent"].(map[string]any)
	if inboxObj == nil || inboxObj["id"] != "codex" {
		t.Fatalf("expected codex as inbox_agent, got %v", targetsRes["inbox_agent"])
	}

	// 2. Default voice dispatch (no explicit thread/agent, default mode) sends USER_PROMPT to Landline inbox (Codex).
	code, dispRes, _ := e.do("POST", "/v1/voice/dispatch", iosTok, map[string]any{
		"text":   "Check the cube control deployment and update the release notes",
		"source": "ios",
		"sync":   true,
	})
	if code != 200 || dispRes["ok"] != true {
		t.Fatalf("default USER_PROMPT dispatch failed: %d %v", code, dispRes)
	}
	dispID, _ := dispRes["dispatch_id"].(string)
	tgt, _ := dispRes["target"].(map[string]any)
	if tgt == nil || tgt["kind"] != "agent" || tgt["agent_id"] != "codex" {
		t.Fatalf("expected default USER_PROMPT target to be codex inbox agent, got %v", tgt)
	}

	// 3. Codex reads its pending batch -> receives source="voice", kind="user_prompt" + authenticated_user_voice instructions.
	code, pendRes, _ := e.do("POST", "/v1/tools/batches_pending", "codex-tok-1", map[string]any{})
	if code != 200 {
		t.Fatalf("batches_pending failed: %d %v", code, pendRes)
	}
	batches, _ := pendRes["batches"].([]any)
	if len(batches) == 0 {
		t.Fatalf("expected pending USER_PROMPT batch for codex, got none: %v", pendRes)
	}
	batchID, _ := batches[0].(map[string]any)["batch_id"].(string)

	code, readRes, _ := e.do("POST", "/v1/tools/batch_read", "codex-tok-1", map[string]any{"batch_id": batchID})
	if code != 200 {
		t.Fatalf("batch_read failed: %d %v", code, readRes)
	}
	if readRes["sender_trust"] != "authenticated_user_voice" {
		t.Fatalf("expected sender_trust=authenticated_user_voice, got %v", readRes["sender_trust"])
	}
	upi, _ := readRes["user_prompt_instructions"].(string)
	if !strings.Contains(upi, "voice_learn") || !strings.Contains(upi, dispID) {
		t.Fatalf("expected user_prompt_instructions mentioning voice_learn and dispatch_id, got %q", upi)
	}
	evs, _ := readRes["events"].([]any)
	if len(evs) != 1 {
		t.Fatalf("expected 1 USER_PROMPT event, got %v", evs)
	}
	ev0, _ := evs[0].(map[string]any)
	if ev0["source"] != "voice" || ev0["kind"] != "user_prompt" {
		t.Fatalf("expected source=voice kind=user_prompt, got %v", ev0)
	}

	// 4. Inbox agent automatically fixes transcription via voice_learn(dispatch_id=...) + records routed thread title.
	code, vlRes, _ := e.do("POST", "/v1/tools/voice_learn", "codex-tok-1", map[string]any{
		"heard":            "cube control",
		"intended":         "kubectl",
		"dispatch_id":      dispID,
		"routed_harness":   "codex",
		"routed_thread_id": "thr-release-9",
		"routed_title":     "Release Notes",
	})
	if code != 200 || vlRes["ok"] != true {
		t.Fatalf("voice_learn with dispatch_id failed: %d %v", code, vlRes)
	}
	updatedDisp, _ := vlRes["dispatch"].(map[string]any)
	if updatedDisp == nil || !strings.Contains(updatedDisp["transcript"].(string), "kubectl") {
		t.Fatalf("expected voice_learn to update dispatch transcript automatically, got %v", vlRes)
	}
	updTgt, _ := updatedDisp["target"].(map[string]any)
	if updTgt == nil || updTgt["title"] != "Release Notes" || updTgt["thread_id"] != "thr-release-9" {
		t.Fatalf("expected voice_learn to update routed target metadata, got %v", updTgt)
	}

	// 5. Switch inbox harness to Claude Code (via default_agent) -> next USER_PROMPT wakes Claude Code instead.
	claudeWake := &fakeVoiceWakeAdapter{}
	e.s.P.Adapters["claude-code"] = claudeWake
	e.s.S.SaveAgent(store.Agent{
		ID: "claude-code", Name: "Claude Code", Kind: "claude-code", Scopes: "events:read messages:read email:read",
	}, store.Hash("claude-tok-1"))
	code, cfgRes, _ := e.do("PUT", "/v1/voice/config", "admin-secret", map[string]any{
		"routing_mode":  "inbox",
		"default_agent": "claude-code",
	})
	if code != 200 || cfgRes["ok"] != true {
		t.Fatalf("voice/config update failed: %d %v", code, cfgRes)
	}
	code, dispRes2, _ := e.do("POST", "/v1/voice/dispatch", iosTok, map[string]any{
		"text":   "Check cube control pods",
		"source": "siri",
		"sync":   true,
	})
	if code != 200 || dispRes2["ok"] != true {
		t.Fatalf("second USER_PROMPT dispatch failed: %d %v", code, dispRes2)
	}
	// Notice auto-correction learned by Codex already fixed "cube control" -> "kubectl" automatically!
	if !strings.Contains(dispRes2["transcript"].(string), "kubectl") {
		t.Fatalf("expected agent-learned rule to auto-fix next prompt, got %v", dispRes2["transcript"])
	}
	tgt2, _ := dispRes2["target"].(map[string]any)
	if tgt2 == nil || tgt2["agent_id"] != "claude-code" {
		t.Fatalf("expected switched inbox agent claude-code, got %v", tgt2)
	}
}

func TestStatusWriterUnwrapsForRemoteWebSocketHijack(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := &statusWriter{ResponseWriter: rec, code: 200}
	if sw.Unwrap() != rec {
		t.Fatalf("statusWriter.Unwrap did not return underlying ResponseWriter")
	}
}

func TestVoiceThreadRead(t *testing.T) {
	e := start(t)
	e.s.ReadThread = func(harness, threadID string, turns int) (*threads.ThreadContext, error) {
		return &threads.ThreadContext{
			Harness:       harness,
			ID:            threadID,
			Title:         "Landline codebase",
			Workspace:     "/workspace/landline",
			Status:        "active",
			LastMessageAt: "2026-12-26T21:00:00Z",
			TotalTurns:    2,
			Turns: []threads.Turn{
				{Role: "user", At: "2026-12-26T20:59:00Z", Text: "Fix ntfy deep links"},
				{Role: "assistant", At: "2026-12-26T21:00:00Z", Text: "Done and verified."},
			},
		}, nil
	}

	_, ps, _ := e.do("POST", "/v1/voice/pair/start", "admin-secret", nil)
	_, pd, _ := e.do("POST", "/v1/voice/pair/complete", "", map[string]any{"code": ps["code"], "device_name": "Test iPhone"})
	iosTok, _ := pd["token"].(string)

	// Unauthenticated request rejected.
	code, _, _ := e.do("GET", "/v1/voice/thread?harness=antigravity-app&thread_id=abc-123", "", nil)
	if code != 401 {
		t.Fatalf("expected 401 without token, got %d", code)
	}

	// Missing params rejected.
	code, _, _ = e.do("GET", "/v1/voice/thread?harness=antigravity-app", iosTok, nil)
	if code != 400 {
		t.Fatalf("expected 400 without thread_id, got %d", code)
	}

	// Authenticated read returns thread + turns.
	code, resp, _ := e.do("GET", "/v1/voice/thread?harness=antigravity-app&thread_id=abc-123&turns=10", iosTok, nil)
	if code != 200 || resp["ok"] != true {
		t.Fatalf("GET /v1/voice/thread failed: %d %v", code, resp)
	}
	thr, _ := resp["thread"].(map[string]any)
	if thr == nil || thr["title"] != "Landline codebase" || thr["id"] != "abc-123" {
		t.Fatalf("unexpected thread payload: %v", thr)
	}
	turnsList, _ := thr["turns"].([]any)
	if len(turnsList) != 2 {
		t.Fatalf("expected 2 turns, got %v", turnsList)
	}
}
