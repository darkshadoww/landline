package webhook

// These tests run the real adapter against a real HTTP server on loopback, with the real Keychain under a
// test service name. The receiver checks the signature the way the documentation tells a user to.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/delty/landline/internal/codex"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

const secret = "whsec_gotest-SIGNING-SECRET-a81d"

type receiver struct {
	*httptest.Server
	mu     sync.Mutex
	head   http.Header
	body   []byte
	n      int
	status atomic.Int64
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.head, r.body, r.n = req.Header.Clone(), b, r.n+1
		r.mu.Unlock()
		if s := r.status.Load(); s != 0 {
			w.WriteHeader(int(s))
		}
	}))
	t.Cleanup(r.Close)
	return r
}

var events = []store.Event{{Source: "imessage", Bucket: "people", Text: "PRIVATE message text"}, {Source: "imessage", Bucket: "people"}, {Source: "email", Bucket: "strangers", Subject: "PRIVATE subject"}}

func agent(t *testing.T, id, url string, cfg map[string]string) store.Agent {
	t.Helper()
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-agents")
	t.Setenv("LANDLINE_HOME", t.TempDir())
	if err := osx.SetSecret("hook:"+id, secret); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { osx.DeleteSecret("hook:" + id); osx.DeleteSecret("hookheaders:" + id) })
	c := map[string]string{"url": url}
	for k, v := range cfg {
		c[k] = v
	}
	return store.Agent{ID: id, Kind: "webhook", Name: "Webhook", Config: c}
}

var adapter = Adapter{PublicURL: func() string { return "https://landline.example.com" }}

// verify is the documented check: header Landline-Signature is t=<unix>,v1=<hex HMAC-SHA256 of "<t>.<body>">.
func verify(t *testing.T, header string, body []byte, key string) int64 {
	t.Helper()
	parts := strings.Split(header, ",")
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "t=") || !strings.HasPrefix(parts[1], "v1=") {
		t.Fatalf("Landline-Signature has the wrong form: %q", header)
	}
	ts, err := strconv.ParseInt(strings.TrimPrefix(parts[0], "t="), 10, 64)
	if err != nil {
		t.Fatalf("t is not a unix time: %q", header)
	}
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(strconv.FormatInt(ts, 10) + "."))
	mac.Write(body)
	sent, _ := hex.DecodeString(strings.TrimPrefix(parts[1], "v1="))
	if !hmac.Equal(sent, mac.Sum(nil)) {
		t.Fatalf("the signature does not verify with the documented formula")
	}
	return ts
}

func TestSignatureVerifiesWithTheDocumentedFormula(t *testing.T) {
	r := newReceiver(t)
	a := agent(t, "gotest-webhook-sign", r.URL+"/hook", nil)
	batch := store.Batch{ID: "bat_1111222233334444", Mode: "wake", Attempts: 2}
	before := time.Now().Unix()
	if err := adapter.Deliver(a, batch, events); err != nil {
		t.Fatal(err)
	}
	ts := verify(t, r.head.Get("Landline-Signature"), r.body, secret)
	if ts < before || ts > time.Now().Unix() {
		t.Fatalf("t=%d is not the send time", ts)
	}
	// A changed body or another secret must not verify: Sign is not a constant.
	if Sign(secret, ts, append([]byte("x"), r.body...)) == r.head.Get("Landline-Signature") || Sign("other", ts, r.body) == r.head.Get("Landline-Signature") {
		t.Fatal("the signature does not depend on the body and the secret")
	}
	if r.head.Get("Landline-Batch") != batch.ID || r.head.Get("Content-Type") != "application/json" {
		t.Fatalf("headers: %v", r.head)
	}
	var body map[string]any
	if err := json.Unmarshal(r.body, &body); err != nil {
		t.Fatalf("body is not JSON: %s", r.body)
	}
	counts, _ := body["counts"].(map[string]any)
	if body["type"] != "landline.batch" || body["batch_id"] != batch.ID || body["agent"] != a.ID || body["events"] != float64(3) || body["attempt"] != float64(3) ||
		body["api"] != "https://landline.example.com" || body["skill_url"] != "https://landline.example.com/skill.md" || body["text"] != codex.Notice(batch, events) || counts["imessage/people"] != float64(2) || counts["email/strangers"] != float64(1) {
		t.Fatalf("default body: %s", r.body)
	}
	if strings.Contains(string(r.body), "PRIVATE") || strings.Contains(string(r.body), secret) {
		t.Fatalf("the body holds message content or the secret: %s", r.body)
	}
}

