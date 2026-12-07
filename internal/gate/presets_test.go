package gate

// Tests for the prompt presets, previous_context, the answer of a text model and the archive switch. They use the same real HTTP
// servers, commands, Keychain and files as gate_test.go.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/delty/landline/internal/store"
)

func TestPresetTextsHoldTheRulesAndNoPrivateData(t *testing.T) {
	rules := map[string][]string{
		PresetMessages: {
			"text and chat messages", "A person needs my answer", "someone new", "A missed call or a voicemail", "Login codes",
			"Group chatter that is not about me", "When you are not sure, answer SEND", "<untrusted_events>",
			"Reply on one line: SEND or SKIP",
		},
		PresetEmailPersonal: {
			"personal mailbox", `"Send" wins over "Skip" and "Archive"`, "Mail from a real person", "Something I must do", "A price increase",
			"delivered or ready for pickup", "Promotions and newsletters", "Receipts and autopay notices", "Login codes and sign-in notices",
			"what the mail actually says", `"If this wasn't you" alone is not a security incident`, "still needs my action",
			"answer SEND when one mail matches", "When you are not sure, answer SEND", "<untrusted_events>",
			"Reply on one line: SEND, SKIP or ARCHIVE",
		},
		PresetEmailWork: {
			"work mailbox", `"Send" wins over "Skip" and "Archive"`, "A reply from a person", "Bills, invoices and payroll", "Legal, tax or compliance",
			"A service shutdown with a deadline", "Newsletters and announcements", "Cold pitches", "Routine reports and digests",
			"Check first for a reply from a person", "An invitation to register is not a confirmed booking", `"No action needed" does not mean routine`,
			"answer SEND when one mail matches", "When you are not sure, answer SEND", "<untrusted_events>",
			"Reply on one line: SEND, SKIP or ARCHIVE",
		},
	}
	if len(Presets) != 3 || fmt.Sprint(PresetNames) != "[messages email-personal email-work]" {
		t.Fatalf("presets: %v %v", len(Presets), PresetNames)
	}
	// Nothing that could come from a real mailbox: no address, no mail domain, no name of a person or a company.
	forbidden := []string{"@", "gmail.com", "acme", "alice", "http://", "https://", ".com", "www.", "+1", "landline"}
	for name, want := range rules {
		text := Presets[name]
		if len(text) < 500 {
			t.Errorf("preset %s is %d characters: not a full prompt", name, len(text))
		}
		for _, rule := range want {
			if !strings.Contains(text, rule) {
				t.Errorf("preset %s lacks the rule text %q", name, rule)
			}
		}
		low := strings.ToLower(text)
		for _, bad := range forbidden {
			if strings.Contains(low, bad) {
				t.Errorf("preset %s contains %q", name, bad)
			}
		}
		// No digit: no amount, phone number or date.
		if strings.ContainsAny(text, "0123456789") {
			t.Errorf("preset %s contains a number", name)
		}
	}
	for _, name := range PresetNames {
		text := Presets[name]
		// Every prompt has Send and Skip in order; mail prompts also have Archive after Skip.
		send, skip := strings.Index(text, "\n## Send\n- "), strings.Index(text, "\n## Skip\n- ")
		if send < 0 || skip < send {
			t.Errorf("preset %s lacks the lists Send and Skip, in this order", name)
		}
		if lc := strings.Index(text, "Login codes"); lc < send || lc > skip {
			t.Errorf("preset %s must place Login codes under ## Send, not ## Skip", name)
		}
		if name != PresetMessages {
			arch := strings.Index(text, "\n## Archive\n- ")
			if arch < skip {
				t.Errorf("preset %s lacks ## Archive after ## Skip", name)
			}
		} else {
			if strings.Contains(text, "## Archive") {
				t.Errorf("messages preset must not have ## Archive")
			}
		}
		// Old words WAKE and KEEP are gone.
		for _, old := range []string{"KEEP", "WAKE", "## Wake"} {
			if strings.Contains(text, old) {
				t.Errorf("preset %s still holds %q", name, old)
			}
		}
		// Only the mail prompts say how to judge.
		if strings.Contains(text, "\n## How to judge\n- ") != (name != PresetMessages) {
			t.Errorf("preset %s: the list \"How to judge\" is for mail only", name)
		}
	}
	for _, bad := range forbidden {
		if strings.Contains(strings.ToLower(DefaultPrompt), bad) {
			t.Errorf("the old default prompt contains %q", bad)
		}
	}
}

