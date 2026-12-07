// Package agents installs Landline into the agent programs on this Mac, and removes it again.
// Rule: use the agent's own command to change its config, never edit a file by hand when a command exists;
// record what was done; undo exactly that. Nothing here holds a token: the entry starts `landline mcp --agent <id>`,
// which reads the token from the Keychain at run time.
package agents

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

// Kind describes one agent program that takes a local MCP command.
type Kind struct {
	ID, Label string
	Bin       func() string
	Add       func(bin, self, agent string) [][]string // commands that add the entry (the first that works wins)
	Remove    func(bin string) [][]string
	List      []string // command that lists entries; its output must name "landline" after Add
	SkillDir  func(home string) string
	// ConfigFile is set for a program that has no command for its MCP list: Landline edits this JSON file (see mcpfile.go).
	ConfigFile func(home string) string
	// Present reports whether a ConfigFile program is on this Mac.
	Present func(home string) bool
}

func find(names ...string) string {
	home, _ := os.UserHomeDir()
	for _, n := range names {
		for _, d := range []string{"/opt/homebrew/bin", "/usr/local/bin", filepath.Join(home, ".local/bin"), filepath.Join(home, "bin")} {
			if _, err := os.Stat(filepath.Join(d, n)); err == nil {
				return filepath.Join(d, n)
			}
		}
	}
	for _, n := range names {
		if out, err := osx.Quick(5*time.Second, "", "/bin/zsh", "-lc", "whence -p "+n); err == nil && strings.TrimSpace(string(out)) != "" {
			return strings.TrimSpace(string(out))
		}
	}
	return ""
}

var Kinds = map[string]Kind{
	"codex": {ID: "codex", Label: "Codex", Bin: osx.CodexPath,
		Add: func(bin, self, agent string) [][]string {
			return [][]string{{bin, "mcp", "add", "landline", "--", self, "mcp", "--agent", agent}}
		},
		Remove:   func(bin string) [][]string { return [][]string{{bin, "mcp", "remove", "landline"}} },
		List:     []string{"mcp", "list"},
		SkillDir: func(home string) string { return filepath.Join(home, ".agents", "skills", "landline-inbox") }},
	"claude-code": {ID: "claude-code", Label: "Claude Code", Bin: func() string { return find("claude") },
		Add: func(bin, self, agent string) [][]string {
			return [][]string{{bin, "mcp", "add", "--scope", "user", "landline", "--", self, "mcp", "--agent", agent}}
		},
		Remove:   func(bin string) [][]string { return [][]string{{bin, "mcp", "remove", "--scope", "user", "landline"}} },
		List:     []string{"mcp", "list"},
		SkillDir: func(home string) string { return filepath.Join(home, ".claude", "skills", "landline-inbox") }},
	"gemini": {ID: "gemini", Label: "Gemini CLI", Bin: func() string { return find("gemini") },
		Add: func(bin, self, agent string) [][]string {
			return [][]string{{bin, "mcp", "add", "--scope", "user", "landline", self, "mcp", "--agent", agent}}
		},
		Remove:   func(bin string) [][]string { return [][]string{{bin, "mcp", "remove", "--scope", "user", "landline"}} },
		List:     []string{"mcp", "list"},
		SkillDir: func(home string) string { return filepath.Join(home, ".gemini", "skills", "landline-inbox") }},
	// Antigravity has no `mcp add` command. It reads ~/.gemini/config/mcp_config.json (key mcpServers) and
	// global skills from ~/.gemini/config/skills (its own guide, builtin/skills/plugin/SKILL.md, names both).
	"antigravity": {ID: "antigravity", Label: "Antigravity", Bin: func() string { return "" },
		ConfigFile: func(home string) string { return filepath.Join(home, ".gemini", "config", "mcp_config.json") },
		Present:    antigravityPresent,
		SkillDir:   func(home string) string { return filepath.Join(home, ".gemini", "config", "skills", "landline-inbox") }},
	// Grok Build: no `grok` CLI and no config file of it was on the Mac this was written on (2026-11-25), so its
	// MCP command is not known. Add is nil on purpose: Landline does not guess a syntax.
	"grok-build": {ID: "grok-build", Label: "Grok Build", Bin: func() string { return find("grok") },
		List:     []string{"mcp", "list"},
		SkillDir: func(home string) string { return filepath.Join(home, ".grok", "skills", "landline-inbox") }},
}

// antigravityPresent: the config folder exists, or the app or its CLI is installed.
// A redirected home (tests) is judged by its own files only.
func antigravityPresent(home string) bool {
	if st, err := os.Stat(filepath.Join(home, ".gemini", "config")); err == nil && st.IsDir() {
		return true
	}
	if os.Getenv("LANDLINE_AGENT_HOME") != "" {
		return false
	}
	return osx.AppPath("com.google.antigravity") != "" || find("agy") != ""
}

