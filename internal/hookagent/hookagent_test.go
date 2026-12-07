package hookagent

// These tests run the real adapter against a real HTTP server on loopback, with the real Keychain under a
// test service name.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/delty/landline/internal/codex"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

const token = "gotest-HOOK-SECRET-51c9"

type hook struct {
	*httptest.Server
	mu     sync.Mutex
	path   string
	head   http.Header
	body   []byte
	n      int
	status atomic.Int64
}

func newHook(t *testing.T) *hook {
	h := &hook{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.path, h.head, h.body, h.n = r.URL.Path, r.Header.Clone(), b, h.n+1
		h.mu.Unlock()
		if s := h.status.Load(); s != 0 {
			w.WriteHeader(int(s))
			return
		}
		w.WriteHeader(202)
		w.Write([]byte(`{"ok":true,"runId":"r1"}`))
	}))
	t.Cleanup(h.Close)
	return h
}

var batch = store.Batch{ID: "bat_fedcba9876543210", Mode: "wake"}
var events = []store.Event{{Source: "whatsapp", Bucket: "people", Text: "PRIVATE message text"}}

func agent(t *testing.T, id, url, secret string) store.Agent {
	t.Helper()
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-agents")
	t.Setenv("LANDLINE_HOME", t.TempDir())
	osx.DeleteSecret("hookagent:" + id)
	if secret != "" {
		if err := osx.SetSecret("hookagent:"+id, secret); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { osx.DeleteSecret("hookagent:" + id) })
	return store.Agent{ID: id, Kind: Kind, Name: "OpenClaw", Config: map[string]string{"url": url, "product": "openclaw"}}
}

func TestHookBodyAndBearer(t *testing.T) {
	h := newHook(t)
	a := agent(t, "gotest-hook-bearer", h.URL+"/hooks/agent", token)
	if err := (Adapter{}).Deliver(a, batch, events); err != nil {
		t.Fatalf("a 202 answer is delivered: %v", err)
	}
	if h.n != 1 || h.path != "/hooks/agent" {
		t.Fatalf("requests %d, path %q", h.n, h.path)
	}
	if got := h.head.Get("Authorization"); got != "Bearer "+token {
		t.Fatalf("Authorization = %q", got)
	}
	if got := h.head.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q", got)
	}
	var body map[string]any
	if err := json.Unmarshal(h.body, &body); err != nil {
		t.Fatalf("body is not JSON: %s", h.body)
	}
	want := map[string]any{"message": codex.Notice(batch, events), "name": "landline", "wakeMode": "now", "deliver": false, "sessionKey": "landline-inbox"}
	if len(body) != len(want) {
		t.Fatalf("body has other keys: %s", h.body)
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("body[%s] = %v, want %v", k, body[k], v)
		}
	}
	if strings.Contains(string(h.body), "PRIVATE") || strings.Contains(string(h.body), token) {
		t.Fatalf("the body holds message content or the token: %s", h.body)
	}
}

func TestHookWithoutATokenSendsNoAuthorization(t *testing.T) {
	h := newHook(t)
	a := agent(t, "gotest-hook-open", h.URL+"/hooks/agent", "")
	if err := (Adapter{}).Deliver(a, batch, events); err != nil {
		t.Fatal(err)
	}
	if _, set := h.head["Authorization"]; set {
		t.Fatalf("no token is stored, but Authorization was sent: %q", h.head.Get("Authorization"))
	}
}

func TestHookNon2xxIsAnError(t *testing.T) {
	h := newHook(t)
	a := agent(t, "gotest-hook-status", h.URL+"/hooks/agent?secret_query=1", token)
	for _, status := range []int{200, 201, 204} {
		h.status.Store(int64(status))
		if err := (Adapter{}).Deliver(a, batch, events); err != nil {
			t.Fatalf("status %d is delivered: %v", status, err)
		}
	}
	for _, status := range []int{301, 400, 401, 403, 404, 429, 500, 503} {
		h.status.Store(int64(status))
		err := (Adapter{}).Deliver(a, batch, events)
		if err == nil {
			t.Fatalf("status %d must be an error", status)
		}
		if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "secret_query") || strings.Contains(err.Error(), "PRIVATE") {
			t.Fatalf("status %d: the error text leaks: %s", status, err)
		}
	}
	h.Close() // the agent is not running
	err := (Adapter{}).Deliver(a, batch, events)
	if err == nil || strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "secret_query") || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("closed server: %v", err)
	}
}

func TestHookBadAddressIsAnErrorWithAFix(t *testing.T) {
	h := newHook(t)
	a := agent(t, "gotest-hook-config", "", token)
	a.Config["product"] = "hermes"
	for _, url := range []string{"", "not a url", "://x", "http://example.com/hooks/agent", "http://127.0.0.1.example.com/hooks/agent", "file:///etc/passwd"} {
		a.Config["url"] = url
		err := (Adapter{}).Deliver(a, batch, events)
		if err == nil || !strings.Contains(err.Error(), "landline agents add hermes") || strings.Contains(err.Error(), token) {
			t.Fatalf("url %q: %v", url, err)
		}
	}
	if h.n != 0 {
		t.Fatal("a request was sent with a bad address")
	}
}
