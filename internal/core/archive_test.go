package core

// Tests for buckets and incident flags and the archive rules. The pipeline and the store are the
// real ones. The stand-ins are the two outside programs: the decision model (Decide) and the mailbox (Archive).

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/delty/landline/internal/store"
)

// Landline has no keyword rules. A bucket follows from a fact of the event, never from its text.
func TestClassifyUsesFactsAndNotText(t *testing.T) {
	texts := []struct{ subject, text string }{
		{"Security alert", "We detected unauthorized access to your account. Review your recent activity now."},
		{"Fraud alert", "Fraud alert: did you attempt a purchase of $950.00 at an electronics store?"},
		{"New sign-in to your account", "You signed in on a new device. If this wasn't you, change your password right away."},
		{"Your verification code", "Your code is 123456. It expires in ten minutes."},
		{"Your receipt", "Thanks for your payment of $12.00."},
		{"Invitation: lunch", "You are invited to lunch on Friday at noon."},
		{"Weekly offer", "50% off this week only. Unsubscribe here."},
		{"Action required", "Your payment was declined. Update your card."},
		{"Your appointment", "Your prescription is ready for pickup."},
	}
	for _, c := range texts {
		for _, source := range []string{"email", "imessage"} {
			e := &store.Event{Source: source, Kind: "message", Subject: c.subject, Text: c.text}
			if got := Classify(e); got != "people" {
				t.Errorf("%s %q is bucket %s, want people: the text must not choose the bucket", source, c.subject+" / "+c.text, got)
			}
			if IsIncident(e) {
				t.Errorf("seen as an incident by its text: %q / %q", c.subject, c.text)
			}
		}
	}
	// A bucket that the publisher set stays, whatever the text says.
	for _, b := range Buckets {
		if got := Classify(&store.Event{Source: "email", Kind: "message", Bucket: b.ID, Text: "Your code is 123456"}); got != b.ID {
			t.Errorf("the publisher's bucket %s became %s", b.ID, got)
		}
	}
	// A bucket that Landline does not know is ignored. So is a bucket of the old design.
	for _, b := range []string{"nope", "calendar", "security", "money", "automated", "promotions", "codes"} {
		if got := Classify(&store.Event{Source: "email", Kind: "message", Bucket: b, Text: "hello"}); got != "people" {
			t.Errorf("the unknown bucket %s gave %s, want people", b, got)
		}
		if got := Classify(&store.Event{Source: "whatsapp", Kind: "message", Bucket: b, Meta: map[string]string{"group": "1"}}); got != "groups" {
			t.Errorf("the unknown bucket %s on a group message gave %s, want groups", b, got)
		}
	}
	if len(Buckets) != 4 {
		t.Errorf("%d buckets, want people, strangers, groups, echo", len(Buckets))
	}
	// A group chat is "groups", but a mention or a reply to the user is personal.
	if got := Classify(&store.Event{Source: "whatsapp", Kind: "message", Text: "lunch?", Meta: map[string]string{"group": "1"}}); got != "groups" {
		t.Errorf("a group message is bucket %s, want groups", got)
	}
	if got := Classify(&store.Event{Source: "whatsapp", Kind: "message", Text: "lunch?", Meta: map[string]string{"group": "1", "mentions_me": "1"}}); got != "people" {
		t.Errorf("a group message that names the user is bucket %s, want people", got)
	}
	// An incident is a flag that a publisher set: incident=1 or urgent=1. The bucket and the text do not count.
	if !IsIncident(&store.Event{Bucket: "people", Meta: map[string]string{"incident": "1"}}) {
		t.Error("meta incident=1 was ignored")
	}
	if !IsIncident(&store.Event{Bucket: "people", Meta: map[string]string{"urgent": "1"}}) {
		t.Error("meta urgent=1 was ignored")
	}
	if IsIncident(&store.Event{Bucket: "people", Text: "we detected unauthorized access"}) || IsIncident(nil) {
		t.Error("an event with no flag is not an incident")
	}
}

