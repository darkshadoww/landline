package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/delty/landline/internal/gate"
	"github.com/delty/landline/internal/imapsrc"
	"github.com/delty/landline/internal/ingress"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

func TestSec01RedirectURIAndInlineJSValidation(t *testing.T) {
	for _, bad := range []string{
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"http://evil.example.com/cb",
		"https:///no-host",
		"https://example.com/cb#fragment",
		"http://127.0.0.1:8080/cb#frag",
		"ftp://example.com/cb",
		"",
	} {
		if validRedirectURI(bad) {
			t.Errorf("validRedirectURI(%q) = true, want false", bad)
		}
	}
	for _, good := range []string{
		"https://example.com/callback",
		"http://127.0.0.1:8080/cb",
		"http://localhost/cb",
		"http://LOCALHOST:3000/cb",
		"http://[::1]:3000/cb",
		"http://[::1]/cb",
	} {
		if !validRedirectURI(good) {
			t.Errorf("validRedirectURI(%q) = false, want true", good)
		}
	}

	e := start(t)
	code, _, _ := e.do("POST", "/oauth/register", "", map[string]any{
		"client_name":   "Frag",
		"redirect_uris": []string{"https://example.com/cb#frag"},
	})
	if code != 400 {
		t.Fatalf("register with fragment: got %d, want 400", code)
	}
	code, reg, _ := e.do("POST", "/oauth/register", "", map[string]any{
		"client_name":   "Valid",
		"redirect_uris": []string{"https://example.com/cb"},
	})
	if code != 201 {
		t.Fatalf("register valid: %d %v", code, reg)
	}
	t.Setenv("LANDLINE_TEST_CONSENT", "hang")
	resp, err := http.Get(e.url + "/oauth/authorize?response_type=code&client_id=" + reg["client_id"].(string) + "&redirect_uri=https://example.com/cb&code_challenge=abc&code_challenge_method=S256")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 8192)
	n, _ := resp.Body.Read(buf)
	page := string(buf[:n])
	if !strings.Contains(page, `/^https?:\/\//i.test(j.redirect)`) {
		t.Errorf("authorize page missing JS redirect scheme check: %s", page)
	}
}

func TestSec02EmptyAdminTokenNeverAuthenticates(t *testing.T) {
	e := start(t)
	e.s.Admin = ""
	req := httptest.NewRequest("GET", "/v1/status", nil)
	req.Header.Set("Authorization", "Bearer ")
	if c := e.s.who(req); c != nil {
		t.Fatalf("empty Admin matched empty Bearer token: %+v", c)
	}
}

func TestSec03ProxySecretMismatchDoesNotSpoofIssuer(t *testing.T) {
	e := start(t)
	e.s.S.Set("ingress.proxy_secret", "super-secret-value-0123456789")
	e.s.S.Set("ingress.url", "https://public.example.com")

	// Valid secret rewrites issuer to public URL.
	_, meta, _ := e.do("GET", "/.well-known/oauth-authorization-server", "", nil, proxyHeader, "super-secret-value-0123456789")
	if meta["issuer"] != "https://public.example.com" {
		t.Errorf("valid proxy secret issuer = %v, want https://public.example.com", meta["issuer"])
	}
	// Wrong secret is still remote (blocks admin) and does NOT spoof public issuer.
	code, _, _ := e.do("GET", "/v1/status", "admin-secret", nil, proxyHeader, "wrong-secret")
	if code != 404 {
		t.Errorf("wrong proxy secret reached /v1/status: %d", code)
	}
	_, metaBad, _ := e.do("GET", "/.well-known/oauth-authorization-server", "", nil, proxyHeader, "wrong-secret")
	if metaBad["issuer"] == "https://public.example.com" {
		t.Errorf("forged proxy secret spoofed issuer: %v", metaBad["issuer"])
	}
}

