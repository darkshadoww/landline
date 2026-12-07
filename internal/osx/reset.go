package osx

// Helpers for `landline reset`: they let a reset remove only what belongs to this Landline instance, and
// check afterwards that it is gone.

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// AgentFile is the path of the start-at-login file of this instance.
func AgentFile() string { return plistPath() }

// AgentOwned reports whether the start-at-login file exists and belongs to this instance: the data folder
// written in it (LANDLINE_HOME, absent for the default folder) is the one this process uses. A test instance
// that shares the label of the real service therefore never removes the real service.
func AgentOwned() bool {
	b, err := os.ReadFile(plistPath())
	if err != nil {
		return false
	}
	home := ""
	if _, rest, ok := strings.Cut(string(b), "<key>LANDLINE_HOME</key><string>"); ok {
		v, _, _ := strings.Cut(rest, "</string>")
		home = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&quot;", `"`, "&amp;", "&").Replace(v)
	}
	return home == os.Getenv("LANDLINE_HOME")
}

// RemoveAgentFile deletes the start-at-login file and leaves the running job alone. The daemon uses it during
// a reset: it must answer the request before launchd stops it.
func RemoveAgentFile() error {
	if err := os.Remove(plistPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Bootout stops the launchd job of this instance. When the caller is that job, launchd stops the caller.
func Bootout() {
	Quick(15*time.Second, "", "launchctl", "bootout", "gui/"+fmt.Sprint(os.Getuid())+"/"+Label)
}

// SecretsLeft reports whether the Keychain still holds an item of this instance's service.
func SecretsLeft() bool {
	_, err := Quick(keychainTimeout, "", "/usr/bin/security", "find-generic-password", "-s", Service())
	return err == nil
}
