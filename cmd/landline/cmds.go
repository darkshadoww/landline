package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/delty/landline/internal/agents"
	"github.com/delty/landline/internal/api"
	"github.com/delty/landline/internal/fire"
	"github.com/delty/landline/internal/gmailapi"
	"github.com/delty/landline/internal/hookagent"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
	"github.com/delty/landline/internal/webhook"
)

func die(err error) {
	bad("%v", err)
	if lastFix != "" {
		fix("%s", lastFix)
	}
	os.Exit(1)
}

func needDaemon() {
	if err := startDaemon(); err != nil {
		bad("%v", err)
		fix("landline setup")
		os.Exit(4)
	}
}

func printJSON(v any) { b, _ := json.MarshalIndent(v, "", "  "); fmt.Println(string(b)) }

func readSecretFile(path, prompt string) string {
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			die(fmt.Errorf("cannot read %s", path))
		}
		return strings.TrimSpace(string(b))
	}
	if !interactive {
		return ""
	}
	return askSecret(prompt)
}

// ---- sources ----

func sourcesCmd(args []string) {
	if len(args) > 0 && args[0] == "recover" {
		sourcesRecover(args[1:])
		return
	}
	needDaemon()
	if len(args) >= 2 && (args[0] == "enable" || args[0] == "disable") {
		var res struct{ Detail, Note string }
		if err := call("POST", "/v1/sources", map[string]string{"type": args[1], "enabled": fmt.Sprint(args[0] == "enable")}, &res); err != nil {
			die(err)
		}
		ok("%s %sd. %s%s", args[1], args[0], res.Detail, res.Note)
		return
	}
	var res struct {
		Available []struct {
			Type, Detail string
			OK, Enabled  bool
		} `json:"available"`
	}
	if err := call("GET", "/v1/sources", nil, &res); err != nil {
		die(err)
	}
	if len(args) > 0 && args[0] == "--json" {
		printJSON(res)
		return
	}
	for _, a := range res.Available {
		state := map[bool]string{true: paint("32", "on "), false: paint("2", "off")}[a.Enabled]
		say("  %s  %-9s %s", state, a.Type, a.Detail)
	}
	say("\n  Turn on:  landline sources enable imessage|calls|contacts     WhatsApp: landline whatsapp link     Email: landline setup --email <address>     Gmail history lost: landline sources recover --email <address>")
}

// ---- WhatsApp ----

func whatsappCmd(args []string) {
	needDaemon()
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}
	type st struct {
		State, Error, Account, QR, PNG string
		Paired                         bool
	}
	get := func() st { var s st; call("GET", "/v1/whatsapp/link", nil, &s); return s }
	switch sub {
	case "link":
		if s := get(); s.Paired {
			ok("already linked: %s", s.Account)
			return
		}
		say("WhatsApp has no official way to do this. Landline links as a companion device, like WhatsApp Web.")
		say("WhatsApp can restrict accounts that use unofficial clients. Use it at your own risk.")
		if interactive && !confirm("Link WhatsApp?", false) {
			return
		}
		if err := call("POST", "/v1/whatsapp/link", nil, nil); err != nil {
			die(err)
		}
		shown := ""
		png := filepath.Join(store.Home(), "whatsapp-qr.png")
		defer os.Remove(png)
		for i := 0; i < 180; i++ {
			s := get()
			switch {
			case s.Paired || s.State == "linked":
				ok("linked: %s. New WhatsApp messages now arrive as events", s.Account)
				return
			case s.State == "failed":
				die(fmt.Errorf("linking failed: %s", s.Error))
			case s.QR != "" && s.QR != shown:
				firstQR := shown == ""
				shown = s.QR
				b, _ := base64.StdEncoding.DecodeString(s.PNG)
				os.WriteFile(png, b, 0o600)
				if firstQR {
					say("On your phone: WhatsApp → Settings → Linked devices → Link a device. Scan the code that opens now.")
				}
				exec.Command("open", png).Run()
			}
			time.Sleep(time.Second)
		}
		die(fmt.Errorf("no scan in 3 minutes. Run the command again"))
	case "unlink":
		if err := call("DELETE", "/v1/whatsapp/link", nil, nil); err != nil {
			die(err)
		}
		ok("unlinked. The session on this Mac is removed")
	default:
		s := get()
		if s.Paired {
			ok("linked: %s", s.Account)
		} else {
			say("  not linked. Link with: landline whatsapp link")
		}
	}
}

// ---- agents ----

type cloudKind struct{ label, page, where string }

var cloudKinds = map[string]cloudKind{
	"chatgpt": {"ChatGPT", "https://chatgpt.com/plugins", "Plugins → Add → Add custom MCP server → paste the address → Connect"},
	"claude":  {"Claude", "https://claude.ai/settings/connectors", "Settings → Connectors → Add custom connector → paste the address → Connect"},
	"gemini":  {"Gemini", "https://gemini.google.com/devmode", "Developer Mode → Create new → paste the address (a paid personal plan is needed)"},
	"grok":    {"Grok", "https://grok.com", "Settings → Connect Apps → Developer → Add a custom connector → paste the address"},
}

func publicURL() (string, string) {
	var ing struct{ URL, State, Detail string }
	call("GET", "/v1/ingress", nil, &ing)
	return ing.URL, ing.State
}

type agentRow struct {
	ID, Kind, Name, Send, Wake, Product, URL string
	Scopes                                   []string
	ThreadID                                 string `json:"thread_id"`
	LastSeen                                 string `json:"last_seen"`
}

func listAgents() ([]agentRow, map[string][]string) {
	var res struct {
		Agents []agentRow          `json:"agents"`
		Dup    map[string][]string `json:"duplicate_wakes"`
	}
	if err := call("GET", "/v1/agents", nil, &res); err != nil {
		die(err)
	}
	return res.Agents, res.Dup
}

func claudeDesktopConfig() string {
	if p := os.Getenv("LANDLINE_CLAUDE_DESKTOP_CONFIG"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "Claude", "claude_desktop_config.json")
}

// editClaudeDesktop adds or removes Landline's entry in the Claude desktop config atomically. Other keys are kept as they are.
func editClaudeDesktop(command string, args []string) error {
	return api.EditClaudeDesktop(claudeDesktopConfig(), command, args)
}

