package antigravity

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	// LandlineSidecarName is the Antigravity sidecar ID registered in ~/.gemini/config/config.json.
	LandlineSidecarName = "landline-agy-bridge"
	// DefaultLandlineBridgePort is the loopback port used by `landline agy-bridge`.
	DefaultLandlineBridgePort = 9231
)

var (
	reUUID    = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	reAnyUUID = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
)

func collectExcludedUUIDs(inputs ...string) map[string]bool {
	excluded := map[string]bool{}
	for _, s := range inputs {
		for _, m := range reAnyUUID.FindAllString(s, -1) {
			excluded[strings.ToLower(m)] = true
		}
	}
	return excluded
}

// extractCreatedConversationID parses the newly created conversation UUID from `agentapi new-conversation`
// stdout while strictly ignoring any UUID echoed back from the prompt, title, or projectId.
func extractCreatedConversationID(stdout, prompt, title, projectID string) string {
	excluded := collectExcludedUUIDs(prompt, title, projectID)
	okID := func(s string) bool {
		s = strings.TrimSpace(s)
		return isUUID(s) && !excluded[strings.ToLower(s)]
	}

	// 1. Structured JSON output (preferred: agentapi prints request + response JSON).
	trimmed := strings.TrimSpace(stdout)
	jsonCandidates := []string{trimmed}
	if start := strings.IndexByte(trimmed, '{'); start >= 0 {
		if end := strings.LastIndexByte(trimmed, '}'); end > start && (start > 0 || end < len(trimmed)-1) {
			jsonCandidates = append(jsonCandidates, trimmed[start:end+1])
		}
	}
	for _, raw := range jsonCandidates {
		if raw == "" || raw[0] != '{' {
			continue
		}
		var doc map[string]any
		if json.Unmarshal([]byte(raw), &doc) != nil {
			continue
		}
		if id := findConversationIDInJSON(doc, okID); id != "" {
			return id
		}
	}

	// 2. Labeled lines (scan bottom-to-top so echoed prompt lines at the top are skipped).
	lines := strings.Split(stdout, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		low := strings.ToLower(lines[i])
		if strings.Contains(low, "conversation_id") ||
			strings.Contains(low, "conversationid") ||
			strings.Contains(low, "conversation id") ||
			strings.Contains(low, "created conversation") ||
			strings.Contains(low, "started conversation") {
			matches := reAnyUUID.FindAllString(lines[i], -1)
			for j := len(matches) - 1; j >= 0; j-- {
				if okID(matches[j]) {
					return matches[j]
				}
			}
		}
	}

	// 3. Standalone UUID line (bottom-to-top).
	for i := len(lines) - 1; i >= 0; i-- {
		ln := strings.TrimSpace(lines[i])
		if okID(ln) {
			return ln
		}
	}

	// 4. Last non-excluded UUID anywhere in stdout.
	matches := reAnyUUID.FindAllString(stdout, -1)
	for i := len(matches) - 1; i >= 0; i-- {
		if okID(matches[i]) {
			return matches[i]
		}
	}
	return ""
}

func findConversationIDInJSON(v any, okID func(string) bool) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	// Check explicit response subtrees first and never descend into echoed request/prompt/content fields.
	for _, key := range []string{"response", "newConversation", "new_conversation", "conversation", "result", "data"} {
		if sub, exists := m[key]; exists {
			if id := findConversationIDInJSON(sub, okID); id != "" {
				return id
			}
		}
	}
	for _, key := range []string{"conversationId", "conversation_id", "cascadeId", "cascade_id", "id"} {
		if s, ok := m[key].(string); ok && okID(s) {
			return strings.TrimSpace(s)
		}
	}
	for key, sub := range m {
		switch strings.ToLower(key) {
		case "request", "prompt", "prompts", "content", "message", "messages", "input", "args", "projectid", "project_id", "title":
			continue
		}
		if id := findConversationIDInJSON(sub, okID); id != "" {
			return id
		}
	}
	return ""
}

func isUUID(s string) bool { return reUUID.MatchString(s) }

