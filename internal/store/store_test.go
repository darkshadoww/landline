package store

// These tests run the real store on a real SQLite file. They exist to prove, under the race detector,
// that the operations that must happen once do happen once when many callers arrive together.

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func open(t *testing.T) *Store {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	s, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Close() })
	return s
}

func together(n int, f func(i int)) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); <-start; f(i) }(i)
	}
	close(start)
	wg.Wait()
}

func TestNewSendIsAtomic(t *testing.T) {
	s := open(t)
	var fresh, dup, conflict atomic.Int64
	together(64, func(i int) {
		_, outcome := s.NewSend(Send{ID: Hash(string(rune(i)))[:12], AgentID: "a", Idem: "k1", Channel: "imessage", Recipient: "+15555550100", Preview: "hi"}, "hash-1")
		switch outcome {
		case SendNew:
			fresh.Add(1)
		case SendDuplicate:
			dup.Add(1)
		default:
			conflict.Add(1)
		}
	})
	if fresh.Load() != 1 || dup.Load() != 63 || conflict.Load() != 0 {
		t.Fatalf("64 callers with one key: new=%d duplicate=%d conflict=%d, want 1/63/0", fresh.Load(), dup.Load(), conflict.Load())
	}
	if _, outcome := s.NewSend(Send{ID: "other", AgentID: "a", Idem: "k1", Channel: "imessage", Recipient: "+15555550199", Preview: "different"}, "hash-2"); outcome != SendConflict {
		t.Fatalf("same key, different message: got %s, want conflict", outcome)
	}
	if _, outcome := s.NewSend(Send{ID: "b1", AgentID: "b", Idem: "k1", Channel: "imessage", Recipient: "+15555550100"}, "hash-1"); outcome != SendNew {
		t.Fatalf("the same key from another agent is a separate send, got %s", outcome)
	}
	if s.WriteErrors.Load() != 0 {
		t.Fatalf("write errors: %d", s.WriteErrors.Load())
	}
}

func TestRefusedAndFailedSendsMayRetryOnce(t *testing.T) {
	s := open(t)
	x, _ := s.NewSend(Send{ID: "s1", AgentID: "a", Idem: "k", Channel: "email", Recipient: "x@example.com"}, "h")
	s.SetSend(x.ID, "refused", "not approved", "")
	var fresh atomic.Int64
	together(32, func(int) {
		if _, o := s.NewSend(Send{ID: "s2", AgentID: "a", Idem: "k", Channel: "email", Recipient: "x@example.com"}, "h"); o == SendNew {
			fresh.Add(1)
		}
	})
	if fresh.Load() != 1 {
		t.Fatalf("32 retries of a refused send: %d got through, want 1", fresh.Load())
	}
	s.SetSend(x.ID, "accepted", "", "id")
	if _, o := s.NewSend(Send{ID: "s3", AgentID: "a", Idem: "k", Channel: "email", Recipient: "x@example.com"}, "h"); o != SendDuplicate {
		t.Fatalf("an accepted send must never go again, got %s", o)
	}
}

func TestCodesAndRefreshTokensWorkOnce(t *testing.T) {
	s := open(t)
	for _, kind := range []string{"code", "refresh"} {
		s.PutToken("secret-"+kind, OAuthToken{Kind: kind, AgentID: "a", ClientID: "c", Scopes: "events:read", Family: "fam"}, time.Minute)
		var won atomic.Int64
		together(64, func(int) {
			if tok := s.TakeToken("secret-"+kind, kind); tok != nil {
				won.Add(1)
			}
		})
		if won.Load() != 1 {
			t.Fatalf("%s: %d of 64 concurrent takers succeeded, want 1", kind, won.Load())
		}
	}
	if fam, reused := s.ReusedRefresh("secret-refresh"); !reused || fam != "fam" {
		t.Fatalf("a used refresh token must be recognizable: reused=%v family=%q", reused, fam)
	}
	s.PutToken("access", OAuthToken{Kind: "access", AgentID: "a", ClientID: "c", Scopes: "events:read", Family: "fam"}, time.Minute)
	s.RevokeFamily("fam")
	if s.TakeToken("access", "access") != nil {
		t.Fatal("revoking the family must delete its access tokens")
	}
	s.PutToken("old", OAuthToken{Kind: "code", AgentID: "a"}, -time.Second)
	if s.TakeToken("old", "code") != nil {
		t.Fatal("an expired code must not work")
	}
}

