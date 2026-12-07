// Package osx holds the macOS-specific pieces: Keychain, detection and the LaunchAgent.
package osx

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ---- Keychain (through /usr/bin/security; secrets never go in arguments) ----

// Service is the Keychain service name. Tests set LANDLINE_KEYCHAIN to keep a clean slate.
func Service() string {
	if s := os.Getenv("LANDLINE_KEYCHAIN"); s != "" {
		return s
	}
	return "landline"
}

const keychainTimeout = 10 * time.Second

type secretKey struct{ service, account string }

var secretCache = struct {
	sync.RWMutex
	m map[secretKey]string
}{m: map[secretKey]string{}}

// ClearSecretCache clears the in-memory Keychain cache. Tests call this to force fresh Keychain reads.
func ClearSecretCache() {
	secretCache.Lock()
	secretCache.m = map[secretKey]string{}
	secretCache.Unlock()
}

func stringsReader(v string) *strings.Reader { return strings.NewReader(v) }

// SetSecret stores a secret. The value is passed on stdin to `security -i`, not as an argument.
// A line break in service, account, or secret would start a second `security` command, so all are refused.
func SetSecret(account, secret string) error {
	svc := Service()
	if strings.ContainsAny(svc, "\n\r") || svc == "" || strings.ContainsAny(secret, "\n\r") || strings.ContainsAny(account, "\n\r") || account == "" {
		return fmt.Errorf("a Keychain service, account or secret has a line break or is empty")
	}
	quote := func(s string) string { return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"` }
	out, err := Quick(keychainTimeout, "add-generic-password -U -s "+quote(svc)+" -a "+quote(account)+" -w "+quote(secret)+"\n", "/usr/bin/security", "-i")
	if err != nil {
		return fmt.Errorf("keychain write failed: %s", strings.TrimSpace(string(out)))
	}
	// Invalidate cache entry so the next GetSecret reads and caches the stored value.
	secretCache.Lock()
	delete(secretCache.m, secretKey{svc, account})
	secretCache.Unlock()
	return nil
}

// unescapeKeychainQuoted unescapes \" and \\ sequences inside a quoted security -g password string.
func unescapeKeychainQuoted(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\') {
			b.WriteByte(s[i+1])
			i++
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func parseKeychainPassword(out string) (string, bool) {
	for _, line := range strings.Split(out, "\n") {
		if line == "password:" {
			return "", true
		}
		rest, ok := strings.CutPrefix(line, "password: ")
		if !ok {
			continue
		}
		switch {
		case rest == "":
			return "", true
		case strings.HasPrefix(rest, "0x"):
			h, _, _ := strings.Cut(rest[2:], " ")
			if b, err := hex.DecodeString(h); err == nil {
				return string(b), true
			}
		case len(rest) >= 2 && rest[0] == '"' && rest[len(rest)-1] == '"':
			return unescapeKeychainQuoted(rest[1 : len(rest)-1]), true
		}
		break
	}
	return "", false
}

// GetSecret reads a secret. It asks for the `-g` form and not `-w`: `-w` prints a secret that has a character
// outside ASCII as a hex string, with no mark that it did so, and the caller would then use the hex text as
// the secret. `-g` prints `password: "text"` or `password: 0xHEX  "escaped"`, which has one meaning.
// Successful reads are cached in memory per (Service(), account) and invalidated by SetSecret/DeleteSecret.
func GetSecret(account string) (string, error) {
	svc := Service()
	if strings.ContainsAny(svc, "\n\r") || svc == "" || strings.ContainsAny(account, "\n\r") || account == "" {
		return "", fmt.Errorf("a Keychain service or account has a line break or is empty")
	}
	key := secretKey{svc, account}
	secretCache.RLock()
	if val, ok := secretCache.m[key]; ok {
		secretCache.RUnlock()
		return val, nil
	}
	secretCache.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), keychainTimeout)
	defer cancel()
	out, err := Command(ctx, "/usr/bin/security", "find-generic-password", "-s", svc, "-a", account, "-g").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("no Keychain item for %s", account)
	}
	if val, ok := parseKeychainPassword(string(out)); ok {
		secretCache.Lock()
		secretCache.m[key] = val
		secretCache.Unlock()
		return val, nil
	}
	return "", fmt.Errorf("the Keychain item for %s could not be read", account)
}

func DeleteSecret(account string) {
	svc := Service()
	secretCache.Lock()
	delete(secretCache.m, secretKey{svc, account})
	secretCache.Unlock()
	Quick(keychainTimeout, "", "/usr/bin/security", "delete-generic-password", "-s", svc, "-a", account)
}

// DeleteAllSecrets removes every item of this service. Used by `landline reset`.
func DeleteAllSecrets() int {
	svc := Service()
	secretCache.Lock()
	for k := range secretCache.m {
		if k.service == svc {
			delete(secretCache.m, k)
		}
	}
	secretCache.Unlock()
	n := 0
	for i := 0; i < 200; i++ {
		if _, err := Quick(keychainTimeout, "", "/usr/bin/security", "delete-generic-password", "-s", svc); err != nil {
			break
		}
		n++
	}
	return n
}

