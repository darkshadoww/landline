package browsergate

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/delty/landline/internal/store"
)

type testDriver struct {
	mu      sync.Mutex
	cmds    []map[string]any
	onFrame func([]byte)
	onEvent func(map[string]any)
}

func (d *testDriver) Send(cmd map[string]any) error {
	d.mu.Lock()
	d.cmds = append(d.cmds, cmd)
	d.mu.Unlock()
	return nil
}
func (d *testDriver) Stop() error { return nil }
func (d *testDriver) SetHandlers(onFrame func([]byte), onEvent func(map[string]any)) {
	d.mu.Lock()
	d.onFrame = onFrame
	d.onEvent = onEvent
	d.mu.Unlock()
}
func (d *testDriver) Permissions(ctx context.Context) Permissions {
	return Permissions{DriverFound: true, ScreenRecording: true, Accessibility: true}
}
func (d *testDriver) RequestPermission(ctx context.Context, perm string) (bool, bool, error) {
	return true, true, nil
}
func (d *testDriver) focusCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, c := range d.cmds {
		if c["op"] == "focus" {
			n++
		}
	}
	return n
}

type testSink struct{}

func (testSink) SendFrame([]byte)       {}
func (testSink) SendEvent(map[string]any) {}
func (testSink) Close(string)           {}

type focusTrackingInspector struct {
	mu          sync.Mutex
	selectCalls int
	focusCalls  int
	hiddenSeq   []bool
	inspectIdx  int
}

func (f *focusTrackingInspector) SelectPage(ctx context.Context, pageID int) error {
	f.mu.Lock()
	f.selectCalls++
	f.mu.Unlock()
	return nil
}

func (f *focusTrackingInspector) FocusTab(ctx context.Context, targetURL, targetTitle string) error {
	f.mu.Lock()
	f.focusCalls++
	f.mu.Unlock()
	return nil
}

func (f *focusTrackingInspector) InspectPage(ctx context.Context, pageID int, selector string, padding int, doneSelector string) (*PageInfo, error) {
	f.mu.Lock()
	hidden := false
	if f.inspectIdx < len(f.hiddenSeq) {
		hidden = f.hiddenSeq[f.inspectIdx]
	}
	f.inspectIdx++
	f.mu.Unlock()
	return &PageInfo{
		ScreenX:     40,
		ScreenY:     80,
		OuterWidth:  1300,
		OuterHeight: 1000,
		InnerWidth:  1300,
		InnerHeight: 900,
		DPR:         2,
		Title:       "Target Verification Tab",
		URL:         "https://example.com/sign-in",
		MatchedBy:   "selector",
		Rect:        Rect{X: 300, Y: 180, Width: 420, Height: 520},
		Hidden:      hidden,
		HasFocus:    !hidden,
	}, nil
}

func (f *focusTrackingInspector) DetectActiveInput(ctx context.Context, pageID int) (*ActiveInputInfo, error) {
	return &ActiveInputInfo{}, nil
}

func TestAttachRetriesFocusWhenTabStartsHidden(t *testing.T) {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	st, err := store.Open()
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.DB.Close()

	drv := &testDriver{}
	// First InspectPage sees the tab still hidden behind another tab; after FocusTab+SelectPage it becomes visible.
	ins := &focusTrackingInspector{hiddenSeq: []bool{true, false}}
	mgr := NewManager(st, drv, ins)
	defer mgr.Shutdown()

	cfg := mgr.Config()
	cfg.Enabled = true
	mgr.SaveConfig(cfg)

	sum, err := mgr.Create(CreateRequest{PageID: 135, Title: "Captcha Check"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := mgr.Attach(context.Background(), sum.ID, testSink{}); err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer mgr.Detach(sum.ID, testSink{})

	ins.mu.Lock()
	sel := ins.selectCalls
	foc := ins.focusCalls
	ins.mu.Unlock()
	if sel < 2 {
		t.Fatalf("SelectPage calls = %d, want >= 2 when tab starts hidden", sel)
	}
	if foc < 1 {
		t.Fatalf("FocusTab calls = %d, want >= 1 when tab starts hidden", foc)
	}
}

func TestPollLoopRefocusesIfAnotherTabStealsFocus(t *testing.T) {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	st, err := store.Open()
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.DB.Close()

	drv := &testDriver{}
	// Attach sees visible (false), first poll tick sees hidden (true -> refocus), then visible (false).
	ins := &focusTrackingInspector{hiddenSeq: []bool{false, true, false}}
	mgr := NewManager(st, drv, ins)
	defer mgr.Shutdown()

	cfg := mgr.Config()
	cfg.Enabled = true
	mgr.SaveConfig(cfg)

	sum, err := mgr.Create(CreateRequest{PageID: 135, Title: "Captcha Check"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := mgr.Attach(context.Background(), sum.ID, testSink{}); err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer mgr.Detach(sum.ID, testSink{})

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if drv.focusCount() >= 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if drv.focusCount() < 1 {
		t.Fatalf("driver focus count = %d, want >= 1 after hidden poll tick", drv.focusCount())
	}
	ins.mu.Lock()
	foc := ins.focusCalls
	ins.mu.Unlock()
	if foc < 1 {
		t.Fatalf("FocusTab calls = %d, want >= 1 after hidden poll tick", foc)
	}
}
