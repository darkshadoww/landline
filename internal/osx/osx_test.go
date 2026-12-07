package osx

// These tests start real processes and use the real Keychain under the test service name landline-gotest-osx.
// InstallAgent is not run here: it would register a real launchd job.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func gone(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

func readPid(t *testing.T, path string) int {
	t.Helper()
	for i := 0; i < 50; i++ {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 1 {
				return pid
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no pid in %s", path)
	return 0
}

// family is a shell that starts a child (the grandchild of the test), writes both pids and then sleeps.
func family(t *testing.T) (script, shellFile, childFile string) {
	dir := t.TempDir()
	shellFile, childFile = filepath.Join(dir, "shell.pid"), filepath.Join(dir, "child.pid")
	return "sleep 300 & echo $! > '" + childFile + "'; echo $$ > '" + shellFile + "'; sleep 300", shellFile, childFile
}

func assertBothGone(t *testing.T, shellFile, childFile string) {
	t.Helper()
	shell, child := readPid(t, shellFile), readPid(t, childFile)
	t.Cleanup(func() { syscall.Kill(shell, syscall.SIGKILL); syscall.Kill(child, syscall.SIGKILL) })
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !(gone(shell) && gone(child)) {
		time.Sleep(50 * time.Millisecond)
	}
	if !gone(shell) {
		t.Errorf("the shell (pid %d) is still alive", shell)
	}
	if !gone(child) {
		t.Errorf("the grandchild (pid %d) is still alive: an orphan", child)
	}
}

func TestQuickKillsTheWholeGroupOnTimeout(t *testing.T) {
	script, shellFile, childFile := family(t)
	start := time.Now()
	out, err := Quick(time.Second, "", "/bin/sh", "-c", script)
	took := time.Since(start)
	if err == nil {
		t.Errorf("Quick returned no error after its timeout (output %q)", out)
	}
	if took < 900*time.Millisecond || took > 5*time.Second {
		t.Errorf("Quick returned after %v, want about 1 s", took)
	}
	assertBothGone(t, shellFile, childFile)
}

func TestQuickEnvKillsTheWholeGroupOnTimeout(t *testing.T) {
	script, shellFile, childFile := family(t)
	start := time.Now()
	_, err := QuickEnv(time.Second, []string{"PATH=/usr/bin:/bin", "LANDLINE_GOTEST=1"}, "/bin/sh", "-c", script+" # $LANDLINE_GOTEST")
	if took := time.Since(start); err == nil || took > 5*time.Second {
		t.Errorf("QuickEnv: err=%v after %v", err, took)
	}
	assertBothGone(t, shellFile, childFile)
}

func TestCommandKillsTheWholeGroupOnCancel(t *testing.T) {
	script, shellFile, childFile := family(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := Command(ctx, "/bin/sh", "-c", script)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	shell, child := readPid(t, shellFile), readPid(t, childFile)
	if shell != cmd.Process.Pid {
		t.Fatalf("shell pid %d, process pid %d", shell, cmd.Process.Pid)
	}
	if pgid, err := syscall.Getpgid(child); err != nil || pgid != shell {
		t.Errorf("the grandchild is in group %d (%v), want the shell's own group %d", pgid, err, shell)
	}
	if mine, _ := syscall.Getpgid(os.Getpid()); mine == shell {
		t.Error("the child shares the group of the test process")
	}
	if gone(shell) || gone(child) {
		t.Fatal("the processes ended before the cancel")
	}
	cancel()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("Wait returned no error after the cancel")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return within 5 s of the cancel")
	}
	assertBothGone(t, shellFile, childFile)
}

func TestQuickPassesStdinAndReturnsOutput(t *testing.T) {
	out, err := Quick(5*time.Second, "from stdin", "/bin/cat")
	if err != nil || string(out) != "from stdin" {
		t.Errorf("out=%q err=%v", out, err)
	}
	if _, err := Quick(5*time.Second, "", "/bin/sh", "-c", "exit 4"); err == nil {
		t.Error("a failed command returned no error")
	}
}

func keychain(t *testing.T) {
	t.Helper()
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-osx")
	if Service() != "landline-gotest-osx" {
		t.Fatal("the test Keychain service is not in use")
	}
}

func TestSetSecretRefusesLineBreaksAndAnEmptyAccount(t *testing.T) {
	keychain(t)
	t.Cleanup(func() { DeleteSecret("gotest-refuse") })
	for name, c := range map[string][2]string{
		"line feed in the account":       {"gotest-refuse\nx", "v"},
		"carriage return in the account": {"gotest-refuse\rx", "v"},
		"line feed in the secret":        {"gotest-refuse", "v\ndelete-generic-password -s landline-gotest-osx"},
		"carriage return in the secret":  {"gotest-refuse", "v\rw"},
		"empty account":                  {"", "v"},
	} {
		if err := SetSecret(c[0], c[1]); err == nil {
			t.Errorf("%s was accepted", name)
		} else if strings.Contains(err.Error(), "delete-generic-password") {
			t.Errorf("%s: the error repeats the secret: %v", name, err)
		}
	}
	if v, err := GetSecret("gotest-refuse"); err == nil {
		t.Errorf("a refused write made an item: %q", v)
	}
}

func TestSecretRoundTrip(t *testing.T) {
	keychain(t)
	accounts := []string{"gotest-plain", "gotest:with colon", `gotest-"quoted"\back`}
	t.Cleanup(func() {
		for _, a := range accounts {
			DeleteSecret(a)
		}
	})
	for _, a := range accounts {
		DeleteSecret(a)
		if _, err := GetSecret(a); err == nil {
			t.Fatalf("%q exists before the test", a)
		}
		for _, secret := range []string{"first value", `p"a\ss 'word' $HOME ` + "`id`" + ` é✓`, "trailing space ", "c3a9e29c93", "0x41", `"in quotes"`, "naïve café", "x"} {
			if err := SetSecret(a, secret); err != nil {
				t.Fatalf("SetSecret(%q): %v", a, err)
			}
			got, err := GetSecret(a)
			if err != nil || got != secret {
				t.Errorf("GetSecret(%q) = %q, %v; want %q", a, got, err, secret)
			}
		}
		DeleteSecret(a)
		if v, err := GetSecret(a); err == nil {
			t.Errorf("%q is still there after DeleteSecret: %q", a, v)
		} else if strings.Contains(err.Error(), "trailing space") {
			t.Errorf("the error carries a secret: %v", err)
		}
	}
}

func TestDeleteAllSecretsEmptiesOnlyThisService(t *testing.T) {
	keychain(t)
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-osx-other")
	if err := SetSecret("gotest-keep", "kept"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-osx-other")
		DeleteSecret("gotest-keep")
	})
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-osx")
	DeleteAllSecrets()
	for _, a := range []string{"gotest-all-1", "gotest-all-2", "gotest-all-3"} {
		if err := SetSecret(a, "v"); err != nil {
			t.Fatal(err)
		}
	}
	if n := DeleteAllSecrets(); n != 3 {
		t.Errorf("DeleteAllSecrets removed %d items, want 3", n)
	}
	if _, err := GetSecret("gotest-all-2"); err == nil {
		t.Error("an item is left")
	}
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-osx-other")
	if v, err := GetSecret("gotest-keep"); err != nil || v != "kept" {
		t.Errorf("an item of another service was removed: %q %v", v, err)
	}
}

func TestPhone(t *testing.T) {
	for in, want := range map[string]string{
		"(650) 555-0100":     "+16505550100",
		"650.555.0100":       "+16505550100",
		"1 650 555 0100":     "+16505550100",
		"+1 (650) 555-0100":  "+16505550100",
		"+44 20 7946 0958":   "+442079460958",
		"  +91-98765-43210 ": "+919876543210",
		"555-0100":           "5550100",
		"12345":              "12345",
		"Person@Example.COM": "person@example.com",
		" a@b.co ":           "a@b.co",
		"":                   "",
		"Apple":              "Apple",
	} {
		if got := Phone(in); got != want {
			t.Errorf("Phone(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHandleKey(t *testing.T) {
	for in, want := range map[string]string{
		"(650) 555-0100":     "6505550100",
		"+1 650 555 0100":    "6505550100",
		"16505550100":        "6505550100",
		"+44 20 7946 0958":   "2079460958",
		"555-0100":           "5550100",
		"Person@Example.COM": "person@example.com",
		"":                   "",
	} {
		if got := HandleKey(in); got != want {
			t.Errorf("HandleKey(%q) = %q, want %q", in, got, want)
		}
	}
	if HandleKey("+1 (650) 555-0100") != HandleKey("650-555-0100") {
		t.Error("two forms of one number have different keys")
	}
}

// Dialog is only called with LANDLINE_TEST_CONSENT and LANDLINE_HOME set: without them it shows a real dialog.
func TestDialogInTestModeReturnsOnlyAListedButton(t *testing.T) {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	t.Setenv("LANDLINE_TEST_CONSENT", "Allow,Send")
	for _, c := range []struct {
		buttons []string
		want    string
	}{
		{[]string{"Deny", "Allow"}, "Allow"},
		{[]string{"Cancel", "Send"}, "Send"},
		{[]string{"Deny", "Cancel"}, ""},
		{[]string{"Allow once", "Sender", "llow"}, ""}, // a part of a word is not a match
		{nil, ""},
	} {
		start := time.Now()
		if got := Dialog("title", "text", c.buttons, 30*time.Second); got != c.want {
			t.Errorf("Dialog(%v) = %q, want %q", c.buttons, got, c.want)
		}
		if time.Since(start) > 2*time.Second {
			t.Errorf("Dialog(%v) was slow in test mode", c.buttons)
		}
	}
	t.Setenv("LANDLINE_TEST_CONSENT", "hang")
	start := time.Now()
	if got := Dialog("title", "text", []string{"Allow", "hang"}, 300*time.Millisecond); got != "" {
		t.Errorf("a dialog that nobody answers returned %q", got)
	}
	if took := time.Since(start); took < 250*time.Millisecond || took > 3*time.Second {
		t.Errorf("the hang lasted %v, want the 300 ms timeout", took)
	}
}

func TestSecretCacheAndServiceValidationAndUnescape(t *testing.T) {
	keychain(t)
	ClearSecretCache()
	t.Cleanup(func() { DeleteSecret("gotest-cache"); ClearSecretCache() })

	if err := SetSecret("gotest-cache", "v1"); err != nil {
		t.Fatal(err)
	}
	// First read populates cache; 16 concurrent reads hit cache under -race.
	if got, err := GetSecret("gotest-cache"); err != nil || got != "v1" {
		t.Fatalf("first read: %q %v", got, err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, err := GetSecret("gotest-cache"); err != nil || got != "v1" {
				t.Errorf("cached read: %q %v", got, err)
			}
		}()
	}
	wg.Wait()

	// SetSecret updates in place and invalidates cache.
	if err := SetSecret("gotest-cache", "v2"); err != nil {
		t.Fatal(err)
	}
	if got, err := GetSecret("gotest-cache"); err != nil || got != "v2" {
		t.Fatalf("after update: %q %v", got, err)
	}

	// DeleteSecret invalidates cache.
	DeleteSecret("gotest-cache")
	if _, err := GetSecret("gotest-cache"); err == nil {
		t.Fatal("cache was not invalidated after DeleteSecret")
	}

	// Reject newline in LANDLINE_KEYCHAIN service name.
	t.Setenv("LANDLINE_KEYCHAIN", "bad\nservice")
	if err := SetSecret("acct", "val"); err == nil {
		t.Error("SetSecret accepted newline in Service()")
	}
	if _, err := GetSecret("acct"); err == nil {
		t.Error("GetSecret accepted newline in Service()")
	}
}

func TestParseKeychainPasswordUnescapes(t *testing.T) {
	cases := map[string]string{
		`password: "plain"`:            `plain`,
		`password: "a\"b"`:             `a"b`,
		`password: "a\\b"`:             `a\b`,
		`password: "a\\\"b"`:           `a\"b`,
		`password: ""in quotes""`:      `"in quotes"`,
		`password: 0x615C62  "a\134b"`: `a\b`,
		`password:`:                    ``,
	}
	for raw, want := range cases {
		got, ok := parseKeychainPassword("keychain: \"login\"\n" + raw + "\n")
		if !ok || got != want {
			t.Errorf("parseKeychainPassword(%q) = (%q, %v), want (%q, true)", raw, got, ok, want)
		}
	}
}

func TestWriteAgentFileXMLEscapesLabel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	oldLabel := Label
	Label = "com.landline.test&<label>"
	t.Cleanup(func() { Label = oldLabel })

	if err := WriteAgentFile("/tmp/bin&x", home, "/tmp/log<x>"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(plistPath())
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	if !strings.Contains(got, "<key>Label</key><string>com.landline.test&amp;&lt;label&gt;</string>") {
		t.Fatalf("Label was not XML-escaped in plist:\n%s", got)
	}
}

func TestDefaultPhoneCountryOverride(t *testing.T) {
	t.Setenv("LANDLINE_COUNTRY_CODE", "")
	if got := DefaultPhoneCountry(); got != "+1" {
		t.Fatalf("default country=%q, want +1", got)
	}
	t.Setenv("LANDLINE_COUNTRY_CODE", "+44")
	if got := DefaultPhoneCountry(); got != "+44" {
		t.Fatalf("country=%q, want +44", got)
	}
	if got := Phone("7911123456"); got != "+447911123456" {
		t.Errorf("Phone(10-digit UK) = %q, want +447911123456", got)
	}
	if got := Phone("447911123456"); got != "+447911123456" {
		t.Errorf("Phone(12-digit UK) = %q, want +447911123456", got)
	}
	t.Setenv("LANDLINE_COUNTRY_CODE", "91")
	if got := DefaultPhoneCountry(); got != "+91" {
		t.Fatalf("country=%q, want +91", got)
	}
	if got := Phone("9876543210"); got != "+919876543210" {
		t.Errorf("Phone(10-digit IN) = %q, want +919876543210", got)
	}
}
