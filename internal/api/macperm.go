package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/delty/landline/internal/awake"
	"github.com/delty/landline/internal/calls"
	"github.com/delty/landline/internal/imsg"
	"github.com/delty/landline/internal/osx"
)

// macOS permissions and retention. Admin token only and this Mac only: guard hides these paths
// from outside, and localAdmin refuses again in case a path is ever opened by mistake.

func (s *Server) macRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/permissions", s.localAdmin(s.macPermissions))
	mux.HandleFunc("/v1/permissions/open", s.localAdmin(s.macPermissionsOpen))
	mux.HandleFunc("/v1/permissions/request", s.localAdmin(s.macPermissionsRequest))
	mux.HandleFunc("/v1/permissions/reset", s.localAdmin(s.macPermissionsReset))
	mux.HandleFunc("/v1/permissions/reveal", s.localAdmin(s.macPermissionsReveal))
	mux.HandleFunc("/v1/permissions/start-at-login", s.localAdmin(s.macStartAtLogin))
	mux.HandleFunc("/v1/power", s.localAdmin(s.macPower))
	mux.HandleFunc("/v1/power/authorize-closed-lid", s.localAdmin(s.macPowerAuthorizeClosedLid))
	mux.HandleFunc("/v1/retention", s.localAdmin(s.retention))
}

// localAdmin is admin plus a second check that the request did not come from outside this Mac.
func (s *Server) localAdmin(h http.HandlerFunc) http.HandlerFunc {
	return s.admin(func(w http.ResponseWriter, r *http.Request) {
		if s.remote(r) {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	})
}

// anyBody reads a JSON object whose values may be text or numbers.
func anyBody(r *http.Request) map[string]any {
	m := map[string]any{}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	json.Unmarshal(b, &m)
	return m
}

// text returns one field of a JSON body as text. A number comes back without a decimal point when it has none.
func text(m map[string]any, k string) string {
	switch v := m[k].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	}
	return ""
}

// ---- macOS permissions ----

type macPerm struct {
	Granted bool   `json:"granted"`
	Detail  string `json:"detail"`
}

type protectedFile struct{ name, path string }

func testInstance() bool { return os.Getenv("LANDLINE_HOME") != "" }

// fullDiskFiles are the files only a program with Full Disk Access can read. A test instance looks at its
// fixture paths only.
func fullDiskFiles() []protectedFile {
	files := []protectedFile{{"the Messages database", imsg.DBPath()}, {"the call history", calls.DBPath()}}
	if !testInstance() {
		if home, err := os.UserHomeDir(); err == nil {
			files = append(files, protectedFile{"the macOS permission database", filepath.Join(home, "Library", "Application Support", "com.apple.TCC", "TCC.db")})
		}
	}
	return files
}

// addressBookFiles are the Contacts databases. LANDLINE_ADDRESSBOOK_DIR replaces the folder in a test instance.
func addressBookFiles() []string {
	root := ""
	if p := os.Getenv("LANDLINE_ADDRESSBOOK_DIR"); p != "" && testInstance() {
		root = p
	} else if home, err := os.UserHomeDir(); err == nil {
		root = filepath.Join(home, "Library", "Application Support", "AddressBook")
	}
	out, _ := filepath.Glob(filepath.Join(root, "Sources", "*", "AddressBook-v22.abcddb"))
	return append(out, filepath.Join(root, "AddressBook-v22.abcddb"))
}

// probeFiles opens each file read-only. A refused read decides the answer; one good read is enough otherwise.
func probeFiles(files []protectedFile, fixHint string) macPerm {
	read := ""
	for _, f := range files {
		switch osx.CanRead(f.path) {
		case osx.ReadDenied:
			return macPerm{false, "macOS blocked the read of " + f.name + ". " + fixHint}
		case osx.ReadOK:
			if read == "" {
				read = f.name
			}
		}
	}
	if read != "" {
		return macPerm{true, "read works: " + read}
	}
	return macPerm{false, "cannot tell: the files this permission protects are not on this Mac"}
}

