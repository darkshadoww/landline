package calls

// The tests build call-history and voicemail database files with the real SQLite driver, with the table and
// column names the production queries read, and run the production functions on them. The real call history
// and voicemail store are never opened.

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/delty/landline/internal/store"
)

const callSchema = `CREATE TABLE ZCALLRECORD(Z_PK INTEGER PRIMARY KEY AUTOINCREMENT, ZUNIQUE_ID TEXT, ZADDRESS BLOB, ZNAME TEXT, ZDATE REAL, ZDURATION REAL,
  ZORIGINATED INTEGER, ZANSWERED INTEGER, ZCALLTYPE INTEGER, ZSERVICE_PROVIDER TEXT, ZHASMESSAGE INTEGER, ZJUNKCONFIDENCE INTEGER, ZLOCATION TEXT)`
const vmSchema = `CREATE TABLE ZSTOREDMESSAGE(Z_PK INTEGER PRIMARY KEY AUTOINCREMENT, ZFROM BLOB, ZDATECREATED REAL, ZDATEDELETED REAL, ZDURATION REAL,
  ZTRANSCRIPT BLOB, ZPROVIDER TEXT, ZRECORDUUID BLOB)`

func makeDB(t *testing.T, env, schema string) *sql.DB {
	path := filepath.Join(t.TempDir(), "fixture.sqlite")
	t.Setenv(env, path)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	return db
}

// setup makes a test home, a call history, and points the voicemail store at a file that does not exist.
func setup(t *testing.T) *sql.DB {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	t.Setenv("LANDLINE_VOICEMAIL_DB", filepath.Join(t.TempDir(), "none.sqlitedb"))
	return makeDB(t, "LANDLINE_CALLS_DB", callSchema)
}

type call struct {
	addr, name, provider, location string
	originated, answered, hasMsg   int
	junk, ctype                    int
	dur                            float64
	at                             time.Time
}

var clock = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

func addCall(t *testing.T, db *sql.DB, c call) {
	t.Helper()
	if c.at.IsZero() {
		clock = clock.Add(time.Minute)
		c.at = clock
	}
	if c.provider == "" {
		c.provider = "com.apple.Telephony"
	}
	if c.ctype == 0 {
		c.ctype = 1
	}
	if _, err := db.Exec(`INSERT INTO ZCALLRECORD(ZUNIQUE_ID,ZADDRESS,ZNAME,ZDATE,ZDURATION,ZORIGINATED,ZANSWERED,ZCALLTYPE,ZSERVICE_PROVIDER,ZHASMESSAGE,ZJUNKCONFIDENCE,ZLOCATION)
		VALUES(lower(hex(randomblob(8))),?,?,?,?,?,?,?,?,?,?,?)`, []byte(c.addr), c.name, float64(c.at.Unix()-epoch), c.dur, c.originated, c.answered, c.ctype, c.provider, c.hasMsg, c.junk, c.location); err != nil {
		t.Fatal(err)
	}
}

func addVoicemail(t *testing.T, db *sql.DB, from string, at time.Time, transcript string, deleted bool) {
	t.Helper()
	var del any
	if deleted {
		del = float64(at.Unix() - epoch)
	}
	var tr any
	if transcript != "" {
		tr = []byte(transcript)
	}
	if _, err := db.Exec(`INSERT INTO ZSTOREDMESSAGE(ZFROM,ZDATECREATED,ZDATEDELETED,ZDURATION,ZTRANSCRIPT,ZPROVIDER,ZRECORDUUID) VALUES(?,?,?,?,?,?,randomblob(16))`,
		[]byte(from), float64(at.Unix()-epoch), del, 21.0, tr, "com.apple.Telephony"); err != nil {
		t.Fatal(err)
	}
}

type captured struct {
	mu     sync.Mutex
	evs    []store.Event
	failAt int // 1-based number of the publish that fails, 0 for none
	calls  int
}

func (c *captured) publish(e *store.Event) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.failAt != 0 && c.calls >= c.failAt {
		return false, errors.New("store is full")
	}
	c.evs = append(c.evs, *e)
	return true, nil
}

func source(t *testing.T) (*Source, *captured) {
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })
	c := &captured{}
	return &Source{S: st, Publish: c.publish}, c
}