func agentsCmd(args []string) {
	needDaemon()
	sub := "list"
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "list", "--json":
		rows, dup := listAgents()
		if sub == "--json" {
			printJSON(rows)
			return
		}
		if len(rows) == 0 {
			say("  no agent connected. Add one: landline agents add")
		}
		for _, a := range rows {
			seen := "never called"
			if a.LastSeen != "" {
				seen = "last call " + ts(a.LastSeen)
			}
			ok("%-14s %-22s wake: %s", a.ID, a.Name, a.Wake)
			say("        send: %s · %s · scopes: %s", a.Send, seen, strings.Join(a.Scopes, " "))
		}
		for b, ids := range dup {
			warn("%s messages wake %s. Each will act on the same message; turn %s off for one of them: landline agents permissions <id>", b, strings.Join(ids, " and "), b)
		}
	case "add":
		agentsAdd(args)
	case "install", "uninstall": // add Landline to (or take it out of) an agent program's own config and skills
		if len(args) == 0 {
			die(fmt.Errorf("usage: landline agents %s codex|claude-code|gemini-cli|antigravity|grok-build", sub))
		}
		kind := strings.TrimSuffix(args[0], "-cli")
		if sub == "uninstall" {
			uninstallFrom(kind)
			return
		}
		if !installInto(kind, args[0]) {
			os.Exit(1)
		}
	case "remove":
		if len(args) == 0 {
			die(fmt.Errorf("usage: landline agents remove <id>"))
		}
		id, asJSON := args[0], false
		for _, v := range args {
			if v == "--json" {
				asJSON = true
			} else {
				id = v
			}
		}
		// The service does the whole removal and checks it (it may run the agent's own CLI, so allow it time).
		var res struct {
			Receipt api.Receipt `json:"receipt"`
		}
		if err := callT(5*time.Minute, "DELETE", "/v1/agents/"+id, nil, &res); err != nil {
			die(err)
		}
		// This command may have been given another Claude desktop config than the service: check that file as well.
		if self, _ := os.Executable(); id == "claude-desktop" && api.ClaudeDesktopEntry(claudeDesktopConfig()) == self {
			_, err := agents.RemoveMCPEntry(claudeDesktopConfig())
			res.Receipt.AutomatedSteps = append(res.Receipt.AutomatedSteps, agents.Step{Step: "Claude desktop MCP entry", OK: err == nil && !agents.HasMCPEntry(claudeDesktopConfig()),
				Detail: "removed the key mcpServers.landline from " + claudeDesktopConfig() + "; verified: 0 Landline entries"})
		}
		if asJSON {
			printJSON(map[string]any{"ok": true, "receipt": res.Receipt})
			return
		}
		printReceipt(res.Receipt)
	case "send":
		if len(args) < 2 {
			die(fmt.Errorf("usage: landline agents send <id> off|confirm|allow [--limit N]"))
		}
		in := map[string]string{"send": args[1]}
		if len(args) == 4 && args[2] == "--limit" {
			in["send_limit"] = args[3]
		}
		if args[1] == "allow" && interactive && !confirm(args[0]+" will send texts and email as you with no prompt. Continue?", false) {
			return
		}
		if err := call("POST", "/v1/agents/"+args[0], in, nil); err != nil {
			die(err)
		}
		ok("%s send policy: %s", args[0], map[string]string{"off": "off", "confirm": "confirm (you approve each send on this Mac)", "allow": "allow (no prompt; rate limit and ledger still apply)"}[args[1]])
	case "scopes":
		if len(args) < 2 {
			die(fmt.Errorf("usage: landline agents scopes <id> +calls:read -email:read"))
		}
		var res struct{ Agent agentRow }
		if err := call("POST", "/v1/agents/"+args[0], map[string]string{"scopes": strings.Join(args[1:], " ")}, &res); err != nil {
			die(err)
		}
		ok("%s scopes: %s", args[0], strings.Join(res.Agent.Scopes, " "))
	case "rotate":
		if len(args) == 0 {
			die(fmt.Errorf("usage: landline agents rotate <id>"))
		}
		var res struct{ Token string }
		if err := call("POST", "/v1/agents/"+args[0], map[string]string{"rotate": "true"}, &res); err != nil {
			die(err)
		}
		ok("%s: new token in the Keychain; the old one no longer works", args[0])
		if res.Token != "" {
			fmt.Println(res.Token)
		}
	case "permissions":
		agentsPermissions(args)
	default:
		die(fmt.Errorf("unknown subcommand %q. Use: list, add, remove, install, uninstall, permissions, send, scopes, rotate", sub))
	}
}

// printReceipt shows what the removal of one agent did, then what is left for the user: links to open and a
// message to paste. The message goes to stdout, so it can be piped or copied alone.
func printReceipt(rc api.Receipt) {
	head("%s (%s) is removed. Its tokens no longer work", rc.Agent, rc.Kind)
	for _, st := range rc.AutomatedSteps {
		if st.OK {
			ok("%s: %s", st.Step, st.Detail)
		} else {
			bad("%s: %s", st.Step, st.Detail)
		}
	}
	if len(rc.ManualLinks) > 0 {
		say("\n  One step is left for you. Delete the connector on this page:")
		for _, l := range rc.ManualLinks {
			say("    %s", l.Label)
			say("    %s", l.URL)
		}
	}
	if rc.CleanupPrompt != "" {
		say("\n  One step is left for you. Paste this message into %s, so that it removes its own side:\n", rc.Agent)
		fmt.Println(rc.CleanupPrompt)
		say("")
	}
}

// agentPerms is the answer of /v1/agents/<id>/permissions: toggles, never scope names.
type agentPerms struct {
	Sources   map[string]map[string]bool `json:"sources"`
	Sensitive struct {
		Confirm bool `json:"confirm_before_send"`
	} `json:"sensitive"`
}

const permissionsUsage = "usage: landline agents permissions <id> [email.read=on messages.send=on confirm=on]"

// agentsPermissions prints the permission toggles of one agent, or changes the ones named as key=value.
// Keys: <source>.<toggle> (messages, whatsapp, email, contacts, calls), confirm.
func agentsPermissions(args []string) {
	if len(args) == 0 {
		die(fmt.Errorf("%s", permissionsUsage))
	}
	id, path := args[0], "/v1/agents/"+args[0]+"/permissions"
	var res agentPerms
	if len(args) == 1 {
		if err := call("GET", path, nil, &res); err != nil {
			die(err)
		}
		printPermissions(id, res)
		return
	}
	sources, sensitive := map[string]map[string]bool{}, map[string]any{}
	in := map[string]any{"sources": sources, "sensitive": sensitive}
	for _, kv := range args[1:] {
		k, v, found := strings.Cut(kv, "=")
		on, isBool := map[string]bool{"on": true, "true": true, "yes": true, "off": false, "false": false, "no": false}[strings.ToLower(v)]
		src, toggle, dotted := strings.Cut(k, ".")
		switch {
		case !found:
			die(fmt.Errorf("%q is not key=value. %s", kv, permissionsUsage))
		case !isBool:
			die(fmt.Errorf("%s must be on or off", k))
		case k == "confirm":
			sensitive["confirm_before_send"] = on
			if !on {
				if interactive && !confirm(id+" will send as you with no prompt on this Mac. Continue?", false) {
					return
				}
				in["i_understand"] = true
			}
		case dotted:
			if sources[src] == nil {
				sources[src] = map[string]bool{}
			}
			sources[src][toggle] = on
		default:
			die(fmt.Errorf("unknown key %q. Keys: messages.read, messages.send, whatsapp.read, whatsapp.send, email.notify, email.read, email.send, contacts.read, contacts.write, calls.read, confirm", k))
		}
	}
	if err := call("POST", path, in, &res); err != nil {
		die(err)
	}
	ok("%s permissions changed", id)
	printPermissions(id, res)
}

