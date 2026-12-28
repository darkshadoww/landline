package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/delty/landline/internal/updater"
)

type iosInstallStatus struct {
	State          string `json:"state"` // idle | building | installing | done | error
	DeviceName     string `json:"device_name,omitempty"`
	Detail         string `json:"detail,omitempty"`
	Error          string `json:"error,omitempty"`
	StartedAt      string `json:"started_at,omitempty"`
	FinishedAt     string `json:"finished_at,omitempty"`
	HasIOSProject  bool   `json:"has_ios_project"`
	HasLocalConfig bool   `json:"has_local_config"`
}

type iosUpdateInfo struct {
	LatestVersion string `json:"latest_version,omitempty"`
	LatestBuild   string `json:"latest_build,omitempty"`
	LatestCommit  string `json:"latest_commit,omitempty"`
	TestFlightURL string `json:"testflight_url,omitempty"`
	ReleaseURL    string `json:"release_url,omitempty"`
}

var iosInstallState struct {
	mu     sync.Mutex
	status iosInstallStatus
}

func (s *Server) updaterMgr() *updater.Manager {
	s.updaterMu.Lock()
	defer s.updaterMu.Unlock()
	if s.Updater == nil {
		s.Updater = updater.New(s.S, Version, BuildCommit, BuildTime)
	}
	return s.Updater
}

func (s *Server) iosUpdateMetadata() *iosUpdateInfo {
	mgr := s.updaterMgr()
	mgr.TriggerCheckIfStale(15 * time.Minute)
	st := mgr.Status()
	if st.Latest == nil {
		return nil
	}
	ios := st.Latest.IOS
	if ios.Version == "" && ios.Build == "" && ios.TestFlightURL == "" {
		return nil
	}
	rel := ios.ReleaseURL
	if rel == "" {
		rel = st.Latest.ReleaseURL
	}
	return &iosUpdateInfo{
		LatestVersion: ios.Version,
		LatestBuild:   ios.Build,
		LatestCommit:  ios.Commit,
		TestFlightURL: ios.TestFlightURL,
		ReleaseURL:    rel,
	}
}

func (s *Server) updateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/update/status", s.admin(s.updateStatus))
	mux.HandleFunc("/v1/update/check", s.admin(s.updateCheck))
	mux.HandleFunc("/v1/update/install", s.localAdmin(s.updateInstall))
	mux.HandleFunc("/v1/update/config", s.localAdmin(s.updateConfig))
	mux.HandleFunc("/v1/voice/install-ios", s.localAdmin(s.voiceInstallIOS))
}

func (s *Server) updateStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		fail(w, 405, "use GET", "")
		return
	}
	mgr := s.updaterMgr()
	mgr.TriggerCheckIfStale(15 * time.Minute)
	st := mgr.Status()
	writeJSON(w, 200, map[string]any{
		"ok":     true,
		"status": st,
		"ios":    s.iosUpdateMetadata(),
	})
}

func (s *Server) updateCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	st, err := s.updaterMgr().Check(r.Context())
	if err != nil {
		writeJSON(w, 502, map[string]any{
			"ok":     false,
			"error":  err.Error(),
			"fix":    "check your internet connection and try again",
			"status": st,
		})
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok":     true,
		"status": st,
		"ios":    s.iosUpdateMetadata(),
	})
}

func (s *Server) updateInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	st, err := s.updaterMgr().Install(r.Context(), "")
	if err != nil {
		writeJSON(w, 500, map[string]any{
			"ok":     false,
			"error":  err.Error(),
			"fix":    "download the latest Landline.dmg from GitHub Releases if automatic replacement failed",
			"status": st,
		})
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok":         true,
		"restarting": true,
		"status":     st,
	})
}

