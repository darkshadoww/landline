package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/delty/landline/internal/browsergate"
	"github.com/delty/landline/internal/store"
	"github.com/delty/landline/internal/threads"
)

func (s *Server) browserGate() *browsergate.Manager {
	s.browserGateMu.Lock()
	defer s.browserGateMu.Unlock()
	if s.browserGateMgr == nil {
		mgr := browsergate.NewManager(s.S, nil, nil)
		mgr.Now = s.now
		mgr.OnComplete = s.onBrowserGateComplete
		s.browserGateMgr = mgr
	}
	return s.browserGateMgr
}

// SetBrowserGateManager lets tests inject a Manager backed by fake Driver and Inspector.
func (s *Server) SetBrowserGateManager(mgr *browsergate.Manager) {
	s.browserGateMu.Lock()
	if mgr != nil {
		if mgr.Now == nil {
			mgr.Now = s.now
		}
		if mgr.OnComplete == nil {
			mgr.OnComplete = s.onBrowserGateComplete
		}
	}
	s.browserGateMgr = mgr
	s.browserGateMu.Unlock()
}

func (s *Server) browserGateRoutes(mux *http.ServeMux) {
	// Strictly loopback-only admin routes (blocked over public ingress by guard + localAdmin).
	mux.HandleFunc("/v1/browser-gate/config", s.localAdmin(s.browserGateConfigAdmin))
	mux.HandleFunc("/v1/browser-gate/sessions", s.localAdmin(s.browserGateSessionsAdmin))
	mux.HandleFunc("/v1/browser-gate/sessions/", s.localAdmin(s.browserGateSessionOneAdmin))

	// Authenticated iPhone routes under /v1/voice/gate/* (allowed over public ingress ONLY with paired Bearer token via voiceAuth).
	mux.HandleFunc("/v1/voice/gate/config", s.voiceAuth(s.voiceGateConfig))
	mux.HandleFunc("/v1/voice/gate/sessions", s.voiceAuth(s.voiceGateSessions))
	mux.HandleFunc("/v1/voice/gate/sessions/", s.voiceAuth(s.voiceGateSessionAction))
	mux.HandleFunc("/v1/voice/gate/stream", s.voiceAuth(s.voiceGateStream))
}

func (s *Server) onBrowserGateComplete(sess browsergate.SessionSummary, cb browsergate.Callback, reason string) {
	harness := normalizeNotifyHarness(cb.Harness)
	threadID := strings.TrimSpace(cb.ThreadID)
	if harness == "" || threadID == "" {
		return
	}
	title := "Browser Gate done: " + sess.Title
	msg := strings.TrimSpace(cb.Message)
	if msg == "" {
		msg = fmt.Sprintf("Human verification completed (%s) for %q on Chrome tab %d. Resume your work.", reason, sess.Title, sess.PageID)
	}
	msg = appendCrossAgentGlobalNote(msg)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sendFn := s.SendToThread
	if sendFn == nil {
		sendFn = threads.Send
	}
	res, err := sendFn(ctx, harness, threadID, title, msg)
	if err != nil {
		s.S.Log("warn", "browser_gate", "callback failed", map[string]any{"session": sess.ID, "harness": harness, "error": err.Error()})
		return
	}
	s.S.Log("info", "browser_gate", "callback delivered", map[string]any{"session": sess.ID, "harness": harness, "reason": reason, "ok": res != nil && res.OK})
}

func (s *Server) browserGateSummary(ctx context.Context) map[string]any {
	mgr := s.browserGate()
	cfg := mgr.Config()
	active := mgr.ListActive()
	return map[string]any{
		"enabled":         cfg.Enabled,
		"default_ttl_sec": cfg.DefaultTTLSeconds,
		"active_sessions": active,
		"active_count":    len(active),
		"permissions":     mgr.Permissions(ctx),
	}
}

// ---- Loopback Admin Handlers ----

