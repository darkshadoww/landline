package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func makeSignedFakeApp(t *testing.T, dir, marker string) string {
	t.Helper()
	app := filepath.Join(dir, "Landline.app")
	macos := filepath.Join(app, "Contents", "MacOS")
	if err := os.MkdirAll(macos, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(macos, "LandlineApp")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>com.landline.test</string>
<key>CFBundleExecutable</key><string>LandlineApp</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleShortVersionString</key><string>0.2.1</string>
<key>LandlineMarker</key><string>` + marker + `</string>
</dict></plist>`
	if err := os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/usr/bin/codesign", "--force", "--deep", "--sign", "-", app).CombinedOutput(); err != nil {
		t.Fatalf("codesign fake app: %v (%s)", err, out)
	}
	return app
}

func TestCompare(t *testing.T) {
	if avail, _ := Compare("0.2.0", "abc1234", "", &Manifest{Version: "0.2.1", Commit: "abc1234"}); !avail {
		t.Fatal("expected newer semver to trigger update")
	}
	if avail, _ := Compare("0.2.0", "abc1234", "", &Manifest{Version: "0.2.0", Commit: "def5678"}); !avail {
		t.Fatal("expected newer commit on same version to trigger update")
	}
	if avail, _ := Compare("0.2.0", "abc1234", "", &Manifest{Version: "0.2.0", Commit: "abc1234deadbeef"}); avail {
		t.Fatal("expected matching commit prefix to be up to date")
	}
	if avail, _ := Compare("0.2.0", "dev", "", &Manifest{Version: "0.2.0", Commit: "def5678"}); avail {
		t.Fatal("expected dev build on same version not to force update")
	}
}

func TestCompareBuildTimePreventsDowngrade(t *testing.T) {
	// Same version, different commit, local BuildTime newer than release PublishedAt -> no downgrade.
	avail, reason := Compare("0.2.0", "729f560", "2026-12-18T05:22:00Z", &Manifest{
		Version:     "0.2.0",
		Commit:      "95e5568b48b7",
		PublishedAt: "2026-12-18T04:48:46Z",
	})
	if avail {
		t.Fatalf("expected newer local build not to downgrade, got available=true reason=%q", reason)
	}
	if !strings.Contains(reason, "local build is newer than or equal to release") {
		t.Fatalf("unexpected reason for newer local build: %q", reason)
	}

	// Same version, different commit, equal BuildTime and PublishedAt -> no downgrade.
	avail, _ = Compare("0.2.0", "729f560", "2026-12-18T04:48:46Z", &Manifest{
		Version:     "0.2.0",
		Commit:      "95e5568b48b7",
		PublishedAt: "2026-12-18T04:48:46Z",
	})
	if avail {
		t.Fatal("expected equal-age local build not to downgrade")
	}

	// Same version, different commit, remote PublishedAt newer than local BuildTime -> update available.
	avail, reason = Compare("0.2.0", "95e5568", "2026-12-18T04:48:46Z", &Manifest{
		Version:     "0.2.0",
		Commit:      "729f560abc12",
		PublishedAt: "2026-12-18T05:22:00Z",
	})
	if !avail {
		t.Fatalf("expected newer remote release to trigger update, got available=false reason=%q", reason)
	}
}

func TestCheckAndInstallAtomicSwap(t *testing.T) {
	tmp := t.TempDir()
	installedDir := filepath.Join(tmp, "installed")
	stagedSrcDir := filepath.Join(tmp, "newbuild")
	if err := os.MkdirAll(installedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stagedSrcDir, 0o755); err != nil {
		t.Fatal(err)
	}

	targetApp := makeSignedFakeApp(t, installedDir, "OLD_BUILD")
	newApp := makeSignedFakeApp(t, stagedSrcDir, "NEW_BUILD")

	zipPath := filepath.Join(tmp, "Landline-0.2.1.zip")
	if out, err := exec.Command("/usr/bin/ditto", "-c", "-k", "--keepParent", newApp, zipPath).CombinedOutput(); err != nil {
		t.Fatalf("ditto zip: %v (%s)", err, out)
	}
	zipBytes, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(zipBytes)
	goodSHA := hex.EncodeToString(sum[:])

	var srvURL string
	badSHA := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest.json":
			sha := goodSHA
			if badSHA {
				sha = strings.Repeat("0", 64)
			}
			_ = json.NewEncoder(w).Encode(Manifest{
				Version: "0.2.1",
				Commit:  "beef999",
				ZipURL:  srvURL + "/Landline-0.2.1.zip",
				SHA256:  sha,
			})
		case "/Landline-0.2.1.zip":
			_, _ = w.Write(zipBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	t.Setenv("LANDLINE_UPDATE_MANIFEST_URL", srvURL+"/latest.json")
	t.Setenv("LANDLINE_APP_BUNDLE", targetApp)

	mgr := New(nil, "0.2.0", "aaaa111", "")
	restarted := ""
	mgr.OnRestart = func(appPath string) { restarted = appPath }

	// 1. Check detects update.
	st, err := mgr.Check(context.Background())
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if !st.UpdateAvailable || st.Latest == nil || st.Latest.Version != "0.2.1" {
		t.Fatalf("unexpected status: %+v", st)
	}

	// 2. Bad checksum must fail and keep OLD_BUILD intact.
	badSHA = true
	_, _ = mgr.Check(context.Background())
	if _, err := mgr.Install(context.Background(), targetApp); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch error, got: %v", err)
	}
	b, _ := os.ReadFile(filepath.Join(targetApp, "Contents", "Info.plist"))
	if !strings.Contains(string(b), "OLD_BUILD") {
		t.Fatal("target app was modified despite checksum mismatch")
	}

	// 3. Good checksum must atomically swap in NEW_BUILD and invoke restart callback.
	badSHA = false
	_, _ = mgr.Check(context.Background())
	st, err = mgr.Install(context.Background(), targetApp)
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if st.State != "restarting" || restarted != targetApp {
		t.Fatalf("expected restarting state and callback for %s, got state=%s restarted=%s", targetApp, st.State, restarted)
	}
	b, _ = os.ReadFile(filepath.Join(targetApp, "Contents", "Info.plist"))
	if !strings.Contains(string(b), "NEW_BUILD") {
		t.Fatalf("expected NEW_BUILD in updated plist, got: %s", string(b))
	}
}

func TestTriggerCheckIfStale(t *testing.T) {
	mgr := New(nil, "0.3.0", "aaaa111", "")
	// No prior check -> triggers immediately.
	mgr.TriggerCheckIfStale(15 * 60 * 1e9)
	select {
	case <-mgr.triggerCh:
	default:
		t.Fatal("expected TriggerCheckIfStale to enqueue when never checked")
	}

	// Recent check -> does not trigger.
	mgr.mu.Lock()
	mgr.lastCheck = "2099-01-01T00:00:00Z"
	mgr.mu.Unlock()
	mgr.TriggerCheckIfStale(15 * 60 * 1e9)
	select {
	case <-mgr.triggerCh:
		t.Fatal("expected TriggerCheckIfStale not to trigger for fresh check")
	default:
	}
}
