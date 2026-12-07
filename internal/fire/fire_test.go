package fire

// These tests run the real adapter against a real HTTP server on loopback, with the real Keychain (under a test
// service name) and real budget files in a temp folder. Only the clock is injected.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/delty/landline/internal/codex"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

const token = "sk-ant-oat01-gotest-ROUTINE-SECRET-7f3a"

type call struct {
	path string
	head http.Header
	body []byte
}

type routine struct {
	*httptest.Server
	mu     sync.Mutex
	calls  []call
	status atomic.Int64 // the answer to give; 0 means 200
	retry  atomic.Value // Retry-After header value
}

func newRoutine(t *testing.T) *routine {
	r := &routine{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.calls = append(r.calls, call{req.URL.Path, req.Header.Clone(), b})
		r.mu.Unlock()
		if v, _ := r.retry.Load().(string); v != "" {
			w.Header().Set("Retry-After", v)
		}
		if s := r.status.Load(); s != 0 {
			w.WriteHeader(int(s))
			return
		}
		w.Write([]byte(`{"type":"routine_fire","claude_code_session_id":"session_x"}`))
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *routine) count() int { r.mu.Lock(); defer r.mu.Unlock(); return len(r.calls) }
func (r *routine) last() call { r.mu.Lock(); defer r.mu.Unlock(); return r.calls[len(r.calls)-1] }

// clock is a time the test moves by hand.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration)     { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }
func newClock() *clock                   { return &clock{t: time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)} }
func budget(err error) (ErrBudget, bool) { var b ErrBudget; return b, errors.As(err, &b) }

var batch = store.Batch{ID: "bat_0123456789abcdef", Mode: "wake"}
var events = []store.Event{{Source: "imessage", Bucket: "people", Text: "PRIVATE message text"}, {Source: "email", Bucket: "strangers", Subject: "PRIVATE subject"}}

// agent makes an agent with its token in the test Keychain, and removes the item at the end.
func agent(t *testing.T, id, url string) store.Agent {
	t.Helper()
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-agents")
	t.Setenv("LANDLINE_HOME", t.TempDir())
	if err := osx.SetSecret("fire:"+id, token); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { osx.DeleteSecret("fire:" + id) })
	return store.Agent{ID: id, Kind: Kind, Name: "Routine", Config: map[string]string{"fire_url": url}}
}

func TestFireSendsTheDocumentedRequest(t *testing.T) {
	srv := newRoutine(t)
	a := agent(t, "gotest-fire-request", srv.URL+"/v1/claude_code/routines/trig_01/fire")
	if err := (Adapter{}).Deliver(a, batch, events); err != nil {
		t.Fatal(err)
	}
	if srv.count() != 1 {
		t.Fatalf("want 1 request, got %d", srv.count())
	}
	c := srv.calls[0]
	for k, want := range map[string]string{"Authorization": "Bearer " + token, "Anthropic-Version": "2023-06-01",
		"Anthropic-Beta": "experimental-cc-routine-2026-04-01", "Content-Type": "application/json"} {
		if got := c.head.Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}
	if c.path != "/v1/claude_code/routines/trig_01/fire" {
		t.Errorf("path %q", c.path)
	}
	var body map[string]any
	if err := json.Unmarshal(c.body, &body); err != nil {
		t.Fatalf("body is not JSON: %s", c.body)
	}
	if len(body) != 1 || body["text"] != codex.Notice(batch, events) {
		t.Fatalf("body = %s, want only {\"text\": <notice>}", c.body)
	}
	if strings.Contains(string(c.body), "PRIVATE") || !strings.Contains(string(c.body), batch.ID) {
		t.Fatalf("the body must hold the batch id and no message content: %s", c.body)
	}
	// The fire is recorded in <home>/fire-<agent>.json, with no token in it.
	b, err := os.ReadFile(filepath.Join(store.Home(), "fire-gotest-fire-request.json"))
	if err != nil || strings.Contains(string(b), token) || !strings.Contains(string(b), `"fires"`) {
		t.Fatalf("budget file: %v %s", err, b)
	}
}

