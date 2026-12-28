package api

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/push"
	"github.com/delty/landline/internal/store"
)

const (
	defaultQuietStart   = "22:00"
	defaultQuietEnd     = "08:00"
	notifyFlushInterval = 30 * time.Second
	notifyMaxAttempts   = 10
)

type notifyConfig struct {
	NtfyURL           string `json:"ntfy_url"`
	MacOS             bool   `json:"macos"`
	QuietHoursEnabled *bool  `json:"quiet_hours_enabled,omitempty"`
	QuietStart        string `json:"quiet_start,omitempty"`
	QuietEnd          string `json:"quiet_end,omitempty"`
}

func boolPtr(v bool) *bool { return &v }

// quietHours returns the normalized quiet-hours configuration (defaults: enabled, 22:00-08:00 local).
func (c notifyConfig) quietHours() (enabled bool, start, end string) {
	enabled = true
	if c.QuietHoursEnabled != nil {
		enabled = *c.QuietHoursEnabled
	}
	sh, sm, ok1 := parseClockHHMM(c.QuietStart)
	eh, em, ok2 := parseClockHHMM(c.QuietEnd)
	if !ok1 || !ok2 || (sh == eh && sm == em) {
		return enabled, defaultQuietStart, defaultQuietEnd
	}
	return enabled, fmt.Sprintf("%02d:%02d", sh, sm), fmt.Sprintf("%02d:%02d", eh, em)
}

func parseClockHHMM(raw string) (hour, min int, ok bool) {
	raw = strings.TrimSpace(raw)
	parts := strings.Split(raw, ":")
	if len(parts) != 2 || len(parts[0]) < 1 || len(parts[0]) > 2 || len(parts[1]) != 2 {
		return 0, 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, false
	}
	return h, m, true
}

// inQuietHours reports whether now (in its location, defaulting to time.Local) falls inside
// [start, end) and, when true, returns the exact local wall-clock time when quiet hours end.
// Supports both overnight windows (e.g. 22:00-08:00) and same-day windows (e.g. 01:00-07:00).
func inQuietHours(now time.Time, start, end string) (bool, time.Time) {
	sh, sm, ok1 := parseClockHHMM(start)
	eh, em, ok2 := parseClockHHMM(end)
	if !ok1 || !ok2 {
		sh, sm, eh, em = 22, 0, 8, 0
	}
	startMin := sh*60 + sm
	endMin := eh*60 + em
	if startMin == endMin {
		return false, time.Time{}
	}
	loc := now.Location()
	if loc == nil {
		loc = time.Local
	}
	local := now.In(loc)
	curMin := local.Hour()*60 + local.Minute()
	if startMin > endMin {
		// Overnight wrap (for example 22:00 -> 08:00 next day).
		if curMin >= startMin {
			return true, time.Date(local.Year(), local.Month(), local.Day()+1, eh, em, 0, 0, loc)
		}
		if curMin < endMin {
			return true, time.Date(local.Year(), local.Month(), local.Day(), eh, em, 0, 0, loc)
		}
		return false, time.Time{}
	}
	// Same-day range (for example 01:00 -> 07:00).
	if curMin >= startMin && curMin < endMin {
		return true, time.Date(local.Year(), local.Month(), local.Day(), eh, em, 0, 0, loc)
	}
	return false, time.Time{}
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// notifyRequest holds parameters for a user alert sent via notify_user or /v1/notify.
type notifyRequest struct {
	AgentID          string
	Title            string
	Message          string
	Priority         string
	ClickURL         string
	Harness          string
	ThreadID         string
	CaseID           string
	BypassQuietHours bool
}

func (s *Server) loadNotifyConfig() notifyConfig {
	cfg := notifyConfig{
		MacOS:             true,
		QuietHoursEnabled: boolPtr(true),
		QuietStart:        defaultQuietStart,
		QuietEnd:          defaultQuietEnd,
	}
	if !s.S.GetJSON("notify.config", &cfg) {
		cfg.MacOS = true
	}
	enabled, start, end := cfg.quietHours()
	cfg.QuietHoursEnabled = boolPtr(enabled)
	cfg.QuietStart = start
	cfg.QuietEnd = end
	return cfg
}

func (s *Server) hasIOSPushDevice() bool {
	for _, d := range s.loadVoiceDevices() {
		if strings.TrimSpace(d.PushToken) != "" {
			return true
		}
	}
	return false
}

func (s *Server) notifyStatus(cfg notifyConfig, now time.Time) map[string]any {
	enabled, start, end := cfg.quietHours()
	quiet, nextDeliver := false, time.Time{}
	if enabled {
		quiet, nextDeliver = inQuietHours(now, start, end)
	}
	out := map[string]any{
		"ntfy_url":            cfg.NtfyURL,
		"macos":               cfg.MacOS,
		"ios_push_ready":      s.hasIOSPushDevice(),
		"quiet_hours_enabled": enabled,
		"quiet_start":         start,
		"quiet_end":           end,
		"in_quiet_hours":      quiet,
		"queued_count":        s.S.CountQueuedAlerts(),
	}
	if quiet && !nextDeliver.IsZero() {
		out["next_delivery"] = nextDeliver.Format(time.RFC3339)
	}
	return out
}

func validNtfyURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.Trim(u.Path, "/") == "" {
		return fmt.Errorf("ntfy URL must include scheme, host, and topic (for example https://ntfy.sh/my-topic)")
	}
	return nil
}

