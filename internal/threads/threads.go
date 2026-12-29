// Package threads provides universal, read/write cross-harness thread discovery, transcript reading, and
// message delivery across locally installed coding agents: Codex (CLI + ChatGPT App), Claude Code (CLI +
// idle Desktop Code sessions), Antigravity Desktop App, and Antigravity CLI (`agy`).
package threads

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/delty/landline/internal/antigravity"
	"github.com/delty/landline/internal/claudecode"
	"github.com/delty/landline/internal/codex"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

// HarnessInfo reports one detected harness on this Mac and whether delivery is ready.
type HarnessInfo struct {
	ID      string `json:"id"` // codex | claude-code | antigravity-app | antigravity-cli
	Label   string `json:"label"`
	CanRead bool   `json:"can_read"`
	CanSend bool   `json:"can_send"`
	Note    string `json:"note,omitempty"`
}

// Candidate is one thread returned by Search.
type Candidate struct {
	Harness         string   `json:"harness"`
	ID              string   `json:"id"`
	Title           string   `json:"title"`
	Preview         string   `json:"preview,omitempty"`
	Workspace       string   `json:"workspace,omitempty"`
	Status          string   `json:"status,omitempty"`
	UpdatedAt       string   `json:"updated_at"`
	LastMessageAt   string   `json:"last_message_at,omitempty"`
	LastTurnSnippet string   `json:"last_turn_snippet,omitempty"`
	TurnCount       int      `json:"turn_count,omitempty"`
	MatchSource     string   `json:"match_source,omitempty"` // title | transcript | recent
	MatchedTerms    []string `json:"matched_terms,omitempty"`
	MatchHits       int      `json:"match_hits,omitempty"`
	MatchedIn       []string `json:"matched_in,omitempty"`
	matchScore      int
	updatedUnix     int64
	lastMsgUnix     int64
}

// SearchResult is returned by Search with candidate threads, detected harnesses, and any coverage warnings.
type SearchResult struct {
	Candidates       []Candidate   `json:"candidates"`
	TotalMatches     int           `json:"total_matches,omitempty"`
	Truncated        bool          `json:"truncated,omitempty"`
	Harnesses        []HarnessInfo `json:"harnesses"`
	CoverageWarnings []string      `json:"coverage_warnings,omitempty"`
}

// Turn is one user or assistant message from Read.
type Turn struct {
	Role string `json:"role"` // user | assistant
	At   string `json:"at,omitempty"`
	Text string `json:"text"`
}

// ThreadContext is the result of Read.
type ThreadContext struct {
	Harness       string `json:"harness"`
	ID            string `json:"id"`
	Title         string `json:"title,omitempty"`
	Workspace     string `json:"workspace,omitempty"`
	Status        string `json:"status,omitempty"`
	LastMessageAt string `json:"last_message_at,omitempty"`
	TotalTurns    int    `json:"total_turns"`
	Warning       string `json:"warning,omitempty"`
	Turns         []Turn `json:"turns"`
}

// SendResult is the receipt of Send or Create.
type SendResult struct {
	OK       bool   `json:"ok"`
	Harness  string `json:"harness"`
	ThreadID string `json:"thread_id"`
	Title    string `json:"title,omitempty"`
	Channel  string `json:"channel"`
	Status   string `json:"status"` // created | delivered | queued
	Response string `json:"response,omitempty"`
	SentAt   string `json:"sent_at"`
}

// SearchOpts controls Search.
type SearchOpts struct {
	Query      string
	Days       int
	Harness    string
	Limit      int
	ExcludeIDs map[string]bool
}

func homeDir() string {
	if h := os.Getenv("LANDLINE_AGENT_HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// DetectedHarnesses returns the harnesses present on this Mac.
func DetectedHarnesses() []HarnessInfo {
	home := homeDir()
	out := []HarnessInfo{}

	codexDB := filepath.Join(home, ".codex", "state_5.sqlite")
	if exists(codexDB) || osx.CodexPath() != "" {
		out = append(out, HarnessInfo{
			ID:      "codex",
			Label:   "Codex (CLI & ChatGPT app)",
			CanRead: exists(codexDB),
			CanSend: osx.CodexPath() != "",
		})
	}

	claudeDir := filepath.Join(home, ".claude", "projects")
	claudeBin := claudecode.Path()
	if exists(claudeDir) || claudeBin != "" {
		out = append(out, HarnessInfo{
			ID:      "claude-code",
			Label:   "Claude Code (CLI, iTerm2/tmux & app sessions)",
			CanRead: exists(claudeDir),
			CanSend: claudeBin != "",
		})
	}

	agyAppDB := filepath.Join(home, ".gemini", "antigravity", "conversation_summaries.db")
	if exists(agyAppDB) {
		_, _, _, bridgeOK := antigravity.ResolveBridge()
		note := ""
		if !bridgeOK {
			note = "enable Landline's Antigravity App bridge in Settings to wake App threads"
		}
		out = append(out, HarnessInfo{
			ID:      "antigravity-app",
			Label:   "Antigravity Desktop App",
			CanRead: true,
			CanSend: bridgeOK,
			Note:    note,
		})
	}

	agyCLIDB := filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db")
	agyBin := antigravity.Path()
	if exists(agyCLIDB) || agyBin != "" {
		out = append(out, HarnessInfo{
			ID:      "antigravity-cli",
			Label:   "Antigravity CLI (agy)",
			CanRead: exists(agyCLIDB) || agyBin != "",
			CanSend: agyBin != "",
		})
	}

	return out
}

type queryTerm struct {
	raw          string
	wordBoundary bool // true for short terms (<= 4 chars) to enforce word boundaries
	specific     bool // true for identifiers (>= 7 chars or with digits/@/._/-)
}

func splitTerms(query string) []queryTerm {
	raw := strings.FieldsFunc(strings.TrimSpace(query), func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\t' || r == ' '
	})
	seen := map[string]bool{}
	out := make([]queryTerm, 0, len(raw))
	for _, t := range raw {
		t = strings.TrimSpace(strings.Trim(t, `"'`))
		low := strings.ToLower(t)
		if len(low) < 2 || seen[low] {
			continue
		}
		seen[low] = true
		out = append(out, queryTerm{
			raw:          low,
			wordBoundary: len(low) <= 4,
			specific:     isSpecificTerm(low),
		})
	}
	return out
}

func matchTerms(hay string, terms []queryTerm) []string {
	if len(terms) == 0 || hay == "" {
		return nil
	}
	low := strings.ToLower(hay)
	var m []string
	for _, t := range terms {
		if countTermHits(low, t.raw, t.wordBoundary, 1) > 0 {
			m = append(m, t.raw)
		}
	}
	return m
}

// matchTurns searches only user/assistant conversation text, avoiding false positives from tool outputs,
// skill catalogs, or base64 blobs.
func matchTurns(turns []Turn, terms []queryTerm) []string {
	if len(terms) == 0 || len(turns) == 0 {
		return nil
	}
	found := map[string]bool{}
	for _, tr := range turns {
		if len(found) == len(terms) {
			break
		}
		for _, m := range matchTerms(tr.Text, terms) {
			found[m] = true
		}
	}
	if len(found) == 0 {
		return nil
	}
	out := make([]string, 0, len(found))
	for _, t := range terms {
		if found[t.raw] {
			out = append(out, t.raw)
		}
	}
	return out
}

func mergeTerms(a, b []string, terms []queryTerm) []string {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	seen := map[string]bool{}
	for _, x := range a {
		seen[x] = true
	}
	for _, x := range b {
		seen[x] = true
	}
	out := make([]string, 0, len(seen))
	for _, t := range terms {
		if seen[t.raw] {
			out = append(out, t.raw)
		}
	}
	return out
}

func summarizeTurns(turns []Turn) (lastAt string, lastUnix int64, snippet string) {
	if len(turns) == 0 {
		return "", 0, ""
	}
	last := turns[len(turns)-1]
	snippet = "[" + last.Role + "] " + store.Clip(strings.Join(strings.Fields(last.Text), " "), 180)
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].At != "" {
			if t := parseSQLiteTime(turns[i].At); !t.IsZero() {
				return t.Format(time.RFC3339), t.Unix(), snippet
			}
			return turns[i].At, 0, snippet
		}
	}
	return "", 0, snippet
}

