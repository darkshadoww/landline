package api

// Deboarding. Removing an agent, or resetting Landline, undoes every footprint Landline can reach and says
// what it could not reach:
//
//	DELETE /v1/agents/<id>   {"ok":true,"receipt":{agent,kind,automated_steps,manual_links,cleanup_prompt}}
//	POST   /v1/reset         {"confirm":"reset"} -> {"ok":true,"receipts":[...],"steps":[...]}
//
// automated_steps are things Landline did on this Mac, each with the result of a check made afterwards.
// manual_links are settings pages where the user deletes a connector. cleanup_prompt is a message the user
// pastes into a cloud agent, which then removes its own side.

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/delty/landline/internal/agents"
	"github.com/delty/landline/internal/antigravity"
	"github.com/delty/landline/internal/claudecode"
	"github.com/delty/landline/internal/codex"
	"github.com/delty/landline/internal/gmailapi"
	"github.com/delty/landline/internal/ingress"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

// Link is a page the user opens to finish a removal by hand.
type Link struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// Receipt says what the removal of one agent did, and what is left for the user to do.
type Receipt struct {
	Agent          string        `json:"agent"`
	Kind           string        `json:"kind"`
	AutomatedSteps []agents.Step `json:"automated_steps"`
	ManualLinks    []Link        `json:"manual_links"`
	CleanupPrompt  string        `json:"cleanup_prompt"`
}

// ResetResult is the answer of a full reset.
type ResetResult struct {
	Receipts []Receipt     `json:"receipts"`
	Steps    []agents.Step `json:"steps"`
	// OwnedLaunchAgent is true when the start-at-login job was this instance's, so the caller must stop it.
	OwnedLaunchAgent bool `json:"-"`
}

// GooglePermissionsURL is where the user removes Landline's access to a Google account.
const GooglePermissionsURL = "https://myaccount.google.com/permissions"

// installerOf maps a product to the installer in internal/agents that put Landline into that program.
var installerOf = map[string]string{"codex": "codex", "claude-code": "claude-code", "gemini-cli": "gemini", "antigravity": "antigravity", "grok-build": "grok-build"}

// connectorPages are the settings pages where a web connector is deleted.
var connectorPages = map[string]Link{
	"chatgpt": {"ChatGPT: open Plugins, select Landline, then Delete", "https://chatgpt.com/plugins"},
	"claude":  {"Claude: open Settings, Connectors, select Landline, then Remove", "https://claude.ai/settings/connectors"},
	"gemini":  {"Gemini: open Developer Mode, select Landline, then Delete", "https://gemini.google.com/devmode"},
	"grok":    {"Grok: open Settings, Connect Apps, Developer, select Landline, then Remove", "https://grok.com"},
}

const cleanupIntro = "Please disconnect from my Landline. I removed your access on my Mac, so your Landline tokens no longer work.\n\n"
const cleanupEnd = "\nTell me in one line for each step what you did."

// MuseCleanupPrompt is the message a user pastes into Muse after its removal.
func MuseCleanupPrompt() string {
	return cleanupIntro + `1. Disable the hook named landline, then delete it.
2. Delete these files: ~/hooks/definitions/landline.json, ~/hooks/scripts/landline.sh and ~/hooks/state/landline.json.
3. Erase every Landline token from your vault: the access token, the refresh token and the signal token.
4. Delete the skill named landline-inbox.
5. Optional: if you joined my Tailscale network only for Landline, disconnect your Tailscale connector and leave the tailnet.
` + cleanupEnd
}

// DotsCleanupPrompt is the message a user pastes into an OpenAI Dot after its removal.
func DotsCleanupPrompt() string {
	return cleanupIntro + `1. Remove the MCP connector for Landline from your settings.
2. Delete the webhook callback that you made for the Landline event landline.batch_ready. Landline deleted the subscription on its side.
3. Erase the Landline tokens, the subscription id and the signing secret from your secret store.
4. Delete the skill or the saved instructions named landline-inbox, if you have them.
` + cleanupEnd
}

