package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/delty/landline/internal/store"
)

func TestNotifyDeepLinkResolutionAndHeaders(t *testing.T) {
	e := start(t)
	// Pin clock to daytime (14:00 local) so this immediate-delivery test never flakes during quiet hours.
	e.s.Now = func() time.Time {
		return time.Date(2026, 12, 25, 14, 0, 0, 0, time.Local)
	}

	var mu sync.Mutex
	var lastClick, lastActions, lastTitle string
	ntfySink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastClick = r.Header.Get("Click")
		lastActions = r.Header.Get("Actions")
		lastTitle = r.Header.Get("Title")
		mu.Unlock()
		w.WriteHeader(200)
	}))
	defer ntfySink.Close()

	// Configure ntfy sink (disable macOS osascript during test).
	code, _, _ := e.do("POST", "/v1/notify", e.s.Admin, map[string]any{
		"ntfy_url": ntfySink.URL + "/test-topic",
		"macos":    false,
	})
	if code != 200 {
		t.Fatalf("POST /v1/notify config failed: %d", code)
	}

	tok := e.agent("antigravity", "events:read")
	cases := []struct {
		name     string
		args     map[string]any
		wantLink string
	}{
		{
			name:     "antigravity thread deep link",
			args:     map[string]any{"title": "AGY alert", "message": "Need decision", "harness": "antigravity", "thread_id": "2d1eacc9-9e77-4ddc-82ef-6c896c868a0b"},
			wantLink: "landline://thread?harness=antigravity-app&thread_id=2d1eacc9-9e77-4ddc-82ef-6c896c868a0b",
		},
		{
			name:     "antigravity with case_id keeps thread_id",
			args:     map[string]any{"title": "AGY case", "message": "Need approval", "harness": "antigravity", "thread_id": "2d1eacc9-9e77-4ddc-82ef-6c896c868a0b", "case_id": "L-6"},
			wantLink: "landline://thread?case_id=L-6&harness=antigravity-app&thread_id=2d1eacc9-9e77-4ddc-82ef-6c896c868a0b",
		},
		{
			name:     "codex",
			args:     map[string]any{"title": "Codex alert", "message": "Need decision", "harness": "codex", "thread_id": "019d8000-1111-2222-3333-444455556666"},
			wantLink: "codex://threads/019d8000-1111-2222-3333-444455556666?hostId=local",
		},
		{
			name:     "claude-code",
			args:     map[string]any{"title": "Claude alert", "message": "Need decision", "harness": "claude-code", "thread_id": "4d22833e-7d6f-421f-9c53-c4e1da3969c1"},
			wantLink: "claude://code/continue?session=4d22833e-7d6f-421f-9c53-c4e1da3969c1",
		},
		{
			name:     "case_id fallback",
			args:     map[string]any{"title": "Case alert", "message": "Case waiting", "case_id": "L-6"},
			wantLink: "http://" + e.s.Addr + "/#lifeline/L-6",
		},
		{
			name:     "explicit click_url wins",
			args:     map[string]any{"title": "Explicit", "message": "Open explicit", "harness": "codex", "thread_id": "ignored", "click_url": "https://example.com/custom"},
			wantLink: "https://example.com/custom",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			lastClick, lastActions, lastTitle = "", "", ""
			mu.Unlock()
			code, resp, _ := e.do("POST", "/v1/tools/notify_user", tok, tc.args, "X-Landline-Inbox", "1")
			if code != 200 || resp["ok"] != true {
				t.Fatalf("notify_user failed: code=%d resp=%v", code, resp)
			}
			if resp["click_url"] != tc.wantLink {
				t.Fatalf("resp click_url=%v, want %s", resp["click_url"], tc.wantLink)
			}
			mu.Lock()
			gotClick, gotActions, gotTitle := lastClick, lastActions, lastTitle
			mu.Unlock()
			if gotClick != tc.wantLink {
				t.Fatalf("Click header=%q, want %q", gotClick, tc.wantLink)
			}
			wantActions := "view, Open thread, " + tc.wantLink
			if tc.args["harness"] == "antigravity" && tc.wantLink != "antigravity://open" {
				wantActions += "; view, Open Antigravity, antigravity://open"
			}
			if gotActions != wantActions {
				t.Fatalf("Actions header=%q, want %q", gotActions, wantActions)
			}
			if gotTitle == "" {
				t.Fatalf("expected non-empty Title header")
			}
		})
	}

	// Also verify POST /v1/notify admin alert endpoint with harness+thread_id.
	code, adminResp, _ := e.do("POST", "/v1/notify", e.s.Admin, map[string]any{
		"title":     "Admin alert",
		"message":   "Check thread",
		"harness":   "antigravity",
		"thread_id": "abc-123",
	})
	wantAdmin := "landline://thread?harness=antigravity-app&thread_id=abc-123"
	if code != 200 || adminResp["click_url"] != wantAdmin {
		t.Fatalf("admin POST /v1/notify failed: code=%d resp=%v", code, adminResp)
	}
}