func TestOneOpenBatchPerConversation(t *testing.T) {
	s := open(t)
	together(64, func(i int) { s.AddToBatch("a", "imessage|chat1", "wake", "bat_"+Hash(string(rune(i)))[:8], int64(i+1)) })
	var batches, events int
	s.DB.QueryRow("SELECT COUNT(*) FROM batches").Scan(&batches)
	s.DB.QueryRow("SELECT COUNT(*) FROM batch_events").Scan(&events)
	if batches != 1 || events != 64 {
		t.Fatalf("64 concurrent events: %d batches with %d events, want 1 with 64", batches, events)
	}
}

func TestAckWinsOverDelivery(t *testing.T) {
	s := open(t)
	id := s.AddToBatch("a", "k", "wake", "bat_1", 1)
	s.UpdateBatch(id, map[string]any{"state": "delivering"})
	s.UpdateBatch(id, map[string]any{"state": "acked", "outcome": "no_action"}) // the agent acknowledged during the turn
	if s.SetBatchIf(id, "delivering", map[string]any{"state": "delivered"}) {
		t.Fatal("the delivery loop overwrote an acknowledgement")
	}
	if b := s.Batch(id); b.State != "acked" {
		t.Fatalf("state is %s, want acked", b.State)
	}
}

func TestTokenScopesAreEnforcedAndNeverWiden(t *testing.T) {
	s := open(t)
	s.SaveAgent(Agent{ID: "a", Kind: "cloud", Name: "A", Scopes: "events:read contacts:read", Config: map[string]string{}}, Hash("unused"))
	s.PutToken("tok", OAuthToken{Kind: "access", AgentID: "a", Scopes: "contacts:read messages:send"}, time.Minute)
	a := s.AgentByToken("tok")
	if a == nil || a.Scopes != "contacts:read" {
		t.Fatalf("token scopes ∩ agent scopes: got %q, want contacts:read", a.Scopes)
	}
	if Intersect("a b c", "c a") != "a c" {
		t.Fatal("Intersect")
	}
}

func TestNewerSchemaIsRefused(t *testing.T) {
	s := open(t)
	s.DB.Exec("PRAGMA user_version=999")
	s.DB.Close()
	if _, err := Open(); err == nil {
		t.Fatal("a database written by a newer version must be refused")
	}
}

func TestDuplicateEventKeepsFirst(t *testing.T) {
	s := open(t)
	var fresh atomic.Int64
	together(32, func(i int) {
		e := &Event{ID: "evt_" + Hash(string(rune(i)))[:8], Idem: "src:same", Source: "src", Kind: "k"}
		if isNew, err := s.InsertEvent(e); err == nil && isNew {
			fresh.Add(1)
		}
	})
	if fresh.Load() != 1 {
		t.Fatalf("32 concurrent inserts of one event: %d new, want 1", fresh.Load())
	}
}

func TestClipKeepsCharactersWhole(t *testing.T) {
	if got := Clip("héllo🙂", 2); got != "h" {
		t.Fatalf("got %q", got)
	}
	if got := Clip("ab🙂cd", 5); got != "ab" {
		t.Fatalf("got %q", got)
	}
}

