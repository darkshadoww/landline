package gmailapi

// Archive tests. The client code talks over HTTP to the local Gmail of gmail_test.go, which keeps labels as
// Gmail does and can be told to misbehave, so the check after the change is proven too.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func archiveRig(t *testing.T) *rig {
	r := newRig(t, "me@example.com")
	r.cfg.Archive = true
	return r
}

func (g *google) labels(id string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	l, _ := g.msgs[id]["labelIds"].([]string)
	return strings.Join(l, ",")
}

func (g *google) modifies() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string{}, g.modifyBody...)
}

// writes lists every Gmail request that is not a GET.
func (g *google) writes() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, r := range g.requests {
		if !strings.HasPrefix(r, "GET ") {
			out = append(out, r)
		}
	}
	return strings.Join(out, ",")
}

func TestArchiveRemovesOnlyTheInboxLabel(t *testing.T) {
	r := archiveRig(t)
	r.g.deliver(textMsg("m1", []string{"UNREAD", "CATEGORY_PROMOTIONS", "INBOX"}, "News <news@example.com>", "Weekly news", "hello"), false)
	r.g.deliver(textMsg("m2", []string{"CATEGORY_UPDATES", "INBOX", "IMPORTANT"}, "Shop <orders@example.com>", "Your receipt", "thanks"), false)
	r.g.deliver(textMsg("m3", []string{"UNREAD", "CATEGORY_PROMOTIONS"}, "News <news@example.com>", "Old news", "hello"), false)

	if err := Archive(ctx10(t), r.cfg, r.sec, "m1"); err != nil {
		t.Fatal(err)
	}
	bodies := r.g.modifies()
	if len(bodies) != 1 || bodies[0] != `{"removeLabelIds":["INBOX"]}` {
		t.Fatalf("request bodies: %q, want exactly one {\"removeLabelIds\":[\"INBOX\"]}", bodies)
	}
	if got := r.g.labels("m1"); got != "UNREAD,CATEGORY_PROMOTIONS" {
		t.Errorf("labels of m1 after the archive: %s (unread must stay unread, the category must stay)", got)
	}
	if got := r.g.writes(); got != "POST messages/m1/modify" {
		t.Errorf("requests that change the mailbox: %q, want one modify", got)
	}
	r.g.mu.Lock()
	reqs := strings.Join(r.g.requests, ",")
	r.g.mu.Unlock()
	if reqs != "GET messages/m1,POST messages/m1/modify,GET messages/m1" {
		t.Errorf("requests: %s, want read, modify, read", reqs)
	}

	// A read message stays read, and the label IMPORTANT does not stop an archive.
	if err := Archive(ctx10(t), r.cfg, r.sec, "m2"); err != nil {
		t.Fatal(err)
	}
	if got := r.g.labels("m2"); got != "CATEGORY_UPDATES,IMPORTANT" {
		t.Errorf("labels of m2: %s", got)
	}
	// A message that is not in the inbox is a success with no request that changes anything.
	if err := Archive(ctx10(t), r.cfg, r.sec, "m3"); err != nil {
		t.Fatal(err)
	}
	if err := Archive(ctx10(t), r.cfg, r.sec, "m1"); err != nil { // a second call for the same message
		t.Fatal(err)
	}
	if n := len(r.g.modifies()); n != 2 {
		t.Errorf("%d modify requests, want 2: an archived message must not be changed again", n)
	}
	for _, b := range r.g.modifies() {
		if b != `{"removeLabelIds":["INBOX"]}` {
			t.Errorf("request body %q", b)
		}
	}
	// A message that is gone, and no message id.
	if err := Archive(ctx10(t), r.cfg, r.sec, "nope"); !isStatus(err, 404) {
		t.Errorf("a missing message: %v", err)
	}
	if err := Archive(ctx10(t), r.cfg, r.sec, " "); err == nil {
		t.Error("an empty id was accepted")
	}
	// An expired access token is refreshed and the archive still happens once.
	r.g.deliver(textMsg("m4", []string{"UNREAD", "INBOX"}, "News <news@example.com>", "More news", "hello"), false)
	r.g.mu.Lock()
	r.g.token = ""
	r.g.mu.Unlock()
	if err := Archive(ctx10(t), r.cfg, r.sec, "m4"); err != nil || r.g.labels("m4") != "UNREAD" {
		t.Errorf("after a token refresh: err %v, labels %s", err, r.g.labels("m4"))
	}
}

