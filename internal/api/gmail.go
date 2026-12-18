package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/mail"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/delty/landline/internal/core"
	"github.com/delty/landline/internal/gmailapi"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

// gmailExt is the Gmail API state of one Server: the webhook's own rate bucket, the hook that starts a source,
// and the setups that run now.
type gmailExt struct {
	hook     rateWindow // requests to /webhooks/gmail/ from outside; see guard
	mu       sync.Mutex
	start    func(cfg gmailapi.Config)
	jobs     map[string]*gmailJob // by lowercase address
	jobsByID map[string]*gmailJob // by explicit job_id
	never    chan struct{}        // the stop channel of sources started here; the daemon's exit ends them
}

var gmailExts sync.Map // *Server → *gmailExt

func (s *Server) gmailExt() *gmailExt {
	if v, ok := gmailExts.Load(s); ok {
		return v.(*gmailExt)
	}
	v, _ := gmailExts.LoadOrStore(s, &gmailExt{jobs: map[string]*gmailJob{}, jobsByID: map[string]*gmailJob{}, never: make(chan struct{})})
	return v.(*gmailExt)
}

func (x *gmailExt) removeJobByEmail(email string) {
	key := strings.ToLower(strings.TrimSpace(email))
	x.mu.Lock()
	if j := x.jobs[key]; j != nil {
		j.cancel()
		delete(x.jobs, key)
		delete(x.jobsByID, j.id)
	}
	x.mu.Unlock()
}

// StopGmailJobs cancels any running guided Gmail setup jobs and waits for them to finish.
func (s *Server) StopGmailJobs() {
	v, ok := gmailExts.LoadAndDelete(s)
	if !ok {
		return
	}
	x := v.(*gmailExt)
	x.mu.Lock()
	jobs := make([]*gmailJob, 0, len(x.jobsByID))
	for _, j := range x.jobsByID {
		jobs = append(jobs, j)
	}
	x.mu.Unlock()
	for _, j := range jobs {
		j.cancel()
	}
	for _, j := range jobs {
		if j.done != nil {
			select {
			case <-j.done:
			case <-time.After(5 * time.Second):
			}
		}
	}
}

// SetStartGmail sets the function that starts the source of a mailbox that setup just saved, so serve() can
// start it exactly as it starts the saved mailboxes at boot. Without it the server starts the source itself
// with the same settings.
func (s *Server) SetStartGmail(f func(cfg gmailapi.Config)) {
	x := s.gmailExt()
	x.mu.Lock()
	x.start = f
	x.mu.Unlock()
}

func gmailSecrets() gmailapi.Secrets {
	return gmailapi.Secrets{Get: osx.GetSecret, Set: osx.SetSecret, Delete: osx.DeleteSecret}
}

// startGmail starts watching a saved mailbox without a restart. A source that already runs for the mailbox
// (setup ran again, for example to change the mode) is replaced by the new one.
func (s *Server) startGmail(cfg gmailapi.Config) {
	x := s.gmailExt()
	x.mu.Lock()
	f := x.start
	x.mu.Unlock()
	if f != nil {
		f(cfg)
		return
	}
	src := &gmailapi.Source{Cfg: cfg, Sec: gmailSecrets(), Publish: s.P.Publish, SetKV: s.S.Set, GetKV: s.S.Get,
		Log: func(level, msg string, data any) { s.S.Log(level, "gmail", msg, data) }}
	go src.Run(x.never)
}

