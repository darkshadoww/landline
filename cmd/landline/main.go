// landline: real-time texts, calls, email and contacts for your AI agents.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"sync"

	"github.com/delty/landline/internal/agents"
	"github.com/delty/landline/internal/antigravity"
	"github.com/delty/landline/internal/api"
	"github.com/delty/landline/internal/awake"
	"github.com/delty/landline/internal/calls"
	"github.com/delty/landline/internal/claudecode"
	"github.com/delty/landline/internal/codex"
	"github.com/delty/landline/internal/contacts"
	"github.com/delty/landline/internal/core"
	"github.com/delty/landline/internal/emailwake"
	"github.com/delty/landline/internal/fire"
	"github.com/delty/landline/internal/gate"
	"github.com/delty/landline/internal/gmailapi"
	"github.com/delty/landline/internal/hookagent"
	"github.com/delty/landline/internal/imapsrc"
	"github.com/delty/landline/internal/imsg"
	"github.com/delty/landline/internal/ingress"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
	"github.com/delty/landline/internal/updater"
	"github.com/delty/landline/internal/voice"
	"github.com/delty/landline/internal/wa"
	"github.com/delty/landline/internal/webhook"
	"github.com/delty/landline/web"
)

func addr() string {
	if a := os.Getenv("LANDLINE_ADDR"); a != "" {
		return a
	}
	return "127.0.0.1:47600"
}

// ---- output helpers (messages on stderr, data on stdout) ----

var tty = term.IsTerminal(int(os.Stderr.Fd())) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"

func paint(code, s string) string {
	if !tty {
		return s
	}
	return "\033[" + code + "m" + s + "\033[0m"
}
func say(format string, a ...any)  { fmt.Fprintf(os.Stderr, format+"\n", a...) }
func ok(format string, a ...any)   { say("  "+paint("32", "ok")+"    "+format, a...) }
func warn(format string, a ...any) { say("  "+paint("33", "warn")+"  "+format, a...) }
func bad(format string, a ...any)  { say("  "+paint("31", "fail")+"  "+format, a...) }
func fix(format string, a ...any)  { say("  "+paint("2", "fix:")+"  "+format, a...) }
func head(format string, a ...any) { say("\n"+paint("1", format), a...) }

var interactive = term.IsTerminal(int(os.Stdin.Fd())) && os.Getenv("CI") == ""

func ask(q, def string) string {
	if !interactive {
		return def
	}
	if def != "" {
		fmt.Fprintf(os.Stderr, "  ? %s [%s] ", q, def)
	} else {
		fmt.Fprintf(os.Stderr, "  ? %s ", q)
	}
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if line = strings.TrimSpace(line); line == "" {
		return def
	}
	return line
}
func confirm(q string, def bool) bool {
	d := map[bool]string{true: "Y/n", false: "y/N"}[def]
	a := strings.ToLower(ask(q, d))
	if a == strings.ToLower(d) {
		return def
	}
	return strings.HasPrefix(a, "y")
}
func askSecret(q string) string {
	fmt.Fprintf(os.Stderr, "  ? %s (hidden) ", q)
	b, _ := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	return strings.TrimSpace(string(b))
}

// ---- daemon client ----

func call(method, path string, body any, out any) error {
	return callT(15*time.Second, method, path, body, out)
}

func callT(timeout time.Duration, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, "http://"+addr()+path, rd)
	req.Header.Set("Authorization", "Bearer "+api.AdminToken())
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return fmt.Errorf("the Landline daemon is not running")
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		var e struct{ Error, Fix string }
		json.Unmarshal(b, &e)
		lastFix = e.Fix
		return fmt.Errorf("%s", firstNonEmpty(e.Error, resp.Status))
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// lastFix is the fix line the daemon sent with its last error.
var lastFix string

func daemonUp() bool {
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://" + addr() + "/healthz")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 200
}

func logPath() string { return filepath.Join(store.Home(), "daemon.log") }

