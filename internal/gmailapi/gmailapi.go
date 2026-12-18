// Package gmailapi is the second email source: the Gmail API in the user's own Google Cloud project.
// Gmail publishes a notification to a Pub/Sub topic for each inbox change, and Landline pulls the
// subscription with an outbound request loop, so no public tunnel is needed. A historyId cursor covers
// restarts. Every Google call is plain REST with an OAuth access token; gcloud is used only for setup.
package gmailapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/delty/landline/internal/store"
)

type Config struct {
	Mode                                string `json:"mode,omitempty"` // "" = Gmail API sign-in; "imap" = IMAP and SMTP sign-in
	Email, Project, Topic, Subscription string // full resource names for topic and subscription
	ClientID                            string // desktop OAuth client id; the secret and refresh token live in the Keychain
	// Push mode: Pub/Sub posts each notification to PushEndpoint, signed as PushSA. Empty means pull mode.
	PushEndpoint string `json:"push_endpoint,omitempty"`
	PushSA       string `json:"push_service_account,omitempty"`
	// Archive turns on the archive action for this mailbox. Only then does the sign-in ask Google for the
	// gmail.modify scope. A sign-in made without it keeps working for everything else.
	Archive bool `json:"archive,omitempty"`
}

// AccountHash is the per-mailbox part of the subscription names and of the webhook path:
// the first 8 hex digits of sha256(lowercase email).
func AccountHash(email string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(sum[:4])
}

// IMAPScope is the one Google scope that allows IMAP and SMTP with an OAuth token instead of an app password.
const IMAPScope = "https://mail.google.com/"

// A Config with Mode "imap" is a sign-in for IMAP and SMTP (XOAUTH2). It has its own Keychain items and scope,
// so it never mixes with a Gmail API sign-in for the same mailbox.
func (c Config) scopes() string {
	if c.Mode == "imap" {
		return IMAPScope + " openid email" // the id_token names the signed-in address, so no Google API is needed for the check
	}
	s := scopes
	if c.PushEndpoint != "" { // push: Google calls Landline, so the sign-in holds no Google Cloud scope
		s = strings.TrimSuffix(s, " "+PubSubScope)
	}
	if c.Archive {
		return s + " " + ModifyScope
	}
	return s
}

// PubSubScope is the one Google Cloud scope of a pull-mode sign-in. A Google Workspace ends every sign-in that
// holds a Google Cloud scope after some hours ("Google Cloud session control", error invalid_rapt), so a
// Workspace mailbox uses push mode, where the sign-in holds Gmail scopes only.
const PubSubScope = "https://www.googleapis.com/auth/pubsub"

// Workspace reports whether the mailbox belongs to a Google Workspace (any domain that is not Google's own
// consumer domain). The empty address is not one.
func Workspace(email string) bool {
	_, domain, ok := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	return ok && domain != "" && domain != "gmail.com" && domain != "googlemail.com"
}

// Google names a lifetime for the refresh token only when it is limited: 7 days while the OAuth app is in
// "Testing". signInEnds keeps that end for each mailbox signed in during this run of the process.
var (
	endsMu     sync.Mutex
	signInEnds = map[string]time.Time{}
)

// SignInEnds returns when Google ends the sign-in made in this process for the mailbox. known is false when
// no sign-in was made in this process; a zero time with known true means the sign-in has no end.
func SignInEnds(email string) (ends time.Time, known bool) {
	endsMu.Lock()
	defer endsMu.Unlock()
	ends, known = signInEnds[strings.ToLower(email)]
	return
}

// GcloudLive checks with one real call that the gcloud sign-in still works. The configuration file names an
// account also after Google ended its session, so GcloudStatus alone is not proof.
func GcloudLive() error {
	_, errOut, err := gcloud("auth", "print-access-token", "--quiet")
	if err != nil {
		return errors.New(lastLine(errOut, err))
	}
	return nil
}
func (c Config) rkey() string {
	if c.Mode == "imap" {
		return "imapoauth:" + c.Email + ":refresh"
	}
	return refreshKey(c.Email)
}
func (c Config) skey() string {
	if c.Mode == "imap" {
		return "imapoauth:" + c.Email + ":client_secret"
	}
	return secretKey(c.Email)
}
func (c Config) ckey() string { return c.Mode + "|" + c.Email }

// AccessToken returns a valid access token for the sign-in, refreshing it when needed.
func AccessToken(ctx context.Context, cfg Config, sec Secrets) (string, error) {
	return accessToken(ctx, cfg, sec, false)
}

// ClientFile reads the JSON file Google gives for a "Desktop app" OAuth client.
func ClientFile(path string) (clientID, clientSecret string, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	return ClientJSON(b)
}

// ClientJSON reads the content of that file. The dashboard sends the content, because a browser gives no path.
func ClientJSON(b []byte) (clientID, clientSecret string, err error) {
	var f map[string]struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if json.Unmarshal(b, &f) != nil {
		return "", "", errors.New("the file is not a Google OAuth client JSON file")
	}
	for _, kind := range []string{"installed", "web"} {
		if c, ok := f[kind]; ok && c.ClientID != "" {
			if kind == "web" {
				return "", "", errors.New("this is a \"Web application\" client. Create a \"Desktop app\" client instead; it allows the sign-in on this Mac")
			}
			return c.ClientID, c.ClientSecret, nil
		}
	}
	return "", "", errors.New("the file has no \"installed\" client. In the Google console choose Create credentials → OAuth client ID → Desktop app, then Download JSON")
}

// Secrets abstracts the Keychain.
type Secrets struct {
	Get func(account string) (string, error)
	Set func(account, secret string) error
	// Delete removes an item. Optional: only RemoveAccount uses it.
	Delete func(account string)
}

