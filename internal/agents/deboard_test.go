package agents

// Deboarding on real files in a temp folder (see agents_test.go for the fixture).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func stepsOK(t *testing.T, steps []Step) {
	t.Helper()
	if len(steps) != 2 {
		t.Fatalf("want one MCP step and one skill step, got %+v", steps)
	}
	for _, st := range steps {
		if !st.OK || st.Step == "" || st.Detail == "" {
			t.Fatalf("step %+v", st)
		}
	}
}

func TestDeboardAntigravityRemovesEntryAndSkillAndVerifiesZero(t *testing.T) {
	e := setup(t, true)
	e.write(existing)
	allOK(t, Install(e.s, "antigravity", "antigravity", "# skill\n"))
	skill := filepath.Join(e.home, ".gemini", "config", "skills", "landline-inbox")
	if n, _ := MCPEntries("antigravity"); n != 1 || len(SkillDirs(e.s, "antigravity")) != 1 {
		t.Fatalf("before: %d entries, skill folders %v", n, SkillDirs(e.s, "antigravity"))
	}
	// User rules files in Landline's data folder must stay untouched by Deboard.
	for _, f := range []string{"INSTRUCTIONS.md", "LEARNINGS.md"} {
		if err := os.WriteFile(filepath.Join(os.Getenv("LANDLINE_HOME"), f), []byte("user data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// WriteSkill writes ONLY SKILL.md (never symlinks or 0-byte INSTRUCTIONS.md).
	for _, f := range []string{"INSTRUCTIONS.md", "LEARNINGS.md"} {
		if _, err := os.Lstat(filepath.Join(skill, f)); !os.IsNotExist(err) {
			t.Errorf("WriteSkill created %s in skill dir; want SKILL.md only", f)
		}
	}
	steps := Deboard(e.s, "antigravity", "antigravity")
	stepsOK(t, steps)
	if !strings.Contains(steps[0].Detail, "0 Landline entries") || !strings.Contains(steps[1].Detail, "0 skill folders") {
		t.Errorf("the steps do not report the check: %+v", steps)
	}
	if n, why := MCPEntries("antigravity"); n != 0 {
		t.Errorf("%d entries left (%s)", n, why)
	}
	_, servers := e.parse()
	if len(servers) != 2 || servers["chrome-devtools"] == nil || servers["another"] == nil {
		t.Errorf("the other entries changed: %s", e.read())
	}
	if _, err := os.Lstat(skill); err == nil || len(SkillDirs(e.s, "antigravity")) != 0 {
		t.Error("the skill folder is still there")
	}
	if len(Installed(e.s)) != 0 {
		t.Errorf("the store still lists installs: %v", Installed(e.s))
	}
	// The rules files are Landline's own copies in its data folder; the links are gone, the copies stay until a reset.
	for _, f := range []string{"INSTRUCTIONS.md", "LEARNINGS.md"} {
		if _, err := os.Stat(filepath.Join(os.Getenv("LANDLINE_HOME"), f)); err != nil {
			t.Errorf("%s in the data folder was removed with the link", f)
		}
	}
	// A second run finds nothing and says so.
	again := Deboard(e.s, "antigravity", "antigravity")
	stepsOK(t, again)
	if !strings.Contains(again[0].Detail, "no Landline entry") {
		t.Errorf("second run: %+v", again)
	}
}

func TestDeboardRemovesAnUnrecordedEntryOnlyWhenItNamesTheAgent(t *testing.T) {
	e := setup(t, true)
	e.write(`{"mcpServers":{"landline":{"command":"/somewhere/landline","args":["mcp","--agent","antigravity"]}}}`)
	if steps := Deboard(e.s, "antigravity", "antigravity"); !steps[0].OK || HasMCPEntry(e.config) {
		t.Errorf("an entry that names this agent was left: %+v", steps[0])
	}
	other := `{"mcpServers":{"landline":{"command":"/somewhere/landline","args":["mcp","--agent","another"]}}}`
	e.write(other)
	steps := Deboard(e.s, "antigravity", "antigravity")
	if steps[0].OK || !strings.Contains(steps[0].Detail, "did not add") || string(e.read()) != other {
		t.Errorf("an entry of another agent: %+v, file %s", steps[0], e.read())
	}
	if n, _ := MCPEntries("antigravity"); n != 1 {
		t.Errorf("MCPEntries = %d, want 1", n)
	}
}

func TestDeboardReportsAFileThatIsNotJSONAndLeavesIt(t *testing.T) {
	e := setup(t, true)
	e.write("{not json")
	steps := Deboard(e.s, "antigravity", "antigravity")
	if steps[0].OK || !strings.Contains(steps[0].Detail, "not valid JSON") || string(e.read()) != "{not json" {
		t.Errorf("step %+v, file %s", steps[0], e.read())
	}
	if n, why := MCPEntries("antigravity"); n != -1 || why == "" {
		t.Errorf("MCPEntries = %d %q, want -1 with a reason", n, why)
	}
}

func TestDeboardSkillKeepsAFileTheUserAdded(t *testing.T) {
	e := setup(t, true)
	allOK(t, Install(e.s, "antigravity", "antigravity", "# skill\n"))
	skill := filepath.Join(e.home, ".gemini", "config", "skills", "landline-inbox")
	if err := os.WriteFile(filepath.Join(skill, "my-notes.md"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	steps := Deboard(e.s, "antigravity", "antigravity")
	if steps[1].OK || !strings.Contains(steps[1].Detail, "my-notes.md") {
		t.Errorf("the skill step: %+v", steps[1])
	}
	entries, _ := os.ReadDir(skill)
	if len(entries) != 1 || entries[0].Name() != "my-notes.md" {
		t.Errorf("the folder should hold only the user's file: %v", entries)
	}
}

func TestDeboardSkillFolderThatIsALinkRemovesOnlyTheLink(t *testing.T) {
	e := setup(t, true)
	target := filepath.Join(t.TempDir(), "shared-skill")
	os.MkdirAll(target, 0o755)
	os.WriteFile(filepath.Join(target, "SKILL.md"), []byte("# shared\n"), 0o644)
	link := filepath.Join(e.home, ".gemini", "config", "skills", "landline-inbox")
	os.MkdirAll(filepath.Dir(link), 0o755)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	steps := Deboard(e.s, "antigravity", "antigravity")
	if !steps[1].OK {
		t.Errorf("the skill step: %+v", steps[1])
	}
	if _, err := os.Lstat(link); err == nil {
		t.Error("the link is still there")
	}
	if _, err := os.Stat(filepath.Join(target, "SKILL.md")); err != nil {
		t.Error("the folder behind the link was emptied")
	}
}

// The outputs below are the real `mcp list` outputs of Codex, Claude Code and Gemini CLI (2026-11-25).
func TestListedReadsTheEntryNameNotAPath(t *testing.T) {
	for out, want := range map[string]bool{
		"Name      Command        Args               Env  Cwd  Status   Auth\nlandline  /usr/bin/true  mcp --agent codex  -    -    enabled  Unsupported": true,
		"Checking MCP server health…\n\nlandline: /usr/bin/true mcp --agent claude-code - ✘ Failed to connect":                                            true,
		"Configured MCP servers:\n\n○ landline: /usr/bin/true mcp --agent gemini-cli (stdio) - Disabled":                                                  true,
		"No MCP servers configured yet. Try `codex mcp add my-tool -- my-command`.":                                                                       false,
		"No MCP servers configured. Use `claude mcp add` to add a server.":                                                                                false,
		"notes: /Users/me/delty-inc/landline/bin/tool serve - ✓ Connected":                                                                                false,
		"Name   Command                         Args\nother  /Users/me/landline/bin/landline  mcp":                                                        false,
		"": false,
	} {
		if got := Listed(out); got != want {
			t.Errorf("Listed(%q) = %v, want %v", out, got, want)
		}
	}
}

func TestSelfIsOverriddenOnlyInATestInstance(t *testing.T) {
	exe, _ := os.Executable()
	t.Setenv("LANDLINE_AGENT_HOME", "")
	t.Setenv("LANDLINE_SELF", "/usr/bin/true")
	if Self() != exe {
		t.Errorf("LANDLINE_SELF was honored without LANDLINE_AGENT_HOME: %s", Self())
	}
	t.Setenv("LANDLINE_AGENT_HOME", t.TempDir())
	if Self() != "/usr/bin/true" {
		t.Errorf("Self() = %s", Self())
	}
}
