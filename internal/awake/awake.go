// Package awake keeps the Mac awake while Landline runs, with an adjustable battery safety floor,
// a fixed-duration fallback when battery percentage cannot be read, and optional closed-lid support.
package awake

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/delty/landline/internal/store"
)

const (
	ConfigKey          = "power.config"
	OwnsDisableSleepKV = "power.owns_disablesleep"
	SudoersPath        = "/etc/sudoers.d/landline-pmset"

	DefaultMinBatteryPercent      = 20
	MinBatteryPercentFloor        = 5
	MaxBatteryPercentCeil         = 80
	DefaultFallbackBatteryMinutes = 60
	MinFallbackBatteryMinutes     = 5
	MaxFallbackBatteryMinutes     = 480
)

// Config holds user settings for keeping the Mac awake while Landline runs.
type Config struct {
	Enabled                bool `json:"enabled"`
	ClosedLid              bool `json:"closed_lid"`
	MinBatteryPercent      int  `json:"min_battery_percent"`
	FallbackBatteryMinutes int  `json:"fallback_battery_minutes"`
}

// Normalize clamps fields to safe ranges and fills defaults.
func (c Config) Normalize() Config {
	if c.MinBatteryPercent == 0 {
		c.MinBatteryPercent = DefaultMinBatteryPercent
	}
	if c.MinBatteryPercent < MinBatteryPercentFloor {
		c.MinBatteryPercent = MinBatteryPercentFloor
	}
	if c.MinBatteryPercent > MaxBatteryPercentCeil {
		c.MinBatteryPercent = MaxBatteryPercentCeil
	}
	if c.FallbackBatteryMinutes == 0 {
		c.FallbackBatteryMinutes = DefaultFallbackBatteryMinutes
	}
	if c.FallbackBatteryMinutes < MinFallbackBatteryMinutes {
		c.FallbackBatteryMinutes = MinFallbackBatteryMinutes
	}
	if c.FallbackBatteryMinutes > MaxFallbackBatteryMinutes {
		c.FallbackBatteryMinutes = MaxFallbackBatteryMinutes
	}
	return c
}

// BatteryStatus represents the Mac's current power source and battery level.
type BatteryStatus struct {
	PowerSource       string `json:"power_source"` // "ac" | "battery" | "unknown"
	OnAC              bool   `json:"on_ac"`
	HasBattery        bool   `json:"has_battery"`
	BatteryAccessible bool   `json:"battery_accessible"`
	Percent           int    `json:"percent"` // -1 when unavailable
	ChargingState     string `json:"charging_state,omitempty"`
}

// Status is the live runtime view returned by GET /v1/power.
type Status struct {
	Config               Config        `json:"config"`
	Active               bool          `json:"active"`
	State                string        `json:"state"` // "off" | "active" | "paused_battery" | "paused_timeout" | "error"
	Reason               string        `json:"reason"`
	Battery              BatteryStatus `json:"battery"`
	FallbackRemainingMin int           `json:"fallback_remaining_min"`
	ClosedLidActive      bool          `json:"closed_lid_active"`
	ClosedLidAuthorized  bool          `json:"closed_lid_authorized"`
	ClosedLidExternal    bool          `json:"closed_lid_external"`
	SudoersInstalled     bool          `json:"sudoers_installed"`
	CaffeinatePID        int           `json:"caffeinate_pid,omitempty"`
	LastCheckedAt        string        `json:"last_checked_at"`
	LastError            string        `json:"last_error,omitempty"`
}

// SystemOps abstracts macOS power commands so tests can verify all battery/timeout/lid branches without
// mutating host power settings.
type SystemOps interface {
	ReadBattery(ctx context.Context) BatteryStatus
	ReadSleepDisabled(ctx context.Context) (bool, error)
	HasSudoers() bool
	SetSleepDisabled(ctx context.Context, disabled bool) error
	AuthorizeClosedLid(ctx context.Context) error
	StartCaffeinate() (*exec.Cmd, error)
	StopCaffeinate(cmd *exec.Cmd)
}

