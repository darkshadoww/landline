package gate

// These tests run the real classifier code against real HTTP servers on loopback that speak the Anthropic
// messages and the OpenAI chat-completions wire formats, real /bin/sh commands, the real Keychain (under a
// test service name) and real ledger and audit files in a temp folder. Only the clock is moved by hand.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

const key = "sk-gotest-GATE-SECRET-51c9e0aa"
const canary = "CANARY-TEXT-zebra-quartz"
const canarySubject = "CANARY-SUBJECT-violet"
const canaryActor = "CANARY-ACTOR-walrus"

var events = []store.Event{
	{Source: "imessage", Bucket: "people", Kind: "message", Actor: canaryActor, ActorName: canaryActor + " Name", Text: "hello " + canary + " and more"},
	{Source: "email", Bucket: "people", Kind: "mail", Actor: canaryActor, Subject: canarySubject, Text: canary},
}

type call struct {
	path string
	head http.Header
	user string // the user content the server received
	sys  string // the system prompt the server received
}

// model is a fake model API. mode: "" answers with text; "500"; "badjson"; "hang".
type modelAPI struct {
	*httptest.Server
	provider string
	mu       sync.Mutex
	calls    []call
	text     atomic.Value
	mode     atomic.Value
	release  chan struct{}
}

func newAPI(t *testing.T, provider string) *modelAPI {
	m := &modelAPI{provider: provider, release: make(chan struct{})}
	m.text.Store("WAKE a person asks a question")
	m.mode.Store("")
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var in struct {
			Model     string
			MaxTokens int `json:"max_tokens"`
			System    string
			Messages  []struct{ Role, Content string }
		}
		c := call{path: r.URL.Path, head: r.Header.Clone()}
		if json.Unmarshal(b, &in) == nil && len(in.Messages) > 0 {
			c.user = in.Messages[len(in.Messages)-1].Content
			c.sys = in.System
			if in.Messages[0].Role == "system" {
				c.sys = in.Messages[0].Content
			}
		}
		m.mu.Lock()
		m.calls = append(m.calls, c)
		m.mu.Unlock()
		// Refuse what the real API would refuse.
		bad := in.Model == "" || len(in.Messages) == 0
		if provider == "anthropic" {
			bad = bad || r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != key || r.Header.Get("anthropic-version") == "" || in.MaxTokens == 0 || in.System == ""
		} else {
			bad = bad || r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer "+key || len(in.Messages) != 2 || in.Messages[0].Role != "system"
		}
		if bad {
			w.WriteHeader(400)
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad request"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch m.mode.Load().(string) {
		case "500": // a server that repeats the key in its error text
			w.WriteHeader(500)
			fmt.Fprintf(w, `{"type":"error","error":{"type":"api_error","message":"internal error for %s"}}`, key)
			return
		case "badjson":
			w.Write([]byte(`{"content": [ {"type":"text","text": "SKIP`))
			return
		case "hang":
			select {
			case <-r.Context().Done():
			case <-m.release:
			}
			return
		}
		text, _ := json.Marshal(m.text.Load().(string))
		if provider == "anthropic" {
			fmt.Fprintf(w, `{"id":"msg_01","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":%s}],"stop_reason":"end_turn","usage":{"input_tokens":120,"output_tokens":8}}`, in.Model, text)
		} else {
			fmt.Fprintf(w, `{"id":"chatcmpl-1","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%s},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":8}}`, in.Model, text)
		}
	}))
	t.Cleanup(func() { close(m.release); m.Close() })
	return m
}

func (m *modelAPI) count() int { m.mu.Lock(); defer m.mu.Unlock(); return len(m.calls) }
func (m *modelAPI) last() call { m.mu.Lock(); defer m.mu.Unlock(); return m.calls[len(m.calls)-1] }
func (m *modelAPI) cfg() Config {
	return Config{Enabled: true, Provider: m.provider, Model: map[string]string{"anthropic": "claude-haiku-test", "openai": "gpt-5-mini"}[m.provider], BaseURL: m.URL}
}