func printPermissions(id string, p agentPerms) {
	mark := func(src, toggle string) string {
		v, has := p.Sources[src][toggle]
		switch {
		case !has:
			return "-"
		case v:
			return "on"
		}
		return "off"
	}
	say("  %s", id)
	say("  %-10s %-7s %-7s %-7s %s", "source", "notify", "read", "send", "write")
	for _, src := range []string{"messages", "whatsapp", "email", "contacts", "calls"} {
		say("  %-10s %-7s %-7s %-7s %s", src, mark(src, "notify"), mark(src, "read"), mark(src, "send"), mark(src, "write"))
	}
	onOff := map[bool]string{true: "on", false: "off"}
	say("  confirm on this Mac before a send: %s", onOff[p.Sensitive.Confirm])
}

func agentsAdd(args []string) {
	if len(args) == 0 {
		say("landline agents add <kind>\n")
		say("  On this Mac (set up for you, no tunnel):")
		say("    codex            Codex CLI and app: an inbox thread that Landline wakes")
		say("    claude-code      Claude Code: an inbox session that Landline wakes")
		say("    antigravity      Antigravity: an inbox conversation that Landline wakes")
		say("    gemini-cli       Gemini CLI: its own MCP entry and the skill")
		say("    claude-desktop   Claude desktop app: a local MCP server in its config")
		say("    grok-build       Grok Build CLI: its own MCP entry and the skill")
		say("    openclaw | hermes --url http://127.0.0.1:<port>/hooks/agent [--token-file f]   Landline wakes the agent's hook")
		say("    local            any app that takes an MCP command (Gemini desktop, Grok desktop)")
		say("  In the cloud (one paste; needs a public address: landline ingress):")
		say("    chatgpt | claude | gemini | grok")
		say("    muse             a setup message to paste into Muse")
		say("    dots             OpenAI Dots: one message to paste; the Dot gets a signed push for each batch")
		say("    grokbot --webhook-url <url> --secret-file <file>   xAI Grok Bot: Landline posts to its Webhook Trigger")
		say("    claude-routine --url <the routine's /fire address> --token-file <file>   Landline wakes a Claude.ai routine")
		say("  Your own code:")
		say("    webhook --url https://...   a signed POST for each batch")
		return
	}
	kind, rest := args[0], args[1:]
	fs := flag.NewFlagSet("agents add", flag.ExitOnError)
	url := fs.String("url", "", "webhook URL")
	name := fs.String("name", "", "display name")
	id := fs.String("id", "", "agent id (default: the kind)")
	bodyTpl := fs.String("body", "", `webhook: custom JSON body; "{{notice}}" is replaced with the wake notice`)
	headerFile := fs.String("headers-file", "", `webhook: file with extra headers as JSON, e.g. {"Authorization":"Bearer ..."}; stored in the Keychain`)
	noOpen := fs.Bool("no-open", false, "do not open the agent's settings page")
	noInstall := fs.Bool("no-install", false, "do not add Landline to the agent's own config and skills (wake only)")
	wait := fs.Duration("wait", 5*time.Minute, "how long to wait for the agent to connect (0 = do not wait)")
	tokenFile := fs.String("token-file", "", "claude-routine, openclaw, hermes: file that holds the bearer token; stored in the Keychain")
	force := fs.Bool("force", false, "muse: continue with a quick-tunnel address")
	webhookURL := fs.String("webhook-url", "", "grokbot: the URL of the bot's Webhook Trigger")
	secretFile := fs.String("secret-file", "", "grokbot: file that holds the whsec_ signing secret of the Webhook Trigger; stored in the Keychain")
	fs.Parse(rest)
	switch kind {
	case "codex", "claude-code", "antigravity":
		say("  Creating the inbox thread and checking that it can reach Landline (about 20 seconds)...")
		var res struct{ Agent agentRow }
		if err := callT(4*time.Minute, "POST", "/v1/agents", map[string]string{"kind": kind}, &res); err != nil {
			die(err)
		}
		ok("%s connected. Inbox thread: %s", res.Agent.Name, res.Agent.ThreadID)
		if !*noInstall { // also make Landline's tools available in the user's own sessions of this agent
			installInto(kind, kind)
		}
		say("  Sending a test event...")
		if state, note, err := selfTest(4*time.Minute, kind); err != nil {
			warn("%v", err)
		} else {
			ok("wake → read → acknowledged (%s %s)", state, note)
		}
	case "gemini-cli":
		if err := call("POST", "/v1/agents", map[string]string{"kind": "local", "id": "gemini-cli", "name": "Gemini CLI", "product": "gemini-cli"}, nil); err != nil {
			die(err)
		}
		ok("agent gemini-cli created. Its token is in the Keychain")
		if !installInto("gemini", "gemini-cli") {
			os.Exit(1)
		}
		say("  Gemini CLI has no wake. In a Gemini session, ask it to check Landline, or schedule the check from the skill.")
	case "grok-build":
		label := agents.Kinds[kind].Label
		if err := call("POST", "/v1/agents", map[string]string{"kind": "local", "id": kind, "name": label, "product": kind}, nil); err != nil {
			die(err)
		}
		ok("agent %s created. Its token is in the Keychain", kind)
		if !installInto(kind, kind) {
			fix("landline agents remove %s     (when you do not want the agent without its MCP entry)", kind)
			os.Exit(1)
		}
		say("  %s has no wake. In a session, ask it to check Landline, or schedule the check from the skill.", label)
	case "claude-routine":
		aid := firstNonEmpty(*id, kind)
		usage := "landline agents add claude-routine --url <the routine's /fire address> --token-file <file>"
		if _, err := webhook.CheckURL(*url); err != nil {
			bad("claude-routine needs the routine's fire address: %v", err)
			fix("%s", usage)
			os.Exit(2)
		}
		token := readSecretFile(*tokenFile, "Routine token (hidden)")
		if token == "" {
			bad("claude-routine needs the routine's token, from a file or typed at the prompt. It is never a flag value")
			fix("%s", usage)
			os.Exit(2)
		}
		addWakeAgent(aid, firstNonEmpty(*name, "Claude routine"), fire.Kind, "fire:"+aid, token, map[string]string{"fire_url": strings.TrimSpace(*url), "product": kind})
		ok("agent %s: Landline fires the routine for each batch, at most %d times in an hour", aid, fire.Limit)
		say("  The routine reads each batch with Landline's tools. Connect it to Landline's public address (landline ingress), or give it this agent's token: landline agents rotate %s", aid)
	case "openclaw", "hermes":
		aid := firstNonEmpty(*id, kind)
		usage := "landline agents add " + kind + " --url http://127.0.0.1:<port>/hooks/agent [--token-file <file>]"
		if _, err := webhook.CheckURL(*url); err != nil {
			bad("%s needs the address of the agent's /hooks/agent endpoint: %v", kind, err)
			fix("%s", usage)
			os.Exit(2)
		}
		token := ""
		if *tokenFile != "" {
			token = readSecretFile(*tokenFile, "")
		}
		label := map[string]string{"openclaw": "OpenClaw", "hermes": "Hermes"}[kind]
		addWakeAgent(aid, firstNonEmpty(*name, label), hookagent.Kind, "hookagent:"+aid, token, map[string]string{"url": strings.TrimSpace(*url), "product": kind})
		ok("agent %s: Landline wakes %s with a POST to its hook for each batch", aid, label)
		if token == "" {
			say("  No hook token is set. If %s needs one: %s", label, usage)
		}
		say("  %s reads each batch with Landline's tools. Give it this command as a local MCP server: landline mcp --agent %s", label, aid)
	case "claude-desktop":
		var res struct{ Command string }
		if err := call("POST", "/v1/agents", map[string]string{"kind": "local", "id": "claude-desktop", "name": "Claude desktop"}, &res); err != nil {
			die(err)
		}
		self, _ := os.Executable()
		if err := editClaudeDesktop(self, []string{"mcp", "--agent", "claude-desktop"}); err != nil {
			die(err)
		}
		ok("added to %s (the earlier file is saved next to it)", claudeDesktopConfig())
		ok("restart the Claude app; Landline's tools then appear in its chat. Verify with: landline agents")
	case "local":
		aid := firstNonEmpty(*id, firstNonEmpty(strings.ToLower(strings.ReplaceAll(*name, " ", "-")), "local"))
		var res struct{ Command string }
		if err := call("POST", "/v1/agents", map[string]string{"kind": "local", "id": aid, "name": firstNonEmpty(*name, aid)}, &res); err != nil {
			die(err)
		}
		ok("agent %s created. Its token is in the Keychain", aid)
		say("  In the app's MCP settings choose a local or command server and enter:")
		fmt.Println(res.Command)
		copyIfInteractive(res.Command)
		if interactive {
			say("  (copied to the clipboard)")
		}
	case "webhook":
		in := map[string]string{"kind": "webhook", "url": *url, "id": firstNonEmpty(*id, "webhook"), "name": firstNonEmpty(*name, "Webhook"), "body": *bodyTpl}
		if *headerFile != "" {
			in["headers"] = readSecretFile(*headerFile, "")
		}
		var res struct {
			Token, SigningSecret string
			Signing              string `json:"signing_secret"`
		}
		if err := call("POST", "/v1/agents", in, &res); err != nil {
			die(err)
		}
		ok("webhook agent %s: a signed POST goes to %s for each batch", in["id"], *url)
		if res.Token != "" {
			say("  Shown once. Store both in your receiver's secret store:")
			fmt.Printf("LANDLINE_TOKEN=%s\nLANDLINE_SIGNING_SECRET=%s\n", res.Token, res.Signing)
			say("  Verify each POST: header Landline-Signature is t=<unix>,v1=<hex HMAC-SHA256 of \"<t>.<body>\">. Fetch GET /skill.md (with your Bearer token for live rules) and call POST /v1/tools/rules_read, /v1/tools/batch_read, and /v1/tools/batch_ack.")
		}
	case "grokbot":
		aid := firstNonEmpty(*id, kind)
		usage := "landline agents add grokbot --webhook-url <the URL of the Webhook Trigger> --secret-file <file with its whsec_ signing secret>"
		target := strings.TrimSpace(firstNonEmpty(*webhookURL, *url))
		if _, err := webhook.CheckURL(target); err != nil {
			bad("grokbot needs the URL of the bot's Webhook Trigger: %v", err)
			fix("%s", usage)
			os.Exit(2)
		}
		secret := readSecretFile(*secretFile, "Signing secret of the Webhook Trigger (hidden)")
		if !strings.HasPrefix(secret, "whsec_") {
			bad("grokbot needs the signing secret of the Webhook Trigger, from a file or typed at the prompt. It starts with whsec_ and is never a flag value")
			fix("%s", usage)
			os.Exit(2)
		}
		var res struct{ Token, Prompt, Note string }
		if err := call("POST", "/v1/agents", map[string]string{"kind": "grokbot", "id": aid, "name": firstNonEmpty(*name, "Grok Bot"), "url": target, "secret": secret}, &res); err != nil {
			die(err)
		}
		ok("agent %s: Landline sends a signed webhook to Grok Bot for each batch. The signing secret is in the Keychain", aid)
		if res.Token != "" {
			say("  Shown once. Add it in Grok Bot's settings as the secret LANDLINE_TOKEN:")
			fmt.Println(res.Token)
		}
		if res.Prompt == "" {
			warn("%s", res.Note)
			return
		}
		say("  Paste this message into Grok Bot:\n")
		fmt.Println(res.Prompt)
		copyIfInteractive(res.Prompt)
	case "chatgpt", "claude", "gemini", "grok", "muse", "dots":
		base, state := publicURL()
		if base == "" || state != "ok" {
			bad("cloud agents need a public address, and Landline is local-only now (ingress: %s)", firstNonEmpty(state, "off"))
			fix("landline ingress     (shows what works on this Mac; `landline ingress cloudflare-quick` is the fastest trial)")
			os.Exit(3)
		}
		before, _ := listAgents()
		known := map[string]bool{}
		for _, a := range before {
			known[a.ID] = true
		}
		if kind == "muse" && strings.Contains(strings.ToLower(base), "trycloudflare.com") && !*force {
			bad("Muse refuses quick-tunnel addresses, and Landline's public address is one (%s)", base)
			fix("Muse refuses quick-tunnel addresses; use: landline ingress tailscale     (or run this command again with --force)")
			os.Exit(3)
		}
		if kind == "muse" {
			var mp struct {
				Prompt      string `json:"prompt"`
				DefaultFrom string `json:"default_from"`
				DefaultTo   string `json:"default_to"`
			}
			call("GET", "/v1/muse-prompt", nil, &mp)
			msg := mp.Prompt
			if msg == "" {
				var ing struct{ Config struct{ Provider string } }
				call("GET", "/v1/ingress", nil, &ing)
				msg = api.MusePrompt(base, ing.Config.Provider == "tailscale-private", mp.DefaultFrom, mp.DefaultTo)
			}
			fmt.Println(msg)
			copyIfInteractive(msg)
			say("\n  1. Allowlist %s in Muse, connect Muse in the Landline dashboard (or copy its API token), then paste the prompt above into Muse.", firstNonEmpty(mp.DefaultFrom, "your Gmail account"))
		} else if kind == "dots" {
			var ing struct{ Config struct{ Provider string } }
			call("GET", "/v1/ingress", nil, &ing)
			if ing.Config.Provider == "tailscale-private" {
				bad("a Dot cannot reach an address inside your Tailscale network (%s)", base)
				fix("landline ingress tailscale     (a public address)")
				os.Exit(3)
			}
			var dp struct {
				Prompt       string   `json:"prompt"`
				FromAccounts []string `json:"from_accounts"`
			}
			call("GET", "/v1/dots-prompt", nil, &dp)
			msg := dp.Prompt
			if msg == "" || len(dp.FromAccounts) == 0 {
				msg = api.DotsPrompt(base)
			}
			fmt.Println(msg)
			copyIfInteractive(msg)
			if len(dp.FromAccounts) > 0 {
				say("\n  Paste the message above into your Dot. Approve the Landline prompt on this Mac when it appears.")
				say("  Landline inserts archived, auto-trashed Gmail wake notices so your Dot wakes automatically.")
			} else {
				say("\n  Paste the message above into your Dot. Approve the Landline prompt on this Mac when it appears.")
				say("  The Dot then subscribes to landline.batch_ready, and Landline sends it a signed push for each batch.")
			}
		} else {
			k := cloudKinds[kind]
			copyIfInteractive(base + "/mcp")
			say("  Address to paste:  %s/mcp", base)
			say("  In %s: %s", k.label, k.where)
			say("  Then approve the Landline prompt on this Mac.")
			if !*noOpen {
				exec.Command("open", k.page).Run()
			}
		}
		if *wait == 0 {
			return
		}
		say("  Waiting for %s to connect...", kind)
		deadline := time.Now().Add(*wait)
		for time.Now().Before(deadline) {
			rows, _ := listAgents()
			for _, a := range rows {
				if !known[a.ID] && (a.Product == kind || a.Kind == "cloud") {
					ok("%s connected as agent %q. Scopes: %s", a.Name, a.ID, strings.Join(a.Scopes, " "))
					for i := 0; i < 60 && a.LastSeen == ""; i++ { // connected is not the same as working: wait for a real call
						time.Sleep(time.Second)
						now, _ := listAgents()
						for _, n := range now {
							if n.ID == a.ID {
								a = n
							}
						}
					}
					if a.LastSeen != "" {
						ok("first call from %s received", a.Name)
					} else {
						warn("no call from %s yet. Ask it: \"call the Landline whoami tool\"", a.Name)
					}
					if kind == "dots" {
						say("  When the Dot has subscribed, Landline wakes it for each batch. Check with: landline logs")
						return
					}
					say("\n  %s has no wake. Give it this as a scheduled task (hourly is the shortest most apps allow):", a.Name)
					fmt.Println(api.ScheduledCheckPrompt(base))
					return
				}
			}
			time.Sleep(2 * time.Second)
		}
		warn("nothing connected in %s. The address stays valid; finish the step and check with: landline agents", *wait)
	default:
		die(fmt.Errorf("unknown agent kind %q. Run `landline agents add` for the list", kind))
	}
}