// gmailPush is POST /webhooks/gmail/<hash>: the endpoint of a Pub/Sub push subscription for one Gmail mailbox.
// It is open to the internet, so the request must carry Google's signed token for exactly this address.
// The new mail is in the store before the 204 goes out; a failed sync answers 500 and Pub/Sub sends again.
// While Landline is paused, guard answers 503 first, so nothing is saved and no agent wakes.
//
// The mailbox is looked up among the running sources first, so a mailbox that was added or changed from the
// dashboard works without a restart. The hooks from serve() cover the sources it started at boot; a mailbox
// that was removed since then has no saved settings and is not found.
func (s *Server) gmailPush(w http.ResponseWriter, r *http.Request) {
	lookup := func(hash string) (string, string, string, bool) {
		if src := gmailapi.RunningPush(hash); src != nil {
			return src.Cfg.Email, src.Cfg.PushEndpoint, src.Cfg.PushSA, true
		}
		if s.GmailPush == nil || s.GmailSync == nil {
			return "", "", "", false
		}
		email, aud, sa, ok := s.GmailPush(hash)
		if ok && s.S.Get("gmail."+email+".config") == "" {
			ok = false
		}
		return email, aud, sa, ok
	}
	sync := func(email string) error {
		if src := gmailapi.Running(email); src != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second) // under the 60-second ack deadline of the subscription
			defer cancel()
			return src.Sync(ctx)
		}
		if s.GmailSync == nil {
			return errors.New("no Gmail API mailbox " + email)
		}
		return s.GmailSync(email)
	}
	gmailapi.PushHandler(lookup, sync).ServeHTTP(w, r)
}

// ---- admin API ----

var (
	onGcloudOnce      sync.Once
	activeGmailServer atomic.Pointer[Server]
)

// gmailRoutes registers the Gmail API endpoints. Admin token only; guard hides every /v1/gmail path from outside.
func (s *Server) gmailRoutes(mux *http.ServeMux) {
	// Every Google Cloud command goes to the log (Debug tab): what ran, how long, and why it failed.
	// Install the hook once and swap the active server atomically to prevent data races across Server instances.
	activeGmailServer.Store(s)
	onGcloudOnce.Do(func() {
		gmailapi.OnGcloud = func(args []string, took time.Duration, failure string) {
			srv := activeGmailServer.Load()
			if srv == nil || srv.S == nil {
				return
			}
			level, data := "info", map[string]any{"ms": took.Milliseconds()}
			if failure != "" {
				level, data["error"] = "warn", failure
			}
			srv.S.Log(level, "gcloud", strings.Join(args, " "), data)
		}
	})
	mux.HandleFunc("/v1/gmail", s.admin(s.gmailRoot))
	mux.HandleFunc("/v1/gmail/setup", s.admin(s.gmailSetup))
	// The state of the Google Cloud CLI on this Mac. It starts no process: the dashboard asks every few seconds.
	mux.HandleFunc("/v1/gmail/gcloud", s.admin(func(w http.ResponseWriter, r *http.Request) {
		st := gmailapi.GcloudStatus()
		writeJSON(w, 200, map[string]any{"installed": st.Installed, "signed_in": st.SignedIn, "account": st.Account, "config": st.Config, "detail": st.Detail,
			"install_command": st.Install, "login_command": st.Login, "project": s.S.Get(gmailProjectKey), "client_ready": s.S.Get(gmailClientKey) != "",
			"app_pages_url": os.Getenv("LANDLINE_APP_PAGES_URL")})
	}))
	mux.HandleFunc("/v1/gmail/recover", s.admin(s.gmailRecover))
}

// gmailProjectKey holds the Google Cloud project of this Landline: every mailbox uses it unless another is named.
const gmailProjectKey = "gmail.project"

// The Desktop OAuth client of that project: the id in the store, the secret in the Keychain.
const gmailClientKey, gmailClientSecretKey = "gmail.client_id", "gmail:setup:client_secret"

func stepViews(steps []gmailapi.Step) []map[string]any {
	out := []map[string]any{}
	for _, st := range steps {
		out = append(out, map[string]any{"ok": st.OK, "name": st.Name, "detail": st.Detail, "fix": st.Fix})
	}
	return out
}