// macPermissionState checks each permission without a dialog: it only opens files read-only.
func (s *Server) macPermissionState() map[string]any {
	fda := probeFiles(fullDiskFiles(), "Turn on Landline in System Settings, Privacy & Security, Full Disk Access")

	var contacts macPerm
	fixture := testInstance() && os.Getenv("LANDLINE_ADDRESSBOOK_DIR") != ""
	// Always reload Contacts live if an earlier read failed (e.g. before Full Disk Access was granted).
	if (fixture || fda.Granted) && s.Book != nil && (s.Book.Err() != nil || s.Book.Count() == 0) {
		s.Book.Reload()
	}
	switch {
	case s.Book != nil && s.Book.Err() == nil && s.Book.Count() > 0:
		contacts = macPerm{true, fmt.Sprintf("read works (%d contacts)", s.Book.Count())}
	case fixture || fda.Granted:
		files := []protectedFile{}
		for _, p := range addressBookFiles() {
			files = append(files, protectedFile{"the Contacts database", p})
		}
		if !fixture && s.Book != nil && s.Book.Err() != nil {
			contacts = macPerm{false, "Could not read Contacts: " + s.Book.Err().Error()}
		} else {
			contacts = probeFiles(files, "Grant Contacts access or Full Disk Access in System Settings.")
		}
	default:
		// Without Full Disk Access a read of the Contacts folder could make macOS ask the user, so it is not tried.
		contacts = macPerm{false, "Grant Full Disk Access first so Landline can read your Contacts."}
	}

	// Three sources, best first. (1) macOS itself, asked now, with no dialog; it answers only while Messages runs.
	// (2) The permission database, readable only with Full Disk Access. (3) The last real call to Messages that
	// macOS allowed (Request Access). The text says which source gave the answer.
	// GET /v1/permissions is strictly read-only and never mutates SQLite.
	automation := macPerm{false, "not decided yet: click Request Access and macOS asks you"}
	switch live := osx.AutomationLive(); live {
	case osx.AutomationYes:
		automation = macPerm{true, "macOS confirms it now: Landline may control Messages"}
	case osx.AutomationNo:
		automation = macPerm{false, "macOS says no: turn Messages on for Landline in System Settings, Privacy & Security, Automation"}
	case osx.AutomationUndecided:
	default:
		if allowed, known := osx.AutomationAllowed(); known {
			if allowed {
				automation = macPerm{true, "Allowed to control Apple Messages (saved decision in the macOS permission database)"}
			} else {
				automation = macPerm{false, "denied in System Settings -> Privacy & Security -> Automation"}
			}
		} else if at := s.S.Get(automationProof); at != "" {
			automation = macPerm{true, "a real call to Messages worked at " + at + ". Messages is not open now, so macOS cannot confirm it live"}
		}
	}

	screenRec := macPerm{false, "Click Request Access to prompt macOS, or add Landline in System Settings -> Privacy & Security -> Screen & System Audio Recording."}
	accessibility := macPerm{false, "Click Request Access to prompt macOS, or enable Landline in System Settings -> Privacy & Security -> Accessibility."}
	if !testInstance() || os.Getenv("LANDLINE_GATE_DRIVER") != "" {
		p := s.browserGate().Permissions(context.Background())
		if !p.DriverFound {
			screenRec = macPerm{false, "Capture driver not found in Landline.app"}
			accessibility = macPerm{false, "Capture driver not found in Landline.app"}
		} else {
			if p.ScreenRecording {
				screenRec = macPerm{true, "macOS confirms it now: Landline may capture screen regions"}
			}
			if p.Accessibility {
				accessibility = macPerm{true, "macOS confirms it now: Landline may send clicks and keystrokes"}
			}
		}
	}

	return map[string]any{
		"full_disk_access": fda,
		"contacts":         contacts,
		"automation":       automation,
		"screen_recording": screenRec,
		"accessibility":    accessibility,
		"start_at_login":   map[string]any{"on": osx.AgentInstalled()},
		"app":              osx.RunningApp(),
	}
}

func (s *Server) macPermissions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		fail(w, 405, "use GET to read the permissions", "to open a settings pane: POST /v1/permissions/open")
		return
	}
	writeJSON(w, 200, s.macPermissionState())
}

const permNames = "full_disk_access, contacts, automation, screen_recording or accessibility"

// automationProof holds the time of the last real call to Messages that macOS allowed. Empty: none, or refused since.
const automationProof = "perm.automation.event" // (not perm.automation.ok: that key held results of a probe that sent no Apple event)

