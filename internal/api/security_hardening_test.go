package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/delty/landline/internal/store"
)

type errReader struct{}

func (errReader) Read(p []byte) (int, error) {
	return 0, errors.New("entropy unavailable")
}

func TestVoiceAuthRestrictsToPairedIOSVoiceAndLoopbackAdmin(t *testing.T) {
	e := start(t)
	e.s.S.Set("ingress.url", "https://voice.example.ts.net")

	// Register non-voice agents (cloud, webhook, codex) with read scopes.
	e.s.S.SaveAgent(store.Agent{ID: "cloud-agent", Name: "Cloud Agent", Kind: "cloud", Scopes: "events:read"}, store.Hash("cloud-tok-1"))
	e.s.S.SaveAgent(store.Agent{ID: "codex-agent", Name: "Codex", Kind: "codex", Scopes: "events:read"}, store.Hash("codex-tok-1"))

	// Pair a real ios-voice device via pairing flow.
	code, ps, _ := e.do("POST", "/v1/voice/pair/start", "admin-secret", nil)
	if code != 200 {
		t.Fatalf("pair/start failed: %d %v", code, ps)
	}
	code, pd, _ := e.do("POST", "/v1/voice/pair/complete", "", map[string]any{
		"code":        ps["code"],
		"device_name": "Paired Test iPhone",
	})
	if code != 200 {
		t.Fatalf("pair/complete failed: %d %v", code, pd)
	}
	iosTok, _ := pd["token"].(string)

	// 1. Non-voice agents must be rejected with 403 across /v1/voice/* and /v1/voice/gate/*.
	for _, tc := range []struct {
		method string
		path   string
		tok    string
		body   any
	}{
		{"GET", "/v1/voice/status", "cloud-tok-1", nil},
		{"POST", "/v1/voice/dispatch", "cloud-tok-1", map[string]any{"text": "hello"}},
		{"GET", "/v1/voice/gate/sessions", "cloud-tok-1", nil},
		{"GET", "/v1/voice/status", "codex-tok-1", nil},
	} {
		got, res, _ := e.do(tc.method, tc.path, tc.tok, tc.body)
		if got != 403 {
			t.Fatalf("%s %s with non-voice token: got %d (%v), want 403", tc.method, tc.path, got, res)
		}
		errMsg, _ := res["error"].(string)
		if !strings.Contains(errMsg, "paired iPhone device token required") {
			t.Fatalf("%s %s unexpected error message: %q", tc.method, tc.path, errMsg)
		}
	}

	// Non-voice agent over simulated public ingress (X-Forwarded-For) is also rejected with 403.
	got, res, _ := e.do("GET", "/v1/voice/status", "cloud-tok-1", nil, "X-Forwarded-For", "203.0.113.10")
	if got != 403 {
		t.Fatalf("remote non-voice token: got %d (%v), want 403", got, res)
	}

	// 2. Paired ios-voice device token is allowed locally AND over public ingress.
	if got, res, _ := e.do("GET", "/v1/voice/status", iosTok, nil); got != 200 || res["ok"] != true {
		t.Fatalf("paired ios-voice local: got %d %v, want 200", got, res)
	}
	if got, res, _ := e.do("GET", "/v1/voice/status", iosTok, nil, "X-Forwarded-For", "203.0.113.10"); got != 200 || res["ok"] != true {
		t.Fatalf("paired ios-voice remote: got %d %v, want 200", got, res)
	}
	if got, res, _ := e.do("GET", "/v1/voice/gate/sessions", iosTok, nil, "X-Forwarded-For", "203.0.113.10"); got != 200 || res["ok"] != true {
		t.Fatalf("paired ios-voice gate sessions remote: got %d %v, want 200", got, res)
	}

	// 3. Loopback admin token is allowed for the Mac dashboard.
	if got, res, _ := e.do("GET", "/v1/voice/status", "admin-secret", nil); got != 200 || res["ok"] != true {
		t.Fatalf("loopback admin: got %d %v, want 200", got, res)
	}

	// 4. Remote admin token is rejected with 403 both via full server guard and direct voiceAuth handler.
	if got, res, _ := e.do("GET", "/v1/voice/status", "admin-secret", nil, "X-Forwarded-For", "203.0.113.10"); got != 403 {
		t.Fatalf("remote admin via server: got %d (%v), want 403", got, res)
	}
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:47600/v1/voice/status", nil)
	req.RemoteAddr = "203.0.113.10:55555"
	req.Header.Set("Authorization", "Bearer admin-secret")
	rec := httptest.NewRecorder()
	e.s.voiceAuth(e.s.voiceStatus)(rec, req)
	if rec.Code != 403 {
		t.Fatalf("remote admin direct voiceAuth: got %d (%s), want 403", rec.Code, rec.Body.String())
	}
}

