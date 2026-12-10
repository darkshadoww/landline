package api

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

// DefaultRepoURL is the repository that self-healing sessions check out to prepare a PR.
// Override with LANDLINE_REPO_URL when running against a fork or internal mirror.
const DefaultRepoURL = "https://github.com/darkshadoww/landline"

type codingAgent struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Path  string `json:"path"`
}

type codingAgentSpec struct {
	id, label string
	binNames  []string
	extra     []string // additional candidate absolute paths beyond standard dirs
}

func healRepoURL() string {
	if u := strings.TrimSpace(os.Getenv("LANDLINE_REPO_URL")); u != "" {
		return u
	}
	return DefaultRepoURL
}

func findCodingBin(names []string, extra []string) string {
	home, _ := os.UserHomeDir()
	dirs := []string{"/opt/homebrew/bin", "/usr/local/bin", filepath.Join(home, ".local/bin"), filepath.Join(home, "bin")}
	for _, n := range names {
		for _, d := range dirs {
			p := filepath.Join(d, n)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	for _, p := range extra {
		if p == "" {
			continue
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

// detectCodingAgents lists interactive coding agent CLIs installed on this Mac.
func detectCodingAgents() []codingAgent {
	home, _ := os.UserHomeDir()
	claudeGlob, _ := filepath.Glob(filepath.Join(home, "Library/Application Support/Claude/claude-code/*/*/claude.app/Contents/MacOS/claude"))
	claudeExtra := []string{filepath.Join(home, ".claude/local/claude")}
	if len(claudeGlob) > 0 {
		claudeExtra = append(claudeExtra, claudeGlob[len(claudeGlob)-1])
	}
	specs := []codingAgentSpec{
		{id: "claude", label: "Claude Code", binNames: []string{"claude"}, extra: claudeExtra},
		{id: "codex", label: "Codex", binNames: []string{"codex"}, extra: []string{
			osx.CodexPath(),
			filepath.Join(home, ".codex/packages/standalone/current/codex"),
			"/Applications/ChatGPT.app/Contents/Resources/codex",
			"/Applications/Codex.app/Contents/Resources/codex",
		}},
		{id: "agy", label: "Antigravity", binNames: []string{"agy"}, extra: []string{
			filepath.Join(home, ".gemini/antigravity/bin/agy"),
		}},
		{id: "gemini", label: "Gemini CLI", binNames: []string{"gemini"}},
		{id: "opencode", label: "OpenCode", binNames: []string{"opencode"}},
		{id: "aider", label: "Aider", binNames: []string{"aider"}},
	}
	out := make([]codingAgent, 0, len(specs))
	for _, sp := range specs {
		if p := findCodingBin(sp.binNames, sp.extra); p != "" {
			out = append(out, codingAgent{ID: sp.id, Label: sp.label, Path: p})
		}
	}
	return out
}

type healRequest struct {
	Agent  string `json:"agent"`
	Area   string `json:"area"`
	Target string `json:"target"`
	Action string `json:"action"`
	Error  string `json:"error"`
	Fix    string `json:"fix"`
	Detail string `json:"detail"`
}

func macOSVersion() string {
	if out, err := osx.Quick(2*time.Second, "", "/usr/bin/sw_vers", "-productVersion"); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			return v
		}
	}
	return runtime.GOOS
}

func areaInvestigationHints(area, target string) string {
	a := strings.ToLower(strings.TrimSpace(area + " " + target))
	switch {
	case strings.Contains(a, "agent") || strings.Contains(a, "codex") || strings.Contains(a, "claude") || strings.Contains(a, "antigravity") || strings.Contains(a, "agy") || strings.Contains(a, "gemini") || strings.Contains(a, "grok") || strings.Contains(a, "muse") || strings.Contains(a, "dots"):
		return `- Inspect the target agent on this Mac directly: check its installed version, CLI flags (--help), desktop app bundle, and local config/data directories.
- Figure out where this agent stores its conversations/threads/sessions, how it registers MCP servers and skills, and what non-interactive or local API mechanism works reliably for waking or resuming a thread.
- Test candidate commands, flags, JSON output formats, and MCP connectivity directly in isolation to confirm the exact cause of the failure.`
	case strings.Contains(a, "gmail") || strings.Contains(a, "imap") || strings.Contains(a, "email") || strings.Contains(a, "oauth"):
		return `- Inspect the email/OAuth setup state on this Mac: check installed gcloud/CLI auth state (if Gmail API), OAuth redirect/callback behavior, required scopes, Pub/Sub or IMAP connectivity, and the exact API error returned.
- Test the failing auth, watch, or mailbox read step directly to confirm whether this is a local configuration issue, an upstream provider change, or a bug in Landline's setup flow.`
	case strings.Contains(a, "source") || strings.Contains(a, "imessage") || strings.Contains(a, "whatsapp") || strings.Contains(a, "calls") || strings.Contains(a, "contacts") || strings.Contains(a, "perm"):
		return `- Inspect macOS privacy permissions (Full Disk Access, Contacts, Automation) and the relevant local database or client session on this macOS version.
- Check whether macOS changed a database path/schema, code-signing requirement, or client protocol, and verify with a safe read-only probe.`
	case strings.Contains(a, "ingress") || strings.Contains(a, "tunnel") || strings.Contains(a, "tailscale") || strings.Contains(a, "cloudflare") || strings.Contains(a, "ngrok"):
		return `- Inspect the installed tunnel/ingress CLI status, daemon state, local listener reachability, and HTTPS/routing behavior.
- Check whether CLI flags, output format, or account/funnel prerequisites changed in the installed version.`
	case strings.Contains(a, "gate") || strings.Contains(a, "noise") || strings.Contains(a, "sim"):
		return `- Inspect the configured noise-filter provider, model name, endpoint/request schema, and response format.
- Test a minimal request against the provider (using existing credentials safely without printing secrets) to see what changed.`
	default:
		return `- Reproduce and probe the failing step directly on this Mac before writing code: inspect the installed tools, permissions, local API responses, and daemon logs.
- Try small direct experiments to confirm whether the failure comes from a changed external CLI/API/OS behavior, a missing prerequisite, or a bug in Landline.`
	}
}

// buildHealPrompt creates a self-contained, timeless debugging + PR prompt with live non-secret diagnostics.
// It intentionally avoids hardcoding internal repo file paths so it never goes stale as the codebase evolves.
func (s *Server) buildHealPrompt(req healRequest) string {
	var sb strings.Builder
	exe, _ := os.Executable()
	repoURL := healRepoURL()

	sb.WriteString("A Landline setup or connection step failed on this Mac. You may have no prior context on Landline — investigate why it failed, fix the root cause in the Landline repository, verify the fix locally, and prepare a clean Pull Request.\n\n")

	sb.WriteString("## Failure summary\n")
	if req.Action != "" {
		sb.WriteString("- Action: " + req.Action + "\n")
	}
	if req.Area != "" {
		sb.WriteString("- Area: " + req.Area + "\n")
	}
	if req.Target != "" {
		sb.WriteString("- Target: " + req.Target + "\n")
	}
	if req.Error != "" {
		sb.WriteString("- Error shown to user: " + req.Error + "\n")
	}
	if req.Fix != "" {
		sb.WriteString("- Suggested fix shown: " + req.Fix + "\n")
	}
	if req.Detail != "" {
		sb.WriteString("- Extra context: " + req.Detail + "\n")
	}

	sb.WriteString("\n## Environment snapshot (metadata only, no secrets)\n")
	fmt.Fprintf(&sb, "- Landline version: %s\n", Version)
	fmt.Fprintf(&sb, "- OS / Arch: macOS %s (%s)\n", macOSVersion(), runtime.GOARCH)
	if exe != "" {
		fmt.Fprintf(&sb, "- Running binary: %s\n", exe)
	}
	fmt.Fprintf(&sb, "- Data directory: %s\n", store.Home())
	fmt.Fprintf(&sb, "- Local dashboard/API: http://%s\n", s.Addr)
	fmt.Fprintf(&sb, "- Repository URL: %s\n", repoURL)

	// Installed tools and apps detected on this Mac.
	detectedLines := []string{}
	for _, f := range osx.Detect() {
		if f.OK {
			detectedLines = append(detectedLines, fmt.Sprintf("%s (%s)", f.Label, f.Detail))
		}
	}
	if len(detectedLines) > 0 {
		sb.WriteString("- Detected local tools/apps: " + strings.Join(detectedLines, "; ") + "\n")
	}

	// Connected sources & agents summary (names and states only).
	srcSummary := []string{}
	for _, h := range s.sourcesHealth() {
		typ, _ := h["type"].(string)
		acct, _ := h["account"].(string)
		state, _ := h["state"].(string)
		detail, _ := h["detail"].(string)
		if state == "error" && detail != "" {
			srcSummary = append(srcSummary, fmt.Sprintf("%s(%s): %s - %s", typ, acct, state, store.Clip(detail, 120)))
		} else {
			srcSummary = append(srcSummary, fmt.Sprintf("%s: %s", typ, state))
		}
	}
	if len(srcSummary) > 0 {
		sb.WriteString("- Sources: " + strings.Join(srcSummary, "; ") + "\n")
	}
	agSummary := []string{}
	for _, a := range s.S.Agents() {
		agSummary = append(agSummary, fmt.Sprintf("%s (%s)", a.ID, a.Kind))
	}
	if len(agSummary) > 0 {
		sb.WriteString("- Connected agents: " + strings.Join(agSummary, ", ") + "\n")
	}

	// Recent warning/error log entries (Landline logs are metadata-only).
	errs := s.S.Logs(0, 10, "error")
	warns := s.S.Logs(0, 8, "warn")
	if len(errs) > 0 || len(warns) > 0 {
		sb.WriteString("\n## Recent daemon errors and warnings (metadata only)\n")
		for _, l := range errs {
			fmt.Fprintf(&sb, "- [ERROR] %s %s: %s %s\n", l.At, l.Area, l.Msg, store.Clip(l.Data, 200))
		}
		for _, l := range warns {
			fmt.Fprintf(&sb, "- [WARN] %s %s: %s %s\n", l.At, l.Area, l.Msg, store.Clip(l.Data, 200))
		}
	}

	sb.WriteString("\n## Step 1: Investigate and reproduce on this Mac\n")
	sb.WriteString(areaInvestigationHints(req.Area, req.Target) + "\n")
	sb.WriteString("- Verify your hypothesis with real observations before editing code. Do not guess.\n")

	sb.WriteString("\n## Step 2: Check out the repository and explore the codebase\n")
	fmt.Fprintf(&sb, "- Locate an existing local checkout of Landline if one is already on this machine, or clone %s into a clean working directory.\n", repoURL)
	sb.WriteString("- Make sure you are on an up-to-date default branch, then create a focused branch (for example: `git checkout -b fix/<short-description>`).\n")
	sb.WriteString("- Read the repository's README, docs, and agent/developer guidelines to understand the architecture, conventions, and testing rules, then locate the relevant code for this failure.\n")

	sb.WriteString("\n## Step 3: Implement a clean fix and verify it\n")
	sb.WriteString("- Fix the root cause cleanly and backwards-compatibly. If an external tool or prerequisite is missing or changed, also ensure the user-facing error explains the exact fix.\n")
	sb.WriteString("- Test your change safely in an isolated temporary environment (never modify or delete the user's live data directory, real Keychain items, or unrelated background services).\n")
	sb.WriteString("- Confirm the exact failing scenario now works end-to-end and run the repository's relevant verification checks.\n")

	sb.WriteString("\n## Step 4: Prepare a Pull Request\n")
	sb.WriteString("- Review `git diff` to ensure the change is minimal, clean, and contains zero secrets, tokens, Keychain values, or personal message data.\n")
	sb.WriteString("- Commit with a clear message, push your branch, and open a Pull Request (for example with `gh pr create`), or leave the committed branch with a ready-to-paste PR summary if remote push is not available.\n")
	sb.WriteString("- In the PR description, include: (1) root cause found, (2) what changed and why, and (3) how you verified the fix.\n")

	return sb.String()
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func launcherCommandLine(agent codingAgent, promptPath string) string {
	qBin := shellSingleQuote(agent.Path)
	qPrompt := shellSingleQuote(promptPath)
	switch agent.ID {
	case "agy":
		return fmt.Sprintf(`exec %s -i "$(cat %s)"`, qBin, qPrompt)
	case "gemini":
		return fmt.Sprintf(`exec %s -i "$(cat %s)"`, qBin, qPrompt)
	case "opencode":
		return fmt.Sprintf(`exec %s --prompt "$(cat %s)"`, qBin, qPrompt)
	case "aider":
		return fmt.Sprintf(`exec %s --message "$(cat %s)"`, qBin, qPrompt)
	default: // claude, codex
		return fmt.Sprintf(`exec %s "$(cat %s)"`, qBin, qPrompt)
	}
}

// healAgents is GET /v1/heal/agents: lists detected coding agents on this Mac.
func (s *Server) healAgents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		fail(w, 405, "use GET", "")
		return
	}
	writeJSON(w, 200, map[string]any{
		"agents":   detectCodingAgents(),
		"repo_url": healRepoURL(),
	})
}

func parseHealReq(r *http.Request) healRequest {
	in := body(r)
	return healRequest{
		Agent:  strings.TrimSpace(in["agent"]),
		Area:   strings.TrimSpace(in["area"]),
		Target: strings.TrimSpace(in["target"]),
		Action: strings.TrimSpace(in["action"]),
		Error:  store.Clip(strings.TrimSpace(in["error"]), 1000),
		Fix:    store.Clip(strings.TrimSpace(in["fix"]), 500),
		Detail: store.Clip(strings.TrimSpace(in["detail"]), 1000),
	}
}

// healPrompt is POST /v1/heal/prompt: builds the self-healing prompt without launching a session.
func (s *Server) healPrompt(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	req := parseHealReq(r)
	writeJSON(w, 200, map[string]any{
		"ok":       true,
		"prompt":   s.buildHealPrompt(req),
		"agents":   detectCodingAgents(),
		"repo_url": healRepoURL(),
	})
}

// healStart is POST /v1/heal/start: writes the prompt and opens a live interactive session in Terminal
// with the chosen detected coding agent to investigate, fix, and prepare a PR.
func (s *Server) healStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	req := parseHealReq(r)
	detected := detectCodingAgents()
	if len(detected) == 0 {
		fail(w, 400, "no local coding agent CLI was detected on this Mac", "install Claude Code, Codex, Antigravity, or Gemini CLI, or click Copy debug prompt")
		return
	}
	chosen := detected[0]
	if req.Agent != "" {
		found := false
		for _, a := range detected {
			if a.ID == req.Agent {
				chosen = a
				found = true
				break
			}
		}
		if !found {
			fail(w, 400, fmt.Sprintf("coding agent %q is not installed on this Mac", req.Agent), "pick one of the detected agents")
			return
		}
	}

	prompt := s.buildHealPrompt(req)
	dir := filepath.Join(store.Home(), "heal")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fail(w, 500, "could not create heal folder: "+err.Error(), "")
		return
	}
	stamp := time.Now().Format("20060102-150405")
	promptPath := filepath.Join(dir, "heal-"+stamp+".md")
	scriptPath := filepath.Join(dir, "heal-"+stamp+".command")
	if err := os.WriteFile(promptPath, []byte(prompt), 0o600); err != nil {
		fail(w, 500, "could not write healing prompt: "+err.Error(), "")
		return
	}

	home, _ := os.UserHomeDir()
	script := "#!/bin/zsh\n" +
		"export PATH=\"/opt/homebrew/bin:/usr/local/bin:" + filepath.Join(home, ".local/bin") + ":$PATH\"\n" +
		"cd " + shellSingleQuote(home) + "\n" +
		"echo \"Starting " + chosen.Label + " healing session for Landline...\"\n" +
		"echo \"Prompt saved at: " + promptPath + "\"\n" +
		"echo \"\"\n" +
		launcherCommandLine(chosen, promptPath) + "\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		fail(w, 500, "could not write launcher script: "+err.Error(), "")
		return
	}

	launched := false
	if os.Getenv("LANDLINE_NO_OPEN") != "1" {
		if _, err := osx.Quick(5*time.Second, "", "/usr/bin/open", "-a", "Terminal", scriptPath); err != nil {
			fail(w, 500, "could not open Terminal for "+chosen.Label+": "+err.Error(), "run in Terminal: "+scriptPath)
			return
		}
		launched = true
	}
	s.S.Log("info", "heal", "started healing session", map[string]any{"agent": chosen.ID, "area": req.Area, "target": req.Target, "launched": launched})
	writeJSON(w, 200, map[string]any{
		"ok":          true,
		"agent":       chosen.ID,
		"label":       chosen.Label,
		"prompt_path": promptPath,
		"script_path": scriptPath,
		"launched":    launched,
		"prompt":      prompt,
	})
}
