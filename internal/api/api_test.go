package api

// These tests start the real HTTP handler on a real store and act as clients over real HTTP.
// They cover the attacks found in the audit. Nothing is replaced by a fake.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/delty/landline/internal/contacts"
	"github.com/delty/landline/internal/core"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

type env struct {
	t   *testing.T
	s   *Server
	url string
}

func start(t *testing.T) *env { return startWith(t, nil) }

// startWith lets a test set the optional hooks of the server before the first request.
func startWith(t *testing.T, prepare func(*Server)) *env {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest")
	t.Setenv("LANDLINE_TEST_CONSENT", "Allow,Send")
	// A test never reads the user's own Messages, contacts or call stores: each override points at a fixture
	// the test made before, or at a path with nothing in it.
	for _, k := range []string{"LANDLINE_CHAT_DB", "LANDLINE_CALLS_DB", "LANDLINE_VOICEMAIL_DB", "LANDLINE_ADDRESSBOOK_DIR"} {
		if os.Getenv(k) == "" {
			t.Setenv(k, filepath.Join(t.TempDir(), "none"))
		}
	}
	// Removing an agent also removes Landline from the agent's own program. A test never does that in the
	// user's real ~/.codex, ~/.claude, ~/.gemini or Claude desktop config.
	if os.Getenv("LANDLINE_AGENT_HOME") == "" {
		t.Setenv("LANDLINE_AGENT_HOME", t.TempDir())
	}
	if os.Getenv("LANDLINE_CLAUDE_DESKTOP_CONFIG") == "" {
		t.Setenv("LANDLINE_CLAUDE_DESKTOP_CONFIG", filepath.Join(t.TempDir(), "claude_desktop_config.json"))
	}
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{S: st, P: core.NewPipeline(st), Admin: "admin-secret", Start: time.Now(), Book: &contacts.Book{}}
	if prepare != nil {
		prepare(srv)
	}
	ts := httptest.NewServer(srv.Handler())
	srv.Addr = strings.TrimPrefix(ts.URL, "http://")
	t.Cleanup(func() { ts.Close(); st.DB.Close() })
	return &env{t, srv, ts.URL}
}

func (e *env) agent(id, scopes string) string {
	token := NewToken()
	e.s.S.SaveAgent(store.Agent{ID: id, Kind: "local", Name: id, Scopes: scopes, Config: map[string]string{}}, store.Hash(token))
	return token
}

func (e *env) do(method, path, token string, body any, headers ...string) (int, map[string]any, http.Header) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.url+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		if headers[i] == "Host" {
			req.Host = headers[i+1]
		} else {
			req.Header.Set(headers[i], headers[i+1])
		}
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	b, _ := io.ReadAll(resp.Body)
	json.Unmarshal(b, &out)
	return resp.StatusCode, out, resp.Header
}

func (e *env) publish(source, text string) {
	if _, err := e.s.P.Publish(&store.Event{Source: source, Kind: "message", Actor: "x@example.com", Text: text}); err != nil {
		e.t.Fatal(err)
	}
}

func TestEventsNeedScopeAndFilterBySource(t *testing.T) {
	e := start(t)
	e.publish("imessage", "private text CANARY-1")
	e.publish("email", "private mail CANARY-2")
	e.publish("doorbell", "ring")
	contactsOnly := e.agent("c", "contacts:read")
	if code, body, _ := e.do("GET", "/v1/events?cursor=0", contactsOnly, nil); code != 403 || body["code"] != "scope_missing" {
		t.Fatalf("an agent with only contacts:read listed events: %d %v", code, body)
	}
	mailOnly := e.agent("m", "events:read email:read")
	_, body, _ := e.do("GET", "/v1/events?cursor=0", mailOnly, nil)
	raw, _ := json.Marshal(body)
	if strings.Contains(string(raw), "CANARY-1") || !strings.Contains(string(raw), "CANARY-2") {
		t.Fatalf("source filter is wrong: %s", raw)
	}
	for _, tool := range []string{"events_since", "search"} {
		_, body, _ := e.do("POST", "/v1/tools/"+tool, mailOnly, map[string]any{"query": "private", "cursor": 0})
		raw, _ := json.Marshal(body)
		if strings.Contains(string(raw), "CANARY-1") {
			t.Fatalf("%s leaked a source the agent has no scope for", tool)
		}
	}
}

func TestToolStatusCodes(t *testing.T) {
	e := start(t)
	tok := e.agent("a", "events:read")
	cases := []struct {
		tool string
		args map[string]any
		want int
		code string
	}{
		{"nope", nil, 404, "unknown_tool"},
		{"contacts_search", map[string]any{"query": "a"}, 403, "scope_missing"},
		{"messages_search", map[string]any{"query": "a"}, 403, "scope_missing"},
		{"message_send", map[string]any{"to": "+15555550100", "text": "x", "idempotency_key": "k"}, 403, "scope_missing"},
		{"batch_ack", map[string]any{"batch_id": "nope", "outcome": "no_action"}, 400, "invalid_request"},
	}
	for _, c := range cases {
		code, body, _ := e.do("POST", "/v1/tools/"+c.tool, tok, c.args)
		if code != c.want || body["code"] != c.code || body["fix"] == nil {
			t.Errorf("%s: got %d %v, want %d %s with a fix line", c.tool, code, body, c.want, c.code)
		}
	}
	if code, _, h := e.do("POST", "/v1/tools/whoami", "", nil); code != 401 || !strings.Contains(h.Get("WWW-Authenticate"), "resource_metadata=") {
		t.Errorf("no token: %d %q", code, h.Get("WWW-Authenticate"))
	}
}

func TestToolsListHidesWhatTheAgentMayNotCall(t *testing.T) {
	e := start(t)
	tok := e.agent("reader", "events:read contacts:read")
	_, body, _ := e.do("POST", "/mcp", tok, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	raw, _ := json.Marshal(body)
	for _, hidden := range []string{"message_send", "email_send", "messages_search", "conversation_read", "calls_recent", "send_status"} {
		if strings.Contains(string(raw), `"name":"`+hidden+`"`) {
			t.Errorf("%s is listed for an agent that may not call it", hidden)
		}
	}
	sender := e.agent("sender", "events:read messages:read messages:send")
	_, body, _ = e.do("POST", "/mcp", sender, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	for _, tl := range body["result"].(map[string]any)["tools"].([]any) {
		m := tl.(map[string]any)
		ann := m["annotations"].(map[string]any)
		if m["name"] == "message_send" && (ann["destructiveHint"] != true || ann["readOnlyHint"] != false) {
			t.Errorf("message_send must be marked destructive: %v", ann)
		}
		if m["name"] == "whoami" && ann["readOnlyHint"] != true {
			t.Errorf("whoami must be read-only: %v", ann)
		}
	}
	if code, body, _ := e.do("POST", "/mcp", tok, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "server/discover"}); code != 200 || body["error"] == nil {
		t.Errorf("server/discover must answer method-not-found (ChatGPT stops on an empty success): %d %v", code, body)
	}
}

func TestSendControls(t *testing.T) {
	e := start(t)
	tok := e.agent("s", "events:read whatsapp:read whatsapp:send")
	send := func(key, to, text string) (int, map[string]any) {
		c, b, _ := e.do("POST", "/v1/tools/message_send", tok, map[string]any{"to": to, "text": text, "channel": "whatsapp", "idempotency_key": key})
		return c, b
	}
	if c, b := send("k1", "+15555550100", "hello"); c != 403 || b["code"] != "send_off" {
		t.Fatalf("policy off: %d %v", c, b)
	}
	a := e.s.S.Agent("s")
	a.Config["send"] = "allow"
	e.s.S.SaveAgent(*a, "")
	// WhatsApp is not linked in this test, so the send fails before anything leaves: state "failed", HTTP 502.
	if c, b := send("k2", "+15555550100", "hello"); c != 502 || b["code"] != "send_failed" {
		t.Fatalf("unlinked channel: %d %v", c, b)
	}
	if c, b := send("k2", "+15555550199", "another message"); c != 409 || b["code"] != "idempotency_conflict" {
		t.Fatalf("same key, different message: %d %v", c, b)
	}
	if c, b := send("k3", "+15555550100", "x\ny"); c == 409 || b["code"] == "idempotency_conflict" {
		t.Fatalf("unexpected conflict: %d %v", c, b)
	}
	if c, b, _ := e.do("POST", "/v1/tools/message_send", tok, map[string]any{"to": "a\r\nBcc: x", "text": "t", "channel": "whatsapp", "idempotency_key": "k4"}); c != 400 {
		t.Fatalf("a line break in the recipient must be refused: %d %v", c, b)
	}
	if c, b, _ := e.do("POST", "/v1/tools/message_send", tok, map[string]any{"to": "x", "text": "t", "channel": "fax", "idempotency_key": "k5"}); c != 400 || b["code"] != "invalid_channel" {
		t.Fatalf("unknown channel: %d %v", c, b)
	}
	e.s.S.Set("paused", "1")
	if c, b := send("k6", "+15555550100", "hello"); c != 503 || b["code"] != "paused" {
		t.Fatalf("paused: %d %v", c, b)
	}
}

func TestPauseStopsWakesAndTokens(t *testing.T) {
	e := start(t)
	var woken atomic.Int64
	e.s.P.Adapters["probe"] = adapterFunc(func() { woken.Add(1) })
	e.s.P.Quiet, e.s.P.MaxWait = 0, 0
	e.s.S.SaveAgent(store.Agent{ID: "w", Kind: "probe", Name: "w", Scopes: core.ReadScopes, Config: map[string]string{}}, store.Hash("t"))
	e.s.S.Set("paused", "1")
	e.publish("doorbell", "ring one")
	for i := 0; i < 5; i++ {
		e.s.P.Tick()
		time.Sleep(20 * time.Millisecond)
	}
	if woken.Load() != 0 {
		t.Fatal("a paused Landline woke an agent")
	}
	if code, _, _ := e.do("POST", "/oauth/token", "", map[string]string{"grant_type": "refresh_token", "refresh_token": "x"}); code != 503 {
		t.Fatalf("a paused Landline must not issue tokens: %d", code)
	}
	e.s.S.Set("paused", "0")
	for i := 0; i < 50 && woken.Load() == 0; i++ {
		e.s.P.Tick()
		time.Sleep(20 * time.Millisecond)
	}
	if woken.Load() != 1 {
		t.Fatalf("after resume the saved event must wake the agent once, got %d", woken.Load())
	}
}

type adapterFunc func()

func (f adapterFunc) Deliver(store.Agent, store.Batch, []store.Event) error { f(); return nil }

func TestOutsideGuard(t *testing.T) {
	e := start(t)
	fwd := []string{"X-Forwarded-For", "203.0.113.9"}
	for _, path := range []string{"/", "/v1/status", "/v1/agents", "/v1/pause", "/v1/logs", "/v1/launch", "/v1/sends", "/v1/ingress", "/v1/gate", "/v1/sources", "/v1/setup/detect"} {
		if code, _, _ := e.do("GET", path, "admin-secret", nil, fwd...); code != 404 && code != 403 {
			t.Errorf("%s answered %d to a request from outside with the admin token", path, code)
		}
	}
	if code, _, _ := e.do("GET", "/v1/events", "admin-secret", nil, fwd...); code != 403 {
		t.Errorf("the admin token worked from outside: %d", code)
	}
	if code, _, _ := e.do("GET", "/healthz", "", nil, "Host", "evil.example"); code != 421 {
		t.Errorf("unknown Host: %d", code)
	}
	if code, _, _ := e.do("GET", "/healthz", "", nil, "Origin", "https://evil.example"); code != 403 {
		t.Errorf("cross-origin: %d", code)
	}
	e.s.S.Set("ingress.url", "https://landline.example.com")
	_, meta, _ := e.do("GET", "/.well-known/oauth-authorization-server", "", nil, fwd...)
	if meta["issuer"] != "https://landline.example.com" {
		t.Errorf("metadata for a proxied request names %v, not the public address", meta["issuer"])
	}
}

func TestMetadataFetchCannotReachPrivateAddresses(t *testing.T) {
	for ip, want := range map[string]bool{"127.0.0.1": false, "10.0.0.5": false, "192.168.1.1": false, "172.16.0.1": false, "100.64.0.54": false,
		"100.64.0.1": false, "169.254.169.254": false, "0.0.0.0": false, "::1": false, "fe80::1": false, "fd00::1": false, "224.0.0.1": false,
		"8.8.8.8": true, "1.1.1.1": true, "2606:4700:4700::1111": true} {
		if publicIP(net.ParseIP(ip)) != want {
			t.Errorf("publicIP(%s) = %v, want %v", ip, !want, want)
		}
	}
	// A real TLS server on loopback: the dial itself must be refused, whatever DNS said.
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer target.Close()
	if _, err := metadataClient.Get(target.URL); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("a fetch to loopback was not refused at dial time: %v", err)
	}
	e := start(t)
	for _, id := range []string{target.URL + "/client.json", "http://example.com/client.json", "https://127.0.0.1/c.json", "https://localhost/c.json", "file:///etc/passwd", "https://169.254.169.254/latest"} {
		if _, err := e.s.client(id); err == nil {
			t.Errorf("client id %s was accepted", id)
		}
	}
}

func TestClientNamesCannotSpoofTheDialog(t *testing.T) {
	got := cleanName("Good App\n\nRead: nothing.\n\nApprove only‮ if\tyou " + strings.Repeat("x", 200))
	if strings.ContainsAny(got, "\n\r\t‮") || len([]rune(got)) > 60 {
		t.Fatalf("name not cleaned: %q", got)
	}
	e := start(t)
	_, reg, _ := e.do("POST", "/oauth/register", "", map[string]any{"client_name": "A\nB\r\nC", "redirect_uris": []string{"https://example.com/cb"}})
	if strings.ContainsAny(reg["client_name"].(string), "\r\n") {
		t.Fatalf("registered name keeps line breaks: %q", reg["client_name"])
	}
}

func TestConsentRequestsAreLimited(t *testing.T) {
	e := start(t)
	t.Setenv("LANDLINE_TEST_CONSENT", "hang") // the dialog stays open, as it does when nobody is at the Mac
	codes := map[int]int{}
	for i := 0; i < 12; i++ {
		code, _, _ := e.do("POST", "/oauth/device", "", map[string]string{"client_name": "Flood"}, "X-Forwarded-For", "198.51.100."+string(rune('1'+i%9)))
		codes[code]++
	}
	if codes[200] > maxPending+1 || codes[429] == 0 {
		t.Fatalf("12 unanswered pairing requests: %v (at most %d may wait)", codes, maxPending)
	}
	one := map[int]int{}
	for i := 0; i < 8; i++ {
		code, _, _ := e.do("POST", "/oauth/device", "", map[string]string{"client_name": "One address"}, "X-Forwarded-For", "198.51.100.200")
		one[code]++
	}
	if one[200] > 4 {
		t.Fatalf("one address opened %d dialogs in a minute", one[200])
	}
}