func normalizeNotifyHarness(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "codex":
		return "codex"
	case "claude-code", "claude", "claude-desktop":
		return "claude-code"
	case "antigravity", "antigravity-app", "agy", "agy-app":
		return "antigravity-app"
	case "antigravity-cli":
		return "antigravity-cli"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func isAntigravityHarness(harness string) bool {
	h := normalizeNotifyHarness(harness)
	return h == "antigravity-app" || h == "antigravity-cli"
}

func landlineThreadDeepLink(harness, threadID, caseID string) string {
	q := url.Values{}
	if harness != "" {
		q.Set("harness", harness)
	}
	q.Set("thread_id", threadID)
	if caseID != "" {
		q.Set("case_id", caseID)
	}
	return "landline://thread?" + q.Encode()
}

// ResolveNotifyDeepLink resolves the harness-specific thread deep link for an alert.
// Every harness links directly to its own respective thread:
//   - codex -> codex://threads/<thread_id>?hostId=local
//   - claude-code -> claude://code/continue?session=<thread_id>
//   - antigravity / other harnesses -> landline://thread?harness=<harness>&thread_id=<thread_id>
//
// An explicit valid clickURL always takes precedence.
func ResolveNotifyDeepLink(harness, threadID, caseID, explicitClickURL, baseURL string) string {
	explicitClickURL = strings.TrimSpace(explicitClickURL)
	if explicitClickURL != "" {
		if u, err := url.Parse(explicitClickURL); err == nil && u.Scheme != "" {
			return explicitClickURL
		}
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "http://127.0.0.1:47600"
	}
	threadID = strings.TrimSpace(threadID)
	caseID = strings.TrimSpace(caseID)
	harness = normalizeNotifyHarness(harness)
	if threadID != "" {
		switch harness {
		case "codex":
			return "codex://threads/" + url.PathEscape(threadID) + "?hostId=local"
		case "claude-code":
			return "claude://code/continue?session=" + url.QueryEscape(threadID)
		case "antigravity-app", "antigravity-cli":
			return landlineThreadDeepLink(harness, threadID, caseID)
		default:
			if harness != "" {
				return landlineThreadDeepLink(harness, threadID, caseID)
			}
			if caseID != "" {
				return base + "/#lifeline/" + url.PathEscape(caseID)
			}
			return landlineThreadDeepLink("", threadID, "")
		}
	}
	if caseID != "" {
		return base + "/#lifeline/" + url.PathEscape(caseID)
	}
	if isAntigravityHarness(harness) {
		return "antigravity://open"
	}
	return ""
}

// openThreadRedirect handles GET /open/thread?harness=...&thread_id=...&case_id=...
// Redirects native-URI harnesses (codex, claude-code) directly and renders a clean minimal launcher page
// for harnesses opened via the Landline app (such as Antigravity).
func (s *Server) openThreadRedirect(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	harness := normalizeNotifyHarness(q.Get("harness"))
	threadID := strings.TrimSpace(q.Get("thread_id"))
	caseID := strings.TrimSpace(q.Get("case_id"))
	switch harness {
	case "codex":
		if threadID != "" {
			http.Redirect(w, r, "codex://threads/"+url.PathEscape(threadID)+"?hostId=local", http.StatusFound)
			return
		}
	case "claude-code":
		if threadID != "" {
			http.Redirect(w, r, "claude://code/continue?session="+url.QueryEscape(threadID), http.StatusFound)
			return
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	var btns strings.Builder
	if threadID != "" {
		ll := landlineThreadDeepLink(harness, threadID, caseID)
		btns.WriteString(fmt.Sprintf(`<a class="btn" href="%s">Open in Landline</a> `, html.EscapeString(ll)))
	}
	if isAntigravityHarness(harness) {
		cls := "btn sec"
		if threadID == "" {
			cls = "btn"
		}
		btns.WriteString(fmt.Sprintf(`<a class="%s" href="antigravity://open">Open Antigravity</a> `, cls))
	}
	caseLink := "/#lifeline"
	if caseID != "" {
		caseLink = "/#lifeline/" + url.PathEscape(caseID)
	}
	fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Landline Thread</title><style>body{font-family:-apple-system,system-ui,sans-serif;max-width:520px;margin:48px auto;padding:0 20px;color:#1d1c1a;background:#f8f6f2}code{background:#ebe7df;padding:2px 6px;border-radius:4px;word-break:break-all}.btn{display:inline-block;margin-top:16px;padding:10px 16px;border-radius:6px;background:#1d1c1a;color:#fff;text-decoration:none;font-size:14px}.btn.sec{background:transparent;color:#1d1c1a;border:1px solid #c9c3b8}</style></head><body><h2>%s</h2><p>Thread: <code>%s</code></p><div>%s<a class="btn sec" href="%s">Open Lifeline</a></div></body></html>`,
		html.EscapeString(firstNonEmpty(harness, "Thread")), html.EscapeString(firstNonEmpty(threadID, "(none)")), btns.String(), html.EscapeString(caseLink))
}

func (s *Server) notifyBaseURL() string {
	if ing := strings.TrimSpace(s.S.Get("ingress.url")); ing != "" {
		return strings.TrimRight(ing, "/")
	}
	addr := strings.TrimSpace(s.Addr)
	if addr == "" {
		addr = "127.0.0.1:47600"
	}
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return strings.TrimRight(addr, "/")
	}
	return "http://" + addr
}

func normalizeNotifyPriority(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "default", "normal":
		return "default"
	case "low", "high", "urgent", "max":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "default"
	}
}

func breaksThroughQuietHours(priority string) bool {
	return priority == "urgent" || priority == "max"
}

func (s *Server) pushClient() *push.Client {
	var directCfg *push.DirectConfig
	var stored struct {
		KeyID    string `json:"key_id"`
		TeamID   string `json:"team_id"`
		BundleID string `json:"bundle_id"`
	}
	s.S.GetJSON("push.apns", &stored)
	if stored.KeyID != "" && stored.TeamID != "" {
		if p8, err := osx.GetSecret("apns:key_p8"); err == nil && strings.TrimSpace(p8) != "" {
			directCfg = &push.DirectConfig{
				KeyP8:    p8,
				KeyID:    stored.KeyID,
				TeamID:   stored.TeamID,
				BundleID: stored.BundleID,
			}
		}
	}
	return push.NewClient(directCfg)
}

func extractGateIDFromDeepLink(link string) string {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || !strings.EqualFold(u.Scheme, "landline") || !strings.EqualFold(u.Host, "gate") {
		return ""
	}
	return strings.TrimSpace(u.Query().Get("id"))
}

// deliverAlertNow sends a pre-normalized alert immediately over configured channels.
// When a paired iPhone receives the alert via Apple APNs (ios_push), ntfy is skipped
// automatically so the user does not receive duplicate phone notifications; ntfy remains
// active as an automatic fallback when no iOS push device is registered or APNs fails.
func (s *Server) deliverAlertNow(title, message, priority, harness, threadID, caseID, clickURL string, cfg notifyConfig) (channels []string, errs []string) {
	channels = []string{}
	errs = []string{}
	threadID = strings.TrimSpace(threadID)
	caseID = strings.TrimSpace(caseID)

	if cfg.MacOS {
		// Pass title and message as argv to AppleScript so quotes/backslashes never inject code.
		script := `on run argv
display notification (item 2 of argv) with title (item 1 of argv)
end run`
		if _, err := osx.Quick(5*time.Second, "", "/usr/bin/osascript", "-e", script, title, message); err != nil {
			errs = append(errs, "macos: "+err.Error())
		} else {
			channels = append(channels, "macos")
		}
	}

	iosPushDelivered := false
	if !testInstance() || strings.TrimSpace(os.Getenv("LANDLINE_PUSH_RELAY_URL")) != "" {
		devices := s.loadVoiceDevices()
		var pushTargets []pairedVoiceDevice
		for _, d := range devices {
			if strings.TrimSpace(d.PushToken) != "" {
				pushTargets = append(pushTargets, d)
			}
		}
		if len(pushTargets) > 0 {
			pc := s.pushClient()
			deepLink := ""
			if strings.HasPrefix(strings.ToLower(clickURL), "landline://") {
				deepLink = clickURL
			} else if threadID != "" {
				deepLink = landlineThreadDeepLink(normalizeNotifyHarness(harness), threadID, caseID)
			}
			gateID := extractGateIDFromDeepLink(deepLink)
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			for _, dev := range pushTargets {
				_, err := pc.Send(ctx, push.Message{
					Token:       dev.PushToken,
					Environment: dev.PushEnv,
					Title:       title,
					Body:        message,
					Priority:    priority,
					DeepLink:    deepLink,
					GateID:      gateID,
					ThreadID:    threadID,
				})
				if err != nil {
					if errors.Is(err, push.ErrInvalidToken) {
						s.clearVoiceDevicePushToken(dev.AgentID)
					}
					errs = append(errs, "ios_push("+dev.AgentID+"): "+err.Error())
				} else {
					iosPushDelivered = true
				}
			}
			if iosPushDelivered {
				channels = append(channels, "ios_push")
			}
		}
	}

	if cfg.NtfyURL != "" && !iosPushDelivered {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.NtfyURL, strings.NewReader(message))
		if err != nil {
			errs = append(errs, "ntfy: "+err.Error())
		} else {
			req.Header.Set("Title", title)
			if priority != "default" {
				req.Header.Set("Priority", priority)
			}
			if clickURL != "" {
				req.Header.Set("Click", clickURL)
				actions := "view, Open thread, " + clickURL
				if isAntigravityHarness(harness) && clickURL != "antigravity://open" {
					actions += "; view, Open Antigravity, antigravity://open"
				}
				req.Header.Set("Actions", actions)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errs = append(errs, "ntfy: "+err.Error())
			} else {
				io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				if resp.StatusCode >= 300 {
					errs = append(errs, fmt.Sprintf("ntfy: HTTP %d", resp.StatusCode))
				} else {
					channels = append(channels, "ntfy")
				}
			}
		}
	}
	return channels, errs
}