// ---- ingress ----

func ingressCmd(args []string) {
	needDaemon()
	type resT struct {
		Config             struct{ Provider, Hostname string }
		URL, State, Detail string
		Available          map[string]string
	}
	var res resT
	if len(args) == 0 || args[0] == "status" || args[0] == "--json" {
		if err := call("GET", "/v1/ingress", nil, &res); err != nil {
			die(err)
		}
		if len(args) > 0 && args[0] == "--json" {
			printJSON(res)
			return
		}
		switch res.State {
		case "ok":
			ok("%s: %s", res.Config.Provider, res.URL)
		case "off", "":
			say("  local only. Cloud agents (ChatGPT, Claude, Gemini, Grok, Muse) need a public address.")
		default:
			bad("%s: %s", res.Config.Provider, res.Detail)
		}
		say("\n  Providers on this Mac:")
		keys := []string{}
		for k := range res.Available {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			say("    %-17s %s", k, res.Available[k])
		}
		say("\n  landline ingress tailscale                      stable name, free")
		say("  landline ingress tailscale --private            the same name, reachable only from devices in your tailnet (for Muse)")
		say("  landline ingress cloudflare --hostname H --token-file F   your own domain, free")
		say("  landline ingress ngrok --hostname H             your reserved ngrok domain")
		say("  landline ingress cloudflare-quick               a trial address that changes at each start (Muse refuses it)")
		say("  landline ingress manual --hostname H            a tunnel you run yourself")
		say("  landline ingress off")
		return
	}
	fs := flag.NewFlagSet("ingress", flag.ExitOnError)
	hostname := fs.String("hostname", "", "public host name")
	tokenFile := fs.String("token-file", "", "file with the tunnel token (Cloudflare)")
	private := fs.Bool("private", false, "tailscale: serve inside your tailnet only, nothing on the public internet")
	fs.Parse(args[1:])
	if *private {
		if args[0] != "tailscale" {
			die(fmt.Errorf("--private works with tailscale only"))
		}
		args[0] = "tailscale-private"
	}
	in := map[string]string{"provider": args[0], "hostname": *hostname}
	if args[0] == "cloudflare" {
		if t := readSecretFile(*tokenFile, "Cloudflare tunnel token:"); t != "" {
			in["token"] = t
		}
	}
	if err := call("POST", "/v1/ingress", in, &res); err != nil {
		die(err)
	}
	if args[0] == "off" {
		ok("local only. The tunnel is stopped")
		return
	}
	say("  Starting %s and checking that the address reaches Landline...", args[0])
	for i := 0; i < 90; i++ {
		time.Sleep(time.Second)
		call("GET", "/v1/ingress", nil, &res)
		if res.State == "ok" {
			if args[0] == "tailscale-private" {
				ok("address verified inside your tailnet: %s   (nothing is on the public internet)", res.URL)
			} else {
				ok("public address verified: %s", res.URL)
			}
			say("  Only the agent paths are reachable from outside (/mcp, /v1/tools, /oauth). The dashboard and admin API are not.")
			say("  Next: landline agents add chatgpt")
			return
		}
		if res.State == "error" && i > 20 {
			break
		}
	}
	bad("%s", firstNonEmpty(res.Detail, "the tunnel did not come up"))
	fix("landline ingress     (lists what each provider needs)")
	os.Exit(1)
}

