package agents

// These tests run the real installers on real files in a temp folder. LANDLINE_AGENT_HOME points the installers
// away from the user's home, and LANDLINE_HOME points the store away from the user's data.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

const existing = `{
  "zeta": {"keep": [1, 2.50, "<b>&</b>"], "n": 12345678901234567890},
  "mcpServers": {
    "chrome-devtools": {
      "command": "npx",
      "args": ["-y", "chrome-devtools-mcp@latest"],
      "env": {"A": "1"}
    },
    "another": {"url": "http://127.0.0.1:9/mcp"}
  },
  "alpha": true
}
`

type fixture struct {
	t      *testing.T
	s      *store.Store
	home   string // the redirected user home
	config string // Antigravity's MCP file
}

func setup(t *testing.T, withAntigravity bool) fixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("LANDLINE_AGENT_HOME", home)
	t.Setenv("LANDLINE_HOME", t.TempDir())
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-agents")
	s, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Close() })
	e := fixture{t, s, home, filepath.Join(home, ".gemini", "config", "mcp_config.json")}
	if withAntigravity {
		if err := os.MkdirAll(filepath.Dir(e.config), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e fixture) write(content string) {
	e.t.Helper()
	if err := os.WriteFile(e.config, []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e fixture) read() []byte {
	e.t.Helper()
	b, err := os.ReadFile(e.config)
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

// parse returns the top-level values and the mcpServers values as exact text.
func (e fixture) parse() (top, servers map[string]json.RawMessage) {
	e.t.Helper()
	b := e.read()
	if err := json.Unmarshal(b, &top); err != nil {
		e.t.Fatalf("the config is not valid JSON after the change: %v\n%s", err, b)
	}
	if err := json.Unmarshal(top["mcpServers"], &servers); err != nil {
		e.t.Fatalf("mcpServers is not an object: %v", err)
	}
	return
}

func compact(t *testing.T, b []byte) string {
	t.Helper()
	var out bytes.Buffer
	if err := json.Compact(&out, b); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func allOK(t *testing.T, rs []Result) {
	t.Helper()
	if len(rs) == 0 {
		t.Fatal("no result lines")
	}
	for _, r := range rs {
		if !r.OK {
			t.Fatalf("a step failed: %s", r.Detail)
		}
	}
}

func backups(t *testing.T, e fixture) []string {
	t.Helper()
	all, _ := os.ReadDir(filepath.Dir(e.config))
	out := []string{}
	for _, f := range all {
		if f.Name() != "mcp_config.json" && strings.Contains(f.Name(), "mcp_config.json") {
			out = append(out, f.Name())
		}
	}
	return out
}

func TestAntigravityAddKeepsOtherEntriesAndKeys(t *testing.T) {
	e := setup(t, true)
	e.write(existing)
	allOK(t, Install(e.s, "antigravity", "antigravity", "# Landline inbox skill\n"))

	top, servers := e.parse()
	var before struct {
		Zeta, Alpha json.RawMessage
		McpServers  map[string]json.RawMessage
	}
	json.Unmarshal([]byte(existing), &before)
	if compact(t, top["zeta"]) != compact(t, before.Zeta) || compact(t, top["alpha"]) != compact(t, before.Alpha) || len(top) != 3 {
		t.Fatalf("top-level keys changed: %s", e.read())
	}
	if !strings.Contains(string(e.read()), "12345678901234567890") || !strings.Contains(string(e.read()), "2.50") || !strings.Contains(string(e.read()), "<b>&</b>") {
		t.Fatalf("a value was rewritten (large number, decimal or HTML characters): %s", e.read())
	}
	for name, want := range before.McpServers {
		if compact(t, servers[name]) != compact(t, want) {
			t.Fatalf("entry %s changed: %s", name, servers[name])
		}
	}
	if len(servers) != 3 {
		t.Fatalf("want 3 entries (2 earlier + landline), got %d", len(servers))
	}
	var entry struct {
		Command string
		Args    []string
	}
	json.Unmarshal(servers["landline"], &entry)
	self, _ := os.Executable()
	if entry.Command != self || strings.Join(entry.Args, " ") != "mcp --agent antigravity" {
		t.Fatalf("Landline's entry is wrong: %s", servers["landline"])
	}
	if strings.Contains(string(e.read()), "token") {
		t.Fatal("the config must not hold a token")
	}
	// The key order of the file is kept: zeta, mcpServers, alpha; and landline is added after the earlier entries.
	text := string(e.read())
	if !(strings.Index(text, `"zeta"`) < strings.Index(text, `"mcpServers"`) && strings.Index(text, `"mcpServers"`) < strings.Index(text, `"alpha"`)) {
		t.Fatalf("top-level key order changed:\n%s", text)
	}
	if !(strings.Index(text, `"chrome-devtools"`) < strings.Index(text, `"another"`) && strings.Index(text, `"another"`) < strings.Index(text, `"landline"`)) {
		t.Fatalf("entry order changed:\n%s", text)
	}
	// One backup, with the file as it was.
	if b, err := os.ReadFile(e.config + ".before-landline"); err != nil || string(b) != existing {
		t.Fatalf("the backup is missing or differs: %v", err)
	}
	if st, _ := os.Stat(e.config); st.Mode().Perm() != 0o644 {
		t.Fatalf("the file mode changed to %v", st.Mode().Perm())
	}
	// The skill is in the folder Antigravity reads, and the list-verify step recorded the install.
	skill := filepath.Join(e.home, ".gemini", "config", "skills", "landline-inbox")
	if b, err := os.ReadFile(filepath.Join(skill, "SKILL.md")); err != nil || !strings.Contains(string(b), "Landline inbox skill") {
		t.Fatalf("skill not written: %v", err)
	}
	if !HasMCPEntry(e.config) || e.s.Get("installed.antigravity.mcp") != "1" || e.s.Get("installed.antigravity.skill") != skill {
		t.Fatal("the install was not verified and recorded")
	}
}

func TestAntigravityAddIsIdempotentWithOneBackup(t *testing.T) {
	e := setup(t, true)
	e.write(existing)
	allOK(t, Install(e.s, "antigravity", "antigravity", "skill"))
	first := e.read()
	st1, _ := os.Stat(e.config)
	for i := 0; i < 3; i++ {
		allOK(t, Install(e.s, "antigravity", "antigravity", "skill"))
	}
	if !bytes.Equal(first, e.read()) {
		t.Fatalf("a second add changed the file:\n%s", e.read())
	}
	if st2, _ := os.Stat(e.config); !st2.ModTime().Equal(st1.ModTime()) {
		t.Fatal("a second add rewrote the file")
	}
	if got := backups(t, e); len(got) != 1 || got[0] != "mcp_config.json.before-landline" {
		t.Fatalf("want exactly one backup and no temp file, got %v", got)
	}
	if b, _ := os.ReadFile(e.config + ".before-landline"); string(b) != existing {
		t.Fatal("the backup no longer holds the file from before Landline")
	}
	// A different agent id replaces the entry; the backup still holds the first original.
	allOK(t, Install(e.s, "antigravity", "antigravity-2", "skill"))
	_, servers := e.parse()
	if len(servers) != 3 || !strings.Contains(string(servers["landline"]), "antigravity-2") {
		t.Fatalf("the entry was not replaced in place: %s", e.read())
	}
	if b, _ := os.ReadFile(e.config + ".before-landline"); string(b) != existing {
		t.Fatal("a later change overwrote the backup")
	}
}

func TestAntigravityRemoveDeletesOnlyLandline(t *testing.T) {
	e := setup(t, true)
	e.write(existing)
	allOK(t, Install(e.s, "antigravity", "antigravity", "skill"))
	// The user adds an entry and a key after Landline's install. Both must stay.
	top, servers := e.parse()
	servers["later"] = json.RawMessage(`{"command":"later"}`)
	top["mcpServers"], _ = json.Marshal(servers)
	top["added"] = json.RawMessage(`"by the user"`)
	b, _ := json.Marshal(top)
	e.write(string(b))

	allOK(t, Uninstall(e.s, "antigravity"))
	top, servers = e.parse()
	if _, still := servers["landline"]; still {
		t.Fatal("Landline's entry is still there")
	}
	for _, name := range []string{"chrome-devtools", "another", "later"} {
		if _, ok := servers[name]; !ok {
			t.Fatalf("remove deleted %s", name)
		}
	}
	if len(servers) != 3 || len(top) != 4 || string(top["added"]) != `"by the user"` {
		t.Fatalf("remove changed other content: %s", e.read())
	}
	if _, err := os.Stat(filepath.Join(e.home, ".gemini", "config", "skills", "landline-inbox")); !os.IsNotExist(err) {
		t.Fatal("the skill folder was not removed")
	}
	if e.s.Get("installed.antigravity.mcp") != "" || len(Installed(e.s)) != 0 {
		t.Fatal("the store still records the install")
	}
	// A second remove has nothing recorded, so it does nothing.
	after := e.read()
	if rs := Uninstall(e.s, "antigravity"); len(rs) != 0 || !bytes.Equal(after, e.read()) {
		t.Fatalf("a second remove did something: %v", rs)
	}
}

func TestAntigravityRemoveLeavesAnEmptyButValidFile(t *testing.T) {
	e := setup(t, true) // no config file yet
	allOK(t, Install(e.s, "antigravity", "antigravity", "skill"))
	_, servers := e.parse()
	if len(servers) != 1 {
		t.Fatalf("a new file must hold Landline only: %s", e.read())
	}
	if got := backups(t, e); len(got) != 0 {
		t.Fatalf("no earlier file, so no backup; got %v", got)
	}
	if st, _ := os.Stat(e.config); st.Mode().Perm() != 0o600 {
		t.Fatalf("a new file must be private, got %v", st.Mode().Perm())
	}
	allOK(t, Uninstall(e.s, "antigravity"))
	top, servers := e.parse()
	if len(servers) != 0 || len(top) != 1 {
		t.Fatalf("want an empty mcpServers object, got %s", e.read())
	}
}

func TestAntigravityRefusesInvalidJSONUntouched(t *testing.T) {
	for name, content := range map[string]string{
		"cut off":            `{"mcpServers": {"chrome-devtools": {"command": "npx"}`,
		"trailing text":      `{"mcpServers": {}} extra`,
		"an array":           `[1, 2]`,
		"servers not object": `{"mcpServers": ["landline"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t, true)
			e.write(content)
			rs := Install(e.s, "antigravity", "antigravity", "skill")
			if len(rs) != 1 || rs[0].OK || !strings.Contains(rs[0].Detail, "did not change it") {
				t.Fatalf("want one refusal with a reason, got %+v", rs)
			}
			if string(e.read()) != content {
				t.Fatal("the invalid file was changed")
			}
			if got := backups(t, e); len(got) != 0 {
				t.Fatalf("a refused file must leave nothing behind, got %v", got)
			}
			if e.s.Get("installed.antigravity.mcp") != "" || e.s.Get("installed.antigravity.skill") != "" {
				t.Fatal("a refused install was recorded")
			}
			if changed, err := RemoveMCPEntry(e.config); err == nil || changed || string(e.read()) != content {
				t.Fatal("remove changed an invalid file")
			}
		})
	}
}

func TestAntigravityNotInstalledWritesNothing(t *testing.T) {
	e := setup(t, false) // the redirected home has no ~/.gemini/config
	rs := Install(e.s, "antigravity", "antigravity", "skill")
	if len(rs) != 1 || rs[0].OK || rs[0].Detail != "Antigravity is not installed on this Mac" {
		t.Fatalf("got %+v", rs)
	}
	if left, _ := os.ReadDir(e.home); len(left) != 0 {
		t.Fatalf("something was written: %v", left)
	}
}

func TestGrokBuildDoesNotGuessACommand(t *testing.T) {
	e := setup(t, false)
	rs := Install(e.s, "grok-build", "grok-build", "skill")
	if len(rs) != 1 || rs[0].OK {
		t.Fatalf("want one refusal, got %+v", rs)
	}
	if Kinds["grok-build"].Bin() == "" && rs[0].Detail != "Grok Build is not installed on this Mac" {
		t.Fatalf("got %q", rs[0].Detail)
	}
	if left, _ := os.ReadDir(e.home); len(left) != 0 {
		t.Fatalf("something was written: %v", left)
	}
	if rs := Uninstall(e.s, "grok-build"); len(rs) != 0 {
		t.Fatalf("nothing was installed, so nothing to remove: %+v", rs)
	}
}

func TestUnknownKindIsRefused(t *testing.T) {
	e := setup(t, false)
	if rs := Install(e.s, "no-such-agent", "x", "skill"); len(rs) != 1 || rs[0].OK {
		t.Fatalf("got %+v", rs)
	}
}

func TestEveryKindHasASkillFolderUnderTheAgentHome(t *testing.T) {
	for id, k := range Kinds {
		dir := k.SkillDir("/h")
		if k.ID != id || k.Label == "" || !strings.HasPrefix(dir, "/h/") || filepath.Base(dir) != "landline-inbox" {
			t.Errorf("kind %s: id %q, label %q, skill folder %q", id, k.ID, k.Label, dir)
		}
		if k.ConfigFile != nil && !strings.HasPrefix(k.ConfigFile("/h"), "/h/") {
			t.Errorf("kind %s writes its config outside the agent home", id)
		}
	}
	for _, id := range []string{"codex", "claude-code", "gemini", "antigravity", "grok-build"} {
		if _, ok := Kinds[id]; !ok {
			t.Errorf("kind %s is missing", id)
		}
	}
}

// Detect runs the real Spotlight query on this Mac. The ids are a contract with setup and the dashboard.
func TestDetectKeepsItsIDs(t *testing.T) {
	seen := map[string]osx.Found{}
	for _, f := range osx.Detect() {
		if _, twice := seen[f.ID]; twice {
			t.Errorf("id %s is listed twice", f.ID)
		}
		if f.Label == "" || f.Detail == "" {
			t.Errorf("%s has no label or detail", f.ID)
		}
		seen[f.ID] = f
	}
	for _, id := range []string{"codex", "claude", "gemini", "agy", "grok", "openclaw", "hermes",
		"app:chatgpt", "app:claude", "app:gemini", "app:muse", "app:antigravity", "app:grok",
		"ingress:tailscale", "ingress:cloudflared", "ingress:ngrok"} {
		if _, ok := seen[id]; !ok {
			t.Errorf("Detect no longer lists %s", id)
		}
	}
	// What Spotlight says must agree with the bundle on disk.
	for id, bundle := range map[string]string{"app:claude": "com.anthropic.claudefordesktop", "app:antigravity": "com.google.antigravity"} {
		if path := osx.AppPath(bundle); (path != "") != seen[id].OK {
			t.Errorf("%s: Detect says %v, AppPath(%s) says %q", id, seen[id].OK, bundle, path)
		}
	}
	if osx.AppPath("com.landline.no-such-app") != "" || osx.AppPath("x' || '1") != "" {
		t.Error("AppPath found an app that does not exist")
	}
}

func TestWriteSkillWritesOnlySkillMDAndRemovesStaleSymlinks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LANDLINE_HOME", home)
	dir := filepath.Join(t.TempDir(), "landline-inbox")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Simulate stale symlinks from an earlier install and a user-created real file.
	os.Symlink(filepath.Join(home, "INSTRUCTIONS.md"), filepath.Join(dir, "INSTRUCTIONS.md"))
	os.Symlink(filepath.Join(home, "LEARNINGS.md"), filepath.Join(dir, "LEARNINGS.md"))

	if err := WriteSkill(dir, "# Skill\n"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "SKILL.md")); err != nil || string(b) != "# Skill\n" {
		t.Fatalf("SKILL.md: %q %v", string(b), err)
	}
	for _, name := range []string{"INSTRUCTIONS.md", "LEARNINGS.md"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("stale symlink %s was not removed", name)
		}
		if _, err := os.Stat(filepath.Join(home, name)); !os.IsNotExist(err) {
			t.Errorf("WriteSkill must not create %s in LANDLINE_HOME", name)
		}
	}
}