// home gives the test a clean Landline home and the key in the test Keychain.
func home(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("LANDLINE_HOME", dir)
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-gate")
	if err := osx.SetSecret("gate:key", key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { osx.DeleteSecret("gate:key") })
	return dir
}

func auditFile(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(AuditPath())
	if err != nil {
		t.Fatalf("no audit file: %v", err)
	}
	return string(b)
}

func newest(t *testing.T) AuditEntry {
	t.Helper()
	a := Audit(1)
	if len(a) != 1 {
		t.Fatalf("want an audit entry, got %d", len(a))
	}
	return a[0]
}

func noKey(t *testing.T, what, s string) {
	t.Helper()
	if strings.Contains(s, key) || strings.Contains(s, "GATE-SECRET") {
		t.Errorf("%s carries the key: %q", what, s)
	}
}

func TestDecisionsOnBothWireFormats(t *testing.T) {
	for _, provider := range []string{"anthropic", "openai"} {
		t.Run(provider, func(t *testing.T) {
			home(t)
			forget()
			api := newAPI(t, provider)
			old := Timeout
			Timeout = time.Second
			defer func() { Timeout = old }()
			cases := []struct {
				name, mode, text string
				wake, isErr      bool
				decision         string
			}{
				{"wake", "", "WAKE a person asks for an answer", true, false, "wake"},
				{"skip", "", "SKIP. small talk", false, false, "skip"},
				{"neither", "", "I think this may be important", true, true, "error"},
				{"http 500", "500", "", true, true, "error"},
				{"invalid json", "badjson", "", true, true, "error"},
				{"never answers", "hang", "", true, true, "error"},
			}
			for i, c := range cases {
				forget()
				api.mode.Store(c.mode)
				api.text.Store(c.text)
				start := time.Now()
				r := Run("agent-1", api.cfg(), events)
				took := time.Since(start)
				if r.Wake != c.wake || (r.Err != nil) != c.isErr {
					t.Errorf("%s: wake=%v err=%v, want wake=%v err=%v", c.name, r.Wake, r.Err, c.wake, c.isErr)
				}
				if c.mode == "hang" && (took < 900*time.Millisecond || took > 4*time.Second) {
					t.Errorf("%s: returned after %v, want about the 1 s timeout", c.name, took)
				}
				if r.Err != nil {
					noKey(t, c.name+" error", r.Err.Error())
				}
				noKey(t, c.name+" reason", r.Reason)
				if api.count() != i+1 {
					t.Fatalf("%s: server saw %d calls, want %d", c.name, api.count(), i+1)
				}
				got := api.last()
				if provider == "anthropic" {
					if got.head.Get("x-api-key") != key || got.head.Get("Authorization") != "" {
						t.Errorf("%s: the key is not in x-api-key only", c.name)
					}
				} else if got.head.Get("Authorization") != "Bearer "+key || got.head.Get("x-api-key") != "" {
					t.Errorf("%s: the key is not in Authorization only", c.name)
				}
				e := newest(t)
				if e.Decision != c.decision || e.Agent != "agent-1" || e.Events != 2 || e.InputSHA256 != store.Hash(got.user) {
					t.Errorf("%s: audit entry %+v (server input hash %s)", c.name, e, store.Hash(got.user))
				}
				if c.isErr && e.Reason == "" {
					t.Errorf("%s: audit entry of an error has no reason", c.name)
				}
			}
			if !strings.Contains(api.last().user, canary) {
				t.Fatal("the test is wrong: the server never received the message text")
			}
			if n := len(Audit(0)); n != len(cases) {
				t.Errorf("audit has %d entries, want %d", n, len(cases))
			}
			noKey(t, "audit file", auditFile(t))
			if s := CurrentSpend(); s.DayUSD <= 0 || s.MonthUSD != s.DayUSD {
				t.Errorf("spend was not counted: %+v", s)
			}
		})
	}
}