// mixed saves n events that rotate over four sources.
func mixed(t *testing.T, s *Store, n int) {
	t.Helper()
	sources := []string{"imessage", "whatsapp", "calls", "email"}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("evt_%04d", i)
		if _, err := s.InsertEvent(&Event{ID: id, Idem: id, Source: sources[i%4], Kind: "message", Bucket: "people", Actor: "x@example.com", Text: "needle " + id, At: Now()}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFiltersRunInSQLSoPagesAreFull(t *testing.T) {
	s := open(t)
	mixed(t, s, 500)
	// One source of four is allowed: a filter applied after the read would leave about 12 of 50 rows. In
	// SQL the page is full.
	f := Filter{OnlySources: []string{"email"}}
	page, more := s.EventsPage(0, 50, f)
	if len(page) != 50 || !more {
		t.Fatalf("first page: %d rows, more=%v; want 50 and true", len(page), more)
	}
	seen, cursor, last := 0, int64(0), int64(0)
	for i := 0; i < 20; i++ {
		page, more = s.EventsPage(cursor, 50, f)
		for _, e := range page {
			if e.Source != "email" || e.Seq <= last {
				t.Fatalf("row %d: source %s after seq %d", e.Seq, e.Source, last)
			}
			last = e.Seq
		}
		seen += len(page)
		if len(page) > 0 {
			cursor = page[len(page)-1].Seq
		}
		if !more {
			break
		}
	}
	var want int
	s.DB.QueryRow("SELECT COUNT(*) FROM events WHERE source='email'").Scan(&want)
	if seen != want || want == 0 {
		t.Fatalf("paged over %d rows, the table holds %d allowed rows", seen, want)
	}
	if page, more := s.EventsPage(0, 50, Filter{OnlySources: []string{}}); len(page) != 0 || more {
		t.Fatalf("an empty allow-list must match nothing, got %d rows", len(page))
	}
	if page, _ := s.EventsPage(0, 500, Filter{NotSources: []string{"imessage", "calls"}, Sources: []string{"imessage", "whatsapp"}}); len(page) != 125 {
		t.Fatalf("NOT IN and the caller's own list together: %d rows, want 125 (whatsapp only)", len(page))
	}
	found, more := s.SearchPage("NEEDLE", 50, f)
	if len(found) != 50 || !more || found[0].Seq < found[49].Seq {
		t.Fatalf("search: %d rows, more=%v, newest first=%v", len(found), more, found[0].Seq > found[49].Seq)
	}
	for _, e := range found {
		if e.Source != "email" {
			t.Fatalf("search returned source %s", e.Source)
		}
	}
	future, past := Stamp(time.Now().Add(time.Hour)), Stamp(time.Now().Add(-time.Hour))
	if got, more := s.SearchPage("needle", 50, Filter{Since: future}); len(got) != 0 || more {
		t.Fatalf("since a future time: %d rows", len(got))
	}
	if got, _ := s.SearchPage("needle", 50, Filter{Before: past}); len(got) != 0 {
		t.Fatalf("before a past time: %d rows", len(got))
	}
	if got, more := s.SearchPage("needle", 500, Filter{Since: past, Before: future}); len(got) != 500 || more {
		t.Fatalf("inside the window: %d rows, more=%v; want 500 and false", len(got), more)
	}
}

func TestWaitingBatchTakesMoreEventsUpToTheLimit(t *testing.T) {
	s := open(t)
	id := s.AddToBatch("a", "imessage|chat1", "wake", "bat_1", 1)
	// The batch closed and must wait (the adapter's budget is used up): it is ready with a later next_try.
	s.UpdateBatch(id, map[string]any{"state": "ready", "next_try": Stamp(time.Now().Add(10 * time.Minute))})
	for seq := int64(2); seq <= 3; seq++ {
		if got := s.AddToBatchMax("a", "imessage|chat1", "wake", "bat_new", seq, 3); got != id {
			t.Fatalf("event %d opened batch %s; the waiting batch %s must take it", seq, got, id)
		}
	}
	if b := s.Batch(id); b.Count != 3 || b.State != "ready" {
		t.Fatalf("waiting batch: %d events in state %s", b.Count, b.State)
	}
	second := s.AddToBatchMax("a", "imessage|chat1", "wake", "bat_2", 4, 3)
	if second == id {
		t.Fatal("a full waiting batch took a fourth event")
	}
	if got := s.AddToBatchMax("a", "imessage|chat1", "wake", "bat_3", 5, 3); got != second {
		t.Fatalf("the open batch must be preferred, got %s", got)
	}
	// Another conversation, another agent and a batch that is due now never share a batch.
	if got := s.AddToBatchMax("a", "imessage|chat2", "wake", "bat_4", 6, 3); got == id || got == second {
		t.Fatal("another conversation joined the batch")
	}
	if got := s.AddToBatchMax("b", "imessage|chat1", "wake", "bat_5", 7, 0); got == id || got == second {
		t.Fatal("another agent joined the batch")
	}
	due := s.AddToBatch("c", "k", "wake", "bat_6", 8)
	s.UpdateBatch(due, map[string]any{"state": "ready", "next_try": Stamp(time.Now().Add(-time.Second))})
	if got := s.AddToBatchMax("c", "k", "wake", "bat_7", 9, 0); got == due {
		t.Fatal("a batch that is due for delivery now took a new event")
	}
	plain := s.AddToBatch("d", "k", "wake", "bat_8", 10)
	s.UpdateBatch(plain, map[string]any{"state": "ready"})
	if got := s.AddToBatchMax("d", "k", "wake", "bat_9", 11, 0); got == plain {
		t.Fatal("a ready batch with no wait took a new event")
	}
}

func TestEventAcksAreKeptPerAgentAndEvent(t *testing.T) {
	s := open(t)
	mixed(t, s, 3)
	id := s.AddToBatch("a", "k", "wake", "bat_1", 1)
	s.AddToBatch("a", "k", "wake", "bat_x", 2)
	other := s.AddToBatch("b", "k", "wake", "bat_2", 1)
	if err := s.AckEvent("a", 1, "notified", "told the user"); err != nil {
		t.Fatal(err)
	}
	if err := s.AckEvent("a", 1, "replied", "answered"); err != nil { // a repeat replaces the outcome
		t.Fatal(err)
	}
	acks := s.BatchAcks("a", id)
	if len(acks) != 1 || acks[1].Outcome != "replied" || acks[1].Note != "answered" || acks[1].At == "" {
		t.Fatalf("acks of agent a: %+v", acks)
	}
	if got := s.BatchAcks("b", other); len(got) != 0 {
		t.Fatalf("agent b sees the acknowledgement of agent a: %+v", got)
	}
	if got := s.BatchesWithEvent("a", 2); len(got) != 1 || got[0].ID != id {
		t.Fatalf("batches of a with event 2: %+v", got)
	}
	if got := s.BatchesWithEvent("b", 2); len(got) != 0 {
		t.Fatalf("event 2 is in no batch of b: %+v", got)
	}
	if s.EventSeq("evt_0002") != 3 || s.EventSeq("nope") != 0 {
		t.Fatal("EventSeq is wrong")
	}
}

func TestSetSendIfChangesOnlyTheExpectedState(t *testing.T) {
	s := open(t)
	x, _ := s.NewSend(Send{ID: "snd_1", AgentID: "a", Idem: "k", Channel: "whatsapp", Recipient: "+15555550100", Preview: "hi"}, "h")
	var won atomic.Int64
	together(32, func(i int) {
		if s.SetSendIf(x.ID, "pending", "refused", "revoked by the agent") {
			won.Add(1)
		}
	})
	if won.Load() != 1 {
		t.Fatalf("%d of 32 callers changed a pending send, want 1", won.Load())
	}
	if s.SetSendIf(x.ID, "pending", "accepted", "") || s.SendByID(x.ID).State != "refused" {
		t.Fatal("a send that is no longer pending was changed")
	}
}

func TestStoredRowsUseSnakeCaseJSON(t *testing.T) {
	for name, v := range map[string]any{"Batch": Batch{}, "Send": Send{}, "LogRow": LogRow{}, "EventAck": EventAck{Note: "n"}, "Event": Event{Idem: "k", ActorName: "n"}} {
		b, _ := json.Marshal(v)
		m := map[string]any{}
		json.Unmarshal(b, &m)
		for k := range m {
			if k != strings.ToLower(k) {
				t.Errorf("%s has the JSON key %q", name, k)
			}
		}
	}
	b, _ := json.Marshal(Send{AgentID: "a", ExternalID: "x", CreatedAt: "t"})
	for _, want := range []string{`"agent_id":"a"`, `"external_id":"x"`, `"created_at":"t"`, `"recipient"`, `"idempotency_key"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("Send JSON lacks %s: %s", want, b)
		}
	}
	b, _ = json.Marshal(Batch{AgentID: "a", LastError: "e", NextTry: "n"})
	for _, want := range []string{`"agent_id":"a"`, `"last_error":"e"`, `"next_try":"n"`, `"opened_at"`, `"last_event_at"`, `"delivered_at"`, `"acked_at"`, `"gated_at"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("Batch JSON lacks %s: %s", want, b)
		}
	}
}

func TestExecShortQueryDoesNotPanic(t *testing.T) {
	s := open(t)
	for _, q := range []string{"", "BAD", "BAD QUERY", "   "} {
		if _, err := s.exec(q); q != "" && q != "   " && err == nil {
			t.Errorf("query %q unexpectedly succeeded", q)
		}
	}
	if s.WriteErrors.Load() == 0 {
		t.Error("expected WriteErrors to be incremented")
	}
}

func TestLogsReturnsOldestFirst(t *testing.T) {
	s := open(t)
	for i := 0; i < 60; i++ {
		s.Log("info", "test", fmt.Sprintf("msg-%02d", i), nil)
	}
	got := s.Logs(0, 20, "info")
	if len(got) != 20 {
		t.Fatalf("got %d logs, want 20", len(got))
	}
	if got[0].Msg != "msg-40" || got[19].Msg != "msg-59" {
		t.Fatalf("order wrong: first=%q last=%q", got[0].Msg, got[19].Msg)
	}
	for i := 1; i < len(got); i++ {
		if got[i].ID <= got[i-1].ID {
			t.Fatalf("logs not ascending at %d: %d <= %d", i, got[i].ID, got[i-1].ID)
		}
	}
}

func TestSchemaIndexesExist(t *testing.T) {
	s := open(t)
	have := map[string]bool{}
	rows, err := s.DB.Query("SELECT name FROM sqlite_master WHERE type='index'")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err == nil {
			have[name] = true
		}
	}
	rows.Close()
	for _, want := range []string{
		"idx_batch_events_seq",
		"idx_events_created_at",
		"idx_events_source_at",
		"idx_sends_agent_created",
		"idx_oauth_tokens_expires",
	} {
		if !have[want] {
			t.Errorf("missing index %s", want)
		}
	}
}