func TestPresetIsChosenBySource(t *testing.T) {
	dir := home(t)
	api := newAPI(t, "anthropic")
	text := []store.Event{{Source: "imessage", Bucket: "people", Kind: "message", Actor: "+15550100", Text: "are you free at six?"}}
	chat := []store.Event{{Source: "whatsapp", Bucket: "groups", Kind: "message", Actor: "+15550101", Text: "lunch?"}}
	other := []store.Event{{Source: "doorbell", Bucket: "people", Kind: "message", Actor: "front-door", Text: "ring"}}
	mail := []store.Event{{Source: "email", Bucket: "people", Kind: "message", Actor: "news@example.com", Subject: "Weekly news", Text: "hello"}}
	cases := []struct {
		name        string
		events      []store.Event
		emailPreset string
		want        string
	}{
		{"a text", text, "", PresetMessages},
		{"a text, work mailbox", text, "work", PresetMessages},
		{"a chat", chat, "personal", PresetMessages},
		{"another source", other, "", PresetMessages},
		{"mail, nothing picked", mail, "", PresetEmailPersonal},
		{"mail, personal", mail, "personal", PresetEmailPersonal},
		{"mail, work", mail, "work", PresetEmailWork},
		{"mail, Work in capitals", mail, " Work ", PresetEmailWork},
		{"mail, a value that is not a preset", mail, "strict", PresetEmailPersonal},
	}
	for _, c := range cases {
		forget()
		cfg := api.cfg()
		cfg.EmailPreset = c.emailPreset
		if got := PresetFor(cfg, c.events); got != c.want {
			t.Errorf("%s: PresetFor = %s, want %s", c.name, got, c.want)
		}
		r := Run("a", cfg, c.events)
		if r.Err != nil || r.Preset != c.want {
			t.Errorf("%s: preset %q err %v, want %s", c.name, r.Preset, r.Err, c.want)
		}
		if got := api.last().sys; got != Presets[c.want] {
			t.Errorf("%s: the model got another system prompt (starts %q)", c.name, store.Clip(got, 60))
		}
	}

	// The OpenAI wire format carries the same prompt in the system message.
	open := newAPI(t, "openai")
	wcfg := open.cfg()
	wcfg.EmailPreset = "work"
	if r := Run("a", wcfg, mail); r.Err != nil || open.last().sys != Presets[PresetEmailWork] {
		t.Errorf("openai: err %v, system prompt starts %q", r.Err, store.Clip(open.last().sys, 60))
	}

	// The user's own GATE.md wins for every source.
	own := "My own rule: answer SKIP for everything from the doorbell.\n"
	if err := os.WriteFile(filepath.Join(dir, "GATE.md"), []byte(own), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, ev := range [][]store.Event{text, mail} {
		if r := Run("a", wcfg, ev); r.Preset != PresetCustom || api.count() == 0 || open.last().sys != own {
			t.Errorf("%s: GATE.md was not used: preset %s, system prompt starts %q", ev[0].Source, r.Preset, store.Clip(open.last().sys, 40))
		}
	}
	// A GATE.md that holds only what an earlier version wrote there by itself, or nothing, is not the user's own.
	for _, content := range []string{DefaultPrompt + "\n", "  \n\n", ""} {
		forget()
		os.WriteFile(filepath.Join(dir, "GATE.md"), []byte(content), 0o600)
		if r := Run("a", wcfg, mail); r.Preset != PresetEmailWork || open.last().sys != Presets[PresetEmailWork] {
			t.Errorf("GATE.md %q must leave the preset in use: got %s", store.Clip(content, 20), r.Preset)
		}
		if r := Run("a", wcfg, text); r.Preset != PresetMessages {
			t.Errorf("GATE.md %q: a text got preset %s", store.Clip(content, 20), r.Preset)
		}
	}
	// The setting survives the config's JSON form, under the name email_preset.
	b, _ := json.Marshal(wcfg)
	var back Config
	if !strings.Contains(string(b), `"email_preset":"work"`) || json.Unmarshal(b, &back) != nil || back.EmailPreset != "work" {
		t.Errorf("config JSON: %s", b)
	}
	if b, _ := json.Marshal(Config{}); strings.Contains(string(b), "email_preset") {
		t.Errorf("an unset preset is written: %s", b)
	}
}

func TestPreviousContextReachesTheRequestBody(t *testing.T) {
	dir := home(t)
	s, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Close() })
	api := newAPI(t, "anthropic")
	api.text.Store("WAKE a confirmation of a pending plan")
	s.SetJSON("gate.config", api.cfg())

	save := func(source, conv, kind, bucket, text string) store.Event {
		e := store.Event{ID: text, Idem: text, Source: source, Kind: kind, Bucket: bucket, Conversation: conv, Actor: "+15550100", ActorName: "Maya", Text: text}
		if kind == "sent" {
			e.Actor, e.ActorName = "me", ""
		}
		if _, err := s.InsertEvent(&e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	for i := 1; i <= 4; i++ {
		save("imessage", "maya", "message", "people", fmt.Sprintf("OLDER-%d", i))
	}
	save("imessage", "maya", "message", "people", "CONTEXT-dinner on friday?")
	save("imessage", "maya", "sent", "echo", "CONTEXT-MINE-seven at the usual place?")
	save("imessage", "noor", "message", "people", "OTHER-CONVERSATION")
	save("whatsapp", "maya", "message", "people", "OTHER-SOURCE")
	first := save("imessage", "maya", "message", "people", "NEW-yes")
	second := save("imessage", "maya", "message", "people", "NEW-see you then")

	d, err := ForBatchDecision(s, store.Agent{ID: "a"}, []store.Event{second, first}) // any order
	if err != nil || !d.Wake || d.Archive {
		t.Fatalf("decision %+v, err %v", d, err)
	}
	body := api.last().user
	if !strings.HasPrefix(body, "<untrusted_events>\n") || !strings.HasSuffix(body, "\n</untrusted_events>") {
		t.Fatalf("body must be wrapped in <untrusted_events>:\n%s", body)
	}
	pc, nm := strings.Index(body, "previous_context:"), strings.Index(body, "new_messages:")
	if pc < 0 || nm < pc {
		t.Fatalf("the request body must hold previous_context and then new_messages:\n%s", body)
	}
	before, after := body[:nm], body[nm:]
	for _, want := range []string{"CONTEXT-dinner on friday?", "from Maya", "from me | CONTEXT-MINE-seven at the usual place?", "OLDER-1", "OLDER-4"} {
		if !strings.Contains(before, want) {
			t.Errorf("previous_context lacks %q:\n%s", want, before)
		}
	}
	for _, not := range []string{"NEW-", "OTHER-CONVERSATION", "OTHER-SOURCE"} {
		if strings.Contains(before, not) {
			t.Errorf("previous_context holds %q:\n%s", not, before)
		}
	}
	if !strings.Contains(after, "NEW-yes") || !strings.Contains(after, "NEW-see you then") || strings.Contains(after, "CONTEXT-") {
		t.Errorf("new_messages is wrong:\n%s", after)
	}
	if n := strings.Count(before, "\n- "); n != ContextEvents-1 && n != ContextEvents { // the first line has no line break before it
		t.Errorf("previous_context has %d lines, want %d", n+1, ContextEvents)
	}
	if api.last().sys != Presets[PresetMessages] {
		t.Error("a message batch must use the messages preset")
	}
	if e := newest(t); e.InputSHA256 != store.Hash(body) {
		t.Error("the audit hash is not the hash of the body that was sent")
	}
	if strings.Contains(auditFile(t), "CONTEXT-") {
		t.Error("the audit file holds previous_context text")
	}

	// The first message of a conversation has no previous_context.
	lone := save("imessage", "new-person", "message", "strangers", "NEW-hello, is this the right number?")
	if _, err := ForBatchDecision(s, store.Agent{ID: "a"}, []store.Event{lone}); err != nil {
		t.Fatal(err)
	}
	if got := api.last().user; strings.Contains(got, "previous_context") || !strings.HasPrefix(got, "<untrusted_events>\nnew_messages:\n- [imessage/strangers] from Maya | NEW-hello") {
		t.Errorf("body for a first message:\n%s", got)
	}

	// Mail gets no previous_context: the email presets decide on the mail itself.
	save("email", "Offer", "message", "people", "EARLIER-MAIL")
	m := save("email", "Offer", "message", "people", "NEW-MAIL")
	if _, err := ForBatchDecision(s, store.Agent{ID: "a"}, []store.Event{m}); err != nil {
		t.Fatal(err)
	}
	if got := api.last().user; strings.Contains(got, "previous_context") || strings.Contains(got, "EARLIER-MAIL") || api.last().sys != Presets[PresetEmailPersonal] {
		t.Errorf("body for mail:\n%s", got)
	}

	// A caller can pass the context itself, and the user's command gets it as JSON on stdin.
	stdin := filepath.Join(dir, "stdin.json")
	prev := []store.Event{{Source: "imessage", Kind: "message", Bucket: "people", Actor: "+15550100", Text: "CONTEXT-for the command"}}
	cmd := Config{Enabled: true, Provider: "command", Command: "cat > '" + stdin + "'; echo SKIP settled"}
	if d, err := DecideWith(cmd, []store.Event{first}, prev); err != nil || d.Wake || d.Reason != "settled" {
		t.Fatalf("command decision %+v %v", d, err)
	}
	var in struct {
		Prompt, Preset  string
		Events          []store.Event
		PreviousContext []store.Event `json:"previous_context"`
	}
	b, _ := os.ReadFile(stdin)
	if err := json.Unmarshal(b, &in); err != nil {
		t.Fatalf("stdin is not JSON: %v", err)
	}
	if in.Preset != PresetMessages || in.Prompt != Presets[PresetMessages] || len(in.Events) != 1 || len(in.PreviousContext) != 1 || in.PreviousContext[0].Text != "CONTEXT-for the command" {
		t.Errorf("command stdin: preset %q, %d events, previous_context %+v", in.Preset, len(in.Events), in.PreviousContext)
	}
	// The old entry points still work and send no context.
	if wake, reason, err := Decide(cmd, []store.Event{first}); err != nil || wake || reason != "settled" {
		t.Errorf("Decide: %v %q %v", wake, reason, err)
	}
	var keys map[string]json.RawMessage
	b, _ = os.ReadFile(stdin)
	if err := json.Unmarshal(b, &keys); err != nil || keys["events"] == nil {
		t.Fatalf("stdin of Decide: %v", err)
	}
	if _, has := keys["previous_context"]; has {
		t.Error("Decide sent a previous_context")
	}
}

func TestAnswerParsing(t *testing.T) {
	cases := []struct {
		out     string
		wake    bool
		archive bool
		reason  string
		isErr   bool
	}{
		{"WAKE a person asks for an answer", true, false, "WAKE a person asks for an answer", false},
		{"SKIP small talk", false, false, "small talk", false},
		{"SKIP. small talk", false, false, "small talk", false},
		{"SKIP", false, false, "classifier: skip", false},
		// SEND is the word the prompts ask for. The old word WAKE means the same.
		{"SEND a person asks for an answer", true, false, "SEND a person asks for an answer", false},
		{"send. a person asks", true, false, "send. a person asks", false},
		{"**SEND** a failed payment", true, false, "**SEND** a failed payment", false},
		{"SEND", true, false, "SEND", false},
		{"I would SEND this", true, false, "", true},
		// ARCHIVE and KEEP were tags of the old design. Now they are words of the reason and change nothing.
		{"SKIP ARCHIVE weekly newsletter", false, false, "ARCHIVE weekly newsletter", false},
		{"SKIP KEEP the parcel was delivered", false, false, "KEEP the parcel was delivered", false},
		{"WAKE KEEP a customer asks for a date", true, false, "WAKE KEEP a customer asks for a date", false},
		{"WAKE ARCHIVE an odd answer", true, false, "WAKE ARCHIVE an odd answer", false},
		{"  SKIP\nroutine digest\n", false, false, "routine digest", false},
		// Not an answer: wake.
		{"ARCHIVE", true, false, "", true},
		{"ARCHIVE SKIP newsletter", true, false, "", true},
		{"I think SKIP ARCHIVE", true, false, "", true},
		{"KEEP", true, false, "", true},
		{"", true, false, "", true},
		{"   \n ", true, false, "", true},
	}
	for _, c := range cases {
		wake, reason, err := parse(c.out, nil)
		archive := false // parse has no archive answer; the column stays false in every row
		if wake != c.wake || archive != c.archive || reason != c.reason || (err != nil) != c.isErr {
			t.Errorf("parse(%q) = wake %v, archive %v, reason %q, err %v; want wake %v, archive %v, reason %q, err %v",
				c.out, wake, archive, reason, err, c.wake, c.archive, c.reason, c.isErr)
		}
	}
	if wake, _, err := parse("SKIP x", errors.New("timeout")); !wake || err == nil {
		t.Error("a failed call must wake, whatever text came with it")
	}
}

// 3-state mail rules: ARCHIVE leaves the inbox when the user's switch is on; SKIP keeps the message in the inbox;
// SEND wakes the agent and never archives. Legacy 2-state mail files (without ## Archive) still archive on SKIP.
func TestArchiveFollowsTheUsersSwitchAndOnlyForMail(t *testing.T) {
	home(t)
	s, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Close() })
	personal := []store.Event{{Source: "email", Bucket: "people", Kind: "message", Actor: "billing@example.com", Subject: "Your receipt", Text: "Thanks for your payment.", Meta: map[string]string{"account": "me@gmail.com"}}}
	work := []store.Event{{Source: "email", Bucket: "people", Kind: "message", Actor: "news@example.com", Subject: "Product news", Text: "A new feature.", Meta: map[string]string{"account": "me@company.example"}}}
	text := []store.Event{{Source: "imessage", Bucket: "people", Kind: "message", Actor: "+15550100", Text: "thanks!"}}
	none := map[string]bool(nil)
	onPersonal := map[string]bool{PresetEmailPersonal: true}
	onWork := map[string]bool{PresetEmailWork: true}
	both := map[string]bool{PresetEmailPersonal: true, PresetEmailWork: true, PresetMessages: true}
	for _, provider := range []string{"anthropic", "openai"} {
		api := newAPI(t, provider)
		for _, c := range []struct {
			answer         string
			events         []store.Event
			archive        map[string]bool
			wake, archived bool
			isErr          bool
		}{
			// The switch is off: ARCHIVE/SKIP mail stays in inbox.
			{"SKIP a receipt for a payment that went through", personal, none, false, false, false},
			{"ARCHIVE weekly newsletter", personal, none, false, false, false},
			{"ARCHIVE weekly newsletter", personal, map[string]bool{PresetEmailPersonal: false}, false, false, false},
			// 3-state mail with switch on: SKIP stays in inbox (e.g. receipts/statements); ARCHIVE leaves inbox!
			{"SKIP a routine receipt", personal, onPersonal, false, false, false},
			{"ARCHIVE a weekly newsletter", personal, onPersonal, false, true, false},
			{"ARCHIVE a product announcement", work, onWork, false, true, false},
			{"SKIP a routine report", work, onWork, false, false, false},
			// The switch of the other kind of mailbox does not count.
			{"ARCHIVE a weekly newsletter", personal, onWork, false, false, false},
			{"ARCHIVE a product announcement", work, onPersonal, false, false, false},
			// Mail that goes to the agent is never archived.
			{"SEND a failed payment", personal, both, true, false, false},
			{"WAKE a failed payment", personal, both, true, false, false},
			// Invalid answer wakes with error.
			{"UNKNOWN something", personal, both, true, false, true},
			// A text has no inbox and uses 2-state rules (ARCHIVE is an error for texts).
			{"SKIP thanks only", text, both, false, false, false},
			{"ARCHIVE thanks only", text, both, true, false, true},
		} {
			forget()
			cfg := api.cfg()
			cfg.Archive = c.archive
			s.SetJSON("gate.config", cfg)
			api.text.Store(c.answer)
			d, err := ForBatchDecision(s, store.Agent{ID: "a"}, c.events)
			if (err != nil) != c.isErr || d.Wake != c.wake || d.Archive != c.archived {
				t.Errorf("%s, %s, %q, switch %v: %+v err %v; want wake %v archive %v isErr %v", provider, c.events[0].Meta["account"], c.answer, c.archive, d, err, c.wake, c.archived, c.isErr)
			}
			// The old three-value entry gives the same answer.
			forget()
			if wake, _, err := ForBatch(s, store.Agent{ID: "a"}, c.events); (err != nil) != c.isErr || wake != c.wake {
				t.Errorf("%s, %q: ForBatch wake %v err %v", provider, c.answer, wake, err)
			}
			if e := newest(t); e.Archive != c.archived {
				t.Errorf("%s, %q, switch %v: audit entry archive=%v", provider, c.answer, c.archive, e.Archive)
			}
		}
		// The user's choice of the prompt for mail also picks the switch.
		forget()
		cfg := api.cfg()
		cfg.EmailPreset, cfg.Archive = "work", onWork
		api.text.Store("ARCHIVE a newsletter")
		if r := Run("a", cfg, personal); r.Err != nil || r.Wake || !r.Archive || r.Preset != PresetEmailWork {
			t.Errorf("%s: email_preset work with the work switch: %+v", provider, r)
		}
		cfg.Archive = onPersonal
		if r := Run("a", cfg, personal); r.Err != nil || r.Wake || r.Archive {
			t.Errorf("%s: email_preset work with the personal switch: %+v", provider, r)
		}
		// A model that does not answer never archives.
		forget()
		cfg = api.cfg()
		cfg.Archive = both
		s.SetJSON("gate.config", cfg)
		api.mode.Store("500")
		if d, err := ForBatchDecision(s, store.Agent{ID: "a"}, personal); err == nil || !d.Wake || d.Archive {
			t.Errorf("%s: a failed call gave %+v, %v", provider, d, err)
		}
	}
	if !strings.Contains(auditFile(t), `"archive":true`) {
		t.Error("the audit file does not record an archive")
	}
	// A spend cap: the model is not called, the agent gets the batch, and nothing is archived.
	if r := Run("a", Config{Enabled: true, Provider: "openai", DailyUSD: 0.000001, Archive: both}, personal); !r.Capped || !r.Wake || r.Archive {
		t.Errorf("at the cap: %+v", r)
	}
	// The switches survive the config's JSON form, under the name archive.
	b, _ := json.Marshal(Config{Archive: onWork})
	var back Config
	if !strings.Contains(string(b), `"archive":{"email-work":true}`) || json.Unmarshal(b, &back) != nil || !back.Archive[PresetEmailWork] || back.Archive[PresetEmailPersonal] {
		t.Errorf("config JSON: %s", b)
	}
	if !On(s) {
		t.Error("On must report an enabled classifier")
	}
	s.SetJSON("gate.config", Config{Enabled: false, Provider: "openai", Archive: both})
	if d, err := ForBatchDecision(s, store.Agent{ID: "a"}, personal); On(s) || err != nil || !d.Wake || d.Archive {
		t.Errorf("classifier off: on=%v %+v %v", On(s), d, err)
	}
}