// gmailAccounts is the state of every Gmail API mailbox, as the dashboard and "landline status" show it.
func (s *Server) gmailAccounts() []map[string]any {
	out := []map[string]any{}
	var list []string
	s.S.GetJSON("gmail.accounts", &list)
	pub := s.S.Get("ingress.url")
	published := map[string]bool{} // OAuth clients that one sign-in has proved to be published: true for every mailbox of that client
	for _, email := range list {
		var cfg gmailapi.Config
		if s.S.GetJSON("gmail."+email+".config", &cfg); s.S.Get("gmail."+email+".token_ends") == "never" {
			published[cfg.ClientID] = true
		}
	}
	for _, email := range list {
		var cfg gmailapi.Config
		s.S.GetJSON("gmail."+email+".config", &cfg)
		h := map[string]string{}
		s.S.GetJSON("gmail."+email+".health", &h)
		mode := "pull"
		again := "set it up again in the dashboard (Sources → Email), or run: landline email gmail-setup --email " + email + " --project " + cfg.Project + " --client-json <file>"
		warnings := []map[string]any{}
		warn := func(text, fix string) { warnings = append(warnings, map[string]any{"text": text, "fix": fix}) }
		if cfg.PushEndpoint != "" {
			mode = "push"
			again += " --push"
			if pub == "" || !strings.HasPrefix(cfg.PushEndpoint, strings.TrimRight(pub, "/")+"/") {
				warn("the push address is not the current public address ("+firstNonEmpty(pub, "none is on")+")", "Turn on the public address, then "+again)
			}
		}
		if exp, err := time.Parse(time.RFC3339, h["watch_expiration"]); err == nil {
			switch {
			case time.Now().After(exp):
				warn("the Gmail watch has expired: Google sends no notifications", "landline doctor shows why the renewal fails; then "+again)
			case time.Until(exp) < 48*time.Hour: // renewed every 24 hours, so this means renewals are failing
				warn("the Gmail watch ends soon and was not renewed today", "landline doctor shows why the renewal fails")
			}
		}
		// Google ends a sign-in after 7 days while the OAuth app is in Testing, and no API tells whether it is.
		publish := "Publish the app at https://console.cloud.google.com/auth/audience?project=" + cfg.Project + " then " + again
		ends := s.S.Get("gmail." + email + ".token_ends") // known from Google's reply at the sign-in: a time, or "never"
		if t, err := time.Parse(time.RFC3339, ends); err == nil {
			warn("the OAuth app is in Testing, so Google ends this sign-in on "+t.Local().Format("2 January")+". Mail stops then", publish)
		} else if made, err := time.Parse(time.RFC3339, s.S.Get("gmail."+email+".token_created")); err == nil && ends == "" && !published[cfg.ClientID] {
			if age := time.Since(made); age >= 6*24*time.Hour && age < 8*24*time.Hour {
				warn("the sign-in is "+strconv.Itoa(int(age.Hours()/24))+" days old. If the OAuth app is still in Testing, Google ends this sign-in at 7 days",
					"Publish the app at https://console.cloud.google.com/auth/audience?project="+cfg.Project+" then "+again)
			}
		}
		if mode == "pull" && gmailapi.Workspace(email) {
			warn("this is a Google Workspace mailbox in pull mode. A Workspace ends that sign-in after some hours", "Remove the mailbox, then add it again. Landline then uses a public address, and the sign-in stays valid")
		}
		state := firstNonEmpty(h["state"], "starting")
		out = append(out, map[string]any{"email": email, "state": state, "detail": h["detail"], "fix": h["fix"], "at": h["at"], "mode": mode,
			"project": cfg.Project, "subscription": cfg.Subscription, "push_endpoint": cfg.PushEndpoint, "watch_expiration": h["watch_expiration"],
			"needs_recovery": state == "needs_recovery" || s.S.Get("gmail."+email+".needs_recovery") != "", "warnings": warnings})
	}
	return out
}

