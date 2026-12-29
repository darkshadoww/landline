package threads

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestFindRunningClaudeTTYReadsSessionJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LANDLINE_AGENT_HOME", home)
	sessDir := filepath.Join(home, ".claude", "sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sid := "12345678-1234-1234-1234-123456789abc"
	b, _ := json.Marshal(map[string]any{
		"pid":       os.Getpid(),
		"sessionId": sid,
	})
	if err := os.WriteFile(filepath.Join(sessDir, "self.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	// Dead PID entry must be ignored.
	dead, _ := json.Marshal(map[string]any{
		"pid":       99999999,
		"sessionId": "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
	})
	if err := os.WriteFile(filepath.Join(sessDir, "dead.json"), dead, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, running := findRunningClaudeTTY(sid); !running {
		t.Fatalf("expected live session %s (current PID) to be detected as running", sid)
	}
	if _, running := findRunningClaudeTTY("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"); running {
		t.Fatal("dead PID session should not be reported as running")
	}
}

func setupFakeAgyDB(t testing.TB, baseDir string, rows []struct {
	id, title, preview, ws, mod string
}) {
	t.Helper()
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(baseDir, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE conversation_summaries (
		conversation_id TEXT PRIMARY KEY,
		title TEXT,
		preview TEXT,
		workspace_uris TEXT,
		status TEXT,
		last_modified_time TEXT,
		last_user_input_time TEXT,
		source TEXT,
		killed INTEGER,
		parent_conversation_id TEXT
	)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		_, err := db.Exec(`INSERT INTO conversation_summaries VALUES (?,?,?,?,?,?,?,?,0,'')`,
			r.id, r.title, r.preview, r.ws, "CASCADE_RUN_STATUS_IDLE", r.mod, r.mod, "")
		if err != nil {
			t.Fatal(err)
		}
	}
}

func writeJSONLRecord(t testing.TB, f *os.File, rec map[string]any) {
	t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
}

func TestSearchFullTranscriptSystemToolAndTieBreak(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LANDLINE_AGENT_HOME", home)
	baseDir := filepath.Join(home, ".gemini", "antigravity")

	now := time.Now().UTC()
	ownerID := "11111111-1111-1111-1111-111111111111"
	newerPassingID := "22222222-2222-2222-2222-222222222222"

	setupFakeAgyDB(t, baseDir, []struct{ id, title, preview, ws, mod string }{
		{ownerID, "Vendor Audit 2022", "Historical review", `["file:///work/vendor-audit"]`, now.Add(-10 * time.Minute).Format(time.RFC3339)},
		{newerPassingID, "Daily Operations", "General tasks", `["file:///work/ops"]`, now.Add(-1 * time.Minute).Format(time.RFC3339)},
	})

	// Build ownerID > 1.5 MB transcript where key identifiers sit in:
	// (a) middle blind spot (>96 KiB and <size-512 KiB), (b) past 1200 chars, (c) SYSTEM_MESSAGE, (d) tool_calls.
	ownerLogDir := filepath.Join(baseDir, "brain", ownerID, ".system_generated", "logs")
	if err := os.MkdirAll(ownerLogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ownerLogPath := filepath.Join(ownerLogDir, "transcript.jsonl")
	of, err := os.Create(ownerLogPath)
	if err != nil {
		t.Fatal(err)
	}
	defer of.Close()

	// Head padding > 120 KiB
	pad := strings.Repeat("Routine preparation context block for audit workspace. ", 40)
	for i := 0; i < 65; i++ {
		writeJSONLRecord(t, of, map[string]any{
			"type":       "PLANNER_RESPONSE",
			"created_at": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"content":    fmt.Sprintf("Step %d: %s", i, pad),
		})
	}
	// Middle blind-spot records (>120 KiB offset, plus >1200 chars offset inside turn)
	longPrefix := strings.Repeat("Detailed schedule breakdown line. ", 50) // ~1700 chars
	for i := 0; i < 4; i++ {
		writeJSONLRecord(t, of, map[string]any{
			"type":       "PLANNER_RESPONSE",
			"created_at": now.Add(-90 * time.Minute).Format(time.RFC3339),
			"content":    longPrefix + " Reached out to support@billing.example.com on thread tk998877mid.",
		})
	}
	// Tail padding > 600 KiB so previous lines stay strictly in the middle blind spot
	for i := 0; i < 320; i++ {
		writeJSONLRecord(t, of, map[string]any{
			"type":       "PLANNER_RESPONSE",
			"created_at": now.Add(-30 * time.Minute).Format(time.RFC3339),
			"content":    fmt.Sprintf("Later unrelated audit work %d: %s", i, pad),
		})
	}
	// Tail SYSTEM_MESSAGE cron wake and tool_calls mention
	writeJSONLRecord(t, of, map[string]any{
		"type":       "SYSTEM_MESSAGE",
		"created_at": now.Add(-15 * time.Minute).Format(time.RFC3339),
		"content":    "Scheduled cron watch: check reply from billing.example.com on ticket cronkey42.",
	})
	writeJSONLRecord(t, of, map[string]any{
		"type":       "PLANNER_RESPONSE",
		"created_at": now.Add(-10 * time.Minute).Format(time.RFC3339),
		"content":    "Checked mailbox status.",
		"tool_calls": []map[string]any{{"name": "mail_search", "args": map[string]any{"query": "toolcall77 billing.example.com"}}},
	})
	of.Close()

	// Build newer thread with only ONE passing mention
	newerLogDir := filepath.Join(baseDir, "brain", newerPassingID, ".system_generated", "logs")
	if err := os.MkdirAll(newerLogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nf, err := os.Create(filepath.Join(newerLogDir, "transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	writeJSONLRecord(t, nf, map[string]any{
		"type":       "PLANNER_RESPONSE",
		"created_at": now.Add(-1 * time.Minute).Format(time.RFC3339),
		"content":    "Note: billing.example.com inquiry belongs to the other audit.",
	})
	nf.Close()

	// 1. Middle blind-spot + >1200-char turn hit must succeed.
	res := Search(SearchOpts{Query: "tk998877mid", Harness: "antigravity-app", Days: 14, Limit: 10})
	if len(res.Candidates) != 1 || res.Candidates[0].ID != ownerID {
		t.Fatalf("expected middle >1200-char turn hit on %s, got %+v", ownerID, res.Candidates)
	}
	// 2. SYSTEM_MESSAGE hit must succeed.
	resSys := Search(SearchOpts{Query: "cronkey42", Harness: "antigravity-app", Days: 14, Limit: 10})
	if len(resSys.Candidates) != 1 || resSys.Candidates[0].ID != ownerID {
		t.Fatalf("expected SYSTEM_MESSAGE hit on %s, got %+v", ownerID, resSys.Candidates)
	}
	// 3. tool_calls hit must succeed.
	resTool := Search(SearchOpts{Query: "toolcall77", Harness: "antigravity-app", Days: 14, Limit: 10})
	if len(resTool.Candidates) != 1 || resTool.Candidates[0].ID != ownerID {
		t.Fatalf("expected tool_calls hit on %s, got %+v", ownerID, resTool.Candidates)
	}
	// 4. Tie-breaker: owner thread with multiple hits/fields must outrank newer single-mention thread.
	resTie := Search(SearchOpts{Query: "billing.example.com", Harness: "antigravity-app", Days: 14, Limit: 10})
	if len(resTie.Candidates) != 2 || resTie.Candidates[0].ID != ownerID {
		t.Fatalf("expected owner %s to outrank newer single-mention %s, got %+v", ownerID, newerPassingID, resTie.Candidates)
	}
	// 5. Incremental append detection: append a new message and verify immediate discovery.
	af, err := os.OpenFile(ownerLogPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	writeJSONLRecord(t, af, map[string]any{
		"type":       "USER_INPUT",
		"created_at": now.Format(time.RFC3339),
		"content":    "<USER_REQUEST>\nFollow up on appendedtoken99 today.\n</USER_REQUEST>",
	})
	af.Close()
	resInc := Search(SearchOpts{Query: "appendedtoken99", Harness: "antigravity-app", Days: 14, Limit: 10})
	if len(resInc.Candidates) != 1 || resInc.Candidates[0].ID != ownerID {
		t.Fatalf("expected incrementally appended USER_INPUT hit on %s, got %+v", ownerID, resInc.Candidates)
	}
	// 6. Truncated / TotalMatches check with Limit=1.
	resLim := Search(SearchOpts{Query: "billing.example.com", Harness: "antigravity-app", Days: 14, Limit: 1})
	if len(resLim.Candidates) != 1 || resLim.TotalMatches != 2 || !resLim.Truncated {
		t.Fatalf("expected TotalMatches=2 and Truncated=true with Limit=1, got total=%d trunc=%v len=%d",
			resLim.TotalMatches, resLim.Truncated, len(resLim.Candidates))
	}
}

func TestCodexReasoningSubstringAndCacheBounds(t *testing.T) {
	doc := &cachedDoc{}
	// Actual reasoning payload must be skipped.
	indexTranscriptLine([]byte(`{"type":"response_item","payload":{"type":"reasoning","content":[{"text":"secret_reasoning_blob_123"}]}}`), "codex", doc)
	// User message mentioning "reasoning" in text must NOT be dropped.
	indexTranscriptLine([]byte(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"text":"Check \"reasoning\" effort for ticket codexword77"}]}}`), "codex", doc)
	doc.finalizeStrings()
	if strings.Contains(doc.user+doc.asst, "secret_reasoning_blob_123") {
		t.Fatal("reasoning payload should not be indexed")
	}
	if !strings.Contains(doc.user, "codexword77") {
		t.Fatalf("user message containing reasoning text was dropped: %q", doc.user)
	}

	// compactField must preserve head and tail tokens cleanly within maxBytes.
	big := "headtoken111\n" + strings.Repeat("filler line content here\n", 100) + "tailtoken999\n"
	compacted := compactField(big, 400)
	if len(compacted) > 400 {
		t.Fatalf("compacted exceeded maxBytes: %d", len(compacted))
	}
	if !strings.Contains(compacted, "headtoken111") || !strings.Contains(compacted, "tailtoken999") {
		t.Fatalf("compactField lost head or tail token: %q", compacted)
	}

	// evictCacheLocked must enforce byte cap without evicting the newest entry.
	indexMu.Lock()
	origCache := indexCache
	origTotal := indexTotalBytes
	indexCache = map[string]*cachedDoc{
		"old": {key: "old", lastAccess: 1, cachedBytes: 600},
		"mid": {key: "mid", lastAccess: 2, cachedBytes: 600},
		"new": {key: "new", lastAccess: 3, cachedBytes: 600},
	}
	indexTotalBytes = 1800
	evictCacheLocked(1000)
	remaining := len(indexCache)
	_, hasNew := indexCache["new"]
	totalAfter := indexTotalBytes
	indexCache = origCache
	indexTotalBytes = origTotal
	indexMu.Unlock()
	if remaining != 1 || !hasNew || totalAfter != 600 {
		t.Fatalf("expected only newest doc (600 bytes) after byte eviction, got remaining=%d hasNew=%v total=%d", remaining, hasNew, totalAfter)
	}
}

func BenchmarkSearchSynthetic(b *testing.B) {
	home := b.TempDir()
	b.Setenv("LANDLINE_AGENT_HOME", home)
	baseDir := filepath.Join(home, ".gemini", "antigravity")
	now := time.Now().UTC()
	var rows []struct{ id, title, preview, ws, mod string }
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("33333333-3333-3333-3333-%012d", i)
		rows = append(rows, struct{ id, title, preview, ws, mod string }{
			id, fmt.Sprintf("Project Thread %d", i), "Routine preview", `["file:///work/proj"]`, now.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339),
		})
	}
	setupFakeAgyDB(b, baseDir, rows)
	pad := strings.Repeat("Standard routine execution text across steps. ", 30)
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("33333333-3333-3333-3333-%012d", i)
		logDir := filepath.Join(baseDir, "brain", id, ".system_generated", "logs")
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			b.Fatal(err)
		}
		f, err := os.Create(filepath.Join(logDir, "transcript.jsonl"))
		if err != nil {
			b.Fatal(err)
		}
		for s := 0; s < 50; s++ {
			msg := fmt.Sprintf("Step %d: %s", s, pad)
			if i == 7 && s == 25 {
				msg += " Contact billing.example.com invoice ref884422."
			}
			writeJSONLRecord(b, f, map[string]any{
				"type":       "PLANNER_RESPONSE",
				"created_at": now.Format(time.RFC3339),
				"content":    msg,
			})
		}
		f.Close()
	}
	// Warm index before timing loop.
	_ = Search(SearchOpts{Query: "ref884422 billing.example.com", Harness: "antigravity-app", Days: 14, Limit: 20})
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := Search(SearchOpts{Query: "ref884422 billing.example.com", Harness: "antigravity-app", Days: 14, Limit: 20})
		if len(res.Candidates) == 0 || res.Candidates[0].ID != "33333333-3333-3333-3333-000000000007" {
			b.Fatalf("unexpected benchmark result: %+v", res.Candidates)
		}
	}
}