// Publish sets no flag and no bucket from the text. It keeps the flag that the publisher set. Every event
// that the agent can read goes into a wake batch, but not the user's own activity and not a muted chat.
func TestPublishSetsNoFlagAndWakesForEverythingButEchoAndMutedChats(t *testing.T) {
	p := pipeline(t)
	p.Known = func(*store.Event) bool { return false }
	p.agent("a", "none")
	p.S.SaveAgent(store.Agent{ID: "nomail", Kind: "none", Name: "nomail", Scopes: "events:read messages:read", Config: map[string]string{}}, store.Hash("token-nomail"))
	alert := &store.Event{Source: "email", Kind: "message", Actor: "no-reply@example.com", Subject: "Security alert",
		Text: "We detected unauthorized access to your account."}
	code := &store.Event{Source: "imessage", Kind: "message", Actor: "+15550100", Text: "Your code is 123456"}
	set := &store.Event{Source: "email", Kind: "message", Bucket: "security", Actor: "alerts@example.com", Subject: "Notice", Text: "See the details.",
		Meta: map[string]string{"incident": "1"}}
	own := &store.Event{Source: "imessage", Kind: "sent", Bucket: "echo", Actor: "me", Conversation: "+15550111", Text: "on my way"}
	big := &store.Event{Source: "whatsapp", Kind: "message", Actor: "+15550122", Conversation: "big-group", Text: "hello all",
		Meta: map[string]string{"group": "1", "members": "40"}}
	off := &store.Event{Source: "imessage", Kind: "message", Actor: "+15550133", Text: "hello"}
	p.S.SetJSON(MutedKey, map[string]bool{"imessage|+15550133": true})
	for _, e := range []*store.Event{alert, code, set, own, big, off} {
		if _, err := p.Publish(e); err != nil {
			t.Fatal(err)
		}
	}
	saved := p.S.EventsSince(0, 10)
	if len(saved) != 6 {
		t.Fatalf("saved %d events, want 6", len(saved))
	}
	// Mail with alarming words: bucket people, no flag.
	if saved[0].Bucket != "people" || saved[0].Meta["incident"] != "" || saved[0].Meta["urgent"] != "" || IsIncident(&saved[0]) {
		t.Errorf("the mail got a bucket or a flag from its text: bucket %s meta %v", saved[0].Bucket, saved[0].Meta)
	}
	// A text with a code from a sender who is not in the contacts: strangers.
	if saved[1].Bucket != "strangers" || IsIncident(&saved[1]) {
		t.Errorf("the text with a code is bucket %s meta %v, want strangers and no flag", saved[1].Bucket, saved[1].Meta)
	}
	// The publisher's flag stays. Its bucket of the old design does not.
	if saved[2].Bucket != "people" || saved[2].Meta["incident"] != "1" || !IsIncident(&saved[2]) {
		t.Errorf("the publisher's incident: bucket %s meta %v, want people and the flag", saved[2].Bucket, saved[2].Meta)
	}
	if saved[3].Bucket != "echo" || saved[4].Bucket != "groups" {
		t.Errorf("buckets: %s %s, want echo and groups", saved[3].Bucket, saved[4].Bucket)
	}
	woken := func(agent string) map[int64]bool {
		seqs := map[int64]bool{}
		for _, b := range p.S.BatchesInState("open") {
			if b.Mode != "wake" {
				t.Errorf("batch %s has mode %s", b.ID, b.Mode)
			}
			for _, e := range p.S.BatchEvents(b.ID) {
				if b.AgentID == agent {
					seqs[e.Seq] = true
				}
			}
		}
		return seqs
	}
	// The three received messages wake. The user's own message, the big group and the chat that is off do not.
	if got := woken("a"); len(got) != 3 || !got[saved[0].Seq] || !got[saved[1].Seq] || !got[saved[2].Seq] {
		t.Errorf("agent a: wake batches hold seqs %v, want the first three", got)
	}
	// An agent with no mail scope gets the text message only.
	if got := woken("nomail"); len(got) != 1 || !got[saved[1].Seq] {
		t.Errorf("agent nomail: wake batches hold seqs %v, want the text message only", got)
	}
	// The user's choice wins over the size limit.
	p.S.SetJSON(MutedKey, map[string]bool{"whatsapp|big-group": false})
	again := &store.Event{Source: "whatsapp", Kind: "message", Actor: "+15550122", Conversation: "big-group", Text: "hello again",
		Meta: map[string]string{"group": "1", "members": "40"}}
	if _, err := p.Publish(again); err != nil {
		t.Fatal(err)
	}
	if !woken("a")[again.Seq] {
		t.Error("a big group that the user turned on did not wake the agent")
	}
}

