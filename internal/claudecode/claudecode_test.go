package claudecode

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/delty/landline/internal/store"
)

func TestSeedUsesLandlineAndConfigDirOverrides(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LANDLINE_AGENT_HOME", home)
	claudeMD := filepath.Join(home, ".claude", "CLAUDE.md")
	if err := os.MkdirAll(filepath.Dir(claudeMD), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeMD, []byte("# Claude global\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Both CLI and Remote seed prompts must name "landline" and never "landline_wake".
	for name, prompt := range map[string]string{
		"seedCLI":    seedCLI("/tmp/INSTRUCTIONS.md"),
		"seedRemote": seedRemote(),
	} {
		if strings.Contains(prompt, "landline_wake") {
			t.Errorf("%s still references landline_wake:\n%s", name, prompt)
		}
		if !strings.Contains(prompt, "landline") || !strings.Contains(prompt, "READY") {
			t.Errorf("%s missing landline/READY:\n%s", name, prompt)
		}
	}

	// NoticeWithSkill respects LANDLINE_AGENT_HOME and stays one line.
	notice := NoticeWithSkill(store.Batch{ID: "bat_9"}, []store.Event{{Source: "imessage", Bucket: "people"}})
	if strings.Contains(notice, "\n") {
		t.Errorf("NoticeWithSkill must be one line for PTY input: %q", notice)
	}
	if !strings.Contains(notice, claudeMD) || !strings.Contains(notice, filepath.Join(home, ".claude", "skills", "landline-inbox", "SKILL.md")) {
		t.Errorf("NoticeWithSkill did not use LANDLINE_AGENT_HOME: %q", notice)
	}

	// sessionFile respects CLAUDE_CONFIG_DIR.
	cfgDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfgDir)
	sessDir := filepath.Join(cfgDir, "sessions")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pid := os.Getpid()
	if err := os.WriteFile(filepath.Join(sessDir, fmt.Sprint(pid)+".json"), []byte(`{"sessionId":"sess-1","status":"idle","bridgeSessionId":"br-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &remote{cmd: &exec.Cmd{Process: &os.Process{Pid: pid}}}
	id, status, bridge := r.sessionFile()
	if id != "sess-1" || status != "idle" || bridge != "br-1" {
		t.Fatalf("sessionFile() with CLAUDE_CONFIG_DIR = (%q, %q, %q), want (sess-1, idle, br-1)", id, status, bridge)
	}
}
