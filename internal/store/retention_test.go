package store

// Retention tests. They run the real store on real SQLite files. Old rows are made by writing a row through
// the store and then moving its timestamps back with SQL, which is what time does.

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func mustExec(t testing.TB, s *Store, q string, args ...any) {
	t.Helper()
	if _, err := s.DB.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func count(t testing.TB, s *Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func daysAgo(n int) string { return Stamp(time.Now().Add(-time.Duration(n) * 24 * time.Hour)) }

// event saves one event that is age days old and returns its seq.
func event(t testing.TB, s *Store, name string, age int) int64 {
	t.Helper()
	e := &Event{ID: name, Idem: name, Source: "email", Kind: "message", Bucket: "people", Conversation: "c-" + name, Actor: "maya@example.com", Text: "text of " + name}
	if isNew, err := s.InsertEvent(e); err != nil || !isNew {
		t.Fatalf("insert %s: new=%v err=%v", name, isNew, err)
	}
	mustExec(t, s, "UPDATE events SET created_at=?, at=? WHERE seq=?", daysAgo(age), daysAgo(age), e.Seq)
	return e.Seq
}

// batch puts events in a new batch with a state. Every timestamp of the batch is age days old.
func batch(t testing.TB, s *Store, id, state string, age int, seqs ...int64) {
	t.Helper()
	for _, seq := range seqs {
		if got := s.AddToBatch("agent-1", "key-"+id, "wake", id, seq); got != id {
			t.Fatalf("batch %s: the event went to %s", id, got)
		}
	}
	at := daysAgo(age)
	set := map[string]any{"state": state, "opened_at": at, "last_event_at": at}
	switch state {
	case "acked", "skipped":
		set["acked_at"], set["delivered_at"] = at, at
	case "delivered", "waiting", "stalled":
		set["delivered_at"] = at
	}
	s.UpdateBatch(id, set)
}

func states(t testing.TB, s *Store, q string) string {
	t.Helper()
	got, err := s.strings(q)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	return strings.Join(got, " ")
}

func TestNewDatabaseUsesIncrementalVacuum(t *testing.T) {
	s := open(t)
	if mode := s.pragmaInt("auto_vacuum"); mode != 2 {
		t.Fatalf("auto_vacuum is %d on a new database, want 2 (incremental)", mode)
	}
	if got := s.Get("retention_days"); got != "" {
		t.Fatalf("a new database has retention_days %q", got)
	}
	if s.RetentionDays() != 90 {
		t.Errorf("default retention is %d days, want 90", s.RetentionDays())
	}
	for in, want := range map[string]int{"0": 0, "30": 30, " 7 ": 7, "soon": 90, "-3": 90} {
		s.Set("retention_days", in)
		if got := s.RetentionDays(); got != want {
			t.Errorf("retention_days %q reads as %d, want %d", in, got, want)
		}
	}
	if s.SetRetentionDays(-1) == nil {
		t.Error("a negative retention was accepted")
	}
	if err := s.SetRetentionDays(0); err != nil || s.Get("retention_days") != "0" || s.RetentionDays() != 0 {
		t.Errorf("keep forever: err=%v, saved %q", err, s.Get("retention_days"))
	}
	if s.Size() < 4096 {
		t.Errorf("Size is %d bytes for a database with a schema", s.Size())
	}
}

// oldDatabase writes a database as an earlier Landline did: the same tables, auto_vacuum off.
func oldDatabase(t *testing.T) (dump string) {
	t.Helper()
	t.Setenv("LANDLINE_HOME", t.TempDir())
	db, err := sql.Open("sqlite", "file:"+filepath.Join(Home(), "landline.db")+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	s := &Store{DB: db}
	if mode := s.pragmaInt("auto_vacuum"); mode != 0 {
		t.Fatalf("the test is wrong: the old database has auto_vacuum %d", mode)
	}
	for i := 0; i < 300; i++ {
		e := &Event{ID: fmt.Sprint("e", i), Idem: fmt.Sprint("e", i), Source: "imessage", Kind: "message", Bucket: "people", Conversation: "c", Actor: "+15550100", Text: strings.Repeat("word ", i%40)}
		s.InsertEvent(e)
		s.AddToBatch("agent-1", fmt.Sprint("k", i%7), "wake", fmt.Sprint("bat-", i), e.Seq)
		s.AckEvent("agent-1", e.Seq, "no_action", "")
	}
	s.SaveAgent(Agent{ID: "agent-1", Kind: "codex", Name: "Maya's agent", Scopes: "events:read", Config: map[string]string{"k": "v"}}, Hash("tok"))
	// The tables of the old design (routes, email actions). This Landline does not use them and leaves them alone.
	db.Exec("CREATE TABLE routes(agent_id TEXT, bucket TEXT, action TEXT, PRIMARY KEY(agent_id,bucket))")
	db.Exec("CREATE TABLE email_actions(agent_id TEXT, bucket TEXT, action TEXT, PRIMARY KEY(agent_id,bucket))")
	db.Exec("INSERT INTO routes VALUES('agent-1','people','wake')")
	db.Exec("INSERT INTO email_actions VALUES('agent-1','promotions','archive')")
	s.Set("cursor.imessage", "4711")
	s.PutToken("refresh-value", OAuthToken{Kind: "refresh", AgentID: "agent-1", Scopes: "events:read", Family: "f1"}, time.Hour)
	db.Exec("ALTER TABLE sends ADD COLUMN body_hash TEXT DEFAULT ''")
	s.NewSend(Send{ID: "snd-1", AgentID: "agent-1", Idem: "i1", Channel: "imessage", Recipient: "+15550100"}, "h1")
	dump = dumpAll(t, s)
	db.Close()
	return dump
}

// dumpAll is every row of every data table as text, so two databases can be compared exactly.
func dumpAll(t *testing.T, s *Store) string {
	t.Helper()
	var sb strings.Builder
	for _, q := range []string{
		"SELECT seq||'|'||id||'|'||idem||'|'||source||'|'||bucket||'|'||conversation||'|'||text||'|'||created_at FROM events ORDER BY seq",
		"SELECT id||'|'||agent_id||'|'||key||'|'||state||'|'||opened_at FROM batches ORDER BY id",
		"SELECT batch_id||'|'||seq FROM batch_events ORDER BY batch_id,seq",
		"SELECT agent_id||'|'||seq||'|'||outcome FROM event_acks ORDER BY seq",
		"SELECT k||'|'||v FROM kv ORDER BY k",
		"SELECT id||'|'||kind||'|'||name||'|'||token_hash||'|'||scopes||'|'||config FROM agents ORDER BY id",
		"SELECT agent_id||'|'||bucket||'|'||action FROM routes ORDER BY bucket",
		"SELECT agent_id||'|'||bucket||'|'||action FROM email_actions ORDER BY bucket",
		"SELECT hash||'|'||kind||'|'||agent_id||'|'||expires_at FROM oauth_tokens ORDER BY hash",
		"SELECT id||'|'||idem||'|'||state||'|'||created_at FROM sends ORDER BY id",
	} {
		rows, err := s.strings(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		fmt.Fprintf(&sb, "%d rows\n%s\n", len(rows), strings.Join(rows, "\n"))
	}
	return sb.String()
}

func TestAutoVacuumMigrationKeepsAllData(t *testing.T) {
	before := oldDatabase(t)
	s, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer s.DB.Close()
	if mode := s.pragmaInt("auto_vacuum"); mode != 2 {
		t.Fatalf("auto_vacuum is %d after the migration, want 2", mode)
	}
	if after := dumpAll(t, s); after != before {
		t.Fatalf("the migration changed the data.\nbefore:\n%.600s\nafter:\n%.600s", before, after)
	}
	if !strings.Contains(before, "300 rows") {
		t.Fatal("the test is wrong: the old database had no events")
	}
	var check string
	if s.DB.QueryRow("PRAGMA integrity_check").Scan(&check); check != "ok" {
		t.Fatalf("integrity_check after the migration: %s", check)
	}
	// The next event gets the next seq, not a reused one.
	e := &Event{ID: "after", Idem: "after", Source: "imessage", Kind: "message"}
	if _, err := s.InsertEvent(e); err != nil || e.Seq != 301 {
		t.Fatalf("seq after the migration is %d (err %v), want 301", e.Seq, err)
	}
	// A second open finds the mode set and does not rewrite the file.
	s.DB.Close()
	st1, _ := os.Stat(filepath.Join(Home(), "landline.db"))
	s2, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer s2.DB.Close()
	st2, _ := os.Stat(filepath.Join(Home(), "landline.db"))
	if s2.pragmaInt("auto_vacuum") != 2 || st1.Size() != st2.Size() {
		t.Errorf("second open: mode %d, size %d → %d", s2.pragmaInt("auto_vacuum"), st1.Size(), st2.Size())
	}
}

func TestLargeDatabaseIsNotRewrittenAtOpen(t *testing.T) {
	before := oldDatabase(t)
	old := vacuumMaxBytes
	vacuumMaxBytes = 1024 // every file is "too large"
	defer func() { vacuumMaxBytes = old }()
	s, err := Open()
	if err != nil {
		t.Fatalf("a large database must still open: %v", err)
	}
	defer s.DB.Close()
	if mode := s.pragmaInt("auto_vacuum"); mode == 2 {
		t.Fatal("the large file was rewritten")
	}
	if dumpAll(t, s) != before {
		t.Fatal("the data changed")
	}
	found := false
	for _, l := range s.Logs(0, 50, "warn") {
		found = found || (l.Area == "store" && strings.Contains(l.Msg, "too large to turn on incremental vacuum"))
	}
	if !found {
		t.Error("no log line says that incremental vacuum is off")
	}
	// Prune still works on such a file; it just frees no pages.
	seq := event(t, s, "old-one", 200)
	if r, err := s.Prune(90); err != nil || r.Events != 1 || s.EventSeq("old-one") != 0 || seq == 0 {
		t.Fatalf("prune on a file without incremental vacuum: %+v %v", r, err)
	}
}

func TestPruneDeletesOnlyWhatTheRulesAllow(t *testing.T) {
	s := open(t)
	const old, recent = 120, 5

	// Settings and identities that a prune must never touch.
	s.SaveAgent(Agent{ID: "agent-1", Kind: "codex", Name: "Agent", Scopes: "events:read", Config: map[string]string{}}, Hash("tok"))
	s.Set("cursor.imessage", "4711")
	s.Set("gate.config", `{"enabled":true}`)
	s.SaveClient(OAuthClient{ID: "client-1", Name: "Client", RedirectURIs: []string{"http://127.0.0.1/cb"}})
	s.PutToken("refresh-value", OAuthToken{Kind: "refresh", AgentID: "agent-1", Scopes: "events:read", Family: "f1"}, 30*24*time.Hour)
	s.PutToken("access-value", OAuthToken{Kind: "access", AgentID: "agent-1", Scopes: "events:read", Family: "f1"}, time.Hour)
	mustExec(t, s, "UPDATE agents SET created_at=?", daysAgo(400))
	mustExec(t, s, "UPDATE oauth_clients SET created_at=?", daysAgo(400))
	s.ClaimArchive("agent-1", 1, "me@example.com", "m-old")
	mustExec(t, s, "UPDATE archive_log SET at=?", daysAgo(400))

	// Events with no batch.
	event(t, s, "old-free", old)
	event(t, s, "new-free", recent)

	// One old event in a batch of every state, and one recent event in a recent batch of every state.
	all := []string{"open", "ready", "delivering", "delivered", "waiting", "stalled", "acked", "skipped", "failed"}
	for _, st := range all {
		seq := event(t, s, "old-in-"+st, old)
		batch(t, s, "bat-old-"+st, st, old, seq)
		s.AckEvent("agent-1", seq, "no_action", "")
		mustExec(t, s, "UPDATE event_acks SET at=? WHERE seq=?", daysAgo(old), seq)
		seq = event(t, s, "new-in-"+st, recent)
		batch(t, s, "bat-new-"+st, st, recent, seq)
		s.AckEvent("agent-1", seq, "no_action", "")
	}
	// An old event that is in an old finished batch AND in a batch that still waits: the waiting batch keeps it.
	shared := event(t, s, "old-shared", old)
	batch(t, s, "bat-shared-acked", "acked", old, shared)
	batch(t, s, "bat-shared-waiting", "waiting", old, shared)
	// An old batch that was acknowledged only yesterday is not old.
	late := event(t, s, "old-acked-late", old)
	batch(t, s, "bat-acked-late", "acked", old, late)
	s.UpdateBatch("bat-acked-late", map[string]any{"acked_at": daysAgo(1)})

	// Sends in every state, old and recent.
	sendStates := []string{"pending", "uncertain", "accepted", "failed", "refused", "revoked"}
	for _, st := range sendStates {
		for _, age := range []int{old, recent} {
			id := fmt.Sprintf("snd-%s-%d", st, age)
			if _, how := s.NewSend(Send{ID: id, AgentID: "agent-1", Idem: id, Channel: "imessage", Recipient: "+15550100"}, "h"); how != SendNew {
				t.Fatalf("send %s: %s", id, how)
			}
			mustExec(t, s, "UPDATE sends SET state=?, created_at=?, updated_at=? WHERE id=?", st, daysAgo(age), daysAgo(age), id)
		}
	}
	kvBefore := states(t, s, "SELECT k||'='||v FROM kv")

	// 0 = keep forever: nothing goes.
	if r, err := s.Prune(0); err != nil || r != (PruneResult{}) {
		t.Fatalf("Prune(0) = %+v, %v", r, err)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM events"); n != 2+2*len(all)+2 {
		t.Fatalf("Prune(0) removed events: %d left", n)
	}

	r, err := s.Prune(90)
	if err != nil {
		t.Fatal(err)
	}

	// Events: old ones go unless a batch that is not finished holds them.
	wantEvents := []string{"new-free", "old-shared"}
	for _, st := range all {
		wantEvents = append(wantEvents, "new-in-"+st)
	}
	for _, st := range []string{"open", "ready", "delivering", "delivered", "waiting", "stalled"} {
		wantEvents = append(wantEvents, "old-in-"+st)
	}
	sort.Strings(wantEvents)
	if got := states(t, s, "SELECT id FROM events"); got != strings.Join(wantEvents, " ") {
		t.Errorf("events left:\n got %s\nwant %s", got, strings.Join(wantEvents, " "))
	}
	// Gone: old-free, old-in-acked, old-in-skipped, old-in-failed, old-acked-late (its batch is finished).
	if r.Events != 5 {
		t.Errorf("%d events removed, want 5", r.Events)
	}

	// Batches: only old AND finished ones go.
	wantBatches := []string{"bat-acked-late", "bat-shared-waiting"}
	for _, st := range all {
		wantBatches = append(wantBatches, "bat-new-"+st)
	}
	for _, st := range []string{"open", "ready", "delivering", "delivered", "waiting", "stalled"} {
		wantBatches = append(wantBatches, "bat-old-"+st)
	}
	sort.Strings(wantBatches)
	if got := states(t, s, "SELECT id FROM batches"); got != strings.Join(wantBatches, " ") {
		t.Errorf("batches left:\n got %s\nwant %s", got, strings.Join(wantBatches, " "))
	}
	if r.Batches != 4 || r.BatchEvents != 4 { // old acked, skipped, failed and bat-shared-acked
		t.Errorf("%d batches and %d batch_events removed, want 4 and 4", r.Batches, r.BatchEvents)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM batch_events WHERE batch_id NOT IN (SELECT id FROM batches)"); n != 0 {
		t.Errorf("%d batch_events rows have no batch", n)
	}
	// The unfinished old batches still have their event.
	for _, st := range []string{"open", "ready", "delivering", "delivered", "waiting", "stalled"} {
		if ev := s.BatchEvents("bat-old-" + st); len(ev) != 1 || ev[0].ID != "old-in-"+st || ev[0].Text == "" {
			t.Errorf("the %s batch lost its event: %+v", st, ev)
		}
	}
	if ev := s.BatchEvents("bat-shared-waiting"); len(ev) != 1 {
		t.Errorf("the waiting batch lost the shared event")
	}

	// Per-event acknowledgements: gone with the old finished batches, kept everywhere else.
	if n := count(t, s, "SELECT COUNT(*) FROM event_acks WHERE seq IN (SELECT seq FROM events WHERE id LIKE 'old-in-%')"); n != 6 {
		t.Errorf("%d acknowledgements of old unfinished batches left, want 6", n)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM event_acks"); n != 6+len(all) || r.EventAcks != 3 {
		t.Errorf("%d acknowledgements left (want %d), %d removed (want 3)", n, 6+len(all), r.EventAcks)
	}

	// Sends: pending and uncertain always stay.
	wantSends := []string{}
	for _, st := range sendStates {
		wantSends = append(wantSends, fmt.Sprintf("snd-%s-%d", st, recent))
	}
	wantSends = append(wantSends, fmt.Sprintf("snd-pending-%d", old), fmt.Sprintf("snd-uncertain-%d", old))
	sort.Strings(wantSends)
	if got := states(t, s, "SELECT id FROM sends"); got != strings.Join(wantSends, " ") || r.Sends != 4 {
		t.Errorf("sends left (%d removed):\n got %s\nwant %s", r.Sends, got, strings.Join(wantSends, " "))
	}

	// Never touched.
	if got := states(t, s, "SELECT k||'='||v FROM kv"); got != kvBefore {
		t.Errorf("kv changed:\n got %s\nwant %s", got, kvBefore)
	}
	if a := s.Agent("agent-1"); a == nil || a.Scopes != "events:read" || s.AgentByToken("tok") == nil {
		t.Error("the agent or its token is gone")
	}
	if s.Client("client-1") == nil || s.AgentByToken("access-value") == nil || s.TakeToken("refresh-value", "refresh") == nil {
		t.Error("an OAuth row that is still valid is gone")
	}
	if len(s.ArchiveLog(10)) != 1 {
		t.Error("the archive log changed")
	}

	// A second prune finds nothing.
	if r2, err := s.Prune(90); err != nil || r2.Events+r2.Batches+r2.BatchEvents+r2.EventAcks+r2.Sends != 0 {
		t.Errorf("second prune: %+v %v", r2, err)
	}
}

func TestPruneWorksInChunksLargerThanOneStatement(t *testing.T) {
	s := open(t)
	const n = 2*pruneChunk + 137
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		tx.Exec("INSERT INTO sends(id,agent_id,idem,channel,recipient,preview,state,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)",
			fmt.Sprint("s", i), "a", fmt.Sprint("i", i), "imessage", "+15550100", "", "accepted", daysAgo(100), daysAgo(100))
		tx.Exec("INSERT INTO batches(id,agent_id,key,mode,state,opened_at,last_event_at,acked_at) VALUES(?,?,?,?,?,?,?,?)",
			fmt.Sprint("b", i), "a", "k", "wake", "acked", daysAgo(100), daysAgo(100), daysAgo(100))
		tx.Exec("INSERT INTO batch_events(batch_id,seq) VALUES(?,?)", fmt.Sprint("b", i), i+1)
		tx.Exec("INSERT INTO event_acks(agent_id,seq,outcome,note,at) VALUES(?,?,?,?,?)", "a", i+1, "no_action", "", daysAgo(100))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	r, err := s.Prune(90)
	if err != nil {
		t.Fatal(err)
	}
	if r.Sends != n || r.Batches != n || r.BatchEvents != n || r.EventAcks != n {
		t.Fatalf("removed %+v, want %d of each", r, n)
	}
}

func TestPruneRunsWithEightWritersAndLosesNoWrite(t *testing.T) {
	s := open(t)
	// 6,000 old events to remove while the writers work.
	tx, _ := s.DB.Begin()
	for i := 0; i < 6000; i++ {
		tx.Exec("INSERT INTO events(id,idem,source,kind,bucket,conversation,actor,text,meta,at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			fmt.Sprint("old", i), fmt.Sprint("old", i), "email", "message", "promotions", "c", "news@example.com", "old text", "{}", daysAgo(200), daysAgo(200))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	const writers, each = 8, 150
	var wg sync.WaitGroup
	var pruned atomic.Int64
	var prunes atomic.Int64
	done := make(chan struct{})
	wg.Add(1)
	go func() { // prune again and again until the writers are done
		defer wg.Done()
		for {
			r, err := s.Prune(90)
			if err != nil {
				t.Errorf("prune: %v", err)
				return
			}
			pruned.Add(r.Events)
			prunes.Add(1)
			select {
			case <-done:
				return
			default:
			}
		}
	}()
	var writersWG sync.WaitGroup
	for w := 0; w < writers; w++ {
		writersWG.Add(1)
		go func(w int) {
			defer writersWG.Done()
			for i := 0; i < each; i++ {
				name := fmt.Sprintf("w%d-%d", w, i)
				e := &Event{ID: name, Idem: name, Source: "imessage", Kind: "message", Bucket: "people", Conversation: fmt.Sprint("conv", w), Actor: "+15550100", Text: "new"}
				if isNew, err := s.InsertEvent(e); err != nil || !isNew {
					t.Errorf("insert %s: %v %v", name, isNew, err)
					return
				}
				bid := s.AddToBatch(fmt.Sprint("agent", w), "k", "wake", "bat-"+name, e.Seq)
				if i%3 == 0 {
					s.UpdateBatch(bid, map[string]any{"state": "acked", "acked_at": Now()})
				}
				s.AckEvent(fmt.Sprint("agent", w), e.Seq, "no_action", "")
				s.NewSend(Send{ID: "snd-" + name, AgentID: fmt.Sprint("agent", w), Idem: name, Channel: "imessage", Recipient: "+15550100"}, "h")
				s.Set("cursor."+name, name)
			}
		}(w)
	}
	writersWG.Wait()
	close(done)
	wg.Wait()
	if s.WriteErrors.Load() != 0 {
		t.Fatalf("%d writes failed", s.WriteErrors.Load())
	}
	if pruned.Load() != 6000 || count(t, s, "SELECT COUNT(*) FROM events WHERE id LIKE 'old%'") != 0 {
		t.Errorf("%d old events pruned in %d runs, want 6000", pruned.Load(), prunes.Load())
	}
	want := writers * each
	for what, q := range map[string]string{
		"events":      "SELECT COUNT(*) FROM events WHERE id LIKE 'w%'",
		"batch links": "SELECT COUNT(*) FROM batch_events",
		"acks":        "SELECT COUNT(*) FROM event_acks",
		"sends":       "SELECT COUNT(*) FROM sends",
		"cursors":     "SELECT COUNT(*) FROM kv WHERE k LIKE 'cursor.w%'",
	} {
		if n := count(t, s, q); n != want {
			t.Errorf("%s: %d rows, want %d: a write was lost", what, n, want)
		}
	}
	if n := count(t, s, "SELECT COUNT(*) FROM batch_events WHERE seq NOT IN (SELECT seq FROM events)"); n != 0 {
		t.Errorf("%d batch links point at a removed event", n)
	}
}

func TestPruneFreesPages(t *testing.T) {
	s := open(t)
	body := strings.Repeat("a line of an old message. ", 20)
	tx, _ := s.DB.Begin()
	for i := 0; i < 20000; i++ {
		tx.Exec("INSERT INTO events(id,idem,source,kind,bucket,conversation,actor,subject,text,meta,at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
			fmt.Sprint("old", i), fmt.Sprint("old", i), "email", "message", "promotions", fmt.Sprint("c", i%50), "news@example.com", "weekly news", body, "{}", daysAgo(200), daysAgo(200))
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	keep := event(t, s, "recent", 1)
	bytes := func() int64 { return s.pragmaInt("page_count") * s.pragmaInt("page_size") }
	before, sizeBefore := bytes(), s.Size()
	r, err := s.Prune(90)
	if err != nil {
		t.Fatal(err)
	}
	after := bytes()
	if r.Events != 20000 || r.FreedPages != vacuumPages {
		t.Fatalf("prune: %+v, want 20000 events and %d freed pages", r, vacuumPages)
	}
	if maxAfter := before - vacuumPages*s.pragmaInt("page_size"); after > maxAfter {
		t.Errorf("page_count × page_size went from %d to %d, want at most %d", before, after, maxAfter)
	}
	if after >= before {
		t.Fatalf("no page was freed: %d → %d bytes", before, after)
	}
	// Each later run frees more, until the file is small. No run rewrites the whole file.
	for i := 0; i < 200 && s.pragmaInt("freelist_count") > 0; i++ {
		if _, err := s.Prune(90); err != nil {
			t.Fatal(err)
		}
	}
	if final := bytes(); final > before/10 {
		t.Errorf("after all runs the database is %d bytes, was %d", final, before)
	}
	s.DB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	if s.Size() >= sizeBefore {
		t.Errorf("the file did not get smaller on disk: %d → %d bytes", sizeBefore, s.Size())
	}
	if s.EventSeq("recent") != keep {
		t.Error("the recent event is gone")
	}
	var check string
	if s.DB.QueryRow("PRAGMA integrity_check").Scan(&check); check != "ok" {
		t.Fatalf("integrity_check: %s", check)
	}
}

func TestPruneLoopRunsAtStartAndLogsCounts(t *testing.T) {
	s := open(t)
	event(t, s, "old", 100)
	event(t, s, "new", 1)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { s.PruneLoop(stop, 30*time.Millisecond); close(done) }()
	var lines []LogRow
	for i := 0; i < 500 && len(lines) < 2; i++ {
		time.Sleep(10 * time.Millisecond)
		lines = lines[:0]
		for _, l := range s.Logs(0, 100, "info") {
			if l.Area == "store" && l.Msg == "pruned" {
				lines = append(lines, l)
			}
		}
	}
	close(stop)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not stop")
	}
	if len(lines) < 2 {
		t.Fatalf("want a run at the start and a second run after the interval, got %d log lines", len(lines))
	}
	if !strings.Contains(lines[0].Data, `"events":1`) || !strings.Contains(lines[0].Data, `"retention_days":90`) || !strings.Contains(lines[0].Data, `"bytes":`) {
		t.Errorf("first log line: %s", lines[0].Data)
	}
	if strings.Contains(lines[0].Data, "text of") {
		t.Error("the log holds message text")
	}
	if s.EventSeq("old") != 0 || s.EventSeq("new") == 0 {
		t.Error("the loop removed the wrong event")
	}
	// Keep forever: the loop runs, removes nothing, and says so.
	s.SetRetentionDays(0)
	event(t, s, "older", 500)
	stop2 := make(chan struct{})
	close(stop2)
	s.PruneLoop(stop2, time.Hour)
	if s.EventSeq("older") == 0 {
		t.Error("retention 0 removed an event")
	}
}

func TestArchiveLogClaims(t *testing.T) {
	s := open(t)
	// 32 callers claim the same message: one wins.
	var won atomic.Int64
	together(32, func(i int) {
		if s.ClaimArchive(fmt.Sprint("agent", i%4), int64(i), "me@example.com", "m1") {
			won.Add(1)
		}
	})
	if won.Load() != 1 {
		t.Fatalf("%d callers claimed one message, want 1", won.Load())
	}
	s.SetArchiveResult("me@example.com", "m1", "archived")
	if s.ClaimArchive("agent0", 9, "me@example.com", "m1") {
		t.Error("an archived message was claimed again")
	}
	if !s.ClaimArchive("agent0", 9, "other@example.com", "m1") {
		t.Error("the same message id in another mailbox is another message")
	}
	s.ReleaseArchive("other@example.com", "m1")
	s.ReleaseArchive("me@example.com", "m1") // not pending: stays
	log := s.ArchiveLog(10)
	if len(log) != 1 || log[0].Result != "archived" || log[0].Account != "me@example.com" || log[0].MessageID != "m1" || log[0].At == "" {
		t.Errorf("archive log: %+v", log)
	}
	if !s.ClaimArchive("agent0", 9, "other@example.com", "m1") {
		t.Error("a released claim must be free again")
	}
}

func TestConversationContextAndSentCheck(t *testing.T) {
	s := open(t)
	var seqs []int64
	for i, x := range []struct{ conv, kind, bucket, text string }{
		{"maya", "message", "people", "one"}, {"maya", "sent", "echo", "two"}, {"other", "message", "people", "elsewhere"},
		{"maya", "message", "people", "three"}, {"maya", "message", "people", "four"},
	} {
		e := &Event{ID: fmt.Sprint("e", i), Idem: fmt.Sprint("e", i), Source: "imessage", Kind: x.kind, Bucket: x.bucket, Conversation: x.conv, Actor: "+15550100", Text: x.text}
		s.InsertEvent(e)
		seqs = append(seqs, e.Seq)
	}
	texts := func(ev []Event) string {
		var out []string
		for _, e := range ev {
			out = append(out, e.Text)
		}
		return strings.Join(out, ",")
	}
	if got := texts(s.ConversationEventsBefore("imessage", "maya", seqs[4], 10)); got != "one,two,three" {
		t.Errorf("context before the last event: %q", got)
	}
	if got := texts(s.ConversationEventsBefore("imessage", "maya", seqs[4], 2)); got != "two,three" {
		t.Errorf("the last two: %q", got)
	}
	if got := texts(s.ConversationEventsBefore("imessage", "maya", seqs[0], 10)); got != "" {
		t.Errorf("before the first event: %q", got)
	}
	if !s.ConversationHasSent("imessage", "maya") || s.ConversationHasSent("imessage", "other") || s.ConversationHasSent("email", "maya") {
		t.Error("ConversationHasSent is wrong")
	}
}

func TestRecoverPendingArchives(t *testing.T) {
	s := open(t)
	if !s.ClaimArchive("a", 1, "me@example.com", "stale-1") {
		t.Fatal("claim stale-1 failed")
	}
	if !s.ClaimArchive("a", 2, "me@example.com", "fresh-1") {
		t.Fatal("claim fresh-1 failed")
	}
	if !s.ClaimArchive("a", 3, "me@example.com", "done-1") {
		t.Fatal("claim done-1 failed")
	}
	s.SetArchiveResult("me@example.com", "done-1", "archived")
	oldAt := Stamp(time.Now().Add(-30 * time.Minute))
	mustExec(t, s, "UPDATE archive_log SET at=? WHERE message_id IN ('stale-1','done-1')", oldAt)

	n := s.RecoverPendingArchives(10 * time.Minute)
	if n != 1 {
		t.Fatalf("RecoverPendingArchives removed %d rows, want 1", n)
	}
	if !s.ClaimArchive("a", 1, "me@example.com", "stale-1") {
		t.Error("stale-1 should be re-claimable after recovery")
	}
	if s.ClaimArchive("a", 2, "me@example.com", "fresh-1") {
		t.Error("fresh-1 pending claim should NOT have been removed")
	}
	if s.ClaimArchive("a", 3, "me@example.com", "done-1") {
		t.Error("done-1 archived row should NOT have been removed")
	}
}

func TestConversationHasSentForAccount(t *testing.T) {
	s := open(t)
	s.InsertEvent(&Event{
		ID: "e1", Idem: "e1", Source: "email", Kind: "sent", Bucket: "echo",
		Conversation: "Project Update", Actor: "me@work.com",
		Meta: map[string]string{"account": "me@work.com"},
	})
	if !s.ConversationHasSentForAccount("email", "me@work.com", "Project Update") {
		t.Error("same account should report sent")
	}
	if s.ConversationHasSentForAccount("email", "me@personal.com", "Project Update") {
		t.Error("different account should NOT report sent")
	}
	if !s.ConversationHasSentForAccount("email", "", "Project Update") {
		t.Error("empty account should fall back to ConversationHasSent")
	}
}