// ---- detection ----

type Found struct {
	ID, Label, Detail string
	OK                bool
}

func which(names ...string) string {
	home, _ := os.UserHomeDir()
	extra := []string{"/opt/homebrew/bin", "/usr/local/bin", filepath.Join(home, "bin"), filepath.Join(home, ".local/bin")}
	for _, n := range names {
		if strings.Contains(n, "/") {
			if _, err := os.Stat(n); err == nil {
				return n
			}
			continue
		}
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
		for _, d := range extra {
			if _, err := os.Stat(filepath.Join(d, n)); err == nil {
				return filepath.Join(d, n)
			}
		}
	}
	return ""
}

// CodexPath finds the Codex CLI: PATH first, then the standalone install, then the desktop bundle.
func CodexPath() string {
	home, _ := os.UserHomeDir()
	return which("codex", filepath.Join(home, ".codex/packages/standalone/current/codex"), "/Applications/ChatGPT.app/Contents/Resources/codex", "/Applications/Codex.app/Contents/Resources/codex")
}

// apps are the agent apps Detect looks for, by bundle id: a renamed or moved app is still found.
// Grok's desktop app on this Mac is "Grok Bot.app" with the bundle id com.anysphere.sand (read with mdls, 2026-11-25).
var apps = []struct {
	ID, Label string
	Bundles   []string
}{
	{"app:chatgpt", "ChatGPT app", []string{"com.openai.codex"}},
	{"app:claude", "Claude app", []string{"com.anthropic.claudefordesktop"}},
	{"app:gemini", "Gemini app", []string{"com.google.GeminiMacOS"}},
	{"app:muse", "Muse app", []string{"com.meta.endo"}},
	{"app:antigravity", "Antigravity", []string{"com.google.antigravity"}},
	{"app:grok", "Grok app", []string{"com.anysphere.sand"}},
}