// ---- pause, sends, gate, skill, telemetry ----

func pauseCmd(paused bool) {
	needDaemon()
	if err := call("POST", "/v1/pause", map[string]string{"paused": fmt.Sprint(paused)}, nil); err != nil {
		die(err)
	}
	if paused {
		warn("paused. Requests from outside are refused and no send goes out. Events are still saved. Undo: landline resume")
	} else {
		ok("resumed")
	}
}

func sendsCmd() {
	needDaemon()
	var res struct{ Sends []store.Send }
	if err := call("GET", "/v1/sends", nil, &res); err != nil {
		die(err)
	}
	if len(res.Sends) == 0 {
		say("  no agent has sent anything")
	}
	for _, x := range res.Sends {
		say("  %s  %-9s %-9s %-10s → %s  %q %s", ts(x.CreatedAt), x.State, x.AgentID, x.Channel, x.Recipient, oneLine(x.Preview, 50), x.Detail)
	}
}

func gateCmd(args []string) {
	needDaemon()
	var res struct {
		Config struct {
			Enabled                  bool
			Provider, Model, Command string
			DailyUSD                 float64 `json:"daily_usd"`
			MonthlyUSD               float64 `json:"monthly_usd"`
		}
		Spend struct {
			Day      string
			DayUSD   float64 `json:"day_usd"`
			Month    string
			MonthUSD float64 `json:"month_usd"`
		}
		Prompt, Test string
	}
	capText := func(v float64) string {
		if v <= 0 {
			return "no cap"
		}
		return fmt.Sprintf("cap $%.2f", v)
	}
	spendLine := func() {
		say("  estimated spend today (%s): $%.4f (%s)   this month (%s): $%.4f (%s)", res.Spend.Day, res.Spend.DayUSD, capText(res.Config.DailyUSD),
			res.Spend.Month, res.Spend.MonthUSD, capText(res.Config.MonthlyUSD))
	}
	if len(args) == 0 || args[0] == "status" {
		if err := call("GET", "/v1/gate", nil, &res); err != nil {
			die(err)
		}
		if res.Config.Enabled {
			ok("decision model on: %s %s%s", res.Config.Provider, res.Config.Model, res.Config.Command)
		} else {
			say("  decision model off. Every wake batch goes to the agent.")
		}
		spendLine()
		say("  A cheap model reads each batch first and can skip the wake. It never drops an event, and an error always wakes.")
		say("  landline gate on --provider jev|gemini|cloudflare [--key-file F | --key-env NAME] [--account ID] [--daily-usd N]   (decision models)")
		say("  landline gate on --provider anthropic|openai [--model M] [--key-file F] [--base-url U] [--daily-usd N] [--monthly-usd N]")
		say("  landline gate on --provider command --command './my-decision-model'   (JSON on stdin; print SEND or SKIP)")
		say("  landline gate cap --daily-usd N --monthly-usd N   (0 = no cap; at a cap the model is not called and every batch wakes)")
		say("  landline gate audit [--limit N] [--json]          (decisions: metadata and an input hash, never message text)")
		say("  landline gate off          Prompt (edit it): %s", res.Prompt)
		return
	}
	if args[0] == "off" {
		if err := call("POST", "/v1/gate", map[string]string{"enabled": "false"}, nil); err != nil {
			die(err)
		}
		ok("decision model off. This applies to the next batch; no restart is necessary")
		return
	}
	if args[0] == "audit" {
		fs := flag.NewFlagSet("gate audit", flag.ExitOnError)
		limit := fs.Int("limit", 20, "number of entries, newest first")
		asJSON := fs.Bool("json", false, "print one JSON object per line")
		fs.Parse(args[1:])
		var out struct {
			Entries []struct {
				At, Agent, Decision, Reason string
				Events                      int
				Meta                        []struct{ Source, Bucket, Kind string }
				InputSHA256                 string  `json:"input_sha256"`
				LatencyMS                   int64   `json:"latency_ms"`
				CostUSD                     float64 `json:"cost_usd"`
			}
			Path string
		}
		var raw struct{ Entries []json.RawMessage }
		if *asJSON {
			if err := call("GET", fmt.Sprintf("/v1/gate/audit?limit=%d", *limit), nil, &raw); err != nil {
				die(err)
			}
			for _, e := range raw.Entries {
				fmt.Println(string(e))
			}
			return
		}
		if err := call("GET", fmt.Sprintf("/v1/gate/audit?limit=%d", *limit), nil, &out); err != nil {
			die(err)
		}
		if len(out.Entries) == 0 {
			say("  no decision model decision yet")
		}
		for _, e := range out.Entries {
			kinds := []string{}
			for _, m := range e.Meta {
				kinds = append(kinds, m.Source+"/"+m.Bucket)
			}
			say("  %s  %-6s %-10s %d event(s) [%s]  %d ms  $%.5f  input %s  %s", ts(e.At), e.Decision, e.Agent, e.Events, oneLine(strings.Join(kinds, ","), 40),
				e.LatencyMS, e.CostUSD, e.InputSHA256[:min(12, len(e.InputSHA256))], e.Reason)
		}
		say("  File: %s", out.Path)
		return
	}
	if args[0] == "cap" {
		fs := flag.NewFlagSet("gate cap", flag.ExitOnError)
		daily := fs.String("daily-usd", "", "daily cap in US dollars (0 = no cap)")
		monthly := fs.String("monthly-usd", "", "monthly cap in US dollars (0 = no cap)")
		fs.Parse(args[1:])
		if err := call("POST", "/v1/gate", map[string]string{"caps_only": "true", "daily_usd": *daily, "monthly_usd": *monthly}, &res); err != nil {
			die(err)
		}
		ok("decision model spend caps saved")
		spendLine()
		return
	}
	fs := flag.NewFlagSet("gate on", flag.ExitOnError)
	provider := fs.String("provider", "", "a decision model (jev, gemini, cloudflare), or anthropic, openai or command")
	account := fs.String("account", "", "cloudflare: your account id")
	model := fs.String("model", "", "model name")
	keyFile := fs.String("key-file", "", "file with the API key")
	keyEnv := fs.String("key-env", "", "environment variable that holds the API key")
	baseURL := fs.String("base-url", "", "API base URL, for a local or compatible server")
	command := fs.String("command", "", "decision model command")
	daily := fs.String("daily-usd", "", "daily spend cap in US dollars (0 = no cap)")
	monthly := fs.String("monthly-usd", "", "monthly spend cap in US dollars (0 = no cap)")
	fs.Parse(args[1:])
	in := map[string]string{"provider": *provider, "model": *model, "base_url": *baseURL, "command": *command, "daily_usd": *daily, "monthly_usd": *monthly, "account": *account}
	if *provider != "command" {
		if *keyEnv != "" {
			in["key"] = os.Getenv(*keyEnv)
		} else if k := readSecretFile(*keyFile, "API key for the decision model:"); k != "" {
			in["key"] = k
		}
	}
	if err := callT(40*time.Second, "POST", "/v1/gate", in, &res); err != nil {
		die(err)
	}
	ok("decision model on and tested with a real call (test message \"ok thanks!\" → %s)", firstNonEmpty(res.Test, "answered"))
	spendLine()
	say("  Prompt (edit it): %s", res.Prompt)
}

