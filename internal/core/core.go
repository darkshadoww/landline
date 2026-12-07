// Package core is the event pipeline: save, batch and deliver.
package core

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/delty/landline/internal/store"
)

// ---- buckets ----

// A bucket is a fact about an event: who it is from. It is not a routing choice.
type BucketInfo struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Help  string `json:"help"`
}

var Buckets = []BucketInfo{
	{"people", "People", "A person you know wrote to you or called you"},
	{"strangers", "Strangers", "First contact from someone not in your contacts"},
	{"groups", "Group chats", "Messages in group conversations"},
	{"echo", "Your own activity", "Messages you sent, reactions, calls you made or answered. Context only"},
}

// Classify gives the bucket that follows from a fact of the event, with no look at its text: one of the four
// buckets when a publisher set it, or a group chat. Every other event is "people".
func Classify(e *store.Event) string {
	for _, b := range Buckets {
		if b.ID == e.Bucket {
			return e.Bucket
		}
	}
	if e.Meta["group"] == "1" && e.Meta["mentions_me"] != "1" && e.Meta["reply_to_me"] != "1" { // a mention or a reply to the user is personal
		return "groups"
	}
	return "people"
}

// ---- pipeline ----

func NewID(prefix string) string {
	b := make([]byte, 8)
	rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

// Adapter wakes one kind of agent with a ready batch.
type Adapter interface {
	// Deliver starts a turn in the agent's inbox thread. It returns when the turn has ended.
	Deliver(agent store.Agent, batch store.Batch, events []store.Event) error
}

// Scopes. An agent sees a source only when it holds that source's read scope.
const ReadScopes = "events:read messages:read whatsapp:read contacts:read calls:read email:read"
const SendScopes = "messages:send whatsapp:send email:send"

// ExtraScopes are never part of a default grant. The user adds them by hand for one agent.
const ExtraScopes = "contacts:write"

var sourceScope = map[string]string{"imessage": "messages:read", "whatsapp": "whatsapp:read", "email": "email:read", "calls": "calls:read"}

// SourceFilter turns an agent's scopes into the source filter of an event query. only is not nil when the
// agent may read just a fixed list of sources; not lists the sources it may never read.
func SourceFilter(scopes string) (only, not []string) {
	if !HasScope(scopes, "events:read") { // without it, sources that have no scope of their own are closed
		only = []string{}
	}
	for src, need := range sourceScope {
		switch {
		case !HasScope(scopes, need):
			not = append(not, src)
		case only != nil:
			only = append(only, src)
		}
	}
	sort.Strings(only)
	sort.Strings(not)
	return only, not
}

func HasScope(scopes, want string) bool { return strings.Contains(" "+scopes+" ", " "+want+" ") }

// CanRead reports whether an agent with these scopes may read events of a source.
func CanRead(scopes, source string) bool {
	// email:notify lets an agent be woken by mail (sender, subject, time) without the right to read mail text.
	if source == "email" && HasScope(scopes, "email:notify") {
		return true
	}
	if need, ok := sourceScope[source]; ok {
		return HasScope(scopes, need)
	}
	return HasScope(scopes, "events:read")
}

type Pipeline struct {
	expired  time.Time // the last run of ExpireWaiting
	S        *store.Store
	Adapters map[string]Adapter
	// Name resolves a phone number or email to a contact name. Known reports whether the user knows the sender.
	Name  func(handle string) string
	Known func(e *store.Event) bool
	// Gate is the optional decision model: it may skip a wake. A Gate error always wakes.
	Gate func(a store.Agent, events []store.Event) (wake bool, reason string, err error)
	// Decide is Gate with the archive answer for skipped mail. When it is set, Gate is not called.
	Decide func(a store.Agent, events []store.Event) (Verdict, error)
	// Archive is the optional hook that archives one mail (removes it from the inbox, nothing else). The
	// pipeline calls it at most once for each message and only when every rule in archive.go allows it.
	// It returns ErrArchiveOff when the mailbox of the event cannot archive.
	Archive func(agent store.Agent, e store.Event) error
	// ThreadHasSent is the optional live check (e.g. Gmail thread lookup) that reports whether the user
	// sent any message in a thread. Any error or true fails safe (never archives).
	ThreadHasSent func(account, threadID, excludeMsgID string) (bool, error)
	// Pending is the optional hook for a batch that now waits for a polling agent. The API uses it to push a
	// signed notice to the agent's event subscriptions. It must not block.
	Pending func(agent store.Agent, b store.Batch)
	// OnEmailEvent is an optional non-blocking hook called whenever a new email event is saved (used to
	// clear stale handled labels when a new reply arrives, or clear action_required when the user replies).
	OnEmailEvent func(e store.Event)
	Quiet    time.Duration // quiet time before a wake batch closes
	MaxWait  time.Duration // longest a wake batch stays open
	MaxCount int
	Stall    time.Duration // delivered but not acked for this long = stalled
	busy     sync.Map      // agent id -> delivering now

	modesMu  sync.RWMutex
	modesVer int64
	modes    map[string]string
	bigLimit int

	testsMu     sync.Mutex
	sourceTests map[string]*sourceTest
}

type sourceTest struct {
	marker  string
	agentID string
	source  string
	expires time.Time
	batchCh chan string
}

// RegisterSourceTest registers a one-shot marker for a real-source agent test. When an ingested event from
// source carries marker in its subject or text, Ingest routes it ONLY to agentID as a ready test batch
// (bypassing echo and the decision model) and sends the batch id on the returned channel.
func (p *Pipeline) RegisterSourceTest(marker, agentID, source string, ttl time.Duration) (<-chan string, func()) {
	ch := make(chan string, 1)
	now := time.Now()
	p.testsMu.Lock()
	if p.sourceTests == nil {
		p.sourceTests = map[string]*sourceTest{}
	}
	for k, v := range p.sourceTests {
		if now.After(v.expires) {
			delete(p.sourceTests, k)
		}
	}
	p.sourceTests[marker] = &sourceTest{
		marker:  marker,
		agentID: agentID,
		source:  source,
		expires: now.Add(ttl),
		batchCh: ch,
	}
	p.testsMu.Unlock()
	return ch, func() {
		p.testsMu.Lock()
		delete(p.sourceTests, marker)
		p.testsMu.Unlock()
	}
}

func (p *Pipeline) matchSourceTest(e *store.Event) *sourceTest {
	p.testsMu.Lock()
	defer p.testsMu.Unlock()
	if len(p.sourceTests) == 0 {
		return nil
	}
	now := time.Now()
	for k, st := range p.sourceTests {
		if now.After(st.expires) {
			delete(p.sourceTests, k)
			continue
		}
		if st.source != "" && st.source != e.Source {
			continue
		}
		if strings.Contains(e.Subject, st.marker) || strings.Contains(e.Text, st.marker) {
			delete(p.sourceTests, k)
			return st
		}
	}
	return nil
}

func NewPipeline(s *store.Store) *Pipeline {
	return &Pipeline{S: s, Adapters: map[string]Adapter{}, Quiet: 20 * time.Second, MaxWait: 60 * time.Second, MaxCount: 20,
		Stall: 15 * time.Minute, modesVer: -1, bigLimit: BigGroup}
}

// MutedKey is where the user's choice for a chat is kept: "source|conversation" -> true (off) or false (on).
const MutedKey = "chats.muted"

// BigGroup is the default size limit: a group chat with more people is off until the user turns it on.
const BigGroup = 15

// BigGroupLimit returns the configured chats.big_group_limit, defaulting to BigGroup (15).
func BigGroupLimit(s *store.Store) int {
	if v := strings.TrimSpace(s.Get("chats.big_group_limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return BigGroup
}

// Muted reports whether a chat is off. The user's choice wins. With no choice, a group chat with more than
// BigGroupLimit people is off. members is the number of people in the chat, or 0 when it is not known.
func Muted(s *store.Store, source, conversation string, members int) bool {
	modes := s.ChatModes()
	if m, chosen := modes[source+"|"+conversation]; chosen {
		return m == "muted"
	}
	return members > BigGroupLimit(s)
}

// ReloadChatModes clears the cached chat modes and big-group limit so the next Publish reads fresh values.
func (p *Pipeline) ReloadChatModes() {
	p.modesMu.Lock()
	p.modes = nil
	p.modesVer = -1
	p.modesMu.Unlock()
}

func (p *Pipeline) chatMode(source, conversation string, members int) string {
	ver := p.S.ChatModesVersion()
	p.modesMu.RLock()
	modes, bigLimit := p.modes, p.bigLimit
	cached := modes != nil && p.modesVer == ver
	p.modesMu.RUnlock()
	if !cached {
		freshModes := p.S.ChatModes()
		freshLimit := BigGroupLimit(p.S)
		p.modesMu.Lock()
		p.modes = freshModes
		p.bigLimit = freshLimit
		p.modesVer = ver
		modes, bigLimit = freshModes, freshLimit
		p.modesMu.Unlock()
	}
	if m, chosen := modes[source+"|"+conversation]; chosen {
		return m
	}
	if members > bigLimit {
		return "muted"
	}
	return "all"
}

// StoreHistory saves an old message that a source imported (WhatsApp sends recent chats to a new linked
// device). It gets its bucket as a new event does, and the agents can search it. An old message
// wakes nobody.
func (p *Pipeline) StoreHistory(e *store.Event) (isNew bool, err error) {
	if e.Meta == nil {
		e.Meta = map[string]string{}
	}
	e.Meta["history"] = "1"
	return p.publish(e, false)
}

// Publish is the single entry for every event, from built-in sources and from the public event API.
func (p *Pipeline) Publish(e *store.Event) (isNew bool, err error) { return p.publish(e, true) }

func (p *Pipeline) publish(e *store.Event, wake bool) (isNew bool, err error) {
	if e.Source == "" || e.Kind == "" {
		return false, fmt.Errorf("source and kind are required")
	}
	if e.ID == "" {
		e.ID = NewID("evt")
	}
	if e.Idem == "" {
		e.Idem = e.ID
	}
	e.Idem = e.Source + ":" + e.Idem
	if e.At == "" {
		e.At = store.Now()
	}
	if e.Conversation == "" {
		e.Conversation = e.Actor
	}
	e.Text = store.Clip(e.Text, 20000)
	if e.ActorName == "" && p.Name != nil && e.Actor != "" {
		e.ActorName = p.Name(e.Actor)
	}
	e.Bucket = Classify(e)
	if e.Bucket == "people" && p.Known != nil && sourceScope[e.Source] != "" && e.Source != "email" && !p.Known(e) {
		e.Bucket = "strangers"
	}
	isNew, err = p.S.InsertEvent(e)
	if err != nil || !isNew || !wake {
		return isNew, err
	}
	if e.Source == "email" && p.OnEmailEvent != nil {
		evCopy := *e
		go p.OnEmailEvent(evCopy)
	}
	if st := p.matchSourceTest(e); st != nil {
		batchID := NewID("bat")
		p.S.AddToBatchMax(st.agentID, "test|"+st.marker, "test", batchID, e.Seq, 1)
		p.S.UpdateBatch(batchID, map[string]any{"state": "ready"})
		p.S.Log("info", "event", "source test routed", map[string]any{"seq": e.Seq, "source": e.Source, "agent": st.agentID, "batch": batchID})
		select {
		case st.batchCh <- batchID:
		default:
		}
		return true, nil
	}
	// The user's own activity and a chat that the user turned off are saved and searchable, but wake nobody.
	members, _ := strconv.Atoi(e.Meta["members"])
	mode := p.chatMode(e.Source, e.Conversation, members)
	quiet := e.Bucket == "echo" || mode == "muted" ||
		(mode == "mention_or_reply" && e.Meta["group"] == "1" && e.Meta["mentions_me"] != "1" && e.Meta["reply_to_me"] != "1")
	sent := map[string]string{}
	for _, a := range p.S.Agents() {
		switch {
		case !CanRead(a.Scopes, e.Source):
			sent[a.ID] = "no scope"
		case quiet:
			sent[a.ID] = "saved"
		default:
			sent[a.ID] = "wake"
			p.S.AddToBatchMax(a.ID, e.Source+"|"+e.Conversation, "wake", NewID("bat"), e.Seq, p.MaxCount)
		}
	}
	p.S.Log("info", "event", "saved", map[string]any{"seq": e.Seq, "source": e.Source, "kind": e.Kind, "bucket": e.Bucket, "routed": sent})
	return true, nil
}

func age(ts string) time.Duration {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return 0
	}
	return time.Since(t)
}

// Limits for an agent that Landline cannot start: how long a batch waits for it, and how many wait at most.
const (
	WaitMaxAge = 7 * 24 * time.Hour
	WaitKeep   = 50
)

// Tick closes batches that are due, delivers ready ones, and marks stalled ones. Call it every second or two.
func (p *Pipeline) Tick() {
	if time.Since(p.expired) >= time.Minute {
		p.expired = time.Now()
		if n := p.S.ExpireWaiting(WaitMaxAge, WaitKeep); n > 0 {
			p.S.Log("info", "delivery", "waiting batches closed: the agent did not read them", map[string]any{"batches": n})
		}
	}
	p.S.MarkOpenBatchesReady(p.Quiet, p.MaxWait, p.MaxCount)
	paused := p.S.Get("paused") == "1" // the kill switch: events are still saved and batched, but nothing is woken or posted
	for _, b := range p.S.BatchesInState("ready") {
		if paused {
			break
		}
		if b.NextTry != "" && age(b.NextTry) < 0 {
			continue
		}
		if _, running := p.busy.LoadOrStore(b.AgentID, true); running {
			continue // one turn at a time for each agent
		}
		go p.deliver(b)
	}
	for _, b := range p.S.BatchesInState("delivered") {
		if age(b.DeliveredAt) >= p.Stall {
			if p.S.TransitionBatch(b.ID, []string{"delivered"}, "stalled", nil) {
				p.S.Log("warn", "delivery", "batch delivered but never acknowledged", map[string]any{"batch": b.ID, "agent": b.AgentID})
			}
		}
	}
}

// DeliverBatch delivers one ready batch immediately (used by per-agent connection tests).
// It returns false when the batch is missing, paused, or the agent already has a delivery in flight.
func (p *Pipeline) DeliverBatch(batchID string) bool {
	if p.S.Get("paused") == "1" {
		return false
	}
	b := p.S.Batch(batchID)
	if b == nil || b.State != "ready" {
		return false
	}
	if _, running := p.busy.LoadOrStore(b.AgentID, true); running {
		return false
	}
	p.deliver(*b)
	return true
}

// WakeKind returns the effective wake adapter kind for agent a (checking a.Config["wake_mode"] first so
// cloud OAuth agents like ChatGPT Dots can attach an email-wake or webhook channel without losing their
// OAuth identity).
func (p *Pipeline) WakeKind(a *store.Agent) string {
	if a == nil {
		return ""
	}
	if wm := strings.TrimSpace(a.Config["wake_mode"]); wm != "" {
		if p.Adapters[wm] != nil {
			return wm
		}
	}
	if p.Adapters[a.Kind] != nil {
		return a.Kind
	}
	return ""
}

// AdapterFor returns the wake Adapter configured for agent a, or nil when the agent polls.
func (p *Pipeline) AdapterFor(a *store.Agent) Adapter {
	if k := p.WakeKind(a); k != "" {
		return p.Adapters[k]
	}
	return nil
}

func (p *Pipeline) deliver(b store.Batch) {
	defer p.busy.Delete(b.AgentID)
	a := p.S.Agent(b.AgentID)
	if a == nil {
		p.S.TransitionBatch(b.ID, []string{"ready"}, "failed", map[string]any{"last_error": "agent was removed"})
		return
	}
	ad := p.AdapterFor(a)
	events := p.S.BatchEvents(b.ID)
	if (p.Gate != nil || p.Decide != nil) && b.Mode == "wake" && b.GatedAt == "" {
		gatedAt := store.Now()
		if p.emailThreadHasSent(events) {
			p.S.Log("info", "gate", "email thread has prior sent reply; bypassing decision model", map[string]any{"batch": b.ID, "agent": a.ID})
			p.S.TransitionBatch(b.ID, []string{"ready"}, "ready", map[string]any{"gated_at": gatedAt})
			b.GatedAt = gatedAt
		} else {
			var v Verdict
			var err error
			if p.Decide != nil {
				v, err = p.Decide(*a, events)
			} else {
				v.Wake, v.Reason, err = p.Gate(*a, events)
			}
			if err != nil {
				p.S.Log("warn", "gate", "decision model failed; waking the agent", map[string]any{"batch": b.ID, "error": err.Error()})
				p.S.TransitionBatch(b.ID, []string{"ready"}, "ready", map[string]any{"gated_at": gatedAt})
				b.GatedAt = gatedAt
			} else if !v.Wake {
				archiveOK := true
				if v.Archive { // mail that wakes the agent is never archived: the agent or the user must see it first
					archiveOK = p.archiveBatch(*a, events, v.Reason)
				}
				if archiveOK {
					if p.S.TransitionBatch(b.ID, []string{"ready"}, "skipped", map[string]any{"acked_at": store.Now(), "outcome": "gated", "note": v.Reason, "gated_at": gatedAt}) {
						p.S.Log("info", "gate", "decision model skipped a wake", map[string]any{"batch": b.ID, "agent": a.ID, "archive": v.Archive})
					}
					return
				}
				p.S.Log("warn", "gate", "archive failed; waking agent so mail is not dropped", map[string]any{"batch": b.ID, "agent": a.ID})
				p.S.TransitionBatch(b.ID, []string{"ready"}, "ready", map[string]any{"gated_at": gatedAt})
				b.GatedAt = gatedAt
			} else {
				p.S.TransitionBatch(b.ID, []string{"ready"}, "ready", map[string]any{"gated_at": gatedAt})
				b.GatedAt = gatedAt
			}
		}
	}
	if ad == nil { // no wake adapter: the agent polls batches_pending
		if p.S.Get("paused") == "1" {
			return
		}
		if p.S.TransitionBatch(b.ID, []string{"ready"}, "waiting", map[string]any{"delivered_at": store.Now(), "note": "waiting for the agent to poll"}) {
			p.Notify(a.ID) // an agent that waits on the long-poll gets the batch now
			if p.Pending != nil {
				p.Pending(*a, b)
			}
		}
		return
	}
	if p.S.Get("paused") == "1" || !p.S.TransitionBatch(b.ID, []string{"ready"}, "delivering", map[string]any{"attempts": b.Attempts + 1}) {
		return // paused meanwhile, or another path already took this batch
	}
	p.S.Log("info", "delivery", "waking agent", map[string]any{"batch": b.ID, "agent": a.ID, "events": b.Count, "attempt": b.Attempts + 1})
	start := time.Now()
	err := ad.Deliver(*a, b, events)
	// Every change below is "only if still delivering". An acknowledgement that arrives at any moment wins.
	var later interface{ RetryAt() time.Time }
	if err != nil && errors.As(err, &later) {
		// The adapter's budget is used up: this is a wait, not a failure. The attempt is not counted, and
		// events that arrive meanwhile join this batch (see AddToBatchMax).
		at := later.RetryAt()
		if floor := time.Now().Add(30 * time.Second); at.Before(floor) {
			at = floor // never a tight loop, whatever the adapter says
		}
		if p.S.TransitionBatch(b.ID, []string{"delivering"}, "ready", map[string]any{"attempts": b.Attempts, "next_try": store.Stamp(at)}) {
			p.S.Log("info", "delivery", "wake budget used up; the batch waits", map[string]any{"batch": b.ID, "agent": a.ID, "retry_in_s": int(time.Until(at).Seconds())})
			return
		}
	} else if err != nil {
		attempts := b.Attempts + 1
		wait := time.Duration(30<<min(attempts, 5)) * time.Second // 1 min, 2, 4 ... capped at 16 min
		state := "ready"
		if attempts >= 6 {
			state = "failed"
		}
		if p.S.TransitionBatch(b.ID, []string{"delivering"}, state, map[string]any{"last_error": err.Error(), "next_try": store.Stamp(time.Now().Add(wait))}) {
			p.S.Log("error", "delivery", "wake failed", map[string]any{"batch": b.ID, "agent": a.ID, "error": err.Error(), "retry_in_s": int(wait.Seconds()), "final": state == "failed"})
			return
		}
	} else if p.S.TransitionBatch(b.ID, []string{"delivering"}, "delivered", map[string]any{"delivered_at": store.Now(), "last_error": ""}) {
		p.S.Log("info", "delivery", "delivered; no acknowledgement yet", map[string]any{"batch": b.ID, "agent": a.ID})
		return
	}
	if cur := p.S.Batch(b.ID); cur != nil && cur.State == "acked" {
		p.S.Log("info", "delivery", "acknowledged", map[string]any{"batch": b.ID, "seconds": int(time.Since(start).Seconds()), "outcome": cur.Outcome})
	}
}

// emailThreadHasSent reports whether any incoming email in events belongs to a thread where the user
// previously sent a reply (checked locally and, when configured, live via Gmail). Such replies bypass the
// decision model and always wake the agent.
func (p *Pipeline) emailThreadHasSent(events []store.Event) bool {
	for _, e := range events {
		if e.Source != "email" || e.Kind == "sent" || e.Bucket == "echo" {
			continue
		}
		acct := e.Meta["account"]
		if acct != "" && e.Conversation != "" && p.S.ConversationHasSentForAccount("email", acct, e.Conversation) {
			return true
		}
		if p.ThreadHasSent != nil && acct != "" && e.Meta["thread_id"] != "" {
			if hasSent, err := p.ThreadHasSent(acct, e.Meta["thread_id"], e.Meta["gmail_id"]); err == nil && hasSent {
				return true
			}
		}
	}
	return false
}

// Ack records the agent's outcome for a batch. Open, skipped and failed batches are refused unless forced.
func (p *Pipeline) Ack(agentID, batchID, outcome, note string) error {
	return p.ack(agentID, batchID, outcome, note, false)
}

// ForceAck records an acknowledgement even when the batch is open, skipped or failed.
func (p *Pipeline) ForceAck(agentID, batchID, outcome, note string) error {
	return p.ack(agentID, batchID, outcome, note, true)
}

func (p *Pipeline) ack(agentID, batchID, outcome, note string, force bool) error {
	b := p.S.Batch(batchID)
	if b == nil || b.AgentID != agentID {
		return fmt.Errorf("unknown batch")
	}
	if b.State == "acked" { // a repeat is harmless and keeps the first outcome
		return nil
	}
	allowed := []string{"ready", "waiting", "delivering", "delivered", "stalled"}
	if force {
		allowed = append(allowed, "open", "skipped", "failed")
	} else if b.State == "open" || b.State == "skipped" || b.State == "failed" {
		return fmt.Errorf("cannot acknowledge batch in state %s", b.State)
	}
	if p.S.TransitionBatch(batchID, allowed, "acked", map[string]any{"acked_at": store.Now(), "outcome": outcome, "note": note}) {
		if !force {
			if a := p.S.Agent(agentID); a != nil {
				if a.Config == nil {
					a.Config = map[string]string{}
				}
				now := store.Now()
				first := a.Config["ack_verified_at"] == ""
				a.Config["ack_verified_at"] = now
				if a.Config["verified_at"] == "" {
					a.Config["verified_at"] = now
				}
				p.S.SaveAgent(*a, "")
				if first {
					p.S.Log("info", "setup", "agent wake and ack verified", map[string]any{"agent": a.ID, "kind": a.Kind, "batch": batchID})
				}
			}
		}
		return nil
	}
	if cur := p.S.Batch(batchID); cur != nil && cur.State == "acked" {
		return nil
	} else if cur != nil {
		return fmt.Errorf("cannot acknowledge batch in state %s", cur.State)
	}
	return fmt.Errorf("unknown batch")
}

// Run ticks until stop is closed.
func (p *Pipeline) Run(stop <-chan struct{}) {
	// Batches left "delivering" by a crash go back to ready. The agent may see them twice; ack is idempotent.
	for _, b := range p.S.BatchesInState("delivering") {
		if p.S.TransitionBatch(b.ID, []string{"delivering"}, "ready", nil) {
			p.S.Log("warn", "delivery", "recovered a batch interrupted by a restart", map[string]any{"batch": b.ID})
		}
	}
	// Retention: once now and then once a day, old finished rows go (see store.Prune).
	go p.S.PruneLoop(stop, 24*time.Hour)
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			p.Tick()
		}
	}
}