// startDaemon runs `landline serve` in the background when no daemon answers.
func startDaemon() error {
	if daemonUp() {
		return nil
	}
	if !osx.PortFree(addr()) {
		return fmt.Errorf("port %s is in use by another program", addr())
	}
	self, _ := os.Executable()
	os.MkdirAll(store.Home(), 0o700)
	// Keep one older file: a log above 5 MB becomes daemon.log.1 (an earlier .1 is replaced) and a new one starts.
	if st, err := os.Stat(logPath()); err == nil && st.Size() > 5<<20 {
		os.Rename(logPath(), logPath()+".1")
	}
	f, err := os.OpenFile(logPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cmd := exec.Command(self, "serve")
	cmd.Stdout, cmd.Stderr = f, f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	os.WriteFile(filepath.Join(store.Home(), "daemon.pid"), []byte(fmt.Sprint(cmd.Process.Pid)), 0o600)
	for i := 0; i < 40; i++ {
		if daemonUp() {
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return fmt.Errorf("the daemon did not start; see %s", logPath())
}

func stopDaemon() {
	osx.UninstallAgent()
	if b, err := os.ReadFile(filepath.Join(store.Home(), "daemon.pid")); err == nil {
		var pid int
		fmt.Sscan(string(b), &pid)
		if pid > 1 {
			syscall.Kill(pid, syscall.SIGTERM)
		}
	}
	for i := 0; i < 20 && daemonUp(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
}

// ---- serve ----

func serve() {
	os.MkdirAll(store.Home(), 0o700)
	lockPath := filepath.Join(store.Home(), "daemon.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		say("cannot open lock file %s: %v", lockPath, err)
		os.Exit(1)
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lockFile.Close()
		say("another Landline daemon is already running for %s", store.Home())
		os.Exit(4)
	}
	defer func() {
		syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
		lockFile.Close()
	}()
	pidPath := filepath.Join(store.Home(), "daemon.pid")
	os.WriteFile(pidPath, []byte(fmt.Sprint(os.Getpid())), 0o600)
	defer os.Remove(pidPath)

	s, err := store.Open()
	if err != nil {
		say("cannot open the data folder: %v", err)
		os.Exit(1)
	}
	defer s.DB.Close()
	if uncertain, refused := s.RecoverSendsOnBoot(); uncertain > 0 || refused > 0 {
		s.Log("warn", "send", "recovered in-flight sends on boot", map[string]any{"uncertain": uncertain, "refused": refused})
	}
	if n := s.RecoverPendingArchives(5 * time.Minute); n > 0 {
		s.Log("warn", "archive", "recovered pending archive rows on boot", map[string]any{"count": n})
	}
	p := core.NewPipeline(s)
	if v := os.Getenv("LANDLINE_QUIET_SECONDS"); v != "" { // for tests: shorter batching
		var n int
		fmt.Sscan(v, &n)
		p.Quiet, p.MaxWait = time.Duration(n)*time.Second, time.Duration(3*n)*time.Second
	}
	book := contacts.Open()
	p.Name = func(h string) string {
		if s.Get("contacts.enabled") != "1" {
			return ""
		}
		return book.Name(h)
	}
	// A sender is known when they are in the contacts or the user has written to them before.
	p.Known = func(e *store.Event) bool {
		if book.Lookup(e.Actor) != nil {
			return true
		}
		switch e.Source {
		case "imessage", "calls":
			return imsg.HasSentTo(e.Actor)
		case "whatsapp":
			var n int
			s.DB.QueryRow("SELECT COUNT(*) FROM (SELECT 1 FROM events WHERE source='whatsapp' AND kind='sent' AND conversation=? LIMIT 1)", e.Conversation).Scan(&n)
			return n > 0
		}
		return true
	}
	p.Adapters["codex"] = codex.Adapter{Addr: addr(), Timeout: 10 * time.Minute, Queued: func() { s.Set("codex.queued", time.Now().UTC().Format(time.RFC3339)) }}
	cc := claudecode.Adapter{Addr: addr(), Timeout: 10 * time.Minute, Remote: true}
	p.Adapters["claude-code"] = cc
	p.Adapters["antigravity"] = antigravity.Adapter{Addr: addr(), Timeout: 10 * time.Minute}
	if os.Getenv("LANDLINE_AGENT_HOME") == "" {
		if selfBin, err := os.Executable(); err == nil && selfBin != "" {
			_ = antigravity.RepairLegacyBridge(selfBin)
		}
	}
	// The inbox session of the Claude app runs for as long as Landline runs: start it again now.
	for _, ag := range s.Agents() {
		if ag.Kind == "claude-code" && ag.Config["thread_id"] != "" {
			if tok, err := osx.GetSecret("agent:" + ag.ID); err == nil {
				go func(id, session string) {
					if err := cc.ResumeRemote(id, tok, session); err != nil {
						s.Log("warn", "claude", "the inbox session did not start", map[string]any{"error": err.Error()})
					}
				}(ag.ID, ag.Config["thread_id"])
			}
		}
	}
	defer claudecode.StopAllRemotes()
	p.Adapters[fire.Kind] = fire.Adapter{}           // a Claude.ai cloud routine
	p.Adapters[hookagent.Kind] = hookagent.Adapter{} // OpenClaw, Hermes
	p.Adapters["webhook"] = webhook.Adapter{PublicURL: func() string { return firstNonEmpty(s.Get("ingress.url"), "http://"+addr()) }}
	ewAdapter := &emailwake.Adapter{S: s, Secrets: gmailapi.Secrets{Get: osx.GetSecret, Set: osx.SetSecret}, PublicURL: func() string { return firstNonEmpty(s.Get("ingress.url"), "http://"+addr()) }}
	p.Adapters[emailwake.Kind] = ewAdapter
	stop := make(chan struct{})
	go ewAdapter.RunCleanupLoop(stop)

	client, werr := wa.New(store.Home(), p.Publish, func(level, msg string, data any) { s.Log(level, "whatsapp", msg, data) })
	if client != nil {
		client.History = p.StoreHistory // the recent chats that WhatsApp sends after a link: saved, never routed
	}
	if werr != nil {
		s.Log("error", "whatsapp", "cannot open the WhatsApp session store", map[string]any{"error": werr.Error()})
		client = nil
	}
	var started sync.Map
	startSource := func(name string) {
		if _, dup := started.LoadOrStore(name, true); dup {
			return
		}
		switch name {
		case "imessage":
			go (&imsg.Source{S: s, Publish: p.Publish}).Run(stop)
		case "calls":
			vmgr := voice.NewManager(s)
			go (&calls.Source{
				S:       s,
				Publish: p.Publish,
				History: p.StoreHistory,
				TranscribeAudio: func(audioPath string) string {
					return transcribeVoicemailAudio(vmgr, audioPath)
				},
			}).Run(stop)
		case "whatsapp":
			if client != nil {
				go client.Run(stop)
			}
		}
	}
	for _, name := range []string{"imessage", "calls", "whatsapp"} {
		if s.Get(name+".enabled") == "1" {
			startSource(name)
		}
	}
	var imapMu sync.Mutex
	imapStops := map[string]chan struct{}{}
	startEmail := func(cfg imapsrc.Config) {
		key := strings.ToLower(cfg.User)
		imapMu.Lock()
		if prev := imapStops[key]; prev != nil {
			close(prev)
		}
		ch := make(chan struct{})
		imapStops[key] = ch
		imapMu.Unlock()
		combined := make(chan struct{})
		go func() {
			select {
			case <-stop:
			case <-ch:
			}
			close(combined)
		}()
		go (&imapsrc.Source{Cfg: cfg, S: s, Publish: p.Publish}).Run(combined)
	}
	stopEmail := func(email string) {
		key := strings.ToLower(email)
		imapMu.Lock()
		if ch := imapStops[key]; ch != nil {
			close(ch)
			delete(imapStops, key)
		}
		imapMu.Unlock()
	}

	var accounts, gmails []string
	s.GetJSON("email.accounts", &accounts)
	for _, acct := range accounts {
		var cfg imapsrc.Config
		if s.GetJSON("imap."+acct+".config", &cfg) {
			startEmail(cfg)
		}
	}
	s.GetJSON("gmail.accounts", &gmails)
	var gmailMu sync.RWMutex
	gmailSources := map[string]*gmailapi.Source{}
	startGmail := func(cfg gmailapi.Config) {
		src := &gmailapi.Source{Cfg: cfg, Sec: gmailapi.Secrets{Get: osx.GetSecret, Set: osx.SetSecret}, Publish: p.Publish, SetKV: s.Set, GetKV: s.Get,
			Log: func(level, msg string, data any) { s.Log(level, "gmail", msg, data) }}
		gmailMu.Lock()
		gmailSources[strings.ToLower(cfg.Email)] = src
		gmailMu.Unlock()
		go src.Run(stop)
	}
	for _, acct := range gmails {
		var cfg gmailapi.Config
		if s.GetJSON("gmail."+acct+".config", &cfg) {
			startGmail(cfg)
		}
	}
	// The push webhook reaches the running Gmail sources through these two functions.
	gmailPush := func(hash string) (string, string, string, bool) {
		gmailMu.RLock()
		defer gmailMu.RUnlock()
		for _, g := range gmailSources {
			if g.Cfg.PushEndpoint != "" && gmailapi.AccountHash(g.Cfg.Email) == hash {
				return g.Cfg.Email, g.Cfg.PushEndpoint, g.Cfg.PushSA, true
			}
		}
		return "", "", "", false
	}
	gmailSync := func(email string) error {
		gmailMu.RLock()
		g := gmailSources[strings.ToLower(email)]
		gmailMu.RUnlock()
		if g == nil {
			return fmt.Errorf("no Gmail API mailbox %s", email)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second) // under the 60-second ack deadline of the subscription
		defer cancel()
		return g.Sync(ctx)
	}
	awakeMgr := awake.New(s, func(level, msg string, data any) { s.Log(level, "power", msg, data) })
	go awakeMgr.Run(stop)
	defer awakeMgr.Close()
	srv := &api.Server{GmailPush: gmailPush, GmailSync: gmailSync, S: s, P: p, Awake: awakeMgr, Admin: api.AdminToken(), Start: time.Now(), UI: web.Handler(), Addr: addr(), Book: book, WA: client, StartSource: startSource,
		StartEmail: startEmail, StopEmail: stopEmail,
		OnBatchRead: func(agentID, batchID string) { ewAdapter.ScheduleTrashWake(agentID, batchID, 15*time.Second) },
		OnBatchAck:  func(agentID, batchID string) { ewAdapter.ScheduleTrashWake(agentID, batchID, 5*time.Second) }}
	srv.SetStartGmail(startGmail)
	go srv.RefreshSkills()
	srv.ContactCreate = book.Create // asks the Contacts app; the tool shows an approval prompt first
	if client != nil {
		srv.WARevoke = client.Revoke
	}
	// After a reset is answered, the daemon stops. bootout: launchd runs this instance, so launchd must stop it,
	// or KeepAlive starts it again.
	srv.Quit = func(bootout bool) {
		time.Sleep(300 * time.Millisecond) // let the answer leave
		if bootout {
			osx.Bootout() // when this process is the job, it ends here
		}
		if home := store.Home(); api.SafeToRemove(home) {
			os.RemoveAll(home) // a file written since the reset
		}
		os.Exit(0)
	}
	p.Gate = srv.GateFunc
	p.Pending = srv.BatchPending // MCP event subscriptions (Dots): a signed push when a batch waits
	// The decision model's answer with the archive answer for skipped mail. It does what GateFunc does and adds that.
	p.Decide = func(a store.Agent, events []store.Event) (core.Verdict, error) {
		d, err := gate.ForBatchDecision(s, a, events)
		return core.Verdict{Wake: d.Wake, Archive: d.Archive, Reason: d.Reason}, err
	}
	// ThreadHasSent queries Gmail live before auto-archiving so a thread the user replied to is never auto-archived.
	p.ThreadHasSent = func(account, threadID, excludeMsgID string) (bool, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if src := gmailapi.Running(account); src != nil {
			return src.ThreadHasSent(ctx, threadID, excludeMsgID)
		}
		gmailMu.RLock()
		src := gmailSources[strings.ToLower(account)]
		gmailMu.RUnlock()
		if src != nil {
			return src.ThreadHasSent(ctx, threadID, excludeMsgID)
		}
		var cfg gmailapi.Config
		if s.GetJSON("gmail."+account+".config", &cfg) && cfg.Email != "" {
			return gmailapi.ThreadHasSent(ctx, cfg, gmailapi.Secrets{Get: osx.GetSecret, Set: osx.SetSecret}, threadID, excludeMsgID)
		}
		return false, fmt.Errorf("no Gmail API account %q", account)
	}
	// Archive removes the Inbox label of one mail. It works only for a Gmail API mailbox whose saved config has archive on.
	p.Archive = func(_ store.Agent, e store.Event) error {
		var cfg gmailapi.Config
		if !s.GetJSON("gmail."+e.Meta["account"]+".config", &cfg) || !cfg.Archive {
			return core.ErrArchiveOff
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		return gmailapi.Archive(ctx, cfg, gmailapi.Secrets{Get: osx.GetSecret, Set: osx.SetSecret}, e.Meta["gmail_id"])
	}
	// OnEmailEvent keeps Gmail triage labels truthful automatically:
	// - New incoming reply on a previously handled thread -> remove stale "✅ <Agent>" labels (thread stays unread/unhandled).
	// - User replies on a thread flagged "⚠️ Action" -> clear "⚠️ Action" automatically.
	p.OnEmailEvent = func(e store.Event) {
		acct := strings.TrimSpace(e.Meta["account"])
		tid := strings.TrimSpace(e.Meta["thread_id"])
		if acct == "" || tid == "" {
			return
		}
		var cfg gmailapi.Config
		if !s.GetJSON("gmail."+acct+".config", &cfg) || cfg.Email == "" {
			return
		}
		sec := gmailapi.Secrets{Get: osx.GetSecret, Set: osx.SetSecret}
		if e.Kind == "message" && e.Bucket != "echo" {
			hKey := "triage.handled." + acct + "." + tid
			if s.Get(hKey) == "1" {
				ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
				defer cancel()
				if n, err := gmailapi.ClearHandledLabels(ctx, cfg, sec, tid); err == nil {
					s.Set(hKey, "")
					s.Log("info", "email", "cleared stale handled labels on new reply", map[string]any{"account": acct, "removed": n})
				} else {
					s.Log("warn", "email", "could not clear stale handled labels", map[string]any{"account": acct, "error": err.Error()})
				}
			}
		} else if e.Kind == "sent" && e.Bucket == "echo" {
			aKey := "triage.action." + acct + "." + tid
			if s.Get(aKey) == "1" {
				ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
				defer cancel()
				if cleared, err := gmailapi.ClearActionLabel(ctx, cfg, sec, tid); err == nil {
					s.Set(aKey, "")
					if cleared {
						s.Log("info", "email", "cleared action_required label after user reply", map[string]any{"account": acct})
					}
				}
			}
		}
	}
	go p.Run(stop) // Run also starts the daily prune (store.PruneLoop): once now, then every 24 hours
	srv.Updater = updater.New(s, api.Version, api.BuildCommit, api.BuildTime)
	go srv.Updater.RunLoop(stop)
	go srv.StartTelemetryLoop(stop)
	go srv.StartNotifyFlusher(stop)
	tunnel := &ingress.Supervisor{S: s, Addr: addr()}
	tunnelDone := make(chan struct{})
	go func() { tunnel.Run(stop); close(tunnelDone) }()
	hs := &http.Server{Addr: addr(), Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	s.Log("info", "daemon", "started", map[string]any{"addr": addr(), "version": api.Version, "email_accounts": len(accounts) + len(gmails)})
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		close(stop)
		<-tunnelDone // the tunnel process is stopped before the daemon exits
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		hs.Shutdown(ctx)
	}()
	fmt.Printf("landline %s listening on http://%s (data: %s)\n", api.Version, addr(), store.Home())
	if err := hs.ListenAndServe(); err != http.ErrServerClosed {
		say("cannot listen on %s: %v", addr(), err)
		os.Exit(1)
	}
	<-shutdownDone
}

// reload restarts the daemon so it picks up new sources.
func reload() error {
	if osx.AgentInstalled() {
		exec.Command("launchctl", "kickstart", "-k", fmt.Sprintf("gui/%d/%s", os.Getuid(), osx.Label)).Run()
	} else {
		if b, err := os.ReadFile(filepath.Join(store.Home(), "daemon.pid")); err == nil {
			var pid int
			fmt.Sscan(string(b), &pid)
			if pid > 1 {
				syscall.Kill(pid, syscall.SIGTERM)
			}
		}
		for i := 0; i < 30 && daemonUp(); i++ {
			time.Sleep(100 * time.Millisecond)
		}
		if err := startDaemon(); err != nil {
			return err
		}
	}
	for i := 0; i < 40; i++ {
		if daemonUp() {
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return fmt.Errorf("the daemon did not come back; see %s", logPath())
}

// ---- setup ----

func setup(args []string) {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	email := fs.String("email", "", "email address to watch")
	passFile := fs.String("password-file", "", "file that holds the email app password (never pass it as a flag)")
	host := fs.String("imap-host", "", "IMAP server, when it cannot be guessed")
	skipEmail := fs.Bool("skip-email", false, "set up without an email source")
	oauth := fs.Bool("oauth", false, "Google mailboxes: sign in with Google (OAuth) and use no app password")
	clientJSON := fs.String("client-json", "", "with --oauth: the OAuth client file (Desktop app) downloaded from the Google console")
	sources := fs.String("sources", "auto", "local sources to turn on: auto, none, or a list such as imessage,calls,contacts")
	agentKind := fs.String("agent", "auto", "agent to connect: auto, codex, claude-code, antigravity or none")
	noInstall := fs.Bool("no-install", false, "do not add Landline to the agent's own config and skills")
	login := fs.Bool("start-at-login", false, "install the LaunchAgent without asking")
	noLogin := fs.Bool("no-start-at-login", false, "do not install the LaunchAgent")
	keepSetupOpen := fs.Bool("keep-setup-open", false, "do not mark setup as done in the dashboard")
	yes := fs.Bool("yes", false, "accept every default")
	fs.Parse(args)
	if *yes {
		interactive = false
	}
	say("%s  6 steps, about 2 minutes. Ctrl-C is safe; run it again to resume.", paint("1", "landline setup"))
	s, err := store.Open()
	if err != nil {
		bad("cannot create %s: %v", store.Home(), err)
		os.Exit(1)
	}
	defer s.DB.Close()

	// 1. This Mac
	head("[1/6] This Mac")
	found := map[string]osx.Found{}
	for _, f := range osx.Detect() {
		found[f.ID] = f
		if f.OK {
			ok("%s: %s", f.Label, f.Detail)
		}
	}
	if !osx.Online() {
		warn("no internet connection. Email and cloud agents will not work until it is back")
	}
	kind := *agentKind
	if kind == "auto" {
		codexIn, _ := codex.LoggedIn()
		switch {
		case len(s.Agents()) > 0:
			kind = "none" // already connected; step 5 verifies it
		case found["codex"].OK && codexIn:
			kind = "codex"
		case found["claude"].OK:
			kind = "claude-code"
		case found["agy"].OK:
			kind = "antigravity"
		default:
			kind = "none"
			warn("no local agent CLI found (Codex, Claude Code or Antigravity). Landline will still collect events; connect a cloud agent with: landline agents add chatgpt")
		}
	}
	if kind == "codex" {
		if !found["codex"].OK {
			bad("Codex CLI not found")
			fix("install Codex (https://developers.openai.com/codex/cli), sign in with `codex login`, then run: landline setup")
			os.Exit(3)
		}
		if in, detail := codex.LoggedIn(); !in {
			bad("Codex is not signed in (%s)", detail)
			fix("run `codex login`, then: landline setup")
			os.Exit(3)
		}
		ok("Codex is signed in")
	}

	// 2. Daemon
	head("[2/6] Landline service")
	if err := startDaemon(); err != nil {
		bad("%v", err)
		fix("set LANDLINE_ADDR=127.0.0.1:<free port> and run setup again, or stop the other program")
		os.Exit(4)
	}
	ok("running on http://%s", addr())

	// 3. Local sources: each is turned on only after a real read works.
	head("[3/6] Texts, calls and contacts on this Mac")
	want := map[string]bool{}
	switch *sources {
	case "none":
		warn("skipped. Turn them on later with: landline sources enable imessage")
	case "auto":
		want = map[string]bool{"imessage": true, "calls": true, "contacts": true}
	default:
		for _, t := range strings.Split(*sources, ",") {
			want[strings.TrimSpace(t)] = true
		}
	}
	for _, t := range []string{"imessage", "calls", "contacts"} {
		if !want[t] {
			continue
		}
		var res struct{ Detail string }
		if err := call("POST", "/v1/sources", map[string]string{"type": t}, &res); err != nil {
			bad("%s: %v", t, err)
			fix("%s", firstNonEmpty(lastFix, "landline doctor"))
			continue
		}
		ok("%s: %s", t, res.Detail)
	}
	if *sources != "none" {
		say("  %s", paint("2", "WhatsApp is optional and unofficial: landline whatsapp link"))
	}

	// 4. Email
	head("[4/6] Email")
	var accounts []string
	s.GetJSON("email.accounts", &accounts)
	switch {
	case *skipEmail:
		warn("skipped. Add it later with: landline setup --email you@example.com")
	case len(accounts) > 0 && *email == "":
		for _, a := range accounts {
			var cfg imapsrc.Config
			s.GetJSON("imap."+a+".config", &cfg)
			pw, err := osx.GetSecret("imap:" + a)
			if err != nil {
				bad("%s: password is missing from the Keychain", a)
				fix("landline setup --email %s", a)
				continue
			}
			if n, err := imapsrc.Check(cfg, pw); err != nil {
				bad("%s: %v", a, err)
				fix("landline setup --email %s   (enter a new app password)", a)
			} else {
				ok("%s: signed in, %d messages in the inbox", a, n)
			}
		}
	default:
		addr := *email
		if addr == "" {
			addr = ask("Email address to watch (leave empty to skip):", "")
		}
		if addr == "" {
			warn("skipped. Add it later with: landline setup --email you@example.com")
			break
		}
		cfg := imapsrc.Guess(addr)
		if *host != "" {
			cfg.Host = *host
		}
		pw := ""
		if *oauth {
			// Sign in with Google in the browser. Landline keeps a refresh token in the Keychain and signs in to
			// IMAP and SMTP with short-lived tokens (XOAUTH2). There is no app password.
			if !strings.Contains(cfg.Host, "gmail") && *host == "" {
				cfg.Host = "imap.gmail.com" // a Google Workspace address on its own domain
			}
			if *clientJSON == "" {
				bad("--oauth needs --client-json <file>")
				say("  Google gives no shared client for mail access, so the sign-in uses a client in your own Google Cloud project:")
				say("    1. https://console.cloud.google.com/auth/overview   set the audience to Internal (Workspace) or add yourself as a test user")
				say("    2. https://console.cloud.google.com/auth/clients/create   type: Desktop app   then Download JSON")
				fix("landline setup --email %s --oauth --client-json ~/Downloads/client_secret_....json", addr)
				os.Exit(1)
			}
			id, secret, err := gmailapi.ClientFile(*clientJSON)
			if err != nil {
				bad("%v", err)
				os.Exit(1)
			}
			say("  A Google sign-in page opens in your browser. Choose %s and allow mail access.", addr)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
			err = gmailapi.Authorize(ctx, gmailapi.Config{Email: addr, ClientID: id, Mode: "imap"}, secret, gmailapi.Secrets{Get: osx.GetSecret, Set: osx.SetSecret})
			cancel()
			if err != nil {
				bad("%v", err)
				fix("run the command again; if Google says the app is blocked, a Workspace admin must allow it, or set the audience to Internal")
				os.Exit(1)
			}
			ok("signed in with Google; the refresh token is in the Keychain")
			cfg.OAuthClientID = id
			pw = "oauth" // a marker only: the mail servers get a token, never this value
		} else if *passFile != "" {
			b, err := os.ReadFile(*passFile)
			if err != nil {
				bad("cannot read %s", *passFile)
				os.Exit(1)
			}
			pw = strings.TrimSpace(string(b))
		} else if existing, err := osx.GetSecret("imap:" + addr); err == nil && !interactive {
			pw = existing
		} else if interactive {
			if strings.Contains(cfg.Host, "gmail") {
				say("  Gmail needs an app password (not your Google password).")
				say("  Create one at https://myaccount.google.com/apppasswords  (2-step verification must be on)")
			}
			pw = askSecret("App password for " + addr + ":")
		}
		pw = strings.ReplaceAll(pw, " ", "")
		if pw == "" {
			bad("no password given for %s", addr)
			fix("landline setup --email %s --password-file <file>     or, for a Google mailbox with no app password: --oauth --client-json <file>", addr)
			os.Exit(1)
		}
		n, err := imapsrc.Check(cfg, pw)
		if err != nil {
			bad("%v", err)
			if strings.Contains(cfg.Host, "gmail") {
				fix("use an app password from https://myaccount.google.com/apppasswords. If a Workspace admin disabled them, use the Gmail API route: landline email gmail-setup")
			} else {
				fix("check the address and password, or pass --imap-host <server>")
			}
			os.Exit(1)
		}
		if err := osx.SetSecret("imap:"+addr, pw); err != nil {
			bad("%v", err)
			os.Exit(1)
		}
		s.SetJSON("imap."+addr+".config", cfg)
		if !contains(accounts, addr) {
			accounts = append(accounts, addr)
		}
		s.SetJSON("email.accounts", accounts)
		ok("%s: signed in to %s, %d messages in the inbox", addr, cfg.Host, n)
		if cfg.OAuthClientID != "" {
			ok("Google sign-in saved to the macOS Keychain (a refresh token, no password). Landline starts from now; old mail is not imported")
		} else {
			ok("password saved to the macOS Keychain. Landline starts from now; old mail is not imported")
		}
		if err := reload(); err != nil {
			bad("%v", err)
			os.Exit(4)
		}
	}

	// 5. Agent
	head("[5/6] Agent")
	instr := filepath.Join(store.Home(), "INSTRUCTIONS.md")
	if kind != "none" {
		label := map[string]string{"codex": "Codex", "claude-code": "Claude Code", "antigravity": "Antigravity"}[kind]
		if label == "" {
			bad("unknown agent %q", kind)
			fix("use --agent codex, claude-code, antigravity or none. Cloud agents: landline agents add chatgpt")
			os.Exit(2)
		}
		if a := s.Agent(kind); a == nil || a.Config["thread_id"] == "" {
			say("  Creating a %s inbox thread and checking that it can reach Landline (about 20 seconds)...", label)
		}
		var res struct {
			Agent struct {
				ID       string `json:"id"`
				ThreadID string `json:"thread_id"`
			} `json:"agent"`
		}
		if err := callT(4*time.Minute, "POST", "/v1/agents", map[string]string{"kind": kind}, &res); err != nil {
			bad("%v", err)
			fix("%s", firstNonEmpty(lastFix, "landline doctor"))
			os.Exit(1)
		}
		ok("%s inbox thread: %s", label, res.Agent.ThreadID)
		ok("%s reached Landline over MCP and answered READY", label)
		if !*noInstall {
			installInto(kind, kind)
		}
	}
	agents := s.Agents()
	if len(agents) == 0 {
		warn("no agent connected yet. Add one with: landline agents add")
	}
	for _, a := range agents {
		ok("%s is connected (%s)", a.Name, a.Kind)
	}
	ok("your rules for the agent: %s", instr)

	// 6. End to end
	head("[6/6] End-to-end check")
	woken := ""
	for _, a := range agents {
		if a.Kind == "codex" || a.Kind == "claude-code" || a.Kind == "antigravity" {
			woken = a.Name
		}
	}
	if woken != "" {
		say("  Sending a test event and waiting for %s to wake, read it and acknowledge...", woken)
		start := time.Now()
		state, note, err := selfTest(4 * time.Minute)
		if err != nil {
			bad("%v", err)
			fix("landline doctor")
			os.Exit(1)
		}
		ok("test event → wake → read → acknowledged in %d s (%s%s)", int(time.Since(start).Seconds()), state, map[bool]string{true: ": " + note, false: ""}[note != ""])
	} else {
		warn("skipped: no agent with a wake is connected")
	}
	if !osx.AgentInstalled() && !*noLogin && (*login || confirm("Start Landline at login?", true)) {
		self, _ := os.Executable()
		stopDaemonProcessOnly()
		if err := osx.InstallAgent(self, store.Home(), logPath()); err != nil {
			warn("LaunchAgent not installed: %v", err)
			startDaemon()
		} else {
			for i := 0; i < 40 && !daemonUp(); i++ {
				time.Sleep(150 * time.Millisecond)
			}
			ok("starts at login and restarts after a crash (%s)", osx.Label)
			grantDiskAccess(self)
		}
	}
	if !*keepSetupOpen {
		call("POST", "/v1/setup/done", nil, nil) // the dashboard then opens on Status, not on Setup
	}
	say("\n%s", paint("1", "Setup complete."))
	say("  Dashboard:     landline open")
	say("  Status:        landline status")
	say("  More agents:   landline agents add        (ChatGPT, Claude, Gemini, Grok, Muse, Claude Code, a webhook)")
	say("  Live events:   landline events tail")
	say("  Problem:       landline doctor")
	say("  Undo all:      landline reset")
}

// grantDiskAccess handles the one step macOS does not let a program do for itself. Full Disk Access belongs to
// one program. In a terminal Landline borrows the terminal's grant; started by launchd it needs its own.
// So after the service moves to launchd, read the sources again from inside it, and guide the user if macOS says no.
func grantDiskAccess(binary string) {
	blocked := func() []string {
		var src struct {
			Available []struct {
				Type        string
				OK, Enabled bool
			} `json:"available"`
		}
		call("GET", "/v1/sources", nil, &src)
		out := []string{}
		for _, a := range src.Available {
			if a.Enabled && !a.OK && a.Type != "whatsapp" {
				out = append(out, a.Type)
			}
		}
		return out
	}
	b := blocked()
	if len(b) == 0 {
		return
	}
	warn("macOS blocks %s now. Full Disk Access belongs to one program, and Landline now runs by itself", strings.Join(b, ", "))
	say("  1. System Settings → Privacy & Security → Full Disk Access")
	say("  2. Click +, press Cmd+Shift+G, paste this path, and turn its switch on:")
	say("       %s", binary)
	if !interactive {
		fix("do the two steps, then run: landline doctor")
		return
	}
	api.Clipboard(binary)
	exec.Command("open", "x-apple.systempreferences:com.apple.preference.security?Privacy_AllFiles").Run()
	say("  (Settings is open and the path is on the clipboard.)")
	for try := 0; try < 3; try++ {
		ask("Press Return when the switch is on", "")
		if err := reload(); err != nil { // the grant applies when the program starts again
			bad("%v", err)
			return
		}
		time.Sleep(time.Second)
		if b = blocked(); len(b) == 0 {
			ok("Full Disk Access works: texts, calls and contacts are readable by the service")
			return
		}
		bad("still blocked: %s", strings.Join(b, ", "))
	}
	fix("landline doctor")
}

func stopDaemonProcessOnly() {
	if b, err := os.ReadFile(filepath.Join(store.Home(), "daemon.pid")); err == nil {
		var pid int
		fmt.Sscan(string(b), &pid)
		if pid > 1 {
			syscall.Kill(pid, syscall.SIGTERM)
		}
	}
	for i := 0; i < 30 && daemonUp(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
}

var defaultInstructions = api.DefaultInstructions

// selfTest publishes a test event that wakes the agent now and waits for the acknowledgement.
func selfTest(timeout time.Duration, agent ...string) (state, note string, err error) {
	var st struct {
		BatchID string `json:"batch_id"`
	}
	in := map[string]string{}
	if len(agent) > 0 {
		in["agent"] = agent[0]
	}
	if err := call("POST", "/v1/setup/selftest", in, &st); err != nil {
		return "", "", err
	}
	deadline := time.Now().Add(timeout)
	last := ""
	for time.Now().Before(deadline) {
		var status struct {
			Batches []struct{ ID, State, Outcome, Note, Error string } `json:"batches"`
		}
		if err := call("GET", "/v1/status", nil, &status); err != nil {
			return "", "", err
		}
		for _, b := range status.Batches {
			if b.ID != st.BatchID {
				continue
			}
			if b.State != last && tty {
				fmt.Fprintf(os.Stderr, "\r  ... %-12s", b.State)
			}
			last = b.State
			switch b.State {
			case "acked":
				if tty {
					fmt.Fprint(os.Stderr, "\r                      \r")
				}
				return b.Outcome, b.Note, nil
			case "failed":
				return "", "", fmt.Errorf("the wake failed: %s", b.Error)
			}
			if b.Error != "" && b.State == "ready" {
				return "", "", fmt.Errorf("the wake failed and will be retried: %s", b.Error)
			}
		}
		time.Sleep(time.Second)
	}
	return "", "", fmt.Errorf("no acknowledgement in %s (last state: %s)", timeout, last)
}

// ---- status, doctor, logs, events ----

func status(args []string) {
	asJSON := len(args) > 0 && args[0] == "--json"
	var st map[string]any
	if err := call("GET", "/v1/status", nil, &st); err != nil {
		if asJSON {
			fmt.Println(`{"running":false}`)
		} else {
			say("%s  %v", paint("31", "stopped"), err)
			fix("landline setup   (or: landline serve)")
		}
		os.Exit(4)
	}
	// The database size and the retention setting come from the data folder itself.
	dbBytes, keepDays := int64(-1), store.DefaultRetentionDays
	if db, err := store.Open(); err == nil {
		dbBytes, keepDays = db.Size(), db.RetentionDays()
		db.DB.Close()
		st["database_bytes"], st["retention_days"] = dbBytes, keepDays
	}
	if asJSON {
		b, _ := json.MarshalIndent(st, "", "  ")
		fmt.Println(string(b))
		return
	}
	say("%s  landline %v on http://%s, up %v s", paint("32", "running"), st["version"], addr(), st["uptime_s"])
	if st["paused"] == true {
		warn("PAUSED: outside access and sends are off. Undo: landline resume")
	}
	if n, _ := st["write_errors"].(float64); n > 0 {
		bad("%v database write(s) failed since the start. See: %s", n, logPath())
		fix("check free disk space, then: landline doctor")
	}
	head("Sources")
	srcs, _ := st["sources"].([]any)
	if len(srcs) == 0 {
		warn("none. Turn them on with: landline setup")
	}
	for _, x := range srcs {
		m := x.(map[string]any)
		label := strings.TrimSpace(fmt.Sprintf("%v %v", m["type"], firstNonEmpty(fmt.Sprint(m["account"]), "")))
		if m["state"] == "ok" {
			ok("%s: %v", label, m["detail"])
		} else {
			bad("%s: %v (%v)", label, m["detail"], m["state"])
		}
		if m["via"] == "gmail" {
			if db, err := store.Open(); err == nil {
				gmailNotes(db, fmt.Sprint(m["account"]), m["state"] != "ok")
				db.DB.Close()
			}
		}
	}
	head("Agents")
	ags, _ := st["agents"].([]any)
	if len(ags) == 0 {
		warn("none. Run: landline agents add")
	}
	for _, x := range ags {
		m := x.(map[string]any)
		ok("%v (%v) · wake: %v · send: %v", m["name"], m["id"], m["wake"], m["send"])
	}
	if d, _ := st["duplicate_wakes"].(map[string]any); len(d) > 0 {
		for b, ids := range d {
			warn("%v messages wake more than one agent (%v). Each will act on the same message", b, ids)
		}
	}
	ing, _ := st["ingress"].(map[string]any)
	head("Public address")
	switch ing["state"] {
	case "ok":
		ok("%v", ing["url"])
	case "off", nil:
		say("  local only (landline ingress)")
	default:
		bad("%v", ing["detail"])
	}
	head("Recent batches")
	bs, _ := st["batches"].([]any)
	if len(bs) == 0 {
		say("  none yet")
	}
	for _, x := range bs {
		m := x.(map[string]any)
		line := fmt.Sprintf("%-10v %-7v %v event(s) → %v  %v %v", m["state"], m["mode"], m["events"], m["agent"], m["outcome"], m["note"])
		switch m["state"] {
		case "acked", "skipped":
			ok("%s", line)
		case "failed", "stalled":
			bad("%s %v", line, m["error"])
		default:
			say("        %s %v", line, m["error"])
		}
	}
	c, _ := st["counts"].(map[string]any)
	say("\n  %v events saved. Data: %v", c["events"], st["home"])
	if dbBytes >= 0 {
		keep := fmt.Sprintf("events, finished batches and finished sends are deleted after %d days", keepDays)
		if keepDays == 0 {
			keep = "nothing is deleted (retention_days is 0)"
		}
		say("  Database: %.1f MB. Retention: %s", float64(dbBytes)/(1<<20), keep)
	}
}

// gmailNotes prints the extra lines for one Gmail API mailbox: mode, watch expiry, the next step for a problem,
// and the 7-day warning. Google ends a sign-in after 7 days while the OAuth app is in Testing, and no API tells
// whether it is. So the warning shows from day 6 to day 8 of a sign-in; a sign-in that still works after that is published.
// It returns the number of problems.
func gmailNotes(s *store.Store, email string, showFix bool) (problems int) {
	h := map[string]string{}
	s.GetJSON("gmail."+email+".health", &h)
	var cfg gmailapi.Config
	s.GetJSON("gmail."+email+".config", &cfg)
	again := "landline email gmail-setup --email " + email + " --project " + cfg.Project + " --client-json <file>"
	if cfg.PushEndpoint != "" {
		again += " --push"
	}
	if showFix && h["fix"] != "" {
		fix("%s", h["fix"])
	}
	mode := "pull (" + cfg.Subscription + ")"
	if cfg.PushEndpoint != "" {
		mode = "push to " + cfg.PushEndpoint
		if pub := s.Get("ingress.url"); pub == "" || !strings.HasPrefix(cfg.PushEndpoint, strings.TrimRight(pub, "/")+"/") {
			problems++
			bad("%s push address is not the current public address (%s)", email, firstNonEmpty(pub, "none is on"))
			fix("landline ingress   then: %s", again)
		}
	}
	switch exp, err := time.Parse(time.RFC3339, h["watch_expiration"]); {
	case err != nil:
		say("        %s · no watch yet", mode)
	case time.Now().After(exp):
		problems++
		bad("%s Gmail watch expired %s: Google sends no notifications", email, ts(h["watch_expiration"]))
		fix("landline doctor shows why the renewal fails; then: %s", again)
	case time.Until(exp) < 48*time.Hour: // renewed every 24 hours, so this means renewals are failing
		warn("%s Gmail watch ends %s and was not renewed today", email, ts(h["watch_expiration"]))
		say("        %s", mode)
	default:
		say("        %s · watch valid until %s", mode, ts(h["watch_expiration"]))
	}
	if made, err := time.Parse(time.RFC3339, s.Get("gmail."+email+".token_created")); err == nil {
		if age := time.Since(made); age >= 6*24*time.Hour && age < 8*24*time.Hour {
			warn("%s sign-in is %d days old. If the OAuth app is still in Testing, Google ends this sign-in at 7 days", email, int(age.Hours()/24))
			fix("Publish the app at https://console.cloud.google.com/auth/audience?project=%s (the Branding page needs a home page URL and a privacy policy URL first), then: %s", cfg.Project, again)
		}
	}
	return problems
}

func doctor() {
	failed := 0
	check := func(pass bool, name, detail, hint string) {
		if pass {
			ok("%s: %s", name, detail)
			return
		}
		failed++
		bad("%s: %s", name, detail)
		if hint != "" {
			fix("%s", hint)
		}
	}
	head("System")
	check(osx.Online(), "Internet", map[bool]string{true: "reachable", false: "no connection"}[osx.Online()], "check Wi-Fi; Landline keeps events and retries by itself")
	if st, err := store.Open(); err == nil {
		hasCodex := st.Agent("codex") != nil
		st.DB.Close()
		if hasCodex {
			cp := osx.CodexPath()
			check(cp != "", "Codex CLI", firstNonEmpty(cp, "not found"), "install Codex, then: landline setup")
			if cp != "" {
				in, detail := codex.LoggedIn()
				check(in, "Codex sign-in", detail, "codex login")
			}
		}
	}
	head("Service")
	up := daemonUp()
	check(up, "Daemon", map[bool]string{true: "answering on " + addr(), false: "not answering on " + addr()}[up], "landline setup   (log: "+logPath()+")")
	if osx.AgentInstalled() {
		ok("Start at login: installed (%s)", osx.Label)
	} else {
		warn("Start at login: not installed. After a reboot Landline will not run")
		fix("landline setup --start-at-login")
	}
	s, err := store.Open()
	if err != nil {
		check(false, "Data folder", err.Error(), "check permissions on "+store.Home())
		os.Exit(1)
	}
	defer s.DB.Close()
	head("Sources")
	if up {
		var src struct {
			Available []struct {
				Type, Detail string
				OK, Enabled  bool
			} `json:"available"`
		}
		call("GET", "/v1/sources", nil, &src)
		for _, a := range src.Available {
			switch {
			case a.Enabled && a.Type != "whatsapp":
				self, _ := os.Executable()
				hint := "System Settings → Privacy & Security → Full Disk Access: turn on your terminal app, then run this again"
				if osx.AgentInstalled() {
					hint = "System Settings → Privacy & Security → Full Disk Access → + → " + self + " (Landline runs by itself at login and needs its own grant). Then: landline setup"
				}
				check(a.OK, a.Type, a.Detail, hint)
			case a.Enabled:
				check(a.OK, a.Type, a.Detail, "landline whatsapp link")
			case a.OK:
				warn("%s: off, and a read works. Turn it on: landline sources enable %s", a.Type, a.Type)
			}
		}
		var st struct {
			Sources []struct{ Type, Account, State, Detail string } `json:"sources"`
			Ingress struct{ URL, State, Detail string }             `json:"ingress"`
			Paused  bool                                            `json:"paused"`
			Dup     map[string][]string                             `json:"duplicate_wakes"`
			WriteEr int64                                           `json:"write_errors"`
		}
		call("GET", "/v1/status", nil, &st)
		check(st.WriteEr == 0, "Database writes", map[bool]string{true: "none failed", false: fmt.Sprintf("%d failed since the start", st.WriteEr)}[st.WriteEr == 0], "check free disk space and "+logPath())
		for _, x := range st.Sources {
			if x.Type == "imessage" || x.Type == "calls" {
				check(x.State == "ok", x.Type+" live watch", firstNonEmpty(x.Detail, x.State), "landline logs --level error")
			}
		}
		head("Public address")
		switch st.Ingress.State {
		case "ok":
			ok("%s", st.Ingress.URL)
		case "off", "":
			say("        local only. Cloud agents need: landline ingress")
		default:
			check(false, "Tunnel", st.Ingress.Detail, "landline ingress")
		}
		if st.Paused {
			warn("Landline is paused. Undo: landline resume")
		}
		for b, ids := range st.Dup {
			warn("%s messages wake %s: each acts on the same message. Fix: turn %s off for one of them: landline agents permissions <id>", b, strings.Join(ids, " and "), b)
		}
	}
	head("Email")
	var accounts []string
	s.GetJSON("email.accounts", &accounts)
	var gmails []string
	s.GetJSON("gmail.accounts", &gmails)
	if len(accounts) == 0 && len(gmails) == 0 {
		warn("no email account. Add one with: landline setup --email you@example.com")
	}
	for _, a := range gmails { // the Gmail API route
		var cfg gmailapi.Config
		if !s.GetJSON("gmail."+a+".config", &cfg) {
			check(false, a, "Gmail API settings are missing", "landline email gmail-setup --email "+a)
			continue
		}
		again := "landline email gmail-setup --email " + a + " --project " + cfg.Project + " --client-json <file>"
		_, e1 := osx.GetSecret("gmail:" + a + ":refresh")
		_, e2 := osx.GetSecret("gmail:" + a + ":client_secret")
		check(e1 == nil && e2 == nil, a+" Google sign-in", map[bool]string{true: "in the Keychain", false: "missing from the Keychain"}[e1 == nil && e2 == nil], again)
		h := map[string]string{}
		s.GetJSON("gmail."+a+".health", &h)
		if up {
			check(h["state"] == "ok", a+" Gmail API", firstNonEmpty(h["detail"], "not started"), firstNonEmpty(h["fix"], "landline logs --level error"))
		}
		failed += gmailNotes(s, a, false)
	}
	for _, a := range accounts {
		var cfg imapsrc.Config
		s.GetJSON("imap."+a+".config", &cfg)
		pw, err := osx.GetSecret("imap:" + a)
		if err != nil {
			check(false, a, "password missing from the Keychain", "landline setup --email "+a)
			continue
		}
		n, err := imapsrc.Check(cfg, pw)
		check(err == nil, a, map[bool]string{true: fmt.Sprintf("sign-in works, %d messages in the inbox", n), false: fmt.Sprint(err)}[err == nil], "landline setup --email "+a+"   (new app password)")
		h := map[string]string{}
		s.GetJSON("imap."+a+".health", &h)
		if up {
			check(h["state"] == "ok", a+" live connection", firstNonEmpty(h["detail"], "not started"), "landline logs --level error")
		}
	}
	head("Agents")
	for _, a := range s.Agents() {
		if a.Kind == "cloud" {
			ok("%s: connected by OAuth (%s)", a.Name, a.Scopes)
			continue
		}
		_, terr := osx.GetSecret("agent:" + a.ID)
		check(terr == nil, a.Name+" token", map[bool]string{true: "in the Keychain", false: "missing"}[terr == nil], "landline agents rotate "+a.ID)
		if a.Kind == "codex" || a.Kind == "claude-code" || a.Kind == "antigravity" {
			check(a.Config["thread_id"] != "", a.Name+" inbox thread", firstNonEmpty(a.Config["thread_id"], "none"), "landline agents add "+a.Kind)
		}
		if a.Kind == "claude-code" {
			check(claudecode.Path() != "", "Claude Code CLI", firstNonEmpty(claudecode.Path(), "not found"), "install Claude Code")
		}
		if a.Kind == "antigravity" {
			check(antigravity.Path() != "", "Antigravity CLI", firstNonEmpty(antigravity.Path(), "not found"), "install Antigravity CLI (`agy`)")
		}
	}
	if len(s.Agents()) == 0 {
		warn("no agent connected. Run: landline agents add")
	}
	head("Delivery")
	problems := s.BatchesInState("failed", "stalled")
	check(len(problems) == 0, "Batches", map[bool]string{true: "none failed or stalled", false: fmt.Sprintf("%d failed or stalled", len(problems))}[len(problems) == 0], "landline status; landline logs --level error")
	for _, b := range problems {
		say("        %s %s: %s", b.ID, b.State, firstNonEmpty(b.LastError, "delivered, never acknowledged"))
	}
	errs := s.Logs(0, 5, "error")
	if len(errs) > 0 {
		head("Last errors")
		for _, l := range errs {
			say("  %s  %s: %s %s", ts(l.At), l.Area, l.Msg, l.Data)
		}
	}
	if failed > 0 {
		say("\n%d check(s) failed.", failed)
		os.Exit(1)
	}
	say("\nAll checks passed.")
}

func logs(args []string) {
	fs := flag.NewFlagSet("logs", flag.ExitOnError)
	follow := fs.Bool("f", false, "follow")
	level := fs.String("level", "", "only this level: info, warn or error")
	fs.Parse(args)
	s, err := store.Open()
	if err != nil {
		say("%v", err)
		os.Exit(1)
	}
	defer s.DB.Close()
	var after int64
	for {
		for _, l := range s.Logs(after, 200, *level) {
			fmt.Printf("%s  %-5s %-9s %s %s\n", ts(l.At), l.Level, l.Area, l.Msg, l.Data)
			after = l.ID
		}
		if !*follow {
			return
		}
		time.Sleep(time.Second)
	}
}

func events(args []string) {
	if len(args) == 0 {
		say("usage: landline events tail | landline events publish --source S --kind K --text T [--actor A] [--subject S] [--bucket B]")
		os.Exit(2)
	}
	switch args[0] {
	case "tail":
		var st struct {
			MaxSeq int64 `json:"max_seq"`
		}
		if err := call("GET", "/v1/status", nil, &st); err != nil {
			say("%v", err)
			fix("landline setup")
			os.Exit(4)
		}
		say("Ready. Waiting for events (Ctrl-C to stop).")
		cursor := st.MaxSeq
		for {
			var out struct {
				Events []store.Event `json:"events"`
				Next   int64         `json:"next_cursor"`
			}
			if call("GET", fmt.Sprintf("/v1/events?cursor=%d", cursor), nil, &out) == nil {
				for _, e := range out.Events {
					fmt.Printf("%s  %-8s %-10s %-10s %s  %s\n", ts(e.At), e.Source, e.Kind, e.Bucket, e.Actor, oneLine(firstNonEmpty(e.Subject, e.Text), 60))
				}
				cursor = out.Next
			}
			time.Sleep(time.Second)
		}
	case "publish":
		fs := flag.NewFlagSet("publish", flag.ExitOnError)
		src := fs.String("source", "manual", "who produced the event")
		kind := fs.String("kind", "message", "event kind")
		text := fs.String("text", "", "event text")
		actor := fs.String("actor", "", "sender")
		subject := fs.String("subject", "", "subject")
		bucket := fs.String("bucket", "", "bucket; classified by rule when empty")
		key := fs.String("key", "", "idempotency key")
		idemKey := fs.String("idempotency-key", "", "idempotency key (alias for --key)")
		fs.Parse(args[1:])
		var res map[string]any
		if err := call("POST", "/v1/events", map[string]any{"source": *src, "kind": *kind, "text": *text, "actor": *actor, "subject": *subject, "bucket": *bucket, "idempotency_key": firstNonEmpty(*idemKey, *key)}, &res); err != nil {
			say("%v", err)
			os.Exit(1)
		}
		b, _ := json.Marshal(res)
		fmt.Println(string(b))
	default:
		say("unknown subcommand %q", args[0])
		os.Exit(2)
	}
}

// ts shortens a timestamp for display and never fails on a short value.
func ts(v string) string {
	if len(v) >= 19 {
		return v[:19]
	}
	return v
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return store.Clip(s, n) + "…"
	}
	return s
}

// reset removes everything Landline created on this Mac and in the agent programs it was added to, checks
// each removal, and prints what is left for the user (links and cleanup messages). It is also the clean slate
// for tests. The running service does the work (POST /v1/reset); without a service this command does it.
func reset(args []string) {
	fs := flag.NewFlagSet("reset", flag.ExitOnError)
	yes := fs.Bool("yes", false, "do not ask")
	asJSON := fs.Bool("json", false, `print {"receipts":[...],"steps":[...]} and nothing else on stdout`)
	fs.Parse(args)
	say("This removes:")
	say("  - every agent: its tokens, its event subscriptions, and Landline's MCP entry and skill in the agent's own program")
	say("  - the Gmail watches and their Pub/Sub subscriptions, and the WhatsApp link (the device leaves your phone's list)")
	say("  - the tunnel or tailscale serve/funnel, the Landline service and its start-at-login entry")
	say("  - Landline's Keychain items and all saved events and logs in %s", store.Home())
	say("It does not change your mailbox or your messages. For cloud agents it prints the page or the message that finishes the removal.")
	if !*yes && !confirm("Remove all of it?", false) {
		say("Nothing was removed.")
		return
	}
	home := store.Home()
	var pid int
	if b, err := os.ReadFile(filepath.Join(home, "daemon.pid")); err == nil {
		fmt.Sscan(string(b), &pid)
	}
	owned := osx.AgentOwned() // read now: the reset deletes the file that says so
	var out api.ResetResult
	if daemonUp() {
		say("  Removing (this can take a minute: each agent program is asked to remove and then list its entries)...")
		if err := callT(15*time.Minute, "POST", "/v1/reset", map[string]string{"confirm": "reset"}, &out); err != nil {
			bad("the reset did not finish: %v", err)
			fix("landline doctor     (then run `landline reset` again; it is safe to repeat)")
			os.Exit(1)
		}
		for i := 0; i < 50 && daemonUp(); i++ { // the service stops itself after its answer
			time.Sleep(100 * time.Millisecond)
		}
	} else if s, err := store.Open(); err == nil {
		srv := &api.Server{S: s}
		if _, err := os.Stat(filepath.Join(home, "whatsapp.db")); err == nil { // unlink the phone without the service
			if c, err := wa.New(home, func(*store.Event) (bool, error) { return false, nil }, nil); err == nil {
				srv.WA = c
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		out = srv.Reset(ctx)
		cancel()
		if srv.WA != nil {
			srv.WA.Close()
		}
		s.DB.Close()
	} else {
		bad("the data folder could not be opened: %v", err)
		fix("check the folder %s, then run `landline reset` again", home)
		os.Exit(1)
	}
	// The last sweep, after the service has stopped: nothing of this instance may be left.
	if owned {
		osx.UninstallAgent()
	}
	if pid > 1 && syscall.Kill(pid, 0) == nil {
		syscall.Kill(pid, syscall.SIGTERM)
	}
	for i := 0; i < 50 && daemonUp(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	osx.DeleteAllSecrets()
	if api.SafeToRemove(home) {
		os.RemoveAll(home)
	}
	_, statErr := os.Stat(home)
	up, secrets, plist := daemonUp(), osx.SecretsLeft(), owned && osx.AgentInstalled()
	final := agents.Step{Step: "final check", OK: !up && !secrets && !plist && os.IsNotExist(statErr),
		Detail: "verified after the service stopped: nothing answers on " + addr() + ", 0 Keychain items, no start-at-login file, no data folder"}
	if !final.OK {
		left := []string{}
		if up {
			left = append(left, "a service still answers on "+addr()+" (stop it: pkill -f 'landline serve')")
		}
		if secrets {
			left = append(left, "Keychain items of the service "+osx.Service()+" (delete them in Keychain Access)")
		}
		if plist {
			left = append(left, osx.AgentFile()+" (delete the file)")
		}
		if !os.IsNotExist(statErr) {
			left = append(left, "the folder "+home+" (delete it: rm -rf '"+home+"')")
		}
		final.Detail = "still there: " + strings.Join(left, "; ")
	}
	out.Steps = append(out.Steps, final)
	if *asJSON {
		printJSON(map[string]any{"receipts": out.Receipts, "steps": out.Steps})
	} else {
		for _, rc := range out.Receipts {
			printReceipt(rc)
		}
		head("Landline on this Mac")
		for _, st := range out.Steps {
			if st.OK {
				ok("%s: %s", st.Step, st.Detail)
			} else {
				bad("%s: %s", st.Step, st.Detail)
			}
		}
		say("\n  To remove Landline from your Google account as well: %s", api.GooglePermissionsURL)
	}
	if !final.OK {
		os.Exit(1)
	}
}

func agyBridgeCmd(args []string) {
	if len(args) == 0 {
		if err := antigravity.ServeBridge(); err != nil {
			say("agy-bridge failed: %v", err)
			os.Exit(1)
		}
		return
	}
	switch args[0] {
	case "status":
		st := antigravity.GetBridgeStatus()
		if contains(args, "--json") {
			json.NewEncoder(os.Stdout).Encode(st)
			return
		}
		say("Antigravity app installed: %v", st.AppInstalled)
		say("Sidecar registered:        %v (%s)", st.Registered, st.ConfigPath)
		say("Bridge reachable:          %v %s (create=%v)", st.Reachable, st.URL, st.CanCreate)
	case "install":
		selfBin, err := os.Executable()
		if err != nil {
			bad("cannot locate landline binary: %v", err)
			os.Exit(1)
		}
		if err := antigravity.InstallBridge(selfBin); err != nil {
			bad("%v", err)
			os.Exit(1)
		}
		ok("registered landline-agy-bridge (sidecar.json + ~/.gemini/config/config.json)")
		say("  Restart Antigravity once so it starts the sidecar.")
	case "uninstall":
		if err := antigravity.UninstallBridge(); err != nil {
			bad("%v", err)
			os.Exit(1)
		}
		ok("removed landline-agy-bridge from ~/.gemini/config/config.json")
	default:
		say("usage: landline agy-bridge [install | uninstall | status]")
		os.Exit(2)
	}
}

func updateCmd(args []string) {
	checkOnly := false
	autoFlag := ""
	for _, a := range args {
		switch a {
		case "--check", "check", "status":
			checkOnly = true
		case "--auto-on":
			autoFlag = "on"
		case "--auto-off":
			autoFlag = "off"
		}
	}
	if autoFlag != "" {
		on := autoFlag == "on"
		var resp struct {
			Status updater.Status `json:"status"`
		}
		if err := call("POST", "/v1/update/config", map[string]any{"auto_update": on}, &resp); err != nil {
			bad("%v", err)
			os.Exit(1)
		}
		ok("automatic updates: %v", resp.Status.AutoUpdate)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	mgr := updater.New(nil, api.Version, api.BuildCommit, api.BuildTime)
	st, err := mgr.Check(ctx)
	if err != nil {
		bad("update check failed: %v", err)
		os.Exit(1)
	}
	say("  installed: %s (%s)", st.CurrentVersion, firstNonEmpty(st.CurrentCommit, "dev"))
	if st.Latest != nil {
		say("  latest:    %s (%s)", st.Latest.Version, st.Latest.Commit)
	}
	if !st.UpdateAvailable {
		ok("Landline is up to date (%s)", st.UpdateReason)
		return
	}
	if checkOnly {
		ok("update available: %s", st.UpdateReason)
		say("  Run `landline update` to install.")
		return
	}
	say("  downloading and verifying update...")
	if _, err := mgr.Install(ctx, ""); err != nil {
		bad("update failed: %v", err)
		fix("download the latest Landline.dmg from GitHub Releases if automatic replacement failed")
		os.Exit(1)
	}
	ok("update installed; restarting Landline")
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

const usage = `landline: real-time texts, calls, email and contacts for your AI agents

  landline setup      guided setup; safe to run again
  landline status     what is running and what was delivered   (--json)
  landline doctor     check everything and show the fix for each problem

  landline agents     list | add <kind> | remove | permissions | install | uninstall | send <id> off|allow | scopes | rotate
  landline inbox      show or set the single Primary Inbox agent   (set <id>)
  landline sources    list | enable <type> | disable <type> | recover --email <address>
  landline whatsapp   link | unlink | status
  landline email      gmail-setup | remove --email <address>
  landline permissions  macOS permissions: status | open <pane> | reset <service>
  landline retention  how long data is kept   (--days N, 0 keeps everything)
  landline ingress    public address for cloud agents: tailscale | cloudflare | ngrok | off
  landline gate       optional decision model that can skip a wake
  landline pause      kill switch: stop outside access and sends   (landline resume)

  landline events     tail | publish
  landline sends      what agents sent as you
  landline logs       debug log   (-f, --level error)
  landline skill      print the skill file for paste-in agents   (--install codex|claude|gemini)
  landline telemetry  inspect or toggle local telemetry   (on | off)
  landline update     check or install the latest Landline.app   (--check | --auto-on | --auto-off)
  landline agy-bridge Antigravity App sidecar bridge   (install | uninstall | status)
  landline open       open the dashboard in a browser
  landline reset      remove everything Landline created
  landline serve      run the service in the foreground
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	args := os.Args[2:]
	switch os.Args[1] {
	case "serve":
		serve()
	case "setup":
		setup(args)
	case "status":
		status(args)
	case "doctor":
		doctor()
	case "logs":
		logs(args)
	case "events":
		events(args)
	case "reset":
		reset(args)
	case "agents":
		agentsCmd(args)
	case "inbox":
		inboxCmd(args)
	case "sources":
		sourcesCmd(args)
	case "whatsapp":
		whatsappCmd(args)
	case "email":
		emailCmd(args)
	case "ingress":
		ingressCmd(args)
	case "gate":
		gateCmd(args)
	case "browser-gate":
		browserGateCmd(args)
	case "lifeline", "cases":
		casesCmd(args)
	case "permissions":
		permissionsCmd(args)
	case "retention":
		retentionCmd(args)
	case "pause":
		pauseCmd(true)
	case "resume":
		pauseCmd(false)
	case "sends":
		sendsCmd()
	case "skill":
		skillCmd(args)
	case "telemetry":
		telemetryCmd(args)
	case "update":
		updateCmd(args)
	case "agy-bridge":
		agyBridgeCmd(args)
	case "mcp":
		mcpStdio(args)
	case "open":
		if err := startDaemon(); err != nil {
			say("%v", err)
			os.Exit(4)
		}
		if len(args) == 0 || args[0] != "--no-browser" {
			// The URL carries a one-time code, not the admin token: process arguments are visible to other programs.
			var l struct{ Code string }
			if err := call("POST", "/v1/launch", nil, &l); err != nil {
				say("%v", err)
				os.Exit(4)
			}
			exec.Command("open", "http://"+addr()+"/#launch="+l.Code).Run()
		}
	case "launch-code": // used by Landline.app: prints a one-time dashboard code on stdout
		if err := startDaemon(); err != nil {
			os.Exit(4)
		}
		var l struct{ Code string }
		if err := call("POST", "/v1/launch", nil, &l); err != nil {
			os.Exit(4)
		}
		fmt.Println(l.Code)
	case "version", "--version", "-v":
		if api.BuildCommit != "" && api.BuildCommit != "dev" {
			c := api.BuildCommit
			if len(c) > 7 {
				c = c[:7]
			}
			fmt.Printf("landline %s (%s)\n", api.Version, c)
		} else {
			fmt.Println("landline", api.Version)
		}
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		say("unknown command %q\n", os.Args[1])
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}

func inboxCmd(args []string) {
	if err := startDaemon(); err != nil {
		say("%v", err)
		os.Exit(4)
	}
	var out struct {
		InboxAgent       string   `json:"inbox_agent"`
		Explicit         bool     `json:"explicit"`
		RecommendedKinds []string `json:"recommended_kinds"`
	}
	if len(args) >= 2 && args[0] == "set" {
		target := args[1]
		if err := call("POST", "/v1/inbox", map[string]string{"agent_id": target}, &out); err != nil {
			say("%v", err)
			os.Exit(1)
		}
		if out.InboxAgent == "" {
			fmt.Println("Primary Inbox: none (connect an agent first)")
		} else {
			mode := "auto"
			if out.Explicit {
				mode = "selected"
			}
			fmt.Printf("Primary Inbox: %s (%s)\n", out.InboxAgent, mode)
		}
		return
	}
	if len(args) == 0 || args[0] == "get" || args[0] == "show" {
		if err := call("GET", "/v1/inbox", nil, &out); err != nil {
			say("%v", err)
			os.Exit(1)
		}
		if out.InboxAgent == "" {
			fmt.Printf("Primary Inbox: none (recommended: %s)\n", strings.Join(out.RecommendedKinds, ", "))
		} else {
			mode := "auto"
			if out.Explicit {
				mode = "selected"
			}
			fmt.Printf("Primary Inbox: %s (%s)\n", out.InboxAgent, mode)
		}
		return
	}
	say("usage: landline inbox [set <agent-id|auto>]\n")
	os.Exit(2)
}

// transcribeVoicemailAudio converts macOS carrier voicemail audio (.amr/.caf) to m4a if needed
// and transcribes it using Landline's configured STT provider when Apple has no transcript yet.
func transcribeVoicemailAudio(vmgr *voice.Manager, audioPath string) string {
	cfg := vmgr.Config()
	eff := voice.EffectiveProvider(cfg.Provider)
	if eff == "" || eff == "apple-on-device" {
		return ""
	}
	readPath := audioPath
	mimeType := "audio/mp4"
	ext := strings.ToLower(filepath.Ext(audioPath))
	switch ext {
	case ".amr", ".caf", ".mov":
		tmp, err := os.CreateTemp("", "landline-vm-*.m4a")
		if err != nil {
			return ""
		}
		tmpPath := tmp.Name()
		tmp.Close()
		defer os.Remove(tmpPath)
		cctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err = exec.CommandContext(cctx, "/usr/bin/afconvert", "-f", "m4af", "-d", "aac", audioPath, tmpPath).Run()
		cancel()
		if err != nil {
			return ""
		}
		readPath = tmpPath
	case ".wav":
		mimeType = "audio/wav"
	case ".mp3":
		mimeType = "audio/mpeg"
	}
	data, err := os.ReadFile(readPath)
	if err != nil || len(data) == 0 || len(data) > 24<<20 {
		return ""
	}
	vocab := vmgr.Vocab()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	txt, _, _, err := voice.Transcribe(ctx, voice.TranscribeRequest{
		Provider:    cfg.Provider,
		Audio:       data,
		Filename:    filepath.Base(readPath),
		MimeType:    mimeType,
		Terms:       vmgr.TermStrings(80),
		Corrections: vocab.Corrections,
	})
	if err != nil || strings.TrimSpace(txt) == "" {
		return ""
	}
	cleaned, _ := vmgr.ApplyCorrections(txt)
	return strings.TrimSpace(cleaned)
}