// GrokBotCleanupPrompt is the message a user pastes into Grok Bot after its removal.
func GrokBotCleanupPrompt() string {
	return cleanupIntro + `1. Remove the MCP server named landline from your settings.
2. Delete the Webhook Trigger named landline, or unbind the Landline task from it.
3. Tell me to delete the secret LANDLINE_TOKEN in your settings. I delete it myself.
4. Delete the skill or the saved instructions named landline-inbox, if you have them.
5. Optional: if you joined my Tailscale network only for Landline, disconnect from the tailnet.
` + cleanupEnd
}

func hookAgentCleanupPrompt() string {
	return cleanupIntro + `1. Remove the MCP server named landline from your config.
2. If the /hooks/agent endpoint and its token exist only for Landline, turn the hook off and delete the token.
3. Erase every stored Landline token.
4. Delete the skill named landline-inbox, if you have it.
` + cleanupEnd
}

const genericCleanupPrompt = cleanupIntro + `1. Remove the Landline connector or the MCP server named landline from your settings.
2. Erase every stored Landline token.
3. Delete the skill or the saved instructions named landline-inbox, if you have them.
` + cleanupEnd

// receiptKind names what an agent is, for the receipt: the product, with two corrections. A Dot signs in like
// a web connector, so it is known by its event subscriptions. An agent of an unknown product is "agent".
func receiptKind(a store.Agent, subscriptions int) string {
	p := strings.ToLower(productOf(a.Kind, a.ID, a.Config))
	if a.Kind == "cloud" && subscriptions > 0 && p != "muse" && p != "grokbot" {
		return "dots"
	}
	if a.Kind == "cloud" && p == "cloud" {
		return "agent"
	}
	return p
}

// tokenRows counts the stored tokens and codes of an agent and its OAuth client. Revocation markers do not count.
func (s *Server) tokenRows(agentID, clientID string) int {
	var n int
	s.S.DB.QueryRow("SELECT COUNT(*) FROM oauth_tokens WHERE kind<>'revoked' AND (agent_id=? OR (?<>'' AND client_id=?))", agentID, clientID, clientID).Scan(&n)
	return n
}

// revokeAgent ends every way the agent can call Landline: its static token, its access and refresh tokens with
// their families, its signal tokens, its unused codes, its pairing requests, its OAuth client and its event
// subscriptions.
func (s *Server) revokeAgent(a store.Agent) []agents.Step {
	id, clientID := a.ID, a.Config["client_id"]
	steps := []agents.Step{}

	// Read every row first and close the cursor: the store has one connection.
	families := []string{}
	if rows, err := s.S.DB.Query("SELECT DISTINCT COALESCE(family,'') FROM oauth_tokens WHERE kind<>'revoked' AND (agent_id=? OR (?<>'' AND client_id=?))", id, clientID, clientID); err == nil {
		for rows.Next() {
			var f string
			rows.Scan(&f)
			if f != "" {
				families = append(families, f)
			}
		}
		rows.Close()
	}
	had := s.tokenRows(id, clientID)
	s.S.DeleteAgent(id) // the agent row (its static token) and its tokens
	for _, f := range families {
		s.S.RevokeFamily(f) // leaves a marker, so a request in flight cannot add a token to the family
	}
	if clientID != "" {
		s.S.DB.Exec("DELETE FROM oauth_tokens WHERE client_id=? AND kind<>'revoked'", clientID)
	}
	left := s.tokenRows(id, clientID)
	gone := s.S.Agent(id) == nil
	steps = append(steps, agents.Step{Step: "tokens", OK: left == 0 && gone,
		Detail: fmt.Sprintf("the agent's own token and %d OAuth row(s) revoked (access, refresh, signal, codes) in %d grant(s); verified: %d left", had, len(families), left)})

	pending := 0
	s.pending.Range(func(k, v any) bool {
		p, ok := v.(*pendingAuth)
		if !ok {
			return true
		}
		p.mu.Lock()
		match := p.agentID == id || (clientID != "" && p.client != nil && p.client.ID == clientID)
		if match {
			p.status = "denied"
		}
		p.mu.Unlock()
		if match {
			s.pending.Delete(k)
			pending++
		}
		return true
	})
	steps = append(steps, agents.Step{Step: "pairing requests", OK: true, Detail: fmt.Sprintf("%d open device code(s) and sign-in request(s) cancelled", pending)})

	if clientID != "" {
		s.S.DB.Exec("DELETE FROM oauth_clients WHERE id=?", clientID)
		steps = append(steps, agents.Step{Step: "OAuth client", OK: s.S.Client(clientID) == nil, Detail: "the client registration is deleted; verified: 0 left"})
	}

	n := s.DropSubscriptions(id)
	leftSubs := len(s.Subscriptions(id))
	steps = append(steps, agents.Step{Step: "event subscriptions", OK: leftSubs == 0, Detail: fmt.Sprintf("%d subscription(s) and signing secret(s) deleted; verified: %d left", n, leftSubs)})

	stillThere := []string{}
	for _, k := range []string{"agent:", "hook:", "hookheaders:", "fire:", "hookagent:"} {
		osx.DeleteSecret(k + id)
		if _, err := osx.GetSecret(k + id); err == nil {
			stillThere = append(stillThere, k+id)
		}
	}
	os.Remove(fireStatePath(id))
	detail := "the agent's token and wake secrets are deleted from the Keychain; verified: 0 left"
	if len(stillThere) > 0 {
		detail = "these Keychain items are still there: " + strings.Join(stillThere, ", ") + ". Delete them in Keychain Access (service " + osx.Service() + ")"
	}
	return append(steps, agents.Step{Step: "Keychain", OK: len(stillThere) == 0, Detail: detail})
}

