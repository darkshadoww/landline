package threads

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestFindRunningClaudeTTYReadsSessionJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LANDLINE_AGENT_HOME", home)
	sessDir := filepath.Join(home, ".claude", "sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sid := "12345678-1234-1234-1234-123456789abc"
	b, _ := json.Marshal(map[string]any{
		"pid":       os.Getpid(),
		"sessionId": sid,
	})
	if err := os.WriteFile(filepath.Join(sessDir, "self.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	// Dead PID entry must be ignored.
	dead, _ := json.Marshal(map[string]any{
		"pid":       99999999,
		"sessionId": "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
	})
	if err := os.WriteFile(filepath.Join(sessDir, "dead.json"), dead, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, running := findRunningClaudeTTY(sid); !running {
		t.Fatalf("expected live session %s (current PID) to be detected as running", sid)
	}
	if _, running := findRunningClaudeTTY("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"); running {
		t.Fatal("dead PID session should not be reported as running")
	}
}