type Manager struct {
	S        *store.Store
	Ops      SystemOps
	Now      func() time.Time
	Interval time.Duration
	Log      func(level, msg string, data any)

	mu                 sync.Mutex
	cmd                *exec.Cmd
	unpluggedSince     time.Time
	pausedForBattery   bool
	closedLidExternal  bool
	lastStatus         Status
	closed             bool
}

func New(s *store.Store, logFn func(level, msg string, data any)) *Manager {
	return &Manager{
		S:        s,
		Ops:      macOps{},
		Now:      time.Now,
		Interval: 15 * time.Second,
		Log:      logFn,
	}
}

func (m *Manager) LoadConfig() Config {
	var cfg Config
	if m.S != nil {
		m.S.GetJSON(ConfigKey, &cfg)
	}
	return cfg.Normalize()
}

func (m *Manager) SaveConfig(cfg Config) Status {
	cfg = cfg.Normalize()
	if m.S != nil {
		m.S.SetJSON(ConfigKey, cfg)
	}
	return m.Reconcile(context.Background())
}

// Run reconciles immediately and then every Interval until stop closes. Always releases locks on exit.
func (m *Manager) Run(stop <-chan struct{}) {
	m.Reconcile(context.Background())
	iv := m.Interval
	if iv <= 0 {
		iv = 15 * time.Second
	}
	t := time.NewTicker(iv)
	defer t.Stop()
	for {
		select {
		case <-stop:
			m.Close()
			return
		case <-t.C:
			m.Reconcile(context.Background())
		}
	}
}

// Close stops caffeinate and restores pmset disablesleep 0 if Landline enabled it.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	if m.cmd != nil {
		m.Ops.StopCaffeinate(m.cmd)
		m.cmd = nil
	}
	if m.ownsDisableSleepLocked() && !m.closedLidExternal {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = m.Ops.SetSleepDisabled(ctx, false)
		cancel()
		m.setOwnsDisableSleepLocked(false)
	}
}

func (m *Manager) Status(ctx context.Context) Status {
	return m.Reconcile(ctx)
}

// AuthorizeClosedLid prompts once for macOS admin privileges to install the least-privilege pmset sudoers
// rule and enable closed-lid sleep prevention if configured.
func (m *Manager) AuthorizeClosedLid(ctx context.Context) (Status, error) {
	if err := m.Ops.AuthorizeClosedLid(ctx); err != nil {
		st := m.Reconcile(ctx)
		st.LastError = err.Error()
		return st, err
	}
	if m.Log != nil {
		m.Log("info", "authorized closed-lid wake via pmset sudoers rule", nil)
	}
	return m.Reconcile(ctx), nil
}

func (m *Manager) ownsDisableSleepLocked() bool {
	return m.S != nil && m.S.Get(OwnsDisableSleepKV) == "1"
}

func (m *Manager) setOwnsDisableSleepLocked(v bool) {
	if m.S == nil {
		return
	}
	if v {
		m.S.Set(OwnsDisableSleepKV, "1")
	} else {
		m.S.Set(OwnsDisableSleepKV, "")
	}
}