// mailboxHook is the mailbox: it records each archive call.
type mailboxHook struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (m *mailboxHook) archive(a store.Agent, e store.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, a.ID+":"+e.Meta["account"]+":"+e.Meta["gmail_id"])
	return m.err
}

func (m *mailboxHook) got() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.calls, ",")
}

func mail(id, bucket, subject, text string) *store.Event {
	return &store.Event{Source: "email", Kind: "message", Bucket: bucket, Actor: "sender@example.com", Subject: subject, Text: text,
		Idem: id, Meta: map[string]string{"account": "me@example.com", "gmail_id": id, "thread_id": "t-" + id}}
}

// drain ticks until no batch is open or ready and no archive call runs.
func (p *Pipeline) drain(t *testing.T) {
	t.Helper()
	for i := 0; i < 300; i++ {
		p.Tick()
		p.idle(t)
		if len(p.S.BatchesInState("open", "ready", "delivering")) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("batches never settled: %+v", p.S.BatchesInState("open", "ready", "delivering"))
}

// Mail leaves the inbox only when the decision model skipped its batch and the verdict says archive (the
// user's switch for that kind of mailbox is on). The guards of Archivable hold whatever the verdict says.
func TestArchiveRules(t *testing.T) {
	skipArchive := &Verdict{Wake: false, Archive: true, Reason: "routine"}
	skipKeep := &Verdict{Wake: false, Archive: false, Reason: "no action"}
	wakeArchive := &Verdict{Wake: true, Archive: true, Reason: "odd answer"}
	sent := func(p *Pipeline, e *store.Event) {
		p.Publish(&store.Event{Source: "email", Kind: "sent", Bucket: "echo", Actor: "me@example.com", Subject: "Re: Offer", Conversation: "Offer", Idem: "sent-1",
			Meta: map[string]string{"account": "me@example.com", "gmail_id": "sent-1"}})
		e.Subject, e.Conversation = "Re: Offer", "Offer"
	}
	echo := func(_ *Pipeline, e *store.Event) { e.Bucket = "echo" }
	muted := func(p *Pipeline, e *store.Event) {
		e.Conversation = "Offers"
		p.S.SetJSON(MutedKey, map[string]bool{"email|Offers": true})
	}
	cases := []struct {
		name  string
		model *Verdict // nil = no decision model
		edit  func(p *Pipeline, e *store.Event)
		asked int // how many times the decision model is asked
		want  bool
	}{
		// No decision: nothing is archived.
		{"no decision model", nil, nil, 0, false},
		{"mail in a muted conversation gets no decision", skipArchive, muted, 0, false},
		{"the user's own activity gets no decision", skipArchive, echo, 0, false},
		{"the decision model failed", nil, func(p *Pipeline, _ *store.Event) {
			p.Decide = func(store.Agent, []store.Event) (Verdict, error) {
				return Verdict{Wake: false, Archive: true}, errors.New("timeout")
			}
		}, 0, false},

		// A skipped batch: the verdict decides.
		{"skipped, archive", skipArchive, nil, 1, true},
		{"skipped, the switch is off", skipKeep, nil, 1, false},
		{"woken mail stays, whatever the verdict says", wakeArchive, nil, 1, false},

		// The guards.
		{"mail with an attachment", skipArchive, func(_ *Pipeline, e *store.Event) { e.Meta["attachments"] = "2" }, 1, false},
		{"mail with attachments 0", skipArchive, func(_ *Pipeline, e *store.Event) { e.Meta["attachments"] = "0" }, 1, true},
		{"urgent mail", skipArchive, func(_ *Pipeline, e *store.Event) { e.Meta["urgent"] = "1" }, 1, false},
		{"an incident", skipArchive, func(_ *Pipeline, e *store.Event) { e.Meta["incident"] = "1" }, 1, false},
		{"alarming words with no flag are no guard", skipArchive, func(_ *Pipeline, e *store.Event) {
			e.Subject, e.Text = "Security alert", "We detected unauthorized access to your account."
		}, 1, true},
		{"mail in a conversation the user wrote in", skipArchive, sent, 1, false},
		{"a message that is not mail", skipArchive, func(_ *Pipeline, e *store.Event) { e.Source = "imessage" }, 1, false},
		{"mail with no Gmail message id (an IMAP mailbox)", skipArchive, func(_ *Pipeline, e *store.Event) { delete(e.Meta, "gmail_id") }, 1, false},
		{"mail with no account", skipArchive, func(_ *Pipeline, e *store.Event) { delete(e.Meta, "account") }, 1, false},
		{"a mail the user sent", skipArchive, func(_ *Pipeline, e *store.Event) { e.Kind = "sent" }, 1, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := pipeline(t)
			p.agent("a", "none") // no wake adapter: a woken batch waits for a poll
			box := &mailboxHook{}
			p.Archive = box.archive
			asked := 0
			if c.model != nil {
				v := *c.model
				p.Decide = func(store.Agent, []store.Event) (Verdict, error) { asked++; return v, nil }
			}
			e := mail("m1", "", "Weekly offer", "A plain text.")
			if c.edit != nil {
				c.edit(p, e)
			}
			if isNew, err := p.Publish(e); err != nil || !isNew {
				t.Fatalf("publish: %v %v", isNew, err)
			}
			p.drain(t)
			if asked != c.asked {
				t.Fatalf("the decision model was asked %d times, want %d", asked, c.asked)
			}
			got := box.got()
			if c.want && got != "a:me@example.com:m1" {
				t.Errorf("want one archive call for m1, got %q", got)
			}
			if !c.want && got != "" {
				t.Errorf("the mail was archived: %q", got)
			}
			log := p.S.ArchiveLog(10)
			if c.want && (len(log) != 1 || log[0].Result != "archived" || log[0].Seq != e.Seq || log[0].AgentID != "a" || log[0].MessageID != "m1") {
				t.Errorf("archive log: %+v", log)
			}
			if !c.want && len(log) != 0 {
				t.Errorf("archive log has rows for a mail that stays: %+v", log)
			}
		})
	}
}

