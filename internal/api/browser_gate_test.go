package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/delty/landline/internal/browsergate"
	"github.com/delty/landline/internal/store"
	"github.com/delty/landline/internal/threads"
)

type fakeGateDriver struct {
	mu      sync.Mutex
	cmds    []map[string]any
	stopped int
	onFrame func([]byte)
	onEvent func(map[string]any)
}

func (f *fakeGateDriver) Send(cmd map[string]any) error {
	f.mu.Lock()
	f.cmds = append(f.cmds, cmd)
	onEvent := f.onEvent
	onFrame := f.onFrame
	f.mu.Unlock()
	if op, _ := cmd["op"].(string); op == "start" {
		if onEvent != nil {
			onEvent(map[string]any{
				"event":       "started",
				"windowFrame": map[string]any{"x": 100.0, "y": 100.0, "width": 1200.0, "height": 900.0},
				"crop":        cmd["crop"],
				"outWidth":    800,
				"outHeight":   600,
			})
		}
		if onFrame != nil {
			onFrame([]byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10})
		}
	}
	return nil
}

func (f *fakeGateDriver) Stop() error {
	f.mu.Lock()
	f.stopped++
	f.mu.Unlock()
	return nil
}

func (f *fakeGateDriver) SetHandlers(onFrame func([]byte), onEvent func(map[string]any)) {
	f.mu.Lock()
	f.onFrame = onFrame
	f.onEvent = onEvent
	f.mu.Unlock()
}

func (f *fakeGateDriver) Permissions(ctx context.Context) browsergate.Permissions {
	return browsergate.Permissions{DriverFound: true, ScreenRecording: true, Accessibility: true}
}

func (f *fakeGateDriver) RequestPermission(ctx context.Context, perm string) (bool, bool, error) {
	return true, true, nil
}

type fakeGateInspector struct {
	mu          sync.Mutex
	solved      bool
	preferNum   bool
	activeInput browsergate.ActiveInputInfo
}

func (f *fakeGateInspector) SelectPage(ctx context.Context, pageID int) error { return nil }

func (f *fakeGateInspector) InspectPage(ctx context.Context, pageID int, selector string, padding int, doneSelector string) (*browsergate.PageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &browsergate.PageInfo{
		ScreenX:            100,
		ScreenY:            100,
		OuterWidth:         1200,
		OuterHeight:        900,
		InnerWidth:         1200,
		InnerHeight:        760,
		DPR:                2,
		Title:              "Verification Page",
		URL:                "https://example.com/verify",
		MatchedBy:          "selector",
		Rect:               browsergate.Rect{X: 350, Y: 180, Width: 400, Height: 300},
		ActiveInput:        f.activeInput,
		PagePrefersNumeric: f.preferNum,
		Solved:             f.solved,
	}, nil
}

func (f *fakeGateInspector) DetectActiveInput(ctx context.Context, pageID int) (*browsergate.ActiveInputInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := f.activeInput
	return &cp, nil
}