func TestOverridesNeedLandlineHome(t *testing.T) {
	setup(t)
	callsPath, vmPath := DBPath(), VoicemailPath()
	t.Setenv("LANDLINE_HOME", "")
	if DBPath() == callsPath || VoicemailPath() == vmPath {
		t.Fatal("a path override was honored without LANDLINE_HOME")
	}
}

func TestCallKinds(t *testing.T) {
	db := setup(t)
	addCall(t, db, call{addr: "+16505550100", name: "Old Call"}) // before the first run: not an event
	s, cap := source(t)
	if err := s.sync(); err != nil {
		t.Fatal(err)
	}
	addCall(t, db, call{addr: "(650) 555-0101", name: "Ann Lee", location: "Palo Alto, CA"})             // missed
	addCall(t, db, call{addr: "6505550102", answered: 1, dur: 61})                                       // answered
	addCall(t, db, call{addr: "+16505550103", originated: 1, answered: 1, dur: 12})                      // outgoing
	addCall(t, db, call{addr: "+16505550104", answered: 1, junk: 3, dur: 5})                             // junk, but answered
	addCall(t, db, call{addr: "+16505550105", junk: 2})                                                  // junk, missed
	addCall(t, db, call{addr: "+16505550106", hasMsg: 1})                                                // missed with the voicemail flag
	addCall(t, db, call{addr: "ann@example.com", provider: "com.apple.FaceTime", ctype: 8, answered: 1}) // FaceTime video
	addCall(t, db, call{addr: "+16505550108", provider: "com.apple.FaceTime", ctype: 16, originated: 1}) // FaceTime audio
	if err := s.sync(); err != nil {
		t.Fatal(err)
	}
	if err := s.sync(); err != nil { // a second pass publishes nothing new
		t.Fatal(err)
	}
	want := []struct{ kind, bucket, actor, service, junk string }{
		{"missed_call", "", "+16505550101", "phone", ""},
		{"call", "echo", "+16505550102", "phone", ""},
		{"call_out", "echo", "+16505550103", "phone", ""},
		{"call", "echo", "+16505550104", "phone", ""},
		{"missed_call", "strangers", "+16505550105", "phone", "1"},
		{"voicemail", "", "+16505550106", "phone", ""},
		{"call", "echo", "ann@example.com", "facetime_video", ""},
		{"call_out", "echo", "+16505550108", "facetime_audio", ""},
	}
	if len(cap.evs) != len(want) {
		t.Fatalf("want %d events, got %d: %+v", len(want), len(cap.evs), cap.evs)
	}
	for i, w := range want {
		e := cap.evs[i]
		if e.Kind != w.kind || e.Bucket != w.bucket || e.Actor != w.actor || e.Meta["service"] != w.service || e.Meta["junk"] != w.junk || e.Source != "calls" || e.Idem == "" {
			t.Fatalf("call %d: want %+v, got %+v", i, w, e)
		}
	}
	if e := cap.evs[0]; e.ActorName != "Ann Lee" || e.Meta["location"] != "Palo Alto, CA" || !strings.Contains(e.Text, "Ann Lee") {
		t.Fatalf("missed call details: %+v", e)
	}
	if e := cap.evs[1]; e.Meta["duration_s"] != "61" {
		t.Fatalf("duration: %+v", e)
	}
	for dir, n := range map[string]int{"": 9, "in": 7, "out": 2, "missed": 4} {
		evs, err := Recent(time.Time{}, dir, 50)
		if err != nil || len(evs) != n {
			t.Fatalf("Recent(%q): want %d, got %d (%v)", dir, n, len(evs), err)
		}
	}
	evs, _ := Recent(time.Time{}, "", 2)
	if len(evs) != 2 || evs[0].Actor != "+16505550108" || evs[0].At < evs[1].At {
		t.Fatalf("Recent must be newest first: %+v", evs)
	}
	if n, err := Check(); err != nil || n != 9 {
		t.Fatalf("Check: %d %v", n, err)
	}
}

