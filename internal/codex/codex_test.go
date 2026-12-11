package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/delty/landline/internal/store"
)

func TestWakePromptConciseAndModePrecedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LANDLINE_AGENT_HOME", home)
	agentsMD := filepath.Join(home, "AGENTS.md")
	if err := os.WriteFile(agentsMD, []byte("# Global\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := store.Batch{ID: "bat_123"}
	evs := []store.Event{{Source: "email", Bucket: "people", Text: "SECRET-BODY"}}

	p := NoticeWithSkill(b, evs)
	lines := strings.Split(strings.TrimSpace(p), "\n")
	if len(lines) != 3 {
		t.Fatalf("WakePrompt must be 3 concise lines, got %d:\n%s", len(lines), p)
	}
	for _, want := range []string{
		"bat_123",
		filepath.Join(home, ".agents", "skills", "landline-inbox", "SKILL.md"),
		"rules_read",
		"batch_read",
		"batch_ack",
		"Notify only / Assist",
		agentsMD,
	} {
		if !strings.Contains(p, want) {
			t.Errorf("WakePrompt missing %q:\n%s", want, p)
		}
	}
	for _, forbid := range []string{"native Gmail connector", "SECRET-BODY"} {
		if strings.Contains(p, forbid) {
			t.Errorf("WakePrompt must not contain %q:\n%s", forbid, p)
		}
	}
}

func TestAgentMessageHasReadyIgnoresEchoedPrompt(t *testing.T) {
	echoed := `{"type":"item.completed","item":{"type":"user_message","text":"Now call whoami, then reply with exactly: READY"}}`
	var m map[string]any
	if err := json.Unmarshal([]byte(echoed), &m); err != nil {
		t.Fatal(err)
	}
	if agentMessageHasReady(m) {
		t.Fatal("echoed user_message must not satisfy READY check")
	}

	reply := `{"type":"item.completed","item":{"type":"agent_message","text":"READY"}}`
	m = nil
	if err := json.Unmarshal([]byte(reply), &m); err != nil {
		t.Fatal(err)
	}
	if !agentMessageHasReady(m) {
		t.Fatal("agent_message with READY must satisfy READY check")
	}
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func TestAppRTConcurrentCallsTurnCompletedAndReleaseQueueCheck(t *testing.T) {
	// 1. Concurrent rt.call must be race-free (testing rt.next read under rt.mu).
	pr, pw := io.Pipe()
	rt := &appRT{
		in:      pw,
		pending: map[string]chan rpcMsg{},
		notes:   make(chan rpcMsg, 4),
		gone:    make(chan struct{}),
		stderr:  &tailBuf{max: 8 << 10},
		stop:    func() { pw.Close() },
	}
	// Fake server goroutine echoing JSON-RPC responses for concurrent calls.
	var callsMu sync.Mutex
	seenMethods := []string{}
	queueHasItems := true
	go func() {
		dec := json.NewDecoder(pr)
		for {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if err := dec.Decode(&req); err != nil {
				return
			}
			callsMu.Lock()
			seenMethods = append(seenMethods, req.Method)
			hasQ := queueHasItems
			callsMu.Unlock()
			var res json.RawMessage
			switch req.Method {
			case "thread/queue/list":
				if hasQ {
					res = json.RawMessage(`{"data":[{"id":"q1"}]}`)
				} else {
					res = json.RawMessage(`{"data":[]}`)
				}
			case "thread/loaded/list":
				res = json.RawMessage(`{"data":[]}`)
			default:
				res = json.RawMessage(`{"ok":true}`)
			}
			idCopy := append(json.RawMessage(nil), req.ID...)
			rt.mu.Lock()
			ch := rt.pending[string(idCopy)]
			delete(rt.pending, string(idCopy))
			rt.mu.Unlock()
			if ch != nil {
				ch <- rpcMsg{ID: &idCopy, Result: res}
			}
		}
	}()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := rt.call(ctx, fmt.Sprintf("ping/%d", i), map[string]any{}, nil); err != nil {
				t.Errorf("call %d failed: %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	// 2. enqueueNote must deliver turn/completed even when rt.notes is completely full.
	for i := 0; i < cap(rt.notes)+5; i++ {
		rt.enqueueNote(rpcMsg{Method: "item/delta"})
	}
	rt.enqueueNote(rpcMsg{Method: "turn/completed", Params: json.RawMessage(`{"threadId":"t1","turn":{"status":"completed"}}`)})
	foundCompleted := false
	for len(rt.notes) > 0 {
		if m := <-rt.notes; m.Method == "turn/completed" {
			foundCompleted = true
		}
	}
	if !foundCompleted {
		t.Fatal("turn/completed was dropped when rt.notes was full")
	}

	// 3. tailBuf retains crash diagnostics up to max bytes.
	rt.stderr.Write([]byte(strings.Repeat("x", 9000) + "FATAL-CRASH-MARKER"))
	if err := rt.diagErr("runtime ended"); !strings.Contains(err.Error(), "FATAL-CRASH-MARKER") {
		t.Fatalf("diagErr lost stderr tail: %v", err)
	}

	// 4. release() must NOT call thread/unsubscribe when thread/queue/list is non-empty.
	rt.stop = func() {} // keep pipe alive for the second release check
	rt.release("thr-queued")
	callsMu.Lock()
	for _, m := range seenMethods {
		if m == "thread/unsubscribe" {
			t.Fatal("release() called thread/unsubscribe while thread queue was non-empty")
		}
	}
	seenMethods = nil
	queueHasItems = false
	callsMu.Unlock()

	// When queue is empty, release() MUST call thread/unsubscribe.
	rt.stop = func() { pw.Close() }
	rt.release("thr-empty")
	callsMu.Lock()
	unsubscribed := false
	for _, m := range seenMethods {
		if m == "thread/unsubscribe" {
			unsubscribed = true
		}
	}
	callsMu.Unlock()
	if !unsubscribed {
		t.Fatal("release() did not call thread/unsubscribe when thread queue was empty")
	}
}

func TestResolveVisibleAppCWD(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LANDLINE_AGENT_HOME", home)
	t.Setenv("CODEX_HOME", "")

	savedRoot := filepath.Join(home, "projects", "crm")
	subWork := filepath.Join(home, "work", "package-tracking")
	if err := os.MkdirAll(savedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subWork, 0o755); err != nil {
		t.Fatal(err)
	}
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stateJSON, _ := json.Marshal(map[string]any{
		"electron-owner-value:active-workspace-roots:abc":         []string{home},
		"electron-owner-value:electron-saved-workspace-roots:abc": []string{savedRoot, home},
	})
	if err := os.WriteFile(filepath.Join(codexDir, ".codex-global-state.json"), stateJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	// Subfolder of active root maps up to active root so Codex Desktop sidebar displays it.
	if cwd, active := resolveVisibleAppCWD(subWork); cwd != home || !active {
		t.Fatalf("resolveVisibleAppCWD(subWork) = (%q, %v), want (%q, true)", cwd, active, home)
	}
	// Empty workspace picks the active root instead of Landline's data directory.
	if cwd, active := resolveVisibleAppCWD(""); cwd != home || !active {
		t.Fatalf("resolveVisibleAppCWD(\"\") = (%q, %v), want (%q, true)", cwd, active, home)
	}
	// Exact saved root keeps that workspace and flags active=false so caller pins if needed.
	if cwd, active := resolveVisibleAppCWD(savedRoot); cwd != savedRoot || active {
		t.Fatalf("resolveVisibleAppCWD(savedRoot) = (%q, %v), want (%q, false)", cwd, active, savedRoot)
	}
}