func userHome() string {
	if h := os.Getenv("LANDLINE_AGENT_HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// IsAppConversation reports whether convID lives in the Antigravity Desktop App store (~/.gemini/antigravity/brain/<id>).
func IsAppConversation(convID string) bool {
	if !isUUID(convID) {
		return false
	}
	return pathExists(filepath.Join(userHome(), ".gemini", "antigravity", "brain", convID))
}

// ResolveBridge finds an active, reachable Antigravity Desktop App sidecar bridge on loopback.
// It checks Landline's own sidecar first (which supports create/pin/archive/send), then falls back
// to an existing `thread-bridge` sidecar (which supports send-message and get-conversation).
func ResolveBridge() (baseURL, token string, canCreate bool, ok bool) {
	home := userHome()
	type cand struct {
		tokenFile   string
		portFile    string
		defaultPort int
	}
	cands := []cand{
		{
			tokenFile:   filepath.Join(home, ".gemini", "antigravity", "sidecar_data", LandlineSidecarName, "data", "token"),
			portFile:    filepath.Join(home, ".gemini", "antigravity", "sidecar_data", LandlineSidecarName, "data", "port"),
			defaultPort: DefaultLandlineBridgePort,
		},
		{
			tokenFile:   filepath.Join(home, ".gemini", "antigravity", "sidecar_data", "thread-bridge", "data", "token"),
			defaultPort: 9229,
		},
	}
	client := &http.Client{Timeout: 2 * time.Second}
	for _, c := range cands {
		tb, err := os.ReadFile(c.tokenFile)
		if err != nil {
			continue
		}
		tok := strings.TrimSpace(string(tb))
		if len(tok) < 16 {
			continue
		}
		port := c.defaultPort
		if c.portFile != "" {
			if pb, err := os.ReadFile(c.portFile); err == nil {
				if n, err := strconv.Atoi(strings.TrimSpace(string(pb))); err == nil && n > 0 {
					port = n
				}
			}
		}
		u := fmt.Sprintf("http://127.0.0.1:%d", port)
		resp, err := client.Get(u + "/healthz")
		if err != nil {
			continue
		}
		hb, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		resp.Body.Close()
		if resp.StatusCode == 200 {
			var h struct {
				Capabilities []string `json:"capabilities"`
			}
			_ = json.Unmarshal(hb, &h)
			for _, capName := range h.Capabilities {
				if capName == "create-conversation" {
					canCreate = true
				}
			}
			return u, tok, canCreate, true
		}
	}
	return "", "", false, false
}

// BridgeStatus reports whether Landline's sidecar is registered and whether any Antigravity App bridge is reachable.
type BridgeStatus struct {
	AppInstalled bool   `json:"app_installed"`
	Registered   bool   `json:"registered"`
	Reachable    bool   `json:"reachable"`
	CanCreate    bool   `json:"can_create"`
	URL          string `json:"url,omitempty"`
	ConfigPath   string `json:"config_path"`
	ManifestPath string `json:"manifest_path"`
}

func agyConfigPath() string {
	return filepath.Join(userHome(), ".gemini", "config", "config.json")
}

func agySidecarDir() string {
	return filepath.Join(userHome(), ".gemini", "config", "sidecars", LandlineSidecarName)
}

func agySidecarManifestPath() string {
	return filepath.Join(agySidecarDir(), "sidecar.json")
}

// GetBridgeStatus returns the current status of the Antigravity Desktop App bridge.
func GetBridgeStatus() BridgeStatus {
	cfgPath := agyConfigPath()
	manifestPath := agySidecarManifestPath()
	st := BridgeStatus{
		AppInstalled: pathExists(filepath.Join(userHome(), ".gemini", "antigravity")),
		ConfigPath:   cfgPath,
		ManifestPath: manifestPath,
	}
	if b, err := os.ReadFile(cfgPath); err == nil {
		var cfg map[string]any
		if json.Unmarshal(b, &cfg) == nil {
			if sc, ok := cfg["sidecars"].(map[string]any); ok {
				if raw, has := sc[LandlineSidecarName]; has {
					if m, ok := raw.(map[string]any); ok {
						if enabled, _ := m["enabled"].(bool); enabled && pathExists(manifestPath) {
							st.Registered = true
						}
					}
				}
			}
		}
	}
	if u, _, canCreate, ok := ResolveBridge(); ok {
		st.Reachable = true
		st.CanCreate = canCreate
		st.URL = u
	}
	return st
}

// RepairLegacyBridge upgrades an earlier config.json-only sidecar entry (missing sidecar.json)
// or refreshes a stale sidecar.json whose command points to a missing binary.
func RepairLegacyBridge(selfBin string) error {
	if selfBin == "" {
		return nil
	}
	if mp := agySidecarManifestPath(); pathExists(mp) {
		if mb, err := os.ReadFile(mp); err == nil {
			var mf map[string]any
			if json.Unmarshal(mb, &mf) == nil {
				if cmdPath, _ := mf["command"].(string); cmdPath != "" && pathExists(cmdPath) {
					return nil
				}
			}
		}
		return InstallBridge(selfBin)
	}
	b, err := os.ReadFile(agyConfigPath())
	if err != nil {
		return nil
	}
	var cfg map[string]any
	if json.Unmarshal(b, &cfg) != nil {
		return nil
	}
	sc, _ := cfg["sidecars"].(map[string]any)
	raw, has := sc[LandlineSidecarName]
	if !has {
		return nil
	}
	m, _ := raw.(map[string]any)
	if enabled, _ := m["enabled"].(bool); !enabled {
		return nil
	}
	return InstallBridge(selfBin)
}

// InstallBridge writes the Antigravity sidecar manifest (~/.gemini/config/sidecars/landline-agy-bridge/sidecar.json)
// and enables `landline-agy-bridge` in ~/.gemini/config/config.json.
// Existing sidecars and settings are preserved untouched; a backup of config.json is written once before modification.
func InstallBridge(selfBin string) error {
	manifestPath := agySidecarManifestPath()
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0o755); err != nil {
		return err
	}
	manifest := map[string]any{
		"display_name":   "Landline Bridge",
		"description":    "Local authenticated HTTP bridge so Landline creates, reveals, and wakes Antigravity Desktop App conversations in your sidebar.",
		"command":        selfBin,
		"args":           []string{"agy-bridge"},
		"restart_policy": "always",
	}
	mb, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	mtmp := manifestPath + ".landline-tmp"
	if err := os.WriteFile(mtmp, append(mb, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(mtmp, manifestPath); err != nil {
		return err
	}

	cfgPath := agyConfigPath()
	cfg := map[string]any{}
	var orig []byte
	if b, err := os.ReadFile(cfgPath); err == nil && len(bytes.TrimSpace(b)) > 0 {
		orig = b
		if err := json.Unmarshal(b, &cfg); err != nil {
			return fmt.Errorf("%s is not valid JSON; Landline did not change it", cfgPath)
		}
	}
	sidecars, _ := cfg["sidecars"].(map[string]any)
	if sidecars == nil {
		sidecars = map[string]any{}
	}
	entry, _ := sidecars[LandlineSidecarName].(map[string]any)
	if entry == nil {
		entry = map[string]any{}
	}
	delete(entry, "command")
	delete(entry, "args")
	entry["enabled"] = true
	sidecars[LandlineSidecarName] = entry
	cfg["sidecars"] = sidecars
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		return err
	}
	if len(orig) > 0 {
		bak := cfgPath + ".before-landline"
		if !pathExists(bak) {
			os.WriteFile(bak, orig, 0o600)
		}
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := cfgPath + ".landline-tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, cfgPath)
}

// UninstallBridge removes Landline's sidecar entry from ~/.gemini/config/config.json and deletes its sidecar.json folder.
func UninstallBridge() error {
	_ = os.RemoveAll(agySidecarDir())
	cfgPath := agyConfigPath()
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	cfg := map[string]any{}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return fmt.Errorf("%s is not valid JSON; Landline did not change it", cfgPath)
	}
	sidecars, _ := cfg["sidecars"].(map[string]any)
	if sidecars == nil {
		return nil
	}
	if _, ok := sidecars[LandlineSidecarName]; !ok {
		return nil
	}
	delete(sidecars, LandlineSidecarName)
	cfg["sidecars"] = sidecars
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := cfgPath + ".landline-tmp"
	if err := os.WriteFile(tmp, append(out, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, cfgPath)
}

func bridgePost(ctx context.Context, baseURL, token, path string, body any) (int, []byte, error) {
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
	return resp.StatusCode, rb, nil
}

// CreateAppConversation creates a new conversation inside the Antigravity Desktop App sidebar (optionally pinned).
func CreateAppConversation(ctx context.Context, title, prompt string, pinned bool) (string, error) {
	return CreateAppConversationWithWorkspace(ctx, title, "", prompt, pinned)
}

// CreateAppConversationWithWorkspace creates a new visible conversation in the Antigravity Desktop App sidebar.
// When workspace matches an existing Antigravity project, it binds to that project; otherwise it binds to
// "outside-of-project" so the thread is never orphaned with an empty project_id.
func CreateAppConversationWithWorkspace(ctx context.Context, title, workspace, prompt string, pinned bool) (string, error) {
	baseURL, token, canCreate, ok := ResolveBridge()
	if !ok || !canCreate {
		return "", fmt.Errorf("Antigravity Desktop App bridge with conversation creation is not running")
	}
	payload := map[string]any{
		"title":  title,
		"prompt": prompt,
		"pinned": pinned,
	}
	if ws := strings.TrimSpace(workspace); ws != "" {
		payload["workspace"] = ws
	}
	code, rb, err := bridgePost(ctx, baseURL, token, "/create-conversation", payload)
	if err != nil {
		return "", fmt.Errorf("Antigravity App bridge request failed: %w", err)
	}
	var res struct {
		OK             bool   `json:"ok"`
		ConversationID string `json:"conversationId"`
		Error          string `json:"error"`
	}
	_ = json.Unmarshal(rb, &res)
	if code >= 300 || !res.OK || !isUUID(res.ConversationID) {
		msg := strings.TrimSpace(res.Error)
		if msg == "" {
			msg = strings.TrimSpace(string(rb))
		}
		return "", fmt.Errorf("Antigravity App bridge create failed (HTTP %d): %s", code, msg)
	}
	return res.ConversationID, nil
}

// resolveProjectIDForWorkspace looks up the Antigravity Desktop project UUID matching workspace
// in ~/.gemini/antigravity/conversation_summaries.db. Returns "outside-of-project" when no specific
// project matches so newly created threads always appear in the Antigravity Desktop sidebar.
func resolveProjectIDForWorkspace(workspace string) string {
	const fallback = "outside-of-project"
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		return fallback
	}
	if strings.HasPrefix(ws, "~/") {
		ws = filepath.Join(userHome(), ws[2:])
	}
	ws = strings.TrimRight(filepath.Clean(ws), "/")
	if ws == "" || ws == "." {
		return fallback
	}
	dbPath := filepath.Join(userHome(), ".gemini", "antigravity", "conversation_summaries.db")
	if !pathExists(dbPath) {
		return fallback
	}
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return fallback
	}
	defer db.Close()
	rows, err := db.Query(`SELECT DISTINCT project_id, workspace_uris FROM conversation_summaries WHERE project_id != '' AND project_id != 'default-cli-project' AND project_id != 'outside-of-project' AND workspace_uris != '' ORDER BY last_modified_time DESC`)
	if err != nil {
		return fallback
	}
	defer rows.Close()
	bestPID := ""
	bestLen := -1
	normURIPath := func(raw string) string {
		s := strings.TrimSpace(raw)
		if strings.HasPrefix(s, "file://") {
			if u, perr := url.Parse(s); perr == nil && u.Path != "" {
				s = u.Path
			} else {
				s = strings.TrimPrefix(s, "file://")
			}
		}
		return strings.TrimRight(filepath.Clean(s), "/")
	}
	for rows.Next() {
		var pid, rawURIs string
		if rows.Scan(&pid, &rawURIs) != nil || pid == "" {
			continue
		}
		var uris []string
		if json.Unmarshal([]byte(rawURIs), &uris) != nil {
			uris = []string{rawURIs}
		}
		for _, u := range uris {
			p := normURIPath(u)
			if p == "" || p == "." {
				continue
			}
			if ws == p {
				return pid
			}
			if strings.HasPrefix(ws, p+string(os.PathSeparator)) && len(p) > bestLen {
				bestPID = pid
				bestLen = len(p)
			}
		}
	}
	if bestPID != "" {
		return bestPID
	}
	return fallback
}

// GetAppConversation returns the runState of a Desktop App conversation if reachable.
func GetAppConversation(ctx context.Context, convID string) (runState string, ok bool) {
	if !isUUID(convID) {
		return "", false
	}
	baseURL, token, _, rok := ResolveBridge()
	if !rok {
		return "", false
	}
	code, rb, err := bridgePost(ctx, baseURL, token, "/get-conversation", map[string]any{"conversationId": convID})
	if err != nil || code >= 300 {
		return "", false
	}
	var res struct {
		OK           bool `json:"ok"`
		Conversation struct {
			State struct {
				RunState string `json:"runState"`
			} `json:"state"`
		} `json:"conversation"`
		State struct {
			RunState string `json:"runState"`
		} `json:"state"`
	}
	if json.Unmarshal(rb, &res) != nil {
		return "", false
	}
	rs := res.Conversation.State.RunState
	if rs == "" {
		rs = res.State.RunState
	}
	return rs, rs != ""
}

// ArchiveAppConversation archives and unpins a Desktop App conversation on disconnect.
func ArchiveAppConversation(ctx context.Context, convID string) error {
	if !isUUID(convID) {
		return nil
	}
	baseURL, token, canCreate, ok := ResolveBridge()
	if !ok || !canCreate {
		return nil
	}
	code, rb, err := bridgePost(ctx, baseURL, token, "/archive-conversation", map[string]any{"conversationId": convID})
	if err != nil {
		return err
	}
	if code >= 300 {
		return fmt.Errorf("archive failed (HTTP %d): %s", code, strings.TrimSpace(string(rb)))
	}
	return nil
}

// SendOptions controls how a message is delivered to an Antigravity Desktop App conversation.
type SendOptions struct {
	Title  string
	AsUser bool
	Reveal bool
	Pin    bool
}

// SendAppMessage delivers a message to an existing Antigravity Desktop App conversation via the sidecar bridge.
func SendAppMessage(ctx context.Context, convID, title, message string, asUser bool) (string, error) {
	return SendAppMessageWithOptions(ctx, convID, message, SendOptions{
		Title:  title,
		AsUser: asUser,
		Reveal: true,
	})
}

// SendAppMessageWithOptions delivers a message and optionally unarchives/pins the target conversation
// so it surfaces automatically in the Antigravity Desktop App sidebar.
func SendAppMessageWithOptions(ctx context.Context, convID, message string, opts SendOptions) (string, error) {
	if !isUUID(convID) {
		return "", fmt.Errorf("Antigravity conversation id must be a UUID")
	}
	baseURL, token, _, ok := ResolveBridge()
	if !ok {
		return "", fmt.Errorf("Antigravity Desktop App bridge sidecar is not running. Enable it in Landline Settings (or run: landline agy-bridge install) and restart Antigravity")
	}
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = "Landline update"
	}
	code, rb, err := bridgePost(ctx, baseURL, token, "/send-message", map[string]any{
		"conversationId": convID,
		"title":          title,
		"content":        message,
		"asUser":         opts.AsUser,
		"reveal":         opts.Reveal,
		"pin":            opts.Pin,
	})
	if err != nil {
		return "", fmt.Errorf("Antigravity App bridge request failed: %w", err)
	}
	var res struct {
		OK     bool   `json:"ok"`
		Stdout string `json:"stdout"`
		Stderr string `json:"stderr"`
		Error  string `json:"error"`
	}
	_ = json.Unmarshal(rb, &res)
	if code >= 300 || !res.OK {
		msg := res.Error
		if msg == "" {
			msg = res.Stderr
		}
		if msg == "" {
			msg = string(rb)
		}
		return "", fmt.Errorf("Antigravity App bridge returned HTTP %d: %s", code, strings.TrimSpace(msg))
	}
	return strings.TrimSpace(res.Stdout), nil
}