func TestTransitionBatchAllowlistAndRace(t *testing.T) {
	s := open(t)
	id := s.AddToBatch("a", "k", "wake", "bat_tr", 1)
	if !s.TransitionBatch(id, []string{"open"}, "ready", map[string]any{"gated_at": "2026-01-01T00:00:00Z"}) {
		t.Fatal("open -> ready failed")
	}
	if b := s.Batch(id); b == nil || b.State != "ready" || b.GatedAt != "2026-01-01T00:00:00Z" {
		t.Fatalf("unexpected batch after transition: %+v", b)
	}
	// Disallowed column name must be rejected.
	if s.TransitionBatch(id, []string{"ready"}, "acked", map[string]any{"evil_col": "x"}) {
		t.Fatal("disallowed column was accepted")
	}
	if b := s.Batch(id); b.State != "ready" {
		t.Fatalf("state changed after rejected column: %s", b.State)
	}
	// Move to delivered and race acked vs stalled across 32 goroutines: exactly one must win.
	if !s.TransitionBatch(id, []string{"ready"}, "delivered", map[string]any{"delivered_at": Now()}) {
		t.Fatal("ready -> delivered failed")
	}
	var ackWins, stallWins atomic.Int64
	together(32, func(i int) {
		if i%2 == 0 {
			if s.TransitionBatch(id, []string{"delivered", "stalled"}, "acked", map[string]any{"acked_at": Now(), "outcome": "no_action"}) {
				ackWins.Add(1)
			}
		} else {
			if s.TransitionBatch(id, []string{"delivered"}, "stalled", nil) {
				stallWins.Add(1)
			}
		}
	})
	if ackWins.Load() != 1 {
		t.Fatalf("ackWins=%d, want 1 (stallWins=%d)", ackWins.Load(), stallWins.Load())
	}
	if b := s.Batch(id); b.State != "acked" {
		t.Fatalf("final state=%s, want acked", b.State)
	}
}