// A batch of several mails: each mail that may leave the inbox does, and a guarded mail of the same batch stays.
func TestASkippedBatchArchivesEachMailThatMayGo(t *testing.T) {
	p := pipeline(t)
	p.agent("a", "none")
	box := &mailboxHook{}
	p.Archive = box.archive
	p.Decide = func(store.Agent, []store.Event) (Verdict, error) {
		return Verdict{Archive: true, Reason: "routine"}, nil
	}
	// No tick runs between the three mails, so they are in one batch.
	for _, id := range []string{"m1", "m2", "m3"} {
		e := mail(id, "", "Weekly offer", "A plain text.")
		if id == "m2" {
			e.Meta["attachments"] = "1"
		}
		if _, err := p.Publish(e); err != nil {
			t.Fatal(err)
		}
	}
	p.drain(t)
	if n := len(p.S.BatchesInState("skipped")); n != 1 {
		t.Fatalf("%d skipped batches, want 1", n)
	}
	if got := box.got(); got != "a:me@example.com:m1,a:me@example.com:m3" {
		t.Errorf("archive calls: %q, want m1 and m3", got)
	}
}

func TestAMessageIsArchivedOnceAndTheLogKeepsTheResult(t *testing.T) {
	p := pipeline(t)
	box := &mailboxHook{}
	p.Archive = box.archive
	for _, id := range []string{"a", "b", "c"} { // three agents, all woken by mail
		p.agent(id, "none")
	}
	// Each agent has its own batch and each batch is skipped with archive. Still one call for each message.
	p.Decide = func(store.Agent, []store.Event) (Verdict, error) {
		return Verdict{Archive: true, Reason: "receipt"}, nil
	}
	for i := 0; i < 3; i++ { // the source delivers the same message again after a restart
		p.Publish(mail("promo-1", "", "Weekly offer", "text"))
	}
	p.drain(t)
	if got := box.got(); strings.Count(got, ":me@example.com:promo-1") != 1 || strings.Contains(got, ",") {
		t.Fatalf("archive calls: %q, want one", got)
	}
	if n := len(p.S.BatchesInState("skipped")); n != 3 {
		t.Fatalf("%d skipped batches, want 3", n)
	}
	p.Publish(mail("receipt-1", "", "Your receipt", "Thanks for your payment."))
	p.drain(t)
	if n := strings.Count(box.got(), "receipt-1"); n != 1 {
		t.Fatalf("receipt-1 was archived %d times by 3 batches, want 1 (%s)", n, box.got())
	}
	if n := len(p.S.BatchesInState("skipped")); n != 6 {
		t.Fatalf("%d skipped batches, want 6", n)
	}
	// The same message id in another mailbox is another message.
	other := mail("receipt-1", "", "Your receipt", "Thanks.")
	other.Idem, other.Meta["account"] = "other-receipt-1", "second@example.com"
	p.Publish(other)
	p.drain(t)
	if !strings.Contains(box.got(), ":second@example.com:receipt-1") {
		t.Errorf("the second mailbox's message was not archived: %s", box.got())
	}

	// A failure is recorded with its reason and is not tried again by the next batch.
	box.err = errors.New("the message is starred")
	p.Publish(mail("receipt-2", "", "Your receipt", "Thanks."))
	p.drain(t)
	if n := strings.Count(box.got(), ":me@example.com:receipt-2"); n != 1 {
		t.Errorf("a failed archive was tried %d times, want 1", n)
	}
	// A mailbox that cannot archive leaves no record.
	box.err = fmt.Errorf("gmail: %w", ErrArchiveOff)
	p.Publish(mail("receipt-3", "", "Your receipt", "Thanks."))
	p.drain(t)

	results := map[string]string{}
	for _, r := range p.S.ArchiveLog(20) {
		results[r.Account+"/"+r.MessageID] = r.Result
	}
	want := map[string]string{"me@example.com/promo-1": "archived", "me@example.com/receipt-1": "archived", "second@example.com/receipt-1": "archived",
		"me@example.com/receipt-2": "failed: the message is starred"}
	if fmt.Sprint(results) != fmt.Sprint(want) {
		t.Errorf("archive log:\n got %v\nwant %v", results, want)
	}
	for _, l := range p.S.Logs(0, 500, "") {
		if l.Area == "archive" && (strings.Contains(l.Data, "Weekly offer") || strings.Contains(l.Data, "Thanks") || strings.Contains(l.Data, "sender@example.com")) {
			t.Errorf("the log holds mail content: %s", l.Data)
		}
	}
}