// Step is one line of guided setup output: what was done or what the user must do.
type Step struct {
	OK                bool
	Name, Detail, Fix string
}

const (
	topicID = "landline-gmail"
	scopes  = "https://www.googleapis.com/auth/gmail.readonly https://www.googleapis.com/auth/gmail.send " + PubSubScope
)

// Google's addresses. They are variables only so that a test can point the unchanged client code at servers
// on loopback. Nothing in the product changes them.
var (
	GmailBase   = "https://gmail.googleapis.com/gmail/v1/users/me"
	PubSubBase  = "https://pubsub.googleapis.com/v1/"
	TokenURL    = "https://oauth2.googleapis.com/token"
	AuthURL     = "https://accounts.google.com/o/oauth2/v2/auth"
	JWKSURL     = "https://www.googleapis.com/oauth2/v3/certs"
	UserinfoURL = "https://openidconnect.googleapis.com/v1/userinfo"
)

func refreshKey(email string) string { return "gmail:" + email + ":refresh" }
func secretKey(email string) string  { return "gmail:" + email + ":client_secret" }

// ---- setup: gcloud ----

// gcloudBin replaces the gcloud lookup. A test sets it to a recording program, so no test reaches Google Cloud.
var gcloudBin string

// gcloudPath finds gcloud on the PATH or in the usual install folders (a daemon's PATH is short).
func gcloudPath() string {
	if gcloudBin != "" {
		return gcloudBin
	}
	if p := os.Getenv("LANDLINE_GCLOUD"); p != "" { // a gcloud outside the usual folders; tests name a recording program here
		return p
	}
	if p, err := exec.LookPath("gcloud"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, p := range []string{"/opt/homebrew/bin/gcloud", "/usr/local/bin/gcloud", filepath.Join(home, "google-cloud-sdk", "bin", "gcloud")} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// gcloud runs one command and returns stdout and stderr separately.
func gcloud(args ...string) (string, string, error) {
	p := gcloudPath()
	if p == "" {
		return "", "", errors.New("gcloud is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, p, args...)
	// Never wait for an answer: a command that would ask a question fails with its reason instead.
	cmd.Env = append(os.Environ(), "CLOUDSDK_CORE_DISABLE_PROMPTS=1")
	if name := gcloudConfigName(); name != "" && os.Getenv("LANDLINE_GCLOUD") == "" { // Landline's own gcloud configuration; the user's active one is not used
		cmd.Env = append(cmd.Env, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // gcloud is a wrapper around python: stop the whole group
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 3 * time.Second
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	began := time.Now()
	err := cmd.Run()
	if OnGcloud != nil {
		reason := ""
		if err != nil {
			reason = lastLine(errb.String(), err)
		}
		OnGcloud(args, time.Since(began), reason)
	}
	return strings.TrimSpace(out.String()), strings.TrimSpace(errb.String()), err
}

// OnGcloud, when set, gets every gcloud command that ran: its arguments, how long it took, and the reason
// when it failed. The daemon writes it to the log. gcloud arguments hold names and ids, never a secret.
var OnGcloud func(args []string, took time.Duration, failure string)

// GcloudConfig is the name of the gcloud configuration that Landline signs in to. The user's active
// configuration stays as it is, so other tools on the Mac that use gcloud are not affected.
const GcloudConfig = "landline"

// GcloudLogin is the one command the user runs to sign in. Landline never signs in to gcloud itself.
const GcloudLogin = "gcloud config configurations create " + GcloudConfig + " --no-activate; gcloud auth login --configuration " + GcloudConfig

func gcloudConfigDir() string {
	if d := os.Getenv("CLOUDSDK_CONFIG"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "gcloud")
}

// gcloudConfigName is GcloudConfig when that configuration exists, and "" (the active one) otherwise.
func gcloudConfigName() string {
	if _, err := os.Stat(filepath.Join(gcloudConfigDir(), "configurations", "config_"+GcloudConfig)); err == nil {
		return GcloudConfig
	}
	return ""
}

// GcloudState is what the dashboard shows before a setup. It reads two small files and starts no process,
// so the dashboard can ask every few seconds.
type GcloudState struct {
	Installed bool   `json:"installed"`
	SignedIn  bool   `json:"signed_in"` // a person's account; a service account cannot own a Gmail mailbox setup
	Account   string `json:"account"`
	Config    string `json:"config"` // "landline", or the name of the active configuration
	Detail    string `json:"detail"`
	Install   string `json:"install_command"`
	Login     string `json:"login_command"`
}

func GcloudStatus() GcloudState {
	st := GcloudState{Installed: gcloudPath() != "", Install: "brew install --cask google-cloud-sdk", Login: GcloudLogin}
	if !st.Installed {
		st.Detail = "The Google Cloud CLI is not installed"
		return st
	}
	if os.Getenv("LANDLINE_GCLOUD") != "" { // a named program (a test): ask it, never read the user's own gcloud files
		out, _, err := gcloud("auth", "list", "--filter=status:ACTIVE", "--format=value(account)")
		if f := strings.Fields(out); err == nil && len(f) > 0 {
			st.Account, st.Config, st.SignedIn, st.Detail = f[0], "test", true, "Signed in as "+f[0]
		} else {
			st.Detail = "Not signed in"
		}
		return st
	}
	st.Config = gcloudConfigName()
	if st.Config == "" {
		st.Config = "default"
		if b, err := os.ReadFile(filepath.Join(gcloudConfigDir(), "active_config")); err == nil && strings.TrimSpace(string(b)) != "" {
			st.Config = strings.TrimSpace(string(b))
		}
	}
	b, _ := os.ReadFile(filepath.Join(gcloudConfigDir(), "configurations", "config_"+st.Config))
	section := ""
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "[") {
			section = l
		} else if k, v, ok := strings.Cut(l, "="); ok && section == "[core]" && strings.TrimSpace(k) == "account" {
			st.Account = strings.TrimSpace(v)
		}
	}
	switch {
	case st.Account == "":
		st.Detail = "Not signed in"
	case strings.HasSuffix(st.Account, ".gserviceaccount.com"):
		st.Detail = "gcloud uses a service account here. Sign in with your own Google account"
	default:
		st.SignedIn, st.Detail = true, "Signed in as "+st.Account
	}
	return st
}

// GcloudInstall installs the Google Cloud CLI with Homebrew. It can take some minutes.
func GcloudInstall(ctx context.Context) error {
	brew := ""
	for _, p := range []string{"/opt/homebrew/bin/brew", "/usr/local/bin/brew"} {
		if _, err := os.Stat(p); err == nil {
			brew = p
			break
		}
	}
	if brew == "" {
		return errors.New("Homebrew is not installed, so Landline cannot install the Google Cloud CLI. Install it from https://cloud.google.com/sdk/docs/install")
	}
	cmd := exec.CommandContext(ctx, brew, "install", "--cask", "google-cloud-sdk")
	cmd.Env = append(os.Environ(), "HOMEBREW_NO_AUTO_UPDATE=1", "NONINTERACTIVE=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("brew install --cask google-cloud-sdk: %s", lastLine(string(out), err))
	}
	if gcloudPath() == "" {
		return errors.New("brew finished, but gcloud is not in the usual folders")
	}
	return nil
}

// GcloudLoginRun signs the user in to Google Cloud: it runs "gcloud auth login" in Landline's own gcloud
// configuration. gcloud opens Google's page in the browser and waits for the reply on a loopback port; the
// user's only step is the sign-in on that page. onURL gets the address of the page, for a browser that did
// not open. The user's active gcloud configuration is not changed.
func GcloudLoginRun(ctx context.Context, onURL func(string)) error {
	p := gcloudPath()
	if p == "" {
		return errors.New("gcloud is not installed")
	}
	gcloud("config", "configurations", "create", GcloudConfig, "--no-activate") // "already exists" is fine
	if gcloudConfigName() == "" {
		return errors.New("could not create the gcloud configuration " + GcloudConfig)
	}
	cmd := exec.CommandContext(ctx, p, "auth", "login", "--configuration", GcloudConfig)
	cmd.Env = append(os.Environ(), "CLOUDSDK_CORE_DISABLE_PROMPTS=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 3 * time.Second
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	var tail bytes.Buffer
	done := make(chan struct{})
	go func() { // gcloud prints the address of the sign-in page; nothing else of its output is kept but the last lines
		defer close(done)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			l := strings.TrimSpace(sc.Text())
			if strings.HasPrefix(l, "https://accounts.google.com/") && onURL != nil {
				onURL(l)
				continue
			}
			if tail.Len() < 4<<10 {
				tail.WriteString(l + "\n")
			}
		}
	}()
	err := cmd.Run()
	pw.Close()
	<-done
	if err != nil {
		if ctx.Err() != nil {
			return errors.New("the Google Cloud sign-in was not completed")
		}
		return fmt.Errorf("gcloud auth login: %s", lastLine(tail.String(), err))
	}
	if st := GcloudStatus(); !st.SignedIn {
		return errors.New("gcloud finished, but no personal account is signed in: " + st.Detail)
	}
	return nil
}

// Detect reports gcloud presence, the active gcloud account and project. Reads only.
func Detect() []Step {
	p := gcloudPath()
	if p == "" {
		return []Step{{Name: "gcloud", Detail: "not installed", Fix: "brew install --cask google-cloud-sdk"}}
	}
	steps := []Step{{OK: true, Name: "gcloud", Detail: p}}
	out, errOut, err := gcloud("config", "list", "--format=json")
	if err != nil {
		return append(steps, Step{Name: "gcloud config", Detail: lastLine(errOut, err), Fix: "gcloud init"})
	}
	var c struct {
		Core struct{ Account, Project string } `json:"core"`
	}
	if err := json.Unmarshal([]byte(out), &c); err != nil {
		return append(steps, Step{Name: "gcloud config", Detail: "output was not JSON: " + err.Error(), Fix: "gcloud init"})
	}
	acct := Step{OK: c.Core.Account != "", Name: "gcloud account", Detail: c.Core.Account}
	if !acct.OK {
		acct.Detail, acct.Fix = "not signed in", "gcloud auth login"
	}
	proj := Step{OK: c.Core.Project != "", Name: "gcloud project", Detail: c.Core.Project}
	if !proj.OK {
		proj.Detail, proj.Fix = "no project is set", "gcloud projects create <id> && gcloud config set project <id>"
	}
	return append(steps, acct, proj)
}

func lastLine(stderr string, err error) string {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	for _, l := range lines { // gcloud puts the reason on the ERROR line
		if strings.HasPrefix(l, "ERROR:") {
			return strings.TrimSpace(strings.TrimPrefix(l, "ERROR:"))
		}
	}
	if l := lines[len(lines)-1]; l != "" {
		return l
	}
	return err.Error()
}

// ---- OAuth ----

func randString(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

type tokenResp struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshEnds  int    `json:"refresh_token_expires_in"` // set only for a limited sign-in (OAuth app in Testing)
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
	ErrorSubtype string `json:"error_subtype"`
}

// tokenCall posts to the token endpoint. Errors carry only Google's error code and description, never a token.
func tokenCall(ctx context.Context, form url.Values) (*tokenResp, error) {
	req, _ := http.NewRequestWithContext(ctx, "POST", TokenURL, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach Google sign-in (%v)", err)
	}
	defer res.Body.Close()
	var t tokenResp
	json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&t)
	if res.StatusCode != 200 || t.AccessToken == "" {
		if t.Error == "invalid_grant" {
			why := "" // Google's own reason, for the log: "invalid_rapt" is the session rule of a Workspace
			if t.ErrorSubtype != "" || t.ErrorDesc != "" {
				why = " (" + strings.TrimSpace(t.ErrorSubtype+" "+t.ErrorDesc) + ")"
			}
			return nil, errors.New("Google sign-in has expired or was revoked. Run: landline setup" + why)
		}
		return nil, fmt.Errorf("Google sign-in refused (%d %s %s)", res.StatusCode, t.Error, t.ErrorDesc)
	}
	return &t, nil
}

// Authorize runs the installed-app OAuth flow on a loopback port with PKCE and stores the refresh token
// and the client secret in the Keychain. It checks that the signed-in mailbox is cfg.Email.
func Authorize(ctx context.Context, cfg Config, clientSecret string, sec Secrets) error {
	return AuthorizeWith(ctx, cfg, clientSecret, sec, nil)
}

// AuthorizeWith is Authorize for a caller that shows the sign-in address itself (the dashboard). With onURL set,
// the address goes to onURL only: nothing is printed and no browser is opened from here.
func AuthorizeWith(ctx context.Context, cfg Config, clientSecret string, sec Secrets, onURL func(authorizeURL string)) error {
	if cfg.Email == "" {
		return errors.New("email, client id and client secret are all needed")
	}
	_, err := AuthorizeAny(ctx, cfg, clientSecret, sec, onURL)
	return err
}

// AuthorizeAny is AuthorizeWith for a setup that does not know the mailbox yet (cfg.Email is empty): the user
// picks the Google account on Google's page, and the address of that mailbox is returned. The Keychain items
// are stored under that address.
func AuthorizeAny(ctx context.Context, cfg Config, clientSecret string, sec Secrets, onURL func(authorizeURL string)) (string, error) {
	email, err := authorizeFlow(ctx, cfg, clientSecret, sec, onURL)
	return email, err
}

func authorizeFlow(ctx context.Context, cfg Config, clientSecret string, sec Secrets, onURL func(authorizeURL string)) (email string, retErr error) {
	fail := func(err error) (string, error) { return "", err }
	if cfg.ClientID == "" || clientSecret == "" {
		return fail(errors.New("client id and client secret are both needed"))
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fail(err)
	}
	defer ln.Close()
	redirect := fmt.Sprintf("http://127.0.0.1:%d", ln.Addr().(*net.TCPAddr).Port)
	state, verifier := randString(24), randString(48)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"client_id": {cfg.ClientID}, "redirect_uri": {redirect}, "response_type": {"code"}, "scope": {cfg.scopes()},
		"access_type": {"offline"}, "prompt": {"consent"}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}
	if cfg.Email != "" {
		q.Set("login_hint", cfg.Email)
	} else {
		q.Set("prompt", "consent select_account") // the user chooses the mailbox on Google's page
	}
	u := AuthURL + "?" + q.Encode()

	type result struct {
		code string
		err  error
	}
	got := make(chan result, 1)
	var served atomic.Bool
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/" || (q.Get("code") == "" && q.Get("error") == "") {
			http.NotFound(w, r) // favicon and other noise
			return
		}
		var res result
		switch {
		case q.Get("state") != state:
			res.err = errors.New("sign-in reply did not match this request")
		case q.Get("error") != "":
			res.err = fmt.Errorf("Google sign-in was not completed (%s)", q.Get("error"))
		default:
			res.code = q.Get("code")
		}
		msg := "Landline is connected to Gmail. You can close this tab."
		if res.err != nil {
			msg = "Landline did not connect: " + res.err.Error()
		}
		fmt.Fprintf(w, "<!doctype html><meta charset=utf-8><title>Landline</title><p style=\"font:16px system-ui;margin:3em\">%s</p>", html.EscapeString(msg))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		served.Store(true)
		select {
		case got <- res:
		default:
		}
	})}
	go srv.Serve(ln)
	defer func() {
		if served.Load() && oauthCloseGrace > 0 {
			time.Sleep(oauthCloseGrace)
		}
		srv.Close()
	}()

	// The address is always printed: the browser can open on another screen, or not at all (ssh, a daemon).
	// It holds no secret: the client id, a one-time state and a PKCE challenge.
	if onURL != nil {
		onURL(u)
	} else {
		fmt.Fprintf(os.Stderr, "  If the browser does not open, open this address yourself:\n  %s\n", u)
		if err := openBrowser(u); err != nil {
			fmt.Fprintf(os.Stderr, "  The browser did not open (%v). Landline waits for the sign-in from the address above.\n", err)
		}
	}
	var res result
	select {
	case <-ctx.Done():
		return fail(ctx.Err())
	case <-time.After(10 * time.Minute):
		return fail(errors.New("no sign-in arrived within 10 minutes"))
	case res = <-got:
	}
	if res.err != nil {
		return fail(res.err)
	}
	t, err := tokenCall(ctx, url.Values{"grant_type": {"authorization_code"}, "code": {res.code}, "client_id": {cfg.ClientID},
		"client_secret": {clientSecret}, "redirect_uri": {redirect}, "code_verifier": {verifier}})
	if err != nil {
		return fail(err)
	}
	if t.RefreshToken == "" {
		return fail(errors.New("Google returned no refresh token. Remove Landline at myaccount.google.com/permissions and run setup again"))
	}
	// The user can pick another account in the browser. Verify with a real call before anything is stored.
	signedIn, err := signedInAddress(ctx, cfg, t)
	if err != nil {
		return fail(err)
	}
	switch {
	case cfg.Email == "":
		cfg.Email = signedIn // cfg is a copy: the Keychain names below use this address
	case !strings.EqualFold(signedIn, cfg.Email):
		return fail(fmt.Errorf("you signed in as %s, but this setup is for %s. Run the command again and choose %s in the browser", signedIn, cfg.Email, cfg.Email))
	}
	if err := sec.Set(cfg.skey(), clientSecret); err != nil {
		return fail(err)
	}
	if err := sec.Set(cfg.rkey(), t.RefreshToken); err != nil {
		return fail(err)
	}
	cacheToken(cfg.ckey(), t)
	endsMu.Lock()
	signInEnds[strings.ToLower(cfg.Email)] = time.Time{}
	if t.RefreshEnds > 0 {
		signInEnds[strings.ToLower(cfg.Email)] = time.Now().Add(time.Duration(t.RefreshEnds) * time.Second)
	}
	endsMu.Unlock()
	return cfg.Email, nil
}