func skillCmd(args []string) {
	needDaemon()
	req, _ := http.NewRequest("GET", "http://"+addr()+"/skill.md", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		die(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if base, state := publicURL(); base != "" && state == "ok" {
		b = bytes.ReplaceAll(b, []byte("http://"+addr()), []byte(base))
	}
	if len(args) == 2 && args[0] == "--install" {
		home, _ := os.UserHomeDir()
		dir := map[string]string{"codex": filepath.Join(home, ".agents", "skills"), "claude": filepath.Join(home, ".claude", "skills"), "gemini": filepath.Join(home, ".gemini", "config", "skills")}[args[1]]
		if dir == "" {
			die(fmt.Errorf("use --install codex, claude or gemini"))
		}
		dir = filepath.Join(dir, "landline-inbox")
		os.MkdirAll(dir, 0o755)
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), b, 0o644); err != nil {
			die(err)
		}
		ok("skill written to %s. Remove it by deleting that folder", dir)
		return
	}
	os.Stdout.Write(b)
}

func telemetryCmd(args []string) {
	s, err := store.Open()
	if err != nil {
		die(err)
	}
	defer s.DB.Close()
	if len(args) > 0 && (args[0] == "on" || args[0] == "off") {
		s.Set("telemetry", args[0])
	}
	types := map[string]bool{}
	for _, a := range s.Agents() {
		types[firstNonEmpty(a.Config["product"], a.Kind)] = true
	}
	srcs := []string{}
	for _, t := range []string{"imessage", "calls", "contacts", "whatsapp"} {
		if s.Get(t+".enabled") == "1" {
			srcs = append(srcs, t)
		}
	}
	kinds := []string{}
	for k := range types {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	c := s.Counts()
	say("Telemetry is %s. It is off unless you turn it on.", firstNonEmpty(s.Get("telemetry"), "off"))
	say("This is everything a report would hold. No content, no names, no numbers, no identifier:")
	printJSON(map[string]any{"version": api.Version, "sources": srcs, "agent_kinds": kinds, "events": c["events"], "batches_acked": c["batches_acked"], "batches_failed": c["batches_failed"]})
	say("No report endpoint exists yet, so nothing is sent in this version.")
}

// ---- MCP over stdio (for apps that start a local command) ----

// inLandlineInboxDir reports whether this stdio bridge was spawned inside Landline's own inbox workdir
// (store.Home() or one of its subdirectories such as claude-code or antigravity). Normal user threads in
// other directories do not match, keeping cross-thread routing tools scoped to the Landline inbox thread only.
func inLandlineInboxDir() bool {
	wd, err := os.Getwd()
	if err != nil || wd == "" {
		return false
	}
	home := store.Home()
	if home == "" {
		return false
	}
	if r, err := filepath.EvalSymlinks(wd); err == nil {
		wd = r
	}
	if r, err := filepath.EvalSymlinks(home); err == nil {
		home = r
	}
	wd, home = filepath.Clean(wd), filepath.Clean(home)
	return wd == home || strings.HasPrefix(wd, home+string(filepath.Separator))
}

// mcpStdio bridges stdio JSON-RPC to the daemon. The app never sees the token: it is read from the Keychain here.
func mcpStdio(args []string) {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	agent := fs.String("agent", "", "agent id")
	fs.Parse(args)
	token, err := osx.GetSecret("agent:" + *agent)
	if err != nil {
		fmt.Fprintf(os.Stderr, "landline: no token for agent %q in the Keychain. Run: landline agents add local --id %s\n", *agent, *agent)
		os.Exit(3)
	}
	startDaemon()
	inboxThread := inLandlineInboxDir()
	in := bufio.NewReaderSize(os.Stdin, 1<<20)
	out := bufio.NewWriter(os.Stdout)
	client := &http.Client{Timeout: 2 * time.Minute}
	for {
		line, err := in.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			req, _ := http.NewRequest("POST", "http://"+addr()+"/mcp", bytes.NewReader(line))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Landline-Bridge", "stdio")
			if inboxThread {
				req.Header.Set("X-Landline-Inbox", "1")
			}
			resp, rerr := client.Do(req)
			var msg struct {
				ID json.RawMessage `json:"id"`
			}
			json.Unmarshal(line, &msg)
			switch {
			case rerr != nil && len(msg.ID) > 0:
				fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"the Landline service is not running; start it with: landline setup"}}`+"\n", msg.ID)
			case rerr == nil:
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				switch {
				case resp.StatusCode == 200 && len(bytes.TrimSpace(b)) > 0:
					out.Write(bytes.TrimSpace(b))
					out.WriteByte('\n')
				case resp.StatusCode == 200 || resp.StatusCode == 202 || len(msg.ID) == 0:
					// a notification: no reply is expected
				case resp.StatusCode == 401:
					em, _ := json.Marshal(fmt.Sprintf("Landline refused this agent's token; run: landline agents rotate %s", *agent))
					fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32001,"message":%s}}`+"\n", msg.ID, em)
				default: // every request gets an answer, or the app that started this command waits forever
					var e struct{ Error string }
					json.Unmarshal(b, &e)
					em, _ := json.Marshal(fmt.Sprintf("Landline answered %d: %s", resp.StatusCode, firstNonEmpty(e.Error, "no detail")))
					fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":%s}}`+"\n", msg.ID, em)
				}
			}
			out.Flush()
		}
		if err != nil {
			return
		}
	}
}