func TestInQuietHoursBoundaries(t *testing.T) {
	loc := time.FixedZone("PST", -8*3600)
	tests := []struct {
		name      string
		now       time.Time
		start     string
		end       string
		wantQuiet bool
		wantEnd   time.Time
	}{
		{"before overnight start", time.Date(2026, 12, 25, 21, 59, 0, 0, loc), "22:00", "08:00", false, time.Time{}},
		{"at overnight start", time.Date(2026, 12, 25, 22, 0, 0, 0, loc), "22:00", "08:00", true, time.Date(2026, 12, 26, 8, 0, 0, 0, loc)},
		{"late evening", time.Date(2026, 12, 25, 23, 30, 0, 0, loc), "22:00", "08:00", true, time.Date(2026, 12, 26, 8, 0, 0, 0, loc)},
		{"midnight", time.Date(2026, 12, 26, 0, 0, 0, 0, loc), "22:00", "08:00", true, time.Date(2026, 12, 26, 8, 0, 0, 0, loc)},
		{"early morning", time.Date(2026, 12, 26, 6, 19, 0, 0, loc), "22:00", "08:00", true, time.Date(2026, 12, 26, 8, 0, 0, 0, loc)},
		{"one minute before wake", time.Date(2026, 12, 26, 7, 59, 0, 0, loc), "22:00", "08:00", true, time.Date(2026, 12, 26, 8, 0, 0, 0, loc)},
		{"at wake boundary", time.Date(2026, 12, 26, 8, 0, 0, 0, loc), "22:00", "08:00", false, time.Time{}},
		{"same day before", time.Date(2026, 12, 26, 0, 59, 0, 0, loc), "01:00", "07:00", false, time.Time{}},
		{"same day inside", time.Date(2026, 12, 26, 2, 15, 0, 0, loc), "01:00", "07:00", true, time.Date(2026, 12, 26, 7, 0, 0, 0, loc)},
		{"same day at end", time.Date(2026, 12, 26, 7, 0, 0, 0, loc), "01:00", "07:00", false, time.Time{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotQuiet, gotEnd := inQuietHours(tc.now, tc.start, tc.end)
			if gotQuiet != tc.wantQuiet {
				t.Fatalf("inQuietHours(%s, %s, %s) quiet=%v, want %v", tc.now, tc.start, tc.end, gotQuiet, tc.wantQuiet)
			}
			if tc.wantQuiet && !gotEnd.Equal(tc.wantEnd) {
				t.Fatalf("deliverAt=%s, want %s", gotEnd, tc.wantEnd)
			}
		})
	}
}