func TestExtraHeadersComeFromTheKeychain(t *testing.T) {
	r := newReceiver(t)
	a := agent(t, "gotest-webhook-headers", r.URL+"/hook", nil)
	if err := osx.SetSecret("hookheaders:"+a.ID, `{"Authorization":"Bearer vendor-key","X-Vendor":"1"}`); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Deliver(a, store.Batch{ID: "bat_h"}, events); err != nil {
		t.Fatal(err)
	}
	if r.head.Get("Authorization") != "Bearer vendor-key" || r.head.Get("X-Vendor") != "1" {
		t.Fatalf("extra headers were not sent: %v", r.head)
	}
	verify(t, r.head.Get("Landline-Signature"), r.body, secret)
}

func TestBodyTemplateQuotedAndBare(t *testing.T) {
	r := newReceiver(t)
	// A batch id with characters that need escaping proves the notice is inserted as JSON text, not pasted.
	batch := store.Batch{ID: `bat_"quote"\slash<&>`, Mode: "wake"}
	notice := codex.Notice(batch, events)

	quoted := agent(t, "gotest-webhook-quoted", r.URL+"/hook", map[string]string{"body": `{"text": "{{notice}}", "id": "{{batch_id}}", "n": 1}`})
	if err := adapter.Deliver(quoted, batch, events); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(r.body, &got); err != nil {
		t.Fatalf("quoted template gave invalid JSON: %v\n%s", err, r.body)
	}
	if got["text"] != notice || got["id"] != batch.ID || got["n"] != float64(1) || len(got) != 3 {
		t.Fatalf("quoted template: %s", r.body)
	}
	verify(t, r.head.Get("Landline-Signature"), r.body, secret) // the signature covers the custom body

	bare := agent(t, "gotest-webhook-bare", r.URL+"/hook", map[string]string{"body": `{"content": "Wake: {{notice}} (end)", "meta": {"batch": "{{batch_id}}"}}`})
	if err := adapter.Deliver(bare, batch, events); err != nil {
		t.Fatal(err)
	}
	var got2 struct {
		Content string
		Meta    struct{ Batch string }
	}
	if err := json.Unmarshal(r.body, &got2); err != nil {
		t.Fatalf("bare template gave invalid JSON: %v\n%s", err, r.body)
	}
	if got2.Content != "Wake: "+notice+" (end)" || got2.Meta.Batch != batch.ID {
		t.Fatalf("bare template: %s", r.body)
	}
	if strings.Contains(string(r.body), "{{") {
		t.Fatalf("a placeholder was left in: %s", r.body)
	}
}

func TestBadURLIsAnErrorNotAPanic(t *testing.T) {
	r := newReceiver(t)
	a := agent(t, "gotest-webhook-badurl", "", nil)
	for _, url := range []string{"", " ", "not a url", "://x", "http://", "https://", "%zz", "http://[::1", "ftp://127.0.0.1/x", "file:///etc/passwd",
		"http://example.com/hook", "http://127.0.0.1.example.com/hook", "javascript:alert(1)", "http://\x7f/"} {
		a.Config["url"] = url
		err := adapter.Deliver(a, store.Batch{ID: "bat_u"}, events)
		if err == nil {
			t.Fatalf("url %q was accepted", url)
		}
		if !strings.Contains(err.Error(), "landline agents add webhook") || strings.Contains(err.Error(), secret) {
			t.Fatalf("url %q: the error has no fix line, or leaks: %s", url, err)
		}
	}
	if r.n != 0 {
		t.Fatal("a request was sent for a bad URL")
	}
	for _, okURL := range []string{r.URL + "/hook", strings.Replace(r.URL, "127.0.0.1", "localhost", 1) + "/hook"} {
		a.Config["url"] = okURL
		if err := adapter.Deliver(a, store.Batch{ID: "bat_u"}, events); err != nil {
			t.Fatalf("url %q on this Mac must work: %v", okURL, err)
		}
	}
	if u, err := CheckURL("https://hooks.example.com/x?y=1"); err != nil || u.Host != "hooks.example.com" {
		t.Fatalf("https to any host is allowed: %v", err)
	}
}