func (s *Server) updateConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		fail(w, 405, "use POST", "")
		return
	}
	var req struct {
		AutoUpdate *bool `json:"auto_update"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		fail(w, 400, "invalid JSON", "")
		return
	}
	mgr := s.updaterMgr()
	if req.AutoUpdate != nil {
		mgr.SetAutoUpdate(*req.AutoUpdate)
	}
	writeJSON(w, 200, map[string]any{
		"ok":     true,
		"status": mgr.Status(),
	})
}

func hasIOSLocalConfig(xcodeProj string) bool {
	if xcodeProj == "" {
		return false
	}
	cfg := filepath.Join(filepath.Dir(xcodeProj), "Config", "Local.xcconfig")
	st, err := os.Stat(cfg)
	return err == nil && !st.IsDir()
}

func currentIOSInstallStatus() iosInstallStatus {
	proj := findIOSXcodeProject()
	iosInstallState.mu.Lock()
	st := iosInstallState.status
	iosInstallState.mu.Unlock()
	if st.State == "" {
		st.State = "idle"
	}
	st.HasIOSProject = proj != ""
	st.HasLocalConfig = hasIOSLocalConfig(proj)
	return st
}

// GET/POST /v1/voice/install-ios — builds the signed iOS app locally and installs it onto a paired iPhone via devicectl.
func (s *Server) voiceInstallIOS(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, 200, map[string]any{"ok": true, "install": currentIOSInstallStatus()})
		return
	}
	if r.Method != http.MethodPost {
		fail(w, 405, "use GET or POST", "")
		return
	}
	proj := findIOSXcodeProject()
	if proj == "" {
		fail(w, 404, "iOS Xcode project not found alongside this build", "clone the repository or install Landline Voice via TestFlight")
		return
	}
	if !hasIOSLocalConfig(proj) {
		fail(w, 400, "ios/Config/Local.xcconfig is not configured", "copy ios/Config/Local.xcconfig.example to ios/Config/Local.xcconfig and set DEVELOPMENT_TEAM, or open in Xcode")
		return
	}

	iosInstallState.mu.Lock()
	if iosInstallState.status.State == "building" || iosInstallState.status.State == "installing" {
		st := iosInstallState.status
		iosInstallState.mu.Unlock()
		writeJSON(w, 200, map[string]any{"ok": true, "install": st})
		return
	}
	iosInstallState.status = iosInstallStatus{
		State:          "building",
		Detail:         "Building signed iOS app…",
		StartedAt:      time.Now().UTC().Format(time.RFC3339),
		HasIOSProject:  true,
		HasLocalConfig: true,
	}
	st := iosInstallState.status
	iosInstallState.mu.Unlock()

	go runIOSWirelessInstall(proj)
	writeJSON(w, 202, map[string]any{"ok": true, "install": st})
}

var uuidRE = regexp.MustCompile(`[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}`)

func runIOSWirelessInstall(proj string) {
	setState := func(state, device, detail, errMsg string) {
		iosInstallState.mu.Lock()
		iosInstallState.status.State = state
		if device != "" {
			iosInstallState.status.DeviceName = device
		}
		iosInstallState.status.Detail = detail
		iosInstallState.status.Error = errMsg
		if state == "done" || state == "error" {
			iosInstallState.status.FinishedAt = time.Now().UTC().Format(time.RFC3339)
		}
		iosInstallState.mu.Unlock()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// Find an available paired iPhone first.
	devOut, err := exec.CommandContext(ctx, "/usr/bin/xcrun", "devicectl", "list", "devices").CombinedOutput()
	if err != nil {
		setState("error", "", "", "could not list paired iOS devices (install Xcode command line tools)")
		return
	}
	devID, devName := parsePairedIPhone(string(devOut))
	if devID == "" {
		setState("error", "", "", "no paired iPhone found. Unlock your iPhone and connect it to this Mac via USB or Wi-Fi.")
		return
	}

	setState("building", devName, "Building signed iOS app for "+devName+"…", "")
	tmpDir, err := os.MkdirTemp("", "landline-ios-install-*")
	if err != nil {
		setState("error", devName, "", err.Error())
		return
	}
	defer os.RemoveAll(tmpDir)

	buildCmd := exec.CommandContext(ctx, "/usr/bin/xcodebuild",
		"-project", proj,
		"-scheme", "LandlineVoice",
		"-destination", "generic/platform=iOS",
		"-derivedDataPath", tmpDir,
		"-allowProvisioningUpdates",
		"build",
	)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		msg := tailNonEmpty(string(out), 3)
		setState("error", devName, "", "xcodebuild failed: "+msg)
		return
	}

	appPath := filepath.Join(tmpDir, "Build", "Products", "Debug-iphoneos", "LandlineVoice.app")
	if _, err := os.Stat(appPath); err != nil {
		setState("error", devName, "", "built LandlineVoice.app not found")
		return
	}

	setState("installing", devName, "Installing onto "+devName+"…", "")
	instCmd := exec.CommandContext(ctx, "/usr/bin/xcrun", "devicectl", "device", "install", "app", "--device", devID, appPath)
	if out, err := instCmd.CombinedOutput(); err != nil {
		msg := tailNonEmpty(string(out), 2)
		setState("error", devName, "", "install failed (keep iPhone unlocked): "+msg)
		return
	}
	setState("done", devName, "Installed latest Landline Voice on "+devName, "")
}

func parsePairedIPhone(out string) (id, name string) {
	for _, line := range strings.Split(out, "\n") {
		low := strings.ToLower(line)
		if !strings.Contains(low, "iphone") || !strings.Contains(low, "available") {
			continue
		}
		m := uuidRE.FindString(line)
		if m == "" {
			continue
		}
		fields := strings.Split(line, "  ")
		candName := strings.TrimSpace(fields[0])
		if candName == "" {
			candName = "iPhone"
		}
		return m, candName
	}
	return "", ""
}

func tailNonEmpty(s string, maxLines int) string {
	lines := []string{}
	for _, l := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(l); t != "" {
			lines = append(lines, t)
		}
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, " | ")
}

func formatVersionLabel() string {
	if BuildCommit != "" && BuildCommit != "dev" {
		c := BuildCommit
		if len(c) > 7 {
			c = c[:7]
		}
		return fmt.Sprintf("%s (%s)", Version, c)
	}
	return Version
}