func (s *Server) macPermissionsOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST to open a settings pane", `send {"pane":"full_disk_access"}`)
		return
	}
	pane := text(anyBody(r), "pane")
	if osx.SettingsURL(pane) == "" {
		fail(w, 400, "unknown settings pane", "use "+permNames)
		return
	}
	url, opened, err := osx.OpenSettings(pane)
	if err != nil {
		fail(w, 500, err.Error(), "open System Settings yourself, then Privacy & Security")
		return
	}
	s.S.Log("info", "permissions", "settings pane opened", map[string]any{"pane": pane, "opened": opened})
	writeJSON(w, 200, map[string]any{"ok": true, "pane": pane, "url": url, "opened": opened})
}

func (s *Server) macPermissionsRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST to request a permission", `send {"permission":"automation"}`)
		return
	}
	perm := text(anyBody(r), "permission")
	switch perm {
	case "automation":
		granted, requested, detail, err := osx.RequestAutomation()
		s.S.Log("info", "permissions", "automation requested", map[string]any{"granted": granted, "requested": requested})
		if err != nil {
			s.S.Set(automationProof, "")
			fail(w, 403, err.Error(), "Open System Settings -> Privacy & Security -> Automation and enable Messages for Landline.")
			return
		}
		if granted {
			s.S.Set(automationProof, time.Now().Format("2006-01-02 15:04"))
		}
		writeJSON(w, 200, map[string]any{"ok": true, "permission": "automation", "granted": granted, "requested": requested, "detail": detail})
	case "contacts":
		if s.Book != nil {
			s.Book.Reload()
			if s.Book.Err() == nil && s.Book.Count() > 0 {
				writeJSON(w, 200, map[string]any{"ok": true, "permission": "contacts", "granted": true, "detail": fmt.Sprintf("Read verified (%d contacts)", s.Book.Count())})
				return
			}
		}
		url, opened, _ := osx.OpenSettings("contacts")
		writeJSON(w, 200, map[string]any{"ok": true, "permission": "contacts", "granted": false, "opened": opened, "url": url,
			"detail": "Opened Contacts settings. If Landline is not listed, click Mac Permissions -> Allow Contacts in Landline.app to trigger the macOS prompt."})
	case "accessibility", "screen_recording":
		if osx.NoOpen() {
			writeJSON(w, 200, map[string]any{"ok": true, "permission": perm, "granted": false, "requested": false, "detail": "skipped in test mode"})
			return
		}
		granted, requested, err := s.browserGate().RequestPermission(r.Context(), perm)
		s.S.Log("info", "permissions", perm+" requested", map[string]any{"granted": granted, "requested": requested})
		if err != nil {
			url, opened, _ := osx.OpenSettings(perm)
			writeJSON(w, 200, map[string]any{"ok": true, "permission": perm, "granted": false, "requested": requested, "opened": opened, "url": url,
				"detail": "Opened System Settings. Enable Landline there to finish."})
			return
		}
		detail := "macOS prompt triggered. Enable Landline in the dialog or System Settings."
		if granted {
			detail = "Permission granted"
		}
		writeJSON(w, 200, map[string]any{"ok": true, "permission": perm, "granted": granted, "requested": requested, "detail": detail})
	default:
		fail(w, 400, "unknown permission "+perm, "use automation, contacts, screen_recording or accessibility")
	}
}

func (s *Server) macPermissionsReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST to reset a permission", `send {"service":"full_disk_access"}`)
		return
	}
	in := anyBody(r)
	service := text(in, "service")
	if osx.TCCService(service) == "" { // "All" and every other name end here
		fail(w, 400, "unknown permission", "use "+permNames)
		return
	}
	steps, err := osx.ResetPermission(service, text(in, "bundle_id"))
	if err != nil {
		fail(w, 400, err.Error(), "leave bundle_id out, or use "+strings.Join(osx.OwnBundleIDs, " or "))
		return
	}
	if service == "automation" {
		s.S.Set(automationProof, "")
	}
	commands, ran := []string{}, false
	for _, st := range steps {
		commands = append(commands, st.Command)
		ran = ran || st.Ran
	}
	s.S.Log("info", "permissions", "permission reset", map[string]any{"service": service, "ran": ran, "commands": len(commands)})
	writeJSON(w, 200, map[string]any{"ok": true, "service": service, "ran": ran, "commands": commands, "results": steps,
		"note": "macOS forgot this permission for Landline. Grant it again in System Settings, then restart Landline"})
}