// notifyUser sends a native macOS Notification Center alert and, when configured, an ntfy push notification.
func (s *Server) notifyUser(agentID, title, message, priority, clickURL string) (map[string]any, error) {
	return s.notifyUserReq(notifyRequest{
		AgentID:  agentID,
		Title:    title,
		Message:  message,
		Priority: priority,
		ClickURL: clickURL,
	})
}

func (s *Server) notifyUserReq(nr notifyRequest) (map[string]any, error) {
	title := strings.Join(strings.Fields(nr.Title), " ")
	message := strings.Join(strings.Fields(nr.Message), " ")
	if title == "" || message == "" {
		return nil, &apiErr{400, "invalid_request", "title and message are required", "", false}
	}
	if len(title) > 120 {
		title = store.Clip(title, 120)
	}
	if len(message) > 500 {
		message = store.Clip(message, 500)
	}
	priority := normalizeNotifyPriority(nr.Priority)
	clickURL := ResolveNotifyDeepLink(nr.Harness, nr.ThreadID, nr.CaseID, nr.ClickURL, s.notifyBaseURL())
	cfg := s.loadNotifyConfig()

	// Quiet-hours deferral: non-urgent alerts queue durably in SQLite until quiet hours end.
	if !nr.BypassQuietHours && !breaksThroughQuietHours(priority) {
		if enabled, start, end := cfg.quietHours(); enabled {
			now := s.now()
			if quiet, deliverAt := inQuietHours(now, start, end); quiet {
				row, dedup, err := s.S.EnqueueAlert(store.QueuedAlert{
					AgentID:   nr.AgentID,
					Title:     title,
					Message:   message,
					Priority:  priority,
					ClickURL:  clickURL,
					Harness:   strings.TrimSpace(nr.Harness),
					ThreadID:  strings.TrimSpace(nr.ThreadID),
					CaseID:    strings.TrimSpace(nr.CaseID),
					Reason:    "quiet_hours",
					DeliverAt: store.Stamp(deliverAt),
					CreatedAt: store.Stamp(now),
				})
				if err != nil {
					return nil, &apiErr{500, "notify_queue_failed", err.Error(), "check database write permissions and retry", true}
				}
				s.S.Log("info", "notify", "user alert queued for quiet hours", map[string]any{
					"agent":        nr.AgentID,
					"alert_id":     row.ID,
					"priority":     priority,
					"has_link":     clickURL != "",
					"deliver_at":   deliverAt.Format(time.RFC3339),
					"deduplicated": dedup,
				})
				res := map[string]any{
					"ok":         true,
					"queued":     true,
					"reason":     "quiet_hours",
					"alert_id":   row.ID,
					"deliver_at": deliverAt.Format(time.RFC3339),
				}
				if dedup {
					res["deduplicated"] = true
				}
				if clickURL != "" {
					res["click_url"] = clickURL
				}
				return res, nil
			}
		}
	}

	channels, errs := s.deliverAlertNow(title, message, priority, nr.Harness, nr.ThreadID, nr.CaseID, clickURL, cfg)
	s.S.Log(map[bool]string{true: "info", false: "warn"}[len(channels) > 0], "notify", "user notified",
		map[string]any{"agent": nr.AgentID, "channels": channels, "priority": priority, "has_link": clickURL != "", "errors": len(errs)})
	if len(channels) == 0 && len(errs) > 0 {
		return nil, &apiErr{502, "notify_failed", strings.Join(errs, "; "), "check macOS notification permissions or the ntfy URL in Settings", true}
	}
	res := map[string]any{"ok": true, "channels": channels}
	if clickURL != "" {
		res["click_url"] = clickURL
	}
	if len(errs) > 0 {
		res["warnings"] = errs
	}
	return res, nil
}

