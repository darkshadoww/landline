package imsg

// The tests build a Messages database file with the real SQLite driver, with the table and column names the
// production queries read, and run the production functions on it. The real ~/Library/Messages is never opened,
// and the Messages app is never called.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/delty/landline/internal/store"
)

const fixtureSchema = `
CREATE TABLE message(ROWID INTEGER PRIMARY KEY AUTOINCREMENT, guid TEXT UNIQUE, text TEXT, attributedBody BLOB, handle_id INTEGER DEFAULT 0,
  is_from_me INTEGER DEFAULT 0, date INTEGER, service TEXT, associated_message_type INTEGER DEFAULT 0, associated_message_guid TEXT,
  associated_message_emoji TEXT, item_type INTEGER DEFAULT 0, cache_has_attachments INTEGER DEFAULT 0, thread_originator_guid TEXT,
  error INTEGER DEFAULT 0, is_delivered INTEGER DEFAULT 0);
CREATE TABLE handle(ROWID INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT, service TEXT);
CREATE TABLE chat(ROWID INTEGER PRIMARY KEY AUTOINCREMENT, guid TEXT UNIQUE, chat_identifier TEXT, display_name TEXT, style INTEGER,
  service_name TEXT, account_login TEXT, last_addressed_handle TEXT);
CREATE TABLE chat_message_join(chat_id INTEGER, message_id INTEGER, PRIMARY KEY(chat_id, message_id));
CREATE TABLE IF NOT EXISTS chat_handle_join(chat_id INTEGER, handle_id INTEGER);`

const me = "me@example.com"

type fx struct {
	t   *testing.T
	db  *sql.DB
	seq int
	now time.Time
}

// newFixture makes the database, points the override at it and returns a writer.
func newFixture(t *testing.T) *fx {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "chat.db")
	t.Setenv("LANDLINE_CHAT_DB", path)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(fixtureSchema); err != nil {
		t.Fatal(err)
	}
	return &fx{t: t, db: db, now: time.Now().Add(-time.Hour)}
}

