package antigravity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/delty/landline/internal/store"
)

func TestInstallRepairAndUninstallBridge(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LANDLINE_AGENT_HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Simulate an older config.json-only entry (without sidecar.json) plus an unrelated sidecar.
	cfgPath := agyConfigPath()
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	legacyCfg := map[string]any{
		"sidecars": map[string]any{
			"other-sidecar": map[string]any{"enabled": true},
			LandlineSidecarName: map[string]any{
				"enabled":   true,
				"command":   "/old/landline",
				"args":      []string{"agy-bridge"},
				"projectId": "proj-123",
			},
		},
	}
	b, _ := json.MarshalIndent(legacyCfg, "", "  ")
	if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
		t.Fatal(err)
	}

	// Missing sidecar.json -> Registered must be false so legacy installs get repaired.
	if st := GetBridgeStatus(); st.Registered {
		t.Fatalf("expected Registered=false when sidecar.json is missing, got %+v", st)
	}

	if err := RepairLegacyBridge("/Applications/Landline.app/Contents/MacOS/landline"); err != nil {
		t.Fatalf("RepairLegacyBridge failed: %v", err)
	}

	st := GetBridgeStatus()
	if !st.AppInstalled || !st.Registered {
		t.Fatalf("expected AppInstalled=true and Registered=true after repair, got %+v", st)
	}

	// Verify sidecar.json manifest contents.
	mb, err := os.ReadFile(agySidecarManifestPath())
	if err != nil {
		t.Fatalf("read sidecar.json: %v", err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(mb, &manifest); err != nil {
		t.Fatalf("parse sidecar.json: %v", err)
	}
	if manifest["command"] != "/Applications/Landline.app/Contents/MacOS/landline" {
		t.Fatalf("manifest command = %v", manifest["command"])
	}
	if manifest["restart_policy"] != "always" {
		t.Fatalf("manifest restart_policy = %v", manifest["restart_policy"])
	}

	// Verify config.json preserved projectId and other-sidecar, and removed legacy command/args.
	cb, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.json: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(cb, &cfg); err != nil {
		t.Fatalf("parse config.json: %v", err)
	}
	sc := cfg["sidecars"].(map[string]any)
	if _, ok := sc["other-sidecar"]; !ok {
		t.Fatalf("other-sidecar was dropped: %v", sc)
	}
	entry := sc[LandlineSidecarName].(map[string]any)
	if entry["enabled"] != true || entry["projectId"] != "proj-123" {
		t.Fatalf("config entry wrong: %v", entry)
	}
	if _, hasCmd := entry["command"]; hasCmd {
		t.Fatalf("legacy command should be removed from config.json: %v", entry)
	}

	// Uninstall cleans both config.json and sidecar.json directory.
	if err := UninstallBridge(); err != nil {
		t.Fatalf("UninstallBridge failed: %v", err)
	}
	if pathExists(agySidecarManifestPath()) {
		t.Fatal("sidecar.json still exists after UninstallBridge")
	}
	if st := GetBridgeStatus(); st.Registered {
		t.Fatalf("expected Registered=false after uninstall, got %+v", st)
	}
}

func TestNoticeWithSkillIncludesGlobalInstructionsAndDedupesSymlinks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LANDLINE_AGENT_HOME", home)
	claudeMD := filepath.Join(home, ".claude", "CLAUDE.md")
	if err := os.MkdirAll(filepath.Dir(claudeMD), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeMD, []byte("# Global rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	geminiAgents := filepath.Join(home, ".gemini", "AGENTS.md")
	if err := os.MkdirAll(filepath.Dir(geminiAgents), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(claudeMD, geminiAgents); err != nil {
		t.Fatal(err)
	}
	rootAgents := filepath.Join(home, "AGENTS.md")
	if err := os.WriteFile(rootAgents, []byte("# Root agents\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	p := NoticeWithSkill(store.Batch{ID: "bat_agy1"}, []store.Event{{Source: "agent", Kind: "handoff", Bucket: "people"}})
	lines := strings.Split(strings.TrimSpace(p), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 concise lines, got %d:\n%s", len(lines), p)
	}
	for _, want := range []string{"bat_agy1", "SKILL.md", "AGENTS.md", geminiAgents, rootAgents, "rules_read", "batch_read", "batch_ack"} {
		if !strings.Contains(p, want) {
			t.Errorf("NoticeWithSkill missing %q:\n%s", want, p)
		}
	}
	// Symlink target ~/.claude/CLAUDE.md should not be duplicated when ~/.gemini/AGENTS.md points to it.
	if strings.Contains(p, claudeMD) {
		t.Errorf("NoticeWithSkill duplicated symlink target %q:\n%s", claudeMD, p)
	}
}

func TestSendAppMessageWithOptionsPassesAsUserRevealPin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LANDLINE_AGENT_HOME", home)
	tok := "0123456789abcdef0123456789abcdef"

	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			json.NewEncoder(w).Encode(map[string]any{
				"ok":           true,
				"capabilities": []string{"send-message", "create-conversation", "update-conversation"},
			})
		case "/send-message":
			if r.Header.Get("Authorization") != "Bearer "+tok {
				w.WriteHeader(401)
				return
			}
			json.NewDecoder(r.Body).Decode(&got)
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "stdout": "delivered"})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	dataDir := filepath.Join(home, ".gemini", "antigravity", "sidecar_data", LandlineSidecarName, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "token"), []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "port"), []byte(u.Port()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cid := "11111111-2222-3333-4444-555555555555"
	out, err := SendAppMessageWithOptions(context.Background(), cid, "hello wake", SendOptions{
		Title:  ThreadName,
		AsUser: true,
		Reveal: true,
		Pin:    true,
	})
	if err != nil {
		t.Fatalf("SendAppMessageWithOptions failed: %v", err)
	}
	if out != "delivered" {
		t.Fatalf("unexpected stdout: %q", out)
	}
	if got["conversationId"] != cid || got["asUser"] != true || got["reveal"] != true || got["pin"] != true || got["title"] != ThreadName || got["content"] != "hello wake" {
		t.Fatalf("unexpected /send-message payload: %+v", got)
	}
}