// Evaluate decides whether the Mac should be kept awake right now based on config, live battery,
// previous battery-pause hysteresis, and unplugged fallback timer.
func Evaluate(cfg Config, batt BatteryStatus, now time.Time, unpluggedSince time.Time, pausedForBattery bool) (shouldAwake bool, state, reason string, nextUnplugged time.Time, nextPausedBattery bool, fallbackRemMin int) {
	cfg = cfg.Normalize()
	if !cfg.Enabled {
		return false, "off", "Keep Mac awake is turned off.", time.Time{}, false, 0
	}
	if batt.OnAC {
		if batt.BatteryAccessible && batt.Percent >= 0 {
			return true, "active", fmt.Sprintf("Active on AC power (%d%%).", batt.Percent), time.Time{}, false, 0
		}
		return true, "active", "Active on AC power.", time.Time{}, false, 0
	}
	if !batt.HasBattery && batt.PowerSource != "battery" {
		return true, "active", "Active (desktop Mac on AC power).", time.Time{}, false, 0
	}
	if batt.BatteryAccessible && batt.Percent >= 0 {
		// 2% resume hysteresis on battery prevents rapid sleep/wake oscillation at the floor.
		if pausedForBattery {
			if batt.Percent < cfg.MinBatteryPercent+2 {
				return false, "paused_battery", fmt.Sprintf("Paused on battery at %d%% (floor %d%%). Mac is allowed to sleep.", batt.Percent, cfg.MinBatteryPercent), time.Time{}, true, 0
			}
			return true, "active", fmt.Sprintf("Active on battery (%d%%, floor %d%%).", batt.Percent, cfg.MinBatteryPercent), time.Time{}, false, 0
		}
		if batt.Percent <= cfg.MinBatteryPercent {
			return false, "paused_battery", fmt.Sprintf("Paused on battery at %d%% (floor %d%%). Mac is allowed to sleep.", batt.Percent, cfg.MinBatteryPercent), time.Time{}, true, 0
		}
		return true, "active", fmt.Sprintf("Active on battery (%d%%, floor %d%%).", batt.Percent, cfg.MinBatteryPercent), time.Time{}, false, 0
	}
	// Battery percentage is unavailable while unplugged: enforce fixed fallback duration.
	if unpluggedSince.IsZero() {
		unpluggedSince = now
	}
	limit := time.Duration(cfg.FallbackBatteryMinutes) * time.Minute
	elapsed := now.Sub(unpluggedSince)
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed >= limit {
		return false, "paused_timeout", fmt.Sprintf("Battery level unavailable; %d-minute unplugged limit reached. Mac is allowed to sleep.", cfg.FallbackBatteryMinutes), unpluggedSince, false, 0
	}
	rem := int((limit - elapsed + time.Minute - 1) / time.Minute)
	if rem < 1 {
		rem = 1
	}
	return true, "active", fmt.Sprintf("Active on battery (battery level unavailable; %d min left of %d min limit).", rem, cfg.FallbackBatteryMinutes), unpluggedSince, false, rem
}