func (s *Server) browserGateConfigAdmin(w http.ResponseWriter, r *http.Request) {
	mgr := s.browserGate()
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]any{
			"ok":          true,
			"config":      mgr.Config(),
			"permissions": mgr.Permissions(r.Context()),
			"sessions":    mgr.ListActive(),
		})
	case http.MethodPut, http.MethodPost:
		cur := mgr.Config()
		body, _ := io.ReadAll(io.LimitReader(r.Body, 32<<10))
		var in map[string]any
		if json.Unmarshal(body, &in) != nil {
			fail(w, 400, "body is not valid JSON", "send JSON config fields")
			return
		}
		if v, ok := in["enabled"]; ok {
			cur.Enabled = asBool(v)
		}
		if v, ok := in["default_ttl_seconds"]; ok {
			cur.DefaultTTLSeconds = int(asInt(v))
		}
		if v, ok := in["idle_close_seconds"]; ok {
			cur.IdleCloseSeconds = int(asInt(v))
		}
		if v, ok := in["solved_close_seconds"]; ok {
			cur.SolvedCloseSeconds = int(asInt(v))
		}
		if v, ok := in["watch_sheets"]; ok {
			cur.WatchSheets = asBool(v)
		}
		if v, ok := in["notify_phone"]; ok {
			cur.NotifyPhone = asBool(v)
		}
		if v, ok := in["cdp_mux_url"]; ok {
			cur.CDPMuxURL = asStr(v)
		}
		saved := mgr.SaveConfig(cur)
		s.S.Log("info", "browser_gate", "config updated", map[string]any{"enabled": saved.Enabled, "ttl": saved.DefaultTTLSeconds})
		writeJSON(w, 200, map[string]any{
			"ok":          true,
			"config":      saved,
			"permissions": mgr.Permissions(r.Context()),
			"sessions":    mgr.ListActive(),
		})
	default:
		fail(w, 405, "use GET or PUT", "")
	}
}

func (s *Server) browserGateSessionsAdmin(w http.ResponseWriter, r *http.Request) {
	mgr := s.browserGate()
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]any{
			"ok":       true,
			"enabled":  mgr.Config().Enabled,
			"sessions": mgr.ListActive(),
		})
	case http.MethodPost:
		body, _ := io.ReadAll(io.LimitReader(r.Body, 32<<10))
		var in struct {
			browsergate.CreateRequest
			Notify        bool   `json:"notify"`
			NotifyTitle   string `json:"notify_title"`
			NotifyMessage string `json:"notify_message"`
		}
		if err := json.Unmarshal(body, &in); err != nil {
			fail(w, 400, "body is not valid JSON", "send page_id and optional title/selector/callback")
			return
		}
		out, err := s.openBrowserGateSession("admin", in.CreateRequest, in.Notify, in.NotifyTitle, in.NotifyMessage)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 201, out)
	default:
		fail(w, 405, "use GET or POST", "")
	}
}

func (s *Server) browserGateSessionOneAdmin(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/browser-gate/sessions/")
	id = strings.Trim(id, "/")
	if id == "" || strings.Contains(id, "/") {
		fail(w, 404, "session not found", "")
		return
	}
	mgr := s.browserGate()
	switch r.Method {
	case http.MethodGet:
		sum, ok := mgr.Get(id)
		if !ok {
			fail(w, 404, "session not found", "")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "session": sum})
	case http.MethodDelete:
		sum, err := mgr.Close(id, "revoked_by_owner")
		if err != nil {
			fail(w, 404, "session not found", "")
			return
		}
		s.S.Log("info", "browser_gate", "session revoked", map[string]any{"session": id})
		writeJSON(w, 200, map[string]any{"ok": true, "session": sum})
	default:
		fail(w, 405, "use GET or DELETE", "")
	}
}

// ---- Authenticated iPhone Handlers (/v1/voice/gate/*) ----

