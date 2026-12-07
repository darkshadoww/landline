package osx

// These tests never open System Settings and never run tccutil: each one sets the test switch first.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func noOpen(t *testing.T) {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	t.Setenv("LANDLINE_TEST_NO_OPEN", "1")
	if !NoOpen() {
		t.Fatal("the test switch is off")
	}
}

func TestCanReadTellsMissingBlockedAndReadable(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "chat.db")
	if got := CanRead(file); got != ReadMissing {
		t.Fatalf("a file that is not there: %s", got)
	}
	os.WriteFile(file, []byte("x"), 0o600)
	if got := CanRead(file); got != ReadOK {
		t.Fatalf("a readable file: %s", got)
	}
	if got := CanRead(dir); got != ReadOK {
		t.Fatalf("a readable folder: %s", got)
	}
	if os.Getuid() != 0 {
		os.Chmod(file, 0)
		if got := CanRead(file); got != ReadDenied {
			t.Fatalf("a file the process may not read: %s", got)
		}
	}
	if b, _ := os.ReadFile(file); os.Getuid() == 0 && string(b) != "x" {
		t.Fatal("CanRead changed the file")
	}
}

func TestNoOpenNeedsATestInstance(t *testing.T) {
	t.Setenv("LANDLINE_HOME", "")
	t.Setenv("LANDLINE_TEST_NO_OPEN", "1")
	if NoOpen() {
		t.Fatal("the switch must work in a test instance only (LANDLINE_HOME set)")
	}
}

func TestOpenSettingsWithTheTestSwitchOpensNothing(t *testing.T) {
	noOpen(t)
	for pane, anchor := range map[string]string{"full_disk_access": "Privacy_AllFiles", "contacts": "Privacy_Contacts", "automation": "Privacy_Automation"} {
		url, opened, err := OpenSettings(pane)
		if err != nil || opened || url != "x-apple.systempreferences:com.apple.preference.security?"+anchor {
			t.Fatalf("%s: %q %v %v", pane, url, opened, err)
		}
	}
	if _, _, err := OpenSettings("https://example.com"); err == nil {
		t.Fatal("an unknown pane must be refused")
	}
}

func TestResetPermissionOnlyForLandlineBundleIDs(t *testing.T) {
	noOpen(t)
	steps, err := ResetPermission("full_disk_access", "")
	if err != nil || len(steps) != 2 || steps[0].Command != "tccutil reset SystemPolicyAllFiles com.landline.app" ||
		steps[1].Command != "tccutil reset SystemPolicyAllFiles com.landline.cli" || steps[0].Ran || steps[1].Ran {
		t.Fatalf("reset with the test switch: %+v %v", steps, err)
	}
	for _, service := range []string{"All", "", "Camera", "SystemPolicyAllFiles"} {
		if steps, err := ResetPermission(service, ""); err == nil {
			t.Fatalf("service %q must be refused: %+v", service, steps)
		}
	}
	for _, id := range []string{"com.apple.Terminal", "All", "com.landline.app2", " com.landline.app"} {
		if steps, err := ResetPermission("contacts", id); err == nil {
			t.Fatalf("bundle id %q must be refused: %+v", id, steps)
		}
	}
	for _, svc := range tccServices {
		if strings.EqualFold(svc, "All") {
			t.Fatal("the service All must never be in the table")
		}
	}
}

func TestAppInfoFindsTheBundle(t *testing.T) {
	a := appInfoFor("/Applications/Landline.app/Contents/MacOS/landline")
	if a.Path != "/Applications/Landline.app" || !a.InApplications || a.BundleID != AppBundleID {
		t.Fatalf("binary in the installed app: %+v", a)
	}
	a = appInfoFor("/Users/me/Downloads/Landline.app/Contents/MacOS/landline")
	if a.Path != "/Users/me/Downloads/Landline.app" || a.InApplications {
		t.Fatalf("binary in an app outside /Applications: %+v", a)
	}
	a = appInfoFor("/usr/local/bin/landline")
	if a.Path != "/usr/local/bin/landline" || a.InApplications || a.BundleID != CLIBundleID {
		t.Fatalf("plain binary: %+v", a)
	}
	if got := RunningApp(); got.Path == "" || got.BundleID == "" {
		t.Fatalf("the running test binary: %+v", got)
	}
}

func TestAutomationIsUnknownInATestInstanceWithoutAFixture(t *testing.T) {
	noOpen(t)
	t.Setenv("LANDLINE_TCC_DB", "")
	if allowed, known := AutomationAllowed(); allowed || known {
		t.Fatalf("a test instance must not read the real permission database: %v %v", allowed, known)
	}
}