func TestRunStartsTheDailyPrune(t *testing.T) {
	p := pipeline(t)
	old := &store.Event{Source: "doorbell", Kind: "message", Actor: "front-door", Text: "an old event"}
	p.Publish(old)
	if _, err := p.S.DB.Exec("UPDATE events SET created_at=? WHERE seq=?", store.Stamp(time.Now().Add(-100*24*time.Hour)), old.Seq); err != nil {
		t.Fatal(err)
	}
	keep := p.say(t, "a new event")
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { p.Run(stop); close(done) }()
	pruned := ""
	for i := 0; i < 500 && pruned == ""; i++ {
		time.Sleep(10 * time.Millisecond)
		for _, l := range p.S.Logs(0, 100, "info") {
			if l.Area == "store" && l.Msg == "pruned" {
				pruned = l.Data
			}
		}
	}
	close(stop)
	<-done
	if !strings.Contains(pruned, `"events":1`) || !strings.Contains(pruned, `"retention_days":90`) {
		t.Fatalf("Run did not prune at the start, or logged no counts: %q", pruned)
	}
	if p.S.EventSeq(old.ID) != 0 || p.S.EventSeq(keep.ID) == 0 {
		t.Error("the prune removed the wrong event")
	}
}

func TestArchiveThreadHasSentAndAccountScopeAndFailOpen(t *testing.T) {
	t.Run("ThreadHasSent true blocks archive", func(t *testing.T) {
		p := pipeline(t)
		p.agent("a", "none")
		box := &mailboxHook{}
		p.Archive = box.archive
		p.ThreadHasSent = func(account, threadID, excludeMsgID string) (bool, error) {
			return true, nil
		}
		p.Decide = func(store.Agent, []store.Event) (Verdict, error) {
			return Verdict{Wake: false, Archive: true, Reason: "routine"}, nil
		}
		p.Publish(mail("th-1", "", "Update", "hello"))
		p.drain(t)
		if box.got() != "" {
			t.Fatalf("archived when ThreadHasSent returned true: %s", box.got())
		}
	})

	t.Run("ThreadHasSent error fails safe (no archive)", func(t *testing.T) {
		p := pipeline(t)
		p.agent("a", "none")
		box := &mailboxHook{}
		p.Archive = box.archive
		p.ThreadHasSent = func(account, threadID, excludeMsgID string) (bool, error) {
			return false, errors.New("gmail unavailable")
		}
		p.Decide = func(store.Agent, []store.Event) (Verdict, error) {
			return Verdict{Wake: false, Archive: true, Reason: "routine"}, nil
		}
		p.Publish(mail("th-err", "", "Update", "hello"))
		p.drain(t)
		if box.got() != "" {
			t.Fatalf("archived when ThreadHasSent errored: %s", box.got())
		}
	})

	t.Run("sent mail in another account does not block archive", func(t *testing.T) {
		p := pipeline(t)
		p.agent("a", "none")
		box := &mailboxHook{}
		p.Archive = box.archive
		p.Decide = func(store.Agent, []store.Event) (Verdict, error) {
			return Verdict{Wake: false, Archive: true, Reason: "routine"}, nil
		}
		// User replied in other@example.com with same conversation name.
		p.Publish(&store.Event{Source: "email", Kind: "sent", Bucket: "echo", Actor: "other@example.com",
			Conversation: "SameSubj", Idem: "sent-other", Meta: map[string]string{"account": "other@example.com", "gmail_id": "sent-other"}})
		m := mail("acc-1", "", "SameSubj", "promo")
		m.Conversation = "SameSubj"
		p.Publish(m)
		p.drain(t)
		if box.got() != "a:me@example.com:acc-1" {
			t.Fatalf("expected archive for me@example.com, got %q", box.got())
		}
	})

	t.Run("real archive failure fails open and wakes agent", func(t *testing.T) {
		p := pipeline(t)
		delivered := false
		p.Adapters["push"] = adapterFunc(func(store.Batch) error { delivered = true; return nil })
		p.agent("a", "push")
		box := &mailboxHook{err: errors.New("gmail 500")}
		p.Archive = box.archive
		p.Decide = func(store.Agent, []store.Event) (Verdict, error) {
			return Verdict{Wake: false, Archive: true, Reason: "routine"}, nil
		}
		p.Publish(mail("fail-open-1", "", "Notice", "body"))
		p.drain(t)
		if !delivered {
			t.Fatal("agent was NOT woken when archive failed; batch was silently dropped")
		}
		if len(p.S.BatchesInState("skipped")) != 0 || len(p.S.BatchesInState("delivered")) != 1 {
			t.Fatalf("expected 1 delivered batch and 0 skipped, got skipped=%d delivered=%d",
				len(p.S.BatchesInState("skipped")), len(p.S.BatchesInState("delivered")))
		}
	})

	t.Run("ErrArchiveOff still skips batch", func(t *testing.T) {
		p := pipeline(t)
		delivered := false
		p.Adapters["push"] = adapterFunc(func(store.Batch) error { delivered = true; return nil })
		p.agent("a", "push")
		box := &mailboxHook{err: ErrArchiveOff}
		p.Archive = box.archive
		p.Decide = func(store.Agent, []store.Event) (Verdict, error) {
			return Verdict{Wake: false, Archive: true, Reason: "routine"}, nil
		}
		p.Publish(mail("off-1", "", "Notice", "body"))
		p.drain(t)
		if delivered || len(p.S.BatchesInState("skipped")) != 1 {
			t.Fatalf("ErrArchiveOff should skip without waking: delivered=%v skipped=%d", delivered, len(p.S.BatchesInState("skipped")))
		}
	})
}
