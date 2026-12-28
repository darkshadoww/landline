// Package updater checks GitHub Releases for newer Landline builds, verifies SHA-256 and
// Developer ID code signatures, atomically swaps Landline.app, and relaunches the app and daemon.
package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

const (
	DefaultManifestURL = "https://github.com/darkshadoww/landline/releases/latest/download/latest.json"
	maxManifestBytes   = 1 << 20   // 1 MiB
	maxArchiveBytes    = 250 << 20 // 250 MiB
	checkInterval      = 30 * time.Minute
	startupDelay       = 30 * time.Second
	wakePollInterval   = time.Minute
	wakeJumpThreshold  = 2 * time.Minute
	wakeNetworkDelay   = 10 * time.Second
)

type IOSManifest struct {
	Version       string `json:"version"`
	Build         string `json:"build"`
	Commit        string `json:"commit"`
	TestFlightURL string `json:"testflight_url,omitempty"`
	ReleaseURL    string `json:"release_url,omitempty"`
}

type Manifest struct {
	Version     string      `json:"version"`
	Commit      string      `json:"commit"`
	PublishedAt string      `json:"published_at"`
	ZipURL      string      `json:"zip_url"`
	DMGURL      string      `json:"dmg_url"`
	SHA256      string      `json:"sha256"`
	ReleaseURL  string      `json:"release_url"`
	IOS         IOSManifest `json:"ios"`
}

type Status struct {
	CurrentVersion  string    `json:"current_version"`
	CurrentCommit   string    `json:"current_commit"`
	BuildTime       string    `json:"build_time,omitempty"`
	AppBundle       string    `json:"app_bundle,omitempty"`
	CanSelfUpdate   bool      `json:"can_self_update"`
	AutoUpdate      bool      `json:"auto_update"`
	State           string    `json:"state"` // idle | checking | downloading | installing | restarting | error
	LastCheck       string    `json:"last_check,omitempty"`
	LastError       string    `json:"last_error,omitempty"`
	UpdateAvailable bool      `json:"update_available"`
	UpdateReason    string    `json:"update_reason"`
	Latest          *Manifest `json:"latest,omitempty"`
	ProgressLog     []string  `json:"progress_log,omitempty"`
}

type Manager struct {
	S         *store.Store
	Version   string
	Commit    string
	BuildTime string
	// OnRestart overrides the detached relaunch helper in tests.
	OnRestart func(appPath string)

	mu          sync.Mutex
	state       string
	lastError   string
	lastCheck   string
	etag        string
	latest      *Manifest
	installing  bool
	progressLog []string
	triggerCh   chan struct{}
}

func New(s *store.Store, version, commit, buildTime string) *Manager {
	m := &Manager{
		S:         s,
		Version:   strings.TrimSpace(version),
		Commit:    strings.TrimSpace(commit),
		BuildTime: strings.TrimSpace(buildTime),
		state:     "idle",
		triggerCh: make(chan struct{}, 1),
	}
	if s != nil {
		m.lastCheck = s.Get("update.last_check")
		m.etag = s.Get("update.etag")
		var cached Manifest
		if s.GetJSON("update.latest_json", &cached) && cached.Version != "" {
			m.latest = &cached
		}
	}
	return m
}

// TriggerCheck requests an immediate background update check without blocking.
func (m *Manager) TriggerCheck() {
	if m == nil || m.triggerCh == nil {
		return
	}
	select {
	case m.triggerCh <- struct{}{}:
	default:
	}
}

// TriggerCheckIfStale triggers a non-blocking background update check when no check
// has succeeded within maxAge (and no check/install is already in progress).
func (m *Manager) TriggerCheckIfStale(maxAge time.Duration) {
	if m == nil || os.Getenv("LANDLINE_NO_UPDATE_CHECK") == "1" {
		return
	}
	m.mu.Lock()
	busy := m.installing || m.state == "checking"
	last := m.lastCheck
	m.mu.Unlock()
	if busy {
		return
	}
	if t, ok := parseReleaseTime(last); ok && time.Since(t) < maxAge {
		return
	}
	m.TriggerCheck()
}

func ManifestURL() string {
	if u := strings.TrimSpace(os.Getenv("LANDLINE_UPDATE_MANIFEST_URL")); u != "" {
		return u
	}
	return DefaultManifestURL
}