func (s *Server) macPermissionsReveal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST to reveal Landline.app in Finder", "")
		return
	}
	path := osx.RunningApp().Path
	if path == "" {
		path = "/Applications/Landline.app"
	}
	if _, err := os.Stat(path); err != nil {
		fail(w, 404, "Landline.app was not found at "+path, "install Landline.app in /Applications first")
		return
	}
	if !testInstance() {
		if err := osx.Command(r.Context(), "/usr/bin/open", "-R", path).Run(); err != nil {
			fail(w, 500, "could not reveal Landline.app in Finder: "+err.Error(), "open /Applications in Finder manually")
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "path": path})
}

// ---- keep Mac awake ----

func (s *Server) awakeManager() *awake.Manager {
	if s.Awake != nil {
		return s.Awake
	}
	return awake.New(s.S, func(level, msg string, data any) { s.S.Log(level, "power", msg, data) })
}

func (s *Server) macPower(w http.ResponseWriter, r *http.Request) {
	mgr := s.awakeManager()
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, 200, mgr.Status(r.Context()))
	case http.MethodPost:
		in := anyBody(r)
		cfg := mgr.LoadConfig()
		if v, ok := in["enabled"]; ok {
			cfg.Enabled = asBool(v)
		}
		if v, ok := in["closed_lid"]; ok {
			cfg.ClosedLid = asBool(v)
		}
		if raw := text(in, "min_battery_percent"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < awake.MinBatteryPercentFloor || n > awake.MaxBatteryPercentCeil {
				fail(w, 400, fmt.Sprintf("min_battery_percent must be between %d and %d", awake.MinBatteryPercentFloor, awake.MaxBatteryPercentCeil), "choose a battery floor between 5% and 80%")
				return
			}
			cfg.MinBatteryPercent = n
		}
		if raw := text(in, "fallback_battery_minutes"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < awake.MinFallbackBatteryMinutes || n > awake.MaxFallbackBatteryMinutes {
				fail(w, 400, fmt.Sprintf("fallback_battery_minutes must be between %d and %d", awake.MinFallbackBatteryMinutes, awake.MaxFallbackBatteryMinutes), "choose a duration between 5 and 480 minutes")
				return
			}
			cfg.FallbackBatteryMinutes = n
		}
		st := mgr.SaveConfig(cfg)
		s.S.Log("info", "power", "power config updated", map[string]any{
			"enabled": cfg.Enabled, "closed_lid": cfg.ClosedLid, "min_battery_percent": cfg.MinBatteryPercent, "fallback_battery_minutes": cfg.FallbackBatteryMinutes, "state": st.State,
		})
		writeJSON(w, 200, st)
	default:
		fail(w, 405, "use GET or POST", "")
	}
}

func (s *Server) macPowerAuthorizeClosedLid(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST to authorize closed-lid wake", "")
		return
	}
	mgr := s.awakeManager()
	st, err := mgr.AuthorizeClosedLid(r.Context())
	if err != nil {
		fail(w, 400, err.Error(), "approve the macOS administrator prompt to allow Landline to toggle pmset disablesleep")
		return
	}
	writeJSON(w, 200, st)
}

// ---- retention ----

func (s *Server) retention(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		v := text(anyBody(r), "days")
		days, err := strconv.Atoi(v)
		if v == "" || err != nil || days < 0 || days > 36500 {
			fail(w, 400, "days must be a whole number, 0 or more", "use 0 to keep everything, or a number of days such as 90")
			return
		}
		if err := s.S.SetRetentionDays(days); err != nil {
			fail(w, 400, err.Error(), "use 0 to keep everything, or a number of days such as 90")
			return
		}
		s.S.Log("info", "store", "retention changed", map[string]any{"retention_days": days})
	}
	writeJSON(w, 200, map[string]any{"days": s.S.RetentionDays(), "db_bytes": s.S.Size()})
}