// Reconcile reads current power state, evaluates policy, and applies caffeinate + closed-lid pmset state.
func (m *Manager) Reconcile(ctx context.Context) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return m.lastStatus
	}
	cfg := m.LoadConfig()
	now := m.Now()
	batt := m.Ops.ReadBattery(ctx)
	sleepDisabled, sleepErr := m.Ops.ReadSleepDisabled(ctx)
	sudoers := m.Ops.HasSudoers()

	// Detect pre-existing SleepDisabled=1 set outside Landline so we never accidentally disable it.
	if sleepErr == nil && sleepDisabled && !m.ownsDisableSleepLocked() {
		m.closedLidExternal = true
	} else if sleepErr == nil && !sleepDisabled {
		m.closedLidExternal = false
	}

	shouldAwake, state, reason, nextUnplugged, nextPausedBatt, remMin := Evaluate(cfg, batt, now, m.unpluggedSince, m.pausedForBattery)
	m.unpluggedSince = nextUnplugged
	m.pausedForBattery = nextPausedBatt

	var lastErr string

	// 1. Manage caffeinate process (idle/disk/AC sleep prevention, no admin privileges required).
	if shouldAwake {
		if m.cmd == nil || (m.cmd.ProcessState != nil && m.cmd.ProcessState.Exited()) {
			c, err := m.Ops.StartCaffeinate()
			if err != nil {
				lastErr = "caffeinate failed: " + err.Error()
				state = "error"
				reason = lastErr
			} else {
				m.cmd = c
			}
		}
	} else if m.cmd != nil {
		m.Ops.StopCaffeinate(m.cmd)
		m.cmd = nil
	}

	// 2. Manage closed-lid sleep prevention (pmset disablesleep 1/0) safely.
	wantClosedLid := shouldAwake && cfg.ClosedLid
	if wantClosedLid {
		if !sleepDisabled {
			if sudoers {
				if err := m.Ops.SetSleepDisabled(ctx, true); err != nil {
					lastErr = "closed-lid wake failed: " + err.Error()
				} else {
					sleepDisabled = true
					m.setOwnsDisableSleepLocked(true)
				}
			} else {
				reason = reason + " Closed-lid wake needs one-time admin authorization."
			}
		}
	} else if m.ownsDisableSleepLocked() && !m.closedLidExternal {
		if sleepDisabled && sudoers {
			if err := m.Ops.SetSleepDisabled(ctx, false); err != nil {
				lastErr = "could not re-enable lid sleep: " + err.Error()
			} else {
				sleepDisabled = false
				m.setOwnsDisableSleepLocked(false)
			}
		}
	}

	pid := 0
	if m.cmd != nil && m.cmd.Process != nil {
		pid = m.cmd.Process.Pid
	}
	st := Status{
		Config:               cfg,
		Active:               shouldAwake && pid > 0,
		State:                state,
		Reason:               reason,
		Battery:              batt,
		FallbackRemainingMin: remMin,
		ClosedLidActive:      sleepDisabled,
		ClosedLidAuthorized:  sudoers || (sleepDisabled && m.closedLidExternal),
		ClosedLidExternal:    m.closedLidExternal,
		SudoersInstalled:     sudoers,
		CaffeinatePID:        pid,
		LastCheckedAt:        now.UTC().Format(time.RFC3339),
		LastError:            lastErr,
	}
	if m.Log != nil && m.lastStatus.State != "" && m.lastStatus.State != st.State {
		m.Log("info", "power state changed", map[string]any{
			"from": m.lastStatus.State, "to": st.State, "battery_pct": batt.Percent, "on_ac": batt.OnAC, "closed_lid": st.ClosedLidActive,
		})
	}
	m.lastStatus = st
	return st
}

// ---- macOS implementation ----

type macOps struct{}

var (
	rePct            = regexp.MustCompile(`(\d{1,3})%`)
	reSleepDisabled  = regexp.MustCompile(`(?m)^\s*SleepDisabled\s+(\d+)`)
	reSmartCurCap    = regexp.MustCompile(`"CurrentCapacity"\s*=\s*(\d+)`)
	reSmartMaxCap    = regexp.MustCompile(`"MaxCapacity"\s*=\s*(\d+)`)
	reSmartExtConn   = regexp.MustCompile(`"ExternalConnected"\s*=\s*(Yes|No)`)
)

// ParsePMSetBatt parses the output of `pmset -g batt`.
func ParsePMSetBatt(out string) BatteryStatus {
	bs := BatteryStatus{PowerSource: "unknown", Percent: -1}
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "ac power"):
		bs.PowerSource = "ac"
		bs.OnAC = true
	case strings.Contains(low, "battery power"):
		bs.PowerSource = "battery"
		bs.OnAC = false
	}
	if strings.Contains(low, "internalbattery") {
		bs.HasBattery = true
		if m := rePct.FindStringSubmatch(out); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n >= 0 && n <= 100 {
				bs.Percent = n
				bs.BatteryAccessible = true
			}
		}
		switch {
		case strings.Contains(low, "discharging"):
			bs.ChargingState = "discharging"
		case strings.Contains(low, "charged"):
			bs.ChargingState = "charged"
		case strings.Contains(low, "not charging"):
			bs.ChargingState = "not charging"
		case strings.Contains(low, "charging"):
			bs.ChargingState = "charging"
		}
	}
	return bs
}