// gmailRoot is GET /v1/gmail (the mailboxes, gcloud on this Mac, and the public address) and
// DELETE /v1/gmail?email=… (the same steps as "landline email remove").
func (s *Server) gmailRoot(w http.ResponseWriter, r *http.Request) {
	x := s.gmailExt()
	switch r.Method {
	case http.MethodGet:
		ing := map[string]string{}
		s.S.GetJSON("ingress.health", &ing)
		pub := s.S.Get("ingress.url")
		out := map[string]any{"accounts": s.gmailAccounts(), "public_url": pub,
			"ingress":        map[string]any{"url": pub, "state": firstNonEmpty(ing["state"], "off"), "detail": ing["detail"]},
			"push_available": strings.HasPrefix(pub, "https://")}
		setups := []map[string]any{}
		x.mu.Lock()
		for _, j := range x.jobsByID {
			setups = append(setups, j.view())
		}
		x.mu.Unlock()
		out["setups"] = setups
		if r.URL.Query().Get("gcloud") != "0" { // a read of the gcloud configuration; it starts a process, so a poll can leave it out
			out["gcloud"] = stepViews(gmailapi.Detect())
		}
		writeJSON(w, 200, out)
	case http.MethodDelete:
		email := strings.TrimSpace(r.URL.Query().Get("email"))
		project := strings.TrimSpace(r.URL.Query().Get("project"))
		if email == "" {
			fail(w, 400, "the email address is missing", "DELETE /v1/gmail?email=<address>")
			return
		}
		if s.S.Get("gmail."+email+".config") == "" && project == "" {
			fail(w, 404, "no Gmail API mailbox "+email, "GET /v1/gmail lists the mailboxes. For a mailbox whose settings are gone, add &project=<id>")
			return
		}
		x.removeJobByEmail(email)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		steps := gmailapi.RemoveAccount(ctx, s.S, gmailSecrets(), email, project)
		s.S.Log("info", "gmail", "mailbox removed", map[string]any{"account": email})
		writeJSON(w, 200, map[string]any{"ok": true, "email": email, "steps": stepViews(steps)})
	default:
		fail(w, 405, "use GET or DELETE", "")
	}
}

// gmailRecover is POST /v1/gmail/recover {email}: the explicit step after Gmail dropped the history behind the
// saved position. The mailbox continues from now; the running source picks that up within 10 seconds.
func (s *Server) gmailRecover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	email := strings.TrimSpace(body(r)["email"])
	var cfg gmailapi.Config
	if email == "" || !s.S.GetJSON("gmail."+email+".config", &cfg) || cfg.Email == "" {
		fail(w, 404, "no Gmail API mailbox "+email, "GET /v1/gmail lists the mailboxes")
		return
	}
	old := s.S.Get("gmail." + email + ".history_id")
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	id, err := gmailapi.Recover(ctx, cfg, gmailSecrets(), s.S.Set)
	if err != nil {
		fail(w, 502, err.Error(), "landline doctor")
		return
	}
	s.S.Log("warn", "gmail", "cursor moved to now on request", map[string]any{"account": email, "from": old, "to": id})
	writeJSON(w, 200, map[string]any{"ok": true, "email": email, "history_id": id, "previous_history_id": old,
		"note": "mail that arrived before now was not imported; an agent can find it with email_search"})
}

// ---- setup ----

// gmailJob is one run of the guided setup for one mailbox.
type gmailJob struct {
	mu      sync.Mutex
	id      string
	email   string
	push    bool
	auto    bool   // the caller did not choose push or pull
	state   string // provisioning | signing_in | starting | done | failed | needs_client
	steps   []gmailapi.Step
	console []gmailapi.Step // needs_client: the two steps in the Google console
	authURL string
	err     string
	done    chan struct{}
	fix     string
	warn    string // done, but one thing needs the user: the text and the page that repairs it
	warnURL string
	cancel  context.CancelFunc
	moved   chan struct{} // closed when the job leaves "provisioning"
	once    sync.Once
}

func (j *gmailJob) running() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	switch j.state {
	case "installing", "gcloud_login", "provisioning", "signing_in", "starting":
		return true
	}
	return false
}

func (j *gmailJob) view() map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := map[string]any{"job_id": j.id, "email": j.email, "workspace": gmailapi.Workspace(j.email), "mode": map[bool]string{true: "push", false: "pull"}[j.push], "state": j.state, "steps": stepViews(j.steps), "authorize_url": j.authURL, "error": j.err, "fix": j.fix}
	if j.warn != "" {
		out["warning"], out["warning_url"] = j.warn, j.warnURL
	}
	if len(j.console) > 0 {
		out["console_steps"] = stepViews(j.console)
	}
	return out
}

