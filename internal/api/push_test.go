package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/delty/landline/internal/browsergate"
	"github.com/delty/landline/internal/store"
)

func TestIOSPushRegistrationAndBrowserGatePrefersIOSPushOverNtfy(t *testing.T) {
	var relayHits atomic.Int32
	var ntfyHits atomic.Int32
	var lastRelay map[string]any
	failRelayInvalid := false

	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relayHits.Add(1)
		_ = json.NewDecoder(r.Body).Decode(&lastRelay)
		if failRelayInvalid {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "reason": "BadDeviceToken"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "apns_id": "apns-ok-1"})
	}))
	defer relay.Close()

	ntfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ntfyHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer ntfy.Close()

	t.Setenv("LANDLINE_PUSH_RELAY_URL", relay.URL)

	e := start(t)
	e.s.S.SetJSON("notify.config", notifyConfig{NtfyURL: ntfy.URL, MacOS: false, QuietHoursEnabled: boolPtr(false)})
	e.s.browserGateMgr = browsergate.NewManager(e.s.S, &fakeGateDriver{}, &fakeGateInspector{})
	e.s.browserGateMgr.SaveConfig(browsergate.Config{Enabled: true, DefaultTTLSeconds: 300, NotifyPhone: true})

	// Pair a phone device.
	code, pairStart, _ := e.do("POST", "/v1/voice/pair/start", "admin-secret", nil)
	if code != 200 {
		t.Fatalf("pair start: %d %v", code, pairStart)
	}
	code, pairDone, _ := e.do("POST", "/v1/voice/pair/complete", "", map[string]any{
		"code": pairStart["code"], "device_name": "Test iPhone",
	})
	if code != 200 {
		t.Fatalf("pair complete: %d %v", code, pairDone)
	}
	phoneToken, _ := pairDone["token"].(string)

	// Unauthenticated push-token upload must fail 401.
	if code, _, _ := e.do("POST", "/v1/voice/push-token", "", map[string]any{"token": strings.Repeat("ab", 32)}); code != 401 {
		t.Fatalf("unauth push-token: want 401, got %d", code)
	}

	// Register APNs token from paired iPhone.
	devTok := strings.Repeat("cd", 32)
	code, regOut, _ := e.do("POST", "/v1/voice/push-token", phoneToken, map[string]any{
		"token": devTok, "environment": "production", "bundle_id": "app.landline.voice",
	})
	if code != 200 || regOut["push_ready"] != true {
		t.Fatalf("register push token: %d %v", code, regOut)
	}

	// voice/status must report push_ready=true and NEVER leak the raw push_token.
	code, st, _ := e.do("GET", "/v1/voice/status", phoneToken, nil)
	if code != 200 {
		t.Fatalf("voice status: %d", code)
	}
	rawSt, _ := json.Marshal(st)
	if strings.Contains(string(rawSt), devTok) {
		t.Fatalf("voice/status leaked raw APNs device token")
	}
	devs, _ := st["paired_devices"].([]any)
	if len(devs) != 1 || devs[0].(map[string]any)["push_ready"] != true {
		t.Fatalf("expected paired device push_ready=true, got %v", devs)
	}

	// Open a Browser Gate session with notify=true -> must send ios_push and SKIP ntfy!
	code, opened, _ := e.do("POST", "/v1/browser-gate/sessions", "admin-secret", map[string]any{
		"page_id": 77, "title": "Slider Check", "notify": true,
	})
	if code != 201 {
		t.Fatalf("open session: %d %v", code, opened)
	}
	if relayHits.Load() != 1 {
		t.Fatalf("expected 1 APNs relay hit, got %d", relayHits.Load())
	}
	if ntfyHits.Load() != 0 {
		t.Fatalf("expected 0 ntfy hits when ios_push succeeds for Browser Gate, got %d", ntfyHits.Load())
	}
	if dl, _ := lastRelay["deep_link"].(string); !strings.HasPrefix(dl, "landline://gate?id=bg_") {
		t.Fatalf("expected landline://gate deep_link in APNs payload, got %v", lastRelay)
	}

	// Regular notify_user / POST /v1/notify must ALSO send ios_push and SKIP ntfy (no duplicate phone alerts),
	// and translate non-landline:// harness deep links (e.g. codex://) into landline://thread?... for the iOS app.
	code, nst, _ := e.do("GET", "/v1/notify", "admin-secret", nil)
	if code != 200 || nst["ios_push_ready"] != true {
		t.Fatalf("expected GET /v1/notify ios_push_ready=true, got %d %v", code, nst)
	}
	code, nOut, _ := e.do("POST", "/v1/notify", "admin-secret", map[string]any{
		"title":     "Codex thread update",
		"message":   "Decision needed on thread.",
		"harness":   "codex",
		"thread_id": "01a169e2-test-thread",
	})
	if code != 200 {
		t.Fatalf("POST /v1/notify: %d %v", code, nOut)
	}
	if relayHits.Load() != 2 {
		t.Fatalf("expected 2 APNs relay hits after regular notify, got %d", relayHits.Load())
	}
	if ntfyHits.Load() != 0 {
		t.Fatalf("expected 0 ntfy hits when ios_push succeeds for regular notify, got %d", ntfyHits.Load())
	}
	if dl, _ := lastRelay["deep_link"].(string); dl != "landline://thread?harness=codex&thread_id=01a169e2-test-thread" {
		t.Fatalf("expected landline://thread deep_link for codex APNs push, got %q", dl)
	}
	if tid, _ := lastRelay["thread_id"].(string); tid != "01a169e2-test-thread" {
		t.Fatalf("expected thread_id in APNs payload, got %q", tid)
	}

	// Flushed quiet-hours alerts must ALSO prefer ios_push and SKIP ntfy (no duplicate 08:00 AM flush).
	now := time.Now().UTC()
	if _, _, err := e.s.S.EnqueueAlert(store.QueuedAlert{
		AgentID:   "codex",
		Title:     "Morning flush test",
		Message:   "Queued overnight.",
		Priority:  "default",
		ClickURL:  "codex://threads/01a169e2-morning?hostId=local",
		Harness:   "codex",
		ThreadID:  "01a169e2-morning",
		Reason:    "quiet_hours",
		DeliverAt: store.Stamp(now.Add(-time.Minute)),
		CreatedAt: store.Stamp(now.Add(-2 * time.Minute)),
	}); err != nil {
		t.Fatalf("enqueue alert: %v", err)
	}
	sent, failed := e.s.FlushQueuedAlertsForce(now, true)
	if sent != 1 || failed != 0 {
		t.Fatalf("expected 1 sent, 0 failed on flush; got %d, %d", sent, failed)
	}
	if relayHits.Load() != 3 {
		t.Fatalf("expected 3 APNs relay hits after quiet-hours flush, got %d", relayHits.Load())
	}
	if ntfyHits.Load() != 0 {
		t.Fatalf("expected 0 ntfy hits when ios_push succeeds on quiet-hours flush, got %d", ntfyHits.Load())
	}

	// When Apple returns BadDeviceToken, daemon clears stale token and falls back to ntfy.
	failRelayInvalid = true
	code, opened2, _ := e.do("POST", "/v1/browser-gate/sessions", "admin-secret", map[string]any{
		"page_id": 78, "title": "Fallback Check", "notify": true,
	})
	if code != 201 {
		t.Fatalf("open session 2: %d %v", code, opened2)
	}
	if ntfyHits.Load() != 1 {
		t.Fatalf("expected ntfy fallback hit when APNs rejects token, got %d", ntfyHits.Load())
	}
	// Stale token should now be cleared.
	_, st2, _ := e.do("GET", "/v1/voice/status", phoneToken, nil)
	devs2, _ := st2["paired_devices"].([]any)
	if devs2[0].(map[string]any)["push_ready"] != false {
		t.Fatalf("expected stale token to be cleared after BadDeviceToken, got %v", devs2)
	}
	_, nst2, _ := e.do("GET", "/v1/notify", "admin-secret", nil)
	if nst2["ios_push_ready"] != false {
		t.Fatalf("expected GET /v1/notify ios_push_ready=false after token clear, got %v", nst2)
	}
}