// ---- Gmail API route ----

// removeGmail undoes a Gmail API account: the watch, its subscriptions, the saved sign-in and the local settings.
// project lets a caller clean up a mailbox whose local settings are already gone.
func removeGmail(s *store.Store, email, project string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	sec := gmailapi.Secrets{Get: osx.GetSecret, Set: osx.SetSecret, Delete: osx.DeleteSecret}
	for _, st := range gmailapi.RemoveAccount(ctx, s, sec, email, project) { // the same steps as DELETE /v1/gmail
		if st.OK {
			ok("%s: %s", st.Name, st.Detail)
		} else {
			warn("%s: %s", st.Name, st.Detail)
			fix("%s", st.Fix)
		}
	}
}

func emailCmd(args []string) {
	if len(args) >= 1 && args[0] == "remove" {
		fs := flag.NewFlagSet("email remove", flag.ExitOnError)
		email := fs.String("email", "", "the mailbox")
		project := fs.String("project", "", "Google Cloud project id, when Landline's own settings for the mailbox are gone")
		fs.Parse(args[1:])
		if *email == "" {
			die(fmt.Errorf("usage: landline email remove --email <address> [--project P]"))
		}
		s, err := store.Open()
		if err != nil {
			die(err)
		}
		removeGmail(s, *email, *project)
		s.DB.Close()
		if daemonUp() {
			reload()
		}
		return
	}
	if len(args) == 0 || args[0] != "gmail-setup" {
		say("landline email remove --email you@example.com      stop the Gmail watch, delete its subscriptions and the saved sign-in")
		say("landline email gmail-setup --email you@example.com [--project P | --create-project] [--client-json F] [--push]")
		say("  The Gmail API route, for accounts where app passwords are off. It uses your own Google Cloud project.")
		say("  --create-project   Landline creates the project (gcloud must be signed in: gcloud auth login)")
		say("  --client-json F    the \"Desktop app\" OAuth client file from the Google console (or: --client-id ID --client-secret-file F)")
		say("  --push             Google posts each change to the public address (landline ingress) instead of Landline asking for it")
		say("  For most accounts the simpler route is: landline setup --email you@example.com")
		return
	}
	fs := flag.NewFlagSet("gmail-setup", flag.ExitOnError)
	email := fs.String("email", "", "the mailbox")
	project := fs.String("project", "", "Google Cloud project id (default: the active gcloud project)")
	createProject := fs.Bool("create-project", false, "create the Google Cloud project (with --project: that id; without: landline-<random>)")
	clientJSON := fs.String("client-json", "", "the OAuth client JSON file from the Google console (Desktop app)")
	clientID := fs.String("client-id", "", "OAuth desktop client id")
	secretFile := fs.String("client-secret-file", "", "file with the OAuth client secret")
	push := fs.Bool("push", false, "push mode: Pub/Sub posts to the public address of this Landline")
	archive := fs.Bool("archive", false, "also allow Landline to archive mail by your rules (removes the Inbox label only; never deletes)")
	pushSA := fs.String("push-service-account", "", "push mode: an existing service account that signs the requests (default: landline-push@<project>)")
	fs.Parse(args[1:])
	if *email == "" {
		die(fmt.Errorf("--email is required"))
	}
	secret := ""
	if *clientJSON != "" { // read it first: a wrong file should fail before anything is created
		id, sec, err := gmailapi.ClientFile(*clientJSON)
		if err != nil {
			die(fmt.Errorf("%s: %v", *clientJSON, err))
		}
		*clientID, secret = id, sec
	}
	s, err := store.Open()
	if err != nil {
		die(err)
	}
	defer s.DB.Close()
	opts := gmailapi.ProvisionOptions{Email: *email, Project: *project, CreateProject: *createProject, PushSA: *pushSA}
	if *push {
		if opts.PushBase = s.Get("ingress.url"); opts.PushBase == "" {
			bad("push mode needs a public address, and none is on")
			fix("landline ingress tailscale   (or cloudflare, ngrok). Then run this command again. Without --push no public address is needed.")
			os.Exit(1)
		}
	}
	head("[1/4] Google Cloud CLI")
	for _, st := range gmailapi.Detect() {
		switch {
		case st.OK:
			ok("%s: %s", st.Name, st.Detail)
			if st.Name == "gcloud project" && opts.Project == "" && !*createProject {
				opts.Project = st.Detail
			}
		case st.Name == "gcloud project": // not needed when --project or --create-project is given
			if opts.Project == "" && !*createProject {
				bad("%s: %s", st.Name, st.Detail)
				fix("pass --project <id>, or --create-project to let Landline create one")
				os.Exit(1)
			}
		default:
			bad("%s: %s", st.Name, st.Detail)
			fix("%s", st.Fix)
			os.Exit(1)
		}
	}
	head("[2/4] Google Cloud project, Pub/Sub topic and subscription")
	cfg, steps := gmailapi.Provision(opts)
	for _, st := range steps {
		if !st.OK {
			bad("%s: %s", st.Name, st.Detail)
			fix("%s", st.Fix)
			os.Exit(1)
		}
		ok("%s: %s", st.Name, st.Detail)
	}
	again := "landline email gmail-setup --email " + *email + " --project " + cfg.Project + " --client-json <file>"
	if *push {
		again += " --push"
	}
	if *clientID == "" {
		head("[3/4] Two steps in the Google console (no API exists for them)")
		for _, st := range gmailapi.ConsoleSteps(cfg.Project) {
			say("  - %s: %s\n      %s", st.Name, st.Detail, st.Fix)
		}
		say("\n  Then run:\n    %s", again)
		return
	}
	cfg.ClientID = *clientID
	cfg.Archive = *archive
	head("[3/4] Sign in to Google as " + *email)
	if secret == "" {
		secret = readSecretFile(*secretFile, "OAuth client secret:")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 11*time.Minute)
	defer cancel()
	sec := gmailapi.Secrets{Get: osx.GetSecret, Set: osx.SetSecret}
	if _, terr := gmailapi.AccessToken(ctx, cfg, sec); terr == nil {
		ok("already signed in as %s (the saved Google sign-in works); no browser step", *email)
	} else if err := gmailapi.Authorize(ctx, cfg, secret, sec); err != nil {
		die(err)
	}
	ok("signed in as %s; the refresh token is in the Keychain", *email)
	head("[4/4] Start watching")
	gmailapi.SaveAccount(s, cfg, store.Now())
	if cfg.PushEndpoint != "" {
		ok("push: Google posts to %s", cfg.PushEndpoint)
	}
	needDaemon()
	if err := reload(); err != nil {
		die(err)
	}
	for i := 0; i < 30; i++ {
		h := map[string]string{}
		s.GetJSON("gmail."+*email+".health", &h)
		if h["state"] == "ok" {
			ok("%s", h["detail"])
			return
		}
		if h["state"] == "needs_recovery" || (h["state"] == "error" && i > 5) {
			bad("%s", h["detail"])
			fix("%s", firstNonEmpty(h["fix"], "landline doctor"))
			os.Exit(1)
		}
		time.Sleep(time.Second)
	}
	warn("no result yet. Check with: landline status")
}