// openBrowser opens the sign-in page. A test replaces it with an HTTP client that plays the browser.
var openBrowser = func(u string) error { return exec.Command("open", u).Run() }

// signedInAddress returns the mailbox the user chose in the browser. The Gmail API answers that for a Gmail
// API sign-in. An IMAP sign-in must also work in a project where the Gmail API is off, so it falls back to the
// id_token from the token reply (it came straight from Google over TLS) and then to the OpenID userinfo endpoint.
func signedInAddress(ctx context.Context, cfg Config, t *tokenResp) (string, error) {
	var prof struct{ EmailAddress string }
	perr := call(ctx, t.AccessToken, "GET", GmailBase+"/profile", nil, &prof, 30*time.Second)
	if perr == nil && prof.EmailAddress != "" {
		return prof.EmailAddress, nil
	}
	if cfg.Mode != "imap" {
		if isStatus(perr, 403) {
			return "", fmt.Errorf("signed in, but the Gmail API refused the request (%v). Enable it: gcloud services enable gmail.googleapis.com --project %s", perr, firstNonEmpty(cfg.Project, "<project>"))
		}
		return "", fmt.Errorf("signed in, but the mailbox did not open: %v. Run the command again", perr)
	}
	if parts := strings.Split(t.IDToken, "."); len(parts) == 3 {
		var c struct{ Email string }
		if b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "=")); err == nil && json.Unmarshal(b, &c) == nil && c.Email != "" {
			return c.Email, nil
		}
	}
	var ui struct{ Email string }
	if err := call(ctx, t.AccessToken, "GET", UserinfoURL, nil, &ui, 30*time.Second); err == nil && ui.Email != "" {
		return ui.Email, nil
	}
	return "", fmt.Errorf("signed in, but Google did not name the mailbox (%v). Enable the Gmail API in the project of this OAuth client (console → APIs & Services → Library → Gmail API → Enable), then run the command again", perr)
}