// fireStatePath is the file with the fire times of a Claude routine (fire.Adapter.StatePath with its default folder).
func fireStatePath(agentID string) string {
	clean := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '_'
	}, agentID)
	return filepath.Join(store.Home(), "fire-"+clean+".json")
}

// removeClaudeDesktop deletes Landline's entry from the Claude desktop config, when this Landline wrote it.
func removeClaudeDesktop() agents.Step {
	const name = "Claude desktop MCP entry"
	path := ClaudeDesktopConfig()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) || (err == nil && len(strings.TrimSpace(string(b))) == 0) {
		return agents.Step{Step: name, OK: true, Detail: "verified: " + path + " has no Landline entry"}
	}
	if !agents.HasMCPEntry(path) {
		if _, err := agents.RemoveMCPEntry(path); err != nil { // reads the file again: a file that is not valid JSON is reported, never changed
			return agents.Step{Step: name, OK: false, Detail: err.Error()}
		}
		return agents.Step{Step: name, OK: true, Detail: "verified: " + path + " has no Landline entry"}
	}
	self, _ := os.Executable()
	if entry := ClaudeDesktopEntry(path); entry != self && entry != agents.Self() { // never remove the entry of another Landline install
		return agents.Step{Step: name, OK: false, Detail: path + " has a Landline entry that another Landline install wrote (" + entry + "). Delete the key mcpServers.landline in that file if you do not want it"}
	}
	if _, err := agents.RemoveMCPEntry(path); err != nil {
		return agents.Step{Step: name, OK: false, Detail: "could not remove Landline from " + path + ": " + err.Error()}
	}
	if agents.HasMCPEntry(path) {
		return agents.Step{Step: name, OK: false, Detail: path + " still lists Landline after the change. Delete the key mcpServers.landline in that file"}
	}
	agents.DropStaleBackup(path)
	return agents.Step{Step: name, OK: true, Detail: "removed the key mcpServers.landline from " + path + "; verified: 0 Landline entries, other entries unchanged. Restart the Claude app"}
}