func (macOps) ReadBattery(ctx context.Context) BatteryStatus {
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(c, "/usr/bin/pmset", "-g", "batt").Output()
	bs := BatteryStatus{PowerSource: "unknown", Percent: -1}
	if err == nil {
		bs = ParsePMSetBatt(string(out))
	}
	if bs.HasBattery && !bs.BatteryAccessible {
		// Fallback to ioreg AppleSmartBattery if pmset omitted percentage.
		c2, cancel2 := context.WithTimeout(ctx, 3*time.Second)
		defer cancel2()
		if ioOut, err := exec.CommandContext(c2, "/usr/sbin/ioreg", "-rc", "AppleSmartBattery").Output(); err == nil {
			s := string(ioOut)
			curM := reSmartCurCap.FindStringSubmatch(s)
			maxM := reSmartMaxCap.FindStringSubmatch(s)
			if len(curM) == 2 && len(maxM) == 2 {
				cur, _ := strconv.Atoi(curM[1])
				maxv, _ := strconv.Atoi(maxM[1])
				if maxv > 0 && cur >= 0 {
					pct := (cur * 100) / maxv
					if pct > 100 {
						pct = 100
					}
					bs.Percent = pct
					bs.BatteryAccessible = true
				}
			}
			if extM := reSmartExtConn.FindStringSubmatch(s); len(extM) == 2 && bs.PowerSource == "unknown" {
				bs.OnAC = extM[1] == "Yes"
				if bs.OnAC {
					bs.PowerSource = "ac"
				} else {
					bs.PowerSource = "battery"
				}
			}
		}
	}
	return bs
}

func (macOps) ReadSleepDisabled(ctx context.Context) (bool, error) {
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(c, "/usr/bin/pmset", "-g").Output()
	if err != nil {
		return false, err
	}
	if m := reSleepDisabled.FindStringSubmatch(string(out)); len(m) == 2 {
		return m[1] == "1", nil
	}
	return false, nil
}

func (macOps) HasSudoers() bool {
	if _, err := os.Stat(SudoersPath); err == nil {
		return true
	}
	// Also check if passwordless sudo already works for pmset.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/sudo", "-n", "-l", "/usr/bin/pmset").Output()
	return err == nil && strings.Contains(string(out), "pmset")
}

func (macOps) SetSleepDisabled(ctx context.Context, disabled bool) error {
	val := "0"
	if disabled {
		val = "1"
	}
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(c, "/usr/bin/sudo", "-n", "/usr/bin/pmset", "-a", "disablesleep", val).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("pmset disablesleep %s: %s", val, msg)
	}
	return nil
}

func (macOps) AuthorizeClosedLid(ctx context.Context) error {
	u, err := user.Current()
	if err != nil || strings.TrimSpace(u.Username) == "" {
		return errors.New("could not determine macOS username for sudoers authorization")
	}
	for _, r := range u.Username {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.') {
			return fmt.Errorf("unexpected username %q", u.Username)
		}
	}
	rule := fmt.Sprintf("%s ALL=(root) NOPASSWD: /usr/bin/pmset -a disablesleep 0, /usr/bin/pmset -a disablesleep 1", u.Username)
	shellCmd := fmt.Sprintf(
		"umask 0227 && printf '%%s\\n' %q > %s.tmp && /usr/sbin/visudo -cf %s.tmp && mv %s.tmp %s && chown root:wheel %s && chmod 0440 %s",
		rule, SudoersPath, SudoersPath, SudoersPath, SudoersPath, SudoersPath, SudoersPath,
	)
	script := fmt.Sprintf(`do shell script %q with administrator privileges`, shellCmd)
	c, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(c, "/usr/bin/osascript", "-e", script).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(strings.ToLower(msg), "canceled") || strings.Contains(msg, "-128") {
			return errors.New("macOS administrator authorization was canceled")
		}
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("administrator authorization failed: %s", msg)
	}
	return nil
}

func (macOps) StartCaffeinate() (*exec.Cmd, error) {
	// -i prevents idle sleep, -m prevents disk sleep, -s prevents system sleep on AC,
	// -w <pid> guarantees macOS automatically releases the lock if Landline exits or crashes.
	cmd := exec.Command("/usr/bin/caffeinate", "-i", "-m", "-s", "-w", strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() { _ = cmd.Wait() }()
	return cmd, nil
}

func (macOps) StopCaffeinate(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