func TestArchiveRefusesByLabel(t *testing.T) {
	r := archiveRig(t)
	for _, label := range []string{"SENT", "DRAFT", "TRASH", "SPAM", "STARRED"} {
		id := "m-" + strings.ToLower(label)
		r.g.deliver(textMsg(id, []string{"UNREAD", "INBOX", label}, "Maya <maya@example.com>", "Hello", "text"), false)
		err := Archive(ctx10(t), r.cfg, r.sec, id)
		var na *NotArchivable
		if !errors.Is(err, ErrNotArchivable) || !errors.As(err, &na) || na.Label != label || !strings.Contains(err.Error(), label) {
			t.Errorf("%s: err = %v, want ErrNotArchivable that names the label", label, err)
		}
		if got := r.g.labels(id); got != "UNREAD,INBOX,"+label {
			t.Errorf("%s: labels changed to %s", label, got)
		}
	}
	if n := len(r.g.modifies()); n != 0 || r.g.writes() != "" {
		t.Fatalf("a refused message got %d modify requests (%s)", n, r.g.writes())
	}
	// Labels that do not stop an archive.
	for _, label := range []string{"IMPORTANT", "CATEGORY_SOCIAL", "Label_42"} {
		id := "ok-" + label
		r.g.deliver(textMsg(id, []string{"INBOX", label}, "News <news@example.com>", "News", "text"), false)
		if err := Archive(ctx10(t), r.cfg, r.sec, id); err != nil || r.g.labels(id) != label {
			t.Errorf("%s: err %v, labels %s", label, err, r.g.labels(id))
		}
	}
}

func TestArchiveVerifiesTheResult(t *testing.T) {
	for _, c := range []struct {
		mode, want string
		labels     []string
	}{
		{"ignore", "still in the inbox", []string{"UNREAD", "INBOX"}},
		{"trash", "label TRASH after the change", []string{"UNREAD", "INBOX"}},
		{"unread", "unread state of the message changed", []string{"INBOX"}},
	} {
		r := archiveRig(t)
		r.g.modifyMode = c.mode
		r.g.deliver(textMsg("m1", c.labels, "News <news@example.com>", "News", "text"), false)
		err := Archive(ctx10(t), r.cfg, r.sec, "m1")
		if !errors.Is(err, ErrArchiveNotVerified) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("server mode %s: err = %v, want ErrArchiveNotVerified with %q", c.mode, err, c.want)
		}
		if errors.Is(err, ErrNotArchivable) || errors.Is(err, ErrArchiveScope) {
			t.Errorf("server mode %s: wrong error kind: %v", c.mode, err)
		}
	}
	// Read-race relaxation: if the message was UNREAD and the user read it during the modify window
	// (UNREAD disappeared, INBOX removed, TRASH absent), Archive succeeds!
	rRead := archiveRig(t)
	rRead.g.modifyMode = "read"
	rRead.g.deliver(textMsg("m-read-race", []string{"UNREAD", "INBOX"}, "News <news@example.com>", "News", "text"), false)
	if err := Archive(ctx10(t), rRead.cfg, rRead.sec, "m-read-race"); err != nil {
		t.Errorf("benign UNREAD->read race during archive must succeed: %v", err)
	}
	// TRASH wins over the other findings: it is the one the user must act on.
	r := archiveRig(t)
	r.g.modifyMode = "trash"
	r.g.deliver(textMsg("m2", []string{"INBOX"}, "News <news@example.com>", "News", "text"), false)
	if err := Archive(ctx10(t), r.cfg, r.sec, "m2"); err == nil || !strings.Contains(err.Error(), "move the message back") {
		t.Errorf("TRASH after the change must come with the fix: %v", err)
	}
	// The message cannot be read after the change: the result is unknown, and the error says so.
	r = archiveRig(t)
	r.g.modifyMode = "vanish"
	r.g.deliver(textMsg("m3", []string{"INBOX"}, "News <news@example.com>", "News", "text"), false)
	if err := Archive(ctx10(t), r.cfg, r.sec, "m3"); !errors.Is(err, ErrArchiveNotVerified) || !strings.Contains(err.Error(), "did not open after the change") {
		t.Errorf("no second read: %v", err)
	}
}