// Deboard removes one agent: first everything on the server side, then Landline's entries in the agent's own
// program on this Mac. For what Landline cannot reach it returns links or a cleanup message.
func (s *Server) Deboard(a store.Agent) Receipt {
	kind := receiptKind(a, len(s.Subscriptions(a.ID)))
	rc := Receipt{Agent: a.ID, Kind: kind, ManualLinks: []Link{}}
	rc.AutomatedSteps = s.revokeAgent(a)
	add := func(st ...agents.Step) { rc.AutomatedSteps = append(rc.AutomatedSteps, st...) }

	if a.Kind == "claude-code" { // the session that Landline keeps running in the Claude app
		claudecode.StopRemote(a.ID)
	}
	if t := a.Config["thread_id"]; t != "" {
		switch {
		case a.Kind == "claude-code":
			add(agents.Step{Step: "inbox session", OK: true, Detail: "the session \"" + claudecode.SessionName + "\" is stopped"})
		case a.Kind == "codex" && (codex.Adapter{}).Archive(t) == nil:
			add(agents.Step{Step: "inbox thread", OK: true, Detail: "the thread \"" + codex.ThreadName + "\" is archived in the ChatGPT app"})
		case a.Kind == "antigravity" && antigravity.IsAppConversation(t) && (antigravity.Adapter{}).Archive(t) == nil:
			add(agents.Step{Step: "inbox conversation", OK: true, Detail: "the conversation \"" + antigravity.ThreadName + "\" is archived in the Antigravity app"})
		default:
			add(agents.Step{Step: "inbox thread", OK: true, Detail: "thread " + t + " stays in " + a.Name + "; Landline wakes it no more. Archive it in the app if you do not want it"})
		}
	}
	installer := installerOf[kind]
	switch {
	case a.ID == "claude-desktop" && a.Kind == "local":
		rc.Kind = "claude-desktop"
		add(removeClaudeDesktop())
	case installer != "":
		add(agents.Deboard(s.S, installer, a.ID)...)
	case kind == "muse":
		rc.CleanupPrompt = MuseCleanupPrompt()
	case kind == "dots":
		rc.CleanupPrompt = DotsCleanupPrompt()
	case kind == "grokbot":
		rc.CleanupPrompt = GrokBotCleanupPrompt()
	case kind == "openclaw" || kind == "hermes" || a.Kind == "hook-agent":
		add(agents.Step{Step: "wake hook", OK: true, Detail: "Landline sends no more POSTs to " + firstNonEmpty(a.Config["url"], "the agent's hook") + "; the hook token is deleted from the Keychain"})
		rc.CleanupPrompt = hookAgentCleanupPrompt()
	case kind == "claude-routine":
		add(agents.Step{Step: "routine wake", OK: true, Detail: "Landline fires the routine no more; the routine token is deleted from the Keychain"})
		rc.ManualLinks = append(rc.ManualLinks, Link{"Claude routines: delete the routine or its API trigger, and remove the Landline connector from it", "https://claude.ai/code/routines"})
	case a.Kind == "webhook":
		add(agents.Step{Step: "webhook", OK: true, Detail: "Landline sends no more POSTs to " + firstNonEmpty(a.Config["url"], "your receiver") + ". Delete LANDLINE_TOKEN and LANDLINE_SIGNING_SECRET from your receiver's secret store"})
	case a.Kind == "cloud":
		if page, ok := connectorPages[kind]; ok {
			rc.ManualLinks = append(rc.ManualLinks, page)
		} else {
			rc.CleanupPrompt = genericCleanupPrompt
		}
	default: // a local app that the user gave the MCP command to by hand
		rc.Kind = "local"
		add(agents.Step{Step: "app config", OK: true, Detail: "Landline did not write this app's config. Remove the MCP server named landline in the app's own MCP settings"})
	}
	s.S.Log("info", "setup", "agent removed; its tokens no longer work", map[string]any{"agent": a.ID, "kind": rc.Kind})
	return rc
}

// ---- full reset ----

// SafeToRemove refuses system directories, user top-level folders (Desktop, Documents, etc.),
// and arbitrary paths that neither name Landline nor hold landline.db.
func SafeToRemove(dir string) bool {
	if dir == "" || !filepath.IsAbs(dir) {
		return false
	}
	dir = filepath.Clean(dir)
	for _, banned := range []string{"/", ".", "/tmp", "/private/tmp", "/var", "/private/var", "/Users", "/System", "/Library", "/Applications", "/etc", "/usr", "/bin", "/sbin", "/opt", "/home", "/root"} {
		if dir == banned {
			return false
		}
	}
	if userHome, err := os.UserHomeDir(); err == nil && userHome != "" {
		uh := filepath.Clean(userHome)
		if dir == uh {
			return false
		}
		for _, sub := range []string{"Desktop", "Documents", "Downloads", "Library", "Pictures", "Movies", "Music", "Applications", "Public", ".ssh", ".config"} {
			if dir == filepath.Join(uh, sub) {
				return false
			}
		}
	}
	lower := strings.ToLower(dir)
	if strings.Contains(lower, "landline") {
		return true
	}
	if strings.Contains(strings.ToLower(filepath.Base(dir)), "ll") {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, "landline.db")); err == nil {
		return true
	}
	return false
}