func TestMarkOpenBatchesReadyConcurrentWithAddToBatch(t *testing.T) {
	s := open(t)
	together(32, func(i int) {
		if i%4 == 0 {
			s.MarkOpenBatchesReady(0, 0, 5)
		} else {
			s.AddToBatchMax("a", "imessage|race", "wake", fmt.Sprintf("bat_%d", i), int64(i+1), 5)
		}
	})
	if s.WriteErrors.Load() != 0 {
		t.Fatalf("write errors: %d", s.WriteErrors.Load())
	}
	var links int
	s.DB.QueryRow("SELECT COUNT(*) FROM batch_events").Scan(&links)
	if links != 24 {
		t.Fatalf("expected 24 batch_events, got %d", links)
	}
}

func TestRecoverSendsOnBootAndStateTransitions(t *testing.T) {
	s := open(t)
	mk := func(id, state string) {
		s.NewSend(Send{ID: id, AgentID: "a", Idem: id, Channel: "whatsapp", Recipient: "+15555550100"}, "h-"+id)
		if state != "pending" {
			s.SetSend(id, state, "", "")
		}
	}
	mk("s_hand", "handing_over")
	mk("s_pend", "pending")
	mk("s_acc", "accepted")
	mk("s_fail", "failed")
	mk("s_ref", "refused")

	uncertain, refused := s.RecoverSendsOnBoot()
	if uncertain != 1 || refused != 1 {
		t.Fatalf("RecoverSendsOnBoot() = (%d, %d), want (1, 1)", uncertain, refused)
	}
	if got := s.SendByID("s_hand").State; got != "uncertain" {
		t.Errorf("s_hand state=%s, want uncertain", got)
	}
	if got := s.SendByID("s_pend").State; got != "refused" {
		t.Errorf("s_pend state=%s, want refused", got)
	}
	if got := s.SendByID("s_acc").State; got != "accepted" {
		t.Errorf("s_acc state=%s, want accepted", got)
	}
	// Verify pending -> handing_over and accepted -> revoking -> revoked transitions.
	s.NewSend(Send{ID: "s_flow", AgentID: "a", Idem: "s_flow", Channel: "whatsapp", Recipient: "+15555550100"}, "hf")
	if !s.SetSendIf("s_flow", "pending", "handing_over", "") {
		t.Fatal("pending -> handing_over failed")
	}
	if !s.SetSendIf("s_acc", "accepted", "revoking", "") || !s.SetSendIf("s_acc", "revoking", "revoked", "done") {
		t.Fatal("accepted -> revoking -> revoked failed")
	}
}

