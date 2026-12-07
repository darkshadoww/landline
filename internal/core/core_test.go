package core

// These tests run the real pipeline on a real store (a SQLite file in a temp folder). The only stand-in is
// the wake adapter, which is the outside program the pipeline calls.

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/delty/landline/internal/store"
)

func pipeline(t *testing.T) *Pipeline {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	s, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	p := NewPipeline(s)
	p.Quiet, p.MaxWait = 0, 0
	t.Cleanup(func() { p.idle(t); s.DB.Close() })
	return p
}

// idle waits until no delivery runs, so a test never closes the database under one.
func (p *Pipeline) idle(t *testing.T) {
	for i := 0; i < 500; i++ {
		running := false
		p.busy.Range(func(_, _ any) bool { running = true; return false })
		if !running {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("a delivery is still running after 5 s")
}

type budgetUsedUp struct{ at time.Time }

func (e budgetUsedUp) Error() string      { return "30 wakes an hour are used up" }
func (e budgetUsedUp) RetryAt() time.Time { return e.at }

type probe struct {
	calls atomic.Int64
	err   func() error
}

func (a *probe) Deliver(store.Agent, store.Batch, []store.Event) error {
	a.calls.Add(1)
	return a.err()
}

func (p *Pipeline) agent(id, kind string) {
	p.S.SaveAgent(store.Agent{ID: id, Kind: kind, Name: id, Scopes: ReadScopes, Config: map[string]string{}}, store.Hash("token-"+id))
}

func (p *Pipeline) say(t *testing.T, text string) *store.Event {
	e := &store.Event{Source: "doorbell", Kind: "message", Actor: "front-door", Text: text}
	if _, err := p.Publish(e); err != nil {
		t.Fatal(err)
	}
	return e
}

// settle ticks until the one batch of the agent reaches a state.
func (p *Pipeline) settle(t *testing.T, batchID, state string) store.Batch {
	for i := 0; i < 300; i++ {
		p.Tick()
		p.idle(t)
		if b := p.S.Batch(batchID); b != nil && b.State == state && (state != "ready" || b.NextTry != "") {
			return *b
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("batch %s never reached %s: %+v", batchID, state, p.S.Batch(batchID))
	return store.Batch{}
}

func TestRetryAtIsAWaitAndCountsNoAttempt(t *testing.T) {
	p := pipeline(t)
	at := time.Now().Add(20 * time.Minute)
	ad := &probe{err: func() error { return fmt.Errorf("fire: %w", budgetUsedUp{at}) }} // wrapped, as a real adapter returns it
	p.Adapters["budget"] = ad
	p.agent("a", "budget")
	p.MaxCount = 3
	p.say(t, "one")
	open := p.S.BatchesInState("open")
	if len(open) != 1 {
		t.Fatalf("%d open batches, want 1", len(open))
	}
	id := open[0].ID
	b := p.settle(t, id, "ready")
	if b.Attempts != 0 || b.LastError != "" {
		t.Fatalf("a used-up budget was counted as a failure: attempts %d, error %q", b.Attempts, b.LastError)
	}
	if next, err := time.Parse(time.RFC3339Nano, b.NextTry); err != nil || next.Sub(at).Abs() > time.Second {
		t.Fatalf("next_try is %s, want the adapter's time %s", b.NextTry, store.Stamp(at))
	}
	for _, l := range p.S.Logs(0, 200, "") {
		if l.Area == "delivery" && (l.Level == "error" || l.Level == "warn") {
			t.Errorf("a wait was logged at level %s: %s", l.Level, l.Msg)
		}
	}
	for i := 0; i < 5; i++ { // while it waits, nothing wakes the agent again
		p.Tick()
		p.idle(t)
	}
	if n := ad.calls.Load(); n != 1 {
		t.Fatalf("the adapter was called %d times during the wait, want 1", n)
	}

	// New events of the same conversation join the waiting batch, up to MaxCount. Then a new batch opens.
	p.say(t, "two")
	p.say(t, "three")
	if got := p.S.Batch(id); got.Count != 3 || got.State != "ready" || got.Attempts != 0 {
		t.Fatalf("waiting batch after two more events: %d events, state %s, attempts %d", got.Count, got.State, got.Attempts)
	}
	if n := len(p.S.BatchesInState("open")); n != 0 {
		t.Fatalf("%d new batches were opened while the first one could take the events", n)
	}
	four := p.say(t, "four")
	if p.S.Batch(id).Count != 3 {
		t.Fatal("the waiting batch grew past MaxCount")
	}
	if with := p.S.BatchesWithEvent("a", four.Seq); len(with) != 1 || with[0].ID == id {
		t.Fatalf("the fourth event must be in a new batch: %+v", with)
	}
}

func TestRetryAtInThePastNeverLoops(t *testing.T) {
	p := pipeline(t)
	ad := &probe{err: func() error { return budgetUsedUp{time.Time{}} }}
	p.Adapters["budget"] = ad
	p.agent("a", "budget")
	p.say(t, "one")
	b := p.settle(t, p.S.BatchesInState("open")[0].ID, "ready")
	if next, _ := time.Parse(time.RFC3339Nano, b.NextTry); time.Until(next) < 20*time.Second {
		t.Fatalf("next_try %s is not in the future", b.NextTry)
	}
	for i := 0; i < 5; i++ {
		p.Tick()
		p.idle(t)
	}
	if n := ad.calls.Load(); n != 1 {
		t.Fatalf("the adapter was called %d times, want 1", n)
	}
}

func TestOrdinaryFailureStillCountsAndIsLogged(t *testing.T) {
	p := pipeline(t)
	p.Adapters["broken"] = &probe{err: func() error { return errors.New("connection refused") }}
	p.agent("a", "broken")
	p.say(t, "one")
	b := p.settle(t, p.S.BatchesInState("open")[0].ID, "ready")
	if b.Attempts != 1 || b.LastError != "connection refused" {
		t.Fatalf("a real failure: attempts %d, error %q", b.Attempts, b.LastError)
	}
	if errs := p.S.Logs(0, 50, "error"); len(errs) != 1 || errs[0].Area != "delivery" {
		t.Fatalf("a real failure must be in the error log once: %+v", errs)
	}
}

func TestAckWinsOverAWait(t *testing.T) {
	p := pipeline(t)
	p.agent("a", "budget")
	p.Adapters["budget"] = adapterFunc(func(b store.Batch) error {
		p.Ack("a", b.ID, "no_action", "seen") // the agent acknowledged before the adapter gave up
		return budgetUsedUp{time.Now().Add(time.Hour)}
	})
	p.say(t, "one")
	id := p.S.BatchesInState("open")[0].ID
	if b := p.settle(t, id, "acked"); b.Outcome != "no_action" {
		t.Fatalf("the wait overwrote an acknowledgement: %+v", b)
	}
}

type adapterFunc func(b store.Batch) error

func (f adapterFunc) Deliver(_ store.Agent, b store.Batch, _ []store.Event) error { return f(b) }

func TestSourceFilterMatchesCanRead(t *testing.T) {
	sources := []string{"imessage", "whatsapp", "email", "calls", "doorbell", "myapp"}
	for _, scopes := range []string{"", "contacts:read", "events:read", "events:read email:read", "email:read", "messages:read whatsapp:read", ReadScopes, ReadScopes + " " + SendScopes} {
		only, not := SourceFilter(scopes)
		for _, src := range sources {
			allowed := true
			if only != nil {
				allowed = strings.Contains(","+strings.Join(only, ",")+",", ","+src+",")
			}
			if strings.Contains(","+strings.Join(not, ",")+",", ","+src+",") {
				allowed = false
			}
			if allowed != CanRead(scopes, src) {
				t.Errorf("scopes %q, source %s: the SQL filter allows=%v, CanRead=%v (only %v, not %v)", scopes, src, allowed, CanRead(scopes, src), only, not)
			}
		}
	}
	if only, _ := SourceFilter("contacts:read"); only == nil || len(only) != 0 {
		t.Errorf("an agent with no event scope must get an empty allow-list, got %v", only)
	}
	if only, not := SourceFilter(ReadScopes); only != nil || len(not) != 0 {
		t.Errorf("an agent with every read scope needs no source filter, got %v %v", only, not)
	}
}

func TestBucketsAndScopes(t *testing.T) {
	b, _ := json.Marshal(Buckets)
	var rows []map[string]any
	json.Unmarshal(b, &rows)
	if len(rows) != len(Buckets) || !reflect.DeepEqual(keys(rows[0]), map[string]bool{"id": true, "label": true, "help": true}) {
		t.Fatalf("bucket JSON keys: %s", b)
	}
	if !HasScope(ExtraScopes, "contacts:write") || HasScope(ReadScopes+" "+SendScopes, "contacts:write") {
		t.Fatal("contacts:write must be an extra scope and never part of a default grant")
	}
}

func keys(m map[string]any) map[string]bool {
	out := map[string]bool{}
	for k := range m {
		out[k] = true
	}
	return out
}

func TestGateNotRerunOnBudgetBackoff(t *testing.T) {
	p := pipeline(t)
	var gateCalls atomic.Int64
	p.Decide = func(store.Agent, []store.Event) (Verdict, error) {
		gateCalls.Add(1)
		return Verdict{Wake: true, Reason: "important"}, nil
	}
	var hitBudget atomic.Bool
	hitBudget.Store(true)
	ad := &probe{err: func() error {
		if hitBudget.Swap(false) {
			return budgetUsedUp{time.Now().Add(10 * time.Minute)}
		}
		return nil
	}}
	p.Adapters["budget"] = ad
	p.agent("a", "budget")
	p.say(t, "hello")
	id := p.S.BatchesInState("open")[0].ID

	// First delivery hits budget wait; gate must have run once and set gated_at.
	b := p.settle(t, id, "ready")
	if b.GatedAt == "" || gateCalls.Load() != 1 {
		t.Fatalf("after budget wait: gated_at=%q gateCalls=%d, want non-empty and 1", b.GatedAt, gateCalls.Load())
	}
	// Advance next_try into the past and deliver again; gate must NOT re-run.
	p.S.UpdateBatch(id, map[string]any{"next_try": store.Stamp(time.Now().Add(-time.Second))})
	p.settle(t, id, "delivered")
	if gateCalls.Load() != 1 {
		t.Fatalf("gate was called %d times across budget backoff retry, want 1", gateCalls.Load())
	}
	if ad.calls.Load() != 2 {
		t.Fatalf("adapter called %d times, want 2", ad.calls.Load())
	}
}

func TestPausedBlocksWaitingTransition(t *testing.T) {
	p := pipeline(t)
	p.agent("a", "none") // polling agent (ad == nil)
	p.say(t, "hello")
	id := p.S.BatchesInState("open")[0].ID
	p.S.MarkOpenBatchesReady(0, 0, p.MaxCount)
	p.S.Set("paused", "1")
	p.Tick()
	p.idle(t)
	if b := p.S.Batch(id); b.State != "ready" {
		t.Fatalf("paused pipeline moved polling batch to %s, want ready", b.State)
	}
	if p.DeliverBatch(id) {
		t.Fatal("DeliverBatch succeeded while paused")
	}
	// Also test paused check directly inside deliver() for ad == nil.
	b := p.S.Batch(id)
	p.busy.Store(b.AgentID, true)
	p.deliver(*b)
	if b := p.S.Batch(id); b.State != "ready" {
		t.Fatalf("deliver() moved polling batch to %s while paused, want ready", b.State)
	}
}

func TestAckRefusesInvalidStatesAndNeverOverwrittenByStall(t *testing.T) {
	p := pipeline(t)
	p.agent("a", "none")
	p.say(t, "msg1")
	id := p.S.BatchesInState("open")[0].ID
	if err := p.Ack("a", id, "no_action", ""); err == nil {
		t.Fatal("Ack accepted an open batch")
	}
	if b := p.S.Batch(id); b.State != "open" {
		t.Fatalf("open batch changed state to %s", b.State)
	}
	if err := p.ForceAck("a", id, "no_action", "forced"); err != nil {
		t.Fatalf("ForceAck failed on open batch: %v", err)
	}
	if b := p.S.Batch(id); b.State != "acked" {
		t.Fatalf("state after ForceAck: %s", b.State)
	}

	// Skipped and failed batches must also be refused by Ack.
	for _, st := range []string{"skipped", "failed"} {
		e := p.say(t, "msg-"+st)
		bid := p.S.BatchesWithEvent("a", e.Seq)[0].ID
		p.S.UpdateBatch(bid, map[string]any{"state": st})
		if err := p.Ack("a", bid, "no_action", ""); err == nil {
			t.Errorf("Ack accepted a %s batch", st)
		}
	}

	// Race Ack against Tick stalling a delivered batch: acked must never become stalled.
	e := p.say(t, "race")
	bid := p.S.BatchesWithEvent("a", e.Seq)[0].ID
	p.S.UpdateBatch(bid, map[string]any{"state": "delivered", "delivered_at": store.Stamp(time.Now().Add(-time.Hour))})
	p.Stall = time.Second
	if err := p.Ack("a", bid, "replied", "done"); err != nil {
		t.Fatalf("Ack on delivered batch failed: %v", err)
	}
	p.Tick()
	p.idle(t)
	if b := p.S.Batch(bid); b.State != "acked" {
		t.Fatalf("Tick overwrote acked batch to %s", b.State)
	}
}

func TestChatModesThreeStateAndBigGroupLimit(t *testing.T) {
	p := pipeline(t)
	p.agent("a", "none")
	p.S.Set("chats.big_group_limit", "3")

	// 4 members > limit 3: muted by default.
	eBig := &store.Event{Source: "whatsapp", Kind: "message", Actor: "+15550101", Conversation: "grp4", Text: "big",
		Meta: map[string]string{"group": "1", "members": "4"}}
	p.Publish(eBig)
	if len(p.S.BatchesWithEvent("a", eBig.Seq)) != 0 {
		t.Fatal("4-member group woke when chats.big_group_limit=3")
	}

	// 3 members <= limit 3: wakes.
	eSmall := &store.Event{Source: "whatsapp", Kind: "message", Actor: "+15550102", Conversation: "grp3", Text: "small",
		Meta: map[string]string{"group": "1", "members": "3"}}
	p.Publish(eSmall)
	if len(p.S.BatchesWithEvent("a", eSmall.Seq)) != 1 {
		t.Fatal("3-member group did not wake when chats.big_group_limit=3")
	}

	// Set mention_or_reply mode on grp3.
	p.S.SetChatMode("whatsapp|grp3", "mention_or_reply")
	ePlain := &store.Event{Source: "whatsapp", Kind: "message", Actor: "+15550103", Conversation: "grp3", Text: "chatter",
		Meta: map[string]string{"group": "1", "members": "3"}}
	p.Publish(ePlain)
	if len(p.S.BatchesWithEvent("a", ePlain.Seq)) != 0 {
		t.Fatal("mention_or_reply group woke on plain group message")
	}
	// Still saved and searchable!
	if found := p.S.SearchEvents("chatter", 10); len(found) != 1 {
		t.Fatalf("saved mention_or_reply message not searchable: %+v", found)
	}

	eMention := &store.Event{Source: "whatsapp", Kind: "message", Actor: "+15550104", Conversation: "grp3", Text: "@me hi",
		Meta: map[string]string{"group": "1", "members": "3", "mentions_me": "1"}}
	p.Publish(eMention)
	if len(p.S.BatchesWithEvent("a", eMention.Seq)) != 1 {
		t.Fatal("mention_or_reply group did not wake on mentions_me=1")
	}

	eReply := &store.Event{Source: "whatsapp", Kind: "message", Actor: "+15550105", Conversation: "grp3", Text: "replying to you",
		Meta: map[string]string{"group": "1", "members": "3", "reply_to_me": "1"}}
	p.Publish(eReply)
	if len(p.S.BatchesWithEvent("a", eReply.Seq)) != 1 {
		t.Fatal("mention_or_reply group did not wake on reply_to_me=1")
	}
	if eReply.Bucket != "people" {
		t.Fatalf("reply_to_me group message got bucket %s, want people", eReply.Bucket)
	}

	// ReloadChatModes explicit invalidation works cleanly under race detector.
	p.ReloadChatModes()
	p.S.SetChatMode("whatsapp|grp3", "muted")
	eMuted := &store.Event{Source: "whatsapp", Kind: "message", Actor: "+15550106", Conversation: "grp3", Text: "@me muted",
		Meta: map[string]string{"group": "1", "mentions_me": "1"}}
	p.Publish(eMuted)
	if len(p.S.BatchesWithEvent("a", eMuted.Seq)) != 0 {
		t.Fatal("muted chat woke even on mention")
	}
}