func (f *fx) exec(q string, args ...any) int64 {
	res, err := f.db.Exec(q, args...)
	if err != nil {
		f.t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func (f *fx) handle(id string) int64 {
	return f.exec("INSERT INTO handle(id,service) VALUES(?,'iMessage')", id)
}

func (f *fx) chat(guid, ident, name string, style int, account string) int64 {
	return f.exec("INSERT INTO chat(guid,chat_identifier,display_name,style,service_name,account_login,last_addressed_handle) VALUES(?,?,?,?,'iMessage',?,?)",
		guid, ident, name, style, "E:"+account, account)
}

type msg struct {
	text      string
	body      []byte
	handle    int64
	chat      int64
	fromMe    bool
	service   string
	assoc     int
	assocGUID string
	emoji     string
	itemType  int
	origin    string
	at        time.Time
	delivered bool
	errCode   int
}

// add inserts one message one second after the previous one and returns its guid.
func (f *fx) add(m msg) string {
	f.seq++
	guid := fmt.Sprintf("GUID-%03d", f.seq)
	if m.at.IsZero() {
		f.now = f.now.Add(time.Second)
		m.at = f.now
	}
	if m.service == "" {
		m.service = "iMessage"
	}
	var text any
	if m.text != "" {
		text = m.text
	}
	id := f.exec(`INSERT INTO message(guid,text,attributedBody,handle_id,is_from_me,date,service,associated_message_type,associated_message_guid,
		associated_message_emoji,item_type,thread_originator_guid,error,is_delivered) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		guid, text, m.body, m.handle, m.fromMe, toApple(m.at), m.service, m.assoc, nullIfEmpty(m.assocGUID), nullIfEmpty(m.emoji), m.itemType, nullIfEmpty(m.origin), m.errCode, m.delivered)
	if m.chat != 0 {
		f.exec("INSERT INTO chat_message_join(chat_id,message_id) VALUES(?,?)", m.chat, id)
	}
	return guid
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// typedstream builds an attributedBody blob the way Messages archives an NSAttributedString.
func typedstream(text string) []byte {
	b := []byte("\x04\x0bstreamtyped\x81\xe8\x03\x84\x01@\x84\x84\x84\x12NSAttributedString\x00\x84\x84\x08NSObject\x00\x85\x92\x84\x84\x84\x08NSString\x01\x94\x84\x01+")
	if n := len(text); n < 128 {
		b = append(b, byte(n))
	} else {
		b = append(b, 0x81, byte(n), byte(n>>8))
	}
	b = append(b, text...)
	return append(b, "\x86\x84\x02iI\x01\x05\x92\x84\x84\x84\x0cNSDictionary\x00\x94\x84\x01i\x01\x92\x84\x96\x96\x1d__kIMMessagePartAttributeName\x86\x86"...)
}

type captured struct {
	mu   sync.Mutex
	evs  []store.Event
	fail bool
}

func (c *captured) publish(e *store.Event) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail {
		return false, errors.New("store is full")
	}
	c.evs = append(c.evs, *e)
	return true, nil
}
func (c *captured) all() []store.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]store.Event{}, c.evs...)
}

// source opens a real store in the test home and runs the first sync, which only sets the cursor.
func source(t *testing.T) (*Source, *captured) {
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })
	c := &captured{}
	s := &Source{S: st, Publish: c.publish}
	if n, err := s.sync(); err != nil || n != 0 {
		t.Fatalf("first sync: %d events, error %v", n, err)
	}
	return s, c
}

func mustSync(t *testing.T, s *Source) {
	t.Helper()
	if _, err := s.sync(); err != nil {
		t.Fatal(err)
	}
}

func TestOverrideNeedsLandlineHome(t *testing.T) {
	newFixture(t)
	fixturePath := DBPath()
	t.Setenv("LANDLINE_HOME", "")
	if DBPath() == fixturePath {
		t.Fatal("LANDLINE_CHAT_DB was honored without LANDLINE_HOME")
	}
}

func TestTextOnlyInAttributedBody(t *testing.T) {
	f := newFixture(t)
	h, c := f.handle("+16505550101"), f.chat("iMessage;-;+16505550101", "+16505550101", "", 45, me)
	f.add(msg{text: "seed", handle: h, chat: c})
	s, cap := source(t)
	long := strings.Repeat("long text ", 30) // over 127 bytes: a two-byte length in the archive
	f.add(msg{body: typedstream("dinner at eight?"), handle: h, chat: c})
	f.add(msg{body: typedstream(long), handle: h, chat: c})
	mustSync(t, s)
	evs := cap.all()
	if len(evs) != 2 || evs[0].Text != "dinner at eight?" || evs[1].Text != strings.TrimSpace(long) {
		t.Fatalf("events: %+v", evs)
	}
	if evs[0].Kind != "message" || evs[0].Actor != "+16505550101" || evs[0].Meta["service"] != "imessage" {
		t.Fatalf("event: %+v", evs[0])
	}
	conv, err := Conversation("+16505550101", 10, time.Time{})
	if err != nil || len(conv) != 3 || conv[1].Text != "dinner at eight?" {
		t.Fatalf("conversation: %v %+v", err, conv)
	}
}

func TestGroupAndDirect(t *testing.T) {
	f := newFixture(t)
	h1, h2 := f.handle("+16505550101"), f.handle("+16505550102")
	direct, group := f.chat("iMessage;-;+16505550101", "+16505550101", "", 45, me), f.chat("iMessage;+;chat777", "chat777", "Ski trip", 43, me)
	s, cap := source(t)
	f.add(msg{text: "direct hello", handle: h1, chat: direct})
	mine := f.add(msg{text: "who is in?", chat: group, fromMe: true})
	f.add(msg{text: "group hello", handle: h2, chat: group})
	f.add(msg{text: "me!", handle: h2, chat: group, origin: mine})
	f.add(msg{itemType: 2, handle: h2, chat: group}) // a group rename row: not a message
	mustSync(t, s)
	evs := cap.all()
	if len(evs) != 4 {
		t.Fatalf("want 4 events, got %+v", evs)
	}
	if d := evs[0]; d.Meta["group"] != "" || d.Conversation != "iMessage;-;+16505550101" || d.Kind != "message" {
		t.Fatalf("direct: %+v", d)
	}
	if o := evs[1]; o.Kind != "sent" || o.Bucket != "echo" || o.Actor != "me" || o.Meta["group"] != "1" {
		t.Fatalf("my group message: %+v", o)
	}
	if g := evs[2]; g.Meta["group"] != "1" || g.Meta["chat_name"] != "Ski trip" || g.Conversation != "iMessage;+;chat777" || g.Actor != "+16505550102" || g.Meta["mentions_me"] != "" {
		t.Fatalf("group: %+v", g)
	}
	if r := evs[3]; r.Meta["mentions_me"] != "1" {
		t.Fatalf("a reply to my message in a group must be marked: %+v", r)
	}
	chats, err := Chats(10)
	if err != nil || len(chats) != 2 || !chats[0].Group || chats[0].Name != "Ski trip" || chats[1].Group {
		t.Fatalf("chats: %v %+v", err, chats)
	}
}

func TestReactionTypes(t *testing.T) {
	f := newFixture(t)
	h, c := f.handle("+16505550101"), f.chat("iMessage;-;+16505550101", "+16505550101", "", 45, me)
	target := f.add(msg{text: "see you at 8", chat: c, fromMe: true})
	s, cap := source(t)
	want := map[int]string{2000: "love", 2001: "like", 2002: "dislike", 2003: "laugh", 2004: "emphasize", 2005: "question", 2006: "emoji", 2007: "sticker",
		3000: "removed_love", 3001: "removed_like", 3002: "removed_dislike", 3003: "removed_laugh", 3004: "removed_emphasize", 3005: "removed_question", 3006: "removed_emoji"}
	order := []int{2000, 2001, 2002, 2003, 2004, 2005, 2006, 2007, 3000, 3001, 3002, 3003, 3004, 3005, 3006}
	for _, typ := range order {
		m := msg{text: `Liked "see you at 8"`, handle: h, chat: c, assoc: typ, assocGUID: "p:0/" + target}
		if typ == 2006 {
			m.text, m.emoji = "", "🎉" // iOS 18 leaves the text empty for an emoji tapback
		}
		if typ == 2007 {
			m.assocGUID = "bp:" + target
		}
		f.add(m)
	}
	mustSync(t, s)
	evs := cap.all()
	if len(evs) != len(order) {
		t.Fatalf("want %d reaction events, got %d", len(order), len(evs))
	}
	for i, typ := range order {
		e := evs[i]
		if e.Kind != "reaction" || e.Bucket != "echo" || e.Meta["reaction"] != want[typ] || e.Meta["reaction_to"] != target {
			t.Fatalf("type %d: %+v", typ, e)
		}
		if typ == 2006 && e.Meta["emoji"] != "🎉" {
			t.Fatalf("emoji tapback lost its emoji: %+v", e)
		}
		if typ == 2001 && e.Text != `Liked "see you at 8"` {
			t.Fatalf("the literal text must stay: %+v", e)
		}
	}
}

func TestSelfMessageTwinDropped(t *testing.T) {
	f := newFixture(t)
	self, other := f.handle(me), f.handle("+16505550101")
	selfChat, otherChat := f.chat("iMessage;-;"+me, me, "", 45, me), f.chat("iMessage;-;+16505550101", "+16505550101", "", 45, me)
	s, cap := source(t)
	at := time.Now().Add(-time.Minute)
	f.add(msg{text: "note to self", handle: self, chat: selfChat, fromMe: true, at: at})
	f.add(msg{body: typedstream("note to self"), handle: self, chat: selfChat, at: at.Add(2 * time.Second)}) // the incoming twin
	// Not twins: the same text from another person, and the same text to myself much later.
	f.add(msg{text: "ok", chat: otherChat, handle: other, fromMe: true, at: at.Add(10 * time.Second)})
	f.add(msg{text: "ok", chat: otherChat, handle: other, at: at.Add(11 * time.Second)})
	f.add(msg{text: "note to self", handle: self, chat: selfChat, at: at.Add(30 * time.Second)})
	mustSync(t, s)
	evs := cap.all()
	if len(evs) != 4 {
		t.Fatalf("want 4 events (twin dropped), got %d: %+v", len(evs), evs)
	}
	if evs[0].Kind != "sent" || evs[0].Text != "note to self" || evs[1].Kind != "sent" || evs[2].Kind != "message" || evs[2].Actor != "+16505550101" || evs[3].Kind != "message" {
		t.Fatalf("events: %+v", evs)
	}
}

func TestAccountMismatchFailsClosedAndRepinResumes(t *testing.T) {
	f := newFixture(t)
	h, c := f.handle("+16505550101"), f.chat("iMessage;-;+16505550101", "+16505550101", "", 45, me)
	s, cap := source(t)
	if got := PinnedAccount(s.S); got != me {
		t.Fatalf("first run must pin %s, pinned %q", me, got)
	}
	f.add(msg{text: "before", handle: h, chat: c})
	mustSync(t, s)
	// Someone signs Messages in to another account: the newest chat carries the new login.
	c2 := f.chat("iMessage;-;+16505550199", "+16505550199", "", 45, "intruder@example.com")
	f.add(msg{text: "after the switch", handle: h, chat: c2})
	for i := 0; i < 2; i++ {
		if n, err := s.sync(); !errors.Is(err, ErrAccountMismatch) || n != 0 {
			t.Fatalf("sync after an account change: %d events, error %v", n, err)
		}
	}
	var health map[string]string
	s.S.GetJSON("imessage.health", &health)
	if health["state"] != "account_mismatch" || !strings.Contains(health["detail"], "Fix:") {
		t.Fatalf("health: %+v", health)
	}
	if evs := cap.all(); len(evs) != 1 || evs[0].Text != "before" {
		t.Fatalf("nothing may be published during a mismatch: %+v", evs)
	}
	if got := Repin(s.S); got != "intruder@example.com" {
		t.Fatalf("Repin returned %q", got)
	}
	s.S.GetJSON("imessage.health", &health)
	if health["state"] != "ok" {
		t.Fatalf("health after Repin: %+v", health)
	}
	mustSync(t, s)
	if evs := cap.all(); len(evs) != 2 || evs[1].Text != "after the switch" {
		t.Fatalf("after Repin the held message must be published once: %+v", evs)
	}
}

// The real Run loop with the real file watcher: the first pass sets the cursor at the current row, and one new
// row gives exactly one event.
func TestCursorStartsAtCurrentRowAndNewRowGivesOneEvent(t *testing.T) {
	f := newFixture(t)
	h, c := f.handle("+16505550101"), f.chat("iMessage;-;+16505550101", "+16505550101", "", 45, me)
	for i := 0; i < 3; i++ {
		f.add(msg{text: "old message", handle: h, chat: c})
	}
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer st.DB.Close()
	cap := &captured{}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { (&Source{S: st, Publish: cap.publish}).Run(stop); close(done) }()
	defer func() { close(stop); <-done }()
	waitFor(t, "the first-run cursor", func() bool { return st.Get("imessage.cursor") == "3" })
	if evs := cap.all(); len(evs) != 0 {
		t.Fatalf("old messages were imported: %+v", evs)
	}
	f.add(msg{text: "new message", handle: h, chat: c})
	waitFor(t, "the new event", func() bool { return len(cap.all()) >= 1 })
	waitFor(t, "the cursor to move", func() bool { return st.Get("imessage.cursor") == "4" })
	f.exec("UPDATE message SET is_delivered=1 WHERE ROWID=4") // a later write to the same row must not publish again
	time.Sleep(1500 * time.Millisecond)
	if evs := cap.all(); len(evs) != 1 || evs[0].Text != "new message" {
		t.Fatalf("want exactly one event, got %+v", evs)
	}
	var health map[string]string
	st.GetJSON("imessage.health", &health)
	if health["state"] != "ok" {
		t.Fatalf("health: %+v", health)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 150; i++ { // 15 seconds at most
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestSearchDoesNotMatchTypedstreamClassNames(t *testing.T) {
	f := newFixture(t)
	h, c := f.handle("+16505550101"), f.chat("iMessage;-;+16505550101", "+16505550101", "", 45, me)
	f.add(msg{body: typedstream("the lease is signed"), handle: h, chat: c})
	f.add(msg{body: typedstream("Lease " + strings.Repeat("renewal terms ", 20)), handle: h, chat: c}) // a long text, match at its start
	f.add(msg{body: typedstream("lease"), handle: h, chat: c})                                         // the whole text is the match
	f.add(msg{text: "plain lease text", handle: h, chat: c})
	for _, q := range []string{"NSString", "NSDictionary", "streamtyped", "NSAttributedString", "kIMMessagePart"} {
		if evs, err := Search(q, "", time.Time{}, 10); err != nil || len(evs) != 0 {
			t.Fatalf("search %q matched archive bytes: %v %+v", q, err, evs)
		}
	}
	evs, err := Search("LEASE", "", time.Time{}, 10)
	if err != nil || len(evs) != 4 {
		t.Fatalf("search must find the text in both columns: %v %+v", err, evs)
	}
	if evs, _ := Search("lease", "", time.Now().Add(time.Hour), 10); len(evs) != 0 {
		t.Fatalf("since filter ignored: %+v", evs)
	}
}

func TestShortHandleDoesNotMatchUnrelatedChats(t *testing.T) {
	f := newFixture(t)
	h1, h2 := f.handle("+16505550101"), f.handle("+14155550101")
	c1, c2 := f.chat("iMessage;-;+16505550101", "+16505550101", "", 45, me), f.chat("iMessage;-;+14155550101", "+14155550101", "", 45, me)
	f.add(msg{text: "budget from the first person", handle: h1, chat: c1})
	f.add(msg{text: "budget from the second person", handle: h2, chat: c2})
	for _, short := range []string{"1", "01", "+1", "101"} {
		if evs, err := Conversation(short, 10, time.Time{}); err != nil || len(evs) != 0 {
			t.Fatalf("Conversation(%q) matched unrelated chats: %v %+v", short, err, evs)
		}
		if evs, err := Search("budget", short, time.Time{}, 10); err != nil || len(evs) != 0 {
			t.Fatalf("Search with person %q matched unrelated chats: %v %+v", short, err, evs)
		}
	}
	if evs, _ := Search("budget", "(650) 555-0101", time.Time{}, 10); len(evs) != 1 || evs[0].Actor != "+16505550101" {
		t.Fatalf("a full number must match its own chat only: %+v", evs)
	}
	if evs, _ := Conversation("6505550101", 10, time.Time{}); len(evs) != 1 {
		t.Fatalf("Conversation by number: %+v", evs)
	}
	if HasSentTo("+16505550101") {
		t.Fatal("nothing was sent to this person")
	}
}

func TestDoctorReportsOldestRow(t *testing.T) {
	f := newFixture(t)
	if oldest, rows, err := Doctor(); err != nil || rows != 0 || !oldest.IsZero() {
		t.Fatalf("empty database: %v %d %v", oldest, rows, err)
	}
	h, c := f.handle("+16505550101"), f.chat("iMessage;-;+16505550101", "+16505550101", "", 45, me)
	first := time.Date(2019, 3, 4, 5, 6, 7, 0, time.UTC)
	f.add(msg{text: "oldest", handle: h, chat: c, at: first})
	f.add(msg{text: "newer", handle: h, chat: c})
	oldest, rows, err := Doctor()
	if err != nil || rows != 2 || !oldest.Equal(first) {
		t.Fatalf("Doctor: %v %d %v", oldest, rows, err)
	}
	if n, err := Check(); err != nil || n != 2 {
		t.Fatalf("Check: %d %v", n, err)
	}
	if a := Account(); a != me {
		t.Fatalf("Account: %q", a)
	}
}

func TestDryRunAndSendNeverReachMessagesOnAFixture(t *testing.T) {
	newFixture(t)
	for _, bad := range []string{"", "   ", "bob", "not an address", "a@b", "@example.com", "two@@example.com", "12", "+1650555010012345678", "+1650\n5550101"} {
		if err := DryRun(bad); err == nil || !strings.Contains(err.Error(), "Fix:") {
			t.Fatalf("DryRun(%q) = %v", bad, err)
		}
		if _, err := SendDetailed(context.Background(), bad, "x"); err == nil {
			t.Fatalf("SendDetailed(%q) accepted a bad recipient", bad)
		}
	}
	for _, good := range []string{"+16505550101", "(650) 555-0101", "32665", "ann@example.com", "iMessage;-;+16505550101"} {
		if err := DryRun(good); err != nil {
			t.Fatalf("DryRun(%q) = %v", good, err)
		}
	}
	// A fixture instance refuses the send before the Messages app is called.
	if r, err := SendDetailed(context.Background(), "+16505550101", "hello"); err == nil || r.GUID != "" || !strings.Contains(err.Error(), "fixture") {
		t.Fatalf("SendDetailed on a fixture: %+v %v", r, err)
	}
	if guid, err := Send(context.Background(), "+16505550101", "hello"); err == nil || guid != "" {
		t.Fatalf("Send on a fixture: %q %v", guid, err)
	}
}

// confirm is the part of a send that reads the database after Messages took the text.
func TestConfirmReadsServiceDeliveryAndError(t *testing.T) {
	f := newFixture(t)
	h, c := f.handle("+16505550101"), f.chat("iMessage;-;+16505550101", "+16505550101", "", 45, me)
	f.add(msg{text: "hello", handle: h, chat: c, fromMe: true}) // an old identical message must not confirm a new send
	before, _ := Check()
	ctx := context.Background()
	if _, err := confirm(ctx, before, "+16505550101", "participant", "hello", 900*time.Millisecond, 0); !errors.Is(err, ErrUncertain) {
		t.Fatalf("no new row: want ErrUncertain, got %v", err)
	}
	rcs := f.add(msg{body: typedstream("hello"), handle: h, chat: c, fromMe: true, service: "RCS", delivered: true})
	r, err := confirm(ctx, before, "+16505550101", "participant", " hello ", time.Second, time.Second)
	if err != nil || r != (SendResult{GUID: rcs, Service: "RCS", Delivered: true}) {
		t.Fatalf("RCS send: %+v %v", r, err)
	}
	before, _ = Check()
	sms := f.add(msg{text: "by sms", handle: h, chat: c, fromMe: true, service: "SMS"})
	if r, err := confirm(ctx, before, "iMessage;-;+16505550101", "chat", "by sms", time.Second, 5*time.Second); err != nil || r.GUID != sms || r.Service != "SMS" || r.Delivered {
		t.Fatalf("SMS send: %+v %v", r, err)
	}
	before, _ = Check()
	bad := f.add(msg{text: "fails", handle: h, chat: c, fromMe: true, errCode: 22})
	if r, err := confirm(ctx, before, "+16505550101", "participant", "fails", time.Second, time.Second); err == nil || r.GUID != bad || r.Error != 22 {
		t.Fatalf("failed send: %+v %v", r, err)
	}
	before, _ = Check()
	f.add(msg{text: "for someone else", handle: f.handle("+14155550101"), chat: c, fromMe: true})
	if _, err := confirm(ctx, before, "+16505550101", "participant", "for someone else", 500*time.Millisecond, 0); !errors.Is(err, ErrUncertain) {
		t.Fatalf("a row for another recipient confirmed the send: %v", err)
	}
}

func TestPublishErrorKeepsCursor(t *testing.T) {
	f := newFixture(t)
	h, c := f.handle("+16505550101"), f.chat("iMessage;-;+16505550101", "+16505550101", "", 45, me)
	s, cap := source(t)
	f.add(msg{text: "must not be lost", handle: h, chat: c})
	cap.fail = true
	if _, err := s.sync(); err == nil {
		t.Fatal("a failed publish must be an error")
	}
	cap.fail = false
	mustSync(t, s)
	mustSync(t, s)
	if evs := cap.all(); len(evs) != 1 {
		t.Fatalf("want the message once after the store recovered, got %+v", evs)
	}
}

func TestMultiAliasDoesNotFalseMismatchAndConfirmNormalizes(t *testing.T) {
	f := newFixture(t)
	h, c1 := f.handle("+16505550101"), f.chat("iMessage;-;+16505550101", "+16505550101", "", 45, me)
	s, cap := source(t)
	// Newest chat uses the user's phone alias (P:+16505559900) of the same Apple account.
	c2 := f.exec("INSERT INTO chat(guid,chat_identifier,display_name,style,service_name,account_login,last_addressed_handle) VALUES(?,?,?,?,'iMessage',?,?)",
		"iMessage;-;+16505550102", "+16505550102", "", 45, "P:+16505559900", "+16505559900")
	f.add(msg{text: "via phone alias", handle: h, chat: c2})
	n, err := s.sync()
	if err != nil || n != 1 {
		t.Fatalf("phone alias of same Apple account caused mismatch: n=%d err=%v", n, err)
	}
	if len(cap.all()) != 1 || cap.all()[0].Text != "via phone alias" {
		t.Fatalf("captured = %+v", cap.all())
	}

	// confirm normalizes \r\n and \uFFFC.
	before, _ := Check()
	guid := f.add(msg{text: "line1\n\uFFFCline2", handle: h, chat: c1, fromMe: true, service: "iMessage", delivered: true})
	res, err := confirm(context.Background(), before, "+16505550101", "participant", "  line1\r\nline2  ", time.Second, time.Second)
	if err != nil || res.GUID != guid {
		t.Fatalf("confirm with CRLF/U+FFFC failed: %+v %v", res, err)
	}
	// sendScript must read inputs from env (system attribute), never argv.
	if strings.Contains(sendScript, "on run argv") || !strings.Contains(sendScript, `system attribute "LANDLINE_IMSG_TEXT"`) {
		t.Errorf("sendScript must pass message text via env, not argv")
	}
}
