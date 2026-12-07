package gmailapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/delty/landline/internal/store"
)

// ErrNeedsRecovery means Gmail no longer has the history after the saved cursor. Landline does not skip the
// gap by itself: the mailbox stays stopped until the user runs "landline sources recover --email <addr>".
var ErrNeedsRecovery = errors.New("Gmail history after the saved position is gone. Run: landline sources recover --email <address>")

// mailboxState serializes every sync of one mailbox: the pull loop, a push webhook and Recover never overlap,
// so a burst of pushes cannot publish a message twice or move the cursor backwards.
type mailboxState struct {
	mu       sync.Mutex
	started  atomic.Int64   // syncs started so far
	okSeq    int64          // number of the last sync that ended without an error; guarded by mu
	msgFails map[string]int // consecutive single-message fetch failures; guarded by mu
}

// maxMsgFetchFailures is how many consecutive syncs a single poison-pill message may fail to fetch before
// being skipped so subsequent history records are not permanently stalled.
var maxMsgFetchFailures = 3

var (
	mailboxesMu sync.Mutex
	mailboxes   = map[string]*mailboxState{}
)

func mailbox(email string) *mailboxState {
	mailboxesMu.Lock()
	defer mailboxesMu.Unlock()
	k := strings.ToLower(email)
	if mailboxes[k] == nil {
		mailboxes[k] = &mailboxState{}
	}
	return mailboxes[k]
}

// run is one running Source. There is at most one per mailbox.
type run struct {
	src    *Source
	cancel context.CancelFunc
	done   chan struct{}
}

var (
	runningMu sync.Mutex
	running   = map[string]*run{}
)

// register makes src the running source of its mailbox. A source that already runs for the mailbox is stopped:
// setup ran again (for example a switch from pull to push), and the new settings replace the old ones.
func register(src *Source, cancel context.CancelFunc) *run {
	r := &run{src: src, cancel: cancel, done: make(chan struct{})}
	k := strings.ToLower(src.Cfg.Email)
	runningMu.Lock()
	old := running[k]
	running[k] = r
	runningMu.Unlock()
	if old != nil {
		old.cancel()
	}
	return r
}

func (r *run) end() {
	k := strings.ToLower(r.src.Cfg.Email)
	runningMu.Lock()
	if running[k] == r {
		delete(running, k)
	}
	runningMu.Unlock()
	close(r.done)
}

// Running returns the source that runs for a mailbox now, nil when none does.
func Running(email string) *Source {
	runningMu.Lock()
	defer runningMu.Unlock()
	if r := running[strings.ToLower(email)]; r != nil {
		return r.src
	}
	return nil
}

// RunningPush returns the running push-mode source whose webhook hash is hash, nil when none matches.
func RunningPush(hash string) *Source {
	runningMu.Lock()
	defer runningMu.Unlock()
	for _, r := range running {
		if r.src.Cfg.PushEndpoint != "" && AccountHash(r.src.Cfg.Email) == hash {
			return r.src
		}
	}
	return nil
}

// StopMailbox stops the running source of a mailbox and waits up to 5 seconds for its loop to end.
// It reports whether one was running.
func StopMailbox(email string) bool {
	k := strings.ToLower(email)
	runningMu.Lock()
	r := running[k]
	if r != nil {
		delete(running, k)
	}
	runningMu.Unlock()
	if r == nil {
		return false
	}
	r.cancel()
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
	}
	return true
}

func kvKey(email, k string) string { return "gmail." + email + "." + k }

// Source runs the watch and delivers new mail: by a pull loop, or by Sync calls from the push webhook.
type Source struct {
	pulled bool // a pull has succeeded in this run

	Cfg     Config
	Sec     Secrets
	Publish func(*store.Event) (bool, error)
	SetKV   func(k, v string) // persist cursor (historyId) and health JSON under "gmail.<email>.*"
	GetKV   func(k string) string
	Log     func(level, msg string, data any)
}

func (s *Source) key(k string) string { return kvKey(s.Cfg.Email, k) }

func (s *Source) push() bool { return s.Cfg.PushEndpoint != "" }