func TestSchemaWithAMissingColumnGivesTheNamedError(t *testing.T) {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	t.Setenv("LANDLINE_VOICEMAIL_DB", filepath.Join(t.TempDir(), "none.sqlitedb"))
	db := makeDB(t, "LANDLINE_CALLS_DB", strings.Replace(callSchema, "ZJUNKCONFIDENCE INTEGER, ", "", 1))
	db.Exec("INSERT INTO ZCALLRECORD(ZADDRESS,ZDATE) VALUES('+16505550101',1)")
	check := func(err error, table, column string) {
		t.Helper()
		var se *SchemaError
		if !errors.As(err, &se) || se.Table != table || se.Column != column || !strings.Contains(err.Error(), "Fix:") {
			t.Fatalf("want a schema error for %s.%s, got %v", table, column, err)
		}
		if column != "" && !strings.Contains(err.Error(), table+"."+column) {
			t.Fatalf("the error must name the column: %v", err)
		}
	}
	_, err := Check()
	check(err, "ZCALLRECORD", "ZJUNKCONFIDENCE")
	evs, err := Recent(time.Time{}, "", 10)
	check(err, "ZCALLRECORD", "ZJUNKCONFIDENCE")
	if evs != nil {
		t.Fatalf("a schema error must not come with data: %+v", evs)
	}
	s, cap := source(t)
	check(s.sync(), "ZCALLRECORD", "ZJUNKCONFIDENCE")
	if s.S.Get("calls.cursor") != "" || len(cap.evs) != 0 {
		t.Fatal("the source moved on a schema it cannot read")
	}

	// The table itself is gone.
	makeDB(t, "LANDLINE_CALLS_DB", "CREATE TABLE ZOTHER(Z_PK INTEGER)")
	_, err = Check()
	check(err, "ZCALLRECORD", "")

	// The voicemail store lost a column: Voicemails names it, and the call list still works.
	makeDB(t, "LANDLINE_CALLS_DB", callSchema)
	makeDB(t, "LANDLINE_VOICEMAIL_DB", strings.Replace(vmSchema, "ZTRANSCRIPT BLOB, ", "", 1))
	_, err = Voicemails(time.Time{}, 10)
	check(err, "ZSTOREDMESSAGE", "ZTRANSCRIPT")
	_, present, err := CheckVoicemail()
	check(err, "ZSTOREDMESSAGE", "ZTRANSCRIPT")
	if !present {
		t.Fatal("the store is present")
	}
	check(s.syncVoicemail(), "ZSTOREDMESSAGE", "ZTRANSCRIPT")
	if evs, err := Recent(time.Time{}, "", 10); err != nil || len(evs) != 0 {
		t.Fatalf("calls must still list: %v %+v", err, evs)
	}
}

func TestVoicemailCursorDoesNotPassAnUnsavedRow(t *testing.T) {
	setup(t)
	vdb := makeDB(t, "LANDLINE_VOICEMAIL_DB", vmSchema)
	base := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	addVoicemail(t, vdb, "+16505550100", base, "an old voicemail from before the first run", false)
	s, cap := source(t)
	if err := s.syncVoicemail(); err != nil || s.S.Get("voicemail.cursor") != "1" || len(cap.evs) != 0 {
		t.Fatalf("first run: %v cursor %q events %d", err, s.S.Get("voicemail.cursor"), len(cap.evs))
	}
	addVoicemail(t, vdb, "tel:+16505550101", base.Add(time.Minute), "Hi it is Ann please call me back", false)
	addVoicemail(t, vdb, "+16505550102", base.Add(2*time.Minute), "", false)
	addVoicemail(t, vdb, "+16505550103", base.Add(3*time.Minute), "this one was deleted on the phone", true)
	addVoicemail(t, vdb, "+16505550104", base.Add(4*time.Minute), "the last one in the list", false)
	cap.failAt = 2 // the store fails on the second voicemail
	if err := s.syncVoicemail(); err == nil {
		t.Fatal("a failed publish must be reported")
	}
	if got := s.S.Get("voicemail.cursor"); got != "2" {
		t.Fatalf("the cursor must stop at the last saved voicemail (2), got %s", got)
	}
	cap.failAt = 0
	if err := s.syncVoicemail(); err != nil {
		t.Fatal(err)
	}
	if err := s.syncVoicemail(); err != nil {
		t.Fatal(err)
	}
	if len(cap.evs) != 3 || s.S.Get("voicemail.cursor") != "5" {
		t.Fatalf("want 3 voicemails and cursor 5, got %d and %s: %+v", len(cap.evs), s.S.Get("voicemail.cursor"), cap.evs)
	}
	first, second := cap.evs[0], cap.evs[1]
	if first.Kind != "voicemail" || first.Actor != "+16505550101" || first.Text != "Hi it is Ann please call me back" || first.Meta["transcript"] != "1" || !strings.HasPrefix(first.Idem, "vm-") {
		t.Fatalf("voicemail with a transcript: %+v", first)
	}
	if second.Actor != "+16505550102" || second.Meta["transcript"] != "" || !strings.Contains(second.Text, "no transcript") {
		t.Fatalf("voicemail without a transcript: %+v", second)
	}
	if cap.evs[2].Actor != "+16505550104" {
		t.Fatalf("the deleted voicemail must be skipped: %+v", cap.evs[2])
	}
}

