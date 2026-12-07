package api

// MCP events (Dots) and the Grok Bot push agent. Every test runs the real handler on a real store and posts to
// a real local HTTP server. Signatures are checked with webhook.VerifyStandard, the documented formula.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
	"github.com/delty/landline/internal/webhook"
)

type hit struct {
	head http.Header
	body []byte
}

// hookReceiver is a callback address. It answers the verification message with the challenge (unless mute)
// and refuses the next failNext notices with 500.
type hookReceiver struct {
	*httptest.Server
	mu       sync.Mutex
	hits     []hit
	mute     atomic.Bool
	failNext atomic.Int32
}

func newHookReceiver(t *testing.T) *hookReceiver {
	r := &hookReceiver{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.hits = append(r.hits, hit{req.Header.Clone(), b})
		r.mu.Unlock()
		var msg struct {
			Type string
			Data struct{ Challenge string }
		}
		json.Unmarshal(b, &msg)
		if msg.Type == eventVerification {
			if !r.mute.Load() {
				json.NewEncoder(w).Encode(map[string]string{"challenge": msg.Data.Challenge})
			}
			return
		}
		if r.failNext.Add(-1) >= 0 {
			w.WriteHeader(500)
		}
	}))
	t.Cleanup(r.Close)
	return r
}

// of returns the requests whose body has this type ("" = every request).
func (r *hookReceiver) of(typ string) []hit {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []hit{}
	for _, h := range r.hits {
		var msg struct{ Type string }
		json.Unmarshal(h.body, &msg)
		if typ == "" || msg.Type == typ {
			out = append(out, h)
		}
	}
	return out
}

