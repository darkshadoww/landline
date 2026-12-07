package wa

// No phone can be paired in a test, so these tests cover what works without a session: the real client is built
// by New on a temporary home (a real session store, never the production one, and no network), and the real
// event handler receives the same event values that whatsmeow delivers.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/delty/landline/internal/store"
)

type captured struct {
	mu  sync.Mutex
	evs []store.Event
}

func (c *captured) publish(e *store.Event) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evs = append(c.evs, *e)
	return true, nil
}
func (c *captured) take() []store.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.evs
	c.evs = nil
	return out
}

func newClient(t *testing.T, home string) (*Client, *captured) {
	t.Helper()
	cap := &captured{}
	c, err := New(home, cap.publish, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, cap
}

var (
	me     = types.NewJID("16505550100", types.DefaultUserServer)
	ann    = types.NewJID("16505550101", types.DefaultUserServer)
	group  = types.NewJID("120363000000000001", types.GroupServer)
	group2 = types.NewJID("120363000000000002", types.GroupServer)
)

// signIn gives the client an own number in memory, as after pairing. Nothing is saved or sent.
func signIn(c *Client) { id := me; c.client().Store.ID = &id }

var msgSeq int

func message(chat, sender types.JID, fromMe bool, m *waE2E.Message) *events.Message {
	msgSeq++
	return &events.Message{Info: types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: fromMe, IsGroup: chat.Server == types.GroupServer},
		ID:            "MSG" + strings.Repeat("0", 3) + string(rune('A'+msgSeq)), Timestamp: time.Now(), PushName: "Ann"}, Message: m}
}

func text(s string) *waE2E.Message { return &waE2E.Message{Conversation: proto.String(s)} }

