package awake

import (
	"context"
	"os/exec"
	"testing"
	"time"

	"github.com/delty/landline/internal/store"
)

func TestParsePMSetBatt(t *testing.T) {
	ac := ParsePMSetBatt("Now drawing from 'AC Power'\n -InternalBattery-0 (id=123)\t80%; AC attached; not charging present: true\n")
	if !ac.OnAC || !ac.HasBattery || !ac.BatteryAccessible || ac.Percent != 80 || ac.PowerSource != "ac" {
		t.Fatalf("unexpected AC parse: %+v", ac)
	}
	batt := ParsePMSetBatt("Now drawing from 'Battery Power'\n -InternalBattery-0 (id=123)\t34%; discharging; 2:10 remaining present: true\n")
	if batt.OnAC || !batt.HasBattery || !batt.BatteryAccessible || batt.Percent != 34 || batt.ChargingState != "discharging" {
		t.Fatalf("unexpected battery parse: %+v", batt)
	}
	unreadable := ParsePMSetBatt("Now drawing from 'Battery Power'\n -InternalBattery-0 (id=123)\t(no estimate) present: true\n")
	if unreadable.OnAC || !unreadable.HasBattery || unreadable.BatteryAccessible || unreadable.Percent != -1 {
		t.Fatalf("unexpected unreadable parse: %+v", unreadable)
	}
}

func TestEvaluateBatteryFloorAndFallbackTimer(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	cfg := Config{Enabled: true, MinBatteryPercent: 25, FallbackBatteryMinutes: 45}

	// 1. Above floor on battery -> active.
	ok, st, _, _, paused, _ := Evaluate(cfg, BatteryStatus{PowerSource: "battery", HasBattery: true, BatteryAccessible: true, Percent: 50}, now, time.Time{}, false)
	if !ok || st != "active" || paused {
		t.Fatalf("50%% on battery: ok=%v st=%s paused=%v", ok, st, paused)
	}

	// 2. Drops to floor (25%) -> pauses so Mac can sleep.
	ok, st, _, _, paused, _ = Evaluate(cfg, BatteryStatus{PowerSource: "battery", HasBattery: true, BatteryAccessible: true, Percent: 25}, now, time.Time{}, false)
	if ok || st != "paused_battery" || !paused {
		t.Fatalf("25%% at floor: ok=%v st=%s paused=%v", ok, st, paused)
	}

	// 3. Hysteresis: 26% stays paused until 27% or AC.
	ok, st, _, _, paused, _ = Evaluate(cfg, BatteryStatus{PowerSource: "battery", HasBattery: true, BatteryAccessible: true, Percent: 26}, now, time.Time{}, true)
	if ok || st != "paused_battery" || !paused {
		t.Fatalf("26%% hysteresis: ok=%v st=%s paused=%v", ok, st, paused)
	}

	// 4. Plugging into AC resumes immediately even at 15%.
	ok, st, _, _, paused, _ = Evaluate(cfg, BatteryStatus{PowerSource: "ac", OnAC: true, HasBattery: true, BatteryAccessible: true, Percent: 15}, now, time.Time{}, true)
	if !ok || st != "active" || paused {
		t.Fatalf("AC resume: ok=%v st=%s paused=%v", ok, st, paused)
	}

	// 5. Battery % unreadable while unplugged -> fallback timer active for 45m, then pauses.
	unreadable := BatteryStatus{PowerSource: "battery", HasBattery: true, BatteryAccessible: false, Percent: -1}
	ok, st, _, startAt, _, rem := Evaluate(cfg, unreadable, now, time.Time{}, false)
	if !ok || st != "active" || startAt.IsZero() || rem != 45 {
		t.Fatalf("fallback start: ok=%v st=%s start=%v rem=%d", ok, st, startAt, rem)
	}
	ok, st, _, _, _, rem = Evaluate(cfg, unreadable, now.Add(30*time.Minute), startAt, false)
	if !ok || st != "active" || rem != 15 {
		t.Fatalf("fallback 30m elapsed: ok=%v st=%s rem=%d", ok, st, rem)
	}
	ok, st, _, _, _, rem = Evaluate(cfg, unreadable, now.Add(45*time.Minute), startAt, false)
	if ok || st != "paused_timeout" || rem != 0 {
		t.Fatalf("fallback expired: ok=%v st=%s rem=%d", ok, st, rem)
	}
}

type fakeOps struct {
	batt          BatteryStatus
	sleepDisabled bool
	sudoers       bool
	started       int
	stopped       int
	setCalls      []bool
}

func (f *fakeOps) ReadBattery(context.Context) BatteryStatus       { return f.batt }
func (f *fakeOps) ReadSleepDisabled(context.Context) (bool, error) { return f.sleepDisabled, nil }
func (f *fakeOps) HasSudoers() bool                                { return f.sudoers }
func (f *fakeOps) SetSleepDisabled(_ context.Context, d bool) error {
	f.sleepDisabled = d
	f.setCalls = append(f.setCalls, d)
	return nil
}
func (f *fakeOps) AuthorizeClosedLid(context.Context) error { f.sudoers = true; return nil }
func (f *fakeOps) StartCaffeinate() (*exec.Cmd, error) {
	f.started++
	return &exec.Cmd{}, nil
}
func (f *fakeOps) StopCaffeinate(*exec.Cmd) { f.stopped++ }

func TestManagerPreservesExternalSleepDisabledAndReconciles(t *testing.T) {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	s, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer s.DB.Close()

	// Case A: User already had SleepDisabled=1 externally -> Landline must NEVER turn it off!
	ops := &fakeOps{
		batt:          BatteryStatus{PowerSource: "battery", HasBattery: true, BatteryAccessible: true, Percent: 10},
		sleepDisabled: true,
		sudoers:       true,
	}
	m := New(s, nil)
	m.Ops = ops
	st := m.SaveConfig(Config{Enabled: true, ClosedLid: true, MinBatteryPercent: 20})
	if st.State != "paused_battery" || !st.ClosedLidExternal || len(ops.setCalls) != 0 {
		t.Fatalf("external SleepDisabled=1 must not be clobbered: st=%+v setCalls=%v", st, ops.setCalls)
	}

	// Case B: SleepDisabled starts at 0 -> Landline enables it on AC, then safely turns it back to 0 on low battery!
	ops2 := &fakeOps{
		batt:          BatteryStatus{PowerSource: "ac", OnAC: true, HasBattery: true, BatteryAccessible: true, Percent: 90},
		sleepDisabled: false,
		sudoers:       true,
	}
	m2 := New(s, nil)
	m2.Ops = ops2
	st = m2.SaveConfig(Config{Enabled: true, ClosedLid: true, MinBatteryPercent: 20})
	if st.State != "active" || !st.ClosedLidActive || len(ops2.setCalls) != 1 || !ops2.setCalls[0] {
		t.Fatalf("expected Landline to enable disablesleep on AC: st=%+v calls=%v", st, ops2.setCalls)
	}
	ops2.batt = BatteryStatus{PowerSource: "battery", HasBattery: true, BatteryAccessible: true, Percent: 18}
	st = m2.Reconcile(context.Background())
	if st.State != "paused_battery" || st.ClosedLidActive || len(ops2.setCalls) != 2 || ops2.setCalls[1] {
		t.Fatalf("expected Landline to restore disablesleep=0 at battery floor: st=%+v calls=%v", st, ops2.setCalls)
	}
}