// userHome is the folder agent configs live under. Tests point it elsewhere so the user's real configs stay untouched.
func userHome() string {
	if h := os.Getenv("LANDLINE_AGENT_HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// env gives the agent CLIs the same redirect, so a test never writes to the real ~/.codex or ~/.claude.
func env() []string {
	e := os.Environ()
	if h := os.Getenv("LANDLINE_AGENT_HOME"); h != "" {
		os.MkdirAll(filepath.Join(h, ".codex"), 0o700) // Codex refuses a home that does not exist
		e = append(e, "CODEX_HOME="+filepath.Join(h, ".codex"), "CLAUDE_CONFIG_DIR="+filepath.Join(h, ".claude"), "GEMINI_CLI_HOME="+h)
	}
	return e
}

func run(args []string) (string, error) {
	out, err := osx.QuickEnv(40*time.Second, env(), args[0], args[1:]...)
	return strings.TrimSpace(string(out)), err
}

type Result struct {
	OK     bool
	Detail string
}

// Install adds the MCP entry and the skill for one agent program, then verifies with the program's own list command.
// It returns one result line per step. It is safe to run again.
func Install(s *store.Store, kindID, agentID, skillMD string) []Result {
	k, ok := Kinds[kindID]
	if !ok {
		return []Result{{false, "Landline has no installer for " + kindID}}
	}
	self := Self()
	out := []Result{}
	if k.ConfigFile != nil {
		if !k.Present(userHome()) {
			return []Result{{false, k.Label + " is not installed on this Mac"}}
		}
		path := k.ConfigFile(userHome())
		changed, err := SetMCPEntry(path, self, []string{"mcp", "--agent", agentID})
		if err != nil {
			return append(out, Result{false, "could not add Landline to " + k.Label + ": " + err.Error()})
		}
		if !HasMCPEntry(path) {
			return append(out, Result{false, "Landline wrote " + path + ", but the file does not list Landline. Open the file and check it"})
		}
		s.Set("installed."+kindID+".mcp", "1")
		detail := "added to " + k.Label + " in " + path + " (the earlier file is saved as " + filepath.Base(path) + BackupSuffix + "); restart " + k.Label + " to load it"
		if !changed {
			detail = k.Label + " already lists Landline in " + path
		}
		out = append(out, Result{true, detail})
		return append(out, installSkill(s, k, kindID, skillMD))
	}
	bin := k.Bin()
	if bin == "" {
		return []Result{{false, k.Label + " is not installed on this Mac"}}
	}
	if k.Add == nil {
		return []Result{{false, "Landline does not know the MCP command of this " + k.Label + " version. Run `" + filepath.Base(bin) + " mcp --help`, then add this command as a local MCP server named landline: " + self + " mcp --agent " + agentID}}
	}
	for _, rm := range k.Remove(bin) { // replace an older entry, so the path is current
		run(rm)
	}
	var lastErr string
	added := false
	for _, add := range k.Add(bin, self, agentID) {
		if o, err := run(add); err == nil {
			added = true
			break
		} else {
			lastErr = lastLine(o)
		}
	}
	if !added {
		return append(out, Result{false, "could not add Landline to " + k.Label + ": " + lastErr})
	}
	listed, _ := run(append([]string{bin}, k.List...))
	if !strings.Contains(listed, "landline") {
		return append(out, Result{false, k.Label + " accepted the command, but its list does not show Landline"})
	}
	s.Set("installed."+kindID+".mcp", "1")
	out = append(out, Result{true, "added to " + k.Label + " with its own command (`" + filepath.Base(bin) + " mcp add`); it now lists Landline"})
	return append(out, installSkill(s, k, kindID, skillMD))
}

// InstallMCPOnly adds ONLY Landline's MCP entry for kindID (without writing skills) and verifies it.
func InstallMCPOnly(s *store.Store, kindID, agentID string) Result {
	k, ok := Kinds[kindID]
	if !ok {
		return Result{false, "Landline has no installer for " + kindID}
	}
	self := Self()
	if k.ConfigFile != nil {
		if !k.Present(userHome()) {
			return Result{false, k.Label + " is not installed on this Mac"}
		}
		path := k.ConfigFile(userHome())
		changed, err := SetMCPEntry(path, self, []string{"mcp", "--agent", agentID})
		if err != nil {
			return Result{false, "could not add Landline to " + k.Label + ": " + err.Error()}
		}
		if !HasMCPEntry(path) {
			return Result{false, "Landline wrote " + path + ", but the file does not list Landline"}
		}
		s.Set("installed."+kindID+".mcp", "1")
		if !changed {
			return Result{true, k.Label + " already lists Landline in " + path}
		}
		return Result{true, "added Landline MCP to " + k.Label + " (" + path + ")"}
	}
	bin := k.Bin()
	if bin == "" {
		return Result{false, k.Label + " is not installed on this Mac"}
	}
	if k.Add == nil {
		return Result{false, k.Label + " has no automatic MCP installer"}
	}
	for _, rm := range k.Remove(bin) {
		run(rm)
	}
	var lastErr string
	added := false
	for _, add := range k.Add(bin, self, agentID) {
		if o, err := run(add); err == nil {
			added = true
			break
		} else {
			lastErr = lastLine(o)
		}
	}
	if !added {
		return Result{false, "could not add Landline to " + k.Label + ": " + lastErr}
	}
	listed, _ := run(append([]string{bin}, k.List...))
	if !strings.Contains(listed, "landline") {
		return Result{false, k.Label + " accepted the command, but its list does not show Landline"}
	}
	s.Set("installed."+kindID+".mcp", "1")
	return Result{true, "added Landline MCP to " + k.Label}
}

// RemoveMCPOnly removes ONLY Landline's MCP entry for kindID without removing skills.
func RemoveMCPOnly(s *store.Store, kindID string) Result {
	k, ok := Kinds[kindID]
	if !ok {
		return Result{false, "unknown kind " + kindID}
	}
	if k.ConfigFile != nil {
		path := k.ConfigFile(userHome())
		if _, err := RemoveMCPEntry(path); err != nil {
			return Result{false, "could not remove Landline from " + k.Label + ": " + err.Error()}
		}
		s.Set("installed."+kindID+".mcp", "")
		return Result{!HasMCPEntry(path), "removed Landline MCP from " + k.Label}
	}
	bin := k.Bin()
	if bin == "" || k.Remove == nil {
		s.Set("installed."+kindID+".mcp", "")
		return Result{true, k.Label + " is not installed"}
	}
	for _, rm := range k.Remove(bin) {
		run(rm)
	}
	s.Set("installed."+kindID+".mcp", "")
	return Result{true, "removed Landline MCP from " + k.Label}
}

func installSkill(s *store.Store, k Kind, kindID, skillMD string) Result {
	dir := k.SkillDir(userHome())
	if err := WriteSkill(dir, skillMD); err != nil {
		return Result{false, "skill not written: " + err.Error()}
	}
	s.Set("installed."+kindID+".skill", dir)
	return Result{true, "skill in " + dir}
}

// Uninstall removes what Install recorded, and nothing else.
func Uninstall(s *store.Store, kindID string) []Result {
	k, ok := Kinds[kindID]
	if !ok {
		return nil
	}
	out := []Result{}
	if s.Get("installed."+kindID+".mcp") == "1" && k.ConfigFile != nil {
		path := k.ConfigFile(userHome())
		if _, err := RemoveMCPEntry(path); err != nil {
			out = append(out, Result{false, "could not remove Landline from " + k.Label + ": " + err.Error()})
		} else {
			out = append(out, Result{!HasMCPEntry(path), "removed from " + k.Label + " (" + path + "); its other entries are unchanged"})
			s.Set("installed."+kindID+".mcp", "")
		}
	} else if s.Get("installed."+kindID+".mcp") == "1" {
		if bin := k.Bin(); bin != "" && k.Remove != nil {
			for _, rm := range k.Remove(bin) {
				run(rm)
			}
			listed, _ := run(append([]string{bin}, k.List...))
			out = append(out, Result{!strings.Contains(listed, "landline"), "removed from " + k.Label})
		} else {
			out = append(out, Result{false, k.Label + " is no longer installed; its config still names Landline"})
		}
		s.Set("installed."+kindID+".mcp", "")
	}
	if dir := s.Get("installed." + kindID + ".skill"); dir != "" && strings.HasSuffix(dir, "landline-inbox") {
		for _, f := range []string{"SKILL.md", "INSTRUCTIONS.md", "LEARNINGS.md"} {
			os.Remove(filepath.Join(dir, f))
		}
		os.Remove(dir) // only when empty: a file the user added stays
		out = append(out, Result{true, "skill removed from " + dir})
		s.Set("installed."+kindID+".skill", "")
	}
	return out
}

// Installed lists the kinds Landline installed itself into.
func Installed(s *store.Store) []string {
	out := []string{}
	for id := range Kinds {
		if s.Get("installed."+id+".mcp") == "1" || s.Get("installed."+id+".skill") != "" {
			out = append(out, id)
		}
	}
	return out
}

// WriteSkill writes ONLY SKILL.md into the agent's skill directory. Agents read canonical instructions and
// learnings via rules_read (never via symlinks, which atomic editors break). Any stale symlinks left by
// earlier versions are removed on migration; real files created by the user are left untouched.
func WriteSkill(dir, skillMD string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		return err
	}
	for _, name := range []string{"INSTRUCTIONS.md", "LEARNINGS.md"} {
		link := filepath.Join(dir, name)
		if st, err := os.Lstat(link); err == nil && st.Mode()&os.ModeSymlink != 0 {
			os.Remove(link)
		}
	}
	return nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	l := lines[len(lines)-1]
	if len(l) > 200 {
		l = l[:200]
	}
	return fmt.Sprint(l)
}