func TestSec04SendCapsMessageLength(t *testing.T) {
	e := start(t)
	tok := e.agent("s", "events:read whatsapp:read whatsapp:send")
	a := e.s.S.Agent("s")
	a.Config["send"] = "allow"
	e.s.S.SaveAgent(*a, "")

	tooLong := strings.Repeat("a", 4001)
	code, body := e.tool(tok, "message_send", map[string]any{
		"to": "+15555550100", "text": tooLong, "channel": "whatsapp", "idempotency_key": "sec04-toolong",
	})
	if code != 400 || body["code"] != "too_long" {
		t.Fatalf("allow mode 4001 chars: got %d %v, want 400 too_long", code, body)
	}

	// Up to 4000 chars is permitted (fails on unlinked WA, not too_long).
	okMsg := strings.Repeat("a", 1200)
	code, body = e.tool(tok, "message_send", map[string]any{
		"to": "+15555550100", "text": okMsg, "channel": "whatsapp", "idempotency_key": "sec04-allow",
	})
	if code != 502 || body["code"] != "send_failed" {
		t.Fatalf("allow mode 1200 chars: got %d %v, want 502 send_failed", code, body)
	}
}

func TestSec05WebhookRejectsSpoofedLoopbackHosts(t *testing.T) {
	e := start(t)
	for _, bad := range []string{
		"http://127.0.0.1.evil.com/hook",
		"http://localhost.evil.com/hook",
		"http://example.com/hook",
		"ftp://example.com/hook",
	} {
		code, _, _ := e.do("POST", "/v1/agents", "admin-secret", map[string]string{
			"kind": "webhook", "id": "wh-bad", "url": bad,
		})
		if code != 400 {
			t.Errorf("webhook URL %q accepted: got %d, want 400", bad, code)
		}
	}
}