func notifyRetryBackoff(attempts int) time.Duration {
	steps := []time.Duration{
		1 * time.Minute,
		5 * time.Minute,
		15 * time.Minute,
		30 * time.Minute,
		60 * time.Minute,
	}
	if attempts < 0 {
		attempts = 0
	}
	if attempts >= len(steps) {
		return steps[len(steps)-1]
	}
	return steps[attempts]
}

// FlushQueuedAlerts delivers due queued alerts once quiet hours end.
func (s *Server) FlushQueuedAlerts(now time.Time) (sent, failed int) {
	return s.FlushQueuedAlertsForce(now, false)
}

// FlushQueuedAlertsForce delivers queued alerts. When force is false, it skips while inside quiet
// hours and respects retry backoff; when force is true, it immediately delivers all queued alerts.
func (s *Server) FlushQueuedAlertsForce(now time.Time, force bool) (sent, failed int) {
	s.notifyFlushMu.Lock()
	defer s.notifyFlushMu.Unlock()

	cfg := s.loadNotifyConfig()
	enabled, start, end := cfg.quietHours()
	quiet := false
	if enabled {
		quiet, _ = inQuietHours(now, start, end)
	}
	if !force && quiet {
		return 0, 0
	}

	var candidates []store.QueuedAlert
	if force {
		candidates = s.S.ListQueuedAlerts("queued", 50)
	} else {
		// Outside quiet hours: deliver any due alert AND any quiet_hours alert whose window ended
		// (even if the user shortened or disabled quiet hours after it was queued), while still
		// honoring retry backoff (next_try).
		allQueued := s.S.ListQueuedAlerts("queued", 50)
		nowStamp := store.Stamp(now)
		for _, a := range allQueued {
			if a.NextTry != "" && a.NextTry > nowStamp {
				continue
			}
			if a.DeliverAt <= nowStamp || a.Reason == "quiet_hours" {
				candidates = append(candidates, a)
			}
		}
	}

	for _, a := range candidates {
		clickURL := ResolveNotifyDeepLink(a.Harness, a.ThreadID, a.CaseID, a.ClickURL, s.notifyBaseURL())
		channels, errs := s.deliverAlertNow(a.Title, a.Message, normalizeNotifyPriority(a.Priority), a.Harness, a.ThreadID, a.CaseID, clickURL, cfg)
		if len(channels) > 0 || len(errs) == 0 {
			if s.S.MarkAlertSent(a.ID, channels, now) {
				sent++
				s.S.Log("info", "notify", "queued alert delivered", map[string]any{
					"alert_id": a.ID,
					"agent":    a.AgentID,
					"channels": channels,
					"priority": a.Priority,
					"has_link": clickURL != "",
					"errors":   len(errs),
				})
			}
			continue
		}
		failed++
		nextTry := now.Add(notifyRetryBackoff(a.Attempts))
		permanent := s.S.MarkAlertRetry(a.ID, strings.Join(errs, "; "), notifyMaxAttempts, nextTry)
		s.S.Log("warn", "notify", "queued alert delivery failed", map[string]any{
			"alert_id":  a.ID,
			"agent":     a.AgentID,
			"attempts":  a.Attempts + 1,
			"permanent": permanent,
		})
	}
	return sent, failed
}

