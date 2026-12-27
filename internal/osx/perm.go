package osx

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// macOS privacy permissions. Every check here is a plain read-only open of a file: it never sends an Apple
// event and never calls a framework that shows a permission dialog.

// Landline's own bundle ids. A permission reset is only ever run for these.
const (
	AppBundleID = "com.landline.app"
	CLIBundleID = "com.landline.cli"
)

// OwnBundleIDs are the only bundle ids `tccutil reset` may be run for.
var OwnBundleIDs = []string{AppBundleID, CLIBundleID}

// Read states of CanRead.
const (
	ReadOK      = "ok"      // the file opened
	ReadDenied  = "denied"  // macOS refused the read (no permission)
	ReadMissing = "missing" // the file is not there, so it says nothing about the permission
	ReadError   = "error"   // something else went wrong
)

// CanRead opens one file read-only, reads one byte and closes it. It changes nothing and shows no dialog.
func CanRead(path string) string {
	f, err := os.Open(path)
	if err != nil {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return ReadMissing
		case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EACCES):
			return ReadDenied
		}
		return ReadError
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.IsDir() {
		if _, err := f.Readdirnames(1); err != nil && (errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EPERM)) {
			return ReadDenied
		}
		return ReadOK
	}
	if _, err := f.Read(make([]byte, 1)); err != nil && (errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EPERM)) {
		return ReadDenied
	}
	return ReadOK
}

// testInstance reports whether this is a test instance (LANDLINE_HOME set). Test switches work only there.
func testInstance() bool { return os.Getenv("LANDLINE_HOME") != "" }

// NoOpen reports whether this instance must not open System Settings or run tccutil. It is a test switch:
// LANDLINE_TEST_NO_OPEN=1 in a test instance.
func NoOpen() bool { return testInstance() && os.Getenv("LANDLINE_TEST_NO_OPEN") == "1" }

// settingsPanes are the Privacy & Security panes Landline can open.
var settingsPanes = map[string]string{
	"full_disk_access": "x-apple.systempreferences:com.apple.preference.security?Privacy_AllFiles",
	"contacts":         "x-apple.systempreferences:com.apple.preference.security?Privacy_Contacts",
	"automation":       "x-apple.systempreferences:com.apple.preference.security?Privacy_Automation",
	"screen_recording": "x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture",
	"accessibility":    "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility",
}

// SettingsURL is the System Settings address of one pane, or "" for an unknown name.
func SettingsURL(pane string) string { return settingsPanes[pane] }

// OpenSettings opens one Privacy & Security pane. With the test switch it opens nothing. It returns the URL
// and whether it was opened.
func OpenSettings(pane string) (url string, opened bool, err error) {
	url = SettingsURL(pane)
	if url == "" {
		return "", false, fmt.Errorf("unknown pane %q", pane)
	}
	if NoOpen() {
		return url, false, nil
	}
	if out, err := Quick(10*time.Second, "", "/usr/bin/open", url); err != nil {
		return url, false, fmt.Errorf("could not open System Settings: %s", strings.TrimSpace(firstNonEmpty(string(out), err.Error())))
	}
	return url, true, nil
}

// tccServices maps Landline's permission names to the names tccutil uses.
var tccServices = map[string]string{
	"full_disk_access": "SystemPolicyAllFiles",
	"contacts":         "AddressBook",
	"automation":       "AppleEvents",
	"screen_recording": "ScreenCapture",
	"accessibility":    "Accessibility",
}

// TCCService is the tccutil name of one permission, or "" for an unknown name. It is never "All".
func TCCService(service string) string { return tccServices[service] }

// ResetStep is one `tccutil reset` command and how it ended.
type ResetStep struct {
	Command string `json:"command"`
	Ran     bool   `json:"ran"`
	OK      bool   `json:"ok"`
	Detail  string `json:"detail"`
}