func (r *hookReceiver) wait(t *testing.T, typ string, n int) []hit {
	t.Helper()
	for i := 0; i < 200; i++ {
		if got := r.of(typ); len(got) >= n {
			return got
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("the receiver got %d %q request(s), want %d", len(r.of(typ)), typ, n)
	return nil
}

// startEvents is start() with the loopback hook on and one polling agent that is woken by people.
func startEvents(t *testing.T) (*env, string) {
	e := start(t)
	t.Setenv("LANDLINE_TEST_EVENTS_LOOPBACK", "1")
	e.s.P.Quiet = 0
	tok := e.agent("dots", "events:read messages:read email:read")
	t.Cleanup(func() { // registered after start: it runs before the store closes
		eventPushes.Wait()
		for _, a := range e.s.S.Agents() {
			e.s.DropSubscriptions(a.ID)
		}
	})
	return e, tok
}

func (e *env) rpc(token, method string, params any) (result, rpcError map[string]any) {
	e.t.Helper()
	code, body, _ := e.do("POST", "/mcp", token, map[string]any{"jsonrpc": "2.0", "id": 7, "method": method, "params": params})
	if code != 200 {
		e.t.Fatalf("%s answered HTTP %d: %v", method, code, body)
	}
	result, _ = body["result"].(map[string]any)
	rpcError, _ = body["error"].(map[string]any)
	return
}

func (e *env) subscribe(token, url string, filter map[string]any) (id, secret string) {
	e.t.Helper()
	res, rerr := e.rpc(token, "events/subscribe", map[string]any{"event": EventBatchReady, "callback": map[string]any{"url": url}, "filter": filter})
	if rerr != nil {
		e.t.Fatalf("subscribe failed: %v", rerr)
	}
	id, _ = res["subscriptionId"].(string)
	secret, _ = res["secret"].(string)
	if !strings.HasPrefix(id, "sub_") || !strings.HasPrefix(secret, "whsec_") || res["status"] != "active" {
		e.t.Fatalf("subscribe result: %v", res)
	}
	return
}

// ready publishes one text and runs the pipeline until its batch is handed on.
func (e *env) ready(text string) {
	e.t.Helper()
	if _, err := e.s.P.Publish(&store.Event{Source: "imessage", Kind: "message", Actor: "+15550100", Text: text}); err != nil {
		e.t.Fatal(err)
	}
	e.s.P.Tick()
}

func verifyHit(t *testing.T, h hit, secret string) {
	t.Helper()
	if err := webhook.VerifyStandard(secret, h.head.Get("webhook-id"), h.head.Get("webhook-timestamp"), h.head.Get("webhook-signature"), h.body, time.Now(), time.Minute); err != nil {
		t.Fatalf("the signature does not verify: %v (headers %v)", err, h.head)
	}
	if webhook.VerifyStandard(secret, h.head.Get("webhook-id"), h.head.Get("webhook-timestamp"), h.head.Get("webhook-signature"), append([]byte(" "), h.body...), time.Now(), time.Minute) == nil {
		t.Fatal("a changed body still verifies")
	}
}

func TestMCPEventsCapabilityOnlyForNewProtocol(t *testing.T) {
	e, tok := startEvents(t)
	caps := func(version string) map[string]any {
		res, rerr := e.rpc(tok, "initialize", map[string]any{"protocolVersion": version})
		if rerr != nil || res["protocolVersion"] != version {
			t.Fatalf("initialize %s: %v %v", version, res, rerr)
		}
		return res["capabilities"].(map[string]any)
	}
	if c := caps("2026-07-28"); c["events"] == nil || c["tools"] == nil {
		t.Fatalf("a 2026-07-28 client does not see events: %v", c)
	}
	for _, old := range []string{"2025-06-18", "2025-03-26", "2024-11-05"} {
		if c := caps(old); len(c) != 1 || c["tools"] == nil {
			t.Fatalf("an older client (%s) sees changed capabilities: %v", old, c)
		}
	}
	if res, rerr := e.rpc(tok, "server/discover", nil); res != nil || rerr["code"] != float64(-32601) {
		t.Fatalf("server/discover must stay method-not-found: %v %v", res, rerr)
	}
}

func TestEventsList(t *testing.T) {
	e, tok := startEvents(t)
	res, rerr := e.rpc(tok, "events/list", nil)
	if rerr != nil {
		t.Fatal(rerr)
	}
	list := res["events"].([]any)
	if len(list) != 1 {
		t.Fatalf("events: %v", list)
	}
	ev := list[0].(map[string]any)
	props := ev["filterSchema"].(map[string]any)["properties"].(map[string]any)
	if ev["name"] != "landline.batch_ready" || props["source"] == nil || props["bucket"] == nil || len(props) != 2 {
		t.Fatalf("event definition: %v", ev)
	}
	if subs := res["subscriptions"].([]any); len(subs) != 0 {
		t.Fatalf("a new agent has subscriptions: %v", subs)
	}
	// An agent that may not read events may not see or use the event methods.
	blind := e.agent("blind", "contacts:read")
	for _, m := range []string{"events/list", "events/subscribe", "events/unsubscribe"} {
		if res, rerr := e.rpc(blind, m, map[string]any{}); res != nil || rerr == nil {
			t.Fatalf("%s worked without events:read: %v", m, res)
		}
	}
}

func TestEventsSubscribeRejectsUnsafeCallbacks(t *testing.T) {
	e, tok := startEvents(t)
	r := newHookReceiver(t)
	refused := func(why, url string) {
		t.Helper()
		res, rerr := e.rpc(tok, "events/subscribe", map[string]any{"event": EventBatchReady, "callback": map[string]any{"url": url}})
		if res != nil || rerr == nil {
			t.Fatalf("%s: a subscription to %s was accepted: %v", why, url, res)
		}
	}
	// With the test hook on, only loopback is opened. Everything else inside stays closed.
	for _, u := range []string{"http://example.com/hook", "https://10.0.0.5/hook", "https://192.168.1.10/hook", "https://169.254.169.254/latest", "https://100.100.100.100/hook",
		"https://localhost/hook", "https://user:pw@example.com/hook", "https://example.com:8443/hook", "ftp://example.com/x", "not a url", ""} {
		refused("hook on", u)
	}
	// Without the hook, this Mac is closed too.
	t.Setenv("LANDLINE_TEST_EVENTS_LOOPBACK", "")
	for _, u := range []string{r.URL + "/hook", "https://127.0.0.1/hook", "https://[::1]/hook", "http://127.0.0.1:47600/v1/pause"} {
		refused("hook off", u)
	}
	// The hook works only in a test instance: without LANDLINE_HOME it opens nothing.
	home := store.Home()
	t.Setenv("LANDLINE_TEST_EVENTS_LOOPBACK", "1")
	t.Setenv("LANDLINE_HOME", "")
	if eventsLoopbackOK() {
		t.Fatal("LANDLINE_TEST_EVENTS_LOOPBACK was honored without LANDLINE_HOME")
	}
	if _, err := checkCallbackURL(r.URL + "/hook"); err == nil {
		t.Fatal("a loopback callback was accepted without LANDLINE_HOME")
	}
	// The dial-time guard: a request to this Mac never leaves, whatever the URL check said.
	tls := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the guarded client reached a loopback server") }))
	defer tls.Close()
	if resp, err := callbackClient().Post(tls.URL, "application/json", strings.NewReader("{}")); err == nil {
		resp.Body.Close()
		t.Fatal("the guarded client connected to loopback")
	} else if !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("the refusal has another cause: %v", err)
	}
	t.Setenv("LANDLINE_HOME", home)
	if n := len(r.of("")); n != 0 {
		t.Fatalf("a refused callback got %d request(s)", n)
	}
	// An address that does not send the challenge back is not accepted, and nothing is stored.
	r.mute.Store(true)
	refused("no challenge answer", r.URL+"/hook")
	if len(r.of(eventVerification)) != 1 || len(e.s.Subscriptions("dots")) != 0 {
		t.Fatalf("after a failed check: %d verification(s), %d subscription(s)", len(r.of(eventVerification)), len(e.s.Subscriptions("dots")))
	}
	// Unknown event, unknown filter, unknown bucket, weak secret.
	for _, p := range []map[string]any{
		{"event": "other.event", "callback": map[string]any{"url": r.URL}},
		{"event": EventBatchReady, "callback": map[string]any{"url": r.URL}, "filter": map[string]any{"actor": []string{"x"}}},
		{"event": EventBatchReady, "callback": map[string]any{"url": r.URL}, "filter": map[string]any{"bucket": []string{"nope"}}},
		{"event": EventBatchReady, "callback": map[string]any{"url": r.URL, "secret": "short"}},
	} {
		if res, rerr := e.rpc(tok, "events/subscribe", p); res != nil || rerr["code"] != float64(-32602) {
			t.Fatalf("bad parameters were accepted: %v -> %v %v", p, res, rerr)
		}
	}
}

func TestEventsSubscribeAndSignedDelivery(t *testing.T) {
	e, tok := startEvents(t)
	r, other := newHookReceiver(t), newHookReceiver(t)
	id, secret := e.subscribe(tok, r.URL+"/hook", map[string]any{"source": []string{"imessage"}, "bucket": []string{"people"}})
	otherID, _ := e.subscribe(tok, other.URL+"/hook", map[string]any{"bucket": []string{"groups"}}) // its filter does not match a text from a person

	// The verification message was signed with the secret that the subscriber got.
	v := r.wait(t, eventVerification, 1)[0]
	verifyHit(t, v, secret)
	if v.head.Get("X-MCP-Subscription-Id") != id {
		t.Fatalf("verification headers: %v", v.head)
	}
	// The secret is in the Keychain and not in the store.
	if kept, err := osx.GetSecret("sub:" + id); err != nil || kept != secret {
		t.Fatalf("the signing secret is not in the Keychain: %v", err)
	}
	if raw := e.s.S.Get(subsKey); strings.Contains(raw, "whsec_") || !strings.Contains(raw, id) {
		t.Fatalf("the stored subscriptions are wrong or hold the secret: %s", raw)
	}
	res, _ := e.rpc(tok, "events/list", nil)
	if subs := res["subscriptions"].([]any); len(subs) != 2 {
		t.Fatalf("events/list shows %d subscriptions, want 2", len(subs))
	}

	e.ready("PRIVATE message text")
	h := r.wait(t, EventBatchReady, 1)[0]
	verifyHit(t, h, secret)
	if h.head.Get("X-MCP-Subscription-Id") != id || !strings.HasPrefix(h.head.Get("webhook-id"), "msg_bat_") || h.head.Get("Content-Type") != "application/json" {
		t.Fatalf("notice headers: %v", h.head)
	}
	var msg struct {
		Type, Timestamp string
		Data            struct {
			SubscriptionID string `json:"subscription_id"`
			BatchID        string `json:"batch_id"`
			Count          int
			Mode           string
		}
	}
	if err := json.Unmarshal(h.body, &msg); err != nil {
		t.Fatalf("the notice is not JSON: %s", h.body)
	}
	pending := e.s.S.PendingBatches("dots")
	if len(pending) != 1 || msg.Type != EventBatchReady || msg.Data.BatchID != pending[0].ID || msg.Data.Count != 1 || msg.Data.Mode != "wake" || msg.Data.SubscriptionID != id || msg.Timestamp == "" {
		t.Fatalf("notice body %s, pending %v", h.body, pending)
	}
	if strings.Contains(string(h.body), "PRIVATE") || strings.Contains(string(h.body), "5550100") || strings.Contains(string(h.body), secret) {
		t.Fatalf("the notice holds message content, a sender or the secret: %s", h.body)
	}
	// The agent reads the batch with its token, as after any wake.
	_, batch, _ := e.do("POST", "/v1/tools/batch_read", tok, map[string]any{"batch_id": msg.Data.BatchID})
	if raw, _ := json.Marshal(batch); !strings.Contains(string(raw), "PRIVATE message text") {
		t.Fatalf("batch_read did not give the batch of the notice: %s", raw)
	}
	eventPushes.Wait()
	if n := len(other.of(EventBatchReady)); n != 0 {
		t.Fatalf("a subscription with another filter got %d notice(s)", n)
	}
	// A second subscribe for the same address replaces the first: one subscription, a new id, the old secret gone.
	id2, _ := e.subscribe(tok, r.URL+"/hook", nil)
	if subs := e.s.Subscriptions("dots"); len(subs) != 2 || id2 == id {
		t.Fatalf("after a repeat: %v", subs)
	}
	if _, err := osx.GetSecret("sub:" + id); err == nil {
		t.Fatal("the secret of a replaced subscription is still in the Keychain")
	}
	_ = otherID
}

func TestEventsDeliveryRetriesWithTheSameID(t *testing.T) {
	e, tok := startEvents(t)
	eventRetryMs.Store(40)
	t.Cleanup(func() { eventRetryMs.Store(0) })
	r := newHookReceiver(t)
	_, secret := e.subscribe(tok, r.URL+"/hook", nil)
	r.failNext.Store(1)
	e.ready("hello")
	got := r.wait(t, EventBatchReady, 2)
	eventPushes.Wait()
	if got = r.of(EventBatchReady); len(got) != 2 || got[0].head.Get("webhook-id") != got[1].head.Get("webhook-id") {
		t.Fatalf("want one refused attempt and one repeat with the same webhook-id, got %d", len(got))
	}
	verifyHit(t, got[1], secret)
}

func TestEventsUnsubscribe(t *testing.T) {
	e, tok := startEvents(t)
	r := newHookReceiver(t)
	id, _ := e.subscribe(tok, r.URL+"/hook", nil)
	stranger := e.agent("stranger", "events:read")
	if res, rerr := e.rpc(stranger, "events/unsubscribe", map[string]any{"subscriptionId": id}); res != nil || rerr == nil {
		t.Fatalf("another agent removed the subscription: %v", res)
	}
	if res, rerr := e.rpc(tok, "events/unsubscribe", map[string]any{"subscriptionId": id}); rerr != nil || res["unsubscribed"] != true {
		t.Fatalf("unsubscribe: %v %v", res, rerr)
	}
	if _, rerr := e.rpc(tok, "events/unsubscribe", map[string]any{"subscriptionId": id}); rerr == nil {
		t.Fatal("a second unsubscribe of the same id succeeded")
	}
	if _, err := osx.GetSecret("sub:" + id); err == nil || len(e.s.Subscriptions("dots")) != 0 {
		t.Fatal("the subscription or its secret is still there")
	}
	e.ready("after unsubscribe")
	eventPushes.Wait()
	time.Sleep(150 * time.Millisecond)
	if n := len(r.of(EventBatchReady)); n != 0 {
		t.Fatalf("%d notice(s) after unsubscribe", n)
	}
	if len(e.s.S.PendingBatches("dots")) != 1 {
		t.Fatal("the batch must still wait for the agent")
	}
	// DropSubscriptions (deboarding) removes all subscriptions of one agent and nothing of another.
	a1, _ := e.subscribe(tok, r.URL+"/a", nil)
	a2, _ := e.subscribe(tok, r.URL+"/b", nil)
	s1, _ := e.subscribe(stranger, r.URL+"/c", nil)
	if n := e.s.DropSubscriptions("dots"); n != 2 || len(e.s.Subscriptions("dots")) != 0 || len(e.s.Subscriptions("stranger")) != 1 {
		t.Fatalf("DropSubscriptions removed %d", n)
	}
	for _, gone := range []string{a1, a2} {
		if _, err := osx.GetSecret("sub:" + gone); err == nil {
			t.Fatalf("the secret of %s is still in the Keychain", gone)
		}
	}
	if _, err := osx.GetSecret("sub:" + s1); err != nil {
		t.Fatal("the secret of another agent's subscription was removed")
	}
	if e.s.DropSubscriptions("dots") != 0 {
		t.Fatal("a second DropSubscriptions removed something")
	}
}

func TestEventsPauseSuppressesPush(t *testing.T) {
	e, tok := startEvents(t)
	r := newHookReceiver(t)
	e.subscribe(tok, r.URL+"/hook", nil)
	if code, _, _ := e.do("POST", "/v1/pause", "admin-secret", map[string]string{"paused": "true"}); code != 200 || e.s.S.Get("paused") != "1" {
		t.Fatalf("pause did not take: %d", code)
	}
	e.ready("while paused")
	e.s.P.Tick()
	time.Sleep(300 * time.Millisecond)
	eventPushes.Wait()
	if n := len(r.of(EventBatchReady)); n != 0 {
		t.Fatalf("%d notice(s) were sent while paused", n)
	}
	// A push that is already on its way stops at the pause too.
	if b := e.s.S.BatchesInState("ready"); len(b) != 1 {
		t.Fatalf("the batch must wait as ready, got %v", b)
	} else {
		e.s.BatchPending(*e.s.S.Agent("dots"), b[0])
		eventPushes.Wait()
	}
	if n := len(r.of(EventBatchReady)); n != 0 {
		t.Fatalf("%d notice(s) were sent while paused", n)
	}
	if code, _, _ := e.do("POST", "/v1/pause", "admin-secret", map[string]string{"paused": "false"}); code != 200 || e.s.S.Get("paused") == "1" {
		t.Fatalf("resume did not take: %d", code)
	}
	e.s.P.Tick()
	r.wait(t, EventBatchReady, 1)
}

func TestAgentPromptEndpoint(t *testing.T) {
	e, tok := startEvents(t)
	if code, _, _ := e.do("GET", "/v1/agents/prompt?kind=dots", tok, nil); code != 401 {
		t.Fatalf("an agent token read the prompt: %d", code)
	}
	if code, body, _ := e.do("GET", "/v1/agents/prompt?kind=dots", "admin-secret", nil); code != 409 || body["fix"] == "" {
		t.Fatalf("without an address: %d %v", code, body)
	}
	e.s.S.Set("ingress.url", "https://landline.example.com")
	for _, kind := range []string{"dots", "grokbot"} {
		code, body, _ := e.do("GET", "/v1/agents/prompt?kind="+kind, "admin-secret", nil)
		p, _ := body["prompt"].(string)
		if code != 200 || !strings.Contains(p, "https://landline.example.com/mcp") || strings.Contains(p, "ll_") || strings.Contains(p, "whsec_") {
			t.Fatalf("%s prompt: %d %q", kind, code, p)
		}
		if kind == "dots" && (!strings.Contains(p, "events/subscribe") || !strings.Contains(p, EventBatchReady)) {
			t.Fatalf("the dots prompt does not ask for the subscription: %q", p)
		}
		if kind == "grokbot" && (!strings.Contains(p, "Webhook Trigger") || strings.Contains(p, "Tailscale")) {
			t.Fatalf("the grokbot prompt: %q", p)
		}
	}
	if code, body, _ := e.do("GET", "/v1/agents/prompt?kind=other", "admin-secret", nil); code != 400 || body["fix"] == "" {
		t.Fatalf("unknown kind: %d %v", code, body)
	}
	if code, _, _ := e.do("POST", "/v1/agents/prompt?kind=dots", "admin-secret", map[string]string{}); code != 405 {
		t.Fatalf("POST: %d", code)
	}
	// A private tailnet address: Grok Bot gets the Tailscale step, a Dot cannot use it.
	e.s.S.SetJSON("ingress.config", map[string]string{"provider": "tailscale-private"})
	e.s.S.Set("ingress.url", "https://mac.example.ts.net")
	if _, body, _ := e.do("GET", "/v1/agents/prompt?kind=grokbot", "admin-secret", nil); !strings.Contains(body["prompt"].(string), "Tailscale") {
		t.Fatalf("no Tailscale step for a private address: %v", body)
	}
	if code, _, _ := e.do("GET", "/v1/agents/prompt?kind=dots", "admin-secret", nil); code != 409 {
		t.Fatalf("a Dot got a prompt for a private address: %d", code)
	}
}

func TestGrokBotDeliveryRetryAndPause(t *testing.T) {
	e := start(t)
	e.s.P.Quiet = 0
	e.s.P.Adapters["webhook"] = webhook.Adapter{PublicURL: func() string { return "https://landline.example.com" }}
	e.s.S.Set("ingress.url", "https://landline.example.com")
	r := newHookReceiver(t)
	const id, secret = "gotest-grokbot", "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
	t.Cleanup(func() {
		for _, k := range []string{"agent:", "hook:", "hookheaders:"} {
			osx.DeleteSecret(k + id)
		}
	})
	add := func(url, sec string) (int, map[string]any) {
		code, body, _ := e.do("POST", "/v1/agents", "admin-secret", map[string]string{"kind": "grokbot", "id": id, "url": url, "secret": sec})
		return code, body
	}
	if code, body := add(r.URL+"/trigger", "not-a-standard-secret"); code != 400 || body["fix"] == "" {
		t.Fatalf("a secret without whsec_ was accepted: %d %v", code, body)
	}
	if code, body := add("http://example.com/trigger", secret); code != 400 || body["fix"] == "" {
		t.Fatalf("a plain http address was accepted: %d %v", code, body)
	}
	if e.s.S.Agent(id) != nil {
		t.Fatal("a refused request made an agent")
	}
	code, body := add(r.URL+"/trigger", secret)
	token, _ := body["token"].(string)
	prompt, _ := body["prompt"].(string)
	if code != 200 || !strings.HasPrefix(token, "ll_") || !strings.Contains(prompt, "https://landline.example.com/mcp") || strings.Contains(prompt, token) || strings.Contains(prompt, secret) {
		t.Fatalf("add grokbot: %d %v", code, body)
	}
	a := e.s.S.Agent(id)
	if a == nil || a.Kind != "webhook" || a.Config["product"] != "grokbot" || a.Config["standard_webhooks"] != "1" || strings.Contains(mustJSON(a.Config), "whsec_") {
		t.Fatalf("the stored agent: %+v", a)
	}
	if kept, err := osx.GetSecret("hook:" + id); err != nil || kept != secret {
		t.Fatalf("the signing secret is not in the Keychain: %v", err)
	}
	// The same command again changes the trigger and gives no second token.
	if code, body := add(r.URL+"/trigger2", secret); code != 200 || body["token"] != nil || e.s.S.Agent(id).Config["url"] != r.URL+"/trigger2" {
		t.Fatalf("add grokbot again: %d %v", code, body)
	}
	// An id that another kind of agent holds is not taken over.
	e.agent("taken", "events:read")
	if code, _, _ := e.do("POST", "/v1/agents", "admin-secret", map[string]string{"kind": "grokbot", "id": "taken", "url": r.URL, "secret": secret}); code != 409 {
		t.Fatalf("grokbot took the id of another agent: %d", code)
	}

	// Paused: the batch is made, nothing is posted.
	e.s.S.Set("paused", "1")
	e.ready("PRIVATE message text")
	e.s.P.Tick()
	time.Sleep(300 * time.Millisecond)
	if n := len(r.of("")); n != 0 {
		t.Fatalf("%d webhook(s) were sent while paused", n)
	}
	// Resumed: the first delivery is refused by the bot (500), Landline keeps the batch and tries again.
	r.failNext.Store(1)
	e.s.S.Set("paused", "")
	e.s.P.Tick()
	first := r.wait(t, "landline.batch", 1)[0]
	var batch *store.Batch
	for i := 0; i < 200 && (batch == nil || batch.State != "ready" || batch.NextTry == ""); i++ {
		time.Sleep(25 * time.Millisecond)
		if all := e.s.S.RecentBatches(5); len(all) == 1 {
			batch = &all[0]
		}
	}
	if batch == nil || batch.State != "ready" || batch.Attempts != 1 || !strings.Contains(batch.LastError, "500") {
		t.Fatalf("after a refused delivery the batch is %+v", batch)
	}
	e.s.P.Tick() // too early: the retry time is not reached
	time.Sleep(150 * time.Millisecond)
	if n := len(r.of("")); n != 1 {
		t.Fatalf("a retry went out before its time: %d requests", n)
	}
	e.s.S.UpdateBatch(batch.ID, map[string]any{"next_try": store.Stamp(time.Now().Add(-time.Second))})
	e.s.P.Tick()
	second := r.wait(t, "landline.batch", 2)[1]
	for i := 0; i < 200 && e.s.S.Batch(batch.ID).State != "delivered"; i++ {
		time.Sleep(25 * time.Millisecond)
	}
	if st := e.s.S.Batch(batch.ID).State; st != "delivered" {
		t.Fatalf("after the retry the batch is %s", st)
	}
	for i, h := range []hit{first, second} {
		verifyHit(t, h, secret)
		var msg map[string]any
		json.Unmarshal(h.body, &msg)
		if h.head.Get("webhook-id") != "msg_"+batch.ID || msg["batch_id"] != batch.ID || msg["attempt"] != float64(i+1) || msg["events"] != float64(1) {
			t.Fatalf("delivery %d: headers %v body %s", i+1, h.head, h.body)
		}
		if strings.Contains(string(h.body), "PRIVATE") || strings.Contains(string(h.body), "5550100") {
			t.Fatalf("the webhook holds message content or a sender: %s", h.body)
		}
	}
	// The bot reads the batch with its Landline token and acknowledges it.
	if code, got, _ := e.do("POST", "/v1/tools/batch_read", token, map[string]any{"batch_id": batch.ID}); code != 200 || !strings.Contains(mustJSON(got), "PRIVATE message text") {
		t.Fatalf("batch_read with the bot's token: %d", code)
	}
}