func TestLockRefusesASecondInstance(t *testing.T) {
	home := t.TempDir()
	first, err := New(home, (&captured{}).publish, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := New(home, (&captured{}).publish, nil)
	if err == nil {
		second.Close()
		first.Close()
		t.Fatal("a second client on the same home was accepted")
	}
	if !strings.Contains(err.Error(), "already uses the WhatsApp session") || !strings.Contains(err.Error(), "Fix:") {
		t.Fatalf("the error must say why and how to fix it: %v", err)
	}
	if st, err := os.Stat(filepath.Join(home, "whatsapp.lock")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("lock file: %v %v", st, err)
	}
	other, err := New(t.TempDir(), (&captured{}).publish, nil) // another home is another session
	if err != nil {
		t.Fatalf("another home must work: %v", err)
	}
	other.Close()
	first.Close()
	third, err := New(home, (&captured{}).publish, nil) // the lock ends with Close
	if err != nil {
		t.Fatalf("after Close the home must be free: %v", err)
	}
	third.Close()
}

func TestGroupModeFileRoundTrip(t *testing.T) {
	home := t.TempDir()
	c, err := New(home, (&captured{}).publish, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.GroupMode(group.String()) != "all" || len(c.GroupModeList()) != 0 {
		t.Fatal("the default mode is all")
	}
	for jid, mode := range map[string]string{"": "none", "+16505550101": "none", ann.String(): "none", group.String(): "sometimes", "not a jid@@": "all"} {
		if err := c.SetGroupMode(jid, mode); err == nil || !strings.Contains(err.Error(), "Fix:") {
			t.Fatalf("SetGroupMode(%q, %q) = %v", jid, mode, err)
		}
	}
	if err := c.SetGroupMode(group.String(), "none"); err != nil {
		t.Fatal(err)
	}
	if err := c.SetGroupMode(" "+group2.String()+" ", "mention_or_reply"); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(home, "whatsapp-groups.json"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode file: %v %v", st, err)
	}
	c.Close()

	c, err = New(home, (&captured{}).publish, nil) // a new process reads the file
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.GroupMode(group.String()) != "none" || c.GroupMode(group2.String()) != "mention_or_reply" || len(c.GroupModeList()) != 2 {
		t.Fatalf("modes after a restart: %+v", c.GroupModeList())
	}
	if err := c.SetGroupMode(group.String(), "all"); err != nil {
		t.Fatal(err)
	}
	if list := c.GroupModeList(); len(list) != 1 || c.GroupMode(group.String()) != "all" {
		t.Fatalf("all removes the entry: %+v", list)
	}
	b, _ := os.ReadFile(filepath.Join(home, "whatsapp-groups.json"))
	if strings.Contains(string(b), group.String()) || !strings.Contains(string(b), group2.String()) {
		t.Fatalf("file content: %s", b)
	}
}

func TestGroupModesFilterBeforePublish(t *testing.T) {
	c, cap := newClient(t, t.TempDir())
	hist := &captured{}
	c.History = hist.publish
	signIn(c)
	for _, g := range []types.JID{group, group2} { // the subject arrives with the join event: no server query later
		c.handle(&events.JoinedGroup{GroupInfo: types.GroupInfo{JID: g, GroupName: types.GroupName{Name: "Ski trip"}}})
	}
	mention := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("@me are you in?"), ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{me.String()}}}}
	reply := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("yes"), ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("MINE1"), Participant: proto.String(me.String())}}}
	replyToOther := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("no"), ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("THEIRS"), Participant: proto.String(ann.String())}}}

	if !c.handle(message(group, ann, false, text("hello all"))) {
		t.Fatal("not acked")
	}
	if evs := cap.take(); len(evs) != 1 || evs[0].Meta["group"] != "1" || evs[0].Meta["chat_name"] != "Ski trip" || evs[0].Actor != "+16505550101" || evs[0].Conversation != group.String() {
		t.Fatalf("mode all: %+v", evs)
	}

	c.SetGroupMode(group.String(), "none")
	for _, m := range []*waE2E.Message{text("hello"), mention, reply} {
		if !c.handle(message(group, ann, false, m)) {
			t.Fatal("quietly saved message must be acked")
		}
	}
	// None mode saves quietly to History (not dropped!), and wakes nobody via publish.
	if evs := cap.take(); len(evs) != 0 {
		t.Fatalf("mode none woke publish: %+v", evs)
	}
	if h := hist.take(); len(h) != 3 {
		t.Fatalf("mode none must still save 3 events to History for search, got %d", len(h))
	}

	c.SetGroupMode(group2.String(), "mention_or_reply")
	for _, m := range []*waE2E.Message{text("chatter"), replyToOther, mention, reply} {
		c.handle(message(group2, ann, false, m))
	}
	// Outgoing message in a mention_or_reply group is preserved via publish as an echo.
	c.handle(message(group2, me, true, text("my group reply")))
	evs := cap.take()
	if len(evs) != 3 || evs[0].Text != "@me are you in?" || evs[1].Text != "yes" || evs[0].Meta["mentions_me"] != "1" || evs[1].Meta["mentions_me"] != "1" || evs[2].Bucket != "echo" || evs[2].Text != "my group reply" {
		t.Fatalf("mode mention_or_reply publish: %+v", evs)
	}
	if h := hist.take(); len(h) != 2 {
		t.Fatalf("mode mention_or_reply non-mentions must be quietly saved to History (2), got %d", len(h))
	}

	c.handle(message(ann, ann, false, text("direct"))) // a direct chat has no mode
	if evs := cap.take(); len(evs) != 1 || evs[0].Meta["group"] != "" || evs[0].Kind != "message" {
		t.Fatalf("direct: %+v", evs)
	}
}

func edit(original, newText string) *waE2E.Message {
	return &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		Key: &waCommon.MessageKey{ID: proto.String(original)}, EditedMessage: text(newText)}}
}