func (j *gmailJob) add(st gmailapi.Step) {
	j.mu.Lock()
	j.steps = append(j.steps, st)
	j.mu.Unlock()
}

func (j *gmailJob) set(state string) {
	j.mu.Lock()
	j.state = state
	if state != "signing_in" && state != "gcloud_login" {
		j.authURL = ""
	}
	j.mu.Unlock()
	if state != "provisioning" {
		j.once.Do(func() { close(j.moved) })
	}
}

func (j *gmailJob) url(state, u string) {
	j.mu.Lock()
	j.authURL = u
	j.mu.Unlock()
	j.set(state)
}

func (j *gmailJob) failed(msg, fix string) {
	j.mu.Lock()
	j.err, j.fix = msg, fix
	j.mu.Unlock()
	j.set("failed")
}

// gmailSetupSelfTest: the setup ends with a real test mail (send to itself, receive, archive). A test with a
// stand-in Google server turns it off: that server has no mail to deliver.
var gmailSetupSelfTest = true

// Timing of the setup. Variables so that a test does not wait.
var (
	gmailSetupWait  = 20 * time.Second // how long POST waits for the Google Cloud steps before it answers "provisioning"
	gmailHealthPoll = 250 * time.Millisecond
	gmailHealthWait = 30 * time.Second
)