// AppBundlePath returns the .app bundle containing the current executable, or LANDLINE_APP_BUNDLE if set.
func AppBundlePath() string {
	if p := strings.TrimSpace(os.Getenv("LANDLINE_APP_BUNDLE")); p != "" {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if realExe, err := filepath.EvalSymlinks(exe); err == nil {
		exe = realExe
	}
	// Expect <App>.app/Contents/MacOS/<bin>
	dir := filepath.Dir(exe)
	if filepath.Base(dir) != "MacOS" {
		return ""
	}
	contents := filepath.Dir(dir)
	if filepath.Base(contents) != "Contents" {
		return ""
	}
	bundle := filepath.Dir(contents)
	if !strings.HasSuffix(bundle, ".app") {
		return ""
	}
	return bundle
}

func (m *Manager) AutoUpdateEnabled() bool {
	if m.S != nil {
		switch m.S.Get("updates.auto") {
		case "1", "true":
			return true
		case "0", "false":
			return false
		}
	}
	// Default ON for installed Landline.app bundles; OFF for standalone dev binaries.
	return AppBundlePath() != ""
}

func (m *Manager) SetAutoUpdate(on bool) {
	if m.S == nil {
		return
	}
	if on {
		m.S.Set("updates.auto", "1")
	} else {
		m.S.Set("updates.auto", "0")
	}
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked()
}

func (m *Manager) statusLocked() Status {
	bundle := AppBundlePath()
	canSelf := bundle != ""
	if !canSelf {
		if st, err := os.Stat("/Applications/Landline.app"); err == nil && st.IsDir() {
			bundle = "/Applications/Landline.app"
			canSelf = true
		}
	}
	st := Status{
		CurrentVersion: m.Version,
		CurrentCommit:  m.Commit,
		BuildTime:      m.BuildTime,
		AppBundle:      bundle,
		CanSelfUpdate:  canSelf,
		AutoUpdate:     m.AutoUpdateEnabled(),
		State:          m.state,
		LastCheck:      m.lastCheck,
		ProgressLog:    append([]string(nil), m.progressLog...),
		LastError:      m.lastError,
		UpdateReason:   "not checked yet",
	}
	if m.latest != nil {
		cp := *m.latest
		st.Latest = &cp
		avail, reason := Compare(m.Version, m.Commit, m.BuildTime, &cp)
		st.UpdateAvailable = avail
		st.UpdateReason = reason
	}
	return st
}

// Compare reports whether manifest m is newer than curVersion/curCommit/curBuildTime.
func Compare(curVersion, curCommit, curBuildTime string, m *Manifest) (bool, string) {
	if m == nil || strings.TrimSpace(m.Version) == "" {
		return false, "no release metadata"
	}
	cmp := cmpSemver(m.Version, curVersion)
	if cmp > 0 {
		return true, fmt.Sprintf("version %s available", m.Version)
	}
	if cmp < 0 {
		return false, "ahead of published release"
	}
	cc := normalizeCommit(curCommit)
	rc := normalizeCommit(m.Commit)
	if cc != "" && rc != "" && !sameCommit(cc, rc) {
		if bt, okCur := parseReleaseTime(curBuildTime); okCur {
			if pt, okRel := parseReleaseTime(m.PublishedAt); okRel && !pt.After(bt) {
				return false, "local build is newer than or equal to release"
			}
		}
		return true, fmt.Sprintf("newer build (%s) available", shortSHA(rc))
	}
	return false, "up to date"
}

func parseReleaseTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func normalizeCommit(c string) string {
	c = strings.ToLower(strings.TrimSpace(c))
	if c == "" || c == "dev" || c == "unknown" || c == "none" {
		return ""
	}
	return c
}

func sameCommit(a, b string) bool {
	return a == b || strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

func shortSHA(c string) string {
	if len(c) > 7 {
		return c[:7]
	}
	return c
}

func cmpSemver(a, b string) int {
	pa := parseSemver(a)
	pb := parseSemver(b)
	for i := 0; i < 3; i++ {
		if pa[i] > pb[i] {
			return 1
		}
		if pa[i] < pb[i] {
			return -1
		}
	}
	return 0
}

func parseSemver(s string) [3]int {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if idx := strings.IndexAny(s, "-+"); idx >= 0 {
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	var out [3]int
	for i := 0; i < 3 && i < len(parts); i++ {
		n, _ := strconv.Atoi(parts[i])
		out[i] = n
	}
	return out
}

// Check fetches latest.json from GitHub Releases and updates the cached state.
func (m *Manager) Check(ctx context.Context) (Status, error) {
	m.mu.Lock()
	if m.installing {
		st := m.statusLocked()
		m.mu.Unlock()
		return st, nil
	}
	m.state = "checking"
	m.lastError = ""
	prevETag := m.etag
	hasCached := m.latest != nil
	m.mu.Unlock()

	if !hasCached {
		prevETag = ""
	}
	manifest, newETag, notModified, err := fetchManifest(ctx, ManifestURL(), m.Version, prevETag)
	now := store.Now()

	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastCheck = now
	if err != nil {
		m.state = "error"
		m.lastError = err.Error()
		return m.statusLocked(), err
	}
	if !notModified && manifest != nil {
		m.latest = manifest
	}
	if newETag != "" {
		m.etag = newETag
	}
	m.state = "idle"
	m.lastError = ""
	if m.S != nil {
		m.S.Set("update.last_check", now)
		if m.etag != "" {
			m.S.Set("update.etag", m.etag)
		}
		if m.latest != nil {
			m.S.SetJSON("update.latest_json", m.latest)
		}
	}
	return m.statusLocked(), nil
}

func fetchManifest(ctx context.Context, rawURL, version, prevETag string) (*Manifest, string, bool, error) {
	if err := validateDownloadURL(rawURL); err != nil {
		return nil, "", false, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", false, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Landline/"+version)
	if prevETag != "" {
		req.Header.Set("If-None-Match", prevETag)
	}
	client := &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			return validateDownloadURL(r.URL.String())
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", false, fmt.Errorf("could not reach update server: %w", err)
	}
	defer resp.Body.Close()
	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	if resp.StatusCode == http.StatusNotModified {
		return nil, etag, true, nil
	}
	if resp.StatusCode != 200 {
		return nil, "", false, fmt.Errorf("update manifest returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes))
	if err != nil {
		return nil, "", false, fmt.Errorf("could not read update manifest: %w", err)
	}
	var man Manifest
	if err := json.Unmarshal(body, &man); err != nil {
		return nil, "", false, fmt.Errorf("invalid update manifest JSON: %w", err)
	}
	if strings.TrimSpace(man.Version) == "" {
		return nil, "", false, fmt.Errorf("update manifest missing version")
	}
	return &man, etag, false, nil
}

func validateDownloadURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid update URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if scheme == "https" {
		return nil
	}
	if scheme == "http" && (host == "127.0.0.1" || host == "localhost") {
		return nil
	}
	return fmt.Errorf("update URL must use https (got %q)", raw)
}

// Install downloads, SHA-256 checks, codesign verifies, atomically swaps Landline.app, and relaunches.
func (m *Manager) Install(ctx context.Context, targetOverride string) (Status, error) {
	m.mu.Lock()
	if m.installing {
		st := m.statusLocked()
		m.mu.Unlock()
		return st, fmt.Errorf("an update is already in progress")
	}
	m.installing = true
	m.state = "checking"
	m.lastError = ""
	m.progressLog = []string{time.Now().Format("15:04:05") + " Checking release manifest…"}
	cached := m.latest
	m.mu.Unlock()

	logStep := func(msg string) {
		m.mu.Lock()
		m.progressLog = append(m.progressLog, time.Now().Format("15:04:05")+" "+msg)
		if len(m.progressLog) > 30 {
			m.progressLog = m.progressLog[len(m.progressLog)-30:]
		}
		m.mu.Unlock()
	}
	updateLastStep := func(prefix, msg string) {
		m.mu.Lock()
		line := time.Now().Format("15:04:05") + " " + msg
		if n := len(m.progressLog); n > 0 && strings.Contains(m.progressLog[n-1], prefix) {
			m.progressLog[n-1] = line
		} else {
			m.progressLog = append(m.progressLog, line)
		}
		m.mu.Unlock()
	}

	failInstall := func(err error) (Status, error) {
		m.mu.Lock()
		m.installing = false
		m.state = "error"
		m.lastError = err.Error()
		m.progressLog = append(m.progressLog, time.Now().Format("15:04:05")+" Error: "+err.Error())
		st := m.statusLocked()
		m.mu.Unlock()
		if m.S != nil {
			m.S.Log("warn", "update", "update failed", map[string]any{"error": err.Error()})
		}
		return st, err
	}

	target := strings.TrimSpace(targetOverride)
	if target == "" {
		target = AppBundlePath()
	}
	if target == "" {
		if st, err := os.Stat("/Applications/Landline.app"); err == nil && st.IsDir() {
			target = "/Applications/Landline.app"
		}
	}
	if target == "" || !strings.HasSuffix(target, ".app") {
		return failInstall(fmt.Errorf("no installed Landline.app bundle found to update; install Landline.app in /Applications first"))
	}

	man := cached
	if man == nil || man.ZipURL == "" {
		fresh, _, _, err := fetchManifest(ctx, ManifestURL(), m.Version, "")
		if err != nil {
			return failInstall(err)
		}
		man = fresh
		m.mu.Lock()
		m.latest = man
		m.lastCheck = store.Now()
		m.mu.Unlock()
		if m.S != nil {
			m.S.Set("update.last_check", store.Now())
			m.S.SetJSON("update.latest_json", man)
		}
	}
	if err := validateDownloadURL(man.ZipURL); err != nil {
		return failInstall(err)
	}
	wantSHA := strings.ToLower(strings.TrimSpace(man.SHA256))
	if len(wantSHA) != 64 {
		return failInstall(fmt.Errorf("update manifest is missing a valid SHA-256 checksum"))
	}

	m.mu.Lock()
	m.state = "downloading"
	m.mu.Unlock()
	logStep(fmt.Sprintf("Downloading v%s (%s)…", man.Version, shortSHA(man.Commit)))

	tmpDir, err := os.MkdirTemp("", "landline-update-*")
	if err != nil {
		return failInstall(fmt.Errorf("could not create temp directory: %w", err))
	}
	defer os.RemoveAll(tmpDir)

	zipPath := filepath.Join(tmpDir, "Landline.zip")
	gotSHA, err := downloadAndHash(ctx, man.ZipURL, zipPath, m.Version, func(done, total int64) {
		if total > 0 {
			updateLastStep("Downloading ", fmt.Sprintf("Downloading v%s (%s): %.1f / %.1f MB", man.Version, shortSHA(man.Commit), float64(done)/(1<<20), float64(total)/(1<<20)))
		} else {
			updateLastStep("Downloading ", fmt.Sprintf("Downloading v%s (%s): %.1f MB", man.Version, shortSHA(man.Commit), float64(done)/(1<<20)))
		}
	})
	if err != nil {
		return failInstall(err)
	}
	if gotSHA != wantSHA {
		return failInstall(fmt.Errorf("checksum mismatch: expected %s, got %s", wantSHA[:12], gotSHA[:12]))
	}
	logStep("Verified SHA-256 checksum (" + gotSHA[:12] + ")")

	m.mu.Lock()
	m.state = "installing"
	m.mu.Unlock()

	logStep("Extracting Landline.app…")
	extractDir := filepath.Join(tmpDir, "extract")
	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		return failInstall(err)
	}
	if out, err := exec.CommandContext(ctx, "/usr/bin/ditto", "-x", "-k", zipPath, extractDir).CombinedOutput(); err != nil {
		return failInstall(fmt.Errorf("could not extract update archive: %s", strings.TrimSpace(string(out))))
	}
	stagedApp := filepath.Join(extractDir, "Landline.app")
	if st, err := os.Stat(stagedApp); err != nil || !st.IsDir() {
		return failInstall(fmt.Errorf("update archive did not contain Landline.app"))
	}

	logStep("Verifying Apple Developer ID signature and notarization…")
	if err := verifyBundleSignature(stagedApp, target); err != nil {
		return failInstall(err)
	}
	logStep("Signature and notarization verified")

	logStep("Swapping " + target + "…")
	if err := atomicSwapBundle(stagedApp, target); err != nil {
		return failInstall(err)
	}

	logStep("Update installed; restarting Landline…")
	m.mu.Lock()
	m.installing = false
	m.state = "restarting"
	m.lastError = ""
	st := m.statusLocked()
	m.mu.Unlock()

	if m.S != nil {
		m.S.Set("update.last_installed_version", man.Version)
		m.S.Set("update.last_installed_commit", man.Commit)
		m.S.Log("info", "update", "installed update", map[string]any{"version": man.Version, "commit": shortSHA(man.Commit)})
	}

	if m.OnRestart != nil {
		m.OnRestart(target)
	} else {
		scheduleRelaunch(target)
	}
	return st, nil
}

type progressWriter struct {
	total    int64
	done     int64
	lastStep int64
	onTick   func(done, total int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.done += int64(len(b))
	if p.onTick != nil && (p.done-p.lastStep >= 1<<20 || (p.total > 0 && p.done >= p.total)) {
		p.lastStep = p.done
		p.onTick(p.done, p.total)
	}
	return len(b), nil
}

func downloadAndHash(ctx context.Context, rawURL, dstPath, version string, onProgress func(done, total int64)) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Landline/"+version)
	client := &http.Client{
		Timeout: 2 * time.Minute,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			return validateDownloadURL(r.URL.String())
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	pw := &progressWriter{total: resp.ContentLength, onTick: onProgress}
	limited := io.LimitReader(resp.Body, maxArchiveBytes+1)
	n, err := io.Copy(io.MultiWriter(f, h, pw), limited)
	if err != nil {
		return "", fmt.Errorf("download interrupted: %w", err)
	}
	if n > maxArchiveBytes {
		return "", fmt.Errorf("update archive exceeds safety limit (%d MB)", maxArchiveBytes>>20)
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func verifyBundleSignature(stagedApp, currentApp string) error {
	if out, err := exec.Command("/usr/bin/codesign", "--verify", "--deep", "--strict", stagedApp).CombinedOutput(); err != nil {
		return fmt.Errorf("update signature invalid: %s", strings.TrimSpace(string(out)))
	}
	curTeam := teamIdentifier(currentApp)
	if curTeam != "" {
		newTeam := teamIdentifier(stagedApp)
		if newTeam != curTeam {
			return fmt.Errorf("update signing team mismatch (installed=%s, downloaded=%s)", curTeam, newTeam)
		}
		if os.Getenv("LANDLINE_SKIP_SPCTL") != "1" {
			if out, err := exec.Command("/usr/sbin/spctl", "--assess", "--type", "execute", stagedApp).CombinedOutput(); err != nil {
				return fmt.Errorf("update failed Apple notarization check: %s", strings.TrimSpace(string(out)))
			}
		}
	}
	return nil
}

func teamIdentifier(appPath string) string {
	if appPath == "" {
		return ""
	}
	if _, err := os.Stat(appPath); err != nil {
		return ""
	}
	out, err := exec.Command("/usr/bin/codesign", "-dv", "--verbose=2", appPath).CombinedOutput()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "TeamIdentifier=") {
			v := strings.TrimSpace(strings.TrimPrefix(line, "TeamIdentifier="))
			if v != "" && v != "not set" {
				return v
			}
		}
	}
	return ""
}

// atomicSwapBundle copies stagedApp onto the same filesystem as target, then swaps via rename.
func atomicSwapBundle(stagedApp, target string) error {
	parent := filepath.Dir(target)
	pid := strconv.Itoa(os.Getpid())
	sameFS := filepath.Join(parent, ".Landline.app.staging."+pid)
	backup := filepath.Join(parent, ".Landline.app.prev."+pid)
	os.RemoveAll(sameFS)
	os.RemoveAll(backup)

	if out, err := exec.Command("/usr/bin/ditto", stagedApp, sameFS).CombinedOutput(); err != nil {
		os.RemoveAll(sameFS)
		return fmt.Errorf("could not stage update into %s (check folder permissions): %s", parent, strings.TrimSpace(string(out)))
	}

	hadTarget := false
	if _, err := os.Stat(target); err == nil {
		hadTarget = true
		if err := os.Rename(target, backup); err != nil {
			os.RemoveAll(sameFS)
			return fmt.Errorf("could not replace %s: %w", target, err)
		}
	}
	if err := os.Rename(sameFS, target); err != nil {
		if hadTarget {
			_ = os.Rename(backup, target)
		}
		os.RemoveAll(sameFS)
		return fmt.Errorf("could not move new app into place: %w", err)
	}
	if hadTarget {
		_ = os.RemoveAll(backup)
	}
	return nil
}

func scheduleRelaunch(targetApp string) {
	uid := strconv.Itoa(os.Getuid())
	pid := os.Getpid()
	label := osx.Label
	// Refresh the LaunchAgent plist if installed so AssociatedBundleIdentifiers stays up to date.
	if osx.AgentInstalled() {
		bin := filepath.Join(targetApp, "Contents", "MacOS", "landline")
		_ = osx.WriteAgentFile(bin, store.Home(), filepath.Join(store.Home(), "daemon.log"))
	}
	if os.Getenv("XPC_SERVICE_NAME") == label {
		// Running inside launchd (KeepAlive=true): flushing HTTP response then exiting cleanly lets launchd
		// spawn the newly swapped binary with a fresh PID and macOS TCC identity, without killing our own helper.
		time.AfterFunc(800*time.Millisecond, func() {
			hadApp := exec.Command("pgrep", "-x", "LandlineApp").Run() == nil || exec.Command("pgrep", "-x", "Landline").Run() == nil
			if hadApp {
				_ = exec.Command("osascript", "-e", `tell application "Landline" to quit`).Run()
				time.Sleep(400 * time.Millisecond)
				_ = exec.Command("open", "-g", "-a", targetApp, "--args", "--background").Start()
			}
			os.Exit(0)
		})
		return
	}
	// Running outside launchd (e.g. launched directly by Landline.app or CLI): detach a helper using our exact PID
	// (never `pkill -f`, which matches its own sh -c command line) so it terminates this process cleanly,
	// waits for it to release port 47600, then starts the updated binary via launchd or `open -a`.
	script := fmt.Sprintf(
		`sleep 0.9; osascript -e 'tell application "Landline" to quit' >/dev/null 2>&1 || true; kill -TERM %d >/dev/null 2>&1 || true; i=0; while [ $i -lt 25 ] && kill -0 %d >/dev/null 2>&1; do sleep 0.2; i=$((i+1)); done; kill -KILL %d >/dev/null 2>&1 || true; if [ -f "$HOME/Library/LaunchAgents/%s.plist" ]; then launchctl bootstrap "gui/%s" "$HOME/Library/LaunchAgents/%s.plist" >/dev/null 2>&1 || launchctl kickstart -k "gui/%s/%s" >/dev/null 2>&1 || true; fi; sleep 0.4; open -g -a %q --args --background >/dev/null 2>&1 || true`,
		pid, pid, pid, label, uid, label, uid, label, targetApp,
	)
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	_ = cmd.Start()
}

// RunLoop checks for updates in the background and installs automatically when AutoUpdateEnabled is true.
func (m *Manager) RunLoop(stop <-chan struct{}) {
	if os.Getenv("LANDLINE_NO_UPDATE_CHECK") == "1" {
		return
	}
	runOnce := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		st, err := m.Check(ctx)
		if err != nil {
			return
		}
		if !st.UpdateAvailable || !st.AutoUpdate || !st.CanSelfUpdate || st.Latest == nil {
			return
		}
		// Only auto-install when running from an installed .app bundle (never overwrite from a loose dev CLI).
		if AppBundlePath() == "" {
			return
		}
		sig := st.Latest.Version + ":" + shortSHA(st.Latest.Commit)
		if m.S != nil && m.S.Get("update.attempted_release") == sig {
			return
		}
		if m.S != nil {
			m.S.Log("info", "update", "auto-installing verified update", map[string]any{"version": st.Latest.Version, "commit": shortSHA(st.Latest.Commit)})
		}
		if _, err := m.Install(ctx, ""); err == nil && m.S != nil {
			m.S.Set("update.attempted_release", sig)
		}
	}

	timer := time.NewTimer(startupDelay)
	defer timer.Stop()
	select {
	case <-stop:
		return
	case <-timer.C:
		runOnce()
	}

	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()
	wakeTick := time.NewTicker(wakePollInterval)
	defer wakeTick.Stop()
	lastWall := time.Now().Round(0)
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			lastWall = time.Now().Round(0)
			runOnce()
		case <-m.triggerCh:
			lastWall = time.Now().Round(0)
			runOnce()
		case <-wakeTick.C:
			nowWall := time.Now().Round(0)
			gap := nowWall.Sub(lastWall)
			lastWall = nowWall
			if gap > wakeJumpThreshold {
				delay := time.NewTimer(wakeNetworkDelay)
				select {
				case <-stop:
					delay.Stop()
					return
				case <-delay.C:
					runOnce()
				}
			}
		}
	}
}