// DuplicateWakes lists, for each source, the agents that Landline wakes for it when there are two or more.
// Both agents would act on the same message.
func (p *Pipeline) DuplicateWakes() map[string][]string {
	by := map[string][]string{}
	for _, a := range p.S.Agents() {
		for _, src := range []string{"imessage", "whatsapp", "email", "calls"} {
			if CanRead(a.Scopes, src) {
				by[src] = append(by[src], a.ID)
			}
		}
	}
	for src, ids := range by {
		if len(ids) < 2 {
			delete(by, src)
		}
	}
	return by
}

// ---- wake notification for agents that wait on the long-poll ----

var waiters = struct {
	sync.Mutex
	ch map[string]chan struct{}
}{ch: map[string]chan struct{}{}}

// Waiter returns a channel that is closed when a batch becomes pending for this agent.
// Every caller that waits at the same time gets the same channel, so one batch releases all of them.
func (p *Pipeline) Waiter(agentID string) <-chan struct{} {
	waiters.Lock()
	defer waiters.Unlock()
	c := waiters.ch[agentID]
	if c == nil {
		c = make(chan struct{})
		waiters.ch[agentID] = c
	}
	return c
}

// Notify releases everyone who waits for this agent.
func (p *Pipeline) Notify(agentID string) {
	waiters.Lock()
	defer waiters.Unlock()
	if c := waiters.ch[agentID]; c != nil {
		close(c)
		delete(waiters.ch, agentID)
	}
}