// ThreadHasSent queries Gmail live for threadID and reports whether another message in the thread has SENT.
func (s *Source) ThreadHasSent(ctx context.Context, threadID, excludeMsgID string) (bool, error) {
	return ThreadHasSent(ctx, s.Cfg, s.Sec, threadID, excludeMsgID)
}

func (s *Source) waitingDetail() string {
	if s.push() {
		return "waiting for mail (push)"
	}
	return "waiting for mail"
}

// healthJSON is the value of "gmail.<email>.health". Every value is a string.
func healthJSON(state, detail, fix, mode, watchExpMs string) string {
	m := map[string]string{"state": state, "detail": detail, "at": store.Now(), "mode": mode}
	if fix != "" {
		m["fix"] = fix
	}
	if ms, err := strconv.ParseInt(watchExpMs, 10, 64); err == nil && ms > 0 {
		m["watch_expiration"] = time.UnixMilli(ms).UTC().Format(time.RFC3339)
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func (c Config) modeName() string {
	if c.PushEndpoint != "" {
		return "push"
	}
	return "pull"
}

func (s *Source) health(state, detail string, fix ...string) {
	s.SetKV(s.key("health"), healthJSON(state, detail, strings.Join(fix, " "), s.Cfg.modeName(), s.GetKV(s.key("watch_expiration"))))
}

func (s *Source) log(level, msg string, data map[string]any) {
	if s.Log == nil {
		return
	}
	if data == nil {
		data = map[string]any{}
	}
	data["account"] = s.Cfg.Email
	s.Log(level, msg, data)
}

func (s *Source) do(ctx context.Context, method, u string, in, out any, timeout time.Duration) error {
	return do(ctx, s.Cfg, s.Sec, method, u, in, out, timeout)
}

// Loop timing. Variables so that a test does not wait for minutes.
var (
	watchEvery   = 24 * time.Hour  // a watch lasts 7 days
	pushResync   = 5 * time.Minute // push mode: a sync without a notification, in case one push was lost
	recoveryPoll = 10 * time.Second
	pullTimeout  = 45 * time.Second
	firstRetry   = 5 * time.Second
)

// Run keeps the watch alive and delivers mail until stop closes. Errors back off from 5 seconds to 5 minutes.
func (s *Source) Run(stop <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer register(s, cancel).end()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	wait := firstRetry
	var nextWatch time.Time // zero: watch on start
	for {
		err := s.cycle(ctx, &nextWatch)
		if ctx.Err() != nil {
			return
		}
		pause := wait
		switch {
		case err == nil:
			wait = firstRetry
			continue
		case errors.Is(err, ErrNeedsRecovery): // health already says so; wait for "landline sources recover"
			pause = recoveryPoll
		default:
			s.health("error", err.Error(), fixFor(err, s.Cfg.Email))
			s.log("error", "gmail loop failed", map[string]any{"error": err.Error(), "retry_in_s": int(wait.Seconds())})
			if wait < 5*time.Minute {
				wait *= 2
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

// fixFor gives the next step for an error that waiting does not repair.
func fixFor(err error, email string) string {
	switch {
	case isRateLimit(err):
		return "Google's quota is used up for now. Landline tries again by itself."
	case isStatus(err, 403), isStatus(err, 404):
		return "Run again: landline email gmail-setup --email " + email + " (it repairs the topic, the subscription and the permissions)"
	case strings.Contains(err.Error(), "landline setup"):
		return "Sign in again: landline email gmail-setup --email " + email
	}
	return "Landline tries again by itself. Details: landline logs --level error"
}

// cycle renews the watch when it is due, then waits for one notification (pull) or one resync interval (push).
func (s *Source) cycle(ctx context.Context, nextWatch *time.Time) error {
	if time.Now().After(*nextWatch) {
		if err := s.watch(ctx); err != nil {
			return err
		}
		*nextWatch = time.Now().Add(watchEvery)
		// Catch up on mail that arrived while Landline was not running.
		if err := s.Sync(ctx); err != nil {
			return err
		}
	}
	if s.GetKV(s.key("needs_recovery")) != "" {
		return ErrNeedsRecovery
	}
	if s.push() {
		s.health("ok", "waiting for mail (push)")
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(pushResync):
		}
		return s.Sync(ctx)
	}
	// "ok" only after a pull really worked. The watch can succeed while the pull is refused (seen live: the
	// mailbox account had no right to read the subscription), and status must not say ok in that case.
	if !s.pulled {
		s.health("starting", "checking the subscription")
	}
	// The first pull of a run does not wait: it only proves the right to read, so the state is known in a
	// second and not after a full 45-second wait on a quiet inbox.
	acks, mine, err := s.pull(ctx, !s.pulled)
	if err != nil {
		s.pulled = false
		return err
	}
	if !s.pulled {
		s.pulled = true
		s.health("ok", "waiting for mail")
	}
	if len(acks) == 0 {
		return nil
	}
	if mine {
		if err := s.Sync(ctx); err != nil {
			return err // not acknowledged: Pub/Sub delivers the notification again
		}
	}
	return s.do(ctx, "POST", PubSubBase+s.Cfg.Subscription+":acknowledge", map[string]any{"ackIds": acks}, nil, apiTimeout)
}

// watch asks Gmail to publish changes to the topic. A watch lasts 7 days; Run renews it every 24 hours.
// On a fresh install its historyId becomes the cursor, so no old mail is imported. SENT is watched too:
// a reply the user wrote in Gmail reaches the agents as an "echo".
func (s *Source) watch(ctx context.Context) error {
	var w struct{ HistoryID, Expiration string }
	err := s.do(ctx, "POST", GmailBase+"/watch", map[string]any{
		"topicName": s.Cfg.Topic, "labelIds": []string{"INBOX", "SENT"}, "labelFilterBehavior": "include"}, &w, apiTimeout)
	if err != nil {
		return fmt.Errorf("Gmail watch failed: %w", err)
	}
	st := mailbox(s.Cfg.Email)
	st.mu.Lock()
	if s.GetKV(s.key("history_id")) == "" {
		s.SetKV(s.key("history_id"), w.HistoryID)
	}
	st.mu.Unlock()
	s.SetKV(s.key("watch_expiration"), w.Expiration)
	s.log("info", "gmail watch renewed", map[string]any{"expiration_ms": w.Expiration})
	return nil
}

// pull waits for notifications. It returns the ack ids and whether any notification is for this mailbox.
// The HTTP timeout is short, so a quiet inbox ends each request without an error.
func (s *Source) pull(ctx context.Context, quick bool) (acks []string, mine bool, err error) {
	var r struct {
		ReceivedMessages []struct {
			AckID   string
			Message struct{ Data string }
		}
	}
	err = s.do(ctx, "POST", PubSubBase+s.Cfg.Subscription+":pull", map[string]any{"maxMessages": 50, "returnImmediately": quick}, &r, pullTimeout)
	if err != nil {
		if ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || isStatus(err, 504)) {
			return nil, false, nil
		}
		return nil, false, err
	}
	for _, m := range r.ReceivedMessages {
		acks = append(acks, m.AckID)
		if notificationIsFor(m.Message.Data, s.Cfg.Email) {
			mine = true
		}
	}
	return acks, mine, nil
}

// notificationIsFor reads the base64 data of one Pub/Sub message. All mailboxes of a project share the topic,
// so each subscription also gets the other mailboxes' notifications. A notification that cannot be read still
// counts: a sync is cheap, and a missed one is not.
func notificationIsFor(data, email string) bool {
	var n struct{ EmailAddress string }
	b, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		b, _ = base64.RawURLEncoding.DecodeString(strings.TrimRight(data, "="))
	}
	return json.Unmarshal(b, &n) != nil || n.EmailAddress == "" || strings.EqualFold(n.EmailAddress, email)
}

func currentHistoryID(ctx context.Context, cfg Config, sec Secrets) (string, error) {
	var p struct{ HistoryID string }
	if err := do(ctx, cfg, sec, "GET", GmailBase+"/profile", nil, &p, apiTimeout); err != nil {
		return "", err
	}
	if p.HistoryID == "" {
		return "", errors.New("Gmail gave no history position")
	}
	return p.HistoryID, nil
}

// Sync saves every new message to the store and then moves the cursor. It is safe to call from many goroutines:
// calls for one mailbox run one at a time, and a caller that waited while a later sync finished does not repeat it.
// When Sync returns nil, everything Gmail had at the time of the call is saved.
func (s *Source) Sync(ctx context.Context) error {
	st := mailbox(s.Cfg.Email)
	seen := st.started.Load()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.okSeq > seen { // a sync that started after this call arrived has already ended well
		return nil
	}
	seq := st.started.Add(1)
	err := s.sync(ctx, st)
	switch {
	case err == nil:
		st.okSeq = seq
		if !strings.Contains(s.GetKV(s.key("health")), `"state":"ok"`) { // an earlier error is over
			s.health("ok", s.waitingDetail())
		}
	case errors.Is(err, ErrNeedsRecovery), ctx.Err() != nil:
	default:
		s.health("error", err.Error(), fixFor(err, s.Cfg.Email))
	}
	return err
}

// advance moves the cursor forward, never backwards.
func (s *Source) advance(to string) {
	cur, _ := strconv.ParseUint(s.GetKV(s.key("history_id")), 10, 64)
	if n, err := strconv.ParseUint(to, 10, 64); err == nil && n > cur {
		s.SetKV(s.key("history_id"), to)
	}
}

// sync publishes every inbox or sent message added since the cursor. The caller holds the mailbox lock.
func (s *Source) sync(ctx context.Context, st *mailboxState) error {
	if s.GetKV(s.key("needs_recovery")) != "" {
		return ErrNeedsRecovery
	}
	cur := s.GetKV(s.key("history_id"))
	if cur == "" { // first start without a watch reply: there is no older position to lose
		id, err := currentHistoryID(ctx, s.Cfg, s.Sec)
		if err != nil {
			return err
		}
		s.SetKV(s.key("history_id"), id)
		s.log("info", "gmail cursor set for the first time", nil)
		return nil
	}
	type record struct {
		hid string
		ids []string
	}
	var recs []record
	seen := map[string]bool{}
	latest, page := "", ""
	for {
		q := url.Values{"startHistoryId": {cur}, "historyTypes": {"messageAdded"}, "maxResults": {"500"}}
		if page != "" {
			q.Set("pageToken", page)
		}
		var h struct {
			History []struct {
				ID            string
				MessagesAdded []struct {
					Message struct {
						ID       string
						LabelIDs []string `json:"labelIds"`
					}
				}
			}
			NextPageToken, HistoryID string
		}
		err := s.do(ctx, "GET", GmailBase+"/history?"+q.Encode(), nil, &h, apiTimeout)
		if isStatus(err, 404) {
			// Never skip the gap silently: the user decides.
			s.SetKV(s.key("needs_recovery"), store.Now())
			s.health("needs_recovery", "Gmail no longer has the history after the saved position, so mail since the last sync may be missing. Landline stopped this mailbox and skipped nothing.",
				"landline sources recover --email "+s.Cfg.Email+"   (continues from now; use email_search for the gap)")
			s.log("error", "gmail cursor is too old; mailbox stopped until: landline sources recover", map[string]any{"history_id": cur})
			return ErrNeedsRecovery
		}
		if err != nil {
			return err
		}
		for _, rec := range h.History {
			r := record{hid: rec.ID}
			for _, a := range rec.MessagesAdded {
				if id := a.Message.ID; id != "" && !seen[id] && wanted(a.Message.LabelIDs, true) {
					seen[id] = true
					r.ids = append(r.ids, id)
				}
			}
			recs = append(recs, r)
		}
		latest, page = firstNonEmpty(h.HistoryID, latest), h.NextPageToken
		if page == "" {
			break
		}
	}
	// One message at a time, oldest first. The cursor moves only over history records whose messages are all saved.
	// Single-message fetch failures are retried up to maxMsgFetchFailures times; if one message still fails
	// (e.g. a malformed/poison message), it is skipped so subsequent history records are never permanently stalled.
	done := "" // the last history record whose messages are all saved
	for _, r := range recs {
		for _, id := range r.ids {
			m, err := getMessage(ctx, s.Cfg, s.Sec, id, "format=full")
			if isStatus(err, 404) { // deleted before we read it: nothing to save, and a retry cannot help
				if st.msgFails != nil {
					delete(st.msgFails, id)
				}
				s.log("warn", "gmail message skipped: deleted before it was read", map[string]any{"gmail_id": id})
				continue
			}
			if err != nil {
				if ctx.Err() == nil && !isRateLimit(err) && !isStatus(err, 401) && !isStatus(err, 403) {
					if st.msgFails == nil {
						st.msgFails = map[string]int{}
					}
					st.msgFails[id]++
					if maxMsgFetchFailures > 0 && st.msgFails[id] >= maxMsgFetchFailures {
						delete(st.msgFails, id)
						s.log("warn", "gmail message skipped after repeated fetch failures", map[string]any{"gmail_id": id, "error": err.Error()})
						continue
					}
				}
				s.advance(done)
				s.log("error", "gmail message not read; sync stops before it", map[string]any{"gmail_id": id, "error": err.Error()})
				return fmt.Errorf("a message could not be read: %w", err)
			}
			if st.msgFails != nil {
				delete(st.msgFails, id)
			}
			if isLandlineWakeMessage(m) {
				if hasLabel(m.LabelIDs, "INBOX") && s.Cfg.Archive {
					if err := ArchiveWake(ctx, s.Cfg, s.Sec, id); err != nil {
						s.log("warn", "landline wake email could not be auto-archived", map[string]any{"gmail_id": id, "error": err.Error()})
					}
				}
				continue
			}
			if !wanted(m.LabelIDs, false) {
				continue
			}
			s.fetchCalendar(ctx, m)
			if _, err := s.Publish(toEvent(s.Cfg.Email, m)); err != nil {
				s.advance(done)
				s.log("error", "event not saved; sync stops before it", map[string]any{"gmail_id": id, "error": err.Error()})
				return fmt.Errorf("a message could not be saved: %w", err) // the cursor stays before the unsaved message
			}
		}
		done = r.hid
	}
	s.advance(latest)
	return nil
}

// wanted reports whether a message with these labels becomes an event: inbox mail and mail the user sent, but
// no drafts, spam or trash. History records can come without labels; then the full message decides.
func wanted(labels []string, unknownOK bool) bool {
	if len(labels) == 0 {
		return unknownOK
	}
	if hasLabel(labels, "DRAFT") || hasLabel(labels, "SPAM") || hasLabel(labels, "TRASH") {
		return false
	}
	return hasLabel(labels, "INBOX") || hasLabel(labels, "SENT")
}

// fetchCalendar loads the first calendar file that Gmail returned as an attachment reference instead of inline
// data, so toEvent can read its fields. A failure only loses those fields; the message is still published.
func (s *Source) fetchCalendar(ctx context.Context, m *message) {
	var walk func(p *part) bool
	walk = func(p *part) bool {
		if isCalendarPart(p) {
			if p.Body.Data != "" {
				return true // inline data: nothing to load
			}
			if p.Body.AttachmentID != "" && p.Body.Size <= 1<<20 {
				var a struct{ Data string }
				u := GmailBase + "/messages/" + url.PathEscape(m.ID) + "/attachments/" + url.PathEscape(p.Body.AttachmentID)
				if err := s.do(ctx, "GET", u, nil, &a, apiTimeout); err != nil {
					s.log("warn", "calendar attachment not read", map[string]any{"gmail_id": m.ID, "error": err.Error()})
					return false
				}
				p.Body.Data = a.Data
				return true
			}
		}
		for i := range p.Parts {
			if walk(&p.Parts[i]) {
				return true
			}
		}
		return false
	}
	walk(&m.Payload)
}

// Recover is the explicit answer to ErrNeedsRecovery: it moves the cursor to Gmail's current position and
// lets the mailbox run again. Mail between the old position and now is not imported. It returns the new position.
func Recover(ctx context.Context, cfg Config, sec Secrets, setKV func(k, v string)) (string, error) {
	st := mailbox(cfg.Email)
	st.mu.Lock()
	defer st.mu.Unlock()
	id, err := currentHistoryID(ctx, cfg, sec)
	if err != nil {
		return "", err
	}
	setKV(kvKey(cfg.Email, "history_id"), id)
	setKV(kvKey(cfg.Email, "needs_recovery"), "")
	setKV(kvKey(cfg.Email, "health"), healthJSON("ok", "position moved to now on request; waiting for mail", "", cfg.modeName(), ""))
	return id, nil
}