func TestEditsArePublishedAsRevisions(t *testing.T) {
	c, cap := newClient(t, t.TempDir())
	signIn(c)
	c.handle(&events.JoinedGroup{GroupInfo: types.GroupInfo{JID: group, GroupName: types.GroupName{Name: "Ski trip"}}})

	theirs := message(ann, ann, false, edit("ORIG1", "see you at nine"))
	c.handle(theirs)
	c.handle(message(ann, me, true, edit("ORIG2", "my fixed text")))
	c.handle(message(group, ann, false, edit("ORIG3", "group fixed text")))
	revoke := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("ORIG1")}}}
	if !c.handle(message(ann, ann, false, revoke)) { // other protocol messages are still not events
		t.Fatal("not acked")
	}
	evs := cap.take()
	if len(evs) != 3 {
		t.Fatalf("want 3 edit events, got %+v", evs)
	}
	if e := evs[0]; e.Kind != "edit" || e.Bucket != "" || e.Meta["edits"] != "ORIG1" || e.Text != "see you at nine" || e.Idem != theirs.Info.ID || e.Actor != "+16505550101" {
		t.Fatalf("another person's edit in a direct chat: %+v", e)
	}
	if e := evs[1]; e.Kind != "edit" || e.Bucket != "echo" || e.Meta["edits"] != "ORIG2" || e.Actor != "+16505550100" {
		t.Fatalf("my own edit: %+v", e)
	}
	if e := evs[2]; e.Kind != "edit" || e.Bucket != "echo" || e.Meta["edits"] != "ORIG3" || e.Meta["group"] != "1" {
		t.Fatalf("an edit in a group: %+v", e)
	}
}

func TestReceiptsForSentMessages(t *testing.T) {
	c, _ := newClient(t, t.TempDir())
	receipt := func(typ types.ReceiptType, ids ...string) {
		c.handle(&events.Receipt{MessageSource: types.MessageSource{Chat: ann, Sender: ann}, MessageIDs: ids, Type: typ, Timestamp: time.Now()})
	}
	c.track("SENT1") // what Send does with the id the server returned
	c.track("SENT2")
	c.track("")
	if c.Receipt("SENT1") != "sent" || c.Receipt("") != "" || c.Receipt("UNKNOWN") != "" {
		t.Fatalf("after the send: %q %q %q", c.Receipt("SENT1"), c.Receipt(""), c.Receipt("UNKNOWN"))
	}
	receipt(types.ReceiptTypeDelivered, "", "UNKNOWN", "SENT1") // an empty id and an unknown id are ignored
	if c.Receipt("SENT1") != "delivered" || c.Receipt("") != "" || c.Receipt("UNKNOWN") != "" || c.Receipt("SENT2") != "sent" {
		t.Fatalf("after delivery: %q %q %q %q", c.Receipt("SENT1"), c.Receipt(""), c.Receipt("UNKNOWN"), c.Receipt("SENT2"))
	}
	receipt(types.ReceiptTypeRetry, "SENT2")
	receipt(types.ReceiptTypeSender, "SENT2")
	if c.Receipt("SENT2") != "sent" {
		t.Fatalf("retry and own-device receipts are not delivery: %q", c.Receipt("SENT2"))
	}
	receipt(types.ReceiptTypeRead, "SENT1")
	receipt(types.ReceiptTypeDelivered, "SENT1") // a late delivery receipt does not undo "read"
	if c.Receipt("SENT1") != "read" {
		t.Fatalf("after read: %q", c.Receipt("SENT1"))
	}
	for i := 0; i < maxReceipts; i++ { // the map is bounded: the oldest ids are forgotten
		c.track("BULK" + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + time.Duration(i).String())
	}
	if c.Receipt("SENT1") != "" {
		t.Fatal("the receipt map is not bounded")
	}
}

