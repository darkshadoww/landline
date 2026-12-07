package agents

// Deboarding: take Landline out of one agent program and then check, with the program's own list command or
// a new read of its file, that nothing of Landline is left. Each step says what was done and what the check saw.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/delty/landline/internal/store"
)

// Step is one line of a deboarding receipt.
type Step struct {
	Step   string `json:"step"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// Self is the path of the Landline program that agent configs start. A test instance (LANDLINE_AGENT_HOME set)
// may set LANDLINE_SELF, so that the health check of an agent program never starts the test program.
func Self() string {
	if p := os.Getenv("LANDLINE_SELF"); p != "" && os.Getenv("LANDLINE_AGENT_HOME") != "" {
		return p
	}
	p, _ := os.Executable()
	return p
}

// Listed reports whether the output of an agent program's `mcp list` has an entry named landline.
// The name is the first word of its line (Codex), or the first word with a colon (Claude Code), or the word
// after a status mark (Gemini CLI). A path that only contains the word does not count.
func Listed(output string) bool {
	return entryLine(output) != ""
}

func entryLine(output string) string {
	for _, line := range strings.Split(output, "\n") {
		f := strings.Fields(line)
		for i := 0; i < len(f) && i < 2; i++ {
			if strings.TrimSuffix(f[i], ":") == EntryName {
				return line
			}
		}
	}
	return ""
}

// MCPEntries counts Landline's entries in one agent program: 0 or 1. It returns -1 with the reason when the
// program or its file cannot be read.
func MCPEntries(kindID string) (int, string) {
	k, ok := Kinds[kindID]
	if !ok {
		return 0, ""
	}
	if k.ConfigFile != nil {
		f, err := readMCPFile(k.ConfigFile(userHome()))
		if err != nil {
			return -1, err.Error()
		}
		if _, has := f.servers.vals[EntryName]; has {
			return 1, ""
		}
		return 0, ""
	}
	bin := k.Bin()
	if bin == "" {
		return 0, k.Label + " is not installed on this Mac"
	}
	out, err := run(append([]string{bin}, k.List...))
	if err != nil {
		return -1, "`" + filepath.Base(bin) + " " + strings.Join(k.List, " ") + "` failed: " + lastLine(out)
	}
	if Listed(out) {
		return 1, ""
	}
	return 0, ""
}

// DropStaleBackup deletes the saved copy of a config file when that copy holds Landline's entry. Such a copy
// was made by the removal itself (the file did not exist before Landline's first change), so it is not the
// user's earlier file, and it would keep Landline's name on disk. A copy without the entry stays.
func DropStaleBackup(path string) {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	if HasMCPEntry(path + BackupSuffix) {
		os.Remove(path + BackupSuffix)
	}
}

// SkillDirs lists the landline-inbox skill folders of one agent program that exist now.
func SkillDirs(s *store.Store, kindID string) []string {
	out := []string{}
	for _, dir := range skillDirs(s, kindID) {
		if _, err := os.Lstat(dir); err == nil {
			out = append(out, dir)
		}
	}
	return out
}

func skillDirs(s *store.Store, kindID string) []string {
	seen, out := map[string]bool{}, []string{}
	add := func(dir string) {
		if dir != "" && filepath.Base(dir) == "landline-inbox" && !seen[dir] {
			seen[dir] = true
			out = append(out, dir)
		}
	}
	add(s.Get("installed." + kindID + ".skill"))
	if k, ok := Kinds[kindID]; ok && k.SkillDir != nil {
		add(k.SkillDir(userHome()))
	}
	return out
}

// Deboard removes Landline's MCP entry and skill from one agent program, then verifies that no entry and no
// skill folder is left. agentID is the Landline agent the entry starts (`landline mcp --agent <id>`): an entry
// that Landline did not record is removed only when it names that agent.
func Deboard(s *store.Store, kindID, agentID string) []Step {
	k, ok := Kinds[kindID]
	if !ok {
		return nil
	}
	out := []Step{deboardMCP(s, k, kindID, agentID)}
	return append(out, deboardSkill(s, k, kindID))
}

func deboardMCP(s *store.Store, k Kind, kindID, agentID string) Step {
	name := k.Label + " MCP entry"
	recorded := s.Get("installed."+kindID+".mcp") == "1"
	if k.ConfigFile != nil {
		path := k.ConfigFile(userHome())
		f, err := readMCPFile(path)
		if err != nil {
			return Step{name, false, err.Error()}
		}
		raw, has := f.servers.vals[EntryName]
		if !has {
			s.Set("installed."+kindID+".mcp", "")
			return Step{name, true, "verified: " + path + " has no Landline entry"}
		}
		if !recorded && !strings.Contains(string(raw), `"`+agentID+`"`) {
			return Step{name, false, path + " has an entry named landline that this Landline did not add. Delete the key mcpServers.landline in that file if you do not want it"}
		}
		if _, err := RemoveMCPEntry(path); err != nil {
			return Step{name, false, "could not remove Landline from " + path + ": " + err.Error()}
		}
		if HasMCPEntry(path) {
			return Step{name, false, path + " still lists Landline after the change. Delete the key mcpServers.landline in that file"}
		}
		DropStaleBackup(path)
		s.Set("installed."+kindID+".mcp", "")
		return Step{name, true, "removed the key mcpServers.landline from " + path + "; verified: 0 Landline entries, other entries unchanged"}
	}
	bin := k.Bin()
	if bin == "" {
		s.Set("installed."+kindID+".mcp", "")
		if recorded {
			return Step{name, false, k.Label + " is no longer installed, so its own command cannot remove the entry. If you install it again, remove the MCP server named landline in it"}
		}
		return Step{name, true, k.Label + " is not installed on this Mac; nothing to remove"}
	}
	cli := filepath.Base(bin)
	list := "`" + cli + " " + strings.Join(k.List, " ") + "`"
	listed, err := run(append([]string{bin}, k.List...))
	if err != nil {
		return Step{name, false, list + " failed, so the entry could not be checked: " + lastLine(listed)}
	}
	line := entryLine(listed)
	if line == "" {
		s.Set("installed."+kindID+".mcp", "")
		return Step{name, true, "verified with " + list + ": 0 Landline entries"}
	}
	if k.Remove == nil {
		return Step{name, false, k.Label + " lists an MCP server named landline, and Landline does not know the remove command of this version. Run `" + cli + " mcp --help`, then remove the server named landline"}
	}
	if !recorded && !strings.Contains(line+" ", "--agent "+agentID+" ") {
		return Step{name, false, k.Label + " lists an MCP server named landline that this Landline did not add. Remove it with: " + strings.Join(k.Remove(cli)[0], " ")}
	}
	for _, rm := range k.Remove(bin) {
		run(rm)
	}
	listed, err = run(append([]string{bin}, k.List...))
	if err != nil {
		return Step{name, false, "the remove command ran, but " + list + " failed, so the result could not be checked: " + lastLine(listed)}
	}
	if Listed(listed) {
		return Step{name, false, k.Label + " still lists Landline. Remove it with: " + strings.Join(k.Remove(cli)[0], " ")}
	}
	s.Set("installed."+kindID+".mcp", "")
	return Step{name, true, "removed with `" + strings.Join(k.Remove(cli)[0], " ") + "`; verified with " + list + ": 0 Landline entries"}
}

func deboardSkill(s *store.Store, k Kind, kindID string) Step {
	name := k.Label + " skill"
	removed, left := 0, []string{}
	for _, dir := range skillDirs(s, kindID) {
		st, err := os.Lstat(dir)
		if err != nil {
			continue
		}
		if st.Mode()&os.ModeSymlink != 0 { // the folder itself is a link: remove the link, never its target
			os.Remove(dir)
		} else {
			os.Remove(filepath.Join(dir, "SKILL.md"))
			for _, f := range []string{"INSTRUCTIONS.md", "LEARNINGS.md"} { // Landline wrote these as links; a real file is the user's
				if fst, err := os.Lstat(filepath.Join(dir, f)); err == nil && fst.Mode()&os.ModeSymlink != 0 {
					os.Remove(filepath.Join(dir, f))
				}
			}
			os.Remove(dir) // only when empty: a file the user added stays
		}
		if _, err := os.Lstat(dir); err == nil {
			names := []string{}
			if entries, err := os.ReadDir(dir); err == nil {
				for _, e := range entries {
					names = append(names, e.Name())
				}
			}
			sort.Strings(names)
			left = append(left, dir+" (still holds: "+strings.Join(names, ", ")+")")
		} else {
			removed++
		}
	}
	s.Set("installed."+kindID+".skill", "")
	switch {
	case len(left) > 0:
		return Step{name, false, "the landline-inbox skill folder holds files that Landline did not write, so it stays: " + strings.Join(left, "; ") + ". Delete the folder if you do not want it"}
	case removed == 0:
		return Step{name, true, "verified: 0 landline-inbox skill folders"}
	}
	return Step{name, true, "removed the landline-inbox skill and its links; verified: 0 skill folders"}
}