func (s *Server) voiceGateConfig(w http.ResponseWriter, r *http.Request, c *caller) {
	mgr := s.browserGate()
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, map[string]any{
			"ok":          true,
			"config":      mgr.Config(),
			"permissions": mgr.Permissions(r.Context()),
			"sessions":    mgr.ListActive(),
		})
	case http.MethodPut, http.MethodPost:
		cur := mgr.Config()
		body, _ := io.ReadAll(io.LimitReader(r.Body, 16<<10))
		var in map[string]any
		if json.Unmarshal(body, &in) != nil {
			fail(w, 400, "body is not valid JSON", "")
			return
		}
		if v, ok := in["enabled"]; ok {
			cur.Enabled = asBool(v)
		}
		if v, ok := in["default_ttl_seconds"]; ok {
			cur.DefaultTTLSeconds = int(asInt(v))
		}
		saved := mgr.SaveConfig(cur)
		s.S.Log("info", "browser_gate", "config updated from phone", map[string]any{"enabled": saved.Enabled})
		writeJSON(w, 200, map[string]any{
			"ok":          true,
			"config":      saved,
			"permissions": mgr.Permissions(r.Context()),
			"sessions":    mgr.ListActive(),
		})
	default:
		fail(w, 405, "use GET or PUT", "")
	}
}

func (s *Server) voiceGateSessions(w http.ResponseWriter, r *http.Request, c *caller) {
	if r.Method != http.MethodGet {
		fail(w, 405, "use GET", "")
		return
	}
	mgr := s.browserGate()
	cfg := mgr.Config()
	writeJSON(w, 200, map[string]any{
		"ok":       true,
		"enabled":  cfg.Enabled,
		"sessions": mgr.ListActive(),
	})
}

func (s *Server) voiceGateSessionAction(w http.ResponseWriter, r *http.Request, c *caller) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/voice/gate/sessions/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		fail(w, 404, "session not found", "")
		return
	}
	id := parts[0]
	mgr := s.browserGate()
	if !mgr.Config().Enabled {
		fail(w, 403, "Browser Gate is disabled", "enable Browser Gate in Landline Settings")
		return
	}
	if len(parts) == 2 && parts[1] == "done" && r.Method == http.MethodPost {
		sum, err := mgr.MarkDone(id)
		if err != nil {
			fail(w, 410, "verification session expired or closed", "")
			return
		}
		s.S.Log("info", "browser_gate", "session marked done", map[string]any{"session": id})
		writeJSON(w, 200, map[string]any{"ok": true, "session": sum})
		return
	}
	if len(parts) == 1 && r.Method == http.MethodDelete {
		sum, err := mgr.Close(id, "closed_from_phone")
		if err != nil {
			fail(w, 410, "verification session expired or closed", "")
			return
		}
		s.S.Log("info", "browser_gate", "session closed from phone", map[string]any{"session": id})
		writeJSON(w, 200, map[string]any{"ok": true, "session": sum})
		return
	}
	fail(w, 405, "unsupported method", "")
}

type wsGateSink struct {
	conn    *websocket.Conn
	ctx     context.Context
	cancel  context.CancelFunc
	writeMu sync.Mutex
	closed  bool
}

func (k *wsGateSink) SendFrame(jpeg []byte) {
	k.writeMu.Lock()
	defer k.writeMu.Unlock()
	if k.closed {
		return
	}
	wctx, cancel := context.WithTimeout(k.ctx, 1500*time.Millisecond)
	defer cancel()
	_ = k.conn.Write(wctx, websocket.MessageBinary, jpeg)
}

func (k *wsGateSink) SendEvent(ev map[string]any) {
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	k.writeMu.Lock()
	defer k.writeMu.Unlock()
	if k.closed {
		return
	}
	wctx, cancel := context.WithTimeout(k.ctx, 2*time.Second)
	defer cancel()
	_ = k.conn.Write(wctx, websocket.MessageText, b)
}

func (k *wsGateSink) Close(reason string) {
	k.writeMu.Lock()
	already := k.closed
	k.closed = true
	k.writeMu.Unlock()
	if !already {
		k.cancel()
		go func() {
			_ = k.conn.Close(websocket.StatusNormalClosure, reason)
		}()
	}
}

