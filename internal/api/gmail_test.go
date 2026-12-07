package api

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/delty/landline/internal/gmailapi"
	"github.com/delty/landline/internal/gmailapi/gmailtest"
	"github.com/delty/landline/internal/osx"
)

// Every Gmail test runs against the Google on loopback and the recording gcloud of package gmailtest, with its
// own Keychain service. Nothing here reaches Google, Google Cloud or the Keychain service "landline".

const outside = "X-Forwarded-For" // with this header a request counts as one from outside

type gmailEnv struct {
	*env
	g     *gmailtest.Google
	calls string // the file with the gcloud command lines
}

func startGmail(t *testing.T, email, gcloudCases string) *gmailEnv {
	e := start(t)
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-gmail")
	keys := []string{"gmail:" + email + ":refresh", "gmail:" + email + ":client_secret"}
	for _, k := range keys {
		osx.DeleteSecret(k)
	}
	t.Cleanup(func() {
		for _, k := range keys {
			osx.DeleteSecret(k)
		}
	})
	oldWait, oldPoll := gmailSetupWait, gmailHealthPoll
	gmailHealthPoll = 20 * time.Millisecond
	t.Cleanup(func() { gmailSetupWait, gmailHealthPoll = oldWait, oldPoll })
	g := gmailtest.Start(t, email) // after start: its cleanup stops the source before the store closes
	t.Cleanup(func() { e.s.StopGmailJobs() })
	return &gmailEnv{e, g, gmailtest.Gcloud(t, gcloudCases)}
}

func (e *gmailEnv) setup(body map[string]any) (int, map[string]any) {
	if _, set := body["push"]; !set { // the test mailboxes are on example.com, which the setup takes for a Workspace
		body["push"] = false
	}
	code, out, _ := e.do("POST", "/v1/gmail/setup", "admin-secret", body)
	return code, out
}