func TestArchiveNeedsTheModifyScope(t *testing.T) {
	// Off: no request at all.
	r := newRig(t, "me@example.com")
	r.g.deliver(textMsg("m1", []string{"UNREAD", "INBOX"}, "News <news@example.com>", "News", "text"), false)
	for _, cfg := range []Config{r.cfg, {Email: "me@example.com", ClientID: "client-id", Mode: "imap", Archive: true}} {
		err := Archive(ctx10(t), cfg, r.sec, "m1")
		if !errors.Is(err, ErrArchiveOff) || !strings.Contains(err.Error(), "run gmail-setup again with --archive") {
			t.Errorf("archive off (mode %q): %v", cfg.Mode, err)
		}
	}
	r.g.mu.Lock()
	n := len(r.g.requests)
	r.g.mu.Unlock()
	if n != 0 || r.g.labels("m1") != "UNREAD,INBOX" {
		t.Fatalf("archive is off, but %d requests went out", n)
	}

	// On, but the saved sign-in is older than the setting: Google answers 403 for the change.
	r.cfg.Archive = true
	r.g.failNext("modify:m1", forbidden)
	err := Archive(ctx10(t), r.cfg, r.sec, "m1")
	if !errors.Is(err, ErrArchiveScope) {
		t.Fatalf("err = %v, want ErrArchiveScope", err)
	}
	for _, want := range []string{"Fix: run gmail-setup again with --archive", "landline email gmail-setup --email me@example.com --project p1", "--archive)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q: %v", want, err)
		}
	}
	if r.g.labels("m1") != "UNREAD,INBOX" || len(r.g.modifies()) != 1 {
		t.Errorf("after the refusal: labels %s, %d modify requests (no retry is useful)", r.g.labels("m1"), len(r.g.modifies()))
	}
	// A 403 for another reason is not reported as a scope problem, and a quota 403 is tried again.
	r.g.failNext("modify:m1", apiDisabled)
	if err := Archive(ctx10(t), r.cfg, r.sec, "m1"); err == nil || errors.Is(err, ErrArchiveScope) || !isStatus(err, 403) {
		t.Errorf("API disabled: %v", err)
	}
	r.g.failNext("modify:m1", userRate)
	if err := Archive(ctx10(t), r.cfg, r.sec, "m1"); err != nil || r.g.labels("m1") != "UNREAD" {
		t.Errorf("after one quota answer: err %v, labels %s", err, r.g.labels("m1"))
	}

	// The scope is asked for only when the setting is on.
	base := Config{Email: "me@example.com", ClientID: "client-id", Project: "p1"}
	with := base
	with.Archive = true
	if strings.Contains(base.scopes(), "gmail.modify") || base.scopes() != scopes {
		t.Errorf("a sign-in without archive asks for %q", base.scopes())
	}
	if with.scopes() != scopes+" "+ModifyScope || ModifyScope != "https://www.googleapis.com/auth/gmail.modify" {
		t.Errorf("a sign-in with archive asks for %q", with.scopes())
	}
	if imap := (Config{Mode: "imap", Archive: true}); strings.Contains(imap.scopes(), "gmail.modify") {
		t.Errorf("an IMAP sign-in asks for %q", imap.scopes())
	}
	for _, s := range []string{"mail.google.com", "gmail.metadata", "gmail.labels", "gmail.settings"} {
		if strings.Contains(with.scopes(), s) {
			t.Errorf("the Gmail API sign-in asks for a scope with %q", s)
		}
	}
}