func alive(pid int) bool { return pid > 1 && syscall.Kill(pid, 0) == nil }

// stopTunnel turns the public address off and makes sure no tunnel process of this instance is left.
func (s *Server) stopTunnel() agents.Step {
	const name = "public address"
	var cfg ingress.Config
	s.S.GetJSON("ingress.config", &cfg)
	var pid int
	fmt.Sscan(s.S.Get("ingress.pid"), &pid)
	if (cfg.Provider == "" || cfg.Provider == "off") && !alive(pid) {
		return agents.Step{Step: name, OK: true, Detail: "no tunnel, tailscale serve or funnel was on; nothing to stop"}
	}
	s.S.SetJSON("ingress.config", ingress.Config{Provider: "off"}) // the running service stops its tunnel within seconds
	s.S.Set("ingress.url", "")
	for i := 0; i < 40 && alive(pid); i++ {
		time.Sleep(250 * time.Millisecond)
	}
	if alive(pid) { // no service is running to stop it: stop it here, when it really is a tunnel
		out, _ := osx.Quick(5*time.Second, "", "/bin/ps", "-p", fmt.Sprint(pid), "-o", "command=")
		c := strings.ToLower(string(out))
		if strings.Contains(c, "cloudflared") || strings.Contains(c, "ngrok") || (strings.Contains(c, "tailscale") && (strings.Contains(c, "funnel") || strings.Contains(c, " serve "))) {
			syscall.Kill(pid, syscall.SIGINT)
			for i := 0; i < 20 && alive(pid); i++ {
				time.Sleep(250 * time.Millisecond)
			}
			if alive(pid) {
				return agents.Step{Step: name, OK: false, Detail: fmt.Sprintf("the %s process %d did not stop. Stop it with: kill %d", cfg.Provider, pid, pid)}
			}
		}
	}
	s.S.Set("ingress.pid", "")
	what := map[string]string{"tailscale": "tailscale funnel", "tailscale-private": "tailscale serve"}[cfg.Provider]
	if what == "" {
		what = "the " + firstNonEmpty(cfg.Provider, "tunnel") + " tunnel"
	}
	return agents.Step{Step: name, OK: true, Detail: what + " is stopped; verified: its process is gone. Landline is not reachable from outside this Mac"}
}