func TestDevicePairingsNeverShareAnAgent(t *testing.T) {
	e := start(t)
	ids := map[string]bool{}
	for i := 0; i < 2; i++ {
		_, dev, _ := e.do("POST", "/oauth/device", "", map[string]string{"client_name": "Muse"}, "X-Forwarded-For", "198.51.100.3"+string(rune('0'+i)))
		var tok map[string]any
		for j := 0; j < 100; j++ {
			var code int
			code, tok, _ = e.do("POST", "/oauth/token", "", map[string]string{"grant_type": "urn:ietf:params:oauth:grant-type:device_code", "device_code": dev["device_code"].(string)})
			if code == 200 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		_, who, _ := e.do("POST", "/v1/tools/whoami", tok["access_token"].(string), nil)
		ids[who["agent"].(string)] = true
	}
	if len(ids) != 2 {
		t.Fatalf("two devices named Muse share an agent: %v", ids)
	}
}

func TestRefreshRotationReplayAndScopes(t *testing.T) {
	e := start(t)
	e.s.S.SaveAgent(store.Agent{ID: "g", Kind: "cloud", Name: "g", Scopes: "events:read contacts:read", Config: map[string]string{}}, store.Hash("unused"))
	e.s.S.PutToken("r1", store.OAuthToken{Kind: "refresh", AgentID: "g", ClientID: "c1", Scopes: "events:read", Family: "f1"}, time.Hour)
	// the agent gains a send scope later; an old read-only refresh token must not pick it up
	a := e.s.S.Agent("g")
	a.Scopes += " messages:send"
	e.s.S.SaveAgent(*a, "")
	var ok atomic.Int64
	var mu sync.Mutex
	var next string
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, body, _ := e.do("POST", "/oauth/token", "", map[string]string{"grant_type": "refresh_token", "refresh_token": "r1", "client_id": "c1"})
			if code == 200 {
				ok.Add(1)
				mu.Lock()
				next = body["refresh_token"].(string)
				if body["scope"] != "events:read" {
					t.Errorf("refresh widened the scope to %q", body["scope"])
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok.Load() > 1 { // one may win; if a replay is seen before the winner finishes, nobody wins and the grant ends
		t.Fatalf("24 concurrent uses of one refresh token: %d succeeded, want at most 1", ok.Load())
	}
	// The replays above revoked the family, so even the new token is dead: a leak ends the grant.
	if code, _, _ := e.do("POST", "/oauth/token", "", map[string]string{"grant_type": "refresh_token", "refresh_token": firstNonEmpty(next, "none")}); code != 400 {
		t.Fatalf("after a replay the whole grant must be revoked, got %d", code)
	}
	e.s.S.PutToken("r2", store.OAuthToken{Kind: "refresh", AgentID: "g", ClientID: "c1", Scopes: "events:read", Family: "f2"}, time.Hour)
	if code, _, _ := e.do("POST", "/oauth/token", "", map[string]string{"grant_type": "refresh_token", "refresh_token": "r2", "client_id": "other"}); code != 400 {
		t.Fatalf("another client used a refresh token: %d", code)
	}
}

func TestLaunchCodeIsSingleUseAndLocal(t *testing.T) {
	e := start(t)
	_, l, _ := e.do("POST", "/v1/launch", "admin-secret", nil)
	code := l["code"].(string)
	if c, _, _ := e.do("POST", "/v1/launch", "", map[string]string{"code": code}, "X-Forwarded-For", "203.0.113.9"); c != 404 {
		t.Fatalf("a launch code worked from outside: %d", c)
	}
	if c, b, _ := e.do("POST", "/v1/launch", "", map[string]string{"code": code}); c != 200 || b["key"] != "admin-secret" {
		t.Fatalf("first use: %d", c)
	}
	if c, _, _ := e.do("POST", "/v1/launch", "", map[string]string{"code": code}); c != 401 {
		t.Fatalf("second use: %d", c)
	}
}

func TestLogsNeverHoldContentOrTokens(t *testing.T) {
	e := start(t)
	tok := e.agent("a", core.ReadScopes)
	e.publish("imessage", "BODY-CANARY-7731 meet me at 5")
	e.do("POST", "/v1/tools/search", tok, map[string]any{"query": "BODY-CANARY-7731"})
	e.do("GET", "/v1/events?cursor=0&secret=QUERY-CANARY", tok, nil, "X-Forwarded-For", "203.0.113.9")
	e.do("POST", "/oauth/token", "", map[string]string{"grant_type": "authorization_code", "code": "CODE-CANARY"})
	raw, _ := json.Marshal(e.s.S.Logs(0, 500, ""))
	for _, canary := range []string{"BODY-CANARY-7731", tok, "QUERY-CANARY", "CODE-CANARY", "admin-secret"} {
		if strings.Contains(string(raw), canary) {
			t.Errorf("the log holds %q", canary)
		}
	}
}

func TestAliasesCodesAndAccountChoice(t *testing.T) {
	e := start(t)
	tok := e.agent("a", "events:read email:read email:send")
	if code, body, _ := e.do("POST", "/v1/tools/read_batch", tok, map[string]any{"batch_id": "nope"}); code != 400 || !strings.Contains(body["error"].(string), "unknown batch") {
		t.Errorf("read_batch must be an alias of batch_read: %d %v", code, body)
	}
	if code, body, _ := e.do("POST", "/v1/tools/ack", tok, map[string]any{"batch_id": "nope", "outcome": "no_action"}); code != 400 || !strings.Contains(body["error"].(string), "unknown batch") {
		t.Errorf("ack must be an alias of batch_ack: %d %v", code, body)
	}
	// A bucket of the old design is ignored, the tool codes_recent is gone, and a search finds the mail.
	if _, err := e.s.P.Publish(&store.Event{Source: "email", Kind: "message", Bucket: "codes", Actor: "x@example.com", Text: "Your verification code is 482913"}); err != nil {
		t.Fatal(err)
	}
	if evs := e.s.S.EventsSince(0, 10); len(evs) != 1 || evs[0].Bucket != "people" {
		t.Errorf("buckets: %+v", evs)
	}
	if code, _, _ := e.do("POST", "/v1/tools/codes_recent", tok, nil); code != 404 {
		t.Errorf("codes_recent must be gone: %d", code)
	}
	_, body, _ := e.do("POST", "/v1/tools/search", tok, map[string]any{"query": "482913"})
	if raw, _ := json.Marshal(body); !strings.Contains(string(raw), "482913") {
		t.Errorf("a search did not find the mail: %s", raw)
	}
	e.s.S.SetJSON("email.accounts", []string{"one@example.com", "two@example.com"})
	if code, body, _ := e.do("POST", "/v1/tools/email_search", tok, map[string]any{"query": "x"}); code != 400 || body["code"] != "account_required" || !strings.Contains(body["fix"].(string), "two@example.com") {
		t.Errorf("two mailboxes and no account: %d %v", code, body)
	}
}

func TestTokenEndpointReadsFormOrJSONWhateverTheHeaderSays(t *testing.T) {
	e := start(t)
	post := func(contentType, body string) int {
		req, _ := http.NewRequest("POST", e.url+"/oauth/token", strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		if out["error"] == "unsupported_grant_type" {
			return -1 // the grant type was not even read
		}
		return resp.StatusCode
	}
	for _, c := range [][2]string{
		{"application/x-www-form-urlencoded", `{"grant_type":"refresh_token","refresh_token":"x"}`}, // Python urllib default header with a JSON body
		{"application/json", `{"grant_type":"refresh_token","refresh_token":"x"}`},
		{"application/x-www-form-urlencoded", "grant_type=refresh_token&refresh_token=x"},
		{"text/plain", "grant_type=refresh_token&refresh_token=x"},
	} {
		if got := post(c[0], c[1]); got != 400 {
			t.Errorf("header %q body %q: the grant type was not understood (%d)", c[0], c[1], got)
		}
	}
}

// ---- admin token in the Keychain ----

func TestAdminTokenMovesFromTheFileToTheKeychain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LANDLINE_HOME", home)
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-c")
	t.Setenv("LANDLINE_ADMIN_TOKEN_FILE", "")
	osx.DeleteSecret("admin")
	t.Cleanup(func() { osx.DeleteSecret("admin") })
	file := filepath.Join(home, "admin.token")
	old := strings.Repeat("ab", 32)
	if err := os.WriteFile(file, []byte(old+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := AdminToken(); got != old {
		t.Fatalf("the token changed during the move: %d characters", len(got))
	}
	if inKeychain, err := osx.GetSecret("admin"); err != nil || inKeychain != old {
		t.Fatalf("the file's token is not in the Keychain: %v", err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("the token file is still there after the move")
	}
	// The value is cached: a second call needs no Keychain read (the item is gone here, the answer stays).
	osx.DeleteSecret("admin")
	if AdminToken() != old {
		t.Fatal("the second call did not use the cached value")
	}
	// A new home has nothing: a token is made, stored in the Keychain only.
	home2 := t.TempDir()
	t.Setenv("LANDLINE_HOME", home2)
	fresh := AdminToken()
	if len(fresh) != 64 || fresh == old {
		t.Fatalf("a new token has %d characters", len(fresh))
	}
	if inKeychain, _ := osx.GetSecret("admin"); inKeychain != fresh {
		t.Fatal("the new token is not in the Keychain")
	}
	if _, err := os.Stat(filepath.Join(home2, "admin.token")); !os.IsNotExist(err) {
		t.Fatal("a token file was written without LANDLINE_ADMIN_TOKEN_FILE=1")
	}
	// The Keychain wins over a stale file, and the stale file is removed.
	home3 := t.TempDir()
	t.Setenv("LANDLINE_HOME", home3)
	os.WriteFile(filepath.Join(home3, "admin.token"), []byte(strings.Repeat("cd", 32)), 0o600)
	if AdminToken() != fresh {
		t.Fatal("a file replaced the Keychain token")
	}
	if _, err := os.Stat(filepath.Join(home3, "admin.token")); !os.IsNotExist(err) {
		t.Fatal("a stale token file was kept")
	}
	// For scripts: with the variable set, the file is written too (mode 600) and holds the Keychain's value.
	home4 := t.TempDir()
	t.Setenv("LANDLINE_HOME", home4)
	t.Setenv("LANDLINE_ADMIN_TOKEN_FILE", "1")
	if AdminToken() != fresh {
		t.Fatal("the token changed when the file was asked for")
	}
	b, err := os.ReadFile(filepath.Join(home4, "admin.token"))
	st, _ := os.Stat(filepath.Join(home4, "admin.token"))
	if err != nil || strings.TrimSpace(string(b)) != fresh || st.Mode().Perm() != 0o600 {
		t.Fatalf("the script file is wrong: %v", err)
	}
}

// ---- proxy secret ----

// direct calls the real handler with a chosen peer address, which a loopback test client cannot have.
func (e *env) direct(remoteAddr, path, token string, headers ...string) int {
	req := httptest.NewRequest("GET", "http://"+e.s.Addr+path, nil)
	req.RemoteAddr = remoteAddr
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func TestProxySecretAndPeerAddressDecideWhatIsRemote(t *testing.T) {
	e := start(t)
	secret := "proxy-secret-0123456789abcdef"
	hdr := []string{"Landline-Proxy-Secret", secret}
	// No secret set: the header means nothing, a loopback request is local.
	if code, _, _ := e.do("GET", "/v1/status", "admin-secret", nil, hdr...); code != 200 {
		t.Fatalf("with no secret set the header must be ignored: %d", code)
	}
	if code, body, _ := e.do("POST", "/v1/ingress", "admin-secret", map[string]string{"provider": "manual", "hostname": "landline.example.com", "proxy_secret": "short"}); code != 400 || body["fix"] == nil {
		t.Fatalf("a short secret must be refused with a fix line: %d %v", code, body)
	}
	code, body, _ := e.do("POST", "/v1/ingress", "admin-secret", map[string]string{"provider": "manual", "hostname": "landline.example.com", "proxy_secret": secret})
	raw, _ := json.Marshal(body)
	if code != 200 || body["proxy_secret_set"] != true || strings.Contains(string(raw), secret) {
		t.Fatalf("set the secret: %d, set=%v, value shown=%v", code, body["proxy_secret_set"], strings.Contains(string(raw), secret))
	}
	_, body, _ = e.do("GET", "/v1/ingress", "admin-secret", nil)
	raw, _ = json.Marshal(body)
	if body["proxy_secret_set"] != true || strings.Contains(string(raw), secret) || body["config"].(map[string]any)["provider"] != "manual" {
		t.Fatalf("GET /v1/ingress: %s", raw)
	}
	e.s.S.Set("ingress.url", "https://landline.example.com")
	tok := e.agent("a", "events:read")
	cases := []struct {
		name    string
		headers []string
		status  int // GET /v1/status with the admin token: 200 local, 404 remote
		events  int // GET /v1/events with the admin token: 200 local, 403 remote
	}{
		{"no header, loopback peer", nil, 200, 200},
		{"the secret", hdr, 404, 403},
		{"a wrong value in the header", []string{"Landline-Proxy-Secret", "guess"}, 404, 403},
		{"a forwarding header", []string{"X-Forwarded-For", "203.0.113.9"}, 404, 403},
	}
	for _, c := range cases {
		if code, _, _ := e.do("GET", "/v1/status", "admin-secret", nil, c.headers...); code != c.status {
			t.Errorf("%s: /v1/status answered %d, want %d", c.name, code, c.status)
		}
		if code, _, _ := e.do("GET", "/v1/events?cursor=0", "admin-secret", nil, c.headers...); code != c.events {
			t.Errorf("%s: /v1/events with the admin token answered %d, want %d", c.name, code, c.events)
		}
		if code, _, _ := e.do("POST", "/v1/tools/whoami", tok, nil, c.headers...); code != 200 {
			t.Errorf("%s: an agent token must work from both sides, got %d", c.name, code)
		}
	}
	// A proxied request gets metadata for the public address, a local one for loopback.
	if _, meta, _ := e.do("GET", "/.well-known/oauth-authorization-server", "", nil, hdr...); meta["issuer"] != "https://landline.example.com" {
		t.Errorf("metadata through the proxy names %v", meta["issuer"])
	}
	if _, meta, _ := e.do("GET", "/.well-known/oauth-authorization-server", "", nil); meta["issuer"] != e.url {
		t.Errorf("local metadata names %v", meta["issuer"])
	}
	// The launch code never works through the proxy.
	_, l, _ := e.do("POST", "/v1/launch", "admin-secret", nil)
	if c, _, _ := e.do("POST", "/v1/launch", "", map[string]string{"code": l["code"].(string)}, hdr...); c != 404 {
		t.Errorf("a launch code worked through the proxy: %d", c)
	}
	// A peer that is not this Mac is remote, with or without the header, with or without a secret.
	for _, peer := range []string{"192.168.1.20:51000", "100.64.0.54:51000", "[2001:db8::1]:51000", "203.0.113.9:443"} {
		if code := e.direct(peer, "/v1/status", "admin-secret"); code != 404 {
			t.Errorf("peer %s without the header reached /v1/status: %d", peer, code)
		}
		if code := e.direct(peer, "/v1/status", "admin-secret", hdr...); code != 404 {
			t.Errorf("peer %s with the header reached /v1/status: %d", peer, code)
		}
	}
	for _, peer := range []string{"127.0.0.1:51000", "[::1]:51000"} {
		if code := e.direct(peer, "/v1/status", "admin-secret"); code != 200 {
			t.Errorf("loopback peer %s: %d", peer, code)
		}
	}
	// "" clears the secret; a field that is absent keeps it.
	e.do("POST", "/v1/ingress", "admin-secret", map[string]string{"provider": "manual", "hostname": "landline.example.com"})
	if _, body, _ := e.do("GET", "/v1/ingress", "admin-secret", nil); body["proxy_secret_set"] != true {
		t.Error("a POST without the field removed the secret")
	}
	e.do("POST", "/v1/ingress", "admin-secret", map[string]string{"provider": "off", "proxy_secret": ""})
	if _, body, _ := e.do("GET", "/v1/ingress", "admin-secret", nil); body["proxy_secret_set"] != false {
		t.Error("an empty value did not clear the secret")
	}
	for _, peer := range []string{"192.168.1.20:51000"} { // still remote with no secret at all
		if code := e.direct(peer, "/v1/status", "admin-secret"); code != 404 {
			t.Errorf("peer %s after the secret was cleared: %d", peer, code)
		}
	}
}

// ---- list tools: filters in SQL, truncated, cursors ----

func (e *env) publishMixed(n int) {
	sources := []string{"imessage", "whatsapp", "calls", "email"}
	for i := 0; i < n; i++ {
		ev := &store.Event{Source: sources[i%4], Kind: "message", Actor: "x@example.com", Conversation: fmt.Sprintf("chat-%d", i%7), Text: fmt.Sprintf("needle number %d", i)}
		if _, err := e.s.P.Publish(ev); err != nil {
			e.t.Fatal(err)
		}
	}
}

func eventsOf(body map[string]any, key string) []map[string]any {
	out := []map[string]any{}
	list, _ := body[key].([]any)
	for _, x := range list {
		out = append(out, x.(map[string]any))
	}
	return out
}

func TestListToolsFilterInSQLAndReportTruncated(t *testing.T) {
	e := start(t)
	e.publishMixed(500) // 125 of each source
	mail := e.agent("mail", "events:read email:read")
	all := e.agent("all", core.ReadScopes)
	top := float64(e.s.S.MaxSeq())

	// A page of 50 holds 50 allowed rows, although only one row in four is allowed.
	for name, get := range map[string]func(cursor float64) (int, map[string]any){
		"events_since": func(c float64) (int, map[string]any) {
			code, b, _ := e.do("POST", "/v1/tools/events_since", mail, map[string]any{"cursor": c, "limit": 50})
			return code, b
		},
		"GET /v1/events": func(c float64) (int, map[string]any) {
			code, b, _ := e.do("GET", fmt.Sprintf("/v1/events?cursor=%d&limit=50", int(c)), mail, nil)
			return code, b
		},
	} {
		cursor, seen, pages := 0.0, 0, 0
		for {
			code, body := get(cursor)
			page := eventsOf(body, "events")
			next, _ := body["next_cursor"].(float64)
			truncated, isBool := body["truncated"].(bool)
			if code != 200 || !isBool {
				t.Fatalf("%s: %d %v", name, code, body)
			}
			for _, ev := range page {
				if ev["source"] != "email" {
					t.Fatalf("%s returned source %v to an agent with email:read only", name, ev["source"])
				}
			}
			if pages == 0 && (len(page) != 50 || !truncated) {
				t.Fatalf("%s first page: %d events, truncated=%v; want 50 and true", name, len(page), truncated)
			}
			if truncated && len(page) != 50 {
				t.Fatalf("%s: a truncated page holds %d events", name, len(page))
			}
			if next < cursor || (len(page) > 0 && next < page[len(page)-1]["seq"].(float64)) {
				t.Fatalf("%s: next_cursor went from %v to %v", name, cursor, next)
			}
			seen, pages, cursor = seen+len(page), pages+1, next
			if !truncated {
				break
			}
			if pages > 10 {
				t.Fatalf("%s never ended", name)
			}
		}
		if seen != 125 || pages != 3 {
			t.Errorf("%s: %d events in %d pages, want 125 in 3", name, seen, pages)
		}
		if cursor != top {
			t.Errorf("%s: the last next_cursor is %v, want the newest seq %v (so the next call scans nothing twice)", name, cursor, top)
		}
		if _, body := get(cursor); len(eventsOf(body, "events")) != 0 || body["truncated"] != false || body["next_cursor"] != top {
			t.Errorf("%s at the end: %v", name, body)
		}
		if _, body := get(top + 1000); body["next_cursor"] != top+1000 {
			t.Errorf("%s: a cursor past the end moved back to %v", name, body["next_cursor"])
		}
	}

	// The optional sources filter also runs in SQL.
	_, body, _ := e.do("POST", "/v1/tools/events_since", all, map[string]any{"cursor": 0, "limit": 50, "sources": "email, calls"})
	page := eventsOf(body, "events")
	if len(page) != 50 || body["truncated"] != true {
		t.Fatalf("sources filter: %d events, truncated=%v", len(page), body["truncated"])
	}
	for _, ev := range page {
		if ev["source"] != "email" && ev["source"] != "calls" {
			t.Fatalf("sources filter returned %v", ev["source"])
		}
	}
	// Asking for a source does not open it: the scope filter still holds.
	_, body, _ = e.do("POST", "/v1/tools/events_since", mail, map[string]any{"cursor": 0, "sources": "imessage"})
	if len(eventsOf(body, "events")) != 0 || body["truncated"] != false {
		t.Fatalf("an agent named a source it may not read: %v", body)
	}
	if _, body, _ := e.do("GET", "/v1/events?cursor=0&limit=500", "admin-secret", nil); len(eventsOf(body, "events")) != 500 || body["truncated"] != false {
		t.Errorf("the admin must see every event: %d", len(eventsOf(body, "events")))
	}

	// search: scope, source, since and before in SQL.
	search := func(tok string, args map[string]any) ([]map[string]any, any) {
		args["query"] = "needle"
		code, body, _ := e.do("POST", "/v1/tools/search", tok, args)
		if code != 200 {
			t.Fatalf("search %v: %d %v", args, code, body)
		}
		return eventsOf(body, "events"), body["truncated"]
	}
	got, truncated := search(mail, map[string]any{"limit": 50})
	if len(got) != 50 || truncated != true || got[0]["seq"].(float64) < got[49]["seq"].(float64) {
		t.Fatalf("search page: %d results, truncated=%v", len(got), truncated)
	}
	for _, ev := range got {
		if ev["source"] != "email" {
			t.Fatalf("search returned source %v", ev["source"])
		}
	}
	if got, truncated := search(all, map[string]any{"limit": 100, "source": "calls"}); len(got) != 100 || truncated != true || got[0]["source"] != "calls" || got[99]["source"] != "calls" {
		t.Errorf("search with source: %d results, truncated=%v", len(got), truncated)
	}
	if got, truncated := search(mail, map[string]any{"source": "imessage"}); len(got) != 0 || truncated != false {
		t.Errorf("search named a source the agent may not read: %d results", len(got))
	}
	if got, truncated := search(all, map[string]any{"since": "1h", "limit": 20}); len(got) != 20 || truncated != true {
		t.Errorf("search since 1h: %d results, truncated=%v", len(got), truncated)
	}
	if got, truncated := search(all, map[string]any{"before": "1h"}); len(got) != 0 || truncated != false {
		t.Errorf("search before 1h ago: %d results, truncated=%v", len(got), truncated)
	}
	if code, body, _ := e.do("POST", "/v1/tools/search", all, map[string]any{"query": "needle", "since": "yesterday-ish"}); code != 400 || body["fix"] == nil {
		t.Errorf("a time that cannot be read: %d %v", code, body)
	}

	// Every list result says whether it hit the limit. (Tools that read the Messages, call and mail stores of
	// the Mac itself are left out here: a test must not read the user's own data.)
	wa := e.agent("wa", "events:read whatsapp:read")
	for i := 0; i < 3; i++ {
		e.s.P.Publish(&store.Event{Source: "whatsapp", Kind: "message", Actor: "1555@s.whatsapp.net", Conversation: "1555@s.whatsapp.net", Text: "needle again"})
	}
	for _, c := range []struct {
		tool string
		args map[string]any
		want bool
	}{
		{"batches_pending", nil, false},
		{"messages_search", map[string]any{"query": "needle", "source": "whatsapp", "limit": 10}, true},
		{"messages_search", map[string]any{"query": "needle again", "source": "whatsapp", "limit": 10}, false},
		{"conversation_read", map[string]any{"id": "1555@s.whatsapp.net", "limit": 2}, true},
		{"conversation_read", map[string]any{"id": "1555@s.whatsapp.net", "limit": 30}, false},
		{"events_since", map[string]any{"cursor": 0, "limit": 200}, false},
		{"search", map[string]any{"query": "needle", "limit": 100}, true},
	} {
		code, body, _ := e.do("POST", "/v1/tools/"+c.tool, wa, c.args)
		if got, isBool := body["truncated"].(bool); code != 200 || !isBool || got != c.want {
			t.Errorf("%s %v: %d truncated=%v, want %v", c.tool, c.args, code, body["truncated"], c.want)
		}
	}
}

// ---- snake_case ----

func upperKeys(path string, v any, bad *[]string) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if k != strings.ToLower(k) {
				*bad = append(*bad, path+"."+k)
			}
			upperKeys(path+"."+k, val, bad)
		}
	case []any:
		for _, val := range x {
			upperKeys(path+"[]", val, bad)
		}
	}
}

func TestAdminJSONUsesSnakeCaseKeys(t *testing.T) {
	e := start(t)
	e.s.P.Quiet, e.s.P.MaxWait = 0, 0
	tok := e.agent("a", core.ReadScopes+" whatsapp:send")
	e.publish("doorbell", "ring")
	for i := 0; i < 200 && len(e.s.S.PendingBatches("a")) == 0; i++ { // the agent has no wake: the batch waits for a poll
		e.s.P.Tick()
		time.Sleep(10 * time.Millisecond)
	}
	e.s.S.NewSend(store.Send{ID: "snd_1", AgentID: "a", Idem: "k", Channel: "whatsapp", Recipient: "+15555550100", Preview: "hi"}, "h")
	e.do("POST", "/v1/tools/whoami", tok, nil)
	want := map[string][]string{
		"/v1/status":       {"uptime_s", "max_seq", "duplicate_wakes", "write_errors", "setup_done", "agents", "batches", "sources", "ingress"},
		"/v1/agents":       {"agents", "duplicate_wakes", "public_url"},
		"/v1/sends":        {"sends"},
		"/v1/logs":         {"logs"},
		"/v1/buckets":      {"buckets"},
		"/v1/setup/detect": {"found", "online", "codex_signed_in", "start_at_login", "sources"},
		"/v1/ingress":      {"config", "state", "available", "proxy_secret_set"},
		"/v1/gate":         {"config", "prompt"},
		"/v1/pause":        {"paused"},
		"/v1/setup/done":   {"setup_done"},
	}
	bodies := map[string]map[string]any{}
	for path, keys := range want {
		req, _ := http.NewRequest("GET", e.url+path, nil)
		req.Header.Set("Authorization", "Bearer admin-secret")
		resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req) // detect asks the agent CLIs on this Mac
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		body := map[string]any{}
		json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
		bodies[path] = body
		for _, k := range keys {
			if _, ok := body[k]; !ok {
				t.Errorf("%s has no key %q", path, k)
			}
		}
		bad := []string{}
		upperKeys(path, body, &bad)
		if len(bad) > 0 {
			t.Errorf("keys with an upper-case letter: %v", bad)
		}
	}
	first := func(path, list string) map[string]any {
		rows := eventsOf(bodies[path], list)
		if len(rows) == 0 {
			t.Fatalf("%s: %s is empty, the key check proved nothing", path, list)
		}
		return rows[0]
	}
	for _, c := range []struct {
		path, list string
		keys       []string
	}{
		{"/v1/sends", "sends", []string{"id", "agent_id", "idempotency_key", "channel", "recipient", "preview", "state", "detail", "external_id", "created_at", "updated_at"}},
		{"/v1/logs", "logs", []string{"id", "at", "level", "area", "msg", "data"}},
		{"/v1/buckets", "buckets", []string{"id", "label", "help"}},
		{"/v1/setup/detect", "found", []string{"id", "label", "detail", "ok"}},
		{"/v1/status", "agents", []string{"id", "kind", "name", "scopes", "thread_id", "send", "wake", "last_seen"}},
		{"/v1/status", "batches", []string{"id", "agent", "mode", "state", "events", "opened_at", "outcome", "note", "error", "attempts"}},
		{"/v1/agents", "agents", []string{"id", "last_seen", "thread_id"}},
	} {
		row := first(c.path, c.list)
		for _, k := range c.keys {
			if _, ok := row[k]; !ok {
				t.Errorf("%s %s[0] has no key %q: %v", c.path, c.list, k, row)
			}
		}
	}
	// Tool results too.
	for tool, args := range map[string]map[string]any{"whoami": nil, "batches_pending": nil, "events_since": {"cursor": 0}, "send_status": {"id": "snd_1"}} {
		_, body, _ := e.do("POST", "/v1/tools/"+tool, tok, args)
		bad := []string{}
		upperKeys(tool, body, &bad)
		if len(bad) > 0 || len(body) == 0 {
			t.Errorf("tool %s: keys with an upper-case letter %v in %v", tool, bad, body)
		}
	}
}

// ---- event_ack ----

func TestEventAckAcknowledgesTheBatchWhenEveryEventIsDone(t *testing.T) {
	e := start(t)
	tok := e.agent("a", "events:read")
	tool := func(token, name string, args map[string]any) (int, map[string]any) {
		code, body, _ := e.do("POST", "/v1/tools/"+name, token, args)
		return code, body
	}
	batchOf := func() store.Batch {
		open := []store.Batch{}
		for _, b := range e.s.S.BatchesInState("open") { // every agent that can read the event gets a batch
			if b.AgentID == "a" {
				open = append(open, b)
			}
		}
		if len(open) != 1 {
			t.Fatalf("%d open batches for agent a, want 1", len(open))
		}
		e.s.S.UpdateBatch(open[0].ID, map[string]any{"state": "waiting"})
		return *e.s.S.Batch(open[0].ID)
	}
	for i := 0; i < 3; i++ {
		e.publish("doorbell", fmt.Sprintf("ring %d", i))
	}
	b := batchOf()
	_, read := tool(tok, "batch_read", map[string]any{"batch_id": b.ID})
	evs := eventsOf(read, "events")
	if len(evs) != 3 || evs[0]["ack"] != nil || read["events_acked"] != 0.0 {
		t.Fatalf("batch_read before any ack: %v", read)
	}
	// Scope and ownership.
	if code, body := tool(e.agent("c", "contacts:read"), "event_ack", map[string]any{"seq": evs[0]["seq"], "outcome": "no_action"}); code != 403 || body["code"] != "scope_missing" {
		t.Errorf("event_ack without events:read: %d %v", code, body)
	}
	if code, body := tool(e.agent("other", "events:read"), "event_ack", map[string]any{"seq": evs[0]["seq"], "outcome": "no_action"}); code != 404 || body["code"] != "unknown_event" || body["fix"] == nil {
		t.Errorf("event_ack for an event of another agent's batch: %d %v", code, body)
	}
	for _, bad := range []map[string]any{{"seq": evs[0]["seq"], "outcome": "done"}, {"seq": evs[0]["seq"]}, {"seq": evs[0]["seq"], "outcome": "replied, failed"}} {
		if code, _ := tool(tok, "event_ack", bad); code != 400 {
			t.Errorf("event_ack %v: %d, want 400", bad, code)
		}
	}
	if code, body := tool(tok, "event_ack", map[string]any{"event_id": "evt_nope", "outcome": "no_action"}); code != 404 || body["code"] != "unknown_event" {
		t.Errorf("unknown event id: %d %v", code, body)
	}
	if code, body := tool(tok, "event_ack", map[string]any{"outcome": "no_action"}); code != 404 {
		t.Errorf("no event named: %d %v", code, body)
	}
	if got := e.s.S.BatchAcks("a", b.ID); len(got) != 0 {
		t.Fatalf("a refused call saved an acknowledgement: %v", got)
	}
	// One by one: by seq, by event id, and the last one closes the batch.
	code, body := tool(tok, "event_ack", map[string]any{"seq": evs[0]["seq"], "outcome": "notified", "note": "told the user"})
	if code != 200 || len(body["batches_acked"].([]any)) != 0 {
		t.Fatalf("first event_ack: %d %v", code, body)
	}
	_, read = tool(tok, "batch_read", map[string]any{"batch_id": b.ID})
	evs = eventsOf(read, "events")
	ack, _ := evs[0]["ack"].(map[string]any)
	if ack["outcome"] != "notified" || ack["note"] != "told the user" || evs[1]["ack"] != nil || read["events_acked"] != 1.0 || read["state"] != "waiting" {
		t.Fatalf("batch_read after one ack: %v", read)
	}
	tool(tok, "event_ack", map[string]any{"event_id": evs[1]["id"], "outcome": "replied"})
	if st := e.s.S.Batch(b.ID).State; st == "acked" {
		t.Fatal("the batch was acknowledged with one event still open")
	}
	code, body = tool(tok, "event_ack", map[string]any{"seq": evs[2]["seq"], "outcome": "no_action"})
	if code != 200 || len(body["batches_acked"].([]any)) != 1 || body["batches_acked"].([]any)[0] != b.ID {
		t.Fatalf("last event_ack: %d %v", code, body)
	}
	if got := e.s.S.Batch(b.ID); got.State != "acked" || got.Outcome != "replied" || got.AckedAt == "" {
		t.Fatalf("batch after every event: state %s outcome %s (want acked, replied: the most active outcome)", got.State, got.Outcome)
	}
	if _, pending := tool(tok, "batches_pending", nil); len(pending["batches"].([]any)) != 0 {
		t.Errorf("an acknowledged batch is still pending: %v", pending)
	}
	// A repeat after the batch is closed is harmless and keeps the batch outcome.
	if code, body := tool(tok, "event_ack", map[string]any{"seq": evs[2]["seq"], "outcome": "failed"}); code != 200 || len(body["batches_acked"].([]any)) != 0 {
		t.Errorf("repeat: %d %v", code, body)
	}
	if got := e.s.S.Batch(b.ID); got.Outcome != "replied" {
		t.Errorf("a repeat changed the outcome of a closed batch to %s", got.Outcome)
	}
	// One failed event makes the batch failed, whatever the others say.
	e.publish("doorbell", "ring again")
	e.publish("doorbell", "and again")
	b2 := batchOf()
	if b2.ID == b.ID {
		t.Fatal("new events joined an acknowledged batch")
	}
	evs = eventsOf(func() map[string]any { _, r := tool(tok, "batch_read", map[string]any{"batch_id": b2.ID}); return r }(), "events")
	tool(tok, "event_ack", map[string]any{"seq": evs[0]["seq"], "outcome": "failed", "note": "could not reach the calendar"})
	tool(tok, "event_ack", map[string]any{"seq": evs[1]["seq"], "outcome": "replied"})
	if got := e.s.S.Batch(b2.ID); got.State != "acked" || got.Outcome != "failed" {
		t.Fatalf("a batch with a failed event: state %s outcome %s", got.State, got.Outcome)
	}
	// Priority order.
	for want, given := range map[string][]string{"calendar": {"notified", "calendar", "routed"}, "notified": {"routed", "notified", "no_action"}, "routed": {"no_action", "routed"}, "no_action": {"no_action"}} {
		acks := map[int64]store.EventAck{}
		for i, o := range given {
			acks[int64(i)] = store.EventAck{Outcome: o}
		}
		if got := batchOutcome(acks); got != want {
			t.Errorf("outcome of %v is %s, want %s", given, got, want)
		}
	}
	// batch_ack still works and wins when the agent uses it.
	e.publish("doorbell", "third round")
	b3 := batchOf()
	if code, _ := tool(tok, "batch_ack", map[string]any{"batch_id": b3.ID, "outcome": "no_action"}); code != 200 || e.s.S.Batch(b3.ID).State != "acked" {
		t.Errorf("batch_ack: %d", code)
	}
}

// ---- send_revoke ----

func TestSendRevokeStates(t *testing.T) {
	var revoked struct {
		sync.Mutex
		calls []string
		fail  bool
	}
	e := startWith(t, func(s *Server) {
		s.WARevoke = func(_ context.Context, chat, id string) error {
			revoked.Lock()
			defer revoked.Unlock()
			if revoked.fail {
				return fmt.Errorf("not connected")
			}
			revoked.calls = append(revoked.calls, chat+" "+id)
			return nil
		}
	})
	bare := start(t) // a second server with no hook, as it is today
	tokens := map[*env]map[string]string{}
	for _, x := range []*env{e, bare} {
		tokens[x] = map[string]string{"s": x.agent("s", "events:read whatsapp:read whatsapp:send email:send"),
			"reader": x.agent("reader", "events:read whatsapp:read"), "t": x.agent("t", "events:read messages:send")}
		for _, id := range []string{"s", "t"} {
			a := x.s.S.Agent(id)
			a.Config["send"] = "allow"
			x.s.S.SaveAgent(*a, "")
		}
	}
	hookCalls := func() []string {
		revoked.Lock()
		defer revoked.Unlock()
		return append([]string{}, revoked.calls...)
	}
	hookFails := func(v bool) {
		revoked.Lock()
		revoked.fail = v
		revoked.Unlock()
	}
	newSend := func(x *env, id, channel, state, ext string) {
		x.s.S.NewSend(store.Send{ID: id, AgentID: "s", Idem: id, Channel: channel, Recipient: "+15555550100", Preview: "hi"}, "h-"+id)
		if state != "pending" {
			x.s.S.SetSend(id, state, "", ext)
		}
	}
	token := func(x *env, id string) string { return tokens[x][id] }
	revoke := func(x *env, agent, id string) (int, map[string]any) {
		code, body, _ := x.do("POST", "/v1/tools/send_revoke", token(x, agent), map[string]any{"id": id})
		return code, body
	}

	// Waiting for approval: revoked, and the approval can no longer hand it over.
	newSend(e, "snd_pending", "whatsapp", "pending", "")
	code, body := revoke(e, "s", "snd_pending")
	if code != 200 || body["state"] != "refused" || body["detail"] != "revoked by the agent" || body["revoked"] != true {
		t.Fatalf("revoke a pending send: %d %v", code, body)
	}
	if e.s.claimSend("snd_pending") {
		t.Fatal("a revoked send could still be handed to its channel (the approval dialog result must be ignored)")
	}
	if code, body := revoke(e, "s", "snd_pending"); code != 409 || body["code"] != "not_revocable" || body["fix"] == nil {
		t.Errorf("revoke twice: %d %v", code, body)
	}
	// Being handed over right now: too late to stop, and the state stays as it is.
	newSend(e, "snd_going", "whatsapp", "pending", "")
	if !e.s.claimSend("snd_going") {
		t.Fatal("a pending send could not be claimed")
	}
	if code, body := revoke(e, "s", "snd_going"); code != 409 || body["code"] != "not_revocable" || e.s.S.SendByID("snd_going").State != "handing_over" {
		t.Errorf("revoke during the handover: %d %v", code, body)
	}
	e.s.releaseSend("snd_going")
	// 15 revokes and one handover at the same moment: exactly one side wins.
	newSend(e, "snd_race", "whatsapp", "pending", "")
	var stopped, claimed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i == 7 {
				if e.s.claimSend("snd_race") {
					claimed.Add(1)
				}
				return
			}
			if _, err := e.s.revoke(e.s.S.Agent("s"), "snd_race"); err == nil {
				stopped.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if stopped.Load()+claimed.Load() != 1 {
		t.Fatalf("a send was both revoked (%d) and handed over (%d)", stopped.Load(), claimed.Load())
	}
	// Accepted WhatsApp message: the hook deletes it for everyone.
	newSend(e, "snd_wa", "whatsapp", "accepted", "WAMID-1")
	hookFails(true)
	if code, body := revoke(e, "s", "snd_wa"); code != 502 || body["code"] != "revoke_failed" || body["retryable"] != true || e.s.S.SendByID("snd_wa").State != "accepted" {
		t.Errorf("the hook failed: %d %v", code, body)
	}
	hookFails(false)
	code, body = revoke(e, "s", "snd_wa")
	if calls := hookCalls(); code != 200 || body["state"] != "revoked" || len(calls) != 1 || calls[0] != "+15555550100 WAMID-1" {
		t.Fatalf("revoke an accepted WhatsApp send: %d %v, hook calls %v", code, body, calls)
	}
	if code, body := revoke(e, "s", "snd_wa"); code != 409 || body["code"] != "not_revocable" {
		t.Errorf("revoke a revoked send: %d %v", code, body)
	}
	if _, st, _ := e.do("POST", "/v1/tools/send_status", token(e, "s"), map[string]any{"id": "snd_wa"}); st["state"] != "revoked" {
		t.Errorf("send_status after the revoke: %v", st)
	}
	// Everything else cannot be taken back, and says why.
	newSend(bare, "snd_wa", "whatsapp", "accepted", "WAMID-2")
	newSend(e, "snd_mail", "email", "accepted", "<id@example.com>")
	newSend(e, "snd_failed", "whatsapp", "failed", "")
	newSend(e, "snd_unsure", "whatsapp", "uncertain", "")
	for _, c := range []struct {
		x    *env
		id   string
		want string
	}{{bare, "snd_wa", "cannot delete a WhatsApp message"}, {e, "snd_mail", "cannot be taken back"}, {e, "snd_failed", "nothing was sent"}, {e, "snd_unsure", "may have left"}} {
		code, body := revoke(c.x, "s", c.id)
		if code != 409 || body["code"] != "not_revocable" || !strings.Contains(fmt.Sprint(body["error"]), c.want) || body["fix"] == "" {
			t.Errorf("%s: %d %v, want 409 not_revocable with %q", c.id, code, body, c.want)
		}
	}
	if calls := hookCalls(); len(calls) != 1 {
		t.Errorf("the hook was called for a send that is not an accepted WhatsApp message: %v", calls)
	}
	// Scope and ownership.
	if code, body := revoke(e, "reader", "snd_mail"); code != 403 || body["code"] != "scope_missing" {
		t.Errorf("send_revoke without a send scope: %d %v", code, body)
	}
	if code, body := revoke(e, "t", "snd_mail"); code != 404 || body["code"] != "unknown_send" {
		t.Errorf("send_revoke for another agent's send: %d %v", code, body)
	}
	if code, body := revoke(e, "s", "snd_nope"); code != 404 || body["code"] != "unknown_send" {
		t.Errorf("unknown send: %d %v", code, body)
	}
	// A revoked send that waited for approval may be sent again with the same key (nothing left this Mac).
	if _, outcome := e.s.S.NewSend(store.Send{ID: "snd_again", AgentID: "s", Idem: "snd_pending", Channel: "whatsapp", Recipient: "+15555550100", Preview: "hi"}, "h-snd_pending"); outcome != store.SendNew {
		t.Errorf("retry after a revoke: %s", outcome)
	}
}

// ---- contact_create ----

func TestContactCreateNeedsScopeHookAndApproval(t *testing.T) {
	bare := start(t)
	writer := bare.agent("w", "events:read contacts:read contacts:write")
	reader := bare.agent("r", "events:read contacts:read")
	args := map[string]any{"name": "Ada Lovelace", "phones": []string{"+1 (555) 555-0100"}, "emails": []string{"ada@example.com"}}
	if code, body, _ := bare.do("POST", "/v1/tools/contact_create", reader, args); code != 403 || body["code"] != "scope_missing" || !strings.Contains(fmt.Sprint(body["fix"]), "contacts:write") {
		t.Errorf("contact_create without contacts:write: %d %v", code, body)
	}
	if code, body, _ := bare.do("POST", "/v1/tools/contact_create", writer, args); code != 501 || body["code"] != "not_available" || body["fix"] == nil {
		t.Errorf("contact_create with no hook: %d %v", code, body)
	}
	for _, bad := range []map[string]any{{"name": ""}, {"name": "A", "phones": []string{"call me"}}, {"name": "A", "emails": []string{"not-an-address"}}, {"name": "A", "phones": []string{"+1555\nBcc: x"}}, {"name": strings.Repeat("x", 200)}} {
		if code, body, _ := bare.do("POST", "/v1/tools/contact_create", writer, bad); code != 400 {
			t.Errorf("contact_create %v: %d %v, want 400", bad, code, body)
		}
	}
	// The scope is an extra one: the user grants it by hand, and it is never in a default grant.
	if code, _, _ := bare.do("POST", "/v1/agents/r", "admin-secret", map[string]string{"scopes": "+contacts:write"}); code != 200 || !core.HasScope(bare.s.S.Agent("r").Scopes, "contacts:write") {
		t.Errorf("the user could not grant contacts:write: %d", code)
	}
	if core.HasScope(core.ReadScopes+" "+core.SendScopes, "contacts:write") {
		t.Error("contacts:write is part of a default grant")
	}
	// Tool lists and the skill text.
	list := func(tok string) string {
		_, body, _ := bare.do("POST", "/mcp", tok, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
		for _, tl := range body["result"].(map[string]any)["tools"].([]any) {
			m := tl.(map[string]any)
			ann := m["annotations"].(map[string]any)
			if m["name"] == "contact_create" && (ann["destructiveHint"] != true || ann["readOnlyHint"] != false) {
				t.Errorf("contact_create must be marked destructive: %v", ann)
			}
			if (m["name"] == "send_status" || m["name"] == "batch_ack") && ann["readOnlyHint"] != false {
				t.Errorf("%v must not be marked read-only", m["name"])
			}
		}
		raw, _ := json.Marshal(body)
		return string(raw)
	}
	if got := list(writer); !strings.Contains(got, `"name":"contact_create"`) || !strings.Contains(got, `"name":"batch_ack"`) || strings.Contains(got, `"name":"send_status"`) {
		t.Error("tools/list for an agent with contacts:write and no send scope is wrong")
	}
	if got := list(bare.agent("plain", "events:read")); strings.Contains(got, `"name":"contact_create"`) {
		t.Error("contact_create is listed for an agent that may not call it")
	}
	if got := list(bare.agent("sender", "events:read email:read email:send")); !strings.Contains(got, `"name":"send_status"`) {
		t.Error("send_status is not listed for an agent with a send scope")
	}
	skill := bare.s.Skill("http://x")
	for _, name := range []string{"**batch_ack**(", "**send_status**(id, revoke?)", "**contact_create**(emails?, name, phones?)"} {
		if !strings.Contains(skill, name) {
			t.Errorf("the skill text lacks %s", name)
		}
	}

	// With the hook: the Mac dialog decides, every time.
	var made struct {
		sync.Mutex
		calls []string
	}
	e := startWith(t, func(s *Server) {
		s.ContactCreate = func(_ context.Context, name string, phones, emails []string) (string, error) {
			made.Lock()
			defer made.Unlock()
			made.calls = append(made.calls, name+"|"+strings.Join(phones, ",")+"|"+strings.Join(emails, ","))
			return "contact-1", nil
		}
	})
	hookCalls := func() []string {
		made.Lock()
		defer made.Unlock()
		return append([]string{}, made.calls...)
	}
	tok := e.agent("w", "events:read contacts:write")
	if code, body, _ := e.do("POST", "/v1/tools/contact_create", tok, args); code != 403 || body["code"] != "not_approved" || len(hookCalls()) != 0 {
		t.Fatalf("the dialog was not approved: %d %v, hook calls %v", code, body, hookCalls())
	}
	t.Setenv("LANDLINE_TEST_CONSENT", "Add contact")
	e.s.S.Set("paused", "1")
	if code, body, _ := e.do("POST", "/v1/tools/contact_create", tok, args); code != 503 || body["code"] != "paused" || len(hookCalls()) != 0 {
		t.Fatalf("paused: %d %v", code, body)
	}
	e.s.S.Set("paused", "0")
	code, body, _ := e.do("POST", "/v1/tools/contact_create", tok, map[string]any{"name": "  Ada   Lovelace ", "phones": "+1 (555) 555-0100, +15555550101", "emails": []string{"ada@example.com"}})
	if calls := hookCalls(); code != 200 || body["id"] != "contact-1" || body["name"] != "Ada Lovelace" || len(calls) != 1 || calls[0] != "Ada Lovelace|+1 (555) 555-0100,+15555550101|ada@example.com" {
		t.Fatalf("approved: %d %v, hook calls %v", code, body, calls)
	}
	raw, _ := json.Marshal(e.s.S.Logs(0, 200, ""))
	if strings.Contains(string(raw), "Lovelace") || strings.Contains(string(raw), "ada@example.com") || strings.Contains(string(raw), "555-0100") {
		t.Error("the log holds the contact's name or handles")
	}
}

// ---- dashboard endpoints ----

func TestDashboardAgentKindsAndSetupFlag(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "Claude", "claude_desktop_config.json")
	t.Setenv("LANDLINE_CLAUDE_DESKTOP_CONFIG", cfg)
	e := start(t)
	t.Cleanup(func() { // Keychain items of the test service
		for _, k := range []string{"agent:claude-desktop", "agent:my-tool", "agent:hook-1", "hook:hook-1"} {
			osx.DeleteSecret(k)
		}
	})
	admin := func(method, path string, body any) (int, map[string]any) {
		code, out, _ := e.do(method, path, "admin-secret", body)
		return code, out
	}
	// The first view: setup is not done, and stays done once the user went through it or skipped it.
	if _, st := admin("GET", "/v1/status", nil); st["setup_done"] != false || st["write_errors"] != 0.0 || st["paused"] != false {
		t.Fatalf("a fresh instance: %v %v %v", st["setup_done"], st["write_errors"], st["paused"])
	}
	if code, out := admin("POST", "/v1/setup/done", map[string]string{"done": "true"}); code != 200 || out["setup_done"] != true {
		t.Fatalf("POST /v1/setup/done: %d %v", code, out)
	}
	if _, st := admin("GET", "/v1/status", nil); st["setup_done"] != true || len(st["agents"].([]any)) != 0 {
		t.Fatalf("setup is done with no agent and no source (a user who skipped both): %v", st["setup_done"])
	}
	if code, _, _ := e.do("POST", "/v1/setup/done", "admin-secret", nil, "X-Forwarded-For", "203.0.113.9"); code != 404 && code != 403 {
		t.Errorf("/v1/setup/done from outside: %d", code)
	}
	// Write errors and the paused state reach the Debug tab through /v1/status.
	e.s.S.WriteErrors.Add(3)
	admin("POST", "/v1/pause", map[string]string{"paused": "true"})
	if _, st := admin("GET", "/v1/status", nil); st["write_errors"] != 3.0 || st["paused"] != true {
		t.Errorf("status with write errors and a pause: %v %v", st["write_errors"], st["paused"])
	}
	admin("POST", "/v1/pause", map[string]string{"paused": "false"})

	// claude-desktop: a config that is not valid JSON is never changed, and no half-made state is reported as ok.
	os.MkdirAll(filepath.Dir(cfg), 0o755)
	os.WriteFile(cfg, []byte("{not json"), 0o600)
	if code, out := admin("POST", "/v1/agents", map[string]string{"kind": "claude-desktop"}); code != 409 || out["fix"] == nil {
		t.Fatalf("a damaged config: %d %v", code, out)
	}
	if b, _ := os.ReadFile(cfg); string(b) != "{not json" || e.s.S.Agent("claude-desktop") != nil {
		t.Fatal("a damaged config was changed, or an agent was made for a config that cannot be edited")
	}
	before := `{"theme":"dark","mcpServers":{"other":{"command":"/bin/other","args":["x"]}}}`
	os.WriteFile(cfg, []byte(before), 0o600)
	code, out := admin("POST", "/v1/agents", map[string]string{"kind": "claude-desktop"})
	if code != 200 || out["config_path"] != cfg || out["agent"].(map[string]any)["id"] != "claude-desktop" {
		t.Fatalf("connect claude-desktop: %d %v", code, out)
	}
	var got struct {
		Theme   string `json:"theme"`
		Servers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	b, _ := os.ReadFile(cfg)
	self, _ := os.Executable()
	if json.Unmarshal(b, &got) != nil || got.Theme != "dark" || got.Servers["other"].Command != "/bin/other" || got.Servers["landline"].Command != self ||
		strings.Join(got.Servers["landline"].Args, " ") != "mcp --agent claude-desktop" {
		t.Fatalf("the config after the edit: %s", b)
	}
	if saved, _ := os.ReadFile(cfg + ".before-landline"); string(saved) != before {
		t.Error("the earlier config was not saved next to the file")
	}
	if strings.Contains(string(b), "ll_") {
		t.Error("the config holds a token")
	}
	if a := e.s.S.Agent("claude-desktop"); a == nil || a.Kind != "local" {
		t.Fatal("the agent was not created")
	}
	if code, _ := admin("DELETE", "/v1/agents/claude-desktop", nil); code != 200 {
		t.Fatalf("remove claude-desktop: %d", code)
	}
	b, _ = os.ReadFile(cfg)
	if strings.Contains(string(b), "landline") || !strings.Contains(string(b), "/bin/other") || !strings.Contains(string(b), "dark") {
		t.Errorf("after the removal the config is: %s", b)
	}
	// An entry that another Landline install wrote is left alone.
	if err := EditClaudeDesktop(cfg, "/other/install/landline", []string{"mcp"}); err != nil {
		t.Fatal(err)
	}
	admin("POST", "/v1/agents", map[string]string{"kind": "local", "id": "claude-desktop", "name": "Claude desktop"})
	admin("DELETE", "/v1/agents/claude-desktop", nil)
	if ClaudeDesktopEntry(cfg) != "/other/install/landline" {
		t.Error("the entry of another install was removed")
	}

	// local: the answer holds the command line, and no token.
	code, out = admin("POST", "/v1/agents", map[string]string{"kind": "local", "id": "my-tool", "name": "My tool"})
	if code != 200 || out["command"] != self+" mcp --agent my-tool" || out["token"] != nil {
		t.Fatalf("connect a local agent: %d %v", code, out)
	}
	// webhook: token and signing secret are shown once.
	if code, out := admin("POST", "/v1/agents", map[string]string{"kind": "webhook", "id": "hook-1", "url": "ftp://example.com/x"}); code != 400 {
		t.Errorf("a webhook URL that is not https: %d %v", code, out)
	}
	code, out = admin("POST", "/v1/agents", map[string]string{"kind": "webhook", "id": "hook-1", "name": "Hook", "url": "https://example.com/landline"})
	token, _ := out["token"].(string)
	secret, _ := out["signing_secret"].(string)
	if code != 200 || !strings.HasPrefix(token, "ll_") || !strings.HasPrefix(secret, "whsec_") || out["agent"].(map[string]any)["url"] != "https://example.com/landline" {
		t.Fatalf("connect a webhook: %d, token %d characters, secret %d characters", code, len(token), len(secret))
	}
	if code, who, _ := e.do("POST", "/v1/tools/whoami", token, nil); code != 200 || who["agent"] != "hook-1" {
		t.Errorf("the webhook token does not work: %d", code)
	}
	code, out = admin("POST", "/v1/agents", map[string]string{"kind": "webhook", "id": "hook-1", "name": "Hook", "url": "https://example.com/landline"})
	if code != 200 || out["token"] != nil || out["signing_secret"] != nil {
		t.Errorf("the second answer shows the secrets again: %d", code)
	}
	_, list := admin("GET", "/v1/agents", nil)
	if raw, _ := json.Marshal(list); strings.Contains(string(raw), token) || strings.Contains(string(raw), secret) {
		t.Error("GET /v1/agents shows a secret")
	}
	for _, id := range []string{"my-tool", "hook-1"} {
		if code, _ := admin("DELETE", "/v1/agents/"+id, nil); code != 200 {
			t.Errorf("remove %s: %d", id, code)
		}
	}
	if code, out := admin("POST", "/v1/agents", map[string]string{"kind": "fax"}); code != 400 || !strings.Contains(fmt.Sprint(out["fix"]), "claude-desktop") {
		t.Errorf("unknown kind: %d %v", code, out)
	}
}

// ---- the lean tool set, aliases, default scopes and permission toggles ----

var canonicalTools = []string{"agent_send", "agents_list", "batch_ack", "batch_read", "batches_pending", "browser_gate_close", "browser_gate_open", "browser_gate_status", "calls_recent", "contact_create", "contacts_find", "conversation_read",
	"email_label", "email_read", "email_search", "email_send", "events_since", "learnings_add", "message_send", "messages_list", "notify_user", "rules_read", "send_status",
	"thread_create", "thread_read", "thread_send", "threads_search", "voice_learn", "whoami"}

var oldToolNames = []string{"search", "conversations_recent", "messages_search", "contacts_search", "contact_get", "event_ack", "send_revoke", "send_reconcile", "read_batch", "ack"}

const allScopes = core.ReadScopes + " " + ScopeEmailNotify + " " + core.SendScopes + " " + core.ExtraScopes

// mcp calls one MCP method and returns the result object.
func (e *env) mcp(token, method string, params any) map[string]any {
	e.t.Helper()
	code, body, _ := e.do("POST", "/mcp", token, map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	res, _ := body["result"].(map[string]any)
	if code != 200 || res == nil {
		e.t.Fatalf("mcp %s: %d %v", method, code, body)
	}
	return res
}

func (e *env) listed(token string) []string {
	names := []string{}
	for _, tl := range e.mcp(token, "tools/list", nil)["tools"].([]any) {
		names = append(names, tl.(map[string]any)["name"].(string))
	}
	sort.Strings(names)
	return names
}

func (e *env) tool(token, name string, args map[string]any) (int, map[string]any) {
	code, body, _ := e.do("POST", "/v1/tools/"+name, token, args)
	return code, body
}

const chatSchema = `
CREATE TABLE message(ROWID INTEGER PRIMARY KEY AUTOINCREMENT, guid TEXT UNIQUE, text TEXT, attributedBody BLOB, handle_id INTEGER DEFAULT 0,
  is_from_me INTEGER DEFAULT 0, date INTEGER, service TEXT, associated_message_type INTEGER DEFAULT 0, associated_message_guid TEXT,
  associated_message_emoji TEXT, item_type INTEGER DEFAULT 0, cache_has_attachments INTEGER DEFAULT 0, thread_originator_guid TEXT,
  error INTEGER DEFAULT 0, is_delivered INTEGER DEFAULT 0);
CREATE TABLE handle(ROWID INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT, service TEXT);
CREATE TABLE chat(ROWID INTEGER PRIMARY KEY AUTOINCREMENT, guid TEXT UNIQUE, chat_identifier TEXT, display_name TEXT, style INTEGER,
  service_name TEXT, account_login TEXT, last_addressed_handle TEXT);
CREATE TABLE chat_message_join(chat_id INTEGER, message_id INTEGER, PRIMARY KEY(chat_id, message_id));
CREATE TABLE IF NOT EXISTS chat_handle_join(chat_id INTEGER, handle_id INTEGER);`

const bookSchema = `
CREATE TABLE ZABCDRECORD(Z_PK INTEGER PRIMARY KEY AUTOINCREMENT, ZFIRSTNAME TEXT, ZLASTNAME TEXT, ZNICKNAME TEXT, ZORGANIZATION TEXT, ZUNIQUEID TEXT);
CREATE TABLE ZABCDPHONENUMBER(Z_PK INTEGER PRIMARY KEY AUTOINCREMENT, ZOWNER INTEGER, ZFULLNUMBER TEXT);
CREATE TABLE ZABCDEMAILADDRESS(Z_PK INTEGER PRIMARY KEY AUTOINCREMENT, ZOWNER INTEGER, ZADDRESS TEXT);`

// fixtures builds a Messages database and an address book in temp folders and points the test instance at
// them. Call it before start. The user's own stores are never opened.
//
//	Alice Smith  +15555550101                     3 texts (2 with "pizza")
//	Sam Lee      +15555550102                     1 text ("pizza")
//	Sam Park     +15555550103                     no texts
//	Carol Jones  +15555550104, carol@example.com  1 text, on the phone number only
//	Dana Two     +15555550105, dana@example.com   1 text on each
//	group chat "Climbing crew"                    1 text
func fixtures(t *testing.T) {
	t.Helper()
	open := func(path, schema string) *sql.DB {
		db, err := sql.Open("sqlite", "file:"+path)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(schema); err != nil {
			t.Fatal(err)
		}
		return db
	}
	exec := func(db *sql.DB, q string, args ...any) int64 {
		res, err := db.Exec(q, args...)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	bookDir := t.TempDir()
	book := open(filepath.Join(bookDir, "AddressBook-v22.abcddb"), bookSchema)
	for i, p := range []struct{ first, last, phone, email string }{
		{"Alice", "Smith", "+15555550101", ""}, {"Sam", "Lee", "+15555550102", ""}, {"Sam", "Park", "+15555550103", ""},
		{"Carol", "Jones", "+15555550104", "carol@example.com"}, {"Dana", "Two", "+15555550105", "dana@example.com"},
	} {
		pk := exec(book, "INSERT INTO ZABCDRECORD(ZFIRSTNAME,ZLASTNAME,ZUNIQUEID) VALUES(?,?,?)", p.first, p.last, fmt.Sprintf("ID-%d:ABPerson", i+1))
		exec(book, "INSERT INTO ZABCDPHONENUMBER(ZOWNER,ZFULLNUMBER) VALUES(?,?)", pk, p.phone)
		if p.email != "" {
			exec(book, "INSERT INTO ZABCDEMAILADDRESS(ZOWNER,ZADDRESS) VALUES(?,?)", pk, p.email)
		}
	}
	book.Close()
	t.Setenv("LANDLINE_ADDRESSBOOK_DIR", bookDir)

	chatPath := filepath.Join(t.TempDir(), "chat.db")
	chat := open(chatPath, chatSchema)
	at := time.Now().Add(-time.Hour)
	n := 0
	add := func(handle, guid, ident, name string, style int, texts ...string) {
		h := exec(chat, "INSERT INTO handle(id,service) VALUES(?,'iMessage')", handle)
		c := exec(chat, "INSERT INTO chat(guid,chat_identifier,display_name,style,service_name,account_login) VALUES(?,?,?,?,'iMessage','E:me@example.com')", guid, ident, name, style)
		for _, text := range texts {
			n++
			at = at.Add(time.Second)
			m := exec(chat, "INSERT INTO message(guid,text,handle_id,is_from_me,date,service) VALUES(?,?,?,0,?,'iMessage')", fmt.Sprintf("GUID-%03d", n), text, h, (at.Unix()-978307200)*1e9)
			exec(chat, "INSERT INTO chat_message_join(chat_id,message_id) VALUES(?,?)", c, m)
		}
	}
	add("+15555550101", "iMessage;-;+15555550101", "+15555550101", "", 45, "hello from alice", "pizza on friday?", "pizza it is")
	add("+15555550102", "iMessage;-;+15555550102", "+15555550102", "", 45, "sam wants pizza too")
	add("+15555550104", "iMessage;-;+15555550104", "+15555550104", "", 45, "carol on her phone")
	add("+15555550105", "iMessage;-;+15555550105", "+15555550105", "", 45, "dana by number")
	add("dana@example.com", "iMessage;-;dana@example.com", "dana@example.com", "", 45, "dana by mail address")
	add("+15555550109", "iMessage;+;chat900900900", "chat900900900", "Climbing crew", 43, "gym at six")
	chat.Close()
	t.Setenv("LANDLINE_CHAT_DB", chatPath)
}

func texts(body map[string]any, key string) []string {
	out := []string{}
	for _, m := range eventsOf(body, key) {
		out = append(out, fmt.Sprint(m["text"]))
	}
	return out
}

func TestToolsListIsTheCanonicalSetAndOldNamesAreHidden(t *testing.T) {
	e := start(t)
	full := e.agent("full", allScopes)
	if got := e.listed(full); !reflect.DeepEqual(got, canonicalTools) {
		t.Fatalf("tools/list for an agent with every scope:\n got %v\nwant %v", got, canonicalTools)
	}
	n := 0
	for scopes, want := range map[string][]string{
		"":                          {"rules_read", "whoami"},
		"events:read contacts:read": {"agent_send", "agents_list", "batch_ack", "batch_read", "batches_pending", "browser_gate_close", "browser_gate_open", "browser_gate_status", "contacts_find", "email_label", "events_since", "learnings_add", "notify_user", "rules_read", "thread_create", "thread_read", "thread_send", "threads_search", "voice_learn", "whoami"},
		defaultScopes("chatgpt"):    {"agent_send", "agents_list", "batch_ack", "batch_read", "batches_pending", "browser_gate_close", "browser_gate_open", "browser_gate_status", "calls_recent", "contacts_find", "conversation_read", "email_label", "events_since", "learnings_add", "messages_list", "notify_user", "rules_read", "thread_create", "thread_read", "thread_send", "threads_search", "voice_learn", "whoami"},
		defaultScopes("muse"): {"agent_send", "agents_list", "batch_ack", "batch_read", "batches_pending", "browser_gate_close", "browser_gate_open", "browser_gate_status", "calls_recent", "contacts_find", "conversation_read", "email_label", "email_read", "email_search", "events_since",
			"learnings_add", "messages_list", "notify_user", "rules_read", "thread_create", "thread_read", "thread_send", "threads_search", "voice_learn", "whoami"},
		"events:read whatsapp:read whatsapp:send": {"agent_send", "agents_list", "batch_ack", "batch_read", "batches_pending", "browser_gate_close", "browser_gate_open", "browser_gate_status", "conversation_read", "email_label", "events_since", "learnings_add", "message_send", "messages_list", "notify_user", "rules_read", "send_status", "thread_create", "thread_read", "thread_send", "threads_search", "voice_learn", "whoami"},
		"events:read email:send":                  {"agent_send", "agents_list", "batch_ack", "batch_read", "batches_pending", "browser_gate_close", "browser_gate_open", "browser_gate_status", "email_label", "email_send", "events_since", "learnings_add", "notify_user", "rules_read", "send_status", "thread_create", "thread_read", "thread_send", "threads_search", "voice_learn", "whoami"},
	} {
		n++
		if got := e.listed(e.agent(fmt.Sprintf("a%d", n), scopes)); !reflect.DeepEqual(got, want) {
			t.Errorf("tools/list for scopes %q:\n got %v\nwant %v", scopes, got, want)
		}
	}
	// Each tool has one description, an input schema and its safety marks.
	for _, tl := range e.mcp(full, "tools/list", nil)["tools"].([]any) {
		m := tl.(map[string]any)
		ann := m["annotations"].(map[string]any)
		if d, _ := m["description"].(string); len(d) < 20 || m["inputSchema"] == nil {
			t.Errorf("%v has no description or schema", m["name"])
		}
		if wantRO := map[string]bool{"send_status": false, "batch_ack": false, "messages_list": true, "contacts_find": true}; ann["readOnlyHint"] != wantRO[m["name"].(string)] {
			if _, checked := wantRO[m["name"].(string)]; checked {
				t.Errorf("%v readOnlyHint is %v", m["name"], ann["readOnlyHint"])
			}
		}
	}
	// Old names are hidden: not in tools/list, not in the skill.
	raw, _ := json.Marshal(e.mcp(full, "tools/list", nil))
	req, _ := http.NewRequest("GET", e.url+"/skill.md", nil)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	skill := string(b)
	for _, old := range oldToolNames {
		if strings.Contains(string(raw), `"name":"`+old+`"`) {
			t.Errorf("the old name %s is in tools/list", old)
		}
		// As a tool name: at a word boundary, where no letter or underscore joins it to a longer name.
		// "search" and "ack" are also English words, so for them only the tool forms count: name( and | name |.
		pat := `(^|[^a-z_])` + old + `($|[^a-z_])`
		if old == "search" || old == "ack" {
			pat = `(^|[^a-z_])` + old + `(\(|\*\*| \|)`
		}
		if loc := regexp.MustCompile(pat).FindStringIndex(skill); loc != nil {
			t.Errorf("the old name %s is in /skill.md: %q", old, skill[max(loc[0]-30, 0):min(loc[1]+30, len(skill))])
		}
		if _, isAlias := toolAliases[old]; !isAlias {
			t.Errorf("%s is not an alias any more", old)
		}
	}
	inSkill := []string{}
	for _, m := range regexp.MustCompile(`(?m)^- \*\*([a-z_]+)\*\*\(`).FindAllStringSubmatch(skill, -1) {
		inSkill = append(inSkill, m[1])
	}
	sort.Strings(inSkill)
	if !reflect.DeepEqual(inSkill, canonicalTools) {
		t.Errorf("the skill teaches %v, want the canonical set", inSkill)
	}
	for _, want := range []string{"## Connect (once)", "/oauth/device", "## Which tool when", "| Read one thread | conversation_read |", "## Scheduled check"} {
		if !strings.Contains(skill, want) {
			t.Errorf("the skill lacks %q", want)
		}
	}
	// Every alias points at a canonical tool.
	for old, al := range toolAliases {
		if i := sort.SearchStrings(canonicalTools, al.To); i >= len(canonicalTools) || canonicalTools[i] != al.To {
			t.Errorf("alias %s points at %s, which is not a canonical tool", old, al.To)
		}
	}
}

func TestOldNamesGiveTheSameResultAsTheCanonicalTools(t *testing.T) {
	fixtures(t)
	e := start(t)
	tok := e.agent("a", allScopes)
	a := e.s.S.Agent("a")
	a.Config["send"] = "allow"
	e.s.S.SaveAgent(*a, "")
	for i := 0; i < 2; i++ {
		e.publish("doorbell", fmt.Sprintf("ring number %d", i))
	}
	batch := e.s.S.BatchesInState("open")[0]
	e.s.S.UpdateBatch(batch.ID, map[string]any{"state": "waiting"})
	seq := float64(e.s.S.BatchEvents(batch.ID)[0].Seq)
	pending := func(id string) string {
		e.s.S.NewSend(store.Send{ID: id, AgentID: "a", Idem: id, Channel: "whatsapp", Recipient: "+15555550100", Preview: "hi"}, id)
		return id
	}
	same := func(old string, oldArgs map[string]any, canonical string, args map[string]any) {
		t.Helper()
		c1, viaOld := e.tool(tok, old, oldArgs)
		c2, direct := e.tool(tok, canonical, args)
		if c1 != c2 || !reflect.DeepEqual(viaOld, direct) || len(direct) == 0 {
			t.Errorf("REST %s and %s differ:\n %d %v\n %d %v", old, canonical, c1, viaOld, c2, direct)
		}
		bad := []string{}
		if upperKeys(canonical, direct, &bad); len(bad) > 0 {
			t.Errorf("%s: keys with an upper-case letter: %v", canonical, bad)
		}
		res := e.mcp(tok, "tools/call", map[string]any{"name": old, "arguments": oldArgs})
		if c2 == 200 {
			if got, _ := res["structuredContent"].(map[string]any); !reflect.DeepEqual(got, direct) {
				t.Errorf("MCP %s differs from %s:\n %v\n %v", old, canonical, got, direct)
			}
		} else if res["isError"] != true || !strings.Contains(fmt.Sprint(res["content"]), fmt.Sprint(direct["code"])) {
			t.Errorf("MCP %s: want the error %v, got %v", old, direct["code"], res)
		}
	}
	same("read_batch", map[string]any{"batch_id": batch.ID}, "batch_read", map[string]any{"batch_id": batch.ID})
	same("search", map[string]any{"query": "ring number"}, "events_since", map[string]any{"query": "ring number"})
	same("conversations_recent", map[string]any{"limit": 3}, "messages_list", map[string]any{"limit": 3})
	same("messages_search", map[string]any{"query": "pizza"}, "messages_list", map[string]any{"query": "pizza"})
	same("contacts_search", map[string]any{"query": "Sam", "limit": 5}, "contacts_find", map[string]any{"query": "Sam", "limit": 5})
	same("contact_get", map[string]any{"id": "ID-1"}, "contacts_find", map[string]any{"id": "ID-1"})
	same("send_reconcile", map[string]any{"id": pending("snd_a")}, "send_status", map[string]any{"id": "snd_a"})
	// One event of two: the batch stays waiting, and a repeat gives the same answer.
	same("event_ack", map[string]any{"seq": seq, "outcome": "notified"}, "batch_ack", map[string]any{"seq": seq, "outcome": "notified"})
	if st := e.s.S.Batch(batch.ID).State; st != "waiting" {
		t.Fatalf("the batch is %s after one event of two", st)
	}
	same("ack", map[string]any{"batch_id": batch.ID, "outcome": "no_action"}, "batch_ack", map[string]any{"batch_id": batch.ID, "outcome": "no_action"})
	if st := e.s.S.Batch(batch.ID).State; st != "acked" {
		t.Fatalf("the batch is %s after ack", st)
	}
	// send_revoke is send_status with revoke: the first call cancels, every later call says why it cannot.
	code, first := e.tool(tok, "send_revoke", map[string]any{"id": pending("snd_b")})
	code2, second := e.tool(tok, "send_status", map[string]any{"id": pending("snd_c"), "revoke": true})
	if code != 200 || code2 != 200 || first["revoked"] != true || second["revoked"] != true || first["state"] != second["state"] || first["state"] != "refused" {
		t.Fatalf("revoke through the old and the new name: %d %v / %d %v", code, first, code2, second)
	}
	same("send_revoke", map[string]any{"id": "snd_b"}, "send_status", map[string]any{"id": "snd_b", "revoke": true})
	if got := e.mcp(tok, "tools/call", map[string]any{"name": "send_revoke", "arguments": map[string]any{"id": pending("snd_d")}})["structuredContent"].(map[string]any); got["revoked"] != true {
		t.Errorf("send_revoke over MCP: %v", got)
	}
	// What the old shapes promised still holds: these are the fields the regression script and old skills read.
	_, convs := e.tool(tok, "conversations_recent", map[string]any{"limit": 3})
	if raw, _ := json.Marshal(convs); !strings.Contains(string(raw), `"last_at"`) || len(eventsOf(convs, "conversations")) != 3 {
		t.Errorf("conversations_recent: %s", raw)
	}
	_, found := e.tool(tok, "contacts_search", map[string]any{"query": "Sam"})
	if raw, _ := json.Marshal(found); !strings.Contains(string(raw), `"name"`) || len(eventsOf(found, "contacts")) != 2 {
		t.Errorf("contacts_search: %s", raw)
	}
	// An alias checks the scope of its canonical tool.
	plain := e.agent("plain", "events:read")
	for _, old := range []string{"conversations_recent", "messages_search", "contacts_search", "contact_get", "send_revoke", "send_reconcile"} {
		if code, body := e.tool(plain, old, map[string]any{"id": "x", "query": "x"}); code != 403 || body["code"] != "scope_missing" {
			t.Errorf("%s without its scope: %d %v", old, code, body)
		}
	}
}

func TestBatchAckWithSeqAcknowledgesOneEvent(t *testing.T) {
	e := start(t)
	tok := e.agent("a", "events:read")
	e.publish("doorbell", "first ring")
	e.publish("doorbell", "second ring")
	b := e.s.S.BatchesInState("open")[0]
	e.s.S.UpdateBatch(b.ID, map[string]any{"state": "waiting"})
	_, read := e.tool(tok, "batch_read", map[string]any{"batch_id": b.ID})
	evs := eventsOf(read, "events")
	if len(evs) != 2 || !strings.Contains(fmt.Sprint(read["then"]), "batch_ack") || strings.Contains(fmt.Sprint(read["then"]), "event_ack") {
		t.Fatalf("batch_read: %v", read)
	}
	if code, body := e.tool(tok, "batch_ack", map[string]any{"outcome": "no_action"}); code != 404 || body["fix"] == nil {
		t.Errorf("batch_ack with no batch and no event: %d %v", code, body)
	}
	code, body := e.tool(tok, "batch_ack", map[string]any{"seq": evs[0]["seq"], "outcome": "notified", "note": "told the user"})
	if code != 200 || body["seq"] != evs[0]["seq"] || len(body["batches_acked"].([]any)) != 0 {
		t.Fatalf("batch_ack with seq: %d %v", code, body)
	}
	if got := e.s.S.Batch(b.ID); got.State != "waiting" || len(e.s.S.BatchAcks("a", b.ID)) != 1 {
		t.Fatalf("after one event the batch is %s with %d acknowledgements", got.State, len(e.s.S.BatchAcks("a", b.ID)))
	}
	_, read = e.tool(tok, "batch_read", map[string]any{"batch_id": b.ID})
	if ack, _ := eventsOf(read, "events")[0]["ack"].(map[string]any); ack["outcome"] != "notified" || eventsOf(read, "events")[1]["ack"] != nil {
		t.Errorf("batch_read after one event: %v", read)
	}
	code, body = e.tool(tok, "batch_ack", map[string]any{"event_id": evs[1]["id"], "outcome": "replied"})
	if code != 200 || len(body["batches_acked"].([]any)) != 1 || body["batches_acked"].([]any)[0] != b.ID {
		t.Fatalf("batch_ack with event_id for the last event: %d %v", code, body)
	}
	if got := e.s.S.Batch(b.ID); got.State != "acked" || got.Outcome != "replied" {
		t.Fatalf("the batch did not complete by itself: state %s outcome %s", got.State, got.Outcome)
	}
	// Without seq and event_id the whole batch is acknowledged.
	e.publish("doorbell", "third ring")
	e.publish("doorbell", "fourth ring")
	b2 := e.s.S.BatchesInState("open")[0]
	e.s.S.UpdateBatch(b2.ID, map[string]any{"state": "waiting"})
	if code, body := e.tool(tok, "batch_ack", map[string]any{"batch_id": b2.ID, "outcome": "no_action"}); code != 200 || body["batch_id"] != b2.ID || e.s.S.Batch(b2.ID).State != "acked" {
		t.Errorf("batch_ack for a whole batch: %d %v", code, body)
	}
	if code, body := e.tool(e.agent("other", "events:read"), "batch_ack", map[string]any{"seq": evs[0]["seq"], "outcome": "no_action"}); code != 404 || body["code"] != "unknown_event" {
		t.Errorf("batch_ack for an event of another agent: %d %v", code, body)
	}
}

func TestEventsSinceFilters(t *testing.T) {
	e := start(t)
	tok := e.agent("a", core.ReadScopes)
	for i, src := range []string{"imessage", "email", "doorbell", "imessage", "email"} {
		if _, err := e.s.P.Publish(&store.Event{Source: src, Kind: "message", Actor: "x@example.com", Subject: fmt.Sprintf("subject %d", i), Text: fmt.Sprintf("apple %d %s", i, map[bool]string{true: "banana", false: "cherry"}[i%2 == 0])}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(args map[string]any) ([]map[string]any, map[string]any) {
		t.Helper()
		code, body := e.tool(tok, "events_since", args)
		if _, isBool := body["truncated"].(bool); code != 200 || !isBool {
			t.Fatalf("events_since %v: %d %v", args, code, body)
		}
		return eventsOf(body, "events"), body
	}
	if evs, body := get(map[string]any{"cursor": 0}); len(evs) != 5 || evs[0]["seq"].(float64) > evs[4]["seq"].(float64) || body["next_cursor"] != float64(e.s.S.MaxSeq()) || body["truncated"] != false {
		t.Errorf("no filter: %d events, %v", len(evs), body["next_cursor"])
	}
	if evs, _ := get(map[string]any{"cursor": 0, "source": "email"}); len(evs) != 2 || evs[0]["source"] != "email" || evs[1]["source"] != "email" {
		t.Errorf("source=email: %v", evs)
	}
	if evs, _ := get(map[string]any{"cursor": 0, "source": "email, doorbell"}); len(evs) != 3 {
		t.Errorf("source list: %d events", len(evs))
	}
	evs, body := get(map[string]any{"query": "banana"})
	if len(evs) != 3 || evs[0]["seq"].(float64) < evs[2]["seq"].(float64) || body["truncated"] != false {
		t.Errorf("query: %d events (want 3, newest first): %v", len(evs), evs)
	}
	for _, ev := range evs {
		if !strings.Contains(ev["text"].(string), "banana") {
			t.Errorf("query returned %v", ev["text"])
		}
	}
	if evs, _ := get(map[string]any{"query": "banana", "source": "imessage"}); len(evs) != 1 || evs[0]["source"] != "imessage" {
		t.Errorf("query and source: %v", evs)
	}
	if evs, _ := get(map[string]any{"query": "subject 2"}); len(evs) != 1 || evs[0]["source"] != "doorbell" {
		t.Errorf("query in the subject: %v", evs)
	}
	if evs, body := get(map[string]any{"query": "apple", "limit": 2}); len(evs) != 2 || body["truncated"] != true {
		t.Errorf("query at its limit: %d events, truncated=%v", len(evs), body["truncated"])
	}
	if evs, body := get(map[string]any{"cursor": 0, "limit": 2}); len(evs) != 2 || body["truncated"] != true || body["next_cursor"] != evs[1]["seq"] {
		t.Errorf("stream at its limit: %d events, %v", len(evs), body)
	}
	if evs, _ := get(map[string]any{"cursor": 0, "since": "1h"}); len(evs) != 5 {
		t.Errorf("since 1h: %d events", len(evs))
	}
	if evs, _ := get(map[string]any{"cursor": 0, "since": time.Now().Add(time.Hour).Format(time.RFC3339)}); len(evs) != 0 {
		t.Errorf("since a time after now: %d events", len(evs))
	}
	if evs, _ := get(map[string]any{"query": "apple", "since": time.Now().Add(time.Hour).Format(time.RFC3339)}); len(evs) != 0 {
		t.Errorf("query since a time after now: %d events", len(evs))
	}
	if code, body := e.tool(tok, "events_since", map[string]any{"since": "last tuesday-ish"}); code != 400 || body["fix"] == nil {
		t.Errorf("a time that cannot be read: %d %v", code, body)
	}
	// A filter never opens a source the agent holds no scope for.
	mail := e.agent("mail", "events:read email:read")
	if _, body := e.tool(mail, "events_since", map[string]any{"query": "apple", "source": "imessage"}); len(eventsOf(body, "events")) != 0 {
		t.Errorf("an agent named a source it may not read: %v", body)
	}
}

func TestMessagesListRecentConversationsAndSearch(t *testing.T) {
	fixtures(t)
	e := start(t)
	tok := e.agent("a", "events:read messages:read whatsapp:read")
	for _, text := range []string{"whatsapp pizza order", "whatsapp hello"} {
		e.s.P.Publish(&store.Event{Source: "whatsapp", Kind: "message", Actor: "15555550101@s.whatsapp.net", ActorName: "Alice Smith", Conversation: "15555550101@s.whatsapp.net", Text: text})
	}
	e.s.P.Publish(&store.Event{Source: "whatsapp", Kind: "message", Actor: "15555550177@s.whatsapp.net", Conversation: "15555550177@s.whatsapp.net", Text: "pizza from a stranger"})
	list := func(token string, args map[string]any) map[string]any {
		t.Helper()
		code, body := e.tool(token, "messages_list", args)
		if _, isBool := body["truncated"].(bool); code != 200 || !isBool {
			t.Fatalf("messages_list %v: %d %v", args, code, body)
		}
		return body
	}
	// No filter: the recent conversations, with names.
	body := list(tok, nil)
	names, sources := map[string]bool{}, map[string]int{}
	for _, c := range eventsOf(body, "conversations") {
		names[fmt.Sprint(c["name"])] = true
		sources[fmt.Sprint(c["source"])]++
		if c["id"] == "" || c["last_at"] == nil {
			t.Errorf("a conversation without id or last_at: %v", c)
		}
	}
	if body["messages"] != nil || sources["imessage"] != 6 || sources["whatsapp"] != 2 || !names["Alice Smith"] || !names["Sam Lee"] || !names["Climbing crew"] || body["truncated"] != false {
		t.Fatalf("recent conversations: %v", body)
	}
	if first := eventsOf(body, "conversations")[0]; first["name"] != "Climbing crew" || first["group"] != true {
		t.Errorf("the newest conversation is not first: %v", first)
	}
	if body := list(tok, map[string]any{"limit": 2}); len(eventsOf(body, "conversations")) != 4 || body["truncated"] != true { // 2 of each source; Messages has more
		t.Errorf("limit 2: %d conversations, truncated=%v", len(eventsOf(body, "conversations")), body["truncated"])
	}
	// With a filter: a search across the Messages history and the saved WhatsApp events.
	body = list(tok, map[string]any{"query": "pizza"})
	got := texts(body, "messages")
	sort.Strings(got)
	if want := []string{"pizza from a stranger", "pizza it is", "pizza on friday?", "sam wants pizza too", "whatsapp pizza order"}; !reflect.DeepEqual(got, want) || body["conversations"] != nil || body["truncated"] != false {
		t.Fatalf("query pizza:\n got %v\nwant %v", got, want)
	}
	if got := texts(list(tok, map[string]any{"query": "pizza", "source": "imessage"}), "messages"); len(got) != 3 || got[0] != "sam wants pizza too" {
		t.Errorf("source imessage, newest first: %v", got)
	}
	if got := texts(list(tok, map[string]any{"source": "whatsapp"}), "messages"); len(got) != 3 {
		t.Errorf("source whatsapp with no words: %v", got)
	}
	for _, person := range []string{"+15555550101", "(555) 555-0101", "Alice Smith", "alice"} {
		got := texts(list(tok, map[string]any{"query": "pizza", "person": person}), "messages")
		sort.Strings(got)
		if want := []string{"pizza it is", "pizza on friday?", "whatsapp pizza order"}; !reflect.DeepEqual(got, want) {
			t.Errorf("person %q: %v", person, got)
		}
	}
	if got := texts(list(tok, map[string]any{"person": "+15555550101", "source": "imessage"}), "messages"); len(got) != 3 {
		t.Errorf("person with no words: %v", got)
	}
	body = list(tok, map[string]any{"query": "pizza", "person": "Sam"})
	if len(eventsOf(body, "messages")) != 0 || len(eventsOf(body, "candidates")) != 2 {
		t.Errorf("a person name that two contacts share: %v", body)
	}
	if got := texts(list(tok, map[string]any{"since": "10d", "source": "imessage"}), "messages"); len(got) != 8 {
		t.Errorf("since 10d: %d messages", len(got))
	}
	if got := texts(list(tok, map[string]any{"since": time.Now().Add(time.Hour).Format(time.RFC3339)}), "messages"); len(got) != 0 {
		t.Errorf("since a time after now: %v", got)
	}
	if body := list(tok, map[string]any{"query": "pizza", "source": "imessage", "limit": 2}); len(eventsOf(body, "messages")) != 2 || body["truncated"] != true {
		t.Errorf("search at its limit: %v", body)
	}
	if code, body := e.tool(tok, "messages_list", map[string]any{"source": "fax"}); code != 400 || body["fix"] == nil {
		t.Errorf("unknown source: %d %v", code, body)
	}
	// Each source needs its own scope.
	wa := e.agent("wa", "events:read whatsapp:read")
	if got := texts(list(wa, map[string]any{"query": "pizza"}), "messages"); len(got) != 2 {
		t.Errorf("an agent with whatsapp:read only: %v", got)
	}
	if body := list(wa, nil); len(eventsOf(body, "conversations")) != 2 {
		t.Errorf("recent conversations with whatsapp:read only: %v", body)
	}
	if code, body := e.tool(wa, "messages_list", map[string]any{"query": "pizza", "source": "imessage"}); code != 403 || body["code"] != "scope_missing" {
		t.Errorf("source imessage without messages:read: %d %v", code, body)
	}
	if code, body := e.tool(e.agent("none", "events:read"), "messages_list", nil); code != 403 || body["code"] != "scope_missing" {
		t.Errorf("messages_list without a message scope: %d %v", code, body)
	}
}

func TestConversationReadByNameGivesCandidatesWhenTheNameIsNotClear(t *testing.T) {
	fixtures(t)
	e := start(t)
	tok := e.agent("a", "events:read messages:read")
	read := func(id string) map[string]any {
		t.Helper()
		code, body := e.tool(tok, "conversation_read", map[string]any{"id": id})
		if code != 200 {
			t.Fatalf("conversation_read %q: %d %v", id, code, body)
		}
		return body
	}
	alice := []string{"hello from alice", "pizza on friday?", "pizza it is"}
	for _, id := range []string{"+15555550101", "iMessage;-;+15555550101", "Alice Smith", "alice smith", "Alice"} { // one match
		body := read(id)
		if got := texts(body, "messages"); !reflect.DeepEqual(got, alice) || body["candidates"] != nil || body["truncated"] != false {
			t.Errorf("conversation_read %q: %v", id, body)
		}
	}
	if res, _ := read("Alice Smith")["resolved"].(map[string]any); res["id"] != "+15555550101" {
		t.Errorf("the answer does not say which number the name meant: %v", res)
	}
	// Two contacts share the name: candidates, and no messages.
	body := read("Sam")
	cands := eventsOf(body, "candidates")
	ids := []string{}
	for _, c := range cands {
		ids = append(ids, fmt.Sprint(c["id"]))
		if c["name"] == nil || c["kind"] != "phone" {
			t.Errorf("a candidate without name or kind: %v", c)
		}
	}
	sort.Strings(ids)
	if len(eventsOf(body, "messages")) != 0 || !reflect.DeepEqual(ids, []string{"+15555550102", "+15555550103"}) || body["note"] == nil {
		t.Fatalf("a name with two matches: %v", body)
	}
	if got := texts(read(ids[0]), "messages"); !reflect.DeepEqual(got, []string{"sam wants pizza too"}) {
		t.Errorf("the id of a candidate: %v", got)
	}
	if got := texts(read("Sam Lee"), "messages"); !reflect.DeepEqual(got, []string{"sam wants pizza too"}) {
		t.Errorf("the full name of one of them: %v", got)
	}
	// One contact with two handles: the one that has messages is read; when both have, the agent chooses.
	if got := texts(read("Carol Jones"), "messages"); !reflect.DeepEqual(got, []string{"carol on her phone"}) {
		t.Errorf("a contact with one used handle: %v", got)
	}
	if body := read("Dana Two"); len(eventsOf(body, "messages")) != 0 || len(eventsOf(body, "candidates")) != 2 {
		t.Errorf("a contact with two used handles: %v", body)
	}
	if got := texts(read("climbing"), "messages"); !reflect.DeepEqual(got, []string{"gym at six"}) {
		t.Errorf("a group chat by name: %v", got)
	}
	if body := read("Nobody Known"); len(eventsOf(body, "messages")) != 0 || body["candidates"] != nil {
		t.Errorf("an unknown name: %v", body)
	}
	if body := e.mcp(tok, "tools/call", map[string]any{"name": "conversation_read", "arguments": map[string]any{"id": "Alice Smith", "limit": 2}})["structuredContent"].(map[string]any); len(eventsOf(body, "messages")) != 2 || body["truncated"] != true {
		t.Errorf("limit 2: %v", body)
	}
	if code, body := e.tool(e.agent("wa", "events:read whatsapp:read"), "conversation_read", map[string]any{"id": "Alice Smith"}); code != 403 || body["code"] != "scope_missing" {
		t.Errorf("a name without messages:read: %d %v", code, body)
	}
}

func TestContactsFindByIdAndByQuery(t *testing.T) {
	fixtures(t)
	e := start(t)
	tok := e.agent("a", "events:read contacts:read")
	code, body := e.tool(tok, "contacts_find", map[string]any{"query": "Sam"})
	found := eventsOf(body, "contacts")
	if code != 200 || len(found) != 2 || found[0]["name"] != "Sam Lee" || found[1]["name"] != "Sam Park" || body["truncated"] != false {
		t.Fatalf("query: %d %v", code, body)
	}
	if _, body := e.tool(tok, "contacts_find", map[string]any{"query": "5555550104"}); len(eventsOf(body, "contacts")) != 1 || eventsOf(body, "contacts")[0]["name"] != "Carol Jones" {
		t.Errorf("query by number: %v", body)
	}
	if _, body := e.tool(tok, "contacts_find", map[string]any{"query": "5555", "limit": 2}); len(eventsOf(body, "contacts")) != 2 || body["truncated"] != true {
		t.Errorf("query at its limit: %v", body)
	}
	code, body = e.tool(tok, "contacts_find", map[string]any{"id": found[1]["id"]})
	if one := eventsOf(body, "contacts"); code != 200 || len(one) != 1 || one[0]["name"] != "Sam Park" || fmt.Sprint(one[0]["phones"]) != "[+15555550103]" {
		t.Errorf("id: %d %v", code, body)
	}
	if code, body := e.tool(tok, "contacts_find", map[string]any{"id": "ID-999"}); code != 400 || body["fix"] == nil {
		t.Errorf("unknown id: %d %v", code, body)
	}
	if code, body := e.tool(tok, "contacts_find", nil); code != 400 || body["fix"] == nil {
		t.Errorf("no id and no query: %d %v", code, body)
	}
	if code, body := e.tool(e.agent("none", "events:read"), "contacts_find", map[string]any{"query": "Sam"}); code != 403 || body["code"] != "scope_missing" {
		t.Errorf("without contacts:read: %d %v", code, body)
	}
}

func TestSendStatusReportsDeliveryAndRevokes(t *testing.T) {
	e := start(t)
	tok := e.agent("s", "events:read whatsapp:read whatsapp:send")
	a := e.s.S.Agent("s")
	a.Config["send"] = "allow"
	e.s.S.SaveAgent(*a, "")
	e.s.S.NewSend(store.Send{ID: "snd_1", AgentID: "s", Idem: "k1", Channel: "whatsapp", Recipient: "+15555550100", Preview: "hi"}, "h1")
	code, body := e.tool(tok, "send_status", map[string]any{"id": "snd_1"})
	if code != 200 || body["state"] != "pending" || body["delivered"] != "unknown" || body["revoked"] != nil {
		t.Fatalf("send_status: %d %v", code, body)
	}
	if code, body := e.tool(tok, "send_status", map[string]any{"id": "snd_1", "revoke": false}); code != 200 || body["state"] != "pending" {
		t.Errorf("revoke: false changed the send: %d %v", code, body)
	}
	code, body = e.tool(tok, "send_status", map[string]any{"id": "snd_1", "revoke": true})
	if code != 200 || body["revoked"] != true || body["state"] != "refused" || body["delivered"] != false {
		t.Fatalf("send_status with revoke: %d %v", code, body)
	}
	if code, body := e.tool(tok, "send_status", map[string]any{"id": "snd_1"}); code != 200 || body["state"] != "refused" || body["delivered"] != false {
		t.Errorf("send_status after the revoke: %d %v", code, body)
	}
	if code, body := e.tool(tok, "send_status", map[string]any{"id": "snd_1", "revoke": true}); code != 409 || body["code"] != "not_revocable" || body["fix"] == nil {
		t.Errorf("a second revoke: %d %v", code, body)
	}
	// What the source reported decides "delivered".
	e.s.S.NewSend(store.Send{ID: "snd_2", AgentID: "s", Idem: "k2", Channel: "imessage", Recipient: "+15555550100", Preview: "hi"}, "h2")
	e.s.S.SetSend("snd_2", "accepted", "", "GUID-1")
	if _, body := e.tool(tok, "send_status", map[string]any{"id": "snd_2"}); body["state"] != "accepted" || body["delivered"] != "unknown" {
		t.Errorf("accepted with no receipt: %v", body)
	}
	e.s.S.SetSend("snd_2", "accepted", deliveredNote, "GUID-1")
	if _, body := e.tool(tok, "send_status", map[string]any{"id": "snd_2"}); body["delivered"] != true {
		t.Errorf("accepted with a receipt: %v", body)
	}
	// A send that failed was not delivered. WhatsApp is not linked here: nothing goes out.
	a = e.s.S.Agent("s")
	a.Config["send"] = "allow"
	e.s.S.SaveAgent(*a, "")
	if code, body := e.tool(tok, "message_send", map[string]any{"to": "+15555550100", "text": "hello", "channel": "whatsapp", "idempotency_key": "k3"}); code != 502 || body["code"] != "send_failed" {
		t.Fatalf("message_send on an unlinked channel: %d %v", code, body)
	}
	failed := ""
	for _, x := range e.s.S.RecentSends(10) {
		if x.Idem == "k3" {
			failed = x.ID
		}
	}
	if code, body := e.tool(tok, "send_status", map[string]any{"id": failed}); code != 200 || body["state"] != "failed" || body["delivered"] != false {
		t.Errorf("a failed send reports state failed and delivered false: %d %v", code, body)
	}
	if code, body := e.tool(e.agent("other", "events:read whatsapp:send"), "send_status", map[string]any{"id": "snd_1", "revoke": true}); code == 200 {
		t.Errorf("another agent revoked the send: %v", body)
	}
	if code, body := e.tool(e.agent("reader", "events:read whatsapp:read"), "send_status", map[string]any{"id": "snd_1"}); code != 403 || body["code"] != "scope_missing" {
		t.Errorf("send_status without a send scope: %d %v", code, body)
	}
}

// approve runs the device flow for a client name and returns the access token and the agent it made.
func (e *env) approve(name, scope, ip string) (string, *store.Agent) {
	e.t.Helper()
	_, dev, _ := e.do("POST", "/oauth/device", "", map[string]string{"client_name": name, "scope": scope}, "X-Forwarded-For", ip)
	dc, _ := dev["device_code"].(string)
	if dc == "" {
		e.t.Fatalf("device flow for %s did not start: %v", name, dev)
	}
	for i := 0; i < 200; i++ {
		code, tok, _ := e.do("POST", "/oauth/token", "", map[string]string{"grant_type": "urn:ietf:params:oauth:grant-type:device_code", "device_code": dc})
		if code == 200 {
			access := tok["access_token"].(string)
			_, who, _ := e.do("POST", "/v1/tools/whoami", access, nil)
			return access, e.s.S.Agent(fmt.Sprint(who["agent"]))
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.t.Fatalf("the device flow for %s was never approved", name)
	return "", nil
}

func TestDefaultScopesByProduct(t *testing.T) {
	native := "events:read messages:read whatsapp:read contacts:read calls:read email:notify"
	for product, want := range map[string]string{
		"chatgpt": native, "claude": native, "claude-code": core.ReadScopes, "codex": core.ReadScopes, "gemini": native, "gemini-cli": native, "antigravity": core.ReadScopes, "claude-desktop": native,
		"muse": core.ReadScopes, "openclaw": core.ReadScopes, "hermes": core.ReadScopes, "webhook": core.ReadScopes, "local": core.ReadScopes,
		"grok": core.ReadScopes, "agent": core.ReadScopes, "": core.ReadScopes, "something-new": core.ReadScopes,
	} {
		got := defaultScopes(product)
		if got != want {
			t.Errorf("defaultScopes(%q) = %q, want %q", product, got, want)
		}
		if core.HasScope(got, "email:read") == core.HasScope(got, ScopeEmailNotify) || !core.HasScope(got, "events:read") {
			t.Errorf("defaultScopes(%q) must hold events:read and exactly one of email:read and email:notify: %q", product, got)
		}
		for _, never := range strings.Fields(core.SendScopes + " " + core.ExtraScopes) {
			if core.HasScope(got, never) {
				t.Errorf("defaultScopes(%q) holds %s", product, never)
			}
		}
	}
	for in, want := range map[[2]string]string{{"local", "gemini-cli"}: "gemini-cli", {"local", "gemini-cli-2"}: "gemini-cli", {"codex", "inbox"}: "codex", {"webhook", "claude"}: "webhook", {"local", "my-tool"}: "my-tool"} {
		if got := productOf(in[0], in[1], nil); got != want {
			t.Errorf("productOf(%q, %q) = %q, want %q", in[0], in[1], got, want)
		}
	}
	if got := productOf("local", "work", map[string]string{"product": "antigravity"}); got != "antigravity" {
		t.Errorf("the product in the config must win: %q", got)
	}

	// Each way to connect uses the same defaults.
	e := start(t)
	ids := []string{"codex", "claude-code", "hook-9", "gemini-cli", "antigravity", "claude-desktop", "openclaw", "hermes", "my-tool", "work"}
	t.Cleanup(func() {
		for _, id := range ids {
			osx.DeleteSecret("agent:" + id)
			osx.DeleteSecret("hook:" + id)
		}
	})
	for _, c := range []struct{ kind, id, want string }{{"codex", "codex", core.ReadScopes}, {"claude-code", "claude-code", core.ReadScopes}, {"webhook", "hook-9", core.ReadScopes}} {
		a, _, err := e.s.ConnectLocal(c.kind, c.id, c.id, map[string]string{})
		if err != nil || a.Scopes != c.want {
			t.Errorf("ConnectLocal(%s): %v, scopes %q, want %q", c.kind, err, a.Scopes, c.want)
		}
	}
	for _, c := range []struct{ id, product, want string }{{"gemini-cli", "", native}, {"antigravity", "", core.ReadScopes}, {"claude-desktop", "", native}, {"openclaw", "", core.ReadScopes},
		{"hermes", "", core.ReadScopes}, {"my-tool", "", core.ReadScopes}, {"work", "gemini-cli", native}} {
		code, out, _ := e.do("POST", "/v1/agents", "admin-secret", map[string]string{"kind": "local", "id": c.id, "name": c.id, "product": c.product})
		if a := e.s.S.Agent(c.id); code != 200 || a == nil || a.Scopes != c.want {
			t.Errorf("POST /v1/agents local %s: %d %v", c.id, code, out)
		}
	}
	// OAuth and the device flow: the agent asked for nothing, so "Allow" gives the defaults of its kind.
	for i, c := range []struct{ name, want string }{{"ChatGPT", native}, {"Claude", native}, {"Gemini", native}, {"Muse", core.ReadScopes}, {"Some Script", core.ReadScopes}} {
		if _, a := e.approve(c.name, "", fmt.Sprintf("198.51.100.%d", 40+i)); a == nil || !sameScopes(a.Scopes, c.want) {
			t.Errorf("device flow for %s: %+v, want %q", c.name, a, c.want)
		}
	}
}

func TestConsentButtonsAllowReadOnlyDeny(t *testing.T) {
	everything := core.ReadScopes + " " + core.SendScopes
	native := defaultScopes("chatgpt")
	if got := readOnlyGrant("chatgpt", everything); !sameScopes(got, native) {
		t.Errorf("Read only for ChatGPT that asked for everything: %q", got)
	}
	if got := readOnlyGrant("muse", everything); !sameScopes(got, core.ReadScopes) {
		t.Errorf("Read only for Muse that asked for everything: %q", got)
	}
	if got := readOnlyGrant("chatgpt", "events:read contacts:read"); !sameScopes(got, "events:read contacts:read") {
		t.Errorf("Read only never gives more than the agent asked for: %q", got)
	}
	if got := grantFor("chatgpt", everything+" codes:read made:up"); !sameScopes(got, everything) {
		t.Errorf("Allow gives what was asked and is supported: %q", got)
	}
	for i, c := range []struct{ button, name, want string }{
		{"Allow", "ChatGPT", everything}, {"Read only", "ChatGPT", native}, {"Read only", "Muse", core.ReadScopes}, {"Allow", "Muse", everything},
	} {
		t.Setenv("LANDLINE_TEST_CONSENT", c.button)
		e := start(t)
		t.Setenv("LANDLINE_TEST_CONSENT", c.button) // start sets its own default
		tok, a := e.approve(c.name, everything, fmt.Sprintf("198.51.100.%d", 60+i))
		if a == nil || !sameScopes(a.Scopes, c.want) {
			t.Errorf("%s pressed for %s: scopes %+v, want %q", c.button, c.name, a, c.want)
			continue
		}
		list := strings.Join(e.listed(tok), " ")
		if hasMail := strings.Contains(list, "email_search"); hasMail != core.HasScope(c.want, "email:read") {
			t.Errorf("%s pressed for %s: the email tools are listed=%v", c.button, c.name, hasMail)
		}
		if strings.Contains(list, "message_send") != core.HasScope(c.want, "messages:send") {
			t.Errorf("%s pressed for %s: message_send listing is wrong: %s", c.button, c.name, list)
		}
	}
	t.Setenv("LANDLINE_TEST_CONSENT", "Deny")
	e := start(t)
	t.Setenv("LANDLINE_TEST_CONSENT", "Deny")
	_, dev, _ := e.do("POST", "/oauth/device", "", map[string]string{"client_name": "ChatGPT"}, "X-Forwarded-For", "198.51.100.99")
	denied := false
	for i := 0; i < 200 && !denied; i++ {
		_, tok, _ := e.do("POST", "/oauth/token", "", map[string]string{"grant_type": "urn:ietf:params:oauth:grant-type:device_code", "device_code": dev["device_code"].(string)})
		denied = tok["error"] == "access_denied"
		time.Sleep(20 * time.Millisecond)
	}
	if !denied || len(e.s.S.Agents()) != 0 {
		t.Errorf("Deny: denied=%v, agents %d", denied, len(e.s.S.Agents()))
	}
}

func TestEmailNoticesReachAgentsThatMayNotReadMail(t *testing.T) {
	e := start(t)
	codex := e.agent("codex", defaultScopes("chatgpt"))
	muse := e.agent("muse", defaultScopes("muse"))
	blind := e.agent("blind", "events:read messages:read")
	mail := map[string]any{"source": "email", "kind": "message", "actor": "pat@example.com", "actor_name": "Pat", "conversation": "thread-1",
		"subject": "Lunch on Thursday", "text": "BODY-CANARY see you at noon", "meta": map[string]string{"uid": "42", "attachments": "1"}, "idempotency_key": "m1"}
	for i := 0; i < 2; i++ { // the second POST is a retry: it must not add the event again
		if code, out, _ := e.do("POST", "/v1/events", "admin-secret", mail); code != 200 {
			t.Fatalf("publish: %d %v", code, out)
		}
	}
	batchEvents := func(id, token string) []map[string]any {
		t.Helper()
		open := []store.Batch{}
		for _, b := range e.s.S.BatchesInState("open") {
			if b.AgentID == id {
				open = append(open, b)
			}
		}
		if len(open) != 1 || open[0].Mode != "wake" {
			t.Fatalf("%s has %d open batches, want one wake batch", id, len(open))
		}
		code, body := e.tool(token, "batch_read", map[string]any{"batch_id": open[0].ID})
		if code != 200 {
			t.Fatalf("batch_read for %s: %d %v", id, code, body)
		}
		return eventsOf(body, "events")
	}
	got := batchEvents("codex", codex)
	if len(got) != 1 {
		t.Fatalf("the codex batch holds %d events, want 1", len(got))
	}
	ev := got[0]
	if _, hasText := ev["text"]; hasText || ev["text_withheld"] != true {
		t.Errorf("codex got the text of the email: %v", ev)
	}
	if meta, _ := ev["meta"].(map[string]any); ev["actor"] != "pat@example.com" || ev["actor_name"] != "Pat" || ev["subject"] != "Lunch on Thursday" || ev["bucket"] != "people" ||
		ev["at"] == nil || ev["at"] == "" || meta["uid"] != "42" || meta["attachments"] != "1" || ev["source"] != "email" {
		t.Errorf("the notice lacks sender, subject, time, bucket or meta: %v", ev)
	}
	// Single Primary Inbox model: only codex (first eligible inbox agent) gets the automatic wake batch.
	if n := len(e.s.S.BatchesInState("open")); n != 1 {
		t.Errorf("%d open batches, want 1 (only Primary Inbox wakes automatically)", n)
	}
	// Switching Primary Inbox to muse delivers full email text to muse on the next email.
	e.s.S.Set(core.InboxAgentKVKey, "muse")
	mail2 := map[string]any{"source": "email", "kind": "message", "actor": "pat@example.com", "actor_name": "Pat", "conversation": "thread-2",
		"subject": "Lunch on Friday", "text": "BODY-CANARY see you at noon", "meta": map[string]string{"uid": "43"}, "idempotency_key": "m2"}
	if code, out, _ := e.do("POST", "/v1/events", "admin-secret", mail2); code != 200 {
		t.Fatalf("publish mail2: %d %v", code, out)
	}
	got = batchEvents("muse", muse)
	if len(got) != 1 || got[0]["text"] != "BODY-CANARY see you at noon" || got[0]["text_withheld"] != nil {
		t.Errorf("muse must get the text: %v", got)
	}
	// The email content tools (email_read, email_search) are not offered to codex (notify-only), and no other tool gives it the text.
	for _, blocked := range []string{"email_read", "email_search", "email_send"} {
		for _, name := range e.listed(codex) {
			if name == blocked {
				t.Errorf("codex is offered %s", blocked)
			}
		}
	}
	for _, name := range []string{"email_search", "email_read"} {
		if code, body := e.tool(codex, name, map[string]any{"query": "lunch", "id": "42"}); code != 403 || body["code"] != "scope_missing" {
			t.Errorf("%s for codex: %d %v", name, code, body)
		}
	}
	for name, args := range map[string]map[string]any{"events_since": {"cursor": 0}, "GET": nil} {
		var body map[string]any
		if name == "GET" {
			_, body, _ = e.do("GET", "/v1/events?cursor=0", codex, nil)
		} else {
			_, body = e.tool(codex, name, args)
		}
		raw, _ := json.Marshal(body)
		if evs := eventsOf(body, "events"); len(evs) != 2 || evs[0]["text_withheld"] != true || strings.Contains(string(raw), "BODY-CANARY") || evs[0]["subject"] != "Lunch on Thursday" {
			t.Errorf("%s for codex: %s", name, raw)
		}
	}
	for _, q := range []string{"BODY-CANARY", "Lunch"} { // a search in the text would tell what the text holds
		for _, name := range []string{"events_since", "search"} {
			if _, body := e.tool(codex, name, map[string]any{"query": q}); len(eventsOf(body, "events")) != 0 {
				t.Errorf("%s %q for codex found the email: %v", name, q, body)
			}
		}
	}
	if _, body := e.tool(muse, "events_since", map[string]any{"query": "BODY-CANARY"}); len(eventsOf(body, "events")) != 2 || eventsOf(body, "events")[0]["text_withheld"] != nil {
		t.Errorf("muse must find the email by its text: %v", body)
	}
	if _, body, _ := e.do("GET", "/v1/events?cursor=0", blind, nil); len(eventsOf(body, "events")) != 0 {
		t.Errorf("an agent with no email scope lists the email: %v", body)
	}
	if _, body, _ := e.do("GET", "/v1/events?cursor=0", "admin-secret", nil); eventsOf(body, "events")[0]["text"] != "BODY-CANARY see you at noon" {
		t.Errorf("the admin must see the text: %v", body)
	}
	// Mail that a source saves without the HTTP API reaches the Primary Inbox agent too.
	e.s.S.Set(core.InboxAgentKVKey, "codex")
	if _, err := e.s.P.Publish(&store.Event{Source: "email", Kind: "message", Actor: "lee@example.com", Conversation: "thread-3", Subject: "Second mail", Text: "BODY-CANARY-2"}); err != nil {
		t.Fatal(err)
	}
	held := func() bool {
		for _, b := range e.s.S.BatchesInState("open") {
			if b.AgentID != "codex" {
				continue
			}
			for _, ev := range e.s.S.BatchEvents(b.ID) {
				if ev.Subject == "Second mail" {
					return true
				}
			}
		}
		return false
	}
	for i := 0; i < 80 && !held(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if !held() {
		t.Error("an email saved by a source never reached the codex agent")
	}
}

func TestPermissionTogglesRoundTrip(t *testing.T) {
	e := start(t)
	agentTok := e.agent("cx", defaultScopes("chatgpt"))
	e.s.S.PutToken("oauth-access", store.OAuthToken{Kind: "access", AgentID: "cx", ClientID: "c", Scopes: defaultScopes("chatgpt")}, time.Hour)
	const path = "/v1/agents/cx/permissions"
	post := func(body any) (int, map[string]any) {
		t.Helper()
		code, out, _ := e.do("POST", path, "admin-secret", body)
		return code, out
	}
	toggle := func(out map[string]any, src, name string) any {
		return out["sources"].(map[string]any)[src].(map[string]any)[name]
	}
	scopes := func() string { return e.s.S.Agent("cx").Scopes }
	policy := func() string { return firstNonEmpty(e.s.S.Agent("cx").Config["send"], "off") }

	// The first view: the defaults of a new agent, in toggles and never in scope strings.
	code, out, _ := e.do("GET", path, "admin-secret", nil)
	want := map[string]any{"agent": "cx",
		"sources": map[string]any{"messages": map[string]any{"read": true, "send": false}, "whatsapp": map[string]any{"read": true, "send": false},
			"email":    map[string]any{"notify": true, "read": false, "send": false},
			"contacts": map[string]any{"read": true, "write": false}, "calls": map[string]any{"read": true}}}
	if code != 200 || !reflect.DeepEqual(out, want) {
		t.Fatalf("GET permissions:\n got %v\nwant %v", out, want)
	}
	raw, _ := json.Marshal(out)
	bad := []string{}
	upperKeys("permissions", out, &bad)
	if len(bad) > 0 || regexp.MustCompile(`[a-z]+:(read|send|write|notify)`).Match(raw) || strings.Contains(string(raw), "scope") {
		t.Errorf("the answer holds upper-case keys %v or scope strings: %s", bad, raw)
	}
	if _, out, _ := e.do("GET", "/v1/agents/"+"m"+"/permissions", "admin-secret", nil); out["sources"] != nil {
		t.Errorf("an unknown agent has permissions: %v", out)
	}
	e.agent("m", defaultScopes("muse"))
	if _, out, _ := e.do("GET", "/v1/agents/m/permissions", "admin-secret", nil); toggle(out, "email", "read") != true || toggle(out, "email", "notify") != true {
		t.Errorf("an agent that reads mail: %v", out)
	}

	// Admin only, and this Mac only.
	if code, _, _ := e.do("GET", path, agentTok, nil); code != 401 {
		t.Errorf("an agent token read the permissions: %d", code)
	}
	if code, _, _ := e.do("POST", path, agentTok, map[string]any{"sources": map[string]any{"contacts": map[string]any{"write": true}}}); code != 401 {
		t.Errorf("an agent token changed its own permissions: %d", code)
	}
	if code, _, _ := e.do("GET", path, "", nil); code != 401 {
		t.Errorf("no token: %d", code)
	}
	for _, method := range []string{"GET", "POST"} {
		if code, _, _ := e.do(method, path, "admin-secret", map[string]any{"sources": map[string]any{"contacts": map[string]any{"write": true}}}, "X-Forwarded-For", "203.0.113.9"); code != 404 && code != 403 {
			t.Errorf("%s from outside with the admin token: %d", method, code)
		}
	}
	if core.HasScope(scopes(), "contacts:write") {
		t.Fatal("a refused request changed the agent")
	}

	// A subset changes only what it names.
	code, out = post(map[string]any{"sources": map[string]any{"email": map[string]any{"read": true}}})
	if code != 200 || out["ok"] != true || toggle(out, "email", "read") != true || toggle(out, "email", "notify") != true || toggle(out, "calls", "read") != true || !core.HasScope(scopes(), "email:read") || policy() != "off" {
		t.Fatalf("email.read on: %d %v (%s)", code, out, scopes())
	}
	if list := strings.Join(e.listed(agentTok), " "); !strings.Contains(list, "email_search") || strings.Contains(list, "email_send") {
		t.Errorf("after email.read the tools are: %s", list)
	}
	// A cloud agent's token gets what the user turned on, with no new consent.
	if _, who, _ := e.do("POST", "/v1/tools/whoami", "oauth-access", nil); !strings.Contains(fmt.Sprint(who["scopes"]), "email:read") {
		t.Errorf("the OAuth token did not get the new toggle: %v", who["scopes"])
	}
	code, out = post(map[string]any{"sources": map[string]any{"calls": map[string]any{"read": false}, "contacts": map[string]any{"write": true}}})
	if code != 200 || toggle(out, "calls", "read") != false || toggle(out, "contacts", "write") != true ||
		core.HasScope(scopes(), "calls:read") || !core.HasScope(scopes(), "contacts:write") ||
		!core.HasScope(scopes(), "events:read") || toggle(out, "email", "read") != true {
		t.Fatalf("several toggles: %d %v (%s)", code, out, scopes())
	}
	if _, who, _ := e.do("POST", "/v1/tools/whoami", "oauth-access", nil); strings.Contains(fmt.Sprint(who["scopes"]), "calls:read") {
		t.Errorf("the OAuth token kept a toggle the user turned off: %v", who["scopes"])
	}

	// Send needs read.
	before := scopes()
	code, out = post(map[string]any{"sources": map[string]any{"calls": map[string]any{"read": true}, "whatsapp": map[string]any{"read": false, "send": true}}})
	if code != 400 || out["fix"] == nil || scopes() != before {
		t.Errorf("whatsapp.send on with whatsapp.read off: %d %v", code, out)
	}
	post(map[string]any{"sources": map[string]any{"email": map[string]any{"read": false}}})
	if code, out := post(map[string]any{"sources": map[string]any{"email": map[string]any{"send": true}}}); code != 400 || out["fix"] == nil || core.HasScope(scopes(), "email:send") {
		t.Errorf("email.send on with email.read off: %d %v", code, out)
	}
	if code, out := post(map[string]any{"sources": map[string]any{"email": map[string]any{"read": true, "send": true}}}); code != 200 || toggle(out, "email", "send") != true || policy() != "allow" {
		t.Fatalf("email read and send on together: %d %v, policy %s", code, out, policy())
	}
	if code, out := post(map[string]any{"sources": map[string]any{"email": map[string]any{"read": false}}}); code != 400 || out["fix"] == nil || !core.HasScope(scopes(), "email:read") {
		t.Errorf("email.read off while email.send is on: %d %v", code, out)
	}
	if code, out := post(map[string]any{"sources": map[string]any{"email": map[string]any{"notify": false}}}); code != 400 || out["fix"] == nil {
		t.Errorf("email.notify off while email.read is on: %d %v", code, out)
	}
	if code, out := post(map[string]any{"sources": map[string]any{"messages": map[string]any{"send": true}}}); code != 200 || policy() != "allow" || toggle(out, "messages", "send") != true {
		t.Errorf("one more send toggle keeps allow policy: %d, policy %s", code, policy())
	}
	// No send toggle on: policy becomes off.
	code, out = post(map[string]any{"sources": map[string]any{"messages": map[string]any{"send": false}, "email": map[string]any{"send": false}}})
	if code != 200 || policy() != "off" || strings.Contains(scopes(), ":send") {
		t.Fatalf("every send toggle off: %d %v, policy %s, scopes %s", code, out, policy(), scopes())
	}
	if code, _ := post(map[string]any{"sources": map[string]any{"whatsapp": map[string]any{"send": true}}}); code != 200 || policy() != "allow" || !core.HasScope(scopes(), "whatsapp:send") {
		t.Errorf("a send toggle after a reset: %d, policy %s", code, policy())
	}
	if code, _ := post(map[string]any{"sources": map[string]any{"whatsapp": map[string]any{"send": false, "read": true}, "messages": map[string]any{"send": true}}}); code != 200 || policy() != "allow" ||
		core.HasScope(scopes(), "whatsapp:send") || !core.HasScope(scopes(), "messages:send") {
		t.Errorf("switching send channel in one request: %d, policy %s, scopes %s", code, policy(), scopes())
	}

	// Scope strings and unknown names are refused with a fix.
	before = scopes()
	for _, body := range []any{
		map[string]any{"scopes": "+email:send"}, map[string]any{"sources": map[string]any{"fax": map[string]any{"read": true}}}, map[string]any{"sources": map[string]any{"calls": map[string]any{"send": true}}},
		map[string]any{"sources": map[string]any{"email": map[string]any{"read": "on"}}}, map[string]any{"sensitive": map[string]any{"strangers": "wake"}}, map[string]any{"sensitive": map[string]any{"login_codes": true}}, "email:read",
	} {
		if code, out := post(body); code != 400 || out["fix"] == nil || out["fix"] == "" || scopes() != before {
			t.Errorf("POST %v: %d %v", body, code, out)
		}
	}
	if code, _, _ := e.do("DELETE", path, "admin-secret", nil); code != 405 || e.s.S.Agent("cx") == nil {
		t.Errorf("DELETE on the permissions path: %d (the agent must stay)", code)
	}
	// Scopes left from a consent, with the send policy off, show as off: nothing is sent.
	e.agent("stale", core.ReadScopes+" "+core.SendScopes)
	_, out, _ = e.do("GET", "/v1/agents/stale/permissions", "admin-secret", nil)
	if toggle(out, "messages", "send") != false || toggle(out, "email", "send") != false {
		t.Errorf("send scopes with the policy off show as on: %v", out)
	}
	code, out, _ = e.do("POST", "/v1/agents/stale/permissions", "admin-secret", map[string]any{"sources": map[string]any{"messages": map[string]any{"send": true}}})
	if a := e.s.S.Agent("stale"); code != 200 || a.Config["send"] != "allow" || !core.HasScope(a.Scopes, "messages:send") || core.HasScope(a.Scopes, "email:send") || core.HasScope(a.Scopes, "whatsapp:send") {
		t.Errorf("one send toggle turned other channels on: %d %v", code, out)
	}
}

func TestBatchesWaitLongPoll(t *testing.T) {
	e := start(t)
	e.s.P.Quiet, e.s.P.MaxWait = 0, 0
	tok := e.agent("poller", "events:read")
	stop := make(chan struct{})
	defer close(stop)
	go func() { // the pipeline loop, faster than in production so the test is short
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				e.s.P.Tick()
			}
		}
	}()
	get := func(token, q string) (int, map[string]any, time.Duration) {
		t0 := time.Now()
		code, body, _ := e.do("GET", "/v1/batches/wait"+q, token, nil)
		return code, body, time.Since(t0)
	}
	if code, _, _ := get("", "?timeout=1"); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, body, _ := get(e.agent("contacts-only", "contacts:read"), "?timeout=1"); code != 403 || body["code"] != "scope_missing" {
		t.Fatalf("no events:read: %d %v", code, body)
	}
	if code, _, took := get(tok, "?timeout=1"); code != 204 || took < 900*time.Millisecond || took > 3*time.Second {
		t.Fatalf("nothing pending: want 204 after about 1 s, got %d after %s", code, took)
	}
	// A batch that arrives during the wait releases every waiter quickly.
	type res struct {
		code int
		took time.Duration
		n    int
	}
	out := make(chan res, 8)
	for i := 0; i < 8; i++ {
		go func() {
			code, body, took := get(tok, "?timeout=20")
			n, _ := body["count"].(float64)
			out <- res{code, took, int(n)}
		}()
	}
	time.Sleep(300 * time.Millisecond)
	published := time.Now()
	e.publish("doorbell", "ring during the wait")
	for i := 0; i < 8; i++ {
		select {
		case r := <-out:
			if r.code != 200 || r.n != 1 {
				t.Fatalf("waiter %d: %d with %d batches", i, r.code, r.n)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a waiter was not released")
		}
	}
	if d := time.Since(published); d > 1500*time.Millisecond {
		t.Fatalf("8 waiters were released %s after the event; want well under a second plus the test tick", d)
	}
	// With a batch already pending the answer is immediate.
	code, body, took := get(tok, "?timeout=20")
	if code != 200 || took > 300*time.Millisecond || body["pending"] != true || body["count"] != float64(1) {
		t.Fatalf("pending batch: %d %v after %s", code, body, took)
	}
	if len(body) != 2 { // nothing but pending and count: no ids, no senders, no text
		t.Fatalf("the answer carries more than a count: %v", body)
	}
	// The wake-signal token: it works here and nowhere else.
	_, minted, _ := e.do("POST", "/v1/signal-token", tok, nil)
	sig, _ := minted["signal_token"].(string)
	if !strings.HasPrefix(sig, "lls_") {
		t.Fatalf("no signal token: %v", minted)
	}
	if code, body, _ := get(sig, "?timeout=1"); code != 200 || body["count"] != float64(1) {
		t.Fatalf("signal token on the long-poll: %d %v", code, body)
	}
	for _, path := range []string{"/v1/tools/batch_read", "/v1/tools/whoami", "/v1/tools/batches_pending", "/v1/tools/events_since", "/v1/signal-token", "/mcp", "/v1/events", "/v1/status"} {
		method := "POST"
		if path == "/v1/events" || path == "/v1/status" {
			method = "GET"
		}
		if code, _, _ := e.do(method, path, sig, map[string]any{}); code != 401 {
			t.Errorf("the signal token opened %s (%d)", path, code)
		}
	}
	_, minted2, _ := e.do("POST", "/v1/signal-token", tok, nil)
	if code, _, _ := get(sig, "?timeout=1"); code != 401 {
		t.Fatalf("a new signal token must end the old one, got %d", code)
	}
	if code, _, _ := get(minted2["signal_token"].(string), "?timeout=1"); code != 200 {
		t.Fatalf("the new signal token does not work: %d", code)
	}
	e.s.S.Set("paused", "1")
	if code, body, _ := get(tok, "?timeout=1"); code != 503 || body["code"] != "paused" {
		t.Fatalf("paused: %d %v", code, body)
	}
	e.s.S.Set("paused", "0")
	if code, _, took := get(tok, "?timeout=999"); code != 200 || took > time.Second { // the timeout is clamped; a batch is pending anyway
		t.Fatalf("clamped timeout: %d after %s", code, took)
	}
	// From outside it is reachable (an agent path), with the agent token only.
	if code, _, _ := e.do("GET", "/v1/batches/wait?timeout=1", tok, nil, "X-Forwarded-For", "203.0.113.9"); code != 200 {
		t.Fatalf("from outside with an agent token: %d", code)
	}
	if code, _, _ := e.do("GET", "/v1/batches/wait?timeout=1", "admin-secret", nil, "X-Forwarded-For", "203.0.113.9"); code == 200 {
		t.Fatalf("the admin token worked from outside")
	}
}