func TestMissingKeyAndUnknownProviderWake(t *testing.T) {
	home(t)
	api := newAPI(t, "anthropic")
	osx.DeleteSecret("gate:key")
	if r := Run("a", api.cfg(), events); !r.Wake || r.Err == nil || api.count() != 0 {
		t.Errorf("missing key: %+v, calls %d", r, api.count())
	}
	if wake, _, err := Decide(Config{Provider: "other"}, events); !wake || err == nil {
		t.Errorf("unknown provider: wake=%v err=%v", wake, err)
	}
	if s := CurrentSpend(); s.DayUSD != 0 {
		t.Errorf("a call that never went out was counted: %+v", s)
	}
}

func TestSpendCapStopsModelCallsAndFailsOpen(t *testing.T) {
	dir := home(t)
	forget()
	api := newAPI(t, "anthropic")
	api.text.Store("SKIP not important")
	clock := time.Date(2026, 11, 25, 10, 0, 0, 0, time.Local)
	now = func() time.Time { return clock }
	defer func() { now = time.Now }()
	cfg := api.cfg()
	cfg.DailyUSD = 0.000001

	if r := Run("a", cfg, events); r.Wake || r.Capped || r.CostUSD <= 0 || api.count() != 1 {
		t.Fatalf("first call: %+v, calls %d", r, api.count())
	}
	r := Run("a", cfg, events)
	if !r.Wake || !r.Capped || r.Err != nil || api.count() != 1 {
		t.Fatalf("second call must wake without a model call: %+v, calls %d", r, api.count())
	}
	if want := "classifier spend cap reached; waking every batch until 2026-11-26"; r.Reason != want || r.CapNotice != want {
		t.Errorf("reason %q, notice %q", r.Reason, r.CapNotice)
	}
	if e := newest(t); e.Decision != "capped" || e.CostUSD != 0 {
		t.Errorf("audit entry %+v", e)
	}
	if r := Run("a", cfg, events); !r.Capped || r.CapNotice != "" || api.count() != 1 {
		t.Errorf("third call: the notice must come once per day: %+v", r)
	}

	// A "restart": nothing is kept in memory, so the file alone must hold the totals.
	st, err := os.Stat(filepath.Join(dir, "gate-spend.json"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("ledger file: %v %v", st, err)
	}
	var onDisk Spend
	b, _ := os.ReadFile(filepath.Join(dir, "gate-spend.json"))
	if json.Unmarshal(b, &onDisk) != nil || onDisk.Day != "2026-11-25" || onDisk.Month != "2026-11" || onDisk.DayUSD <= 0 || onDisk.DayUSD != onDisk.MonthUSD {
		t.Fatalf("ledger on disk: %s", b)
	}
	if s := CurrentSpend(); s != onDisk {
		t.Errorf("CurrentSpend %+v differs from the file %+v", s, onDisk)
	}
	if _, err := os.Stat(filepath.Join(dir, "gate-spend.json.tmp")); err == nil {
		t.Error("a temp file of the atomic write was left behind")
	}

	// No cap: the model is called again. A command costs nothing and is never capped.
	nocap := cfg
	nocap.DailyUSD = 0
	forget()
	if r := Run("a", nocap, events); r.Capped || api.count() != 2 {
		t.Errorf("without a cap the model must be called: %+v", r)
	}
	if r := Run("a", Config{Provider: "command", Command: "echo SKIP", DailyUSD: 0.000001}, events); r.Capped || r.Wake || r.CostUSD != 0 {
		t.Errorf("command mode under a cap: %+v", r)
	}

	// The next day the daily total starts again, the month total stays, and the notice can come again.
	clock = clock.Add(24 * time.Hour)
	forget()
	if r := Run("a", cfg, events); r.Capped || api.count() != 3 {
		t.Fatalf("next day: %+v, calls %d", r, api.count())
	}
	if s := CurrentSpend(); s.Day != "2026-11-26" || s.MonthUSD <= s.DayUSD {
		t.Errorf("day rollover: %+v", s)
	}
	if r := Run("a", cfg, events); !r.Capped || r.CapNotice == "" {
		t.Errorf("next day, second call: %+v", r)
	}

	// A monthly cap holds until the first day of the next month.
	monthly := api.cfg()
	monthly.MonthlyUSD = 0.000001
	clock = clock.Add(24 * time.Hour)
	if r := Run("a", monthly, events); !r.Capped || !strings.HasSuffix(r.Reason, "until 2026-12-01") || api.count() != 3 {
		t.Errorf("monthly cap: %+v, calls %d", r, api.count())
	}
	clock = time.Date(2026, 12, 1, 0, 5, 0, 0, time.Local)
	forget()
	if r := Run("a", monthly, events); r.Capped || api.count() != 4 {
		t.Errorf("new month: %+v, calls %d", r, api.count())
	}
}

func TestEstimateUsesTheTable(t *testing.T) {
	if got := Estimate("command", "anything", 4000, 4000); got != 0 {
		t.Errorf("command costs %v", got)
	}
	// 4000 characters = 1000 tokens each way.
	if got, want := Estimate("anthropic", "claude-haiku-5-5", 4000, 4000), (1000*1.0+1000*5.0)/1e6; got != want {
		t.Errorf("haiku: %v, want %v", got, want)
	}
	if got, want := Estimate("openai", "some-new-model", 4000, 4000), (1000*DefaultPrice.In+1000*DefaultPrice.Out)/1e6; got != want {
		t.Errorf("default: %v, want %v", got, want)
	}
	if Estimate("openai", "gpt-5-mini", 4000, 0) >= Estimate("openai", "gpt-5", 4000, 0) {
		t.Error("the longer prefix must win")
	}
}

func TestAuditKeepsMetadataAndAHashButNoText(t *testing.T) {
	dir := home(t)
	forget()
	api := newAPI(t, "openai")
	api.text.Store("SKIP the code 482913 and card 4111111111111111 were named, year 2026. " + strings.Repeat("long reason ", 40))
	if r := Run("agent-x", api.cfg(), events); r.Wake || r.Err != nil {
		t.Fatalf("%+v", r)
	}
	sent := api.last().user
	if !strings.Contains(sent, canary) || !strings.Contains(sent, canarySubject) || !strings.Contains(sent, canaryActor) {
		t.Fatal("the test is wrong: the model did not receive text, subject and sender")
	}
	// A command decision too: its input is the JSON on stdin.
	stdin := filepath.Join(dir, "stdin.json")
	if r := Run("agent-x", Config{Provider: "command", Command: "cat > '" + stdin + "'; echo WAKE yes"}, events); !r.Wake || r.Err != nil {
		t.Fatalf("%+v", r)
	}
	got, _ := os.ReadFile(stdin)
	if !bytes.Contains(got, []byte(canary)) {
		t.Fatal("the command did not receive the events on stdin")
	}

	file := auditFile(t)
	for _, secret := range []string{canary, canarySubject, canaryActor, "482913", "4111111111111111", key} {
		if strings.Contains(file, secret) {
			t.Errorf("the audit file contains %q", secret)
		}
	}
	for what, h := range map[string]string{"model input": store.Hash(sent), "command stdin": store.Hash(string(got))} {
		if len(h) != 64 || !strings.Contains(file, h) {
			t.Errorf("the sha256 of the %s (%s) is not in the audit file", what, h)
		}
	}
	lines := strings.Split(strings.TrimSpace(file), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 audit lines, got %d", len(lines))
	}
	var e map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &e); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"at", "agent", "events", "meta", "input_sha256", "decision", "reason", "latency_ms", "cost_usd", "preset"} {
		if _, ok := e[k]; !ok {
			t.Errorf("audit line has no %q", k)
		}
	}
	if len(e) != 10 {
		t.Errorf("audit line has fields that are not in the list: %v", e)
	}
	if fmt.Sprint(e["meta"]) != "[map[bucket:people kind:message source:imessage] map[bucket:people kind:mail source:email]]" {
		t.Errorf("meta: %v", e["meta"])
	}
	reason := e["reason"].(string)
	if len([]rune(reason)) > 200 || !strings.Contains(reason, "code # and card # were named, year #") {
		t.Errorf("reason was not clipped and cleaned: %d %q", len(reason), reason)
	}
	if e["decision"] != "skip" || e["agent"] != "agent-x" || e["cost_usd"].(float64) <= 0 || e["preset"] != PresetEmailPersonal {
		t.Errorf("entry: %v", e)
	}
	if st, _ := os.Stat(AuditPath()); st.Mode().Perm() != 0o600 {
		t.Errorf("audit file mode %v", st.Mode().Perm())
	}
	if a := Audit(1); len(a) != 1 || a[0].Decision != "wake" {
		t.Errorf("Audit(1) must be the newest entry: %+v", a)
	}
}