// ServeBridge runs the pure-Go Antigravity sidecar HTTP server (`landline agy-bridge`).
// Antigravity starts this binary and injects ANTIGRAVITY_LS_ADDRESS and ANTIGRAVITY_CSRF_TOKEN.
func ServeBridge() error {
	dataDir := os.Getenv("ANTIGRAVITY_EXECUTABLE_DATA_DIR")
	if dataDir == "" {
		dataDir = filepath.Join(userHome(), ".gemini", "antigravity", "sidecar_data", LandlineSidecarName, "data")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	tokPath := filepath.Join(dataDir, "token")
	tok := ""
	if b, err := os.ReadFile(tokPath); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		tok = strings.TrimSpace(string(b))
	} else {
		rb := make([]byte, 32)
		rand.Read(rb)
		tok = hex.EncodeToString(rb)
		if err := os.WriteFile(tokPath, []byte(tok+"\n"), 0o600); err != nil {
			return err
		}
	}
	port := DefaultLandlineBridgePort
	if p := os.Getenv("LANDLINE_AGY_BRIDGE_PORT"); p != "" {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			port = n
		}
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		port = ln.Addr().(*net.TCPAddr).Port
	}
	os.WriteFile(filepath.Join(dataDir, "port"), []byte(strconv.Itoa(port)+"\n"), 0o600)

	agentapiBin, _ := exec.LookPath("agentapi")
	if agentapiBin == "" {
		cand := filepath.Join(userHome(), ".gemini", "antigravity", "bin", "agentapi")
		if _, err := os.Stat(cand); err == nil {
			agentapiBin = cand
		}
	}
	lsAddr := strings.TrimSpace(os.Getenv("ANTIGRAVITY_LS_ADDRESS"))
	csrfTok := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CSRF_TOKEN"))

	callLS := func(ctx context.Context, method string, body any) (int, []byte, error) {
		if lsAddr == "" || csrfTok == "" {
			return 503, nil, fmt.Errorf("ANTIGRAVITY_LS_ADDRESS or ANTIGRAVITY_CSRF_TOKEN is not set")
		}
		payload, _ := json.Marshal(body)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+lsAddr+"/product.v1.ConversationService/"+method, bytes.NewReader(payload))
		if err != nil {
			return 500, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connect-Protocol-Version", "1")
		req.Header.Set("x-antigravity-csrf-token", csrfTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 502, nil, err
		}
		defer resp.Body.Close()
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		return resp.StatusCode, rb, nil
	}

	writeJSON := func(w http.ResponseWriter, code int, v any) {
		b, _ := json.Marshal(v)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		w.Write(b)
	}
	authOK := func(r *http.Request) bool {
		h := r.Header.Get("Authorization")
		if !strings.HasPrefix(h, "Bearer ") {
			return false
		}
		return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(h[7:])), []byte(tok)) == 1
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		caps := []string{"send-message"}
		if lsAddr != "" && csrfTok != "" {
			caps = append(caps, "create-conversation", "get-conversation", "update-conversation", "archive-conversation", "list-conversations")
		}
		writeJSON(w, 200, map[string]any{
			"ok":           true,
			"lsAddressSet": lsAddr != "",
			"csrfSet":      csrfTok != "",
			"projectId":    strings.TrimSpace(os.Getenv("ANTIGRAVITY_PROJECT_ID")),
			"agentapi":     agentapiBin,
			"capabilities": caps,
		})
	})

	mux.HandleFunc("/conversations", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(r) {
			writeJSON(w, 401, map[string]any{"ok": false, "error": "unauthorized"})
			return
		}
		includeArchived := r.URL.Query().Get("include_archived") == "1" || strings.EqualFold(r.URL.Query().Get("include_archived"), "true")
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		items := []any{}
		pageToken := ""
		for len(items) < 200 {
			body := map[string]any{"pageSize": min(100, 200-len(items)), "includeArchived": includeArchived}
			if pageToken != "" {
				body["pageToken"] = pageToken
			}
			code, rb, err := callLS(ctx, "ListConversations", body)
			if err != nil || code >= 300 {
				msg := string(rb)
				if err != nil {
					msg = err.Error()
				}
				writeJSON(w, 502, map[string]any{"ok": false, "error": strings.TrimSpace(msg)})
				return
			}
			var page struct {
				Conversations []any  `json:"conversations"`
				NextPageToken string `json:"nextPageToken"`
			}
			_ = json.Unmarshal(rb, &page)
			items = append(items, page.Conversations...)
			if page.NextPageToken == "" || len(page.Conversations) == 0 {
				break
			}
			pageToken = page.NextPageToken
		}
		writeJSON(w, 200, map[string]any{"ok": true, "count": len(items), "conversations": items})
	})

	mux.HandleFunc("/create-conversation", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(r) {
			writeJSON(w, 401, map[string]any{"ok": false, "error": "unauthorized"})
			return
		}
		var req struct {
			Title     string `json:"title"`
			Prompt    string `json:"prompt"`
			Model     string `json:"model"`
			ProjectID string `json:"projectId"`
			Workspace string `json:"workspace"`
			Pinned    bool   `json:"pinned"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "invalid_json"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		title := strings.TrimSpace(req.Title)
		prompt := strings.TrimSpace(req.Prompt)
		pid := strings.TrimSpace(req.ProjectID)
		if pid == "" {
			pid = resolveProjectIDForWorkspace(req.Workspace)
		}
		if pid == "" {
			pid = "outside-of-project"
		}
		cid := ""
		excludedIDs := collectExcludedUUIDs(prompt, title, pid)
		createdViaCLI := false
		startedAt := time.Now().UTC()

		// Prefer `agentapi new-conversation` when available: it registers a real user-initiated turn
		// (last_user_input_time + step 0 role=user) under the resolved projectId (workspace project or
		// "outside-of-project") so the thread ALWAYS appears immediately in the Antigravity side panel.
		if agentapiBin != "" && prompt != "" {
			args := []string{"new-conversation"}
			if title != "" {
				args = append(args, "--title="+title)
			}
			if m := strings.TrimSpace(req.Model); m != "" {
				args = append(args, "--model="+m)
			}
			args = append(args, prompt)
			cmd := exec.CommandContext(ctx, agentapiBin, args...)
			if wsDir := strings.TrimSpace(req.Workspace); wsDir != "" {
				if strings.HasPrefix(wsDir, "~/") {
					wsDir = filepath.Join(userHome(), wsDir[2:])
				}
				if st, serr := os.Stat(wsDir); serr == nil && st.IsDir() {
					cmd.Dir = wsDir
				}
			}
			cmd.Stdin = nil
			env := make([]string, 0, len(os.Environ())+1)
			for _, kv := range os.Environ() {
				if strings.HasPrefix(kv, "ANTIGRAVITY_PROJECT_ID=") {
					continue
				}
				env = append(env, kv)
			}
			env = append(env, "ANTIGRAVITY_PROJECT_ID="+pid)
			cmd.Env = env
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err == nil {
				createdViaCLI = true
				cid = extractCreatedConversationID(stdout.String(), prompt, title, pid)
				// If agentapi created the thread cleanly but changed its stdout schema, locate the newly
				// created conversation via ListConversations instead of spawning a duplicate thread.
				if cid == "" && lsAddr != "" && csrfTok != "" {
					if code, rb, lerr := callLS(ctx, "ListConversations", map[string]any{"pageSize": 20, "includeArchived": true}); lerr == nil && code < 300 {
						var listed struct {
							Conversations []struct {
								ID       string `json:"id"`
								Metadata struct {
									CreateTime string `json:"createTime"`
								} `json:"metadata"`
								Annotations struct {
									Title string `json:"title"`
								} `json:"annotations"`
							} `json:"conversations"`
						}
						if json.Unmarshal(rb, &listed) == nil {
							cutoff := startedAt.Add(-5 * time.Second)
							for _, c := range listed.Conversations {
								if !isUUID(c.ID) || excludedIDs[strings.ToLower(c.ID)] {
									continue
								}
								ct, terr := time.Parse(time.RFC3339Nano, c.Metadata.CreateTime)
								if terr != nil || ct.Before(cutoff) {
									continue
								}
								if title == "" || strings.TrimSpace(c.Annotations.Title) == title {
									cid = c.ID
									break
								}
							}
						}
					}
				}
				if cid == "" {
					fmt.Fprintf(os.Stderr, "[landline-agy-bridge] new-conversation succeeded but no fresh conversationId was found in output\n")
					writeJSON(w, 502, map[string]any{"ok": false, "error": "new-conversation succeeded but returned no fresh conversation id"})
					return
				}
			} else {
				fmt.Fprintf(os.Stderr, "[landline-agy-bridge] new-conversation failed (falling back to CreateConversation): %v\n", err)
			}
		}

		// Fallback: CreateConversation RPC with explicit projectId ("outside-of-project" or matched project UUID)
		// + send-message --as-user so last_user_input_step_index is set and the sidebar always lists the thread.
		if cid == "" && !createdViaCLI {
			body := map[string]any{
				"projectId": pid,
			}
			if title != "" {
				body["title"] = title
			}
			if strings.TrimSpace(req.Model) != "" {
				body["model"] = strings.TrimSpace(req.Model)
			}
			if prompt != "" && agentapiBin == "" {
				body["prompt"] = []map[string]any{{"text": prompt}}
			}
			code, rb, err := callLS(ctx, "CreateConversation", body)
			if err != nil || code >= 300 {
				msg := string(rb)
				if err != nil {
					msg = err.Error()
				}
				writeJSON(w, 502, map[string]any{"ok": false, "error": strings.TrimSpace(msg)})
				return
			}
			var created struct {
				Conversation struct {
					ID string `json:"id"`
				} `json:"conversation"`
			}
			_ = json.Unmarshal(rb, &created)
			cid = created.Conversation.ID
			if !isUUID(cid) {
				writeJSON(w, 502, map[string]any{"ok": false, "error": "CreateConversation returned no conversation id"})
				return
			}
			if prompt != "" && agentapiBin != "" {
				scmd := exec.CommandContext(ctx, agentapiBin, "send-message", "--as-user", cid, prompt)
				scmd.Stdin = nil
				var serrBuf bytes.Buffer
				scmd.Stderr = &serrBuf
				if serr := scmd.Run(); serr != nil {
					msg := strings.TrimSpace(serrBuf.String())
					if msg == "" {
						msg = serr.Error()
					}
					fmt.Fprintf(os.Stderr, "[landline-agy-bridge] fallback send-message --as-user failed: %s\n", msg)
					writeJSON(w, 502, map[string]any{"ok": false, "conversationId": cid, "error": "created conversation but failed to deliver prompt: " + msg})
					return
				}
			}
		}

		// Always ensure newly created conversations are unarchived and titled in the Antigravity side panel.
		// Never update a conversation ID that appeared in the prompt/title/projectId.
		if lsAddr != "" && csrfTok != "" && isUUID(cid) && !excludedIDs[strings.ToLower(cid)] {
			ann := map[string]any{"archived": false}
			if req.Pinned {
				ann["pinned"] = true
			}
			if title != "" {
				ann["title"] = title
			}
			_, _, _ = callLS(ctx, "UpdateConversation", map[string]any{
				"conversationId": cid,
				"annotations":    ann,
			})
		}
		writeJSON(w, 200, map[string]any{"ok": true, "conversationId": cid, "projectId": pid})
	})

	mux.HandleFunc("/get-conversation", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(r) {
			writeJSON(w, 401, map[string]any{"ok": false, "error": "unauthorized"})
			return
		}
		var req struct {
			ConversationID string `json:"conversationId"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil || !isUUID(req.ConversationID) {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "valid conversationId is required"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		code, rb, err := callLS(ctx, "GetConversation", map[string]any{"conversationId": req.ConversationID})
		if err != nil || code >= 300 {
			msg := string(rb)
			if err != nil {
				msg = err.Error()
			}
			writeJSON(w, 502, map[string]any{"ok": false, "error": strings.TrimSpace(msg)})
			return
		}
		var conv any
		_ = json.Unmarshal(rb, &conv)
		writeJSON(w, 200, map[string]any{"ok": true, "conversation": conv})
	})

	mux.HandleFunc("/archive-conversation", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(r) {
			writeJSON(w, 401, map[string]any{"ok": false, "error": "unauthorized"})
			return
		}
		var req struct {
			ConversationID string `json:"conversationId"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil || !isUUID(req.ConversationID) {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "valid conversationId is required"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		code, rb, err := callLS(ctx, "UpdateConversation", map[string]any{
			"conversationId": req.ConversationID,
			"annotations":    map[string]any{"archived": true, "pinned": false},
		})
		if err != nil || code >= 300 {
			msg := string(rb)
			if err != nil {
				msg = err.Error()
			}
			writeJSON(w, 502, map[string]any{"ok": false, "error": strings.TrimSpace(msg)})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "conversationId": req.ConversationID})
	})

	mux.HandleFunc("/send-message", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(r) {
			writeJSON(w, 401, map[string]any{"ok": false, "error": "unauthorized"})
			return
		}
		var req struct {
			ConversationID string `json:"conversationId"`
			Title          string `json:"title"`
			Content        string `json:"content"`
			AsUser         bool   `json:"asUser"`
			Reveal         *bool  `json:"reveal"`
			Pin            bool   `json:"pin"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "invalid_json"})
			return
		}
		if !isUUID(req.ConversationID) || strings.TrimSpace(req.Content) == "" {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "valid conversationId and content are required"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		shouldReveal := req.Reveal == nil || *req.Reveal
		if lsAddr != "" && csrfTok != "" && (shouldReveal || req.Pin) {
			ann := map[string]any{"archived": false}
			if req.Pin {
				ann["pinned"] = true
				if strings.TrimSpace(req.Title) != "" {
					ann["title"] = strings.TrimSpace(req.Title)
				}
			}
			_, _, _ = callLS(ctx, "UpdateConversation", map[string]any{
				"conversationId": req.ConversationID,
				"annotations":    ann,
			})
		}
		if agentapiBin == "" {
			writeJSON(w, 500, map[string]any{"ok": false, "error": "agentapi binary not found"})
			return
		}
		args := []string{"send-message"}
		if req.AsUser {
			args = append(args, "--as-user")
		} else if strings.TrimSpace(req.Title) != "" {
			args = append(args, "--title="+strings.TrimSpace(req.Title))
		}
		args = append(args, req.ConversationID, strings.TrimSpace(req.Content))
		cmd := exec.CommandContext(ctx, agentapiBin, args...)
		cmd.Stdin = nil
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		code := 200
		if err != nil {
			code = 500
		}
		writeJSON(w, code, map[string]any{
			"ok":             err == nil,
			"conversationId": req.ConversationID,
			"stdout":         strings.TrimSpace(stdout.String()),
			"stderr":         strings.TrimSpace(stderr.String()),
		})
	})

	fmt.Fprintf(os.Stderr, "[landline-agy-bridge] listening on http://127.0.0.1:%d\n", port)
	return http.Serve(ln, mux)
}