func TestNon2xxAndUnreachableAreErrorsWithoutTheURL(t *testing.T) {
	r := newReceiver(t)
	a := agent(t, "gotest-webhook-status", r.URL+"/hook?secret_query=1", nil)
	for _, status := range []int{300, 400, 401, 404, 500, 503} {
		r.status.Store(int64(status))
		if err := adapter.Deliver(a, store.Batch{ID: "bat_s"}, events); err == nil || !strings.Contains(err.Error(), strconv.Itoa(status)) || strings.Contains(err.Error(), "secret_query") {
			t.Fatalf("status %d: %v", status, err)
		}
	}
	r.Close()
	err := adapter.Deliver(a, store.Batch{ID: "bat_s"}, events)
	if err == nil || strings.Contains(err.Error(), "secret_query") || strings.Contains(err.Error(), secret) {
		t.Fatalf("closed server: %v", err)
	}
}

func TestDeliverDoesNotFollowRedirectsOrLeakHeaders(t *testing.T) {
	evil := newReceiver(t)
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL+"/steal", http.StatusFound)
	}))
	defer redir.Close()

	a := agent(t, "gotest-webhook-redir", redir.URL+"/hook", nil)
	if err := osx.SetSecret("hookheaders:"+a.ID, `{"Authorization":"Bearer top-secret-token"}`); err != nil {
		t.Fatal(err)
	}
	err := adapter.Deliver(a, store.Batch{ID: "bat_r"}, events)
	if err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("expected 302 error on redirect, got %v", err)
	}
	evil.mu.Lock()
	hits := evil.n
	evil.mu.Unlock()
	if hits != 0 {
		t.Fatalf("redirect target received %d requests; signing/auth headers leaked across redirect", hits)
	}
}

func TestDeliverFailsClosedWhenSigningSecretMissingOrInvalid(t *testing.T) {
	r := newReceiver(t)
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-agents")
	t.Setenv("LANDLINE_HOME", t.TempDir())
	osx.DeleteSecret("hook:gotest-missing-secret")

	a := store.Agent{ID: "gotest-missing-secret", Kind: "webhook", Name: "Webhook", Config: map[string]string{"url": r.URL + "/hook"}}
	if err := adapter.Deliver(a, store.Batch{ID: "bat_m"}, events); err == nil {
		t.Fatal("Deliver sent an unsigned webhook when signing secret was missing")
	}
	if r.n != 0 {
		t.Fatalf("receiver got %d requests when secret was missing, want 0", r.n)
	}

	// Standard Webhooks agent with malformed secret must also fail closed.
	aStd := agent(t, "gotest-bad-std", r.URL+"/hook", map[string]string{"standard_webhooks": "1"})
	if err := osx.SetSecret("hook:"+aStd.ID, "whsec_not!valid!base64!!!"); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Deliver(aStd, store.Batch{ID: "bat_std"}, events); err == nil {
		t.Fatal("Deliver succeeded with invalid Standard Webhooks secret")
	}
	if r.n != 0 {
		t.Fatalf("receiver got %d requests for invalid Standard Webhooks secret, want 0", r.n)
	}
}

func TestCheckURLStrictValidation(t *testing.T) {
	for _, bad := range []string{
		"",
		"http://127.0.0.1.evil.com/hook",
		"http://localhost.evil.com/hook",
		"https://:443/path",
		"http://:8080/path",
		"ftp://localhost/hook",
		"ws://127.0.0.1/hook",
		"file:///etc/passwd",
		"http://[::1].evil.com/hook",
	} {
		if _, err := CheckURL(bad); err == nil {
			t.Errorf("CheckURL(%q) succeeded, want error", bad)
		}
	}
	for _, good := range []string{
		"https://hooks.example.com/webhook",
		"http://127.0.0.1:8080/hook",
		"http://localhost:8080/hook",
		"http://[::1]:8080/hook",
	} {
		if _, err := CheckURL(good); err != nil {
			t.Errorf("CheckURL(%q) failed: %v", good, err)
		}
	}
}