func TestBudgetThirtyPassThirtyFirstWaitsAndSurvivesRestart(t *testing.T) {
	srv := newRoutine(t)
	a := agent(t, "gotest-fire-budget", srv.URL+"/fire")
	ck, dir := newClock(), t.TempDir()
	ad := Adapter{Now: ck.Now, Dir: dir}
	first := ck.Now()
	for i := 1; i <= Limit; i++ {
		if err := ad.Deliver(a, batch, events); err != nil {
			t.Fatalf("fire %d of %d failed: %v", i, Limit, err)
		}
		ck.Add(time.Minute) // 30 fires in 30 minutes
	}
	err := ad.Deliver(a, batch, events)
	b, isBudget := budget(err)
	if !isBudget {
		t.Fatalf("fire 31 must return ErrBudget, got %v", err)
	}
	if !b.Until.Equal(first.Add(Window)) || !b.RetryAt().Equal(b.Until) || b.Server {
		t.Fatalf("the slot frees up at %v, want %v (first fire + 1 hour)", b.Until, first.Add(Window))
	}
	if srv.count() != Limit {
		t.Fatalf("the server saw %d requests, want exactly %d", srv.count(), Limit)
	}
	if strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "retries") {
		t.Fatalf("error text: %s", err)
	}

	// A restart: a new Adapter value reads the same file. The budget is still used up.
	restarted := Adapter{Now: ck.Now, Dir: dir}
	if _, isBudget := budget(restarted.Deliver(a, batch, events)); !isBudget || srv.count() != Limit {
		t.Fatalf("the budget did not survive a restart (requests: %d)", srv.count())
	}
	// Another agent has its own budget.
	other := agent(t, "gotest-fire-budget-other", srv.URL+"/fire")
	if err := restarted.Deliver(other, batch, events); err != nil {
		t.Fatalf("a second agent was blocked by the first one's budget: %v", err)
	}

	// One second before the first slot frees up: still no. At that time: yes, once.
	ck.t = first.Add(Window - time.Second)
	if _, isBudget := budget(restarted.Deliver(a, batch, events)); !isBudget {
		t.Fatal("a fire passed before the window ended")
	}
	ck.t = first.Add(Window)
	if err := restarted.Deliver(a, batch, events); err != nil {
		t.Fatalf("the slot did not free up after the window: %v", err)
	}
	b, isBudget = budget(restarted.Deliver(a, batch, events))
	if !isBudget || !b.Until.Equal(first.Add(time.Minute+Window)) {
		t.Fatalf("after the freed slot is used, the next frees up with the second fire: %v %v", b.Until, isBudget)
	}
	if srv.count() != Limit+2 { // 30 + the other agent + the freed slot
		t.Fatalf("requests: %d", srv.count())
	}
}

func TestBudgetHoldsUnderConcurrentFires(t *testing.T) {
	srv := newRoutine(t)
	a := agent(t, "gotest-fire-together", srv.URL+"/fire")
	ad := Adapter{Dir: t.TempDir()}
	var passed, waited atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < Limit+10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := ad.Deliver(a, batch, events)
			if _, isBudget := budget(err); isBudget {
				waited.Add(1)
			} else if err == nil {
				passed.Add(1)
			} else {
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	if passed.Load() != Limit || waited.Load() != 10 || srv.count() != Limit {
		t.Fatalf("passed %d, waited %d, requests %d; want %d, 10, %d", passed.Load(), waited.Load(), srv.count(), Limit, Limit)
	}
}

func TestServer429IsBudgetAndHonorsRetryAfter(t *testing.T) {
	srv := newRoutine(t)
	a := agent(t, "gotest-fire-429", srv.URL+"/fire")
	ck, dir := newClock(), t.TempDir()
	ad := Adapter{Now: ck.Now, Dir: dir}
	srv.status.Store(429)
	srv.retry.Store("120")
	err := ad.Deliver(a, batch, events)
	b, isBudget := budget(err)
	if !isBudget || !b.Server || !b.Until.Equal(ck.Now().Add(120*time.Second)) {
		t.Fatalf("429 with Retry-After: 120 must be ErrBudget for now+120s, got %v (%v)", err, b.Until)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatal("token in the error text")
	}
	// Until then nothing is sent, also after a restart.
	srv.status.Store(0)
	ck.Add(119 * time.Second)
	if _, isBudget := budget((Adapter{Now: ck.Now, Dir: dir}).Deliver(a, batch, events)); !isBudget || srv.count() != 1 {
		t.Fatalf("a fire was sent before Retry-After ended (requests: %d)", srv.count())
	}
	ck.Add(time.Second)
	if err := ad.Deliver(a, batch, events); err != nil || srv.count() != 2 {
		t.Fatalf("after Retry-After the fire must pass: %v", err)
	}
	// The refused request used no slot: 29 more pass.
	for i := 0; i < Limit-1; i++ {
		if err := ad.Deliver(a, batch, events); err != nil {
			t.Fatalf("fire %d after the 429: %v", i+2, err)
		}
	}
	if _, isBudget := budget(ad.Deliver(a, batch, events)); !isBudget {
		t.Fatal("the budget must be used up now")
	}

	// Retry-After as a date, and no header at all (five minutes).
	b2 := agent(t, "gotest-fire-429-date", srv.URL+"/fire")
	srv.status.Store(429)
	srv.retry.Store(ck.Now().Add(10 * time.Minute).UTC().Format(http.TimeFormat))
	if b, _ := budget(ad.Deliver(b2, batch, events)); !b.Until.Equal(ck.Now().Add(10 * time.Minute)) {
		t.Fatalf("Retry-After date: got %v", b.Until)
	}
	b3 := agent(t, "gotest-fire-429-bare", srv.URL+"/fire")
	srv.retry.Store("")
	if b, isBudget := budget(ad.Deliver(b3, batch, events)); !isBudget || !b.Until.Equal(ck.Now().Add(5*time.Minute)) {
		t.Fatalf("429 without Retry-After: got %v", b.Until)
	}
}

func TestServerErrorsAreNormalErrorsWithoutTheToken(t *testing.T) {
	srv := newRoutine(t)
	a := agent(t, "gotest-fire-errors", srv.URL+"/fire?secret_query=1")
	ad := Adapter{Dir: t.TempDir()}
	for _, status := range []int{500, 503, 401, 403, 404, 400, 302} {
		srv.status.Store(int64(status))
		err := ad.Deliver(a, batch, events)
		if err == nil {
			t.Fatalf("status %d must be an error", status)
		}
		if _, isBudget := budget(err); isBudget {
			t.Fatalf("status %d must not be ErrBudget", status)
		}
		if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "secret_query") || strings.Contains(err.Error(), "PRIVATE") {
			t.Fatalf("status %d: the error text leaks: %s", status, err)
		}
	}
	// A server that is gone: a normal error, no token, no URL, and the attempt uses no slot.
	srv.Close()
	gone := agent(t, "gotest-fire-gone", srv.URL+"/fire?secret_query=1")
	dir := t.TempDir()
	for i := 0; i < Limit+5; i++ {
		err := (Adapter{Dir: dir}).Deliver(gone, batch, events)
		if _, isBudget := budget(err); err == nil || isBudget {
			t.Fatalf("attempt %d against a closed server: %v", i, err)
		}
		if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "secret_query") {
			t.Fatalf("the error text leaks: %s", err)
		}
	}
}