// StartNotifyFlusher performs a startup catch-up flush and then periodically flushes due queued alerts
// once quiet hours end.
func (s *Server) StartNotifyFlusher(stop <-chan struct{}) {
	s.FlushQueuedAlerts(s.now())
	t := time.NewTicker(notifyFlushInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			s.FlushQueuedAlerts(s.now())
		}
	}
}

// notifyAPI is GET/POST /v1/notify: read/update alert settings, or send an admin alert when title+message are provided.
func (s *Server) notifyAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, 200, s.notifyStatus(s.loadNotifyConfig(), s.now()))
		return
	}
	if r.Method != http.MethodPost {
		fail(w, 405, "use GET or POST", "")
		return
	}
	in := body(r)
	_, hasNtfy := in["ntfy_url"]
	_, hasMacOS := in["macos"]
	_, hasQH := in["quiet_hours_enabled"]
	_, hasQS := in["quiet_start"]
	_, hasQE := in["quiet_end"]
	if !hasNtfy && !hasMacOS && !hasQH && !hasQS && !hasQE && (in["title"] != "" || in["message"] != "") {
		res, err := s.notifyUserReq(notifyRequest{
			AgentID:          "admin",
			Title:            in["title"],
			Message:          in["message"],
			Priority:         in["priority"],
			ClickURL:         in["click_url"],
			Harness:          in["harness"],
			ThreadID:         in["thread_id"],
			CaseID:           in["case_id"],
			BypassQuietHours: in["bypass_quiet_hours"] == "true" || in["bypass_quiet_hours"] == "1",
		})
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, res)
		return
	}
	cfg := s.loadNotifyConfig()
	if v, ok := in["ntfy_url"]; ok {
		v = strings.TrimSpace(v)
		if err := validNtfyURL(v); err != nil {
			fail(w, 400, err.Error(), "example: https://ntfy.sh/your-private-topic")
			return
		}
		cfg.NtfyURL = v
	}
	if v, ok := in["macos"]; ok {
		cfg.MacOS = v != "false" && v != "0"
	}
	if v, ok := in["quiet_hours_enabled"]; ok {
		cfg.QuietHoursEnabled = boolPtr(v != "false" && v != "0")
	}
	if v, ok := in["quiet_start"]; ok {
		h, m, ok := parseClockHHMM(v)
		if !ok {
			fail(w, 400, "quiet_start must be HH:MM (24-hour local time)", "example: 22:00")
			return
		}
		cfg.QuietStart = fmt.Sprintf("%02d:%02d", h, m)
	}
	if v, ok := in["quiet_end"]; ok {
		h, m, ok := parseClockHHMM(v)
		if !ok {
			fail(w, 400, "quiet_end must be HH:MM (24-hour local time)", "example: 08:00")
			return
		}
		cfg.QuietEnd = fmt.Sprintf("%02d:%02d", h, m)
	}
	if cfg.QuietStart == cfg.QuietEnd {
		fail(w, 400, "quiet_start and quiet_end must differ", "set quiet_hours_enabled=false to disable quiet hours")
		return
	}
	s.S.SetJSON("notify.config", cfg)
	enabled, start, end := cfg.quietHours()
	s.S.Log("info", "notify", "notification settings saved", map[string]any{
		"macos":               cfg.MacOS,
		"ntfy_configured":     cfg.NtfyURL != "",
		"quiet_hours_enabled": enabled,
		"quiet_window":        start + "-" + end,
	})
	writeJSON(w, 200, s.notifyStatus(cfg, s.now()))
}

