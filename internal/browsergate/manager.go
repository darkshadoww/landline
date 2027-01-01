package browsergate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/delty/landline/internal/store"
)

var (
	ErrDisabled       = errors.New("browser gate is disabled")
	ErrSessionGone    = errors.New("verification session expired or closed")
	ErrInvalidRequest = errors.New("invalid request")
)

// Callback describes the originating agent thread to wake via Landline when solved/done.
type Callback struct {
	Harness  string `json:"harness"`
	ThreadID string `json:"thread_id"`
	Message  string `json:"message,omitempty"`
}

// CreateRequest opens a new short-lived authenticated verification session.
type CreateRequest struct {
	PageID         int       `json:"page_id"`
	Title          string    `json:"title"`
	Selector       string    `json:"selector,omitempty"`
	DoneSelector   string    `json:"done_selector,omitempty"`
	DoneOnNavigate bool      `json:"done_on_navigate,omitempty"`
	KeyboardMode   string    `json:"keyboard_mode,omitempty"` // auto | numeric | text
	Padding        int       `json:"padding,omitempty"`
	TTLSeconds     int       `json:"ttl_seconds,omitempty"`
	Callback       *Callback `json:"callback,omitempty"`
}

// SessionSummary is the safe metadata returned to the Mac dashboard and paired iPhone app.
type SessionSummary struct {
	ID             string    `json:"id"`
	PageID         int       `json:"page_id"`
	Title          string    `json:"title"`
	Status         string    `json:"status"` // waiting | connected | solved | closed
	KeyboardMode   string    `json:"keyboard_mode"`
	Interactions   int       `json:"interactions"`
	CreatedAt      time.Time `json:"created_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	SolvedAt       *time.Time `json:"solved_at,omitempty"`
	ClosedAt       *time.Time `json:"closed_at,omitempty"`
	CloseReason    string    `json:"close_reason,omitempty"`
	CallbackSent   bool      `json:"callback_sent"`
	CallbackReason string    `json:"callback_reason,omitempty"`
}

// Session is an active or recently closed verification session.
type Session struct {
	SessionSummary
	Selector       string
	DoneSelector   string
	DoneOnNavigate bool
	InitialURL     string
	Padding        int
	Callback       *Callback
	DisconnectedAt *time.Time
}

// StreamSink receives binary JPEG frames and JSON events for the currently attached iPhone WebSocket.
type StreamSink interface {
	SendFrame(jpeg []byte)
	SendEvent(ev map[string]any)
	Close(reason string)
}

type activeStreamState struct {
	sessionID   string
	sink        StreamSink
	windowFrame Rect
	titleHint   string
	tabURL      string
	crop        Rect
	baseCrop    Rect
	sheetCrop   *Rect
	sheetApp    string
	chromeTop   float64
	innerWidth  float64
	innerHeight float64
	viewMode    string // fit | wide
	dragging    bool
	cancelPoll  context.CancelFunc
}

// Manager coordinates Browser Gate sessions, strict TTL/auto-close lifecycles,
// lazy ScreenCaptureKit streaming, and idempotent Landline resume callbacks.
type Manager struct {
	Store      *store.Store
	Now        func() time.Time
	OnComplete func(sess SessionSummary, cb Callback, reason string)

	mu            sync.Mutex
	driver        Driver
	inspector     Inspector
	cachedMCP     *MCPInspector
	cachedMCPURL  string
	sessions      map[string]*Session // active sessions
	archive       map[string]*Session // recently closed sessions (for status inspection, never reopenable)
	active        *activeStreamState
	stopSweep     chan struct{}
	closedOnce    sync.Once
}

func NewManager(s *store.Store, driver Driver, inspector Inspector) *Manager {
	if driver == nil {
		driver = NewSubprocessDriver("")
	}
	m := &Manager{
		Store:     s,
		Now:       time.Now,
		driver:    driver,
		inspector: inspector,
		sessions:  map[string]*Session{},
		archive:   map[string]*Session{},
		stopSweep: make(chan struct{}),
	}
	driver.SetHandlers(m.handleDriverFrame, m.handleDriverEvent)
	go m.sweepLoop()
	return m
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) getInspector() Inspector {
	m.mu.Lock()
	ins := m.inspector
	m.mu.Unlock()
	if ins != nil {
		return ins
	}
	cfg := LoadConfig(m.Store)
	u := strings.TrimSpace(cfg.CDPMuxURL)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cachedMCP != nil && m.cachedMCPURL == u {
		return m.cachedMCP
	}
	m.cachedMCP = NewMCPInspector(u)
	m.cachedMCPURL = u
	return m.cachedMCP
}

// ensureTabVisible selects the target tab and verifies it is actually visible in Chrome.
// If Chrome kept another tab active in that window (document.visibilityState !== "visible"),
// it retries selection and invokes OS-level tab focus before returning the latest PageInfo.
func (m *Manager) ensureTabVisible(ctx context.Context, ins Inspector, sess *Session) (*PageInfo, error) {
	if err := ins.SelectPage(ctx, sess.PageID); err != nil {
		return nil, err
	}
	info, err := ins.InspectPage(ctx, sess.PageID, sess.Selector, sess.Padding, sess.DoneSelector)
	if err != nil || info == nil {
		return info, err
	}
	focuser, hasFocuser := ins.(TabFocuser)
	for attempt := 0; attempt < 2 && info.Hidden; attempt++ {
		if hasFocuser {
			_ = focuser.FocusTab(ctx, info.URL, info.Title)
		}
		_ = ins.SelectPage(ctx, sess.PageID)
		select {
		case <-ctx.Done():
			return info, ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
		next, nerr := ins.InspectPage(ctx, sess.PageID, sess.Selector, sess.Padding, sess.DoneSelector)
		if nerr == nil && next != nil {
			info = next
		}
	}
	// Even when the tab is visible inside its own window, another Chrome window may be on top.
	if hasFocuser && !info.HasFocus {
		_ = focuser.FocusTab(ctx, info.URL, info.Title)
	}
	return info, nil
}

func (m *Manager) Config() Config {
	return LoadConfig(m.Store)
}

func (m *Manager) SaveConfig(cfg Config) Config {
	saved := SaveConfig(m.Store, cfg)
	if !saved.Enabled {
		// Kill switch: disabling Browser Gate immediately closes every active session and stops capture.
		m.CloseAll("disabled")
	}
	return saved
}

func (m *Manager) Permissions(ctx context.Context) Permissions {
	return m.driver.Permissions(ctx)
}

func (m *Manager) RequestPermission(ctx context.Context, perm string) (bool, bool, error) {
	return m.driver.RequestPermission(ctx, perm)
}

func (m *Manager) Shutdown() {
	m.closedOnce.Do(func() {
		close(m.stopSweep)
		m.CloseAll("shutdown")
		_ = m.driver.Stop()
	})
}

func newSessionID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "bg_" + hex.EncodeToString(b)
}

func (m *Manager) Create(req CreateRequest) (*SessionSummary, error) {
	cfg := m.Config()
	if !cfg.Enabled {
		return nil, ErrDisabled
	}
	if req.PageID <= 0 {
		return nil, ErrInvalidRequest
	}
	ttl := req.TTLSeconds
	if ttl <= 0 {
		ttl = cfg.DefaultTTLSeconds
	}
	if ttl < MinTTLSeconds {
		ttl = MinTTLSeconds
	}
	if ttl > MaxTTLSeconds {
		ttl = MaxTTLSeconds
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "Browser Verification"
	}
	if len(title) > 80 {
		title = title[:80]
	}
	kbd := strings.ToLower(strings.TrimSpace(req.KeyboardMode))
	if kbd != "numeric" && kbd != "text" {
		kbd = "auto"
	}
	pad := req.Padding
	if pad <= 0 || pad > 80 {
		pad = 24
	}
	now := m.now()
	var cb *Callback
	if req.Callback != nil && strings.TrimSpace(req.Callback.Harness) != "" && strings.TrimSpace(req.Callback.ThreadID) != "" {
		c := *req.Callback
		c.Harness = strings.TrimSpace(c.Harness)
		c.ThreadID = strings.TrimSpace(c.ThreadID)
		cb = &c
	}

	sess := &Session{
		SessionSummary: SessionSummary{
			ID:           newSessionID(),
			PageID:       req.PageID,
			Title:        title,
			Status:       "waiting",
			KeyboardMode: kbd,
			CreatedAt:    now,
			ExpiresAt:    now.Add(time.Duration(ttl) * time.Second),
		},
		Selector:       strings.TrimSpace(req.Selector),
		DoneSelector:   strings.TrimSpace(req.DoneSelector),
		DoneOnNavigate: req.DoneOnNavigate,
		Padding:        pad,
		Callback:       cb,
	}

	m.mu.Lock()
	m.sessions[sess.ID] = sess
	sum := sess.SessionSummary
	m.mu.Unlock()
	return &sum, nil
}

// ListActive returns all currently open, unexpired sessions (newest first).
func (m *Manager) ListActive() []SessionSummary {
	m.SweepNow()
	m.mu.Lock()
	out := make([]SessionSummary, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, s.SessionSummary)
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// Get returns either an active session or a recently closed archived summary.
func (m *Manager) Get(id string) (SessionSummary, bool) {
	m.SweepNow()
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[id]; ok {
		return s.SessionSummary, true
	}
	if s, ok := m.archive[id]; ok {
		return s.SessionSummary, true
	}
	return SessionSummary{}, false
}

// GetActive returns an active, unexpired session or ErrSessionGone.
func (m *Manager) GetActive(id string) (*SessionSummary, error) {
	m.SweepNow()
	if !m.Config().Enabled {
		return nil, ErrDisabled
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok || s.Status == "closed" {
		return nil, ErrSessionGone
	}
	sum := s.SessionSummary
	return &sum, nil
}

// MarkDone closes the session immediately, stops capture, and fires the resume callback once.
func (m *Manager) MarkDone(id string) (SessionSummary, error) {
	return m.closeSession(id, "user_done", true)
}

// Close revokes and closes the session immediately without firing a solved callback.
func (m *Manager) Close(id, reason string) (SessionSummary, error) {
	if reason == "" {
		reason = "closed"
	}
	return m.closeSession(id, reason, false)
}

// CloseAll terminates every active session immediately (used on disable/pause/shutdown).
func (m *Manager) CloseAll(reason string) {
	m.mu.Lock()
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		_, _ = m.closeSession(id, reason, false)
	}
}

func (m *Manager) closeSession(id, reason string, fireCallback bool) (SessionSummary, error) {
	var (
		toCloseSink StreamSink
		toCancel    context.CancelFunc
		stopDriver  bool
		cb          *Callback
		cbSum       SessionSummary
		cbReason    string
	)

	m.mu.Lock()
	s, ok := m.sessions[id]
	if !ok {
		if arch, aok := m.archive[id]; aok {
			sum := arch.SessionSummary
			m.mu.Unlock()
			return sum, nil
		}
		m.mu.Unlock()
		return SessionSummary{}, ErrSessionGone
	}
	now := m.now()
	s.Status = "closed"
	s.ClosedAt = &now
	s.CloseReason = reason
	if fireCallback && s.SolvedAt == nil {
		s.SolvedAt = &now
	}
	if fireCallback && s.Callback != nil && !s.CallbackSent {
		s.CallbackSent = true
		s.CallbackReason = reason
		c := *s.Callback
		cb = &c
		cbSum = s.SessionSummary
		cbReason = reason
	}
	delete(m.sessions, id)
	m.archive[id] = s
	m.trimArchiveLocked()

	if m.active != nil && m.active.sessionID == id {
		toCloseSink = m.active.sink
		toCancel = m.active.cancelPoll
		m.active = nil
		stopDriver = true
	}
	sum := s.SessionSummary
	m.mu.Unlock()

	if cb != nil && m.OnComplete != nil {
		go m.OnComplete(cbSum, *cb, cbReason)
	}
	if toCancel != nil {
		toCancel()
	}
	if stopDriver {
		_ = m.driver.Stop()
	}
	if toCloseSink != nil {
		if fireCallback {
			toCloseSink.SendEvent(map[string]any{"event": "done", "reason": reason})
		} else {
			toCloseSink.SendEvent(map[string]any{"event": "closed", "reason": reason})
		}
		toCloseSink.Close(reason)
	}
	return sum, nil
}

func (m *Manager) markSolved(id, reason string) {
	cfg := m.Config()
	var (
		sink     StreamSink
		cb       *Callback
		cbSum    SessionSummary
		cbReason string
		schedule bool
	)

	m.mu.Lock()
	s, ok := m.sessions[id]
	if !ok || s.Status == "solved" || s.Status == "closed" {
		m.mu.Unlock()
		return
	}
	now := m.now()
	s.Status = "solved"
	s.SolvedAt = &now
	schedule = true
	if s.Callback != nil && !s.CallbackSent {
		s.CallbackSent = true
		s.CallbackReason = reason
		c := *s.Callback
		cb = &c
		cbSum = s.SessionSummary
		cbReason = reason
	}
	if m.active != nil && m.active.sessionID == id {
		sink = m.active.sink
	}
	m.mu.Unlock()

	if sink != nil {
		sink.SendEvent(map[string]any{"event": "solved", "reason": reason})
	}
	if cb != nil && m.OnComplete != nil {
		go m.OnComplete(cbSum, *cb, cbReason)
	}
	if schedule {
		delay := time.Duration(cfg.SolvedCloseSeconds) * time.Second
		time.AfterFunc(delay, func() {
			_, _ = m.closeSession(id, reason, false)
		})
	}
}

func (m *Manager) trimArchiveLocked() {
	if len(m.archive) <= 50 {
		return
	}
	type pair struct {
		id string
		at time.Time
	}
	list := make([]pair, 0, len(m.archive))
	for id, s := range m.archive {
		t := s.CreatedAt
		if s.ClosedAt != nil {
			t = *s.ClosedAt
		}
		list = append(list, pair{id, t})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].at.Before(list[j].at) })
	for i := 0; i < len(list)-50; i++ {
		delete(m.archive, list[i].id)
	}
}

func (m *Manager) sweepLoop() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-m.stopSweep:
			return
		case <-t.C:
			m.SweepNow()
		}
	}
}

// SweepNow immediately closes any expired or idle-disconnected sessions.
func (m *Manager) SweepNow() {
	cfg := m.Config()
	now := m.now()
	idleLimit := time.Duration(cfg.IdleCloseSeconds) * time.Second

	type exp struct {
		id     string
		reason string
	}
	var expired []exp

	m.mu.Lock()
	for id, s := range m.sessions {
		if now.After(s.ExpiresAt) {
			expired = append(expired, exp{id, "ttl_expired"})
			continue
		}
		if s.Status == "waiting" && s.DisconnectedAt != nil && now.Sub(*s.DisconnectedAt) >= idleLimit {
			expired = append(expired, exp{id, "idle_timeout"})
		}
	}
	m.mu.Unlock()

	for _, e := range expired {
		_, _ = m.closeSession(e.id, e.reason, false)
	}
}

// Attach connects a paired iPhone WebSocket sink to an active session and starts focused capture.
func (m *Manager) Attach(ctx context.Context, id string, sink StreamSink) error {
	cfg := m.Config()
	if !cfg.Enabled {
		return ErrDisabled
	}
	m.SweepNow()

	var (
		prevSink   StreamSink
		prevCancel context.CancelFunc
		sess       *Session
	)
	m.mu.Lock()
	s, ok := m.sessions[id]
	if !ok || s.Status == "closed" {
		m.mu.Unlock()
		return ErrSessionGone
	}
	if m.active != nil {
		prevSink = m.active.sink
		prevCancel = m.active.cancelPoll
		m.active = nil
	}
	s.Status = "connected"
	s.DisconnectedAt = nil
	sess = s
	pollCtx, cancelPoll := context.WithCancel(context.Background())
	state := &activeStreamState{
		sessionID:   id,
		sink:        sink,
		chromeTop:   140,
		innerWidth:  1280,
		innerHeight: 800,
		viewMode:    "fit",
		cancelPoll:  cancelPoll,
	}
	m.active = state
	m.mu.Unlock()

	if prevCancel != nil {
		prevCancel()
	}
	if prevSink != nil {
		prevSink.SendEvent(map[string]any{"event": "superseded"})
		prevSink.Close("superseded")
		_ = m.driver.Stop()
	}

	sink.SendEvent(map[string]any{
		"event":      "status",
		"status":     "connecting",
		"title":      sess.Title,
		"expires_at": sess.ExpiresAt.UTC().Format(time.RFC3339),
	})

	ins := m.getInspector()
	info, err := m.ensureTabVisible(ctx, ins, sess)
	if err != nil {
		sink.SendEvent(map[string]any{"event": "error", "message": err.Error()})
		return err
	}

	chromeTop := math.Max(0, info.OuterHeight-info.InnerHeight)
	initialCrop := clampCrop(
		Rect{X: info.Rect.X, Y: chromeTop + info.Rect.Y, Width: info.Rect.Width, Height: info.Rect.Height},
		chromeTop, info.InnerWidth, info.InnerHeight,
	)

	m.mu.Lock()
	if sess.InitialURL == "" {
		sess.InitialURL = info.URL
	}
	if m.active != state {
		m.mu.Unlock()
		cancelPoll()
		return ErrSessionGone
	}
	state.chromeTop = chromeTop
	state.innerWidth = info.InnerWidth
	state.innerHeight = info.InnerHeight
	state.windowFrame = Rect{X: info.ScreenX, Y: info.ScreenY, Width: info.OuterWidth, Height: info.OuterHeight}
	state.titleHint = info.Title
	state.tabURL = info.URL
	state.crop = initialCrop
	state.baseCrop = initialCrop
	m.mu.Unlock()

	if err := m.driver.Send(map[string]any{
		"op":          "start",
		"rectHint":    state.windowFrame,
		"titleHint":   info.Title,
		"crop":        initialCrop,
		"fps":         DefaultFPS,
		"quality":     DefaultQuality,
		"raise":       true,
		"watchSheets": cfg.WatchSheets,
	}); err != nil {
		sink.SendEvent(map[string]any{"event": "error", "message": err.Error()})
		return err
	}

	prefKbd := sess.KeyboardMode
	if prefKbd == "auto" {
		if info.PagePrefersNumeric {
			prefKbd = "numeric"
		} else {
			prefKbd = "text"
		}
	}
	sink.SendEvent(map[string]any{
		"event":         "meta",
		"id":            sess.ID,
		"title":         sess.Title,
		"matched_by":    info.MatchedBy,
		"crop":          initialCrop,
		"view_mode":     state.viewMode,
		"keyboard_mode": prefKbd,
		"expires_at":    sess.ExpiresAt.UTC().Format(time.RFC3339),
		"solved":        info.Solved,
	})

	if info.Solved {
		m.markSolved(sess.ID, "solved")
	}

	go m.pollLoop(pollCtx, state, sess)
	return nil
}

// Detach disconnects a client sink and stops screen capture immediately.
func (m *Manager) Detach(id string, sink StreamSink) {
	var (
		cancel     context.CancelFunc
		stopDriver bool
	)
	m.mu.Lock()
	if m.active != nil && m.active.sessionID == id && m.active.sink == sink {
		cancel = m.active.cancelPoll
		m.active = nil
		stopDriver = true
	}
	if s, ok := m.sessions[id]; ok && s.Status == "connected" {
		now := m.now()
		s.Status = "waiting"
		s.DisconnectedAt = &now
	}
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if stopDriver {
		_ = m.driver.Stop()
	}
}

// HandleInput processes a JSON input command from the authenticated iPhone WebSocket.
func (m *Manager) HandleInput(ctx context.Context, id string, sink StreamSink, msg map[string]any) {
	op, _ := msg["op"].(string)
	if op == "done" {
		_, _ = m.MarkDone(id)
		return
	}

	m.mu.Lock()
	state := m.active
	sess := m.sessions[id]
	if state == nil || state.sessionID != id || state.sink != sink || sess == nil || sess.Status == "closed" {
		m.mu.Unlock()
		return
	}
	switch op {
	case "move":
		x, y := normToScreen(state, asFloat(msg["u"]), asFloat(msg["v"]))
		m.mu.Unlock()
		_ = m.driver.Send(map[string]any{"op": "move", "x": x, "y": y})
	case "down":
		state.dragging = true
		sess.Interactions++
		x, y := normToScreen(state, asFloat(msg["u"]), asFloat(msg["v"]))
		btn, _ := msg["button"].(string)
		if btn == "" {
			btn = "left"
		}
		m.mu.Unlock()
		_ = m.driver.Send(map[string]any{"op": "down", "x": x, "y": y, "button": btn})
	case "drag":
		x, y := normToScreen(state, asFloat(msg["u"]), asFloat(msg["v"]))
		m.mu.Unlock()
		_ = m.driver.Send(map[string]any{"op": "drag", "x": x, "y": y})
	case "up":
		state.dragging = false
		x, y := normToScreen(state, asFloat(msg["u"]), asFloat(msg["v"]))
		btn, _ := msg["button"].(string)
		if btn == "" {
			btn = "left"
		}
		sheetOpen := state.sheetCrop != nil
		pageID := sess.PageID
		kbdSetting := sess.KeyboardMode
		m.mu.Unlock()
		_ = m.driver.Send(map[string]any{"op": "up", "x": x, "y": y, "button": btn})
		if !sheetOpen {
			go m.checkActiveInputAfterTap(id, sink, pageID, kbdSetting)
		}
	case "wheel":
		x, y := normToScreen(state, asFloatDef(msg["u"], 0.5), asFloatDef(msg["v"], 0.5))
		dx, dy := asFloat(msg["dx"]), asFloat(msg["dy"])
		m.mu.Unlock()
		_ = m.driver.Send(map[string]any{"op": "wheel", "x": x, "y": y, "dx": dx, "dy": dy})
	case "text":
		val, _ := msg["value"].(string)
		if len(val) == 0 || len(val) > 256 {
			m.mu.Unlock()
			return
		}
		sess.Interactions++
		sheetOpen := state.sheetCrop != nil
		titleHint := state.titleHint
		m.mu.Unlock()
		if !sheetOpen {
			_ = m.driver.Send(map[string]any{"op": "focus", "titleHint": titleHint})
		}
		_ = m.driver.Send(map[string]any{"op": "text", "value": val})
	case "key":
		name, _ := msg["name"].(string)
		if name == "" {
			m.mu.Unlock()
			return
		}
		sess.Interactions++
		sheetOpen := state.sheetCrop != nil
		titleHint := state.titleHint
		mods := asStringSlice(msg["modifiers"])
		m.mu.Unlock()
		if !sheetOpen {
			_ = m.driver.Send(map[string]any{"op": "focus", "titleHint": titleHint})
		}
		_ = m.driver.Send(map[string]any{"op": "key", "name": name, "modifiers": mods})
	case "cropAdjust":
		// Strictly scoped to Fit or Wide (never unrestricted full-desktop exposure).
		mode, _ := msg["mode"].(string)
		next := state.baseCrop
		if mode == "wide" || mode == "expand" {
			state.viewMode = "wide"
			padX := math.Round(state.baseCrop.Width * 0.35)
			padY := math.Round(state.baseCrop.Height * 0.35)
			next = Rect{
				X:      state.baseCrop.X - padX,
				Y:      state.baseCrop.Y - padY,
				Width:  state.baseCrop.Width + padX*2,
				Height: state.baseCrop.Height + padY*2,
			}
		} else {
			state.viewMode = "fit"
		}
		clamped := clampCrop(next, state.chromeTop, state.innerWidth, state.innerHeight)
		state.crop = clamped
		viewMode := state.viewMode
		m.mu.Unlock()
		_ = m.driver.Send(map[string]any{"op": "crop", "crop": clamped, "fps": DefaultFPS, "quality": DefaultQuality})
		sink.SendEvent(map[string]any{"event": "crop", "crop": clamped, "view_mode": viewMode})
	case "recenter":
		pageID := sess.PageID
		sel := sess.Selector
		pad := sess.Padding
		doneSel := sess.DoneSelector
		m.mu.Unlock()
		go m.recenter(ctx, id, sink, pageID, sel, pad, doneSel)
	default:
		m.mu.Unlock()
	}
}

func (m *Manager) checkActiveInputAfterTap(id string, sink StreamSink, pageID int, kbdSetting string) {
	time.Sleep(140 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	info, err := m.getInspector().DetectActiveInput(ctx, pageID)
	if err != nil || info == nil || !info.IsInput {
		return
	}
	m.mu.Lock()
	stillActive := m.active != nil && m.active.sessionID == id && m.active.sink == sink && !m.active.dragging && m.active.sheetCrop == nil
	m.mu.Unlock()
	if !stillActive {
		return
	}
	mode := info.Mode
	if kbdSetting == "numeric" || kbdSetting == "text" {
		mode = kbdSetting
	}
	sink.SendEvent(map[string]any{"event": "inputHint", "mode": mode, "is_input": true, "auto_open": true})
}

func (m *Manager) recenter(ctx context.Context, id string, sink StreamSink, pageID int, sel string, pad int, doneSel string) {
	ins := m.getInspector()
	tmpSess := &Session{
		SessionSummary: SessionSummary{PageID: pageID},
		Selector:       sel,
		Padding:        pad,
		DoneSelector:   doneSel,
	}
	info, err := m.ensureTabVisible(ctx, ins, tmpSess)
	if err != nil || info == nil {
		return
	}
	chromeTop := math.Max(0, info.OuterHeight-info.InnerHeight)
	next := clampCrop(
		Rect{X: info.Rect.X, Y: chromeTop + info.Rect.Y, Width: info.Rect.Width, Height: info.Rect.Height},
		chromeTop, info.InnerWidth, info.InnerHeight,
	)
	m.mu.Lock()
	if m.active == nil || m.active.sessionID != id || m.active.sink != sink {
		m.mu.Unlock()
		return
	}
	m.active.chromeTop = chromeTop
	m.active.innerWidth = info.InnerWidth
	m.active.innerHeight = info.InnerHeight
	m.active.windowFrame = Rect{X: info.ScreenX, Y: info.ScreenY, Width: info.OuterWidth, Height: info.OuterHeight}
	m.active.titleHint = info.Title
	m.active.tabURL = info.URL
	m.active.crop = next
	m.active.baseCrop = next
	m.active.viewMode = "fit"
	m.mu.Unlock()
	_ = m.driver.Send(map[string]any{"op": "focus", "titleHint": info.Title})
	_ = m.driver.Send(map[string]any{"op": "crop", "crop": next, "fps": DefaultFPS, "quality": DefaultQuality})
	sink.SendEvent(map[string]any{"event": "crop", "crop": next, "view_mode": "fit"})
}

func (m *Manager) pollLoop(ctx context.Context, state *activeStreamState, sess *Session) {
	t := time.NewTicker(1500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.mu.Lock()
			ok := m.active == state && !state.dragging
			sheetOpen := state.sheetCrop != nil
			viewMode := state.viewMode
			curCrop := state.crop
			m.mu.Unlock()
			if !ok {
				continue
			}
			pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			ins := m.getInspector()
			cur, err := ins.InspectPage(pctx, sess.PageID, sess.Selector, sess.Padding, sess.DoneSelector)
			if err == nil && cur != nil && !sheetOpen && cur.Hidden {
				// Another tab took focus in this Chrome window while Browser Gate is active.
				// Immediately re-select the target tab and re-raise its window.
				if focuser, hasFocuser := ins.(TabFocuser); hasFocuser {
					_ = focuser.FocusTab(pctx, cur.URL, cur.Title)
				}
				_ = ins.SelectPage(pctx, sess.PageID)
				_ = m.driver.Send(map[string]any{"op": "focus", "titleHint": cur.Title})
				if refreshed, rerr := ins.InspectPage(pctx, sess.PageID, sess.Selector, sess.Padding, sess.DoneSelector); rerr == nil && refreshed != nil {
					cur = refreshed
				}
			}
			cancel()
			if err != nil || cur == nil {
				continue
			}
			m.mu.Lock()
			if m.active == state {
				if cur.Title != "" {
					state.titleHint = cur.Title
				}
				if cur.URL != "" {
					state.tabURL = cur.URL
				}
			}
			m.mu.Unlock()
			navigated := sess.DoneOnNavigate && sess.InitialURL != "" && cur.URL != sess.InitialURL
			if cur.Solved || navigated {
				reason := "solved"
				if navigated && !cur.Solved {
					reason = "navigated"
				}
				m.markSolved(sess.ID, reason)
				return
			}
			if !sheetOpen && viewMode == "fit" {
				cTop := math.Max(0, cur.OuterHeight-cur.InnerHeight)
				nextCrop := clampCrop(
					Rect{X: cur.Rect.X, Y: cTop + cur.Rect.Y, Width: cur.Rect.Width, Height: cur.Rect.Height},
					cTop, cur.InnerWidth, cur.InnerHeight,
				)
				if math.Abs(nextCrop.X-curCrop.X) > 24 || math.Abs(nextCrop.Y-curCrop.Y) > 24 ||
					math.Abs(nextCrop.Width-curCrop.Width) > 24 || math.Abs(nextCrop.Height-curCrop.Height) > 24 {
					m.mu.Lock()
					if m.active == state {
						state.crop = nextCrop
						state.baseCrop = nextCrop
					}
					m.mu.Unlock()
					_ = m.driver.Send(map[string]any{"op": "crop", "crop": nextCrop, "fps": DefaultFPS, "quality": DefaultQuality})
					state.sink.SendEvent(map[string]any{"event": "crop", "crop": nextCrop, "view_mode": "fit"})
				}
			}
		}
	}
}

func (m *Manager) handleDriverFrame(jpeg []byte) {
	m.mu.Lock()
	var sink StreamSink
	if m.active != nil {
		sink = m.active.sink
	}
	m.mu.Unlock()
	if sink != nil {
		sink.SendFrame(jpeg)
	}
}

func (m *Manager) handleDriverEvent(msg map[string]any) {
	ev, _ := msg["event"].(string)
	m.mu.Lock()
	state := m.active
	if state == nil {
		m.mu.Unlock()
		return
	}
	sink := state.sink
	switch ev {
	case "started":
		if wf, ok := parseRect(msg["windowFrame"]); ok {
			state.windowFrame = wf
		}
		if cr, ok := parseRect(msg["crop"]); ok {
			state.crop = cr
		}
		m.mu.Unlock()
		sink.SendEvent(map[string]any{"event": "ready", "crop": state.crop, "out_width": msg["outWidth"], "out_height": msg["outHeight"]})
	case "sheet":
		active, _ := msg["active"].(bool)
		app, _ := msg["app"].(string)
		if active {
			if sr, ok := parseRect(msg["screenCrop"]); ok {
				state.sheetCrop = &sr
				state.sheetApp = app
			}
		} else {
			state.sheetCrop = nil
			state.sheetApp = ""
			if cr, ok := parseRect(msg["crop"]); ok {
				state.crop = cr
			}
		}
		m.mu.Unlock()
		sink.SendEvent(map[string]any{"event": "sheet", "active": active, "app": app})
	case "cropped":
		if cr, ok := parseRect(msg["crop"]); ok {
			state.crop = cr
		}
		vm := state.viewMode
		m.mu.Unlock()
		sink.SendEvent(map[string]any{"event": "crop", "crop": state.crop, "view_mode": vm})
	case "error":
		m.mu.Unlock()
		sink.SendEvent(map[string]any{"event": "error", "message": msg["message"]})
	default:
		m.mu.Unlock()
	}
}

func clampCrop(c Rect, chromeTop, innerW, innerH float64) Rect {
	if innerW < 160 {
		innerW = 160
	}
	if innerH < 120 {
		innerH = 120
	}
	w := math.Max(160, math.Min(innerW, math.Round(c.Width)))
	h := math.Max(120, math.Min(innerH, math.Round(c.Height)))
	x := math.Max(0, math.Min(innerW-w, math.Round(c.X)))
	y := math.Max(chromeTop, math.Min(chromeTop+innerH-h, math.Round(c.Y)))
	return Rect{X: x, Y: y, Width: w, Height: h}
}

func normToScreen(st *activeStreamState, u, v float64) (float64, float64) {
	cu := math.Max(0, math.Min(1, u))
	cv := math.Max(0, math.Min(1, v))
	if st.sheetCrop != nil {
		return st.sheetCrop.X + cu*st.sheetCrop.Width, st.sheetCrop.Y + cv*st.sheetCrop.Height
	}
	return st.windowFrame.X + st.crop.X + cu*st.crop.Width, st.windowFrame.Y + st.crop.Y + cv*st.crop.Height
}

func parseRect(raw any) (Rect, bool) {
	m, ok := raw.(map[string]any)
	if !ok {
		return Rect{}, false
	}
	return Rect{
		X:      asFloat(m["x"]),
		Y:      asFloat(m["y"]),
		Width:  asFloat(m["width"]),
		Height: asFloat(m["height"]),
	}, true
}

func asFloat(v any) float64 {
	if f, ok := v.(float64); ok {
		return f
	}
	return 0
}

func asFloatDef(v any, def float64) float64 {
	if f, ok := v.(float64); ok {
		return f
	}
	return def
}

func asStringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}