func TestLoopbackOriginRejectsCrossPortAndAllowsSamePort(t *testing.T) {
	cases := []struct {
		name    string
		origin  string
		reqHost string
		remote  bool
		want    bool
	}{
		{"exact loopback match", "http://127.0.0.1:47600", "127.0.0.1:47600", false, true},
		{"exact public match", "https://voice.example.ts.net", "voice.example.ts.net", true, true},
		{"localhost same port", "http://localhost:47600", "127.0.0.1:47600", false, true},
		{"ipv6 loopback same port", "http://[::1]:47600", "127.0.0.1:47600", false, true},
		{"cross-port localhost rejected", "http://localhost:3000", "127.0.0.1:47600", false, false},
		{"cross-port 127.0.0.1 rejected", "http://127.0.0.1:3000", "127.0.0.1:47600", false, false},
		{"default port 80 vs 47600 rejected", "http://localhost", "127.0.0.1:47600", false, false},
		{"remote localhost swap rejected", "http://localhost:47600", "127.0.0.1:47600", true, false},
		{"evil cross-origin rejected", "https://evil.example", "127.0.0.1:47600", false, false},
		{"null origin rejected", "null", "127.0.0.1:47600", false, false},
		{"file origin rejected", "file://", "127.0.0.1:47600", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := allowedOrigin(tc.origin, tc.reqHost, tc.remote); got != tc.want {
				t.Fatalf("allowedOrigin(%q, %q, remote=%v) = %v, want %v", tc.origin, tc.reqHost, tc.remote, got, tc.want)
			}
		})
	}

	// End-to-end HTTP guard checks against test server.
	e := start(t)
	host := strings.TrimPrefix(e.url, "http://")
	_, port, _ := strings.Cut(host, ":")

	// Empty Origin (CLI / non-browser) stays allowed.
	if code, _, _ := e.do("GET", "/v1/status", "admin-secret", nil); code != 200 {
		t.Fatalf("empty Origin: got %d, want 200", code)
	}
	// Exact Origin allowed.
	if code, _, _ := e.do("GET", "/v1/status", "admin-secret", nil, "Origin", "http://"+host); code != 200 {
		t.Fatalf("exact Origin: got %d, want 200", code)
	}
	// localhost with exact same port allowed on local loopback.
	if code, _, _ := e.do("GET", "/v1/status", "admin-secret", nil, "Origin", "http://localhost:"+port); code != 200 {
		t.Fatalf("same-port localhost Origin: got %d, want 200", code)
	}
	// Different localhost port (e.g. localhost:3000) rejected with 403.
	if code, _, _ := e.do("GET", "/v1/status", "admin-secret", nil, "Origin", "http://localhost:3000"); code != 403 {
		t.Fatalf("cross-port localhost:3000 Origin: got %d, want 403", code)
	}
	if code, _, _ := e.do("GET", "/v1/status", "admin-secret", nil, "Origin", "http://127.0.0.1:3000"); code != 403 {
		t.Fatalf("cross-port 127.0.0.1:3000 Origin: got %d, want 403", code)
	}
}

func TestRandomSixDigitCodeFailsClosedOnEntropyError(t *testing.T) {
	e := start(t)

	// Happy path returns 6 digits.
	code, err := randomSixDigitCode()
	if err != nil || len(code) != 6 {
		t.Fatalf("randomSixDigitCode happy path: code=%q err=%v", code, err)
	}

	// Entropy failure returns error (never hardcoded fallback) and /v1/voice/pair/start returns HTTP 500.
	orig := voiceRandReader
	voiceRandReader = errReader{}
	t.Cleanup(func() { voiceRandReader = orig })

	if badCode, err := randomSixDigitCode(); err == nil || badCode != "" {
		t.Fatalf("expected error and empty code on rand failure, got code=%q err=%v", badCode, err)
	}
	status, res, _ := e.do("POST", "/v1/voice/pair/start", "admin-secret", nil)
	if status != 500 {
		t.Fatalf("POST /v1/voice/pair/start on rand error: got %d (%v), want 500", status, res)
	}
}