// sourcesRecover is the explicit step after Gmail dropped the history behind the saved position.
func sourcesRecover(args []string) {
	fs := flag.NewFlagSet("recover", flag.ExitOnError)
	email := fs.String("email", "", "the Gmail API mailbox to continue from now")
	fs.Parse(args)
	s, err := store.Open()
	if err != nil {
		die(err)
	}
	defer s.DB.Close()
	var list []string
	s.GetJSON("gmail.accounts", &list)
	if *email == "" && len(list) == 1 {
		*email = list[0]
	}
	var cfg gmailapi.Config
	if *email == "" || !s.GetJSON("gmail."+*email+".config", &cfg) {
		bad("no Gmail API mailbox %q. Mailboxes: %s", *email, firstNonEmpty(strings.Join(list, ", "), "none"))
		fix("landline sources recover --email <address>   (only the Gmail API route needs this; see: landline status)")
		os.Exit(1)
	}
	old := s.Get("gmail." + *email + ".history_id")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	id, err := gmailapi.Recover(ctx, cfg, gmailapi.Secrets{Get: osx.GetSecret, Set: osx.SetSecret}, s.Set)
	if err != nil {
		bad("%s: %v", *email, err)
		fix("landline doctor")
		os.Exit(1)
	}
	s.Log("warn", "gmail", "cursor moved to now on request", map[string]any{"account": *email, "from": old, "to": id})
	ok("%s continues from now (position %s → %s)", *email, firstNonEmpty(old, "none"), id)
	say("  Mail that arrived before now was not imported. An agent can find it with email_search.")
	say("  The running service picks this up within 10 seconds.")
}

// copyIfInteractive puts a value on the clipboard only when a person is at the terminal.
func copyIfInteractive(v string) {
	if interactive {
		api.Clipboard(v)
	}
}

// skillText fetches the skill file from the daemon, with the public address when one is set.
func skillText() string {
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get("http://" + addr() + "/skill.md")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if base, state := publicURL(); base != "" && state == "ok" {
		b = bytes.ReplaceAll(b, []byte("http://"+addr()), []byte(base))
	}
	return string(b)
}

// addWakeAgent creates an agent through the daemon (which makes its Landline token), stores the wake secret in the
// Keychain, then writes the adapter's kind and config to the store. The daemon reads the agent again at each wake.
func addWakeAgent(id, name, kind, secretAccount, secret string, cfg map[string]string) {
	if err := call("POST", "/v1/agents", map[string]string{"kind": "local", "id": id, "name": name}, nil); err != nil {
		die(err)
	}
	if secret != "" {
		if err := osx.SetSecret(secretAccount, secret); err != nil {
			bad("the token was not stored: %v", err)
			fix("check that the file holds the token on one line, then run the command again")
			os.Exit(1)
		}
	}
	s, err := store.Open()
	if err != nil {
		die(err)
	}
	defer s.DB.Close()
	a := s.Agent(id)
	if a == nil {
		bad("the service did not create agent %s", id)
		fix("landline doctor")
		os.Exit(1)
	}
	a.Kind, a.Name = kind, name
	if a.Config == nil {
		a.Config = map[string]string{}
	}
	for k, v := range cfg {
		a.Config[k] = v
	}
	s.SaveAgent(*a, "")
}

// installInto adds Landline to an agent program with that program's own command, writes the skill, and prints each real result.
func installInto(kind, agentID string) bool {
	s, err := store.Open()
	if err != nil {
		bad("%v", err)
		return false
	}
	defer s.DB.Close()
	all := true
	for _, r := range agents.Install(s, kind, agentID, skillText()) {
		if r.OK {
			ok("%s", r.Detail)
		} else {
			bad("%s", r.Detail)
			all = false
		}
	}
	return all
}

func uninstallFrom(kind string) {
	s, err := store.Open()
	if err != nil {
		return
	}
	defer s.DB.Close()
	for _, r := range agents.Uninstall(s, kind) {
		if r.OK {
			ok("%s", r.Detail)
		} else {
			warn("%s", r.Detail)
		}
	}
}
