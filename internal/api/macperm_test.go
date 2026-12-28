package api

// Tests of the macOS permission and retention endpoints. They use the real handler and the
// real store over real HTTP. LANDLINE_TEST_NO_OPEN=1 is set in every test here, so System Settings is never
// opened and tccutil is never run.

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/delty/landline/internal/awake"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

// startMac starts a test instance that may not open anything on this Mac.
func startMac(t *testing.T) *env {
	t.Setenv("LANDLINE_TEST_NO_OPEN", "1")
	e := start(t)
	if !osx.NoOpen() {
		t.Fatal("the test switch is off: this test would open System Settings")
	}
	return e
}

// touch writes a small file and returns its path.
func touch(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func perm(t *testing.T, body map[string]any, key string) (bool, string) {
	t.Helper()
	m, ok := body[key].(map[string]any)
	if !ok {
		t.Fatalf("%s is missing or not an object: %v", key, body)
	}
	granted, isBool := m["granted"].(bool)
	detail, isText := m["detail"].(string)
	if !isBool || !isText || len(m) != 2 {
		t.Fatalf("%s must be {granted: bool, detail: text}: %v", key, m)
	}
	return granted, detail
}

func TestMacPermissionsShapeWithReadableFixtures(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LANDLINE_CHAT_DB", touch(t, filepath.Join(dir, "chat.db")))
	t.Setenv("LANDLINE_CALLS_DB", touch(t, filepath.Join(dir, "calls.storedata")))
	t.Setenv("LANDLINE_ADDRESSBOOK_DIR", filepath.Join(dir, "AddressBook"))
	touch(t, filepath.Join(dir, "AddressBook", "Sources", "ABCD", "AddressBook-v22.abcddb"))
	e := startMac(t)

	code, body, _ := e.do("GET", "/v1/permissions", "admin-secret", nil)
	if code != 200 {
		t.Fatalf("status %d %v", code, body)
	}
	if len(body) != 7 {
		t.Fatalf("the answer must have exactly 7 keys: %v", body)
	}
	if granted, detail := perm(t, body, "full_disk_access"); !granted || !strings.Contains(detail, "read works") {
		t.Fatalf("full disk access with readable fixtures: %v %q", granted, detail)
	}
	if granted, detail := perm(t, body, "contacts"); !granted || !strings.Contains(detail, "read works") {
		t.Fatalf("contacts with a readable fixture: %v %q", granted, detail)
	}
	if granted, detail := perm(t, body, "automation"); granted || detail == "" {
		t.Fatalf("automation must not be granted without a TCC row: %v %q", granted, detail)
	}
	if _, detail := perm(t, body, "screen_recording"); detail == "" {
		t.Fatalf("screen_recording detail missing: %v", body["screen_recording"])
	}
	if _, detail := perm(t, body, "accessibility"); detail == "" {
		t.Fatalf("accessibility detail missing: %v", body["accessibility"])
	}
	login, _ := body["start_at_login"].(map[string]any)
	if _, ok := login["on"].(bool); !ok || len(login) != 1 {
		t.Fatalf("start_at_login must be {on: bool}: %v", body["start_at_login"])
	}
	app, _ := body["app"].(map[string]any)
	path, _ := app["path"].(string)
	inApps, isBool := app["in_applications"].(bool)
	if path == "" || !isBool || inApps || app["bundle_id"] != "com.landline.cli" || len(app) != 3 {
		t.Fatalf("app of a test binary outside a bundle: %v", app)
	}
	if code, _, _ := e.do("POST", "/v1/permissions", "admin-secret", map[string]string{}); code != 405 {
		t.Fatalf("POST on the status path: %d", code)
	}
}

func TestMacPermissionsMissingAndBlockedFiles(t *testing.T) {
	// Nothing is there: start() points every override at a path with no file.
	e := startMac(t)
	_, body, _ := e.do("GET", "/v1/permissions", "admin-secret", nil)
	if granted, detail := perm(t, body, "full_disk_access"); granted || !strings.Contains(detail, "cannot tell") {
		t.Fatalf("no protected file: %v %q", granted, detail)
	}
	if granted, _ := perm(t, body, "contacts"); granted {
		t.Fatal("contacts with no address book must not be granted")
	}

	// A file the process may not read stands for a read that macOS blocks.
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	dir := t.TempDir()
	blocked := touch(t, filepath.Join(dir, "chat.db"))
	os.Chmod(blocked, 0)
	t.Setenv("LANDLINE_CHAT_DB", blocked)
	t.Setenv("LANDLINE_CALLS_DB", touch(t, filepath.Join(dir, "calls.storedata")))
	_, body, _ = e.do("GET", "/v1/permissions", "admin-secret", nil)
	if granted, detail := perm(t, body, "full_disk_access"); granted || !strings.Contains(detail, "blocked the read of the Messages database") {
		t.Fatalf("a blocked file must decide the answer: %v %q", granted, detail)
	}
}

func TestMacPermissionsAutomationReadsThePermissionDatabase(t *testing.T) {
	tcc := filepath.Join(t.TempDir(), "TCC.db")
	db, err := sql.Open("sqlite", tcc)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"CREATE TABLE access(service TEXT, client TEXT, auth_value INTEGER, indirect_object_identifier TEXT)",
		"INSERT INTO access VALUES('kTCCServiceAppleEvents','com.example.other',2,'com.apple.MobileSMS')",
		"INSERT INTO access VALUES('kTCCServiceAppleEvents','com.landline.cli',0,'com.apple.MobileSMS')",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("LANDLINE_TCC_DB", tcc)
	e := startMac(t)
	_, body, _ := e.do("GET", "/v1/permissions", "admin-secret", nil)
	if granted, detail := perm(t, body, "automation"); granted || !strings.Contains(strings.ToLower(detail), "denied") {
		t.Fatalf("a grant of another app and a refusal are not a grant: %v %q", granted, detail)
	}
	if _, err := db.Exec("UPDATE access SET auth_value=2 WHERE client='com.landline.cli'"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	_, body, _ = e.do("GET", "/v1/permissions", "admin-secret", nil)
	if granted, _ := perm(t, body, "automation"); !granted {
		t.Fatalf("an allowed row for Landline must show as granted: %v", body["automation"])
	}
}

func TestMacEndpointsAreAdminOnlyAndRefusedFromOutside(t *testing.T) {
	e := startMac(t)
	agent := e.agent("a", "events:read contacts:read messages:read email:read")
	calls := []struct {
		method, path string
		body         any
	}{
		{"GET", "/v1/permissions", nil},
		{"POST", "/v1/permissions/open", map[string]string{"pane": "contacts"}},
		{"POST", "/v1/permissions/reset", map[string]string{"service": "contacts"}},
		{"POST", "/v1/permissions/reveal", map[string]string{}},
		{"GET", "/v1/power", nil},
		{"POST", "/v1/power", map[string]any{"enabled": true}},
		{"POST", "/v1/power/authorize-closed-lid", map[string]string{}},
		{"GET", "/v1/retention", nil},
		{"POST", "/v1/retention", map[string]int{"days": 1}},
	}
	for _, c := range calls {
		if code, body, _ := e.do(c.method, c.path, "", c.body); code != 401 || body["fix"] == nil {
			t.Fatalf("%s %s without a token: %d %v", c.method, c.path, code, body)
		}
		if code, _, _ := e.do(c.method, c.path, agent, c.body); code != 401 {
			t.Fatalf("%s %s with an agent token: %d", c.method, c.path, code)
		}
		for _, token := range []string{"admin-secret", agent, ""} {
			code, body, _ := e.do(c.method, c.path, token, c.body, "X-Forwarded-For", "203.0.113.9")
			if code == 200 || (code != 404 && code != 403) {
				t.Fatalf("%s %s from outside with token %q: %d %v", c.method, c.path, token, code, body)
			}
			if _, has := body["full_disk_access"]; has || body["commands"] != nil || body["url"] != nil || body["days"] != nil || body["actions"] != nil {
				t.Fatalf("%s %s from outside gave data: %v", c.method, c.path, body)
			}
		}
	}
	if e.s.S.RetentionDays() != store.DefaultRetentionDays {
		t.Fatal("a refused request changed a setting")
	}
}

func TestMacPermissionsOpenReportsTheURLAndOpensNothing(t *testing.T) {
	e := startMac(t)
	want := map[string]string{
		"full_disk_access": "x-apple.systempreferences:com.apple.preference.security?Privacy_AllFiles",
		"contacts":         "x-apple.systempreferences:com.apple.preference.security?Privacy_Contacts",
		"automation":       "x-apple.systempreferences:com.apple.preference.security?Privacy_Automation",
		"screen_recording": "x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture",
		"accessibility":    "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility",
	}
	for pane, url := range want {
		code, body, _ := e.do("POST", "/v1/permissions/open", "admin-secret", map[string]string{"pane": pane})
		if code != 200 || body["url"] != url || body["opened"] != false || body["ok"] != true {
			t.Fatalf("open %s: %d %v", pane, code, body)
		}
	}
	for _, permName := range []string{"accessibility", "screen_recording"} {
		code, body, _ := e.do("POST", "/v1/permissions/request", "admin-secret", map[string]string{"permission": permName})
		if code != 200 || body["ok"] != true || body["requested"] != false {
			t.Fatalf("request %s in test mode: %d %v", permName, code, body)
		}
	}
	for _, pane := range []string{"", "camera", "x-apple.systempreferences:evil", "../contacts"} {
		if code, body, _ := e.do("POST", "/v1/permissions/open", "admin-secret", map[string]string{"pane": pane}); code != 400 || body["fix"] == nil || body["url"] != nil {
			t.Fatalf("open of unknown pane %q: %d %v", pane, code, body)
		}
	}
	if code, _, _ := e.do("GET", "/v1/permissions/open", "admin-secret", nil); code != 405 {
		t.Fatalf("GET on open: %d", code)
	}
}

func TestMacPermissionsResetIsLimitedToLandlineBundleIDs(t *testing.T) {
	e := startMac(t)
	want := map[string]string{"full_disk_access": "SystemPolicyAllFiles", "contacts": "AddressBook", "automation": "AppleEvents"}
	for service, tcc := range want {
		code, body, _ := e.do("POST", "/v1/permissions/reset", "admin-secret", map[string]string{"service": service})
		cmds, _ := body["commands"].([]any)
		if code != 200 || body["ran"] != false || len(cmds) != 2 ||
			cmds[0] != "tccutil reset "+tcc+" com.landline.app" || cmds[1] != "tccutil reset "+tcc+" com.landline.cli" {
			t.Fatalf("reset %s: %d %v", service, code, body)
		}
	}
	// One of Landline's ids may be picked.
	_, body, _ := e.do("POST", "/v1/permissions/reset", "admin-secret", map[string]string{"service": "contacts", "bundle_id": "com.landline.app"})
	if cmds, _ := body["commands"].([]any); len(cmds) != 1 || cmds[0] != "tccutil reset AddressBook com.landline.app" {
		t.Fatalf("reset of one own bundle id: %v", body)
	}
	// Never "All", never a service macOS knows but Landline does not use, never another app.
	for _, service := range []string{"All", "all", "", "SystemPolicyAllFiles", "Camera", "contacts com.apple.Terminal", "AddressBook"} {
		code, body, _ := e.do("POST", "/v1/permissions/reset", "admin-secret", map[string]string{"service": service})
		if code != 400 || body["commands"] != nil || body["fix"] == nil {
			t.Fatalf("reset of service %q must be refused: %d %v", service, code, body)
		}
	}
	for _, id := range []string{"com.apple.Terminal", "All", "com.landline.app.evil", "com.landline", "com.landline.cli com.apple.Safari", "*"} {
		code, body, _ := e.do("POST", "/v1/permissions/reset", "admin-secret", map[string]string{"service": "contacts", "bundle_id": id})
		if code != 400 || body["commands"] != nil || body["fix"] == nil {
			t.Fatalf("reset for bundle id %q must be refused: %d %v", id, code, body)
		}
	}
	// The helper itself refuses too, whatever the handler does.
	if _, err := osx.ResetPermission("contacts", "com.apple.Terminal"); err == nil {
		t.Fatal("osx.ResetPermission took another app's bundle id")
	}
	if _, err := osx.ResetPermission("All", ""); err == nil {
		t.Fatal("osx.ResetPermission took the service All")
	}
}

func TestRetentionRoundTrip(t *testing.T) {
	e := startMac(t)
	code, body, _ := e.do("GET", "/v1/retention", "admin-secret", nil)
	if code != 200 || body["days"] != float64(store.DefaultRetentionDays) || len(body) != 2 {
		t.Fatalf("default retention: %d %v", code, body)
	}
	if n, _ := body["db_bytes"].(float64); n <= 0 {
		t.Fatalf("db_bytes must be the real size of the database: %v", body)
	}
	if code, body, _ = e.do("POST", "/v1/retention", "admin-secret", map[string]int{"days": 30}); code != 200 || body["days"] != float64(30) {
		t.Fatalf("set 30 days: %d %v", code, body)
	}
	if _, body, _ = e.do("GET", "/v1/retention", "admin-secret", nil); body["days"] != float64(30) || e.s.S.RetentionDays() != 30 {
		t.Fatalf("30 days did not stay: %v, store says %d", body, e.s.S.RetentionDays())
	}
	for _, bad := range []any{map[string]int{"days": -1}, map[string]string{"days": "soon"}, map[string]float64{"days": 1.5}, map[string]string{}, map[string]int{"days": 999999}} {
		if code, body, _ := e.do("POST", "/v1/retention", "admin-secret", bad); code != 400 || body["fix"] == nil {
			t.Fatalf("retention %v must be refused: %d %v", bad, code, body)
		}
	}
	if e.s.S.RetentionDays() != 30 {
		t.Fatalf("a refused value changed the setting: %d", e.s.S.RetentionDays())
	}
	// 0 keeps everything; a number sent as text works too (the dashboard reads it from a text field).
	if _, body, _ = e.do("POST", "/v1/retention", "admin-secret", map[string]string{"days": "0"}); body["days"] != float64(0) || e.s.S.RetentionDays() != 0 {
		t.Fatalf("0 days: %v", body)
	}
}

type testPowerOps struct {
	batt       awake.BatteryStatus
	sleepOff   bool
	sudoers    bool
	caffActive bool
}

func (o *testPowerOps) ReadBattery(context.Context) awake.BatteryStatus { return o.batt }
func (o *testPowerOps) ReadSleepDisabled(context.Context) (bool, error) { return o.sleepOff, nil }
func (o *testPowerOps) HasSudoers() bool                                { return o.sudoers }
func (o *testPowerOps) SetSleepDisabled(_ context.Context, d bool) error {
	o.sleepOff = d
	return nil
}
func (o *testPowerOps) AuthorizeClosedLid(context.Context) error {
	o.sudoers = true
	return nil
}
func (o *testPowerOps) StartCaffeinate() (*exec.Cmd, error) {
	o.caffActive = true
	return &exec.Cmd{}, nil
}
func (o *testPowerOps) StopCaffeinate(*exec.Cmd) { o.caffActive = false }

func TestMacPowerRoundTripAndValidation(t *testing.T) {
	t.Setenv("LANDLINE_TEST_NO_OPEN", "1")
	ops := &testPowerOps{
		batt: awake.BatteryStatus{PowerSource: "battery", OnAC: false, HasBattery: true, BatteryAccessible: true, Percent: 55, ChargingState: "discharging"},
	}
	e := startWith(t, func(s *Server) {
		mgr := awake.New(s.S, nil)
		mgr.Ops = ops
		s.Awake = mgr
	})

	code, body, _ := e.do("GET", "/v1/power", "admin-secret", nil)
	if code != 200 || body["state"] != "off" {
		t.Fatalf("initial /v1/power: %d %v", code, body)
	}

	// Enable with custom battery floor & fallback minutes
	code, body, _ = e.do("POST", "/v1/power", "admin-secret", map[string]any{
		"enabled": true, "closed_lid": false, "min_battery_percent": 30, "fallback_battery_minutes": 45,
	})
	if code != 200 || body["state"] != "active" || !ops.caffActive {
		t.Fatalf("enable /v1/power: %d %v caff=%v", code, body, ops.caffActive)
	}
	cfg, _ := body["config"].(map[string]any)
	if cfg["min_battery_percent"] != float64(30) || cfg["fallback_battery_minutes"] != float64(45) {
		t.Fatalf("config did not persist: %v", cfg)
	}

	// Authorize closed-lid wake and turn closed_lid on
	code, body, _ = e.do("POST", "/v1/power/authorize-closed-lid", "admin-secret", map[string]any{})
	if code != 200 || body["closed_lid_authorized"] != true {
		t.Fatalf("authorize closed-lid: %d %v", code, body)
	}
	code, body, _ = e.do("POST", "/v1/power", "admin-secret", map[string]any{"closed_lid": true})
	if code != 200 || body["closed_lid_active"] != true || !ops.sleepOff {
		t.Fatalf("enable closed_lid: %d %v sleepOff=%v", code, body, ops.sleepOff)
	}

	// Out-of-range values rejected with 400 + fix line
	for _, bad := range []map[string]any{
		{"min_battery_percent": 2},
		{"min_battery_percent": 95},
		{"fallback_battery_minutes": 1},
		{"fallback_battery_minutes": 999},
	} {
		code, body, _ := e.do("POST", "/v1/power", "admin-secret", bad)
		if code != 400 || body["fix"] == nil {
			t.Fatalf("expected 400 with fix for %v, got %d %v", bad, code, body)
		}
	}

	// Turning off stops caffeinate and restores lid sleep
	code, body, _ = e.do("POST", "/v1/power", "admin-secret", map[string]any{"enabled": false})
	if code != 200 || body["state"] != "off" || ops.caffActive || ops.sleepOff {
		t.Fatalf("disable /v1/power: %d %v caff=%v sleepOff=%v", code, body, ops.caffActive, ops.sleepOff)
	}
}