func TestLoggedOutStopsReconnectingAndKeepsRunning(t *testing.T) {
	c, _ := newClient(t, t.TempDir())
	signIn(c)
	stop, done := make(chan struct{}), make(chan struct{})
	if !c.handle(&events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureLoggedOut}) {
		t.Fatal("not acked")
	}
	if state, detail := c.Health(); state != "not_paired" || detail != "unlinked from the phone" {
		t.Fatalf("health after the phone removed the device: %s / %s", state, detail)
	}
	c.bg.Wait() // the blank device for a later Pair is ready
	go func() { c.Run(stop); close(done) }()
	time.Sleep(3500 * time.Millisecond) // more than one pass of the Run loop
	select {
	case <-done:
		t.Fatal("Run ended: the process must stay alive after an unlink")
	default:
	}
	if c.client().IsConnected() || c.Paired() {
		t.Fatal("the client tried to reconnect after it was unlinked")
	}
	if state, detail := c.Health(); state != "not_paired" || detail != "unlinked from the phone" {
		t.Fatalf("health must stay: %s / %s", state, detail)
	}
	close(stop)
	<-done
}

func TestSendAndRevokeNeedALinkedDevice(t *testing.T) {
	c, _ := newClient(t, t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Revoke(ctx, ann.String(), "  "); err == nil || !strings.Contains(err.Error(), "Fix:") {
		t.Fatalf("Revoke without an id: %v", err)
	}
	if err := c.Revoke(ctx, ann.String(), "SENT1"); err == nil || !strings.Contains(err.Error(), "not linked") {
		t.Fatalf("Revoke without a session: %v", err)
	}
	if _, err := c.Send(ctx, "+16505550101", "hello"); err == nil || !strings.Contains(err.Error(), "not linked") {
		t.Fatalf("Send without a session: %v", err)
	}
	if state, _ := c.Health(); state != "not_paired" || c.Account() != "" {
		t.Fatalf("a new home is not paired: %s", state)
	}
}

func TestFatalStatesNotClobberedGroupEditMentionAndOwnSeenEviction(t *testing.T) {
	c, cap := newClient(t, t.TempDir())
	signIn(c)
	// Fatal states must not be clobbered by a subsequent Disconnected event.
	for _, evt := range []any{&events.StreamReplaced{}, &events.ClientOutdated{}, &events.TemporaryBan{Code: events.TempBanSentToTooManyPeople}} {
		c.handle(&events.Connected{})
		c.handle(evt)
		st1, det1 := c.Health()
		c.handle(&events.Disconnected{})
		st2, det2 := c.Health()
		if st1 != "error" || st2 != "error" || det1 != det2 || !c.isFatal() {
			t.Fatalf("Disconnected clobbered %T: before=%s/%q after=%s/%q fatal=%v", evt, st1, det1, st2, det2, c.isFatal())
		}
	}

	// Group edit that mentions me must NOT be marked echo.
	c.handle(&events.JoinedGroup{GroupInfo: types.GroupInfo{JID: group, GroupName: types.GroupName{Name: "Ski trip"}}})
	mentionEdit := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		Key:  &waCommon.MessageKey{ID: proto.String("ORIG-M")},
		EditedMessage: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        proto.String("@me updated time"),
			ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{me.String()}},
		}},
	}}
	c.handle(message(group, ann, false, mentionEdit))
	evs := cap.take()
	if len(evs) != 1 || evs[0].Kind != "edit" || evs[0].Meta["mentions_me"] != "1" || evs[0].Bucket == "echo" {
		t.Fatalf("group edit mentioning me was marked echo: %+v", evs)
	}

	// ownSeen must be evicted alongside receipts when maxReceipts is exceeded.
	c.track("OLD-OWN")
	c.handle(&events.Receipt{MessageSource: types.MessageSource{Chat: ann, Sender: ann}, MessageIDs: []string{"OLD-OWN"}, Type: types.ReceiptTypeSender, Timestamp: time.Now()})
	if !c.OwnDevice("OLD-OWN") {
		t.Fatal("OLD-OWN should be recorded in ownSeen")
	}
	for i := 0; i <= maxReceipts; i++ {
		c.track("EVICT-" + time.Duration(i).String())
	}
	if c.OwnDevice("OLD-OWN") {
		t.Fatal("ownSeen was not evicted alongside receipts")
	}
}