// progress polls the progress endpoint until the setup reaches one of the wanted states.
func (e *gmailEnv) progress(email string, want ...string) map[string]any {
	e.t.Helper()
	var out map[string]any
	seen := []string{}
	for i := 0; i < 500; i++ {
		var code int
		code, out, _ = e.do("GET", "/v1/gmail/setup?email="+url.QueryEscape(email), "admin-secret", nil)
		if code != 200 {
			e.t.Fatalf("progress: HTTP %d %v", code, out)
		}
		st, _ := out["state"].(string)
		if len(seen) == 0 || seen[len(seen)-1] != st {
			seen = append(seen, st)
		}
		for _, w := range want {
			if st == w {
				return out
			}
		}
		if st == "failed" {
			e.t.Fatalf("setup failed: %v (fix: %v), steps %v", out["error"], out["fix"], out["steps"])
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.t.Fatalf("timed out after 10 s waiting for state %v; states seen: %v; last: %v", want, seen, out)
	return nil
}

func (e *gmailEnv) accounts() []map[string]any {
	e.t.Helper()
	code, out, _ := e.do("GET", "/v1/gmail?gcloud=0", "admin-secret", nil)
	if code != 200 {
		e.t.Fatalf("GET /v1/gmail: HTTP %d %v", code, out)
	}
	return eventsOf(out, "accounts")
}

func noUpperKeys(t *testing.T, where string, v any) {
	t.Helper()
	var bad []string
	upperKeys("", v, &bad)
	if len(bad) > 0 {
		t.Errorf("%s has keys that are not snake_case: %v", where, bad)
	}
}

func stepNames(v any) string {
	names := []string{}
	list, _ := v.([]any)
	for _, x := range list {
		m, _ := x.(map[string]any)
		names = append(names, m["name"].(string))
	}
	return strings.Join(names, " | ")
}

// ---- the webhook's own rate bucket ----

func TestGmailWebhookHasItsOwnRateBucket(t *testing.T) {
	e := start(t)
	hook := func() (int, http.Header) {
		code, _, hdr := e.do("POST", "/webhooks/gmail/0123abcd", "", map[string]any{}, outside, "203.0.113.9")
		return code, hdr
	}
	// A burst of notifications is past the shared limit of 120 and is not refused. (404: no such mailbox.)
	for i := 0; i < 130; i++ {
		if code, _ := hook(); code != 404 {
			t.Fatalf("webhook request %d: HTTP %d, want 404", i+1, code)
		}
	}
	// The burst used nothing of the shared bucket: 120 tokenless requests still pass, the rest do not.
	limited := 0
	for i := 0; i < 130; i++ {
		code, _, _ := e.do("POST", "/mcp", "", map[string]any{}, outside, "203.0.113.9")
		if code == 429 {
			limited++
		} else if code != 401 {
			t.Fatalf("/mcp request %d: HTTP %d", i+1, code)
		}
	}
	if limited != 10 {
		t.Fatalf("%d of 130 tokenless /mcp requests were limited, want 10", limited)
	}
	// The shared bucket is full now. The webhook still answers.
	if code, _ := hook(); code != 404 {
		t.Fatalf("webhook after the shared bucket filled: HTTP %d, want 404", code)
	}
	// Google's token on a webhook request is no Landline token; it must not count against the shared bucket either.
	if code, _, _ := e.do("POST", "/webhooks/gmail/0123abcd", "eyJhbGciOiJSUzI1NiJ9.e30.c2ln", map[string]any{}, outside, "203.0.113.9"); code != 404 {
		t.Fatalf("webhook with a bearer token: HTTP %d, want 404", code)
	}
	// Its own limit is 600 a minute; the answer says when to come back.
	for i := 132; i < gmailHookPerMinute; i++ {
		if code, _ := hook(); code != 404 {
			t.Fatalf("webhook request %d: HTTP %d, want 404", i+1, code)
		}
	}
	code, hdr := hook()
	if code != 429 || hdr.Get("Retry-After") == "" {
		t.Fatalf("webhook request 601: HTTP %d, Retry-After %q; want 429 with Retry-After", code, hdr.Get("Retry-After"))
	}
	// A local request is never limited.
	if code, _, _ := e.do("POST", "/webhooks/gmail/0123abcd", "", map[string]any{}); code != 404 {
		t.Fatalf("local webhook request: HTTP %d", code)
	}
}

// ---- who may call the admin endpoints ----

func TestGmailAdminNeedsTheAdminTokenAndThisMac(t *testing.T) {
	e := startGmail(t, "guard@example.com", "")
	agent := e.agent("a", "email:read")
	for _, c := range []struct{ method, path string }{
		{"GET", "/v1/gmail"}, {"DELETE", "/v1/gmail?email=guard@example.com"},
		{"POST", "/v1/gmail/setup"}, {"GET", "/v1/gmail/setup?email=guard@example.com"}, {"DELETE", "/v1/gmail/setup?email=guard@example.com"},
		{"POST", "/v1/gmail/recover"},
	} {
		body := map[string]any{"email": "guard@example.com", "project": "p1", "client_json": gmailtest.ClientJSON}
		if code, out, _ := e.do(c.method, c.path, "", body); code != 401 || out["fix"] == "" {
			t.Errorf("%s %s without a token: HTTP %d %v", c.method, c.path, code, out)
		}
		if code, _, _ := e.do(c.method, c.path, agent, body); code != 401 {
			t.Errorf("%s %s with an agent token: HTTP %d", c.method, c.path, code)
		}
		if code, _, _ := e.do(c.method, c.path, "admin-secret", body, outside, "203.0.113.9"); code != 404 {
			t.Errorf("%s %s with the admin token from outside: HTTP %d, want 404", c.method, c.path, code)
		}
		if code, _, _ := e.do(c.method, c.path, "admin-secret", body, "Host", "landline.example.com"); code == 200 {
			t.Errorf("%s %s with the admin token and a public host name: HTTP 200", c.method, c.path)
		}
	}
	if calls := gmailtest.Calls(e.calls); len(calls) > 0 {
		t.Errorf("a refused request ran gcloud: %v", calls)
	}
	if e.g.Count("auth")+e.g.Count("token")+e.g.Count("watch")+e.g.Count("stop") > 0 {
		t.Error("a refused request reached Google")
	}
}

// ---- setup, list, recover, remove ----

func TestGmailSetupListRecoverRemove(t *testing.T) {
	const email = "me@example.com"
	e := startGmail(t, email, "")
	hash := gmailapi.AccountHash(email)

	code, out := e.setup(map[string]any{"email": email, "project": "p1", "client_json": gmailtest.ClientJSON})
	if code != 200 || out["state"] != "signing_in" {
		t.Fatalf("setup: HTTP %d %v", code, out)
	}
	noUpperKeys(t, "POST /v1/gmail/setup", out)
	authorize, _ := out["authorize_url"].(string)
	if !strings.HasPrefix(authorize, e.g.URL+"/auth?") || !strings.Contains(authorize, "code_challenge=") || strings.Contains(authorize, "client-secret") {
		t.Fatalf("authorize_url = %q", authorize)
	}
	if names := stepNames(out["steps"]); !strings.Contains(names, "gcloud sign-in") || !strings.Contains(names, "let Gmail publish to the topic") { // the mailbox's subscription comes after the sign-in
		t.Fatalf("steps so far: %s", names)
	}
	// Only one setup for a mailbox at a time.
	if code, again := e.setup(map[string]any{"email": email, "project": "p1", "client_json": gmailtest.ClientJSON}); code != 409 || again["fix"] == "" || again["state"] != "signing_in" {
		t.Fatalf("second setup while the first runs: HTTP %d %v", code, again)
	}
	if e.g.Count("auth") != 0 || len(e.accounts()) != 0 {
		t.Fatal("the mailbox was saved before the sign-in")
	}
	p := e.progress(email, "signing_in")
	if p["authorize_url"] != authorize {
		t.Fatalf("progress shows another address: %v", p["authorize_url"])
	}
	// The user signs in.
	if err := gmailtest.Browse(authorize); err != nil {
		t.Fatal(err)
	}
	done := e.progress(email, "done")
	noUpperKeys(t, "GET /v1/gmail/setup", done)
	if done["authorize_url"] != "" || done["error"] != "" {
		t.Fatalf("done: %v", done)
	}
	if names := stepNames(done["steps"]); !strings.Contains(names, "Google sign-in") || !strings.Contains(names, "watching "+email) {
		t.Fatalf("steps: %s", names)
	}
	if v, err := osx.GetSecret("gmail:" + email + ":refresh"); err != nil || v != "refresh-new" {
		t.Fatalf("the refresh token is not in the test Keychain: %v", err)
	}
	if gmailapi.Running(email) == nil || e.g.Count("watch") != 1 {
		t.Fatalf("the source did not start: running=%v, watch calls=%d", gmailapi.Running(email) != nil, e.g.Count("watch"))
	}

	// The list.
	code, list, _ := e.do("GET", "/v1/gmail", "admin-secret", nil)
	noUpperKeys(t, "GET /v1/gmail", list)
	accts := eventsOf(list, "accounts")
	if code != 200 || len(accts) != 1 {
		t.Fatalf("GET /v1/gmail: HTTP %d %v", code, list)
	}
	a := accts[0]
	if a["email"] != email || a["state"] != "ok" || a["mode"] != "pull" || a["needs_recovery"] != false || a["project"] != "p1" ||
		a["subscription"] != "projects/p1/subscriptions/landline-gmail-pull-"+hash {
		t.Fatalf("account: %v", a)
	}
	if exp, err := time.Parse(time.RFC3339, a["watch_expiration"].(string)); err != nil || time.Until(exp) < 6*24*time.Hour {
		t.Fatalf("watch_expiration = %v", a["watch_expiration"])
	}
	if list["push_available"] != false || list["public_url"] != "" {
		t.Fatalf("push is offered without a public address: %v", list)
	}
	gc := eventsOf(list, "gcloud")
	if len(gc) != 3 || gc[1]["name"] != "gcloud account" || gc[1]["detail"] != "owner@example.com" || gc[2]["detail"] != "p-active" || gc[0]["ok"] != true {
		t.Fatalf("gcloud: %v", gc)
	}
	_, status, _ := e.do("GET", "/v1/status", "admin-secret", nil)
	noUpperKeys(t, "GET /v1/status", status)
	if g := eventsOf(status, "gmail"); len(g) != 1 || g[0]["mode"] != "pull" {
		t.Fatalf("status.gmail = %v", status["gmail"])
	}

	// A sign-in that is 6 days old gets the warning about apps in Testing.
	e.s.S.Set("gmail."+email+".token_created", time.Now().Add(-6*24*time.Hour-time.Hour).UTC().Format(time.RFC3339))
	// Google's reply at the sign-in named no end, so the app is published and the guess is not shown.
	if w := eventsOf(e.accounts()[0], "warnings"); len(w) != 1 || !strings.Contains(w[0]["text"].(string), "Workspace mailbox in pull mode") {
		t.Fatalf("warnings with a known end: %v", w)
	}
	e.s.S.Set("gmail."+email+".token_ends", "")
	if w := eventsOf(e.accounts()[0], "warnings"); len(w) != 2 || !strings.Contains(w[0]["text"].(string), "6 days old") || w[0]["fix"] == "" {
		t.Fatalf("warnings: %v", w)
	}
	e.s.S.Set("gmail."+email+".token_ends", time.Now().Add(3*24*time.Hour).UTC().Format(time.RFC3339))
	if w := eventsOf(e.accounts()[0], "warnings"); len(w) != 2 || !strings.Contains(w[0]["text"].(string), "in Testing") {
		t.Fatalf("warnings with an end: %v", w)
	}

	// Recover: only when the user asks, and only for a known mailbox.
	e.s.S.Set("gmail."+email+".needs_recovery", "2026-01-01T00:00:00Z")
	if a := e.accounts()[0]; a["needs_recovery"] != true {
		t.Fatalf("needs_recovery is not shown: %v", a)
	}
	if code, out, _ := e.do("POST", "/v1/gmail/recover", "admin-secret", map[string]any{"email": "nobody@example.com"}); code != 404 || out["fix"] == "" {
		t.Fatalf("recover of an unknown mailbox: HTTP %d %v", code, out)
	}
	code, rec, _ := e.do("POST", "/v1/gmail/recover", "admin-secret", map[string]any{"email": email})
	noUpperKeys(t, "POST /v1/gmail/recover", rec)
	if code != 200 || rec["history_id"] != "100" || e.s.S.Get("gmail."+email+".needs_recovery") != "" {
		t.Fatalf("recover: HTTP %d %v", code, rec)
	}

	// Switch to push from the dashboard. The sign-in made for pull holds a Google Cloud scope, so the user signs
	// in again, now with Gmail scopes only. The old pull subscription of this mailbox is deleted.
	e.s.S.Set("ingress.url", "https://home.example.ts.net")
	code, out = e.setup(map[string]any{"email": email, "project": "p1", "push": true, "client_json": gmailtest.ClientJSON})
	authorize, _ = out["authorize_url"].(string)
	if code != 200 || out["state"] != "signing_in" || out["mode"] != "push" || strings.Contains(authorize, "pubsub") || !strings.Contains(authorize, "gmail.readonly") {
		t.Fatalf("setup in push mode: HTTP %d %v", code, out)
	}
	if err := gmailtest.Browse(authorize); err != nil {
		t.Fatal(err)
	}
	done = e.progress(email, "done")
	if names := stepNames(done["steps"]); !strings.Contains(names, "removed the old pull subscription landline-gmail-pull-"+hash) || e.g.Count("auth") != 2 {
		t.Fatalf("steps: %s; sign-in pages opened: %d", names, e.g.Count("auth"))
	}
	if a := e.accounts()[0]; a["mode"] != "push" || a["push_endpoint"] != "https://home.example.ts.net/webhooks/gmail/"+hash || len(e.accounts()) != 1 {
		t.Fatalf("account after the switch: %v", a)
	}
	if _, list, _ := e.do("GET", "/v1/gmail?gcloud=0", "admin-secret", nil); list["push_available"] != true || list["gcloud"] != nil {
		t.Fatalf("list with a public address: %v", list)
	}
	// The webhook finds the mailbox that was added without a restart: the answer is 401 (no Google token), not 404.
	if code, _, _ := e.do("POST", "/webhooks/gmail/"+hash, "", map[string]any{}, outside, "203.0.113.9"); code != 401 {
		t.Fatalf("webhook for the new push mailbox: HTTP %d, want 401", code)
	}

	// Remove.
	if code, out, _ := e.do("DELETE", "/v1/gmail?email=nobody@example.com", "admin-secret", nil); code != 404 || out["fix"] == "" {
		t.Fatalf("remove of an unknown mailbox: HTTP %d %v", code, out)
	}
	before := len(gmailtest.Calls(e.calls))
	code, rm, _ := e.do("DELETE", "/v1/gmail?email="+email, "admin-secret", nil)
	noUpperKeys(t, "DELETE /v1/gmail", rm)
	if names := stepNames(rm["steps"]); code != 200 || rm["ok"] != true || !strings.Contains(names, "stop the Gmail watch") || !strings.Contains(names, "removed from Landline") {
		t.Fatalf("remove: HTTP %d %v", code, rm)
	}
	if e.g.Count("stop") != 1 {
		t.Errorf("users.stop calls = %d", e.g.Count("stop"))
	}
	calls := gmailtest.Calls(e.calls)[before:]
	for _, sub := range []string{"landline-gmail-pull-" + hash, "landline-gmail-push-" + hash} {
		if !gmailtest.Has(calls, "--project p1 pubsub subscriptions delete "+sub+" --quiet") {
			t.Errorf("missing delete of %s: %v", sub, calls)
		}
	}
	if len(calls) != 2 {
		t.Errorf("remove ran other gcloud commands: %v", calls)
	}
	for _, k := range []string{"gmail:" + email + ":refresh", "gmail:" + email + ":client_secret"} {
		if _, err := osx.GetSecret(k); err == nil {
			t.Errorf("Keychain item %s is still there", k)
		}
	}
	for _, k := range []string{"config", "health", "history_id", "watch_expiration", "token_created", "needs_recovery"} {
		if v := e.s.S.Get("gmail." + email + "." + k); v != "" {
			t.Errorf("gmail.%s.%s is still set", email, k)
		}
	}
	if len(e.accounts()) != 0 || gmailapi.Running(email) != nil {
		t.Error("the mailbox is still listed or its source still runs")
	}
	if code, _, _ := e.do("POST", "/webhooks/gmail/"+hash, "", map[string]any{}, outside, "203.0.113.9"); code != 404 {
		t.Errorf("webhook after remove: HTTP %d, want 404", code)
	}
	for _, l := range gmailtest.Calls(e.calls) {
		if strings.Contains(l, "topics delete") || strings.Contains(l, "auth login") || strings.Contains(l, "config set") {
			t.Errorf("gcloud %s", l)
		}
	}
}

// ---- requests that must not start anything ----

func TestGmailSetupRefusesBadInputWithAFix(t *testing.T) {
	e := startGmail(t, "bad@example.com", "")
	for name, body := range map[string]map[string]any{
		"not a client file":   {"email": "bad@example.com", "project": "p1", "client_json": "this is not JSON"},
		"a web client":        {"email": "bad@example.com", "project": "p1", "client_json": `{"web":{"client_id":"x","client_secret":"y"}}`},
		"no installed client": {"email": "bad@example.com", "project": "p1", "client_json": `{"other":1}`},
		"no client secret":    {"email": "bad@example.com", "project": "p1", "client_json": `{"installed":{"client_id":"x"}}`},
		"not an address":      {"email": "Me <bad@example.com>", "project": "p1", "client_json": gmailtest.ClientJSON},
		"push with no public": {"email": "bad@example.com", "project": "p1", "push": true, "client_json": gmailtest.ClientJSON},
	} {
		code, out := e.setup(body)
		if fix, _ := out["fix"].(string); code != 400 || out["error"] == "" || fix == "" {
			t.Errorf("%s: HTTP %d %v", name, code, out)
		}
		noUpperKeys(t, name, out)
	}
	if code, out, _ := e.do("GET", "/v1/gmail/setup?email=bad@example.com", "admin-secret", nil); code != 404 || out["fix"] == "" {
		t.Errorf("progress of a setup that never started: HTTP %d %v", code, out)
	}
	if calls := gmailtest.Calls(e.calls); len(calls) > 0 {
		t.Errorf("a refused setup ran gcloud: %v", calls)
	}
}

func TestGmailSetupReportsAFailedStepWithItsFix(t *testing.T) {
	e := startGmail(t, "fail@example.com", `  "auth list"*) echo "ERROR: (gcloud.auth.list) You do not currently have an active account selected." >&2; exit 1;;`)
	code, out := e.setup(map[string]any{"email": "fail@example.com", "project": "p1", "client_json": gmailtest.ClientJSON})
	// gcloud is not signed in: Landline starts the sign-in itself; with this stand-in gcloud that ends with no account.
	out = e.progress("fail@example.com", "failed")
	if fix, _ := out["fix"].(string); code != 200 || out["state"] != "failed" || !strings.Contains(fix, "gcloud auth login") || out["error"] == "" {
		t.Fatalf("setup: HTTP %d %v", code, out)
	}
	noUpperKeys(t, "failed setup", out)
	steps := eventsOf(out, "steps")
	if last := steps[len(steps)-1]; last["ok"] != false || !strings.Contains(last["fix"].(string), "gcloud auth login") {
		t.Fatalf("last step: %v", last)
	}
	if gmailtest.Has(gmailtest.Calls(e.calls), "pubsub") || len(e.accounts()) != 0 {
		t.Error("setup went on after the failed step")
	}
	// A failed setup does not block the next one.
	if code, _ := e.setup(map[string]any{"email": "fail@example.com", "project": "p1", "client_json": gmailtest.ClientJSON}); code != 200 {
		t.Fatalf("setup after a failed one: HTTP %d", code)
	}
}

func TestGmailSetupWithoutAClientFileStopsAtTheConsoleSteps(t *testing.T) {
	e := startGmail(t, "new@example.com", "")
	// The dashboard never takes gcloud's active project by itself: the project is named here. (With no project
	// the setup makes a new one.)
	code, out := e.setup(map[string]any{"email": "new@example.com", "project": "p-active"})
	if code != 200 || out["state"] != "needs_client" || out["fix"] == "" {
		t.Fatalf("setup: HTTP %d %v", code, out)
	}
	noUpperKeys(t, "needs_client", out)
	cs := eventsOf(out, "console_steps")
	if len(cs) != 2 || !strings.Contains(cs[1]["detail"].(string), "project=p-active") {
		t.Fatalf("console_steps: %v", cs)
	}
	if !gmailtest.Has(gmailtest.Calls(e.calls), "pubsub topics create landline-gmail --project p-active --quiet") {
		t.Errorf("the topic was not created in the active project: %v", gmailtest.Calls(e.calls))
	}
	if e.g.Count("auth")+e.g.Count("token") != 0 || len(e.accounts()) != 0 {
		t.Error("a setup without a client file went on to the sign-in")
	}
}

func TestGmailSetupCanBeStoppedWhileItWaitsForTheSignIn(t *testing.T) {
	const email = "stop@example.com"
	e := startGmail(t, email, "")
	if code, out := e.setup(map[string]any{"email": email, "project": "p1", "client_json": gmailtest.ClientJSON}); code != 200 || out["state"] != "signing_in" {
		t.Fatalf("setup: HTTP %d %v", code, out)
	}
	if code, _, _ := e.do("DELETE", "/v1/gmail/setup?email="+email, "admin-secret", nil); code != 200 {
		t.Fatalf("stop: HTTP %d", code)
	}
	var out map[string]any
	for i := 0; i < 250; i++ {
		if _, out, _ = e.do("GET", "/v1/gmail/setup?email="+email, "admin-secret", nil); out["state"] == "failed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if out["state"] != "failed" || out["fix"] == "" || out["authorize_url"] != "" {
		t.Fatalf("after the stop: %v", out)
	}
	if len(e.accounts()) != 0 {
		t.Error("a stopped setup saved the mailbox")
	}
	if _, err := osx.GetSecret("gmail:" + email + ":refresh"); err == nil {
		t.Error("a stopped setup saved a sign-in")
	}
}