func (s *Server) voiceGateStream(w http.ResponseWriter, r *http.Request, c *caller) {
	mgr := s.browserGate()
	if !mgr.Config().Enabled {
		fail(w, 403, "Browser Gate is disabled", "enable Browser Gate in Landline Settings")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		fail(w, 400, "missing id query parameter", "pass ?id=<session_id>")
		return
	}
	if _, err := mgr.GetActive(id); err != nil {
		fail(w, 410, "verification session expired or closed", "")
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // mobile client authenticates with Bearer header, never cookies
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 << 10)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	sink := &wsGateSink{conn: conn, ctx: ctx, cancel: cancel}

	if err := mgr.Attach(ctx, id, sink); err != nil {
		sink.SendEvent(map[string]any{"event": "error", "message": err.Error()})
		return
	}
	defer mgr.Detach(id, sink)

	s.S.Log("info", "browser_gate", "phone stream connected", map[string]any{"session": id})
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg map[string]any
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		mgr.HandleInput(ctx, id, sink, msg)
	}
}

// ---- Shared session creation + Landline app deep-link notification ----

func (s *Server) openBrowserGateSession(agentID string, req browsergate.CreateRequest, notify bool, notifyTitle, notifyMsg string) (map[string]any, error) {
	mgr := s.browserGate()
	cfg := mgr.Config()
	if !cfg.Enabled {
		return nil, &apiErr{403, "browser_gate_disabled", "Browser Gate is disabled", "enable Browser Gate in Landline Settings (or run: landline browser-gate enable)", false}
	}
	sum, err := mgr.Create(req)
	if err != nil {
		if errors.Is(err, browsergate.ErrInvalidRequest) {
			return nil, &apiErr{400, "invalid_request", "page_id must be a positive integer", "pass Chrome page_id from list_pages", false}
		}
		return nil, err
	}
	deepLink := "landline://gate?id=" + sum.ID
	var notifyOut map[string]any
	if notify && cfg.NotifyPhone {
		title := strings.TrimSpace(notifyTitle)
		if title == "" {
			title = "Verification needed: " + sum.Title
		}
		msg := strings.TrimSpace(notifyMsg)
		if msg == "" {
			msg = fmt.Sprintf("%s needs your input on your Mac browser. Tap to open in Landline.", sum.Title)
		}
		// Security invariant: click_url is ONLY the opaque landline://gate?id=<id> deep link.
		// Never include server hostnames, web URLs, or bearer tokens in alert payloads.
		notifyOut, _ = s.notifyUserReq(notifyRequest{
			AgentID:          agentID,
			Title:            title,
			Message:          msg,
			Priority:         "high",
			ClickURL:         deepLink,
			BypassQuietHours: true,
			PreferIOSPush:    true,
		})
	}
	s.S.Log("info", "browser_gate", "session opened", map[string]any{
		"session":  sum.ID,
		"page_id":  sum.PageID,
		"ttl_sec":  int(sum.ExpiresAt.Sub(sum.CreatedAt).Seconds()),
		"callback": req.Callback != nil && req.Callback.ThreadID != "",
	})
	return map[string]any{
		"ok":         true,
		"session":    sum,
		"deep_link":  deepLink,
		"notified":   notifyOut,
		"expires_at": sum.ExpiresAt.UTC().Format(time.RFC3339),
	}, nil
}

// ---- MCP Tools (available to local agent threads across Codex, Claude Code, Antigravity) ----