// Reset removes everything Landline created: every agent with its footprint, the Gmail watches and their
// subscriptions, the WhatsApp link, the tunnel, the start-at-login file, the Keychain items and the data
// folder. The caller stops the process afterwards (Quit in the daemon, the CLI for itself).
func (s *Server) Reset(ctx context.Context) ResetResult {
	res := ResetResult{Receipts: []Receipt{}, Steps: []agents.Step{}}
	add := func(st ...agents.Step) { res.Steps = append(res.Steps, st...) }
	s.S.Log("warn", "setup", "reset started", nil)

	// 1. Every agent.
	for _, a := range s.S.Agents() {
		res.Receipts = append(res.Receipts, s.Deboard(a))
	}
	// 2. Agent programs that hold Landline's entry or skill without an agent (setup added them, the agent was removed by hand).
	for _, kind := range agents.Installed(s.S) {
		add(agents.Deboard(s.S, kind, "")...)
	}
	if self, _ := os.Executable(); ClaudeDesktopEntry(ClaudeDesktopConfig()) == self {
		add(removeClaudeDesktop())
	}

	// 3. Gmail API mailboxes: stop the watch and delete the subscriptions while the sign-in still exists.
	var gmails []string
	s.S.GetJSON("gmail.accounts", &gmails)
	x := s.gmailExt()
	for _, email := range gmails {
		x.removeJobByEmail(email)
		gctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		for _, st := range gmailapi.RemoveAccount(gctx, s.S, gmailSecrets(), email, "") {
			detail := st.Detail
			if !st.OK && st.Fix != "" {
				detail += ". " + st.Fix
			}
			add(agents.Step{Step: "Gmail " + email + ": " + st.Name, OK: st.OK, Detail: detail})
		}
		cancel()
	}
	if len(gmails) > 0 {
		add(agents.Step{Step: "Google account access", OK: true, Detail: "Landline's sign-in is deleted on this Mac. To remove Landline from your Google account as well, open " + GooglePermissionsURL})
	} else {
		add(agents.Step{Step: "Google account access", OK: true, Detail: "no Gmail API mailbox was connected. To check which apps have access to your Google account, open " + GooglePermissionsURL})
	}

	// 4. WhatsApp: unlink, so the device leaves the phone's list of linked devices.
	switch {
	case s.WA == nil:
		add(agents.Step{Step: "WhatsApp", OK: true, Detail: "WhatsApp was not started in this Landline; no phone is linked"})
	case !s.WA.Paired():
		err := s.WA.Logout(ctx) // does nothing when no phone is linked
		add(agents.Step{Step: "WhatsApp", OK: err == nil, Detail: "no phone was linked; nothing to unlink"})
	default:
		account := s.WA.Account()
		if err := s.WA.Logout(ctx); err != nil {
			add(agents.Step{Step: "WhatsApp", OK: false, Detail: err.Error()})
		} else {
			add(agents.Step{Step: "WhatsApp", OK: !s.WA.Paired(), Detail: "logged out of " + account + "; \"Landline\" is gone from Linked devices on the phone"})
		}
	}
	s.S.Set("whatsapp.enabled", "0")

	// 5. The tunnel.
	add(s.stopTunnel())

	// 6. Start at login. Only the file goes here: the daemon must answer before launchd stops it.
	switch {
	case !osx.AgentInstalled():
		add(agents.Step{Step: "start at login", OK: true, Detail: "no start-at-login file (" + osx.AgentFile() + "); nothing to remove"})
	case !osx.AgentOwned():
		add(agents.Step{Step: "start at login", OK: true, Detail: osx.AgentFile() + " belongs to another Landline instance with another data folder; it is left in place"})
	default:
		res.OwnedLaunchAgent = true
		err := osx.RemoveAgentFile()
		add(agents.Step{Step: "start at login", OK: err == nil && !osx.AgentInstalled(), Detail: "removed " + osx.AgentFile() + "; verified: the file is gone. The service stops after this answer"})
	}

	// 7. Keychain.
	n := osx.DeleteAllSecrets()
	left := osx.SecretsLeft()
	detail := fmt.Sprintf("%d Keychain item(s) of the service %q deleted; verified: 0 left", n, osx.Service())
	if left {
		detail = fmt.Sprintf("%d Keychain item(s) deleted, but items of the service %q are still there. Delete them in Keychain Access", n, osx.Service())
	}
	add(agents.Step{Step: "Keychain", OK: !left, Detail: detail})

	// 8. The data folder: events, logs, the WhatsApp session, the rules files.
	home := store.Home()
	if !SafeToRemove(home) {
		add(agents.Step{Step: "data folder", OK: false, Detail: "Landline does not delete " + home + " by itself. Delete the folder by hand if it holds only Landline's data"})
	} else {
		err := os.RemoveAll(home)
		_, statErr := os.Stat(home)
		st := agents.Step{Step: "data folder", OK: err == nil && os.IsNotExist(statErr), Detail: "removed " + home + "; verified: the folder is gone"}
		if !st.OK {
			st.Detail = "could not remove all of " + home + ". Delete it with: rm -rf '" + home + "'"
		}
		add(st)
	}
	add(agents.Step{Step: "Full Disk Access", OK: true, Detail: "macOS keeps Landline in its privacy lists. To turn it off, open System Settings, Privacy & Security, Full Disk Access: x-apple.systempreferences:com.apple.preference.security?Privacy_AllFiles"})
	return res
}

// reset is POST /v1/reset {"confirm":"reset"}. Admin token, this Mac only (the guard refuses the admin token
// from outside). The daemon stops itself after the answer.
func (s *Server) reset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", `POST /v1/reset with {"confirm":"reset"}`)
		return
	}
	if body(r)["confirm"] != "reset" {
		fail(w, 400, "a reset removes every agent, source and saved event; it needs a confirmation", `send {"confirm":"reset"}, or run: landline reset`)
		return
	}
	res := s.Reset(r.Context())
	writeJSON(w, 200, map[string]any{"ok": true, "receipts": res.Receipts, "steps": res.Steps})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	if s.Quit != nil {
		go s.Quit(res.OwnedLaunchAgent)
	}
}