func TestAuditFileIsTrimmedAndStaysPrivate(t *testing.T) {
	home(t)
	old := MaxAuditBytes
	MaxAuditBytes = 8 << 10
	defer func() { MaxAuditBytes = old }()
	os.WriteFile(AuditPath(), nil, 0o644) // a file that someone made readable
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ { // concurrent writers, as two agents' batches can be
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				appendAudit(AuditEntry{At: store.Now(), Agent: fmt.Sprintf("w%d-%03d", w, i), Events: 1, Decision: "wake", InputSHA256: store.Hash(fmt.Sprint(w, i))})
			}
		}(w)
	}
	wg.Wait()
	appendAudit(AuditEntry{At: store.Now(), Agent: "the-last", Decision: "skip"})
	st, err := os.Stat(AuditPath())
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode after trim: %v %v", st, err)
	}
	if st.Size() > MaxAuditBytes || st.Size() < MaxAuditBytes/4 {
		t.Errorf("size %d, cap %d", st.Size(), MaxAuditBytes)
	}
	lines := strings.Split(strings.TrimSpace(auditFile(t)), "\n")
	for i, l := range lines {
		var e AuditEntry
		if json.Unmarshal([]byte(l), &e) != nil || e.At == "" {
			t.Fatalf("line %d is not a whole entry: %q", i, l)
		}
	}
	if len(lines) >= 401 {
		t.Errorf("nothing was trimmed: %d lines", len(lines))
	}
	if a := Audit(3); len(a) != 3 || a[0].Agent != "the-last" {
		t.Errorf("the newest entry must survive the trim: %+v", a)
	}
}