func TestRecentMergesVoicemailsByTime(t *testing.T) {
	db := setup(t)
	if evs, err := Voicemails(time.Time{}, 10); err != nil || len(evs) != 0 { // no store on this Mac
		t.Fatalf("no store: %v %+v", err, evs)
	}
	if n, present, err := CheckVoicemail(); err != nil || present || n != 0 {
		t.Fatalf("CheckVoicemail without a store: %d %v %v", n, present, err)
	}
	vdb := makeDB(t, "LANDLINE_VOICEMAIL_DB", vmSchema)
	base := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)
	addCall(t, db, call{addr: "+16505550101", at: base})
	addVoicemail(t, vdb, "+16505550101", base.Add(time.Minute), "please call me back today", false)
	addCall(t, db, call{addr: "+16505550102", originated: 1, at: base.Add(2 * time.Minute)})
	addVoicemail(t, vdb, "+16505550103", base.Add(3*time.Minute), "deleted", true)
	evs, err := Recent(time.Time{}, "", 10)
	if err != nil || len(evs) != 3 {
		t.Fatalf("Recent: %v %+v", err, evs)
	}
	if evs[0].Kind != "call_out" || evs[1].Kind != "voicemail" || evs[1].Text != "please call me back today" || evs[1].ID == "" || evs[2].Kind != "missed_call" {
		t.Fatalf("order or kinds: %+v", evs)
	}
	if out, _ := Recent(time.Time{}, "out", 10); len(out) != 1 {
		t.Fatalf("a voicemail is not an outgoing call: %+v", out)
	}
	if in, _ := Recent(base.Add(30*time.Second), "missed", 10); len(in) != 1 || in[0].Kind != "voicemail" {
		t.Fatalf("since filter: %+v", in)
	}
	if one, _ := Recent(time.Time{}, "", 1); len(one) != 1 || one[0].Kind != "call_out" {
		t.Fatalf("limit: %+v", one)
	}
	if n, present, err := CheckVoicemail(); err != nil || !present || n != 1 {
		t.Fatalf("CheckVoicemail: %d %v %v", n, present, err)
	}
}

func TestAsyncVoicemailTranscriptPublishedAndHealthPreservesVMErr(t *testing.T) {
	setup(t)
	vdb := makeDB(t, "LANDLINE_VOICEMAIL_DB", vmSchema)
	s, cap := source(t)
	if err := s.syncVoicemail(); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	addVoicemail(t, vdb, "+16505550109", base, "", false) // initially NULL/empty transcript
	if err := s.syncVoicemail(); err != nil {
		t.Fatal(err)
	}
	if len(cap.evs) != 1 || cap.evs[0].Meta["transcript"] != "" {
		t.Fatalf("expected initial voicemail without transcript: %+v", cap.evs)
	}
	// Simulate Apple writing the transcript asynchronously on a later tick.
	if _, err := vdb.Exec(`UPDATE ZSTOREDMESSAGE SET ZTRANSCRIPT=? WHERE Z_PK=1`, []byte("Hey call me back about the lease")); err != nil {
		t.Fatal(err)
	}
	if err := s.syncVoicemail(); err != nil {
		t.Fatal(err)
	}
	if len(cap.evs) != 2 || cap.evs[1].Meta["transcript"] != "1" || cap.evs[1].Meta["transcript_update"] != "1" || cap.evs[1].Text != "Hey call me back about the lease" {
		t.Fatalf("async transcript not published: %+v", cap.evs)
	}
	// Subsequent tick must not republish the same transcript.
	if err := s.syncVoicemail(); err != nil {
		t.Fatal(err)
	}
	if len(cap.evs) != 2 {
		t.Fatalf("transcript republished: %d events", len(cap.evs))
	}
	if got := s.healthDetail("schema error"); !strings.Contains(got, "voicemail is not read: schema error") {
		t.Errorf("healthDetail lost vm error: %q", got)
	}
}