func TestBadConfigIsAnErrorWithAFix(t *testing.T) {
	srv := newRoutine(t)
	a := agent(t, "gotest-fire-config", "")
	for _, url := range []string{"", "not a url", "://x", "http://example.com/fire", "ftp://127.0.0.1/fire", "https://"} {
		a.Config["fire_url"] = url
		err := (Adapter{Dir: t.TempDir()}).Deliver(a, batch, events)
		if err == nil || !strings.Contains(err.Error(), "landline agents add claude-routine") || strings.Contains(err.Error(), token) {
			t.Fatalf("url %q: %v", url, err)
		}
	}
	// No token in the Keychain.
	osx.DeleteSecret("fire:" + a.ID)
	a.Config["fire_url"] = srv.URL + "/fire"
	if err := (Adapter{Dir: t.TempDir()}).Deliver(a, batch, events); err == nil || !strings.Contains(err.Error(), "Keychain") {
		t.Fatalf("missing token: %v", err)
	}
	if srv.count() != 0 {
		t.Fatalf("a request was sent with a bad config: %d", srv.count())
	}
}

func TestADamagedBudgetFileDoesNotStopWakes(t *testing.T) {
	srv := newRoutine(t)
	a := agent(t, "gotest-fire/odd id", srv.URL+"/fire")
	ad := Adapter{Dir: t.TempDir()}
	if filepath.Dir(ad.StatePath(a.ID)) != ad.Dir || filepath.Base(ad.StatePath(a.ID)) != "fire-gotest-fire_odd_id.json" {
		t.Fatalf("an agent id must not move the file out of the folder: %s", ad.StatePath(a.ID))
	}
	os.WriteFile(ad.StatePath(a.ID), []byte("{not json"), 0o600)
	if err := ad.Deliver(a, batch, events); err != nil {
		t.Fatal(err)
	}
	var st struct{ Fires []time.Time }
	b, _ := os.ReadFile(ad.StatePath(a.ID))
	if json.Unmarshal(b, &st) != nil || len(st.Fires) != 1 {
		t.Fatalf("the file was not repaired: %s", b)
	}
}

func TestReleaseSlotOnErrorsAndAnthropicBetaOverride(t *testing.T) {
	srv := newRoutine(t)
	a := agent(t, "gotest-fire-release", srv.URL+"/fire")
	ad := Adapter{Dir: t.TempDir()}

	// 401, 403, 404, 500, 503 must release their rate-limit slot so repeated failures never exhaust Limit.
	statuses := []int64{401, 403, 404, 500, 503}
	for i := 0; i < Limit+10; i++ {
		srv.status.Store(statuses[i%len(statuses)])
		err := ad.Deliver(a, batch, events)
		if _, isBudget := budget(err); err == nil || isBudget {
			t.Fatalf("attempt %d status %d: want non-budget error, got %v", i, statuses[i%len(statuses)], err)
		}
	}
	srv.status.Store(0)
	if err := ad.Deliver(a, batch, events); err != nil {
		t.Fatalf("after error retries, budget must still have slots available: %v", err)
	}

	// Override anthropic-beta via env, then via agent config (config wins over env).
	t.Setenv("LANDLINE_FIRE_ANTHROPIC_BETA", "beta-from-env")
	if err := ad.Deliver(a, batch, events); err != nil {
		t.Fatal(err)
	}
	if got := srv.last().head.Get("Anthropic-Beta"); got != "beta-from-env" {
		t.Errorf("env anthropic-beta = %q, want beta-from-env", got)
	}
	a.Config["anthropic_beta"] = "beta-from-config"
	if err := ad.Deliver(a, batch, events); err != nil {
		t.Fatal(err)
	}
	if got := srv.last().head.Get("Anthropic-Beta"); got != "beta-from-config" {
		t.Errorf("config anthropic-beta = %q, want beta-from-config", got)
	}
}
