package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/delty/landline/internal/browsergate"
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
}