func TestNotifyQuietHoursQueuePersistenceAndFlush(t *testing.T) {
	e := start(t)
	loc := time.FixedZone("PST", -8*3600)
	curNow := time.Date(2026, 12, 25, 23, 30, 0, 0, loc)
	var nowMu sync.Mutex
	e.s.Now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	setNow := func(tm time.Time) {
		nowMu.Lock()
		curNow = tm
		nowMu.Unlock()
	}

	type gotAlert struct {
		title, body, priority, click, actions string
	}
	var mu sync.Mutex
	var received []gotAlert
	ntfySink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		received = append(received, gotAlert{
			title:    r.Header.Get("Title"),
			body:     string(b),
			priority: r.Header.Get("Priority"),
			click:    r.Header.Get("Click"),
			actions:  r.Header.Get("Actions"),
		})
		mu.Unlock()
		w.WriteHeader(200)
	}))
	defer ntfySink.Close()

	code, cfgResp, _ := e.do("POST", "/v1/notify", e.s.Admin, map[string]any{
		"ntfy_url": ntfySink.URL + "/test-topic",
		"macos":    false,
	})
	if code != 200 || cfgResp["quiet_hours_enabled"] != true || cfgResp["in_quiet_hours"] != true {
		t.Fatalf("POST /v1/notify failed or quiet hours inactive: code=%d resp=%v", code, cfgResp)
	}

	tok := e.agent("codex", "events:read")
	wantDeliverAt := time.Date(2026, 12, 26, 8, 0, 0, 0, loc).Format(time.RFC3339)

	// 1. Default-priority alert at 23:30 queues durably instead of sending.
	code, resp1, _ := e.do("POST", "/v1/tools/notify_user", tok, map[string]any{
		"title":     "Draft ready",
		"message":   "Billing inquiry draft is ready to review in the thread.",
		"harness":   "codex",
		"thread_id": "019d8000-1111-2222-3333-444455556666",
	}, "X-Landline-Inbox", "1")
	if code != 200 || resp1["ok"] != true || resp1["queued"] != true || resp1["reason"] != "quiet_hours" {
		t.Fatalf("expected queued response at 23:30, got code=%d resp=%v", code, resp1)
	}
	if resp1["deliver_at"] != wantDeliverAt {
		t.Fatalf("deliver_at=%v, want %s", resp1["deliver_at"], wantDeliverAt)
	}
	if resp1["click_url"] != "codex://threads/019d8000-1111-2222-3333-444455556666?hostId=local" {
		t.Fatalf("unexpected click_url: %v", resp1["click_url"])
	}

	// 2. Identical retry during quiet hours deduplicates cleanly.
	code, respDup, _ := e.do("POST", "/v1/tools/notify_user", tok, map[string]any{
		"title":     "Draft ready",
		"message":   "Billing inquiry draft is ready to review in the thread.",
		"harness":   "codex",
		"thread_id": "019d8000-1111-2222-3333-444455556666",
	}, "X-Landline-Inbox", "1")
	if code != 200 || respDup["deduplicated"] != true || respDup["alert_id"] != resp1["alert_id"] {
		t.Fatalf("expected deduplicated alert_id=%v, got code=%d resp=%v", resp1["alert_id"], code, respDup)
	}

	// 3. Second distinct alert at 06:19 queues for the same morning 08:00.
	setNow(time.Date(2026, 12, 26, 6, 19, 0, 0, loc))
	code, resp2, _ := e.do("POST", "/v1/tools/notify_user", tok, map[string]any{
		"title":     "Reply waiting",
		"message":   "A family text arrived and needs a morning reply.",
		"priority":  "high",
		"harness":   "codex",
		"thread_id": "019d8000-2222-3333-4444-555566667777",
	}, "X-Landline-Inbox", "1")
	if code != 200 || resp2["queued"] != true || resp2["deliver_at"] != wantDeliverAt {
		t.Fatalf("expected 06:19 alert queued for %s, got code=%d resp=%v", wantDeliverAt, code, resp2)
	}

	mu.Lock()
	gotBeforeUrgent := len(received)
	mu.Unlock()
	if gotBeforeUrgent != 0 {
		t.Fatalf("expected 0 ntfy deliveries during quiet hours, got %d", gotBeforeUrgent)
	}

	// 4. priority=urgent and priority=max break through quiet hours immediately.
	code, urgResp, _ := e.do("POST", "/v1/tools/notify_user", tok, map[string]any{
		"title":    "Security alert",
		"message":  "Unrecognized sign-in detected on bank account.",
		"priority": "urgent",
	}, "X-Landline-Inbox", "1")
	if code != 200 || urgResp["queued"] == true {
		t.Fatalf("urgent alert must break through quiet hours, got code=%d resp=%v", code, urgResp)
	}
	code, maxResp, _ := e.do("POST", "/v1/tools/notify_user", tok, map[string]any{
		"title":    "Critical alert",
		"message":  "Immediate action required.",
		"priority": "max",
	}, "X-Landline-Inbox", "1")
	if code != 200 || maxResp["queued"] == true {
		t.Fatalf("max alert must break through quiet hours, got code=%d resp=%v", code, maxResp)
	}

	// 5. POST /v1/notify/test bypasses quiet hours so user test button works at night.
	code, testResp, _ := e.do("POST", "/v1/notify/test", e.s.Admin, map[string]any{})
	if code != 200 || testResp["queued"] == true {
		t.Fatalf("POST /v1/notify/test must bypass quiet hours, got code=%d resp=%v", code, testResp)
	}

	mu.Lock()
	gotAfterBypass := len(received)
	mu.Unlock()
	if gotAfterBypass != 3 {
		t.Fatalf("expected 3 immediate deliveries (urgent, max, test), got %d", gotAfterBypass)
	}

	// 6. Flush at 07:59 must NOT deliver queued alerts yet.
	setNow(time.Date(2026, 12, 26, 7, 59, 0, 0, loc))
	if sent, failed := e.s.FlushQueuedAlerts(curNow); sent != 0 || failed != 0 {
		t.Fatalf("expected 0 flushed at 07:59, got sent=%d failed=%d", sent, failed)
	}

	// 7. Persistence across store reopen (simulated daemon restart).
	if err := e.s.S.DB.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	reopened, err := store.Open()
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	e.s.S = reopened
	t.Cleanup(func() { _ = reopened.DB.Close() })

	if cnt := e.s.S.CountQueuedAlerts(); cnt != 2 {
		t.Fatalf("expected 2 queued alerts persisted after reopen, got %d", cnt)
	}

	// 8. At 08:00 local, flush delivers both queued alerts preserving headers and deep links.
	setNow(time.Date(2026, 12, 26, 8, 0, 0, 0, loc))
	sent, failed := e.s.FlushQueuedAlerts(curNow)
	if sent != 2 || failed != 0 {
		t.Fatalf("expected 2 sent / 0 failed at 08:00, got sent=%d failed=%d", sent, failed)
	}
	if cnt := e.s.S.CountQueuedAlerts(); cnt != 0 {
		t.Fatalf("expected 0 queued alerts after flush, got %d", cnt)
	}

	// 9. Second flush at 08:01 is strictly idempotent (zero double-sends).
	setNow(time.Date(2026, 12, 26, 8, 1, 0, 0, loc))
	if sent2, failed2 := e.s.FlushQueuedAlerts(curNow); sent2 != 0 || failed2 != 0 {
		t.Fatalf("expected idempotent 0/0 on second flush, got sent=%d failed=%d", sent2, failed2)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 5 {
		t.Fatalf("expected 5 total ntfy calls (3 immediate + 2 flushed), got %d", len(received))
	}
	flushed1, flushed2 := received[3], received[4]
	if flushed1.title != "Draft ready" || flushed1.click != "codex://threads/019d8000-1111-2222-3333-444455556666?hostId=local" {
		t.Fatalf("flushed alert 1 mismatch: %+v", flushed1)
	}
	if flushed2.title != "Reply waiting" || flushed2.priority != "high" || flushed2.click != "codex://threads/019d8000-2222-3333-4444-555566667777?hostId=local" {
		t.Fatalf("flushed alert 2 mismatch: %+v", flushed2)
	}
}