func isLandlineOwnTitle(title string) bool {
	t := strings.ToLower(strings.TrimSpace(title))
	return t == "landline inbox" ||
		strings.HasPrefix(t, "landline inbox ") ||
		strings.HasPrefix(t, "this is my landline inbox thread") ||
		strings.HasPrefix(t, "you are my landline inbox thread")
}

// Search discovers recent threads across installed harnesses.
func Search(opts SearchOpts) SearchResult {
	if opts.Days <= 0 {
		opts.Days = 14
	}
	if opts.Days > 90 {
		opts.Days = 90
	}
	if opts.Limit <= 0 {
		opts.Limit = 20
	}
	if opts.Limit > 50 {
		opts.Limit = 50
	}
	terms := splitTerms(opts.Query)
	cutoff := time.Now().Add(-time.Duration(opts.Days) * 24 * time.Hour)
	want := normalizeHarness(opts.Harness)
	harnesses := DetectedHarnesses()

	all := []Candidate{}
	var warns []string
	var resMu sync.Mutex
	var wg sync.WaitGroup
	for _, h := range harnesses {
		if want != "" && h.ID != want {
			continue
		}
		if !h.CanRead {
			continue
		}
		hid := h.ID
		wg.Add(1)
		go func() {
			defer wg.Done()
			var cs []Candidate
			var w []string
			switch hid {
			case "codex":
				cs, w = searchCodex(terms, cutoff, opts.ExcludeIDs)
			case "claude-code":
				cs = searchClaude(terms, cutoff, opts.ExcludeIDs)
			case "antigravity-app":
				cs = searchAgyDir("antigravity-app", filepath.Join(homeDir(), ".gemini", "antigravity"), terms, cutoff, opts.ExcludeIDs)
			case "antigravity-cli":
				cs = searchAgyCLI(terms, cutoff, opts.ExcludeIDs)
			}
			resMu.Lock()
			all = append(all, cs...)
			warns = append(warns, w...)
			resMu.Unlock()
		}()
	}
	wg.Wait()

	sort.Slice(all, func(i, j int) bool {
		if len(all[i].MatchedTerms) != len(all[j].MatchedTerms) {
			return len(all[i].MatchedTerms) > len(all[j].MatchedTerms)
		}
		if all[i].matchScore != all[j].matchScore {
			return all[i].matchScore > all[j].matchScore
		}
		ti := all[i].lastMsgUnix
		if ti == 0 {
			ti = all[i].updatedUnix
		}
		tj := all[j].lastMsgUnix
		if tj == 0 {
			tj = all[j].updatedUnix
		}
		return ti > tj
	})
	totalMatches := 0
	if len(terms) > 0 {
		totalMatches = len(all)
	}
	truncated := len(all) > opts.Limit
	if len(all) > opts.Limit {
		all = all[:opts.Limit]
	}
	return SearchResult{
		Candidates:       all,
		TotalMatches:     totalMatches,
		Truncated:        truncated,
		Harnesses:        harnesses,
		CoverageWarnings: warns,
	}
}

// ---- Codex ----

// readHeadTailLines streams JSONL lines from a transcript, capping work on multi-hundred-MB logs to the
// first headBytes (opening context/cwd) and last tailBytes (most recent turns and titles).
func readHeadTailLines(path string, headBytes, tailBytes int64, fn func(line []byte)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	scanChunk := func(r io.Reader) {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64<<10), 4<<20)
		for sc.Scan() {
			b := sc.Bytes()
			if len(b) > 0 {
				fn(b)
			}
		}
	}
	if st.Size() <= headBytes+tailBytes {
		scanChunk(f)
		return nil
	}
	if headBytes > 0 {
		scanChunk(io.LimitReader(f, headBytes))
	}
	if tailBytes > 0 {
		if _, err := f.Seek(st.Size()-tailBytes, io.SeekStart); err == nil {
			rd := bufio.NewReaderSize(f, 64<<10)
			// Discard the partial line at the seek boundary.
			_, _ = rd.ReadSlice('\n')
			scanChunk(rd)
		}
	}
	return nil
}