// oauthCloseGrace gives the browser a moment to finish reading the OAuth callback HTML before closing.
var oauthCloseGrace = 150 * time.Millisecond

// Access tokens live in memory only, one per mailbox, and are refreshed a minute before they expire.
var (
	tokMu  sync.Mutex
	tokens = map[string]struct {
		tok string
		exp time.Time
	}{}
	tokRefresh = map[string]*sync.Mutex{}
)

func refreshLock(key string) *sync.Mutex {
	tokMu.Lock()
	defer tokMu.Unlock()
	m := tokRefresh[key]
	if m == nil {
		m = &sync.Mutex{}
		tokRefresh[key] = m
	}
	return m
}

func cacheToken(email string, t *tokenResp) {
	tokMu.Lock()
	defer tokMu.Unlock()
	tokens[email] = struct {
		tok string
		exp time.Time
	}{t.AccessToken, time.Now().Add(time.Duration(t.ExpiresIn-60) * time.Second)}
}

func accessToken(ctx context.Context, cfg Config, sec Secrets, force bool) (string, error) {
	key := cfg.ckey()
	tokMu.Lock()
	c := tokens[key]
	tokMu.Unlock()
	if !force && c.tok != "" && time.Now().Before(c.exp) {
		return c.tok, nil
	}
	rmu := refreshLock(key)
	rmu.Lock()
	defer rmu.Unlock()
	// Re-check under the per-account refresh lock: another goroutine may have just refreshed it.
	tokMu.Lock()
	cur := tokens[key]
	tokMu.Unlock()
	if cur.tok != "" && time.Now().Before(cur.exp) && (!force || cur.tok != c.tok) {
		return cur.tok, nil
	}
	refresh, err1 := sec.Get(cfg.rkey())
	secret, err2 := sec.Get(cfg.skey())
	if err1 != nil || err2 != nil || refresh == "" {
		return "", errors.New("Gmail sign-in is missing from the Keychain. Run: landline setup")
	}
	t, err := tokenCall(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh},
		"client_id": {cfg.ClientID}, "client_secret": {secret}})
	if err != nil {
		return "", err
	}
	cacheToken(key, t)
	return t.AccessToken, nil
}