func (s *Server) browserGateTools() []toolBase {
	return []toolBase{
		{
			Name: "browser_gate_open",
			Description: "Hand off a focused CAPTCHA, Cloudflare challenge, human-only 2FA/PIN prompt, or macOS Passkey sheet on a local Chrome tab to the user's authenticated Landline iOS app. " +
				"No unauthenticated web link is created: the user completes it inside Landline using their paired device token, and the session automatically closes when solved, marked Done, idle, or expired (default 5 min TTL). " +
				"Pass your own harness and thread_id so Landline automatically wakes this thread via thread_send once verification completes — do not poll in a loop.",
			Schema: obj(map[string]any{
				"page_id":          num("Chrome tab pageId from chrome-devtools list_pages"),
				"title":            str("Short, sanitized label shown in the Landline iOS header (max 80 chars; no secrets)"),
				"selector":         str("Optional CSS selector of the challenge widget; omit to auto-detect CAPTCHAs, OTP inputs, and extension popups"),
				"keyboard_mode":    str("Optional: auto (default), numeric (forces iOS number pad for PIN/OTP), or text"),
				"done_selector":    str("Optional CSS selector whose appearance marks the challenge solved"),
				"done_on_navigate": map[string]any{"type": "boolean", "description": "Optional: mark solved and auto-close when the tab navigates to a new URL"},
				"ttl_seconds":      num("Optional session TTL in seconds (60..900, defaults to Settings value of 300s)"),
				"harness":          str("Originating thread harness for resume callback: codex, claude-code, antigravity-app, or antigravity-cli"),
				"thread_id":        str("Originating thread UUID for resume callback"),
				"notify":           map[string]any{"type": "boolean", "description": "Send a Landline deep-link alert (landline://gate?id=...) to the user (default true)"},
				"notify_message":   str("Optional sanitized 1-2 sentence explanation of what needs verification"),
			}, "page_id", "title"),
			ReadOnly: false,
			Scope:    "events:read",
			Run: func(a *store.Agent, args map[string]any) (any, error) {
				req := browsergate.CreateRequest{
					PageID:         int(asInt(args["page_id"])),
					Title:          asStr(args["title"]),
					Selector:       asStr(args["selector"]),
					DoneSelector:   asStr(args["done_selector"]),
					DoneOnNavigate: asBool(args["done_on_navigate"]),
					KeyboardMode:   asStr(args["keyboard_mode"]),
					TTLSeconds:     int(asInt(args["ttl_seconds"])),
				}
				h := asStr(args["harness"])
				tid := asStr(args["thread_id"])
				if h == "" && tid != "" {
					h = a.Kind
				}
				if h != "" && tid != "" {
					req.Callback = &browsergate.Callback{Harness: h, ThreadID: tid}
				}
				notify := true
				if v, exists := args["notify"]; exists && v != nil {
					notify = asBool(v)
				}
				return s.openBrowserGateSession(a.ID, req, notify, "", asStr(args["notify_message"]))
			},
		},
		{
			Name:        "browser_gate_status",
			Description: "Inspect the status of a Browser Gate verification session (waiting, connected, solved, or closed) and whether the resume callback was sent.",
			Schema:      obj(map[string]any{"id": str("Session id returned by browser_gate_open (bg_...)")}, "id"),
			ReadOnly:    true,
			Scope:       "events:read",
			Run: func(a *store.Agent, args map[string]any) (any, error) {
				id := asStr(args["id"])
				sum, ok := s.browserGate().Get(id)
				if !ok {
					return nil, &apiErr{404, "not_found", "session not found", "check the session id from browser_gate_open", false}
				}
				return map[string]any{"ok": true, "session": sum}, nil
			},
		},
		{
			Name:        "browser_gate_close",
			Description: "Immediately revoke and close an active Browser Gate verification session and stop screen capture.",
			Schema:      obj(map[string]any{"id": str("Session id returned by browser_gate_open (bg_...)")}, "id"),
			ReadOnly:    false,
			Scope:       "events:read",
			Run: func(a *store.Agent, args map[string]any) (any, error) {
				id := asStr(args["id"])
				sum, err := s.browserGate().Close(id, "closed_by_agent")
				if err != nil {
					return nil, &apiErr{404, "not_found", "session not found", "", false}
				}
				return map[string]any{"ok": true, "session": sum}, nil
			},
		},
	}
}

// Helper for parsing query/int params cleanly.
func parseIntParam(raw string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
		return v
	}
	return def
}
