package antigravity

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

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

func TestResolveProjectIDForWorkspaceAndCreateAppConversation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("LANDLINE_AGENT_HOME", home)
	agyDir := filepath.Join(home, ".gemini", "antigravity")
	if err := os.MkdirAll(agyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Empty / unknown workspace falls back to "outside-of-project" (never "").
	if got := resolveProjectIDForWorkspace(""); got != "outside-of-project" {
		t.Fatalf("empty workspace resolved to %q, want outside-of-project", got)
	}
	if got := resolveProjectIDForWorkspace("/tmp/nonexistent-project"); got != "outside-of-project" {
		t.Fatalf("unknown workspace resolved to %q, want outside-of-project", got)
	}

	// Seed conversation_summaries.db with a real project mapping.
	dbPath := filepath.Join(agyDir, "conversation_summaries.db")
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE conversation_summaries(conversation_id TEXT PRIMARY KEY, project_id TEXT, workspace_uris TEXT, last_modified_time TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO conversation_summaries VALUES('c1','54d08c11-78d9-4297-bd6c-6003e6a3ec4d','["file:///Users/example/repo"]','2026-12-19 12:00:00')`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	if got := resolveProjectIDForWorkspace("/Users/example/repo/"); got != "54d08c11-78d9-4297-bd6c-6003e6a3ec4d" {
		t.Fatalf("matched workspace resolved to %q, want project UUID", got)
	}

	// Verify CreateAppConversationWithWorkspace forwards workspace cleanly to /create-conversation.
	tok := "abcdef0123456789abcdef0123456789"
	wantCID := "22222222-3333-4444-5555-666666666666"
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "capabilities": []string{"create-conversation"}})
		case "/create-conversation":
			if r.Header.Get("Authorization") != "Bearer "+tok {
				w.WriteHeader(401)
				return
			}
			json.NewDecoder(r.Body).Decode(&got)
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "conversationId": wantCID})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	dataDir := filepath.Join(agyDir, "sidecar_data", LandlineSidecarName, "data")
	os.MkdirAll(dataDir, 0o700)
	os.WriteFile(filepath.Join(dataDir, "token"), []byte(tok+"\n"), 0o600)
	os.WriteFile(filepath.Join(dataDir, "port"), []byte(u.Port()+"\n"), 0o600)

	cid, err := CreateAppConversationWithWorkspace(context.Background(), "Launch Plan", "/Users/example/repo", "Draft plan", false)
	if err != nil || cid != wantCID {
		t.Fatalf("CreateAppConversationWithWorkspace: cid=%q err=%v", cid, err)
	}
	if got["workspace"] != "/Users/example/repo" || got["title"] != "Launch Plan" || got["prompt"] != "Draft plan" {
		t.Fatalf("unexpected /create-conversation payload: %+v", got)
	}
}

func TestExtractCreatedConversationIDIgnoresPromptUUIDs(t *testing.T) {
	referencedID := "11111111-1111-4111-8111-111111111111"
	projectID := "22222222-2222-4222-8222-222222222222"
	newID := "33333333-3333-4333-8333-333333333333"
	prompt := "Review existing thread " + referencedID + " and compare notes."

	// Case 1: Structured JSON echoing the request prompt (with an existing thread UUID) before response.
	jsonOut := `{
  "request": {
    "projectId": "` + projectID + `",
    "prompt": "` + prompt + `"
  },
  "response": {
    "newConversation": {
      "conversationId": "` + newID + `"
    }
  }
}`
	if got := extractCreatedConversationID(jsonOut, prompt, "New Security Audit", projectID); got != newID {
		t.Fatalf("JSON extraction got %q, want %q", got, newID)
	}

	// Case 2: Plain text output echoing prompt UUID first, then printing new conversation ID.
	textOut := "Prompt: " + prompt + "\nProject: " + projectID + "\nCreated conversation: " + newID + "\n"
	if got := extractCreatedConversationID(textOut, prompt, "New Security Audit", projectID); got != newID {
		t.Fatalf("text extraction got %q, want %q", got, newID)
	}

	// Case 3: Output ONLY echoes prompt UUID (no fresh ID present) -> must return empty, never rename existing thread.
	onlyEcho := `{"request":{"prompt":"` + prompt + `"}}`
	if got := extractCreatedConversationID(onlyEcho, prompt, "New Security Audit", projectID); got != "" {
		t.Fatalf("expected empty when only prompt UUID is echoed, got %q", got)
	}
}