// ---- messages ----

type header struct{ Name, Value string }

type part struct {
	MimeType string
	Filename string
	Headers  []header
	Body     struct {
		Data         string
		AttachmentID string `json:"attachmentId"`
		Size         int
	}
	Parts []part
}

type message struct {
	ID           string
	ThreadID     string
	LabelIDs     []string `json:"labelIds"`
	InternalDate string
	Payload      part
}

func (p *part) header(name string) string {
	for _, h := range p.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

var wordDec = new(mime.WordDecoder)

func decodeHeader(v string) string {
	if d, err := wordDec.DecodeHeader(v); err == nil {
		return d
	}
	return v
}

func getMessage(ctx context.Context, cfg Config, sec Secrets, id, query string) (*message, error) {
	var m message
	err := do(ctx, cfg, sec, "GET", GmailBase+"/messages/"+url.PathEscape(id)+"?"+query, nil, &m, apiTimeout)
	return &m, err
}

var reTags = regexp.MustCompile(`(?s)<(script|style)[^>]*>.*?</(script|style)>|<[^>]+>`)
var reSpace = regexp.MustCompile(`[ \t]+|\n{3,}`)
var reSubj = regexp.MustCompile(`(?i)^((re|fwd?|aw):\s*)+`)
var zeroWidthCleaner = strings.NewReplacer("\u034f", "", "\u200b", "", "\u200c", "", "\u200d", "", "\u200e", "", "\u200f", "", "\u00ad", "", "\ufeff", "")

const maxBody = 256 << 10

type attachmentMeta struct {
	Filename string `json:"filename"`
	MimeType string `json:"mime_type"`
}

// toEvent maps a Gmail message to an event. The Meta keys match imapsrc, so both sources classify alike.
func toEvent(account string, m *message) *store.Event {
	e := &store.Event{Source: "email", Kind: "message", Meta: map[string]string{"account": account, "gmail_id": m.ID, "thread_id": m.ThreadID}}
	if ms, err := strconv.ParseInt(m.InternalDate, 10, 64); err == nil {
		e.At = time.UnixMilli(ms).UTC().Format(time.RFC3339)
	}
	h := &m.Payload
	e.Subject = decodeHeader(h.header("Subject"))
	e.Conversation = firstNonEmpty(strings.TrimSpace(m.ThreadID), strings.TrimSpace(reSubj.ReplaceAllString(e.Subject, "")))
	e.Idem = account + "/" + m.ID
	if mid := strings.TrimSpace(h.header("Message-ID")); mid != "" {
		e.Meta["rfc_message_id"] = mid
	}
	if from := h.header("From"); from != "" {
		if a, err := (&mail.AddressParser{WordDecoder: wordDec}).Parse(from); err == nil {
			e.Actor, e.ActorName = a.Address, a.Name
		} else {
			e.Actor = decodeHeader(from)
		}
	}
	if to := strings.TrimSpace(decodeHeader(h.header("To"))); to != "" {
		e.Meta["to"] = store.Clip(to, 500)
	}
	if cc := strings.TrimSpace(decodeHeader(h.header("Cc"))); cc != "" {
		e.Meta["cc"] = store.Clip(cc, 500)
	}
	if rt := strings.TrimSpace(decodeHeader(h.header("Reply-To"))); rt != "" {
		e.Meta["reply_to"] = store.Clip(rt, 300)
	}
	if len(m.LabelIDs) > 0 {
		e.Meta["labels"] = strings.Join(m.LabelIDs, ",")
	}
	if h.header("List-Unsubscribe") != "" {
		e.Meta["list_unsubscribe"] = "1"
	}
	if p := h.header("Precedence"); p != "" {
		e.Meta["precedence"] = p
	}
	if a := h.header("Auto-Submitted"); a != "" && !strings.EqualFold(a, "no") {
		e.Meta["auto_submitted"] = "1"
	}
	// A message the user sent from Gmail on the web or a phone: the agent must know that the user already answered.
	if hasLabel(m.LabelIDs, "SENT") {
		e.Kind, e.Bucket = "sent", "echo"
		e.Meta["echo"] = "1"
	}
	text, htmlBody, attachments, inlineAttachments := "", "", 0, 0
	var attList []attachmentMeta
	var walk func(p *part)
	walk = func(p *part) {
		ct := strings.ToLower(p.MimeType)
		if isCalendarPart(p) && p.Body.Data != "" && e.Meta["ics_start"] == "" {
			for k, v := range parseICS(decodeBody(p.Body.Data)) {
				e.Meta[k] = v
			}
		}
		disp := strings.ToLower(strings.TrimSpace(p.header("Content-Disposition")))
		cid := strings.TrimSpace(p.header("Content-ID"))
		isInlineImage := strings.HasPrefix(ct, "image/") && (strings.HasPrefix(disp, "inline") || cid != "")
		switch {
		case isCalendarPart(p):
			e.Meta["calendar"] = "1"
		case p.Filename != "":
			if isInlineImage {
				inlineAttachments++
			} else {
				attachments++
				if len(attList) < 20 {
					attList = append(attList, attachmentMeta{Filename: store.Clip(p.Filename, 200), MimeType: ct})
				}
			}
		case isInlineImage && (p.Body.AttachmentID != "" || p.Body.Size > 0):
			inlineAttachments++
		case ct == "text/plain" && len(text) < maxBody:
			text += decodeBody(p.Body.Data)
		case ct == "text/html" && len(htmlBody) < maxBody:
			htmlBody += decodeBody(p.Body.Data)
		}
		for i := range p.Parts {
			walk(&p.Parts[i])
		}
	}
	walk(&m.Payload)
	if strings.TrimSpace(text) == "" && htmlBody != "" {
		text = html.UnescapeString(reTags.ReplaceAllString(htmlBody, " "))
	}
	text = zeroWidthCleaner.Replace(strings.ReplaceAll(text, "\r\n", "\n"))
	e.Text = strings.TrimSpace(reSpace.ReplaceAllStringFunc(text, func(m string) string {
		if strings.Contains(m, "\n") {
			return "\n\n"
		}
		return " "
	}))
	if attachments > 0 {
		e.Meta["attachments"] = fmt.Sprint(attachments)
	}
	if len(attList) > 0 {
		if b, err := json.Marshal(attList); err == nil {
			e.Meta["attachment_list"] = string(b)
		}
	}
	if inlineAttachments > 0 {
		e.Meta["inline_attachments"] = fmt.Sprint(inlineAttachments)
	}
	return e
}

// decodeBody reads Gmail's base64url body data, with or without padding.
func decodeBody(data string) string {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(data, "="))
	if err != nil {
		return ""
	}
	if len(b) > maxBody {
		b = b[:maxBody]
	}
	return string(b)
}

func hasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if l == want {
			return true
		}
	}
	return false
}

func isCalendarPart(p *part) bool {
	return strings.HasPrefix(strings.ToLower(p.MimeType), "text/calendar") || strings.HasSuffix(strings.ToLower(p.Filename), ".ics")
}

// parseICS reads the fields an agent needs from an iCalendar file: the method of the calendar and the summary,
// start, end and organizer of its first event. Values stay as the file gives them (for example 20261126T170000Z).
func parseICS(data string) map[string]string {
	out := map[string]string{}
	data = strings.ReplaceAll(data, "\r\n", "\n")
	data = strings.ReplaceAll(strings.ReplaceAll(data, "\n ", ""), "\n\t", "") // unfold continued lines
	inEvent, done := false, false
	for _, line := range strings.Split(data, "\n") {
		// The name and its parameters end at the first colon that is not inside quotes.
		cut, quoted := -1, false
		for i := 0; i < len(line) && cut < 0; i++ {
			switch line[i] {
			case '"':
				quoted = !quoted
			case ':':
				if !quoted {
					cut = i
				}
			}
		}
		if cut < 0 {
			continue
		}
		params := strings.Split(line[:cut], ";")
		name, val := strings.ToUpper(strings.TrimSpace(params[0])), strings.TrimSpace(line[cut+1:])
		switch {
		case name == "METHOD" && !inEvent:
			out["ics_method"] = strings.ToUpper(val)
		case name == "BEGIN" && strings.EqualFold(val, "VEVENT") && !done:
			inEvent = true
		case name == "END" && strings.EqualFold(val, "VEVENT"):
			inEvent, done = false, true
		case !inEvent:
		case name == "SUMMARY" && out["ics_summary"] == "": // not the summary of an alarm inside the event
			out["ics_summary"] = store.Clip(icsText(val), 300)
		case name == "DTSTART" || name == "DTEND":
			out["ics_"+strings.ToLower(name[2:])] = val
			for _, prm := range params[1:] {
				if k, v, ok := strings.Cut(prm, "="); ok && strings.EqualFold(k, "TZID") && name == "DTSTART" {
					out["ics_tzid"] = strings.Trim(v, "\"")
				}
			}
		case name == "ORGANIZER":
			if len(val) >= 7 && strings.EqualFold(val[:7], "mailto:") {
				val = val[7:]
			}
			out["ics_organizer"] = val
		}
	}
	return out
}