func parseCodexRollout(path string, headBytes, tailBytes int64) ([]Turn, string) {
	if path == "" {
		return nil, ""
	}
	if strings.HasSuffix(strings.ToLower(path), ".zst") {
		return nil, "compressed .zst rollout skipped"
	}
	var turns []Turn
	err := readHeadTailLines(path, headBytes, tailBytes, func(line []byte) {
		// Fast pre-filter before JSON unmarshal: skip tool outputs, diffs, and reasoning blobs.
		if !bytes.Contains(line, []byte(`"response_item"`)) && !bytes.Contains(line, []byte(`"event_msg"`)) {
			return
		}
		if bytes.Contains(line, []byte(`"function_call`)) || bytes.Contains(line, []byte(`"custom_tool_call`)) || bytes.Contains(line, []byte(`"reasoning"`)) {
			return
		}
		var rec struct {
			Timestamp string `json:"timestamp"`
			Type      string `json:"type"`
			Payload   struct {
				Type    string `json:"type"`
				Role    string `json:"role"`
				Message string `json:"message"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &rec) != nil {
			return
		}
		switch rec.Type {
		case "response_item":
			if rec.Payload.Role != "user" && rec.Payload.Role != "assistant" {
				return
			}
			var parts []string
			for _, c := range rec.Payload.Content {
				if strings.TrimSpace(c.Text) != "" {
					parts = append(parts, strings.TrimSpace(c.Text))
				}
			}
			if txt := strings.TrimSpace(strings.Join(parts, "\n")); txt != "" {
				turns = append(turns, Turn{Role: rec.Payload.Role, At: rec.Timestamp, Text: store.Clip(txt, 1200)})
			}
		case "event_msg":
			if rec.Payload.Type == "user_message" && strings.TrimSpace(rec.Payload.Message) != "" {
				turns = append(turns, Turn{Role: "user", At: rec.Timestamp, Text: store.Clip(strings.TrimSpace(rec.Payload.Message), 1200)})
			} else if rec.Payload.Type == "agent_message" && strings.TrimSpace(rec.Payload.Message) != "" {
				turns = append(turns, Turn{Role: "assistant", At: rec.Timestamp, Text: store.Clip(strings.TrimSpace(rec.Payload.Message), 1200)})
			}
		}
	})
	if err != nil {
		return nil, "rollout file unreadable"
	}
	return turns, ""
}

func searchCodex(terms []queryTerm, cutoff time.Time, exclude map[string]bool) ([]Candidate, []string) {
	home := homeDir()
	dbPath := filepath.Join(home, ".codex", "state_5.sqlite")
	db, err := osx.OpenRO(dbPath)
	if err != nil {
		return nil, nil
	}
	rows, err := db.Query(`SELECT id, COALESCE(NULLIF(name,''), title, ''), COALESCE(NULLIF(preview,''), first_user_message, ''), COALESCE(cwd,''), COALESCE(NULLIF(recency_at,0), updated_at, 0), COALESCE(rollout_path,'')
		FROM threads WHERE archived=0 AND attached_thread_parent_id IS NULL
		AND source IN ('cli', 'vscode', '{"custom":"atlas"}', '{"custom":"chatgpt"}')
		AND COALESCE(NULLIF(recency_at,0), updated_at, 0)>=?
		ORDER BY COALESCE(NULLIF(recency_at,0), updated_at, 0) DESC LIMIT 120`, cutoff.Unix())
	if err != nil {
		db.Close()
		return nil, nil
	}
	type codexRow struct {
		id, title, preview, cwd, rollout string
		upd                                int64
	}
	var items []codexRow
	for rows.Next() {
		var r codexRow
		if rows.Scan(&r.id, &r.title, &r.preview, &r.cwd, &r.upd, &r.rollout) != nil {
			continue
		}
		if exclude[r.id] || isLandlineOwnTitle(r.title) {
			continue
		}
		items = append(items, r)
	}
	rows.Close()
	db.Close()

	var mu sync.Mutex
	out := make([]Candidate, 0, len(items))
	skippedRollouts := 0

	if len(terms) == 0 {
		// Recent mode: keep SQLite recency order and parse tail summaries only for the newest 25.
		for i, r := range items {
			updStr := time.Unix(r.upd, 0).UTC().Format(time.RFC3339)
			lastAt, lastUnix, snippet, turnCount := updStr, r.upd, "", 0
			if r.rollout == "" || strings.HasSuffix(strings.ToLower(r.rollout), ".zst") || !exists(r.rollout) {
				if r.rollout != "" {
					skippedRollouts++
				}
			} else if i < 25 {
				if la, lu, sn, tc, _, ok := getCachedTailSummary(home, r.rollout, "codex"); ok && la != "" {
					lastAt, lastUnix, snippet, turnCount = la, lu, sn, tc
				}
			}
			out = append(out, Candidate{
				Harness:         "codex",
				ID:              r.id,
				Title:           store.Clip(strings.Join(strings.Fields(r.title), " "), 140),
				Preview:         store.Clip(strings.Join(strings.Fields(r.preview), " "), 180),
				Workspace:       r.cwd,
				Status:          "active",
				UpdatedAt:       updStr,
				LastMessageAt:   lastAt,
				LastTurnSnippet: snippet,
				TurnCount:       turnCount,
				MatchSource:     "recent",
				updatedUnix:     r.upd,
				lastMsgUnix:     lastUnix,
			})
		}
	} else {
		runWorkerPool(items, 4, func(r codexRow) {
			var doc docSnapshot
			var ok bool
			compressedOrMissing := r.rollout == "" || strings.HasSuffix(strings.ToLower(r.rollout), ".zst") || !exists(r.rollout)
			if !compressedOrMissing {
				doc, ok = getOrUpdateDoc(home, r.rollout, "codex")
			}
			ev := evalTerms(r.id+" "+r.title+" "+r.preview+" "+r.cwd, doc, terms)
			if compressedOrMissing && r.rollout != "" {
				mu.Lock()
				skippedRollouts++
				mu.Unlock()
			}
			if len(ev.matchedTerms) == 0 {
				return
			}
			updStr := time.Unix(r.upd, 0).UTC().Format(time.RFC3339)
			lastAt, lastUnix, snippet, turnCount := updStr, r.upd, "", 0
			if ok {
				if la, lu, sn, tc, _, tok := getCachedTailSummary(home, r.rollout, "codex"); tok && la != "" {
					lastAt, lastUnix, snippet, turnCount = la, lu, sn, tc
				}
			}
			mu.Lock()
			out = append(out, Candidate{
				Harness:         "codex",
				ID:              r.id,
				Title:           store.Clip(strings.Join(strings.Fields(r.title), " "), 140),
				Preview:         store.Clip(strings.Join(strings.Fields(r.preview), " "), 180),
				Workspace:       r.cwd,
				Status:          "active",
				UpdatedAt:       updStr,
				LastMessageAt:   lastAt,
				LastTurnSnippet: snippet,
				TurnCount:       turnCount,
				MatchSource:     ev.matchSource,
				MatchedTerms:    ev.matchedTerms,
				MatchHits:       ev.matchHits,
				MatchedIn:       ev.matchedIn,
				matchScore:      ev.matchScore,
				updatedUnix:     r.upd,
				lastMsgUnix:     lastUnix,
			})
			mu.Unlock()
		})
	}
	var warns []string
	if skippedRollouts > 0 {
		warns = append(warns, fmt.Sprintf("codex: %d rollout transcript(s) were compressed or unreadable (title/preview still searched)", skippedRollouts))
	}
	return out, warns
}

func readCodex(id string, maxTurns int) (*ThreadContext, error) {
	dbPath := filepath.Join(homeDir(), ".codex", "state_5.sqlite")
	db, err := osx.OpenRO(dbPath)
	if err != nil {
		return nil, fmt.Errorf("Codex state database did not open: %w", err)
	}
	defer db.Close()
	var title, cwd, rollout string
	var upd int64
	if err := db.QueryRow(`SELECT COALESCE(NULLIF(name,''), title, ''), COALESCE(cwd,''), COALESCE(rollout_path,''), COALESCE(NULLIF(recency_at,0), updated_at, 0) FROM threads WHERE id=?`, id).Scan(&title, &cwd, &rollout, &upd); err != nil {
		return nil, fmt.Errorf("Codex thread %q not found", id)
	}
	turns, warn := parseCodexRollout(rollout, 64<<10, 2<<20)
	lastAt, _, _ := summarizeTurns(turns)
	if lastAt == "" && upd > 0 {
		lastAt = time.Unix(upd, 0).UTC().Format(time.RFC3339)
	}
	return &ThreadContext{
		Harness:       "codex",
		ID:            id,
		Title:         store.Clip(strings.Join(strings.Fields(title), " "), 140),
		Workspace:     cwd,
		Status:        "active",
		LastMessageAt: lastAt,
		TotalTurns:    len(turns),
		Warning:       warn,
		Turns:         tailTurns(turns, maxTurns),
	}, nil
}

func sendCodex(ctx context.Context, threadID, message string) (*SendResult, error) {
	// 1. Prefer the ChatGPT app Codex runtime: injects right away via thread/queue/add
	//    when the thread is busy/open (active writer), without waiting for the current turn.
	if codex.AppRuntime() != "" {
		if ch, st, resp, err := codex.SendToThread(ctx, threadID, message); err == nil {
			return &SendResult{
				OK:       true,
				Harness:  "codex",
				ThreadID: threadID,
				Channel:  ch,
				Status:   st,
				Response: store.Clip(strings.TrimSpace(resp), 500),
				SentAt:   store.Now(),
			}, nil
		}
	}
	bin := codex.AppRuntime()
	if bin == "" {
		bin = osx.CodexPath()
	}
	if bin == "" {
		return nil, fmt.Errorf("Codex CLI not found on this Mac")
	}
	// 2. Try `codex queue --resume` (delivers right away to open/busy Codex threads and resumes idle ones).
	qcmd := osx.Command(ctx, bin, "queue", "--resume", "--thread", threadID, "--message", message)
	qcmd.Stdin = nil
	var qout bytes.Buffer
	qcmd.Stdout, qcmd.Stderr = &qout, &qout
	if err := qcmd.Run(); err == nil {
		return &SendResult{
			OK:       true,
			Harness:  "codex",
			ThreadID: threadID,
			Channel:  "codex-queue",
			Status:   "queued",
			Response: store.Clip(strings.TrimSpace(qout.String()), 500),
			SentAt:   store.Now(),
		}, nil
	}
	// 3. Fallback: resume idle CLI thread directly.
	rcmd := osx.Command(ctx, bin, "exec", "resume", "--skip-git-repo-check", "--dangerously-bypass-approvals-and-sandbox", threadID, message)
	rcmd.Stdin = nil
	var rout bytes.Buffer
	rcmd.Stdout, rcmd.Stderr = &rout, &rout
	if err := rcmd.Run(); err != nil {
		return nil, fmt.Errorf("codex resume failed: %s", store.Clip(strings.TrimSpace(rout.String()), 400))
	}
	return &SendResult{
		OK:       true,
		Harness:  "codex",
		ThreadID: threadID,
		Channel:  "codex-exec-resume",
		Status:   "delivered",
		Response: store.Clip(strings.TrimSpace(rout.String()), 500),
		SentAt:   store.Now(),
	}, nil
}

// ---- Claude Code ----

type claudeMeta struct {
	id, path string
	mtime    time.Time
}

func scanClaudeFiles(cutoff time.Time) []claudeMeta {
	root := filepath.Join(homeDir(), ".claude", "projects")
	dirs, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []claudeMeta
	for _, d := range dirs {
		if !d.IsDir() || strings.Contains(d.Name(), "Landline-claude-code") {
			continue
		}
		pdir := filepath.Join(root, d.Name())
		entries, err := os.ReadDir(pdir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			info, err := e.Info()
			if err != nil || info.ModTime().Before(cutoff) {
				continue
			}
			id := strings.TrimSuffix(e.Name(), ".jsonl")
			out = append(out, claudeMeta{id: id, path: filepath.Join(pdir, e.Name()), mtime: info.ModTime()})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].mtime.After(out[j].mtime) })
	if len(out) > 120 {
		out = out[:120]
	}
	return out
}

func extractClaudeText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				parts = append(parts, strings.TrimSpace(b.Text))
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	}
	return ""
}

func inspectClaudeSession(path string, headBytes, tailBytes int64) (cwd, title, preview string, turns []Turn) {
	var firstUser string
	_ = readHeadTailLines(path, headBytes, tailBytes, func(line []byte) {
		// Fast pre-filter before JSON unmarshal: skip tool_result/progress/file-history/base64 lines.
		isTurn := bytes.Contains(line, []byte(`"type":"user"`)) || bytes.Contains(line, []byte(`"type":"assistant"`)) ||
			bytes.Contains(line, []byte(`"type": "user"`)) || bytes.Contains(line, []byte(`"type": "assistant"`))
		isMeta := bytes.Contains(line, []byte(`"customTitle"`)) || bytes.Contains(line, []byte(`"aiTitle"`)) || bytes.Contains(line, []byte(`"lastPrompt"`))
		if !isTurn && !isMeta {
			return
		}
		var rec struct {
			Type        string `json:"type"`
			IsMeta      bool   `json:"isMeta"`
			IsSidechain bool   `json:"isSidechain"`
			CWD         string `json:"cwd"`
			Timestamp   string `json:"timestamp"`
			AITitle     string `json:"aiTitle"`
			CustomTitle string `json:"customTitle"`
			LastPrompt  string `json:"lastPrompt"`
			Message     struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &rec) != nil {
			return
		}
		if rec.CWD != "" {
			cwd = rec.CWD
		}
		if rec.CustomTitle != "" {
			title = rec.CustomTitle
		} else if rec.AITitle != "" && title == "" {
			title = rec.AITitle
		}
		if rec.LastPrompt != "" {
			preview = rec.LastPrompt
		}
		if rec.IsMeta || rec.IsSidechain {
			return
		}
		if rec.Type == "user" || rec.Type == "assistant" {
			txt := extractClaudeText(rec.Message.Content)
			if txt == "" {
				return
			}
			if rec.Type == "user" && firstUser == "" {
				firstUser = txt
			}
			turns = append(turns, Turn{Role: rec.Type, At: rec.Timestamp, Text: store.Clip(txt, 1200)})
		}
	})
	if title == "" {
		title = firstUser
	}
	if preview == "" {
		preview = firstUser
	}
	return cwd, strings.Join(strings.Fields(title), " "), strings.Join(strings.Fields(preview), " "), turns
}

// runningClaudeTTYs maps active Claude Code session IDs (and short prefixes) to their live /dev/tty path (or "" if headless).
// It reads both ~/.claude/sessions/<pid>.json and running process args so every live session is found.
func runningClaudeTTYs() map[string]string {
	out := map[string]string{}
	pidTTY := map[int]string{}
	if b, err := osx.Quick(3*time.Second, "", "/bin/ps", "-ax", "-o", "pid=,tty=,args="); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 3 {
				continue
			}
			pid, err := strconv.Atoi(fields[0])
			if err != nil {
				continue
			}
			tty := ""
			if fields[1] != "??" && fields[1] != "?" && fields[1] != "-" {
				tty = fields[1]
				if !strings.HasPrefix(tty, "/dev/") {
					tty = "/dev/" + tty
				}
			}
			pidTTY[pid] = tty
			if !strings.Contains(strings.ToLower(line), "claude") {
				continue
			}
			for i, f := range fields[2:] {
				if (f == "--resume" || f == "-r") && i+3 < len(fields) && len(fields[i+3]) >= 8 {
					out[fields[i+3]] = tty
				} else if isUUID(f) {
					out[f] = tty
				}
			}
		}
	}
	sessDir := filepath.Join(homeDir(), ".claude", "sessions")
	if entries, err := os.ReadDir(sessDir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(sessDir, e.Name()))
			if err != nil {
				continue
			}
			var rec struct {
				PID       int    `json:"pid"`
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(raw, &rec) != nil || rec.PID <= 0 || rec.SessionID == "" {
				continue
			}
			if syscall.Kill(rec.PID, 0) != nil {
				continue
			}
			if tty, ok := pidTTY[rec.PID]; ok {
				out[rec.SessionID] = tty
			}
		}
	}
	return out
}

func findRunningClaudeTTY(threadID string) (tty string, running bool) {
	all := runningClaudeTTYs()
	if t, ok := all[threadID]; ok {
		return t, true
	}
	for tok, t := range all {
		if strings.HasPrefix(threadID, tok) || strings.HasPrefix(tok, threadID) {
			return t, true
		}
	}
	return "", false
}

var queryTTYForegroundPS = func(shortTTY string) (string, error) {
	b, err := osx.Quick(2*time.Second, "", "/bin/ps", "-t", shortTTY, "-o", "stat=,args=")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func cleanShortTTY(targetTTY string) string {
	short := strings.TrimPrefix(strings.TrimSpace(targetTTY), "/dev/")
	if short == "" || short == "??" || short == "?" || short == "-" || strings.HasPrefix(short, "-") {
		return ""
	}
	for _, r := range short {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return ""
		}
	}
	return short
}

func isInteractiveShellCmd(cmd string) bool {
	base := strings.ToLower(strings.TrimPrefix(filepath.Base(cmd), "-"))
	switch base {
	case "sh", "bash", "zsh", "fish", "csh", "tcsh", "ksh", "dash", "login":
		return true
	default:
		return false
	}
}

func isClaudeProcessArgs(args []string) bool {
	if len(args) == 0 {
		return false
	}
	base0 := strings.ToLower(strings.TrimPrefix(filepath.Base(args[0]), "-"))
	if base0 == "claude" {
		return true
	}
	if base0 == "node" || base0 == "bun" || base0 == "deno" {
		for _, a := range args[1:] {
			if a == "--" {
				break
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			low := strings.ToLower(a)
			b := filepath.Base(low)
			if b == "claude" || (b == "cli.js" && strings.Contains(low, "claude-code")) {
				return true
			}
			// Only inspect the executed script argument, not later data args.
			break
		}
	}
	return false
}

// psOutputHasClaudeForeground parses `ps -t <tty> -o stat=,args=` output and returns true
// only when claude is in the TTY's foreground process group (`+` in stat) and no bare shell
// is in the foreground process group.
func psOutputHasClaudeForeground(psOut string) bool {
	hasClaude := false
	for _, line := range strings.Split(psOut, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		stat := fields[0]
		if !strings.Contains(stat, "+") {
			continue
		}
		args := fields[1:]
		if isInteractiveShellCmd(args[0]) {
			return false
		}
		if isClaudeProcessArgs(args) {
			hasClaude = true
		}
	}
	return hasClaude
}

// isClaudeForegroundOnTTY re-verifies right before TTY text injection that claude is still
// the foreground process group on targetTTY, preventing shell command injection if claude exited.
func isClaudeForegroundOnTTY(targetTTY string) bool {
	short := cleanShortTTY(targetTTY)
	if short == "" {
		return false
	}
	out, err := queryTTYForegroundPS(short)
	if err != nil {
		return false
	}
	return psOutputHasClaudeForeground(out)
}

func sendToTmuxTTY(ctx context.Context, targetTTY, message string) (string, bool) {
	if !isClaudeForegroundOnTTY(targetTTY) {
		return "", false
	}
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		return "", false
	}
	b, err := osx.Quick(3*time.Second, "", tmuxBin, "list-panes", "-a", "-F", "#{pane_id} #{pane_tty}")
	if err != nil {
		return "", false
	}
	paneID := ""
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[1] == targetTTY {
			paneID = f[0]
			break
		}
	}
	if paneID == "" {
		return "", false
	}
	oneLine := strings.Join(strings.Fields(message), " ")
	if err := osx.Command(ctx, tmuxBin, "send-keys", "-t", paneID, "-l", "--", oneLine).Run(); err != nil {
		return "", false
	}
	time.Sleep(250 * time.Millisecond)
	if err := osx.Command(ctx, tmuxBin, "send-keys", "-t", paneID, "Enter").Run(); err != nil {
		return "", false
	}
	return "sent to tmux pane " + paneID + " (" + targetTTY + ")", true
}

func sendToITerm2TTY(ctx context.Context, targetTTY, message string) (string, bool) {
	if !isClaudeForegroundOnTTY(targetTTY) {
		return "", false
	}
	oneLine := strings.Join(strings.Fields(message), " ")
	script := `on run argv
	set targetTTY to item 1 of argv
	set msgText to item 2 of argv
	tell application "System Events"
		if not (exists process "iTerm2") then return "NO_ITERM2"
	end tell
	tell application "iTerm2"
		repeat with w in windows
			repeat with t in tabs of w
				repeat with s in sessions of t
					if (tty of s) is targetTTY then
						tell s to write text msgText newline NO
						delay 0.35
						tell s to write text "" newline YES
						return "SENT"
					end if
				end repeat
			end repeat
		end repeat
	end tell
	return "NOT_FOUND"
end run`
	cmd := osx.Command(ctx, "/usr/bin/osascript", "-e", script, targetTTY, oneLine)
	cmd.Stdin = nil
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "SENT" {
		return "", false
	}
	return "sent to iTerm2 session (" + targetTTY + ")", true
}

func sendToTerminalAppTTY(ctx context.Context, targetTTY, message string) (string, bool) {
	if !isClaudeForegroundOnTTY(targetTTY) {
		return "", false
	}
	oneLine := strings.Join(strings.Fields(message), " ")
	script := `on run argv
	set targetTTY to item 1 of argv
	set msgText to item 2 of argv
	tell application "System Events"
		if not (exists process "Terminal") then return "NO_TERMINAL"
	end tell
	tell application "Terminal"
		repeat with w in windows
			repeat with t in tabs of w
				if (tty of t) is targetTTY then
					do script msgText in t
					return "SENT"
				end if
			end repeat
		end repeat
	end tell
	return "NOT_FOUND"
end run`
	cmd := osx.Command(ctx, "/usr/bin/osascript", "-e", script, targetTTY, oneLine)
	cmd.Stdin = nil
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "SENT" {
		return "", false
	}
	return "sent to Terminal.app tab (" + targetTTY + ")", true
}

func searchClaude(terms []queryTerm, cutoff time.Time, exclude map[string]bool) []Candidate {
	home := homeDir()
	files := scanClaudeFiles(cutoff)
	running := runningClaudeTTYs()
	var filtered []claudeMeta
	for _, fm := range files {
		if !exclude[fm.id] {
			filtered = append(filtered, fm)
		}
	}
	var mu sync.Mutex
	out := make([]Candidate, 0, len(filtered))

	if len(terms) == 0 {
		// Parse only newest 25 files when listing recent threads without a query.
		limit := len(filtered)
		if limit > 25 {
			limit = 25
		}
		runWorkerPool(filtered[:limit], 4, func(fm claudeMeta) {
			la, lu, sn, tc, meta, ok := getCachedTailSummary(home, fm.path, "claude")
			if !ok || tc == 0 {
				return
			}
			title, preview := meta.title, meta.preview
			if title == "" {
				title = meta.firstUser
			}
			if preview == "" {
				preview = meta.firstUser
			}
			if isLandlineOwnTitle(title) {
				return
			}
			updStr := fm.mtime.UTC().Format(time.RFC3339)
			if la == "" {
				la, lu = updStr, fm.mtime.Unix()
			}
			status := "idle"
			if _, live := running[fm.id]; live {
				status = "running"
			}
			mu.Lock()
			out = append(out, Candidate{
				Harness:         "claude-code",
				ID:              fm.id,
				Title:           store.Clip(strings.Join(strings.Fields(title), " "), 140),
				Preview:         store.Clip(strings.Join(strings.Fields(preview), " "), 180),
				Workspace:       meta.cwd,
				Status:          status,
				UpdatedAt:       updStr,
				LastMessageAt:   la,
				LastTurnSnippet: sn,
				TurnCount:       tc,
				MatchSource:     "recent",
				updatedUnix:     fm.mtime.Unix(),
				lastMsgUnix:     lu,
			})
			mu.Unlock()
		})
		return out
	}

	runWorkerPool(filtered, 4, func(fm claudeMeta) {
		doc, ok := getOrUpdateDoc(home, fm.path, "claude")
		if !ok {
			return
		}
		title := doc.meta.title
		if title == "" {
			title = doc.meta.firstUser
		}
		preview := doc.meta.preview
		if preview == "" {
			preview = doc.meta.firstUser
		}
		if isLandlineOwnTitle(title) || (doc.user == "" && doc.asst == "" && title == "") {
			return
		}
		ev := evalTerms(fm.id+" "+title+" "+preview+" "+doc.meta.cwd, doc, terms)
		if len(ev.matchedTerms) == 0 {
			return
		}
		la, lu, sn, tc, meta, tok := getCachedTailSummary(home, fm.path, "claude")
		if tok && tc == 0 && doc.user == "" && doc.asst == "" {
			return
		}
		if meta.title != "" {
			title = meta.title
		}
		if meta.preview != "" {
			preview = meta.preview
		}
		if meta.cwd != "" {
			doc.meta.cwd = meta.cwd
		}
		updStr := fm.mtime.UTC().Format(time.RFC3339)
		if la == "" {
			la, lu = updStr, fm.mtime.Unix()
		}
		status := "idle"
		if _, live := running[fm.id]; live {
			status = "running"
		}
		mu.Lock()
		out = append(out, Candidate{
			Harness:         "claude-code",
			ID:              fm.id,
			Title:           store.Clip(strings.Join(strings.Fields(title), " "), 140),
			Preview:         store.Clip(strings.Join(strings.Fields(preview), " "), 180),
			Workspace:       doc.meta.cwd,
			Status:          status,
			UpdatedAt:       updStr,
			LastMessageAt:   la,
			LastTurnSnippet: sn,
			TurnCount:       tc,
			MatchSource:     ev.matchSource,
			MatchedTerms:    ev.matchedTerms,
			MatchHits:       ev.matchHits,
			MatchedIn:       ev.matchedIn,
			matchScore:      ev.matchScore,
			updatedUnix:     fm.mtime.Unix(),
			lastMsgUnix:     lu,
		})
		mu.Unlock()
	})
	return out
}

func findClaudeFile(id string) (string, error) {
	if id == "" || strings.ContainsAny(id, `/\..`) {
		return "", fmt.Errorf("invalid Claude session id %q", id)
	}
	root := filepath.Join(homeDir(), ".claude", "projects")
	dirs, err := os.ReadDir(root)
	if err != nil {
		return "", fmt.Errorf("Claude projects folder not found: %w", err)
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		p := filepath.Join(root, d.Name(), id+".jsonl")
		if exists(p) {
			return p, nil
		}
	}
	return "", fmt.Errorf("Claude Code session %q not found", id)
}

func readClaude(id string, maxTurns int) (*ThreadContext, error) {
	p, err := findClaudeFile(id)
	if err != nil {
		return nil, err
	}
	cwd, title, _, turns := inspectClaudeSession(p, 64<<10, 2<<20)
	lastAt, _, _ := summarizeTurns(turns)
	status := "idle"
	if _, live := findRunningClaudeTTY(id); live {
		status = "running"
	}
	return &ThreadContext{
		Harness:       "claude-code",
		ID:            id,
		Title:         store.Clip(title, 140),
		Workspace:     cwd,
		Status:        status,
		LastMessageAt: lastAt,
		TotalTurns:    len(turns),
		Turns:         tailTurns(turns, maxTurns),
	}, nil
}

func sendClaude(ctx context.Context, threadID, message string) (*SendResult, error) {
	// If the session is live in a terminal (tmux, iTerm2, or Terminal.app), inject immediately
	// without waiting for it to become idle.
	if tty, live := findRunningClaudeTTY(threadID); live && tty != "" {
		if resp, ok := sendToTmuxTTY(ctx, tty, message); ok {
			return &SendResult{
				OK:       true,
				Harness:  "claude-code",
				ThreadID: threadID,
				Channel:  "claude-tmux-tty",
				Status:   "delivered",
				Response: resp,
				SentAt:   store.Now(),
			}, nil
		}
		if resp, ok := sendToITerm2TTY(ctx, tty, message); ok {
			return &SendResult{
				OK:       true,
				Harness:  "claude-code",
				ThreadID: threadID,
				Channel:  "claude-iterm2-tty",
				Status:   "delivered",
				Response: resp,
				SentAt:   store.Now(),
			}, nil
		}
		if resp, ok := sendToTerminalAppTTY(ctx, tty, message); ok {
			return &SendResult{
				OK:       true,
				Harness:  "claude-code",
				ThreadID: threadID,
				Channel:  "claude-terminal-tty",
				Status:   "delivered",
				Response: resp,
				SentAt:   store.Now(),
			}, nil
		}
	}
	bin := claudecode.Path()
	if bin == "" {
		return nil, fmt.Errorf("Claude Code CLI not found on this Mac")
	}
	p, err := findClaudeFile(threadID)
	if err != nil {
		return nil, err
	}
	cwd, _, _, _ := inspectClaudeSession(p, 64<<10, 0)
	if cwd == "" || !exists(cwd) {
		cwd = homeDir()
	}
	cmd := osx.Command(ctx, bin, "-p", "--resume", threadID, "--output-format", "json", "--permission-mode", "bypassPermissions")
	cmd.Dir = cwd
	cmd.Stdin = strings.NewReader(message)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		tail := strings.TrimSpace(errb.String() + " " + out.String())
		return nil, fmt.Errorf("claude resume failed: %s", store.Clip(tail, 400))
	}
	var res struct {
		Result  string `json:"result"`
		IsError bool   `json:"is_error"`
	}
	parseClaudeJSON(out.Bytes(), &res)
	if res.IsError {
		return nil, fmt.Errorf("Claude Code returned an error: %s", store.Clip(res.Result, 400))
	}
	return &SendResult{
		OK:       true,
		Harness:  "claude-code",
		ThreadID: threadID,
		Channel:  "claude-cli-resume",
		Status:   "delivered",
		Response: store.Clip(strings.TrimSpace(res.Result), 500),
		SentAt:   store.Now(),
	}, nil
}

// ---- Antigravity (App & CLI) ----

var reUserReqTag = regexp.MustCompile(`(?s)<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>`)

func cleanAgyText(s string) string {
	if m := reUserReqTag.FindStringSubmatch(s); m != nil {
		s = m[1]
	}
	if i := strings.Index(s, "<ADDITIONAL_METADATA>"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func parseSQLiteTime(ts string) time.Time {
	ts = strings.TrimSpace(ts)
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
	} {
		if t, err := time.Parse(layout, ts); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func parseAgyTranscriptAll(path string, headBytes, tailBytes int64) []Turn {
	var turns []Turn
	_ = readHeadTailLines(path, headBytes, tailBytes, func(line []byte) {
		if !bytes.Contains(line, []byte(`"USER_INPUT"`)) && !bytes.Contains(line, []byte(`"PLANNER_RESPONSE"`)) {
			return
		}
		var rec struct {
			Type      string `json:"type"`
			CreatedAt string `json:"created_at"`
			Content   string `json:"content"`
			Response  string `json:"response"`
		}
		if json.Unmarshal(line, &rec) != nil {
			return
		}
		switch rec.Type {
		case "USER_INPUT":
			if txt := cleanAgyText(rec.Content); txt != "" {
				turns = append(turns, Turn{Role: "user", At: rec.CreatedAt, Text: store.Clip(txt, 1200)})
			}
		case "PLANNER_RESPONSE":
			txt := strings.TrimSpace(rec.Response)
			if txt == "" {
				txt = strings.TrimSpace(rec.Content)
			}
			if txt != "" {
				turns = append(turns, Turn{Role: "assistant", At: rec.CreatedAt, Text: store.Clip(txt, 1200)})
			}
		}
	})
	return turns
}

func searchAgyDir(harness, baseDir string, terms []queryTerm, cutoff time.Time, exclude map[string]bool) []Candidate {
	home := homeDir()
	dbPath := filepath.Join(baseDir, "conversation_summaries.db")
	db, err := osx.OpenRO(dbPath)
	if err != nil {
		return nil
	}
	rows, err := db.Query(`SELECT conversation_id, COALESCE(title,''), COALESCE(preview,''), COALESCE(workspace_uris,''), COALESCE(status,''), COALESCE(last_modified_time,''), COALESCE(last_user_input_time,''), COALESCE(source,'')
		FROM conversation_summaries WHERE COALESCE(killed,0)=0 AND COALESCE(parent_conversation_id,'')='' ORDER BY last_modified_time DESC LIMIT 150`)
	if err != nil {
		db.Close()
		return nil
	}
	type agyRow struct {
		id, title, preview, ws, status, mod, lastInput string
		t                                              time.Time
	}
	var items []agyRow
	for rows.Next() {
		var id, title, preview, ws, status, mod, lastInput, rowSource string
		if rows.Scan(&id, &title, &preview, &ws, &status, &mod, &lastInput, &rowSource) != nil {
			continue
		}
		if harness == "antigravity-app" && strings.Contains(strings.ToUpper(rowSource), "CLI") {
			continue
		}
		if exclude[id] || isLandlineOwnTitle(title) {
			continue
		}
		t := parseSQLiteTime(mod)
		if !t.IsZero() && t.Before(cutoff) {
			continue
		}
		items = append(items, agyRow{id: id, title: title, preview: preview, ws: ws, status: status, mod: mod, lastInput: lastInput, t: t})
	}
	rows.Close()
	db.Close()

	var mu sync.Mutex
	out := make([]Candidate, 0, len(items))

	if len(terms) == 0 {
		// Recent mode: load tail summaries only for the top 30 threads; for CLI merge we load up to 30 or fall back to DB times.
		limit := len(items)
		if harness != "antigravity-cli" && limit > 30 {
			limit = 30
		}
		runWorkerPool(items[:limit], 4, func(r agyRow) {
			tp := filepath.Join(baseDir, "brain", r.id, ".system_generated", "logs", "transcript.jsonl")
			lastAt, lastUnix, snippet, turnCount, _, _ := getCachedTailSummary(home, tp, "agy")
			title := r.title
			if title == "" {
				if doc, ok := getOrUpdateDoc(home, tp, "agy"); ok && doc.meta.firstUser != "" {
					title = doc.meta.firstUser
				}
			}
			if isLandlineOwnTitle(title) {
				return
			}
			updStr := r.t.Format(time.RFC3339)
			if lastAt == "" {
				if lt := parseSQLiteTime(r.lastInput); !lt.IsZero() {
					lastAt, lastUnix = lt.Format(time.RFC3339), lt.Unix()
				} else {
					lastAt, lastUnix = updStr, r.t.Unix()
				}
			}
			mu.Lock()
			out = append(out, Candidate{
				Harness:         harness,
				ID:              r.id,
				Title:           store.Clip(strings.Join(strings.Fields(title), " "), 140),
				Preview:         store.Clip(strings.Join(strings.Fields(r.preview), " "), 180),
				Workspace:       r.ws,
				Status:          strings.ToLower(strings.TrimPrefix(r.status, "CASCADE_RUN_STATUS_")),
				UpdatedAt:       updStr,
				LastMessageAt:   lastAt,
				LastTurnSnippet: snippet,
				TurnCount:       turnCount,
				MatchSource:     "recent",
				updatedUnix:     r.t.Unix(),
				lastMsgUnix:     lastUnix,
			})
			mu.Unlock()
		})
		return out
	}

	runWorkerPool(items, 4, func(r agyRow) {
		tp := filepath.Join(baseDir, "brain", r.id, ".system_generated", "logs", "transcript.jsonl")
		doc, ok := getOrUpdateDoc(home, tp, "agy")
		title := r.title
		if title == "" && ok && doc.meta.firstUser != "" {
			title = doc.meta.firstUser
		}
		if isLandlineOwnTitle(title) {
			return
		}
		ev := evalTerms(r.id+" "+title+" "+r.preview+" "+r.ws, doc, terms)
		if len(ev.matchedTerms) == 0 {
			return
		}
		lastAt, lastUnix, snippet, turnCount, _, _ := getCachedTailSummary(home, tp, "agy")
		updStr := r.t.Format(time.RFC3339)
		if lastAt == "" {
			if lt := parseSQLiteTime(r.lastInput); !lt.IsZero() {
				lastAt, lastUnix = lt.Format(time.RFC3339), lt.Unix()
			} else {
				lastAt, lastUnix = updStr, r.t.Unix()
			}
		}
		mu.Lock()
		out = append(out, Candidate{
			Harness:         harness,
			ID:              r.id,
			Title:           store.Clip(strings.Join(strings.Fields(title), " "), 140),
			Preview:         store.Clip(strings.Join(strings.Fields(r.preview), " "), 180),
			Workspace:       r.ws,
			Status:          strings.ToLower(strings.TrimPrefix(r.status, "CASCADE_RUN_STATUS_")),
			UpdatedAt:       updStr,
			LastMessageAt:   lastAt,
			LastTurnSnippet: snippet,
			TurnCount:       turnCount,
			MatchSource:     ev.matchSource,
			MatchedTerms:    ev.matchedTerms,
			MatchHits:       ev.matchHits,
			MatchedIn:       ev.matchedIn,
			matchScore:      ev.matchScore,
			updatedUnix:     r.t.Unix(),
			lastMsgUnix:     lastUnix,
		})
		mu.Unlock()
	})
	return out
}

func searchAgyCLI(terms []queryTerm, cutoff time.Time, exclude map[string]bool) []Candidate {
	home := homeDir()
	baseDir := filepath.Join(home, ".gemini", "antigravity-cli")
	byID := map[string]Candidate{}
	for _, c := range searchAgyDir("antigravity-cli", baseDir, nil, cutoff, exclude) {
		byID[c.ID] = c
	}
	// Enrich titles and discover any CLI conversations listed by `agy conversations list`.
	if bin := antigravity.Path(); bin != "" {
		if b, err := osx.Quick(10*time.Second, "", bin, "conversations", "list"); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				f := strings.Fields(line)
				if len(f) < 6 || !isUUID(f[0]) {
					continue
				}
				id := f[0]
				if exclude[id] {
					continue
				}
				// Format: <uuid> <size> <unit> <YYYY-MM-DD> <HH:MM> <status> <title...>
				mod := parseSQLiteTime(f[3] + " " + f[4])
				if !mod.IsZero() && mod.Before(cutoff) {
					continue
				}
				status := f[5]
				title := ""
				if len(f) > 6 {
					title = strings.Join(f[6:], " ")
				}
				c, ok := byID[id]
				if !ok {
					c = Candidate{Harness: "antigravity-cli", ID: id, UpdatedAt: mod.Format(time.RFC3339), updatedUnix: mod.Unix()}
				}
				if title != "" && title != "(untitled)" {
					c.Title = store.Clip(title, 140)
				}
				if status != "" {
					c.Status = status
				}
				if c.updatedUnix == 0 && !mod.IsZero() {
					c.UpdatedAt = mod.Format(time.RFC3339)
					c.updatedUnix = mod.Unix()
				}
				byID[id] = c
			}
		}
	}
	out := make([]Candidate, 0, len(byID))
	for _, c := range byID {
		if isLandlineOwnTitle(c.Title) {
			continue
		}
		tp := filepath.Join(baseDir, "brain", c.ID, ".system_generated", "logs", "transcript.jsonl")
		if len(terms) > 0 {
			doc, _ := getOrUpdateDoc(home, tp, "agy")
			if c.Title == "" && doc.meta.firstUser != "" {
				c.Title = doc.meta.firstUser
			}
			if isLandlineOwnTitle(c.Title) {
				continue
			}
			ev := evalTerms(c.ID+" "+c.Title+" "+c.Preview+" "+c.Workspace, doc, terms)
			if len(ev.matchedTerms) == 0 {
				continue
			}
			c.MatchedTerms = ev.matchedTerms
			c.MatchHits = ev.matchHits
			c.MatchedIn = ev.matchedIn
			c.matchScore = ev.matchScore
			c.MatchSource = ev.matchSource
		} else {
			c.MatchSource = "recent"
		}
		if c.LastTurnSnippet == "" && exists(tp) {
			if la, lu, sn, tc, _, ok := getCachedTailSummary(home, tp, "agy"); ok && la != "" {
				c.LastMessageAt = la
				c.lastMsgUnix = lu
				c.LastTurnSnippet = sn
				c.TurnCount = tc
			}
		}
		if c.LastMessageAt == "" {
			c.LastMessageAt = c.UpdatedAt
			c.lastMsgUnix = c.updatedUnix
		}
		out = append(out, c)
	}
	return out
}

func readAgy(harness, baseDir, id string, maxTurns int) (*ThreadContext, error) {
	if !isUUID(id) {
		return nil, fmt.Errorf("Antigravity conversation id must be a UUID")
	}
	tp := filepath.Join(baseDir, "brain", id, ".system_generated", "logs", "transcript.jsonl")
	title, ws, status, mod := "", "", "", ""
	if db, err := osx.OpenRO(filepath.Join(baseDir, "conversation_summaries.db")); err == nil {
		db.QueryRow(`SELECT COALESCE(title,''), COALESCE(workspace_uris,''), COALESCE(status,''), COALESCE(last_modified_time,'') FROM conversation_summaries WHERE conversation_id=?`, id).Scan(&title, &ws, &status, &mod)
		db.Close()
	}
	allTurns := parseAgyTranscriptAll(tp, 64<<10, 2<<20)
	if title == "" && len(allTurns) == 0 && !exists(tp) {
		return nil, fmt.Errorf("%s conversation %q not found", harness, id)
	}
	lastAt, _, _ := summarizeTurns(allTurns)
	if lastAt == "" && mod != "" {
		if t := parseSQLiteTime(mod); !t.IsZero() {
			lastAt = t.Format(time.RFC3339)
		}
	}
	return &ThreadContext{
		Harness:       harness,
		ID:            id,
		Title:         store.Clip(strings.Join(strings.Fields(title), " "), 140),
		Workspace:     ws,
		Status:        strings.ToLower(strings.TrimPrefix(status, "CASCADE_RUN_STATUS_")),
		LastMessageAt: lastAt,
		TotalTurns:    len(allTurns),
		Turns:         tailTurns(allTurns, maxTurns),
	}, nil
}

func sendAgyCLI(ctx context.Context, threadID, message string) (*SendResult, error) {
	bin := antigravity.Path()
	if bin == "" {
		return nil, fmt.Errorf("Antigravity CLI (`agy`) not found on this Mac")
	}
	if !isUUID(threadID) {
		return nil, fmt.Errorf("Antigravity conversation id must be a UUID")
	}
	cmd := osx.Command(ctx, bin, "--output-format", "json", "--dangerously-skip-permissions", "--disable-slash-commands", "--conversation", threadID, "-p="+message)
	cmd.Stdin = strings.NewReader("")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		tail := strings.TrimSpace(errb.String() + " " + out.String())
		return nil, fmt.Errorf("agy resume failed: %s", store.Clip(tail, 400))
	}
	var res struct {
		Status   string `json:"status"`
		Response string `json:"response"`
		Error    string `json:"error"`
	}
	json.Unmarshal(bytes.TrimSpace(out.Bytes()), &res)
	if res.Error != "" || (res.Status != "" && !strings.EqualFold(res.Status, "SUCCESS")) {
		return nil, fmt.Errorf("agy turn failed (%s): %s", res.Status, store.Clip(res.Error, 300))
	}
	return &SendResult{
		OK:       true,
		Harness:  "antigravity-cli",
		ThreadID: threadID,
		Channel:  "agy-cli-conversation",
		Status:   "delivered",
		Response: store.Clip(strings.TrimSpace(res.Response), 500),
		SentAt:   store.Now(),
	}, nil
}

func sendAgyApp(ctx context.Context, threadID, title, message string) (*SendResult, error) {
	body := strings.TrimSpace(message)
	if t := strings.TrimSpace(title); t != "" && !strings.HasPrefix(body, "[") && !strings.HasPrefix(body, t) {
		body = "[" + t + "]\n" + body
	}
	stdout, err := antigravity.SendAppMessageWithOptions(ctx, threadID, body, antigravity.SendOptions{
		Title:  title,
		AsUser: true,
		Reveal: true,
	})
	if err != nil {
		return nil, err
	}
	return &SendResult{
		OK:       true,
		Harness:  "antigravity-app",
		ThreadID: threadID,
		Channel:  "antigravity-sidecar-bridge",
		Status:   "delivered",
		Response: store.Clip(stdout, 500),
		SentAt:   store.Now(),
	}, nil
}

// ---- Unified Read & Send ----

func normalizeHarness(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "codex":
		return "codex"
	case "claude-code", "claude":
		return "claude-code"
	case "antigravity-app", "antigravity", "agy-app":
		return "antigravity-app"
	case "antigravity-cli":
		return "antigravity-cli"
	case "agy":
		if _, _, _, ok := antigravity.ResolveBridge(); ok {
			return "antigravity-app"
		}
		return "antigravity-cli"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// Read returns the last N user/assistant turns of one thread in the named harness.
func Read(harness, threadID string, turns int) (*ThreadContext, error) {
	if turns <= 0 {
		turns = 4
	}
	if turns > 12 {
		turns = 12
	}
	switch normalizeHarness(harness) {
	case "codex":
		return readCodex(threadID, turns)
	case "claude-code":
		return readClaude(threadID, turns)
	case "antigravity-app":
		return readAgy("antigravity-app", filepath.Join(homeDir(), ".gemini", "antigravity"), threadID, turns)
	case "antigravity-cli":
		return readAgy("antigravity-cli", filepath.Join(homeDir(), ".gemini", "antigravity-cli"), threadID, turns)
	default:
		return nil, fmt.Errorf("unknown harness %q (supported: codex, claude-code, antigravity-app, antigravity-cli)", harness)
	}
}

// Send delivers a handoff message to an existing thread in the named harness.
func Send(ctx context.Context, harness, threadID, title, message string) (*SendResult, error) {
	threadID = strings.TrimSpace(threadID)
	message = strings.TrimSpace(message)
	if threadID == "" || message == "" {
		return nil, fmt.Errorf("thread_id and message are required")
	}
	switch normalizeHarness(harness) {
	case "codex":
		return sendCodex(ctx, threadID, message)
	case "claude-code":
		return sendClaude(ctx, threadID, message)
	case "antigravity-cli":
		return sendAgyCLI(ctx, threadID, message)
	case "antigravity-app":
		return sendAgyApp(ctx, threadID, title, message)
	default:
		return nil, fmt.Errorf("unknown harness %q (supported: codex, claude-code, antigravity-app, antigravity-cli)", harness)
	}
}

// Create starts a brand-new visible thread in the named local harness and sends its initial message.
func Create(ctx context.Context, harness, title, workspace, message string) (*SendResult, error) {
	message = strings.TrimSpace(message)
	title = strings.TrimSpace(title)
	workspace = strings.TrimSpace(workspace)
	if message == "" {
		return nil, fmt.Errorf("message is required")
	}
	switch normalizeHarness(harness) {
	case "antigravity-app":
		return createAgyApp(ctx, title, workspace, message)
	case "antigravity-cli":
		return createAgyCLI(ctx, title, workspace, message)
	case "codex":
		return createCodex(ctx, title, workspace, message)
	case "claude-code":
		return createClaude(ctx, title, workspace, message)
	default:
		return nil, fmt.Errorf("unknown harness %q (supported: codex, claude-code, antigravity-app, antigravity-cli)", harness)
	}
}

func validWorkspaceDir(ws string) string {
	ws = strings.TrimSpace(ws)
	if ws != "" {
		if strings.HasPrefix(ws, "~/") {
			ws = filepath.Join(homeDir(), ws[2:])
		}
		if st, err := os.Stat(ws); err == nil && st.IsDir() {
			return ws
		}
	}
	if h := homeDir(); h != "" {
		if st, err := os.Stat(h); err == nil && st.IsDir() {
			return h
		}
	}
	return store.Home()
}

func createAgyApp(ctx context.Context, title, workspace, message string) (*SendResult, error) {
	if title == "" {
		title = "Landline task"
	}
	id, err := antigravity.CreateAppConversationWithWorkspace(ctx, title, workspace, message, false)
	if err != nil {
		return nil, err
	}
	return &SendResult{
		OK:       true,
		Harness:  "antigravity-app",
		ThreadID: id,
		Title:    title,
		Channel:  "antigravity-sidecar-bridge",
		Status:   "created",
		SentAt:   store.Now(),
	}, nil
}

func createAgyCLI(ctx context.Context, title, workspace, message string) (*SendResult, error) {
	bin := antigravity.Path()
	if bin == "" {
		return nil, fmt.Errorf("Antigravity CLI (`agy`) not found on this Mac")
	}
	cmd := osx.Command(ctx, bin, "--output-format", "json", "--dangerously-skip-permissions", "--disable-slash-commands", "-p="+message)
	cmd.Dir = validWorkspaceDir(workspace)
	cmd.Stdin = strings.NewReader("")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		tail := strings.TrimSpace(errb.String() + " " + out.String())
		return nil, fmt.Errorf("agy create failed: %s", store.Clip(tail, 400))
	}
	var res struct {
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
		Response       string `json:"response"`
		Error          string `json:"error"`
	}
	json.Unmarshal(bytes.TrimSpace(out.Bytes()), &res)
	if res.Error != "" || res.ConversationID == "" {
		return nil, fmt.Errorf("agy create returned no conversation id: %s", store.Clip(res.Error+" "+out.String(), 300))
	}
	return &SendResult{
		OK:       true,
		Harness:  "antigravity-cli",
		ThreadID: res.ConversationID,
		Title:    title,
		Channel:  "agy-cli-conversation",
		Status:   "created",
		Response: store.Clip(strings.TrimSpace(res.Response), 500),
		SentAt:   store.Now(),
	}, nil
}

func createCodex(ctx context.Context, title, workspace, message string) (*SendResult, error) {
	reqWS := strings.TrimSpace(workspace)
	if strings.HasPrefix(reqWS, "~/") {
		reqWS = filepath.Join(homeDir(), reqWS[2:])
	}
	if codex.AppRuntime() != "" {
		id, resp, err := codex.CreateThreadInApp(ctx, title, reqWS, message)
		if err != nil {
			if id != "" {
				return &SendResult{
					OK:       true,
					Harness:  "codex",
					ThreadID: id,
					Title:    title,
					Channel:  "codex-app-runtime",
					Status:   "created_in_progress",
					Response: store.Clip("thread created; initial turn still running or ended with: "+err.Error(), 500),
					SentAt:   store.Now(),
				}, nil
			}
			return nil, fmt.Errorf("codex app thread create failed: %w", err)
		}
		if id != "" {
			return &SendResult{
				OK:       true,
				Harness:  "codex",
				ThreadID: id,
				Title:    title,
				Channel:  "codex-app-runtime",
				Status:   "created",
				Response: store.Clip(strings.TrimSpace(resp), 500),
				SentAt:   store.Now(),
			}, nil
		}
		return nil, fmt.Errorf("codex app thread create returned no thread id")
	}
	cwd := validWorkspaceDir(reqWS)
	bin := osx.CodexPath()
	if bin == "" {
		return nil, fmt.Errorf("Codex CLI / ChatGPT app not found on this Mac")
	}
	cmd := osx.Command(ctx, bin, "exec", "--skip-git-repo-check", "--dangerously-bypass-approvals-and-sandbox", "--json", message)
	cmd.Dir = cwd
	cmd.Stdin = nil
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("codex create failed: %s", store.Clip(strings.TrimSpace(out.String()), 400))
	}
	id := ""
	sc := bufio.NewScanner(bytes.NewReader(out.Bytes()))
	sc.Buffer(make([]byte, 1<<16), 1<<22)
	for sc.Scan() {
		var m map[string]any
		if json.Unmarshal(sc.Bytes(), &m) == nil {
			if t, ok := m["thread_id"].(string); ok && t != "" {
				id = t
				break
			}
		}
	}
	if id == "" {
		return nil, fmt.Errorf("codex exec returned no thread id")
	}
	return &SendResult{
		OK:       true,
		Harness:  "codex",
		ThreadID: id,
		Title:    title,
		Channel:  "codex-exec",
		Status:   "created",
		SentAt:   store.Now(),
	}, nil
}

func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func parseClaudeJSON(raw []byte, dst any) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	if json.Unmarshal(trimmed, dst) == nil {
		return true
	}
	lines := bytes.Split(trimmed, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) < 2 || line[0] != '{' {
			continue
		}
		if json.Unmarshal(line, dst) == nil {
			return true
		}
	}
	return false
}

func createClaude(ctx context.Context, title, workspace, message string) (*SendResult, error) {
	bin := claudecode.Path()
	if bin == "" {
		return nil, fmt.Errorf("Claude Code CLI (`claude`) not found on this Mac")
	}
	sessionID := newUUIDv4()
	args := []string{"-p", "--session-id", sessionID, "--output-format", "json", "--permission-mode", "bypassPermissions"}
	if title != "" {
		args = append(args, "--name", title)
	}
	// Detach onto a 30-minute background context so multi-step Claude Code tasks run to completion
	// without hitting a short MCP timeout or spawning duplicate sessions.
	bgCtx, bgCancel := context.WithTimeout(context.Background(), 30*time.Minute)
	cmd := osx.Command(bgCtx, bin, args...)
	cmd.Dir = validWorkspaceDir(workspace)
	cmd.Stdin = strings.NewReader(message)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Start(); err != nil {
		bgCancel()
		return nil, fmt.Errorf("claude create failed to start: %v", err)
	}
	go func() {
		defer bgCancel()
		_ = cmd.Wait()
	}()
	return &SendResult{
		OK:       true,
		Harness:  "claude-code",
		ThreadID: sessionID,
		Title:    title,
		Channel:  "claude-cli",
		Status:   "created",
		Response: "Claude Code session created and running in background.",
		SentAt:   store.Now(),
	}, nil
}

func tailTurns(turns []Turn, maxTurns int) []Turn {
	if len(turns) <= maxTurns {
		return turns
	}
	return turns[len(turns)-maxTurns:]
}

var reUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func isUUID(s string) bool { return reUUID.MatchString(s) }