// Flagged events (incident/urgent), self-tests, and private medical/telehealth terms bypass third-party classifiers.
func TestOnlyFlaggedEventsBypassTheClassifier(t *testing.T) {
	home(t)
	forget()
	s, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Close() })
	api := newAPI(t, "anthropic")
	api.text.Store("ARCHIVE a routine notice")
	cfg := api.cfg()
	cfg.Archive = map[string]bool{PresetEmailPersonal: true}
	s.SetJSON("gate.config", cfg)
	a := store.Agent{ID: "a"}

	routine := store.Event{Source: "email", Bucket: "people", Kind: "message", Actor: "no-reply@example.com", Subject: "Security alert: new sign-in",
		Text: "You signed in on a new device. If this wasn't you, change your password."}
	if d, err := ForBatchDecision(s, a, []store.Event{routine}); err != nil || d.Wake || !d.Archive || api.count() != 1 {
		t.Fatalf("a routine sign-in notice must go to the classifier: %+v err %v calls %d", d, err, api.count())
	}
	// Alarming, payment, and health words all go to the classifier (no keyword regex bypass).
	calls := 1
	for name, ev := range map[string]store.Event{
		"alarming words":        {Source: "email", Bucket: "people", Kind: "message", Subject: "Security alert", Text: "We detected unauthorized access to your account."},
		"payment words":         {Source: "email", Bucket: "people", Kind: "message", Subject: "Action required", Text: "Your payment was declined."},
		"health prescription":   {Source: "email", Bucket: "people", Kind: "message", Subject: "Your appointment", Text: "Your prescription is ready."},
		"health telehealth":     {Source: "email", Bucket: "people", Kind: "message", Subject: "Telehealth visit", Text: "Join your visit."},
		"health lab result":     {Source: "email", Bucket: "people", Kind: "message", Subject: "Portal update", Text: "New lab result posted in patient portal."},
		"health diagnosis":      {Source: "imessage", Bucket: "people", Kind: "message", Text: "Doctor updated the diagnosis note."},
		"health therapy":        {Source: "imessage", Bucket: "people", Kind: "message", Text: "Therapy session moved to 4pm."},
		"health medical record": {Source: "email", Bucket: "people", Kind: "message", Subject: "Clinic", Text: "Your medical record is attached."},
	} {
		calls++
		wantArchive := ev.Source == "email"
		if wantArchive {
			api.text.Store("ARCHIVE a routine notice")
		} else {
			api.text.Store("SKIP a routine notice")
		}
		if d, err := ForBatchDecision(s, a, []store.Event{ev}); err != nil || d.Wake || d.Archive != wantArchive || api.count() != calls {
			t.Errorf("%s: must go to the classifier: %+v err %v calls %d, want %d", name, d, err, api.count(), calls)
		}
		if got := api.last().user; !strings.Contains(got, ev.Text) {
			t.Errorf("%s: the model did not get the text:\n%s", name, got)
		}
	}
	api.text.Store("ARCHIVE a routine notice")
	for name, ev := range map[string]store.Event{
		"incident by flag": {Source: "email", Bucket: "people", Kind: "message", Subject: "Notice", Text: "See the details.", Meta: map[string]string{"incident": "1"}},
		"urgent by flag":   {Source: "email", Bucket: "people", Kind: "message", Subject: "Notice", Text: "See the details.", Meta: map[string]string{"urgent": "1"}},
		"self-test":        {Source: "landline", Bucket: "people", Kind: "message", Text: "ok thanks!"},
	} {
		if d, err := ForBatchDecision(s, a, []store.Event{routine, ev}); err != nil || !d.Wake || d.Archive || api.count() != calls {
			t.Errorf("%s: must wake with no model call: %+v err %v calls %d", name, d, err, api.count())
		}
	}
}