// ResetPermission makes macOS forget one permission of Landline, so the user can grant it again. It runs
// `tccutil reset <Service> <bundle id>` for Landline's own bundle ids only: an empty bundleID means both, any
// other value must be one of them. With the test switch it runs nothing and only reports the commands.
func ResetPermission(service, bundleID string) ([]ResetStep, error) {
	svc := TCCService(service)
	if svc == "" {
		return nil, fmt.Errorf("unknown service %q", service)
	}
	ids := OwnBundleIDs
	if bundleID != "" {
		own := false
		for _, id := range OwnBundleIDs {
			own = own || id == bundleID
		}
		if !own {
			return nil, fmt.Errorf("Landline resets its own permissions only, not those of %q", bundleID)
		}
		ids = []string{bundleID}
	}
	steps := []ResetStep{}
	for _, id := range ids {
		st := ResetStep{Command: "tccutil reset " + svc + " " + id}
		if !NoOpen() {
			out, err := Quick(15*time.Second, "", "/usr/bin/tccutil", "reset", svc, id)
			st.Ran, st.OK, st.Detail = true, err == nil, strings.TrimSpace(string(out))
			if err != nil && st.Detail == "" {
				st.Detail = err.Error()
			}
		}
		steps = append(steps, st)
	}
	return steps, nil
}

// AutomationAllowed reads the user's permission database to see if Landline may control Messages. This is a
// read of a file, not an Apple event, so macOS shows nothing. The file is readable only with Full Disk Access.
// known is false when the answer cannot be read. A test instance reads LANDLINE_TCC_DB or nothing.
func AutomationAllowed() (allowed, known bool) {
	path := ""
	if testInstance() {
		path = os.Getenv("LANDLINE_TCC_DB")
	} else if home, err := os.UserHomeDir(); err == nil {
		path = filepath.Join(home, "Library", "Application Support", "com.apple.TCC", "TCC.db")
	}
	if path == "" || CanRead(path) != ReadOK {
		return false, false
	}
	db, err := OpenRO(path)
	if err != nil {
		return false, false
	}
	defer db.Close()
	var allowedCount, deniedCount int
	if err := db.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN auth_value=2 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN auth_value=0 THEN 1 ELSE 0 END), 0)
		FROM access WHERE service='kTCCServiceAppleEvents' AND client IN (?,?)
		AND indirect_object_identifier='com.apple.MobileSMS'`, AppBundleID, CLIBundleID).Scan(&allowedCount, &deniedCount); err != nil {
		return false, false
	}
	if allowedCount > 0 {
		return true, true
	}
	if deniedCount > 0 {
		return false, true
	}
	return false, false
}

// RequestAutomation triggers the native macOS Automation prompt for Apple Messages (non-destructive).
// With NoOpen() it does nothing and reports requested=false.
func RequestAutomation() (granted, requested bool, detail string, err error) {
	if NoOpen() {
		return false, false, "skipped in test mode", nil
	}
	// The script must send a real Apple event. `get name` is answered from the app bundle with no event, so
	// macOS never asks and the call always works: it proved nothing. Counting the accounts is a real event (the
	// same one the send path uses), so macOS shows its dialog when no decision is saved. The user may take a
	// while to answer the dialog.
	out, runErr := Quick(120*time.Second, "", "/usr/bin/osascript", "-e", `tell application "Messages" to return (count of accounts) as text`)
	if runErr != nil {
		msg := strings.TrimSpace(firstNonEmpty(string(out), runErr.Error()))
		if strings.Contains(msg, "-1743") || strings.Contains(strings.ToLower(msg), "not authorized") {
			msg = "macOS refused: Landline is not allowed to control Messages"
		}
		return false, true, msg, fmt.Errorf("macOS did not grant Messages automation: %s", msg)
	}
	return true, true, "Messages automation allowed", nil
}

// AppInfo says where the running program is.
type AppInfo struct {
	Path           string `json:"path"`
	InApplications bool   `json:"in_applications"`
	BundleID       string `json:"bundle_id"`
}

// RunningApp returns the app bundle the running binary is in, or the binary itself when it is not in a bundle.
func RunningApp() AppInfo {
	exe, err := os.Executable()
	if err != nil {
		return AppInfo{BundleID: CLIBundleID}
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	return appInfoFor(exe)
}

func appInfoFor(exe string) AppInfo {
	info := AppInfo{Path: exe, BundleID: CLIBundleID}
	if i := strings.Index(exe, ".app/Contents/MacOS/"); i > 0 {
		info.Path = exe[:i+len(".app")]
		info.BundleID = firstNonEmpty(bundleIDOf(info.Path), AppBundleID)
	}
	info.InApplications = strings.HasPrefix(info.Path, "/Applications/")
	return info
}