// gmailSetup is the guided setup of one Gmail API mailbox, the same steps as "landline email gmail-setup".
//
//	POST   /v1/gmail/setup {email, project, create_project, push, client_json}   start; answers when the sign-in address is ready
//	GET    /v1/gmail/setup?email=…                                              progress
//	DELETE /v1/gmail/setup?email=…                                              stop a setup that waits for the sign-in
func (s *Server) gmailSetup(w http.ResponseWriter, r *http.Request) {
	x := s.gmailExt()
	if r.Method == http.MethodGet || r.Method == http.MethodDelete {
		jobID := strings.TrimSpace(r.URL.Query().Get("job_id"))
		emailKey := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("email")))
		x.mu.Lock()
		var j *gmailJob
		if jobID != "" {
			j = x.jobsByID[jobID]
		}
		if j == nil {
			j = x.jobs[emailKey]
		}
		x.mu.Unlock()
		if j == nil {
			fail(w, 404, "no setup has run for this mailbox since Landline started", "start one with POST /v1/gmail/setup")
			return
		}
		if r.Method == http.MethodDelete {
			j.cancel()
		}
		writeJSON(w, 200, j.view())
		return
	}
	if r.Method != http.MethodPost {
		fail(w, 405, "use GET, POST or DELETE", "")
		return
	}
	var in struct {
		Email         string `json:"email"`
		Project       string `json:"project"`
		CreateProject bool   `json:"create_project"`
		Push          *bool  `json:"push"` // left out: push for a Google Workspace mailbox, pull for a personal one
		ClientJSON    string `json:"client_json"`
	}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 256<<10))
	if json.Unmarshal(b, &in) != nil {
		fail(w, 400, "body is not valid JSON", `send {"email":"you@example.com","project":"my-project","create_project":false,"push":false,"client_json":"<the content of the OAuth client file>"}`)
		return
	}
	email := strings.TrimSpace(in.Email) // optional: without it the Google sign-in names the mailbox
	if email != "" {
		if a, err := mail.ParseAddress(email); err != nil || a.Address != email {
			fail(w, 400, "the email address is not valid", "use the address of the mailbox, for example you@example.com, or leave it out")
			return
		}
	}
	clientID, secret := "", ""
	if strings.TrimSpace(in.ClientJSON) != "" { // read it first: a wrong file should fail before anything is created
		var err error
		if clientID, secret, err = gmailapi.ClientJSON([]byte(in.ClientJSON)); err != nil {
			fail(w, 400, "the OAuth client file was not accepted: "+err.Error(), "Choose the JSON file that the Google console gives for a \"Desktop app\" OAuth client (Create credentials → OAuth client ID → Desktop app → Download JSON)")
			return
		}
		if secret == "" {
			fail(w, 400, "the OAuth client file has no client secret", "Download the JSON file again from the Google console; a Desktop app client has a client_secret")
			return
		}
	}
	opts := gmailapi.ProvisionOptions{Email: email, Project: strings.TrimSpace(in.Project), CreateProject: in.CreateProject}
	if opts.Project == "" { // no project named: the one Landline made before, or a new one. Never gcloud's active project
		opts.OwnProject = true
		if opts.Project = s.S.Get(gmailProjectKey); opts.Project == "" {
			opts.CreateProject = true
		}
	}
	push := gmailapi.Workspace(email)
	if in.Push != nil {
		push = *in.Push
	}
	if push {
		if opts.PushBase = s.S.Get("ingress.url"); !strings.HasPrefix(opts.PushBase, "https://") {
			fail(w, 400, "a Google Workspace mailbox needs a public address, and none is on", "Turn on a public address first (the Gmail setup shows the options, or: landline ingress). Google sends the new-mail notices to that address")
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	j := &gmailJob{id: core.NewID("gjob"), email: email, push: push, auto: in.Push == nil, state: "provisioning", cancel: cancel, moved: make(chan struct{}), done: make(chan struct{})}
	key := strings.ToLower(email)
	x.mu.Lock()
	if old := x.jobs[key]; old != nil && old.running() {
		x.mu.Unlock()
		cancel()
		out := old.view()
		out["error"], out["fix"] = "a setup is running already", "Finish the Google sign-in, or stop it with DELETE /v1/gmail/setup?job_id="+old.id
		writeJSON(w, 409, out)
		return
	}
	x.jobsByID[j.id] = j
	x.jobs[key] = j
	x.mu.Unlock()
	if clientID != "" { // kept for the next mailbox: the file is needed one time for each project
		s.S.Set(gmailClientKey, clientID)
		gmailSecrets().Set(gmailClientSecretKey, secret)
	} else if id := s.S.Get(gmailClientKey); id != "" {
		if sec, err := gmailSecrets().Get(gmailClientSecretKey); err == nil && sec != "" {
			clientID, secret = id, sec
		}
	}
	s.S.Log("info", "gmail", "setup started", map[string]any{"account": email, "push": push})
	go func() {
		defer close(j.done)
		defer cancel()
		s.runGmailSetup(ctx, j, opts, clientID, secret)
		if ctx.Err() == nil {
			v := j.view()
			s.S.Log(map[bool]string{true: "info", false: "warn"}[v["state"] != "failed"], "gmail", "setup ended: "+v["state"].(string), map[string]any{"account": email})
		}
	}()
	select { // the Google Cloud steps take some seconds; the sign-in address is in the answer when they are done in time
	case <-j.moved:
	case <-time.After(gmailSetupWait):
	}
	writeJSON(w, 200, j.view())
}

func (s *Server) runGmailSetup(ctx context.Context, j *gmailJob, opts gmailapi.ProvisionOptions, clientID, secret string) {
	stopped := func() bool {
		if ctx.Err() != nil {
			j.failed("the setup was stopped", "Start it again")
			return true
		}
		return false
	}
	// 1. The Google Cloud CLI: install it and sign in when needed. The sign-in page is the user's only step here.
	g := gmailapi.GcloudStatus()
	if !g.Installed {
		j.set("installing")
		if err := gmailapi.GcloudInstall(ctx); err != nil {
			j.add(gmailapi.Step{Name: "install the Google Cloud CLI", Detail: err.Error(), Fix: "Run in Terminal: " + g.Install})
			j.failed(err.Error(), "Run in Terminal: "+g.Install)
			return
		}
		j.add(gmailapi.Step{OK: true, Name: "install the Google Cloud CLI", Detail: "done"})
		g = gmailapi.GcloudStatus()
	}
	if g.SignedIn { // the file names an account also after Google ended its session: prove it with one call
		if err := gmailapi.GcloudLive(); err != nil {
			j.add(gmailapi.Step{OK: true, Name: "Google Cloud sign-in", Detail: "the saved sign-in of " + g.Account + " has ended; sign in again"})
			g.SignedIn = false
		}
	}
	if !g.SignedIn {
		j.set("gcloud_login")
		if err := gmailapi.GcloudLoginRun(ctx, func(u string) { j.url("gcloud_login", u) }); err != nil {
			j.add(gmailapi.Step{Name: "Google Cloud sign-in", Detail: err.Error(), Fix: "Run in Terminal: " + g.Login})
			j.failed(err.Error(), "Start the setup again, or run in Terminal: "+g.Login)
			return
		}
		g = gmailapi.GcloudStatus()
		j.set("provisioning")
	}
	j.add(gmailapi.Step{OK: true, Name: "Google Cloud CLI", Detail: g.Detail})
	if stopped() {
		return
	}
	// 2. What all mailboxes share: project, billing, APIs, topic.
	live := func(st gmailapi.Step) { // each step shows and is logged when it ends, not when the whole part ends
		j.add(st)
		s.S.Log(map[bool]string{true: "info", false: "warn"}[st.OK], "gmail", "setup step: "+st.Name, map[string]any{"ok": st.OK, "detail": st.Detail})
	}
	project := opts
	project.ProjectOnly, project.OnStep = true, live
	cfg, steps := gmailapi.Provision(project)
	if prev := s.S.Get(gmailProjectKey); cfg.Project != "" && prev != "" && cfg.Project != prev {
		// A new project (the old one belongs to another Google account): any OAuth client in hand was made in the
		// old project, as the new one did not exist before this run, so the user makes one in the new project.
		// Mailboxes set up before keep their own client.
		clientID, secret = "", ""
		s.S.Set(gmailClientKey, "")
	}
	if cfg.Project != "" { // kept at once: a setup that stops later must not create a second project on the next try
		s.S.Set(gmailProjectKey, cfg.Project)
	}
	for _, st := range steps {
		if !st.OK {
			j.failed(st.Name+": "+st.Detail, st.Fix)
			return
		}
	}
	if clientID == "" { // the two console steps have no API; the user comes back with the file
		j.mu.Lock()
		j.console = gmailapi.ConsoleSteps(cfg.Project)
		j.fix = "Do the two steps in the Google console, then select the downloaded file"
		j.mu.Unlock()
		j.set("needs_client")
		return
	}
	cfg.ClientID, cfg.Email = clientID, opts.Email
	cfg.Archive = true // one sign-in asks for every permission, with gmail.modify for Archive. Nothing is archived until the user turns auto-archive on
	// 3. Sign in to Google with the mailbox. The dashboard shows the button; the reply comes to a loopback port.
	sec := gmailSecrets()
	signed := false
	fresh := false // push: a sign-in made for pull holds a Google Cloud scope, so it must be made again
	if opts.PushBase != "" {
		cfg.PushEndpoint = opts.PushBase // the sign-in then asks for Gmail scopes only; the real endpoint is set in step 4
		var old gmailapi.Config
		s.S.GetJSON("gmail."+cfg.Email+".config", &old)
		fresh = old.PushEndpoint == ""
	}
	if cfg.Email != "" && !fresh {
		if _, err := gmailapi.AccessToken(ctx, cfg, sec); err == nil {
			signed = true
			j.add(gmailapi.Step{OK: true, Name: "Google sign-in", Detail: "already signed in as " + cfg.Email + " (the saved sign-in works); no browser step"})
		}
	}
	if !signed {
		email, err := gmailapi.AuthorizeAny(ctx, cfg, secret, sec, func(u string) { j.url("signing_in", u) })
		if err != nil {
			msg := err.Error()
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				msg = "the Google sign-in was not completed"
			}
			j.add(gmailapi.Step{Name: "Google sign-in", Detail: msg})
			j.failed(msg, "Start the setup again and finish the Google sign-in in a browser on this Mac")
			return
		}
		cfg.Email = email
		j.mu.Lock()
		prevKey := strings.ToLower(j.email)
		j.email = email
		j.mu.Unlock()
		if newKey := strings.ToLower(strings.TrimSpace(email)); newKey != "" && newKey != prevKey {
			x := s.gmailExt()
			x.mu.Lock()
			if x.jobs[prevKey] == j {
				delete(x.jobs, prevKey)
			}
			x.jobs[newKey] = j
			x.mu.Unlock()
		}
		j.add(gmailapi.Step{OK: true, Name: "Google sign-in", Detail: "signed in as " + email + "; the refresh token is in the Keychain"})
	}
	if j.auto && opts.PushBase == "" && gmailapi.Workspace(cfg.Email) { // the address was not typed, so pull was chosen blind
		j.failed(cfg.Email+" is a Google Workspace mailbox. It needs a public address", "Start the setup again and type this address in the first step. Landline then shows the public address step")
		return
	}
	// 4. This mailbox's subscription.
	j.set("starting")
	mailbox := opts
	mailbox.Email, mailbox.Project, mailbox.CreateProject, mailbox.MailboxOnly, mailbox.OnStep = cfg.Email, cfg.Project, false, true, live
	mcfg, steps := gmailapi.Provision(mailbox)
	for _, st := range steps {
		if !st.OK {
			j.failed(st.Name+": "+st.Detail, st.Fix)
			return
		}
	}
	mcfg.ClientID, mcfg.Archive = clientID, true
	cfg = mcfg
	// 5. Save and start watching.
	gmailapi.SaveAccount(s.S, cfg, store.Now())
	if ends, known := gmailapi.SignInEnds(cfg.Email); known { // Google names an end only while the OAuth app is in Testing
		if ends.IsZero() {
			s.S.Set("gmail."+cfg.Email+".token_ends", "never")
			j.add(gmailapi.Step{OK: true, Name: "OAuth app", Detail: "published: Google set no end for this sign-in"})
		} else {
			s.S.Set("gmail."+cfg.Email+".token_ends", ends.UTC().Format(time.RFC3339))
			j.mu.Lock()
			j.warn = "The OAuth app is in Testing, so Google ends this sign-in on " + ends.Local().Format("2 January") + ". Publish the app, then add the mailbox again."
			j.warnURL = "https://console.cloud.google.com/auth/audience?project=" + cfg.Project
			j.mu.Unlock()
			j.add(gmailapi.Step{OK: true, Name: "OAuth app", Detail: "in Testing: Google ends this sign-in on " + ends.Local().Format("2 January")})
		}
	}
	if cfg.PushEndpoint != "" {
		j.add(gmailapi.Step{OK: true, Name: "push", Detail: "Google posts to " + cfg.PushEndpoint})
	}
	s.startGmail(cfg)
	for waited := time.Duration(0); waited < gmailHealthWait; waited += gmailHealthPoll {
		h := map[string]string{}
		s.S.GetJSON("gmail."+cfg.Email+".health", &h)
		switch {
		case h["state"] == "ok":
			live(gmailapi.Step{OK: true, Name: "watching " + cfg.Email, Detail: h["detail"]})
			if !gmailSetupSelfTest {
				j.set("done")
				return
			}
			// The proof with a real mail: send to itself, receive, archive.
			tctx, tcancel := context.WithTimeout(ctx, 100*time.Second)
			detail, fix, err := s.gmailSelfTest(tctx, cfg.Email)
			tcancel()
			if err != nil {
				live(gmailapi.Step{Name: "test mail", Detail: err.Error(), Fix: fix})
				j.failed("the mailbox is connected, but the test did not pass: "+err.Error(), fix)
				return
			}
			live(gmailapi.Step{OK: true, Name: "test mail", Detail: detail})
			j.set("done")
			return
		case h["state"] == "needs_recovery", h["state"] == "error" && waited > 5*time.Second:
			j.add(gmailapi.Step{Name: "watching " + cfg.Email, Detail: h["detail"], Fix: h["fix"]})
			j.failed(h["detail"], firstNonEmpty(h["fix"], "landline doctor"))
			return
		}
		select {
		case <-ctx.Done():
			j.failed("the setup was stopped", "Start it again")
			return
		case <-time.After(gmailHealthPoll):
		}
	}
	j.add(gmailapi.Step{OK: true, Name: "watching " + cfg.Email, Detail: "started; no result yet. The Email card shows the state"})
	j.set("done")
}