func TestBrowserGateAuthSecurityAndLifecycle(t *testing.T) {
	e := start(t)
	now := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	e.s.Now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	drv := &fakeGateDriver{}
	ins := &fakeGateInspector{preferNum: true, activeInput: browsergate.ActiveInputInfo{IsInput: true, Mode: "numeric"}}
	mgr := browsergate.NewManager(e.s.S, drv, ins)
	mgr.Now = e.s.Now
	e.s.SetBrowserGateManager(mgr)
	defer mgr.Shutdown()

	// Capture thread_send callbacks.
	var cbMu sync.Mutex
	var cbCalls []map[string]string
	cbCh := make(chan struct{}, 4)
	e.s.SendToThread = func(ctx context.Context, harness, threadID, title, message string) (*threads.SendResult, error) {
		cbMu.Lock()
		cbCalls = append(cbCalls, map[string]string{
			"harness":   harness,
			"thread_id": threadID,
			"title":     title,
			"message":   message,
		})
		cbMu.Unlock()
		cbCh <- struct{}{}
		return &threads.SendResult{OK: true, Harness: harness, ThreadID: threadID, Status: "delivered"}, nil
	}

	// Create paired iPhone token and a local agent token.
	phoneTok := "llv_test_phone_token_1234567890"
	e.s.S.SaveAgent(store.Agent{ID: "ios-voice", Name: "iPhone", Kind: "ios-voice", Scopes: "events:read"}, store.Hash(phoneTok))
	agentTok := "ll_test_agy_token_1234567890"
	e.s.S.SaveAgent(store.Agent{ID: "antigravity", Name: "Antigravity", Kind: "antigravity", Scopes: "events:read"}, store.Hash(agentTok))
	e.s.S.Set("ingress.url", "https://example.ts.net")

	// 1. Disabled by default: opening a session returns 403.
	code, _, _ := e.do("POST", "/v1/tools/browser_gate_open", agentTok, map[string]any{
		"page_id": 42, "title": "Slider Check", "notify": false,
	}, "X-Landline-Inbox", "1")
	if code != 403 {
		t.Fatalf("expected 403 when browser gate is disabled, got %d", code)
	}

	// 2. Remote request to /v1/browser-gate/config is blocked (404 by guard).
	req := httptest.NewRequest("GET", "https://example.ts.net/v1/browser-gate/config", nil)
	req.Host = "example.ts.net"
	req.Header.Set("X-Forwarded-For", "203.0.113.5")
	req.Header.Set("Authorization", "Bearer "+e.s.Admin)
	rec := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("expected remote /v1/browser-gate/config -> 404, got %d", rec.Code)
	}

	// 3. Unauthenticated remote request to /v1/voice/gate/sessions is rejected (401).
	req2 := httptest.NewRequest("GET", "https://example.ts.net/v1/voice/gate/sessions", nil)
	req2.Host = "example.ts.net"
	req2.Header.Set("X-Forwarded-For", "203.0.113.5")
	rec2 := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != 401 {
		t.Fatalf("expected unauthenticated remote /v1/voice/gate/sessions -> 401, got %d", rec2.Code)
	}

	// 4. Enable via loopback admin API.
	code, cfgResp, _ := e.do("PUT", "/v1/browser-gate/config", e.s.Admin, map[string]any{
		"enabled":             true,
		"default_ttl_seconds": 300,
	})
	if code != 200 || !cfgResp["ok"].(bool) {
		t.Fatalf("enable browser gate failed: %d %v", code, cfgResp)
	}

	// 5. Open a session via MCP tool with callback, verify deep link has NO host/token.
	code, openResp, _ := e.do("POST", "/v1/tools/browser_gate_open", agentTok, map[string]any{
		"page_id":   42,
		"title":     "PIN Verification",
		"harness":   "antigravity-app",
		"thread_id": "thread-abc-123",
		"notify":    false,
	}, "X-Landline-Inbox", "1")
	if code != 200 {
		t.Fatalf("browser_gate_open failed: %d %v", code, openResp)
	}
	sessMap := openResp["session"].(map[string]any)
	sid := sessMap["id"].(string)
	deepLink := openResp["deep_link"].(string)
	if !strings.HasPrefix(deepLink, "landline://gate?id=bg_") || strings.Contains(deepLink, "http") {
		t.Fatalf("unexpected deep link: %q", deepLink)
	}

	// 6. Paired iPhone sees active session over remote ingress + inside /v1/voice/status.
	req3 := httptest.NewRequest("GET", "https://example.ts.net/v1/voice/gate/sessions", nil)
	req3.Host = "example.ts.net"
	req3.Header.Set("X-Forwarded-For", "203.0.113.5")
	req3.Header.Set("Authorization", "Bearer "+phoneTok)
	rec3 := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(rec3, req3)
	if rec3.Code != 200 {
		t.Fatalf("paired iPhone sessions failed: %d %s", rec3.Code, rec3.Body.String())
	}
	var sessList struct {
		Enabled  bool                         `json:"enabled"`
		Sessions []browsergate.SessionSummary `json:"sessions"`
	}
	_ = json.Unmarshal(rec3.Body.Bytes(), &sessList)
	if !sessList.Enabled || len(sessList.Sessions) != 1 || sessList.Sessions[0].ID != sid {
		t.Fatalf("expected 1 active session %s, got %+v", sid, sessList)
	}

	// 7. Authenticated WebSocket stream receives JPEG frame + meta(numeric) + inputHint, then Done hard-closes & fires callback.
	ts := httptest.NewServer(e.s.Handler())
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/voice/gate/stream?id=" + sid
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Unauthenticated WS dial must fail with 401.
	_, badResp, err := websocket.Dial(ctx, wsURL, nil)
	if err == nil || badResp == nil || badResp.StatusCode != 401 {
		t.Fatalf("expected unauthenticated WS dial -> 401, got err=%v resp=%v", err, badResp)
	}

	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + phoneTok}},
	})
	if err != nil {
		t.Fatalf("authenticated WS dial failed: %v", err)
	}
	defer conn.CloseNow()

	gotFrame := false
	gotNumericMeta := false
	for i := 0; i < 6 && (!gotFrame || !gotNumericMeta); i++ {
		typ, data, rerr := conn.Read(ctx)
		if rerr != nil {
			t.Fatalf("ws read failed: %v", rerr)
		}
		if typ == websocket.MessageBinary && len(data) >= 2 && data[0] == 0xff && data[1] == 0xd8 {
			gotFrame = true
		} else if typ == websocket.MessageText {
			var ev map[string]any
			if json.Unmarshal(data, &ev) == nil && ev["event"] == "meta" && ev["keyboard_mode"] == "numeric" {
				gotNumericMeta = true
			}
		}
	}
	if !gotFrame || !gotNumericMeta {
		t.Fatalf("expected binary JPEG frame and numeric meta, got frame=%v numeric=%v", gotFrame, gotNumericMeta)
	}

	// Send Done -> session closes immediately, callback fires once, and reopen fails (410).
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"op":"done"}`)); err != nil {
		t.Fatalf("ws write done failed: %v", err)
	}
	select {
	case <-cbCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for resume callback after done")
	}

	cbMu.Lock()
	cbCount := len(cbCalls)
	cbMu.Unlock()
	if cbCount != 1 {
		t.Fatalf("expected 1 resume callback after done, got %d", cbCount)
	}

	// Reopening closed session must fail with 410 Gone.
	_, goneResp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + phoneTok}},
	})
	if err == nil || goneResp == nil || goneResp.StatusCode != 410 {
		t.Fatalf("expected closed session reopen -> 410, got err=%v resp=%v", err, goneResp)
	}

	// 8. TTL expiration closes & deletes session automatically.
	code, open2, _ := e.do("POST", "/v1/tools/browser_gate_open", agentTok, map[string]any{
		"page_id": 43, "title": "TTL Test", "ttl_seconds": 60, "notify": false,
	}, "X-Landline-Inbox", "1")
	if code != 200 {
		t.Fatalf("open2 failed: %d", code)
	}
	sid2 := open2["session"].(map[string]any)["id"].(string)
	nowMu.Lock()
	now = now.Add(61 * time.Second)
	nowMu.Unlock()
	mgr.SweepNow()
	if _, err := mgr.GetActive(sid2); err != browsergate.ErrSessionGone {
		t.Fatalf("expected expired session %s to be gone, got err=%v", sid2, err)
	}
}