func TestPutTokenIfFamilyActiveRace(t *testing.T) {
	s := open(t)
	if !s.PutTokenIfFamilyActive("tok-code", "code", "a1", "c1", "fam-ok", "events:read", "http://127.0.0.1/cb", "https://api.example", "chal123", time.Now().Add(time.Minute)) {
		t.Fatal("PutTokenIfFamilyActive failed for active family")
	}
	got := s.TakeToken("tok-code", "code")
	if got == nil || got.Family != "fam-ok" || !strings.Contains(got.Data, "chal123") || !strings.Contains(got.Data, "http://127.0.0.1/cb") {
		t.Fatalf("TakeToken returned %+v", got)
	}
	// Race PutTokenIfFamilyActive against RevokeFamily.
	together(32, func(i int) {
		if i == 15 {
			s.RevokeFamily("fam-race")
		} else {
			s.PutTokenIfFamilyActive(fmt.Sprintf("tok-%d", i), "access", "a1", "c1", "fam-race", "events:read", "", "", "", time.Now().Add(time.Minute))
		}
	})
	if !s.FamilyRevoked("fam-race") {
		t.Fatal("family should be revoked")
	}
	if s.PutTokenIfFamilyActive("tok-after", "access", "a1", "c1", "fam-race", "events:read", "", "", "", time.Now().Add(time.Minute)) {
		t.Fatal("PutTokenIfFamilyActive succeeded after RevokeFamily")
	}
	if s.AgentByToken("tok-after") != nil {
		t.Fatal("revoked family token should not authenticate")
	}
}

func TestEventsBySeqsChunked(t *testing.T) {
	s := open(t)
	if m := s.EventsBySeqs(nil); len(m) != 0 {
		t.Fatalf("empty input: got %d", len(m))
	}
	mixed(t, s, 600)
	seqs := make([]int64, 0, 610)
	for i := int64(1); i <= 600; i++ {
		seqs = append(seqs, i)
	}
	seqs = append(seqs, 1, 2, 999999) // duplicates + missing
	got := s.EventsBySeqs(seqs)
	if len(got) != 600 {
		t.Fatalf("got %d events, want 600", len(got))
	}
	if got[1].ID != "evt_0000" || got[600].ID != "evt_0599" {
		t.Fatalf("unexpected events: first=%+v last=%+v", got[1], got[600])
	}
}

func TestChatModesBackwardCompatAnd3State(t *testing.T) {
	s := open(t)
	v0 := s.ChatModesVersion()
	s.SetJSON("chats.muted", map[string]bool{"imessage|a": true, "imessage|b": false})
	if s.ChatModesVersion() <= v0 {
		t.Fatal("ChatModesVersion did not increment on chats.muted write")
	}
	modes := s.ChatModes()
	if modes["imessage|a"] != "muted" || modes["imessage|b"] != "all" {
		t.Fatalf("legacy mapping wrong: %+v", modes)
	}
	s.SetChatMode("whatsapp|g1", "mention_or_reply")
	s.SetChatMode("imessage|a", "all")
	s.SetChatMode("whatsapp|g2", "bogus_mode") // ignored
	modes = s.ChatModes()
	if modes["whatsapp|g1"] != "mention_or_reply" || modes["imessage|a"] != "all" || modes["whatsapp|g2"] != "" {
		t.Fatalf("3-state modes wrong: %+v", modes)
	}
	s.SetChatMode("whatsapp|g1", "")
	if modes := s.ChatModes(); modes["whatsapp|g1"] != "" {
		t.Fatalf("clearing mode failed: %+v", modes)
	}
}