func TestNotifyQuietHoursRetryBackoffCancelAndConfig(t *testing.T) {
	e := start(t)
	loc := time.FixedZone("PST", -8*3600)
	curNow := time.Date(2026, 12, 26, 6, 30, 0, 0, loc)
	e.s.Now = func() time.Time { return curNow }

	var status atomic.Int32
	status.Store(500)
	var hits atomic.Int32
	ntfySink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(int(status.Load()))
	}))
	defer ntfySink.Close()

	// Validate invalid quiet-hours inputs are rejected.
	code, _, _ := e.do("POST", "/v1/notify", e.s.Admin, map[string]any{"quiet_start": "25:00"})
	if code != 400 {
		t.Fatalf("expected 400 for invalid quiet_start, got %d", code)
	}
	code, _, _ = e.do("POST", "/v1/notify", e.s.Admin, map[string]any{"quiet_start": "08:00", "quiet_end": "08:00"})
	if code != 400 {
		t.Fatalf("expected 400 for equal quiet_start and quiet_end, got %d", code)
	}

	code, _, _ = e.do("POST", "/v1/notify", e.s.Admin, map[string]any{
		"ntfy_url":            ntfySink.URL + "/retry-topic",
		"macos":               false,
		"quiet_hours_enabled": true,
		"quiet_start":         "22:00",
		"quiet_end":           "08:00",
	})
	if code != 200 {
		t.Fatalf("config update failed: %d", code)
	}

	tok := e.agent("codex", "events:read")
	code, r1, _ := e.do("POST", "/v1/tools/notify_user", tok, map[string]any{
		"title":   "Retry me",
		"message": "Should retry after transient 500.",
	}, "X-Landline-Inbox", "1")
	if code != 200 || r1["queued"] != true {
		t.Fatalf("expected queued alert, got %d %v", code, r1)
	}
	code, r2, _ := e.do("POST", "/v1/tools/notify_user", tok, map[string]any{
		"title":   "Cancel me",
		"message": "Will be cancelled before wake.",
	}, "X-Landline-Inbox", "1")
	if code != 200 || r2["queued"] != true {
		t.Fatalf("expected second queued alert, got %d %v", code, r2)
	}

	// Inspect queue and cancel the second alert.
	code, qResp, _ := e.do("GET", "/v1/notify/queue?state=queued", e.s.Admin, nil)
	if code != 200 || qResp["queued_count"].(float64) != 2 {
		t.Fatalf("GET /v1/notify/queue unexpected: %d %v", code, qResp)
	}
	code, delResp, _ := e.do("DELETE", "/v1/notify/queue?id="+r2["alert_id"].(string), e.s.Admin, nil)
	if code != 200 || delResp["ok"] != true || delResp["queued_count"].(float64) != 1 {
		t.Fatalf("DELETE /v1/notify/queue unexpected: %d %v", code, delResp)
	}

	// At 08:00 ntfy returns 500 -> alert stays queued with backoff.
	curNow = time.Date(2026, 12, 26, 8, 0, 0, 0, loc)
	if sent, failed := e.s.FlushQueuedAlerts(curNow); sent != 0 || failed != 1 {
		t.Fatalf("expected 0 sent / 1 failed on 500, got %d/%d", sent, failed)
	}
	if e.s.S.CountQueuedAlerts() != 1 {
		t.Fatalf("expected failed alert to remain queued for retry")
	}

	// 10s later backoff suppresses duplicate hammer.
	curNow = time.Date(2026, 12, 26, 8, 0, 10, 0, loc)
	if sent, failed := e.s.FlushQueuedAlerts(curNow); sent != 0 || failed != 0 {
		t.Fatalf("expected backoff skip, got %d/%d", sent, failed)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 total ntfy hit during backoff, got %d", hits.Load())
	}

	// After backoff (08:02), ntfy recovers -> delivers once and clears queue.
	status.Store(200)
	curNow = time.Date(2026, 12, 26, 8, 2, 0, 0, loc)
	code, flushResp, _ := e.do("POST", "/v1/notify/flush", e.s.Admin, map[string]any{})
	if code != 200 || flushResp["sent"].(float64) != 1 || flushResp["queued_count"].(float64) != 0 {
		t.Fatalf("POST /v1/notify/flush unexpected: %d %v", code, flushResp)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 total ntfy hits (1 failed + 1 retry), got %d", hits.Load())
	}
}