// AppPath returns the path of the app with this bundle id, or "". It asks Spotlight first.
func AppPath(bundleID string) string {
	if strings.ContainsAny(bundleID, `'"\`) {
		return ""
	}
	if p := spotlightApp(bundleID); p != "" {
		return p
	}
	return scanApps()[strings.ToLower(bundleID)]
}

func spotlightApp(bundleID string) string {
	out, err := Quick(5*time.Second, "", "/usr/bin/mdfind", "kMDItemCFBundleIdentifier == '"+bundleID+"'")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasSuffix(line, ".app") || strings.Contains(line, "/.Trash/") {
			continue
		}
		if _, err := os.Stat(line); err == nil {
			return line
		}
	}
	return ""
}

var bundleIDRe = regexp.MustCompile(`<key>CFBundleIdentifier</key>\s*<string>([^<]+)</string>`)

// scanApps is the fallback when Spotlight is off or has no index: it reads the Info.plist of each app
// in /Applications and ~/Applications. The result maps a lower-case bundle id to the app path.
func scanApps() map[string]string {
	out := map[string]string{}
	home, _ := os.UserHomeDir()
	for _, dir := range []string{"/Applications", filepath.Join(home, "Applications")} {
		paths, _ := filepath.Glob(filepath.Join(dir, "*.app"))
		for _, app := range paths {
			if id := bundleIDOf(app); id != "" {
				if _, seen := out[strings.ToLower(id)]; !seen {
					out[strings.ToLower(id)] = app
				}
			}
		}
	}
	return out
}

func bundleIDOf(app string) string {
	plist := filepath.Join(app, "Contents", "Info.plist")
	st, err := os.Stat(plist)
	if err != nil || st.Size() > 4<<20 {
		return ""
	}
	b, err := os.ReadFile(plist)
	if err != nil {
		return ""
	}
	if m := bundleIDRe.FindSubmatch(b); m != nil {
		return strings.TrimSpace(string(m[1]))
	}
	if bytes.HasPrefix(b, []byte("bplist")) { // a binary plist: let plutil read the one key
		if o, err := Quick(5*time.Second, "", "/usr/bin/plutil", "-extract", "CFBundleIdentifier", "raw", "-o", "-", plist); err == nil {
			return strings.TrimSpace(string(o))
		}
	}
	return ""
}

// Detect lists what is on this Mac. It reads nothing private.
func Detect() []Found {
	out := []Found{}
	add := func(id, label, detail string, ok bool) { out = append(out, Found{id, label, detail, ok}) }
	if p := CodexPath(); p != "" {
		add("codex", "Codex CLI", p, true)
	} else {
		add("codex", "Codex CLI", "not found", false)
	}
	for _, c := range [][2]string{{"claude", "Claude Code CLI"}, {"gemini", "Gemini CLI"}, {"agy", "Antigravity CLI"}, {"grok", "Grok Build CLI"},
		{"openclaw", "OpenClaw"}, {"hermes", "Hermes"}} {
		p := which(c[0])
		add(c[0], c[1], firstNonEmpty(p, "not found"), p != "")
	}
	var scanned map[string]string // read /Applications at most once, and only when Spotlight found nothing
	for _, a := range apps {
		path := ""
		for _, b := range a.Bundles {
			if path = spotlightApp(b); path != "" {
				break
			}
		}
		for _, b := range a.Bundles {
			if path != "" {
				break
			}
			if scanned == nil {
				scanned = scanApps()
			}
			path = scanned[strings.ToLower(b)]
		}
		add(a.ID, a.Label, map[bool]string{true: "installed", false: "not installed"}[path != ""], path != "")
	}
	for _, t := range [][2]string{{"tailscale", "Tailscale"}, {"cloudflared", "Cloudflare Tunnel"}, {"ngrok", "ngrok"}} {
		p := which(t[0])
		add("ingress:"+t[0], t[1], firstNonEmpty(p, "not installed"), p != "")
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// PortFree reports whether a loopback port can be bound.
func PortFree(addr string) bool {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return false
	}
	l.Close()
	return true
}

// Online does a short TCP check to a well-known host.
func Online() bool {
	c, err := net.DialTimeout("tcp", "1.1.1.1:443", 3*time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// ---- LaunchAgent ----

// Label is the launchd job name. A test instance (LANDLINE_HOME set) may use its own with LANDLINE_LAUNCHD_LABEL,
// so a test never replaces or removes the user's real job.
var Label = func() string {
	if l := os.Getenv("LANDLINE_LAUNCHD_LABEL"); l != "" && os.Getenv("LANDLINE_HOME") != "" && strings.HasPrefix(l, "com.landline.") {
		return l
	}
	return "com.landline.serve"
}()

func plistPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
}

// IsJob reports whether this process is the launchd job of this instance. Such a process must never boot the
// job out: launchd would stop it before it can answer or finish.
func IsJob() bool { return os.Getenv("XPC_SERVICE_NAME") == Label }

// InstallAgent makes the daemon start at login and restart after a crash. It loads the job now, so the caller
// must free the port first, or stop itself right after (the job is started again every 10 seconds).
func InstallAgent(binary, home, logPath string) error {
	if err := WriteAgentFile(binary, home, logPath); err != nil {
		return err
	}
	uid := fmt.Sprint(os.Getuid())
	Quick(15*time.Second, "", "launchctl", "bootout", "gui/"+uid+"/"+Label)
	var out []byte
	var err error
	for try := 0; try < 4; try++ { // bootstrap right after bootout can fail with "Input/output error"; it works a moment later
		if out, err = Quick(15*time.Second, "", "launchctl", "bootstrap", "gui/"+uid, plistPath()); err == nil {
			return nil
		}
		time.Sleep(time.Duration(try+1) * 700 * time.Millisecond)
	}
	return fmt.Errorf("launchctl bootstrap: %s", bytes.TrimSpace(out))
}

// WriteAgentFile writes the start-at-login file and loads nothing. It is all the running launchd job needs.
func WriteAgentFile(binary, home, logPath string) error {
	esc := func(v string) string {
		return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;").Replace(v)
	}
	userHome, _ := os.UserHomeDir()
	env := "<key>HOME</key><string>" + esc(userHome) + "</string><key>LANG</key><string>en_US.UTF-8</string>"
	// A custom home, port and the test settings must survive a restart by launchd.
	for _, k := range []string{"LANDLINE_HOME", "LANDLINE_KEYCHAIN", "LANDLINE_ADDR", "LANDLINE_QUIET_SECONDS", "LANDLINE_TEST_CONSENT", "LANDLINE_LAUNCHD_LABEL", "LANDLINE_AGENT_HOME", "LANDLINE_CLAUDE_DESKTOP_CONFIG", "LANDLINE_ADMIN_TOKEN_FILE", "LANDLINE_UI_DIR"} {
		if v := os.Getenv(k); v != "" {
			env += "<key>" + k + "</key><string>" + esc(v) + "</string>"
		}
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>` + esc(Label) + `</string>
<key>ProgramArguments</key><array><string>` + esc(binary) + `</string><string>serve</string></array>
<key>EnvironmentVariables</key><dict><key>PATH</key><string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin</string>` + env + `</dict>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/><key>ThrottleInterval</key><integer>10</integer>
<key>ProcessType</key><string>Background</string>
<key>LimitLoadToSessionType</key><string>Aqua</string>
<key>StandardOutPath</key><string>` + esc(logPath) + `</string><key>StandardErrorPath</key><string>` + esc(logPath) + `</string>
</dict></plist>
`
	if err := os.MkdirAll(filepath.Dir(plistPath()), 0o755); err != nil {
		return err
	}
	return os.WriteFile(plistPath(), []byte(plist), 0o644)
}

func AgentInstalled() bool { _, err := os.Stat(plistPath()); return err == nil }

func UninstallAgent() {
	Quick(15*time.Second, "", "launchctl", "bootout", "gui/"+fmt.Sprint(os.Getuid())+"/"+Label)
	os.Remove(plistPath())
}