func TestSignInAsksForModifyOnlyWithArchive(t *testing.T) {
	for _, archive := range []bool{false, true} {
		g := startGoogle(t, "me@example.com")
		openBrowser = browser(false)
		sec, saved := memSecrets(nil)
		cfg := Config{Email: "me@example.com", ClientID: "client-id", Project: "p1", Archive: archive}
		read := captureStderr(t)
		err := Authorize(ctx10(t), cfg, "client-secret", sec)
		read()
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := saved.Load(refreshKey("me@example.com")); !ok {
			t.Fatal("no refresh token was saved")
		}
		withModify, without := g.count("scope:"+scopes+" "+ModifyScope), g.count("scope:"+scopes)
		if archive && (withModify != 1 || without != 0) {
			t.Errorf("archive on: the sign-in page got the modify scope %d times, the plain scopes %d times", withModify, without)
		}
		if !archive && (withModify != 0 || without != 1) {
			t.Errorf("archive off: the sign-in page got the modify scope %d times, the plain scopes %d times", withModify, without)
		}
	}
	// The setting is saved under the name "archive", and an old saved config reads as off.
	var old Config
	if err := json.Unmarshal([]byte(`{"Email":"me@example.com","Project":"p1"}`), &old); err != nil || old.Archive {
		t.Errorf("an old config: %+v %v", old, err)
	}
	var on Config
	if err := json.Unmarshal([]byte(`{"Email":"me@example.com","archive":true}`), &on); err != nil || !on.Archive {
		t.Errorf("a config with archive: %+v %v", on, err)
	}
	if b, _ := json.Marshal(on); !strings.Contains(string(b), `"archive":true`) {
		t.Errorf("saved config: %s", b)
	}
}

// TestNoRequestCanDeleteOrBinMail reads the source of this package (not the tests). No Gmail path that
// deletes a message or moves user mail to the bin may appear; Archive removes INBOX only, labels.go manages
// user triage labels + UNREAD on threads without ever adding TRASH or SPAM, and wake.go has the single
// verified /trash endpoint strictly gated on Landline's own X-Landline-Wake: 1 header.
func TestNoRequestCanDeleteOrBinMail(t *testing.T) {
	forbidden := regexp.MustCompile(`(?i)/(trash|untrash|delete|batchDelete|batchModify)\b|\b(batchDelete|batchModify|untrash)\b|(?-i:"DELETE")|http\.MethodDelete|addLabelIds.*(TRASH|SPAM)`)
	forbiddenWake := regexp.MustCompile(`(?i)/(untrash|delete|batchDelete|batchModify)\b|\b(batchDelete|batchModify|untrash)\b|(?-i:"DELETE")|http\.MethodDelete|addLabelIds.*(TRASH|SPAM)`)
	var files []string
	for _, pattern := range []string{"*.go", "gmailtest/*.go"} {
		m, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	scanned, modifyLines, wakeTrashLines := 0, 0, 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		scanned++
		isWake := filepath.Base(f) == "wake.go"
		for i, line := range strings.Split(string(b), "\n") {
			if isWake {
				if m := forbiddenWake.FindString(line); m != "" {
					t.Errorf("%s:%d contains %q: wake.go must never permanently delete mail", f, i+1, m)
				}
				if strings.Contains(line, `"/trash"`) {
					wakeTrashLines++
				}
			} else if m := forbidden.FindString(line); m != "" {
				t.Errorf("%s:%d contains %q: this package must never delete or bin mail", f, i+1, m)
			}
			if strings.Contains(line, `"/modify"`) {
				modifyLines++
			}
			if strings.Contains(line, "removeLabelIds") && !strings.Contains(line, "`json:\"removeLabelIds") {
				t.Errorf("%s:%d: removeLabelIds appears outside a typed modify request struct", f, i+1)
			}
		}
	}
	if scanned < 6 {
		t.Fatalf("only %d source files were read: the test looks in the wrong folder", scanned)
	}
	if modifyLines != 2 {
		t.Errorf("%d places build a modify request, want exactly 2 (Archive and TriageThread)", modifyLines)
	}
	if wakeTrashLines != 1 {
		t.Errorf("%d places in wake.go build a /trash request, want exactly 1 (TrashWake)", wakeTrashLines)
	}
	// The scan itself works: it finds each forbidden form.
	for _, bad := range []string{`GmailBase + "/messages/" + id + "/trash"`, `"/messages/batchDelete"`, `http.NewRequest("DELETE", u, nil)`, `u := base + "/threads/" + id + "/trash"`,
		`"/messages/" + id + "/delete"`, `{"addLabelIds":["TRASH"]}`, `"/messages/" + id + "/untrash"`} {
		if !forbidden.MatchString(bad) {
			t.Errorf("the scan does not catch %s", bad)
		}
	}
	// The only labels Archive may send are in this body.
	if got := fmt.Sprintf("%+v", archiveBody{RemoveLabelIds: []string{"INBOX"}}); got != "{RemoveLabelIds:[INBOX]}" {
		t.Errorf("request type: %s", got)
	}
}