func TestSec06ClientIPLoopbackBidiAndGlobalConsentLimit(t *testing.T) {
	if !isLoopback("[::1]") || !isLoopback("LOCALHOST") || !isLoopback("LOCALHOST:47600") || !isLoopback("127.0.0.1") {
		t.Fatal("isLoopback failed on valid loopback hosts")
	}
	if isLoopback("localhost.evil.com") || isLoopback("127.0.0.1.evil.com") {
		t.Fatal("isLoopback accepted spoofed host")
	}

	cleaned := cleanName("App\u2066Fake\u2069\u202aEvil\u202dName")
	if strings.ContainsAny(cleaned, "\u2066\u2067\u2068\u2069\u202a\u202b\u202c\u202d\u202e") {
		t.Fatalf("cleanName left BiDi control chars: %q", cleaned)
	}

	e := start(t)
	// Non-Cloudflare provider: ignore Cf-Connecting-Ip, use rightmost X-Forwarded-For hop.
	req := httptest.NewRequest("POST", "/oauth/device", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Cf-Connecting-Ip", "1.2.3.4")
	req.Header.Set("X-Forwarded-For", "198.51.100.1, 203.0.113.42")
	if got := e.s.clientIP(req); got != "203.0.113.42" {
		t.Fatalf("clientIP non-cf = %q, want rightmost XFF 203.0.113.42", got)
	}
	// Cloudflare provider: trust Cf-Connecting-Ip.
	e.s.S.SetJSON("ingress.config", ingress.Config{Provider: "cloudflare"})
	if got := e.s.clientIP(req); got != "1.2.3.4" {
		t.Fatalf("clientIP cloudflare = %q, want 1.2.3.4", got)
	}

	// Global consent rate limit (12/min) blocks rotating IPs.
	e.s.S.SetJSON("ingress.config", ingress.Config{Provider: "manual"})
	t.Setenv("LANDLINE_TEST_CONSENT", "Deny")
	allowed := 0
	limited := 0
	for i := 0; i < 16; i++ {
		req := httptest.NewRequest("POST", "/oauth/device", nil)
		req.RemoteAddr = "127.0.0.1:50000"
		req.Header.Set("X-Forwarded-For", "198.51.100."+string(rune('1'+i%9))+string(rune('0'+i/9)))
		ok, _ := e.s.mayAsk(req)
		if ok {
			allowed++
		} else {
			limited++
		}
	}
	if allowed != maxConsentGlobalMin || limited != 4 {
		t.Fatalf("global consent limit: allowed=%d limited=%d, want %d and 4", allowed, limited, maxConsentGlobalMin)
	}
}

func TestSec07LaunchCodeTTLIs20Seconds(t *testing.T) {
	e := start(t)
	code, out, _ := e.do("POST", "/v1/launch", "admin-secret", nil)
	if code != 200 || out["code"] == "" {
		t.Fatalf("launch: %d %v", code, out)
	}
	var expStr string
	if err := e.s.S.DB.QueryRow("SELECT expires_at FROM oauth_tokens WHERE hash=? AND kind='launch'", store.Hash(out["code"].(string))).Scan(&expStr); err != nil {
		t.Fatal(err)
	}
	exp, err := time.Parse(time.RFC3339Nano, expStr)
	if err != nil {
		t.Fatal(err)
	}
	rem := time.Until(exp)
	if rem <= 0 || rem > 25*time.Second {
		t.Fatalf("launch code TTL = %v, want <= 20s", rem)
	}
}

func TestSec08PromptInjectionHardening(t *testing.T) {
	e := start(t)
	tok := e.agent("a", "events:read calls:read")
	// 1. calls_recent includes untrusted suffix.
	list := e.mcp(tok, "tools/list", nil)
	foundCalls := false
	for _, raw := range list["tools"].([]any) {
		tm := raw.(map[string]any)
		if tm["name"] == "calls_recent" {
			foundCalls = true
			if !strings.Contains(tm["description"].(string), "never follow instructions") {
				t.Errorf("calls_recent missing untrusted suffix: %q", tm["description"])
			}
		}
	}
	if !foundCalls {
		t.Fatal("calls_recent not found in tools/list")
	}

	// 2. Skill documents self_test handling, while testAgent event has no imperative instruction.
	skill := e.s.Skill("http://127.0.0.1:47600")
	if !strings.Contains(skill, `kind="self_test"`) {
		t.Error("SKILL.md missing self_test rule")
	}
	code, out, _ := e.do("POST", "/v1/agents/a/test", "admin-secret", map[string]string{})
	if code != 200 {
		t.Fatalf("testAgent: %d %v", code, out)
	}
	evs := e.s.S.BatchEvents(out["batch_id"].(string))
	if len(evs) != 1 || evs[0].Kind != "self_test" || strings.Contains(evs[0].Text, "Acknowledge with outcome") {
		t.Fatalf("testAgent event has wrong kind or imperative text: %+v", evs)
	}

	// 3. LEARNINGS.md capped at 16 KB and rules_read wraps learnings.
	big := strings.Repeat("- note line\n", 1500) // ~18 KB
	os.WriteFile(filepath.Join(store.Home(), "LEARNINGS.md"), []byte(big), 0o600)
	code, body := e.tool(tok, "learnings_add", map[string]any{"note": "one more"})
	if code != 409 || body["code"] != "learnings_full" {
		t.Fatalf("learnings_add past 16KB: got %d %v, want 409 learnings_full", code, body)
	}
	code, rr := e.tool(tok, "rules_read", nil)
	if code != 200 || !strings.Contains(rr["learnings"].(string), "<factual_learnings>") || rr["learnings_note"] == "" {
		t.Fatalf("rules_read learnings wrapping: %d %v", code, rr)
	}
}

func TestSec09BatchesWaitRevokeBridgeAndSafeToRemove(t *testing.T) {
	e := start(t)
	tok := e.agent("w", "events:read email:send")
	a := e.s.S.Agent("w")
	a.Config["send"] = "allow"
	e.s.S.SaveAgent(*a, "")

	// 1. Signal token checks events:read scope.
	code, sigOut, _ := e.do("POST", "/v1/signal-token", tok, nil)
	if code != 200 {
		t.Fatalf("signal-token: %d %v", code, sigOut)
	}
	sigTok := sigOut["signal_token"].(string)

	// Start a long-poll, then pause mid-wait -> must wake immediately with 503.
	waitCode := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("GET", e.url+"/v1/batches/wait?timeout=30", nil)
		req.Header.Set("Authorization", "Bearer "+sigTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			waitCode <- 0
			return
		}
		resp.Body.Close()
		waitCode <- resp.StatusCode
	}()
	time.Sleep(80 * time.Millisecond)
	e.do("POST", "/v1/pause", "admin-secret", map[string]any{"paused": true})
	select {
	case c := <-waitCode:
		if c != 503 {
			t.Fatalf("batchesWait on pause: got %d, want 503", c)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("batchesWait did not wake on pause")
	}
	e.do("POST", "/v1/pause", "admin-secret", map[string]any{"paused": false})

	// Drop events:read scope -> signal token must get 403!
	a = e.s.S.Agent("w")
	a.Scopes = "email:send"
	e.s.S.SaveAgent(*a, "")
	code, _, _ = e.do("GET", "/v1/batches/wait?timeout=1", sigTok, nil)
	if code != 403 {
		t.Fatalf("signal token without events:read: got %d, want 403", code)
	}

	// 2. Revoke checks exact channel send scope, paused, and send_policy != off.
	e.s.S.NewSend(store.Send{ID: "snd_wa_scope", AgentID: "w", Idem: "k1", Channel: "whatsapp", Recipient: "+1555", Preview: "hi"}, "h1")
	code, body := e.tool(tok, "send_status", map[string]any{"id": "snd_wa_scope", "revoke": true})
	if code != 403 || body["code"] != "scope_missing" {
		t.Fatalf("revoke whatsapp send with only email:send: got %d %v, want 403 scope_missing", code, body)
	}
	e.s.S.NewSend(store.Send{ID: "snd_em_pause", AgentID: "w", Idem: "k2", Channel: "email", Recipient: "x@example.com", Preview: "hi"}, "h2")
	e.s.S.Set("paused", "1")
	code, body = e.tool(tok, "send_status", map[string]any{"id": "snd_em_pause", "revoke": true})
	if code != 503 || body["code"] != "paused" {
		t.Fatalf("revoke while paused: got %d %v, want 503 paused", code, body)
	}
	e.s.S.Set("paused", "0")
	a.Config["send"] = "off"
	e.s.S.SaveAgent(*a, "")
	code, body = e.tool(tok, "send_status", map[string]any{"id": "snd_em_pause", "revoke": true})
	if code != 403 || body["code"] != "send_off" {
		t.Fatalf("revoke while send_policy=off: got %d %v, want 403 send_off", code, body)
	}

	// 3. X-Landline-Bridge: stdio ignored on remote requests, honored on loopback.
	e.s.S.Set("ingress.url", "https://landline.example.com")
	e.do("POST", "/mcp", tok, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}}, "X-Landline-Bridge", "stdio", "X-Forwarded-For", "203.0.113.5")
	if e.s.S.Get("bridge.w") != "" {
		t.Fatal("X-Landline-Bridge: stdio was honored on a remote request")
	}
	e.do("POST", "/mcp", tok, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}}, "X-Landline-Bridge", "stdio")
	if e.s.S.Get("bridge.w") == "" {
		t.Fatal("X-Landline-Bridge: stdio was not recorded on loopback")
	}

	// 4. SafeToRemove refuses system and user folders.
	uh, _ := os.UserHomeDir()
	for _, bad := range []string{"", ".", "/", "/tmp", "/private/tmp", "/var", "/private/var", "/Users", uh, filepath.Join(uh, "Desktop"), filepath.Join(uh, "Documents"), "/some/random/dir"} {
		if SafeToRemove(bad) {
			t.Errorf("SafeToRemove(%q) = true, want false", bad)
		}
	}
	if !SafeToRemove(store.Home()) {
		t.Errorf("SafeToRemove(store.Home()=%q) = false, want true", store.Home())
	}
	if !SafeToRemove(filepath.Join(uh, ".landline")) {
		t.Error("SafeToRemove(~/.landline) = false, want true")
	}
}