var icsEscapes = strings.NewReplacer("\\n", " ", "\\N", " ", "\\,", ",", "\\;", ";", "\\\\", "\\")

func icsText(v string) string { return icsEscapes.Replace(v) }

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ---- agent tools ----

// Search runs a Gmail search (the same syntax as the Gmail search box). Each event's ID is the Gmail message id.
func Search(ctx context.Context, cfg Config, sec Secrets, query string, limit int) ([]store.Event, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	var l struct{ Messages []struct{ ID string } }
	q := url.Values{"q": {query}, "maxResults": {strconv.Itoa(limit)}}
	if err := do(ctx, cfg, sec, "GET", GmailBase+"/messages?"+q.Encode(), nil, &l, apiTimeout); err != nil {
		return nil, err
	}
	out := []store.Event{}
	for _, m := range l.Messages {
		e, err := Read(ctx, cfg, sec, m.ID)
		if isStatus(err, 404) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, nil
}

// Read returns one message by its Gmail message id.
func Read(ctx context.Context, cfg Config, sec Secrets, id string) (*store.Event, error) {
	m, err := getMessage(ctx, cfg, sec, id, "format=full")
	if err != nil {
		return nil, err
	}
	e := toEvent(cfg.Email, m)
	e.ID = m.ID
	return e, nil
}

// ThreadHasSent queries Gmail live for threadID (format=minimal) and reports whether any message in the
// thread other than excludeMsgID has the SENT label.
func ThreadHasSent(ctx context.Context, cfg Config, sec Secrets, threadID, excludeMsgID string) (bool, error) {
	if strings.TrimSpace(threadID) == "" {
		return false, nil
	}
	var th struct {
		Messages []struct {
			ID       string   `json:"id"`
			LabelIDs []string `json:"labelIds"`
		} `json:"messages"`
	}
	u := GmailBase + "/threads/" + url.PathEscape(threadID) + "?format=minimal"
	if err := do(ctx, cfg, sec, "GET", u, nil, &th, apiTimeout); err != nil {
		return false, err
	}
	for _, m := range th.Messages {
		if m.ID != excludeMsgID && hasLabel(m.LabelIDs, "SENT") {
			return true, nil
		}
	}
	return false, nil
}

// Send sends a plain-text mail. inReplyTo is an optional Gmail message id: the reply stays in that thread.
func Send(ctx context.Context, cfg Config, sec Secrets, to, subject, text, inReplyTo string) (string, error) {
	return SendWithHeaders(ctx, cfg, sec, to, subject, text, inReplyTo, nil)
}

// SendWithHeaders sends a plain-text mail with optional extra RFC 822 headers (for example X-Landline-Wake).
func SendWithHeaders(ctx context.Context, cfg Config, sec Secrets, to, subject, text, inReplyTo string, extraHeaders map[string]string) (string, error) {
	if strings.ContainsAny(to+subject, "\r\n") {
		return "", errors.New("the recipient and the subject must each be one line")
	}
	if _, err := mail.ParseAddressList(to); err != nil {
		return "", fmt.Errorf("recipient is not a valid address: %v", err)
	}
	body := map[string]any{}
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\n", cfg.Email, to)
	if inReplyTo != "" {
		q := url.Values{"format": {"metadata"}, "metadataHeaders": {"Message-ID", "References", "Subject"}}
		orig, err := getMessage(ctx, cfg, sec, inReplyTo, q.Encode())
		if err != nil {
			return "", fmt.Errorf("the message to reply to did not open: %w", err)
		}
		body["threadId"] = orig.ThreadID
		if mid := strings.TrimSpace(orig.Payload.header("Message-ID")); mid != "" {
			refs := strings.Join(strings.Fields(orig.Payload.header("References")+" "+mid), " ")
			fmt.Fprintf(&b, "In-Reply-To: %s\r\nReferences: %s\r\n", mid, refs)
		}
		if subject == "" { // Gmail keeps a thread only when the subject matches
			subject = decodeHeader(orig.Payload.header("Subject"))
			if !reSubj.MatchString(subject) {
				subject = "Re: " + subject
			}
		}
	}
	if len(extraHeaders) > 0 {
		keys := make([]string, 0, len(extraHeaders))
		for k := range extraHeaders {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := extraHeaders[k]
			if k == "" || v == "" || strings.ContainsAny(k+v, "\r\n") {
				continue
			}
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
	}
	fmt.Fprintf(&b, "Subject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n",
		mime.QEncoding.Encode("utf-8", subject))
	enc := base64.StdEncoding.EncodeToString([]byte(text))
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	body["raw"] = base64.URLEncoding.EncodeToString([]byte(b.String()))
	var sent struct{ ID string }
	if err := do(ctx, cfg, sec, "POST", GmailBase+"/messages/send", body, &sent, apiTimeout); err != nil {
		return "", err
	}
	return sent.ID, nil
}

// WakeInboxHeader marks a wake notice that Landline put in the Inbox on purpose (see InsertWake). The Gmail
// source leaves such a notice where it is instead of archiving it.
const WakeInboxHeader = "X-Landline-Wake-Inbox"

// InsertWake inserts a metadata-only wake message directly into the mailbox via Gmail messages.insert.
// By default it carries no INBOX, UNREAD, or SENT labels, so it never clutters Inbox or Sent. With inbox
// it carries INBOX and UNREAD: some Gmail event triggers (found live with ChatGPT Dots) never fire on mail
// that is archived and read when it arrives, and do fire on the same notice in the Inbox.
// Either way Landline trashes the notice after batch_read.
func InsertWake(ctx context.Context, cfg Config, sec Secrets, fromHeader, to, subject, text string, extraHeaders map[string]string, inbox bool) (string, error) {
	if cfg.Mode == "imap" || !cfg.Archive {
		return "", fmt.Errorf("%w (%s): reconnect Gmail with modify/archive permission for single-account archived wakes", ErrArchiveOff, cfg.Email)
	}
	if strings.ContainsAny(fromHeader+to+subject, "\r\n") {
		return "", errors.New("from, recipient, and subject must each be one line")
	}
	if _, err := mail.ParseAddress(fromHeader); err != nil {
		return "", fmt.Errorf("from address is not valid: %v", err)
	}
	if _, err := mail.ParseAddressList(to); err != nil {
		return "", fmt.Errorf("recipient is not a valid address: %v", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\nDate: %s\r\n", fromHeader, to, time.Now().UTC().Format(time.RFC1123Z))
	labels := []string{}
	if inbox {
		labels = []string{"INBOX", "UNREAD"}
		fmt.Fprintf(&b, "%s: 1\r\n", WakeInboxHeader)
	}
	if len(extraHeaders) > 0 {
		keys := make([]string, 0, len(extraHeaders))
		for k := range extraHeaders {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := extraHeaders[k]
			if k == "" || v == "" || strings.ContainsAny(k+v, "\r\n") {
				continue
			}
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
	}
	fmt.Fprintf(&b, "Subject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n",
		mime.QEncoding.Encode("utf-8", subject))
	enc := base64.StdEncoding.EncodeToString([]byte(text))
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	body := map[string]any{
		"raw":      base64.URLEncoding.EncodeToString([]byte(b.String())),
		"labelIds": labels,
	}
	var inserted struct{ ID string }
	if err := do(ctx, cfg, sec, "POST", GmailBase+"/messages", body, &inserted, apiTimeout); err != nil {
		return "", scopeError(err, cfg)
	}
	return inserted.ID, nil
}

// isLandlineWakeMessage reports whether m is a Landline-generated metadata-only wake email (for Muse, Dots,
// etc.), which Landline must ignore on ingest so self-sent wakes never trigger a feedback loop.
// shouldArchiveWake says whether the Gmail source moves a Landline wake notice out of the Inbox. A notice that
// Landline put in the Inbox on purpose (WakeInboxHeader) stays there until Landline trashes it after batch_read.
func shouldArchiveWake(m *message, cfg Config) bool {
	return cfg.Archive && hasLabel(m.LabelIDs, "INBOX") && strings.TrimSpace(m.Payload.header(WakeInboxHeader)) != "1"
}

func isLandlineWakeMessage(m *message) bool {
	if m == nil {
		return false
	}
	if strings.TrimSpace(m.Payload.header("X-Landline-Wake")) == "1" {
		return true
	}
	subj := strings.TrimSpace(decodeHeader(m.Payload.header("Subject")))
	return strings.HasPrefix(subj, "Landline wake:") || strings.HasPrefix(subj, "Landline wake [")
}