func gone(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

func readPid(t *testing.T, path string) int {
	t.Helper()
	for i := 0; i < 50; i++ {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 1 {
				return pid
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no pid in %s", path)
	return 0
}

func TestCommandMode(t *testing.T) {
	dir := home(t)
	if r := Run("a", Config{Provider: "command", Command: "echo 'SKIP small talk'"}, events); r.Wake || r.Err != nil || r.Reason != "small talk" {
		t.Errorf("SKIP command: %+v", r)
	}
	if e := newest(t); e.Decision != "skip" || e.CostUSD != 0 {
		t.Errorf("audit: %+v", e)
	}
	if r := Run("a", Config{Provider: "command", Command: "echo SKIP; exit 3"}, events); !r.Wake || r.Err == nil {
		t.Errorf("exit 3 must wake with an error: %+v", r)
	}
	if e := newest(t); e.Decision != "error" {
		t.Errorf("audit: %+v", e)
	}

	// A command that starts a child and never ends: after the timeout the shell AND the child are gone.
	old := Timeout
	Timeout = time.Second
	defer func() { Timeout = old }()
	childFile, shellFile := filepath.Join(dir, "child.pid"), filepath.Join(dir, "shell.pid")
	start := time.Now()
	r := Run("a", Config{Provider: "command", Command: "sleep 300 & echo $! > '" + childFile + "'; echo $$ > '" + shellFile + "'; sleep 300"}, events)
	took := time.Since(start)
	child, shell := readPid(t, childFile), readPid(t, shellFile)
	t.Cleanup(func() { syscall.Kill(child, syscall.SIGKILL); syscall.Kill(shell, syscall.SIGKILL) })
	if !r.Wake || r.Err == nil {
		t.Errorf("a command that hangs must wake with an error: %+v", r)
	}
	if took < 900*time.Millisecond || took > 5*time.Second {
		t.Errorf("returned after %v, want about the 1 s timeout", took)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !(gone(child) && gone(shell)) {
		time.Sleep(50 * time.Millisecond)
	}
	if !gone(shell) {
		t.Errorf("the shell (pid %d) is still alive after the timeout", shell)
	}
	if !gone(child) {
		t.Errorf("the child of the shell (pid %d) is still alive: an orphan", child)
	}
	if e := newest(t); e.Decision != "error" || e.LatencyMS < 900 {
		t.Errorf("audit: %+v", e)
	}
}

func TestKillSwitchAndCapApplyToTheNextBatch(t *testing.T) {
	home(t)
	forget()
	s, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Close() })
	api := newAPI(t, "openai")
	api.text.Store("SKIP nothing to do")
	a := store.Agent{ID: "agent-live"}

	if wake, _, err := ForBatch(s, a, events); !wake || err != nil || api.count() != 0 {
		t.Fatalf("no config: wake=%v err=%v calls=%d", wake, err, api.count())
	}
	cfg := api.cfg()
	s.SetJSON("gate.config", cfg)
	if wake, reason, err := ForBatch(s, a, events); wake || err != nil || reason != "nothing to do" || api.count() != 1 {
		t.Fatalf("on: wake=%v reason=%q err=%v calls=%d", wake, reason, err, api.count())
	}
	if e := newest(t); e.Agent != "agent-live" {
		t.Errorf("audit agent: %+v", e)
	}
	// Events that a publisher marked as an incident, and self-tests, never go to the classifier.
	for _, ev := range []store.Event{{Source: "email", Bucket: "people", Text: "See the details.", Meta: map[string]string{"incident": "1"}}, {Source: "landline", Bucket: "people", Text: "x"}} {
		if wake, _, _ := ForBatch(s, a, []store.Event{events[0], ev}); !wake || api.count() != 1 {
			t.Errorf("%s/%s was gated", ev.Source, ev.Bucket)
		}
	}

	// `landline gate off` writes enabled=false. The same process, no restart: the next batch wakes.
	off := cfg
	off.Enabled = false
	s.SetJSON("gate.config", off)
	before := len(Audit(0))
	if wake, _, err := ForBatch(s, a, events); !wake || err != nil || api.count() != 1 {
		t.Fatalf("off: wake=%v err=%v calls=%d (the model must not be called)", wake, err, api.count())
	}
	if len(Audit(0)) != before {
		t.Error("a decision was recorded while the classifier is off")
	}
	s.SetJSON("gate.config", cfg)
	forget()
	if wake, _, _ := ForBatch(s, a, events); wake || api.count() != 2 {
		t.Fatalf("on again: wake=%v calls=%d", wake, api.count())
	}

	// A cap that is set while the daemon runs applies to the next batch, and is logged once at warn level.
	capped := cfg
	capped.DailyUSD = 0.000001
	s.SetJSON("gate.config", capped)
	for i := 0; i < 3; i++ {
		if wake, reason, err := ForBatch(s, a, events); !wake || err != nil || !strings.Contains(reason, "spend cap reached") {
			t.Fatalf("capped batch %d: wake=%v reason=%q err=%v", i, wake, reason, err)
		}
	}
	if api.count() != 2 {
		t.Errorf("the model was called at the cap: %d calls", api.count())
	}
	n := 0
	for _, l := range s.Logs(0, 100, "warn") {
		if l.Area == "gate" && strings.HasPrefix(l.Msg, "classifier spend cap reached; waking every batch until ") {
			n++
		}
		if strings.Contains(l.Msg+l.Data, canary) {
			t.Error("message text is in the log")
		}
	}
	if n != 1 {
		t.Errorf("the cap was logged %d times, want once per day", n)
	}
}