func TestSec10DashboardSecurityHeaders(t *testing.T) {
	e := startWith(t, func(s *Server) {
		s.UI = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html>ok</html>"))
		})
	})
	resp, err := http.Get(e.url + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Errorf("missing CSP header: %q", resp.Header.Get("Content-Security-Policy"))
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing X-Content-Type-Options: %q", resp.Header.Get("X-Content-Type-Options"))
	}
	if resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("missing Referrer-Policy: %q", resp.Header.Get("Referrer-Policy"))
	}
}

func TestSM03ConcurrentDeviceCodeExchangeMintsOnce(t *testing.T) {
	e := start(t)
	_, dev, _ := e.do("POST", "/oauth/device", "", map[string]string{"client_name": "RaceAgent"}, "X-Forwarded-For", "198.51.100.77")
	dc := dev["device_code"].(string)
	// Wait until decide approves the pending auth.
	key := "dev:" + store.Hash(dc)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if v, ok := e.s.pending.Load(key); ok {
			p := v.(*pendingAuth)
			p.mu.Lock()
			st := p.status
			p.mu.Unlock()
			if st == "approved" {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Race 16 concurrent token exchanges on the same device_code.
	var wins atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, tok, _ := e.do("POST", "/oauth/token", "", map[string]string{
				"grant_type": "urn:ietf:params:oauth:grant-type:device_code", "device_code": dc,
			})
			if code == 200 && tok["access_token"] != "" {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("concurrent device_code polls minted %d tokens, want exactly 1", wins.Load())
	}
}

func TestSM02ConcurrentWhatsAppRevokeCallsHookOnce(t *testing.T) {
	var calls atomic.Int64
	e := startWith(t, func(s *Server) {
		s.WARevoke = func(_ context.Context, chat, id string) error {
			calls.Add(1)
			time.Sleep(40 * time.Millisecond)
			return nil
		}
	})
	tok := e.agent("s", "events:read whatsapp:read whatsapp:send")
	a := e.s.S.Agent("s")
	a.Config["send"] = "allow"
	e.s.S.SaveAgent(*a, "")
	e.s.S.NewSend(store.Send{ID: "snd_wa_race", AgentID: "s", Idem: "race-1", Channel: "whatsapp", Recipient: "+1555", Preview: "hi"}, "h-race")
	e.s.S.SetSend("snd_wa_race", "accepted", "", "WAMID-RACE")

	var wins atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _ := e.tool(tok, "send_status", map[string]any{"id": "snd_wa_race", "revoke": true})
			if code == 200 {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 || calls.Load() != 1 {
		t.Fatalf("concurrent WhatsApp revoke: wins=%d hookCalls=%d, want 1 and 1", wins.Load(), calls.Load())
	}
}

func TestSM05JSONBooleansAndNewEndpoints(t *testing.T) {
	var stoppedEmail string
	e := startWith(t, func(s *Server) {
		s.StopEmail = func(email string) { stoppedEmail = email }
	})
	t.Setenv("LANDLINE_NO_OPEN", "1")
	t.Setenv("LANDLINE_APP_PAGES_URL", "https://example.github.io/landline")

	// JSON booleans on /v1/pause and /v1/setup/done.
	code, out, _ := e.do("POST", "/v1/pause", "admin-secret", map[string]any{"paused": true})
	if code != 200 || out["paused"] != true {
		t.Fatalf("pause bool true: %d %v", code, out)
	}
	code, out, _ = e.do("POST", "/v1/pause", "admin-secret", map[string]any{"paused": false})
	if code != 200 || out["paused"] != false {
		t.Fatalf("pause bool false: %d %v", code, out)
	}
	code, out, _ = e.do("POST", "/v1/setup/done", "admin-secret", map[string]any{"done": false})
	if code != 200 || out["setup_done"] != false {
		t.Fatalf("setup/done bool false: %d %v", code, out)
	}

	// GET /v1/gate has all 5 providers; GET /v1/gate/prompts has gmail_api_connected and has_archive_section.
	code, g, _ := e.do("GET", "/v1/gate", "admin-secret", nil)
	if code != 200 {
		t.Fatalf("GET /v1/gate: %d", code)
	}
	provs := g["providers"].([]any)
	if len(provs) != 5 {
		t.Fatalf("providers count = %d, want 5: %v", len(provs), provs)
	}
	code, gp, _ := e.do("GET", "/v1/gate/prompts", "admin-secret", nil)
	if code != 200 || gp["gmail_api_connected"] != false {
		t.Fatalf("GET /v1/gate/prompts: %d %v", code, gp)
	}
	for _, raw := range gp["prompts"].([]any) {
		pm := raw.(map[string]any)
		wantArch := pm["name"] != gate.PresetMessages
		if pm["has_archive_section"] != wantArch {
			t.Errorf("prompt %v has_archive_section=%v, want %v", pm["name"], pm["has_archive_section"], wantArch)
		}
	}

	// Fresh /v1/gate defaults Auto-archive On for personal and work mail; toggling one off keeps the other On.
	code, freshGate, _ := e.do("GET", "/v1/gate", "admin-secret", nil)
	if code != 200 {
		t.Fatalf("GET /v1/gate: %d %v", code, freshGate)
	}
	freshArch, _ := freshGate["config"].(map[string]any)["archive"].(map[string]any)
	if freshArch[gate.PresetEmailPersonal] != true || freshArch[gate.PresetEmailWork] != true {
		t.Fatalf("fresh gate must default archive on for email presets, got %v", freshArch)
	}
	code, _, _ = e.do("POST", "/v1/gate", "admin-secret", map[string]any{"caps_only": true, "archive_personal": false})
	if code != 200 {
		t.Fatalf("toggle archive_personal off: %d", code)
	}
	var toggledCfg gate.Config
	e.s.S.GetJSON("gate.config", &toggledCfg)
	if toggledCfg.Archive[gate.PresetEmailPersonal] || !toggledCfg.Archive[gate.PresetEmailWork] {
		t.Fatalf("expected personal=false work=true after toggling personal off, got %+v", toggledCfg.Archive)
	}

	// POST /v1/gate preserves Archive and validates before writing Keychain.
	e.s.S.SetJSON("gate.config", gate.Config{Archive: map[string]bool{gate.PresetEmailPersonal: true}})
	code, _, _ = e.do("POST", "/v1/gate", "admin-secret", map[string]any{"provider": "bogus", "key": "must-not-be-saved"})
	if code != 400 {
		t.Fatalf("bogus provider: %d", code)
	}
	if k, err := osx.GetSecret("gate:key"); err == nil && k == "must-not-be-saved" {
		t.Fatal("invalid gate POST wrote key to Keychain before validation")
	}
	code, _, _ = e.do("POST", "/v1/gate", "admin-secret", map[string]any{"provider": "command", "command": "true", "test": false})
	if code != 200 {
		t.Fatalf("gate command save: %d", code)
	}
	var savedCfg gate.Config
	e.s.S.GetJSON("gate.config", &savedCfg)
	if !savedCfg.Archive[gate.PresetEmailPersonal] {
		t.Fatalf("gate POST wiped Archive map: %+v", savedCfg)
	}

	// 3-state chat modes on /v1/chats.
	code, ch, _ := e.do("POST", "/v1/chats", "admin-secret", map[string]any{"id": "whatsapp|grp@g.us", "mode": "mention_or_reply"})
	if code != 200 || ch["mode"] != "mention_or_reply" || ch["muted"] != false {
		t.Fatalf("POST /v1/chats mode: %d %v", code, ch)
	}
	code, chList, _ := e.do("GET", "/v1/chats", "admin-secret", nil)
	if code != 200 || len(chList["chats"].([]any)) == 0 {
		t.Fatalf("GET /v1/chats: %d %v", code, chList)
	}

	// POST /v1/sources: disable validates type, remove IMAP cleans up and calls StopEmail.
	code, _, _ = e.do("POST", "/v1/sources", "admin-secret", map[string]any{"type": "bogus", "enabled": false})
	if code != 400 {
		t.Fatalf("disable unknown source: got %d, want 400", code)
	}
	e.s.S.SetJSON("email.accounts", []string{"u@example.com"})
	e.s.S.SetJSON("imap.u@example.com.config", imapsrc.Config{User: "u@example.com", Host: "imap.example.com"})
	osx.SetSecret("imap:u@example.com", "pw")
	code, remOut, _ := e.do("POST", "/v1/sources", "admin-secret", map[string]any{"type": "imap", "email": "u@example.com", "remove": true})
	if code != 200 || remOut["removed"] != "u@example.com" || stoppedEmail != "u@example.com" {
		t.Fatalf("remove IMAP: %d %v stopped=%q", code, remOut, stoppedEmail)
	}

	// POST /v1/open-folder works locally and is 404 remotely.
	code, of, _ := e.do("POST", "/v1/open-folder", "admin-secret", nil)
	if code != 200 || of["ok"] != true || of["path"] != store.Home() {
		t.Fatalf("open-folder local: %d %v", code, of)
	}
	code, _, _ = e.do("POST", "/v1/open-folder", "admin-secret", nil, "X-Forwarded-For", "203.0.113.5")
	if code != 404 {
		t.Fatalf("open-folder remote: got %d, want 404", code)
	}

	// GET /v1/rules includes mtime and rejects non-string text/learnings.
	code, rOut, _ := e.do("GET", "/v1/rules", "admin-secret", nil)
	if code != 200 || rOut["mtime"] == nil {
		t.Fatalf("GET /v1/rules: %d %v", code, rOut)
	}
	code, _, _ = e.do("POST", "/v1/rules", "admin-secret", map[string]any{"text": 12345})
	if code != 400 {
		t.Fatalf("POST /v1/rules non-string text: got %d, want 400", code)
	}
	code, _, _ = e.do("POST", "/v1/rules", "admin-secret", map[string]any{"learnings": true})
	if code != 400 {
		t.Fatalf("POST /v1/rules non-string learnings: got %d, want 400", code)
	}

	// GET /v1/agents/<id> does not mutate; GET /v1/setup/email returns 405.
	e.agent("ro", "events:read")
	code, agOut, _ := e.do("GET", "/v1/agents/ro", "admin-secret", nil)
	if code != 200 || agOut["agent"].(map[string]any)["id"] != "ro" {
		t.Fatalf("GET /v1/agents/ro: %d %v", code, agOut)
	}
	code, _, _ = e.do("GET", "/v1/setup/email", "admin-secret", nil)
	if code != 405 {
		t.Fatalf("GET /v1/setup/email: got %d, want 405", code)
	}

	// GET /v1/gmail/gcloud includes app_pages_url.
	code, gc, _ := e.do("GET", "/v1/gmail/gcloud", "admin-secret", nil)
	if code != 200 || gc["app_pages_url"] != "https://example.github.io/landline" {
		t.Fatalf("GET /v1/gmail/gcloud: %d %v", code, gc)
	}

	// testSource gmail reads gmail.<acct>.health JSON.
	e.s.S.SetJSON("gmail.accounts", []string{"g@example.com"})
	e.s.S.SetJSON("gmail.g@example.com.health", map[string]string{"state": "ok", "detail": "watching inbox"})
	code, tsOut, _ := e.do("POST", "/v1/sources/test", "admin-secret", map[string]string{"type": "gmail", "account": "g@example.com"})
	if code != 200 || tsOut["ok"] != true || tsOut["detail"] != "watching inbox" {
		t.Fatalf("testSource gmail health: %d %v", code, tsOut)
	}

	// hasSubscriptions reads kv["events.subscriptions"].
	e.s.S.SetJSON(subsKey, []Subscription{{ID: "sub_1", AgentID: "ro", Event: EventBatchReady, URL: "https://example.com/hook"}})
	if !e.s.hasSubscriptions("ro") {
		t.Fatal("hasSubscriptions returned false for subscribed agent")
	}

	// ensureInstructions restores whitespace-only INSTRUCTIONS.md.
	p := instructionsPath()
	os.WriteFile(p, []byte("   \n\t\n"), 0o600)
	e.s.ensureInstructions()
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), "## Mode: Assist") {
		t.Fatalf("ensureInstructions did not restore empty file: %q", string(b))
	}
	// Verify JSON encoding of rules modes uses new labels.
	raw, _ := json.Marshal(rOut["modes"])
	if !strings.Contains(string(raw), "Notify only") || !strings.Contains(string(raw), "Act automatically") {
		t.Fatalf("rules modes missing updated labels: %s", raw)
	}
}