// notifyTest is POST /v1/notify/test: sends one local test alert through configured channels (always bypasses quiet hours).
func (s *Server) notifyTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	in := body(r)
	res, err := s.notifyUserReq(notifyRequest{
		AgentID:          "admin",
		Title:            firstNonEmpty(in["title"], "Landline test"),
		Message:          firstNonEmpty(in["message"], "Notifications from Landline are working."),
		Priority:         firstNonEmpty(in["priority"], "default"),
		ClickURL:         in["click_url"],
		Harness:          in["harness"],
		ThreadID:         in["thread_id"],
		CaseID:           in["case_id"],
		BypassQuietHours: true,
	})
	if err != nil {
		fail(w, 502, err.Error(), "check macOS Notifications or the ntfy URL")
		return
	}
	writeJSON(w, 200, res)
}

// notifyQueueAPI is GET/DELETE /v1/notify/queue: inspect queued/recent alerts or cancel a queued alert by ?id=...
func (s *Server) notifyQueueAPI(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		state := strings.TrimSpace(r.URL.Query().Get("state"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 || limit > 200 {
			limit = 50
		}
		alerts := s.S.ListQueuedAlerts(state, limit)
		writeJSON(w, 200, map[string]any{
			"alerts":       alerts,
			"queued_count": s.S.CountQueuedAlerts(),
		})
	case http.MethodDelete:
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			fail(w, 400, "id query parameter is required", "pass ?id=<alert_id>")
			return
		}
		ok := s.S.CancelQueuedAlert(id)
		writeJSON(w, 200, map[string]any{"ok": ok, "id": id, "queued_count": s.S.CountQueuedAlerts()})
	default:
		fail(w, 405, "use GET or DELETE", "")
	}
}

// notifyFlushAPI is POST /v1/notify/flush: triggers queued alert delivery immediately.
func (s *Server) notifyFlushAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	in := body(r)
	force := in["force"] == "true" || in["force"] == "1"
	sent, failed := s.FlushQueuedAlertsForce(s.now(), force)
	writeJSON(w, 200, map[string]any{
		"ok":           true,
		"sent":         sent,
		"failed":       failed,
		"queued_count": s.S.CountQueuedAlerts(),
	})
}
