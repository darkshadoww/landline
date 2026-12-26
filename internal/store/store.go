// Package store is Landline's durable state: events, batches, agents and a debug log.
// Everything is saved before it is acted on, so a crash never loses an event.
package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

type Store struct {
	DB           *sql.DB
	path         string     // the database file; Size reads it
	mu           sync.Mutex // guards compound read-then-write operations (batches, sends, oauth, chat modes)
	logs         atomic.Int64
	tokenPuts    atomic.Int64
	chatModesVer atomic.Int64
	// WriteErrors counts writes that failed (disk full, locked file). Status and doctor show it.
	WriteErrors atomic.Int64
}

// SchemaVersion is stored in PRAGMA user_version. A newer file is refused, so an old binary never damages it.
const SchemaVersion = 2

// exec runs a write and never drops its error silently: it is counted and printed to the daemon log.
func (s *Store) exec(q string, args ...any) (sql.Result, error) {
	res, err := s.DB.Exec(q, args...)
	if err != nil {
		s.WriteErrors.Add(1)
		toks := strings.Fields(q)
		if len(toks) > 3 {
			toks = toks[:3]
		}
		fmt.Fprintf(os.Stderr, "landline: database write failed: %v (%s)\n", err, strings.Join(toks, " "))
	}
	return res, err
}

// Home is the data folder. LANDLINE_HOME overrides it, which gives tests a clean slate.
func Home() string {
	if h := os.Getenv("LANDLINE_HOME"); h != "" {
		return h
	}
	u, _ := os.UserHomeDir()
	return filepath.Join(u, "Library", "Application Support", "Landline")
}

const schema = `
CREATE TABLE IF NOT EXISTS events(
  seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT UNIQUE, idem TEXT UNIQUE,
  source TEXT, kind TEXT, bucket TEXT, conversation TEXT, actor TEXT, actor_name TEXT,
  subject TEXT, text TEXT, meta TEXT, at TEXT, created_at TEXT);
CREATE TABLE IF NOT EXISTS agents(
  id TEXT PRIMARY KEY, kind TEXT, name TEXT, token_hash TEXT, scopes TEXT, config TEXT, created_at TEXT);
CREATE TABLE IF NOT EXISTS batches(
  id TEXT PRIMARY KEY, agent_id TEXT, key TEXT, mode TEXT, state TEXT, opened_at TEXT, last_event_at TEXT,
  delivered_at TEXT, acked_at TEXT, outcome TEXT, note TEXT, attempts INTEGER DEFAULT 0, last_error TEXT, next_try TEXT,
  gated_at TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS batch_events(batch_id TEXT, seq INTEGER, PRIMARY KEY(batch_id,seq));
CREATE TABLE IF NOT EXISTS kv(k TEXT PRIMARY KEY, v TEXT);
CREATE TABLE IF NOT EXISTS log(id INTEGER PRIMARY KEY AUTOINCREMENT, at TEXT, level TEXT, area TEXT, msg TEXT, data TEXT);
CREATE INDEX IF NOT EXISTS batches_state ON batches(state);
CREATE TABLE IF NOT EXISTS oauth_clients(id TEXT PRIMARY KEY, name TEXT, redirect_uris TEXT, created_at TEXT);
CREATE TABLE IF NOT EXISTS oauth_tokens(hash TEXT PRIMARY KEY, kind TEXT, agent_id TEXT, client_id TEXT, scopes TEXT, expires_at TEXT, data TEXT);
CREATE TABLE IF NOT EXISTS sends(id TEXT PRIMARY KEY, agent_id TEXT, idem TEXT, channel TEXT, recipient TEXT, preview TEXT, state TEXT, detail TEXT,
  external_id TEXT, created_at TEXT, updated_at TEXT, UNIQUE(agent_id,idem));
CREATE INDEX IF NOT EXISTS events_conv ON events(source,conversation);
CREATE INDEX IF NOT EXISTS idx_batch_events_seq ON batch_events(seq);
CREATE INDEX IF NOT EXISTS idx_events_created_at ON events(created_at);
CREATE INDEX IF NOT EXISTS idx_events_source_at ON events(source, at);
CREATE INDEX IF NOT EXISTS idx_sends_agent_created ON sends(agent_id, created_at);
CREATE INDEX IF NOT EXISTS idx_oauth_tokens_expires ON oauth_tokens(expires_at);
CREATE TABLE IF NOT EXISTS event_acks(agent_id TEXT, seq INTEGER, outcome TEXT, note TEXT, at TEXT, PRIMARY KEY(agent_id,seq));
CREATE TABLE IF NOT EXISTS archive_log(id INTEGER PRIMARY KEY AUTOINCREMENT, agent_id TEXT, seq INTEGER, account TEXT, message_id TEXT, at TEXT, result TEXT,
  UNIQUE(account,message_id));
CREATE TABLE IF NOT EXISTS queued_alerts(
  id TEXT PRIMARY KEY, agent_id TEXT NOT NULL DEFAULT '', title TEXT NOT NULL, message TEXT NOT NULL,
  priority TEXT NOT NULL DEFAULT 'default', click_url TEXT NOT NULL DEFAULT '', harness TEXT NOT NULL DEFAULT '',
  thread_id TEXT NOT NULL DEFAULT '', case_id TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT 'quiet_hours',
  deliver_at TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'queued', attempts INTEGER NOT NULL DEFAULT 0,
  next_try TEXT NOT NULL DEFAULT '', last_error TEXT NOT NULL DEFAULT '', channels TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL, sent_at TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS idx_queued_alerts_state_deliver ON queued_alerts(state, deliver_at);
`

func Open() (*Store, error) {
	if err := os.MkdirAll(Home(), 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(Home(), "landline.db")
	// auto_vacuum comes first: on a new file it must be set before the first table exists.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=auto_vacuum(2)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var version int
	db.QueryRow("PRAGMA user_version").Scan(&version)
	if version > SchemaVersion {
		db.Close()
		return nil, fmt.Errorf("the data in %s was written by a newer Landline (schema %d, this program knows %d). Update Landline", Home(), version, SchemaVersion)
	}
	var check string
	if err := db.QueryRow("PRAGMA quick_check").Scan(&check); err != nil || check != "ok" {
		db.Close()
		return nil, fmt.Errorf("the database file is damaged (%s %v). Move %s away and run setup again; events since the damage are lost", check, err, filepath.Join(Home(), "landline.db"))
	}
	vacuumNote := incrementalVacuum(db, path)
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	// Columns added after the first release. "duplicate column" means it is already there.
	for _, alter := range []string{
		"ALTER TABLE sends ADD COLUMN body_hash TEXT DEFAULT ''",
		"ALTER TABLE oauth_tokens ADD COLUMN family TEXT DEFAULT ''",
		"ALTER TABLE archive_log ADD COLUMN reason TEXT DEFAULT ''",
		"ALTER TABLE batches ADD COLUMN gated_at TEXT NOT NULL DEFAULT ''",
	} {
		if _, err := db.Exec(alter); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return nil, err
		}
	}
	db.Exec(fmt.Sprintf("PRAGMA user_version=%d", SchemaVersion))
	os.Chmod(path, 0o600)
	s := &Store{DB: db, path: path}
	if vacuumNote != "" {
		s.Log("warn", "store", vacuumNote, map[string]any{"bytes": s.Size()})
	}
	return s, nil
}

// Stamp formats a time with a fixed width, so timestamps compare correctly as strings.
const stampFmt = "2006-01-02T15:04:05.000000000Z"

func Stamp(t time.Time) string { return t.UTC().Format(stampFmt) }
func Now() string              { return Stamp(time.Now()) }

func Hash(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// ---- key/value ----

func (s *Store) Get(k string) string {
	var v string
	s.DB.QueryRow("SELECT v FROM kv WHERE k=?", k).Scan(&v)
	return v
}
func (s *Store) Set(k, v string) {
	s.exec("INSERT INTO kv(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v", k, v)
	if k == "chats.modes" || k == "chats.muted" || k == "chats.big_group_limit" {
		s.chatModesVer.Add(1)
	}
}
func (s *Store) GetJSON(k string, out any) bool {
	v := s.Get(k)
	return v != "" && json.Unmarshal([]byte(v), out) == nil
}
func (s *Store) SetJSON(k string, v any) { b, _ := json.Marshal(v); s.Set(k, string(b)) }

// ChatModesVersion returns a monotonically increasing counter bumped on any change to chat mode settings.
func (s *Store) ChatModesVersion() int64 { return s.chatModesVer.Load() }

// ChatModes returns the 3-state mode map ("all", "mention_or_reply", "muted") keyed by "source|conversation".
// Legacy kv["chats.muted"] entries are merged for backward compatibility (true -> "muted", false -> "all"),
// with kv["chats.modes"] taking precedence.
func (s *Store) ChatModes() map[string]string {
	out := map[string]string{}
	muted := map[string]bool{}
	if s.GetJSON("chats.muted", &muted) {
		for k, off := range muted {
			if off {
				out[k] = "muted"
			} else {
				out[k] = "all"
			}
		}
	}
	modes := map[string]string{}
	if s.GetJSON("chats.modes", &modes) {
		for k, m := range modes {
			switch m {
			case "all", "mention_or_reply", "muted":
				out[k] = m
			}
		}
	}
	return out
}

// SetChatMode sets the mode for one chat ("all", "mention_or_reply", "muted", or "" to clear the override).
func (s *Store) SetChatMode(id, mode string) {
	if id == "" {
		return
	}
	switch mode {
	case "", "all", "mention_or_reply", "muted":
	default:
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	modes := map[string]string{}
	s.GetJSON("chats.modes", &modes)
	if mode == "" {
		delete(modes, id)
	} else {
		modes[id] = mode
	}
	s.SetJSON("chats.modes", modes)
	// Keep legacy chats.muted in sync so older callers see consistent state.
	muted := map[string]bool{}
	if s.GetJSON("chats.muted", &muted) {
		if mode == "" {
			delete(muted, id)
		} else {
			muted[id] = (mode == "muted")
		}
		s.SetJSON("chats.muted", muted)
	}
}

// ---- debug log ----

// Log writes one line to the debug log. Never pass message bodies or secrets.
func (s *Store) Log(level, area, msg string, data any) {
	d := ""
	if data != nil {
		b, _ := json.Marshal(data)
		d = string(b)
	}
	s.exec("INSERT INTO log(at,level,area,msg,data) VALUES(?,?,?,?,?)", Now(), level, area, msg, d)
	if s.logs.Add(1)%500 == 0 { // prune now and then, not on every line
		s.exec("DELETE FROM log WHERE id < (SELECT MAX(id) FROM log) - 5000")
	}
}

type LogRow struct {
	ID    int64  `json:"id"`
	At    string `json:"at"`
	Level string `json:"level"`
	Area  string `json:"area"`
	Msg   string `json:"msg"`
	Data  string `json:"data"`
}

func (s *Store) Logs(afterID int64, limit int, level string) []LogRow {
	q, args := "SELECT id,at,level,area,msg,data FROM log WHERE id>?", []any{afterID}
	if level != "" {
		q += " AND level=?"
		args = append(args, level)
	}
	q += " ORDER BY id DESC LIMIT ?"
	rows, err := s.DB.Query(q, append(args, limit)...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "landline: Logs query failed: %v\n", err)
		return nil
	}
	defer rows.Close()
	out := []LogRow{}
	for rows.Next() {
		var r LogRow
		if err := rows.Scan(&r.ID, &r.At, &r.Level, &r.Area, &r.Msg, &r.Data); err != nil {
			fmt.Fprintf(os.Stderr, "landline: Logs scan failed: %v\n", err)
			continue
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "landline: Logs iteration failed: %v\n", err)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// ---- events ----

type Event struct {
	Seq          int64             `json:"seq"`
	ID           string            `json:"id"`
	Idem         string            `json:"idempotency_key,omitempty"`
	Source       string            `json:"source"`
	Kind         string            `json:"kind"`
	Bucket       string            `json:"bucket"`
	Conversation string            `json:"conversation"`
	Actor        string            `json:"actor"`
	ActorName    string            `json:"actor_name,omitempty"`
	Subject      string            `json:"subject,omitempty"`
	Text         string            `json:"text,omitempty"`
	Meta         map[string]string `json:"meta,omitempty"`
	At           string            `json:"at"`
}

// InsertEvent saves an event. It returns false when the idempotency key was seen before.
func (s *Store) InsertEvent(e *Event) (bool, error) {
	meta, _ := json.Marshal(e.Meta)
	res, err := s.exec(`INSERT OR IGNORE INTO events(id,idem,source,kind,bucket,conversation,actor,actor_name,subject,text,meta,at,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, e.ID, e.Idem, e.Source, e.Kind, e.Bucket, e.Conversation, e.Actor, e.ActorName, e.Subject, e.Text, string(meta), e.At, Now())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 { // seen before: give the caller the original id and seq
		s.DB.QueryRow("SELECT id,seq,bucket FROM events WHERE idem=?", e.Idem).Scan(&e.ID, &e.Seq, &e.Bucket)
		return false, nil
	}
	e.Seq, _ = res.LastInsertId()
	return true, nil
}

const evCols = "seq,id,source,kind,bucket,conversation,actor,actor_name,subject,text,meta,at"

func scanEvents(rows *sql.Rows) []Event {
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		var meta string
		if err := rows.Scan(&e.Seq, &e.ID, &e.Source, &e.Kind, &e.Bucket, &e.Conversation, &e.Actor, &e.ActorName, &e.Subject, &e.Text, &meta, &e.At); err != nil {
			fmt.Fprintf(os.Stderr, "landline: scanEvents scan failed: %v\n", err)
			continue
		}
		json.Unmarshal([]byte(meta), &e.Meta)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "landline: scanEvents iteration failed: %v\n", err)
	}
	return out
}

// EventsBySeqs loads events for the given sequence numbers in chunked IN (...) queries.
func (s *Store) EventsBySeqs(seqs []int64) map[int64]Event {
	out := make(map[int64]Event, len(seqs))
	if len(seqs) == 0 {
		return out
	}
	seen := make(map[int64]struct{}, len(seqs))
	uniq := make([]int64, 0, len(seqs))
	for _, seq := range seqs {
		if _, ok := seen[seq]; !ok {
			seen[seq] = struct{}{}
			uniq = append(uniq, seq)
		}
	}
	const chunk = 500
	for start := 0; start < len(uniq); start += chunk {
		end := start + chunk
		if end > len(uniq) {
			end = len(uniq)
		}
		part := uniq[start:end]
		args := make([]any, len(part))
		for i, seq := range part {
			args[i] = seq
		}
		in := strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")
		rows, err := s.DB.Query("SELECT "+evCols+" FROM events WHERE seq IN ("+in+")", args...)
		if err != nil {
			fmt.Fprintf(os.Stderr, "landline: EventsBySeqs query failed: %v\n", err)
			continue
		}
		for _, e := range scanEvents(rows) {
			out[e.Seq] = e
		}
	}
	return out
}

// Filter narrows an event query inside the SQL statement, so a page is never short because rows were
// removed after the read.
type Filter struct {
	OnlySources   []string // when not nil: only these sources (an empty list matches nothing)
	NotSources    []string // never these sources
	Sources       []string // the caller's own optional choice of sources
	Since, Before string   // optional bounds on the time the event was saved (Stamp format)
}

func (f Filter) sql() (string, []any) {
	q, args := "", []any{}
	in := func(col, op string, vals []string) {
		q += " AND " + col + " " + op + " (" + strings.TrimSuffix(strings.Repeat("?,", len(vals)), ",") + ")"
		for _, v := range vals {
			args = append(args, v)
		}
	}
	if f.OnlySources != nil {
		in("source", "IN", f.OnlySources)
	}
	if len(f.NotSources) > 0 {
		in("source", "NOT IN", f.NotSources)
	}
	if len(f.Sources) > 0 {
		in("source", "IN", f.Sources)
	}
	if f.Since != "" {
		q += " AND created_at>=?"
		args = append(args, f.Since)
	}
	if f.Before != "" {
		q += " AND created_at<?"
		args = append(args, f.Before)
	}
	return q, args
}

// page runs a query for limit+1 rows and reports whether more rows exist than the limit.
func (s *Store) page(q string, args []any, limit int) ([]Event, bool) {
	rows, err := s.DB.Query(q, append(args, limit+1)...)
	if err != nil {
		return []Event{}, false
	}
	out := scanEvents(rows)
	if len(out) > limit {
		return out[:limit], true
	}
	return out, false
}

// EventsPage lists events after a cursor, oldest first. The filter is applied in SQL: a page holds limit
// rows whenever that many allowed rows exist. more reports that further rows exist.
func (s *Store) EventsPage(cursor int64, limit int, f Filter) (events []Event, more bool) {
	fq, fargs := f.sql()
	return s.page("SELECT "+evCols+" FROM events WHERE seq>?"+fq+" ORDER BY seq LIMIT ?", append([]any{cursor}, fargs...), limit)
}

// SearchPage finds events by words in the text, subject or sender, newest first, with the filter in SQL.
func (s *Store) SearchPage(query string, limit int, f Filter) (events []Event, more bool) {
	like := "%" + strings.ToLower(query) + "%"
	fq, fargs := f.sql()
	return s.page("SELECT "+evCols+" FROM events WHERE (lower(text) LIKE ? OR lower(subject) LIKE ? OR lower(actor) LIKE ? OR lower(actor_name) LIKE ?)"+fq+" ORDER BY seq DESC LIMIT ?",
		append([]any{like, like, like, like}, fargs...), limit)
}

// EventsSince lists events after a cursor, oldest first.
func (s *Store) EventsSince(cursor int64, limit int) []Event {
	out, _ := s.EventsPage(cursor, limit, Filter{})
	return out
}

// RecentIncomingBySource returns up to limit newest incoming (non-echo, non-sent, non-reaction) events
// for a single source, newest first.
func (s *Store) RecentIncomingBySource(source string, limit int) []Event {
	if limit <= 0 || source == "" {
		return []Event{}
	}
	rows, err := s.DB.Query(
		"SELECT "+evCols+" FROM events WHERE source=? AND bucket<>'echo' AND kind<>'sent' AND kind<>'reaction' ORDER BY seq DESC LIMIT ?",
		source, limit,
	)
	if err != nil {
		return []Event{}
	}
	return scanEvents(rows)
}

func (s *Store) SearchEvents(query string, limit int) []Event {
	out, _ := s.SearchPage(query, limit, Filter{})
	return out
}

// EventSeq finds the seq of an event by its id. 0 means there is no such event.
func (s *Store) EventSeq(id string) int64 {
	var seq int64
	s.DB.QueryRow("SELECT seq FROM events WHERE id=?", id).Scan(&seq)
	return seq
}

// ---- per-event acknowledgements ----

type EventAck struct {
	Seq     int64  `json:"seq"`
	Outcome string `json:"outcome"`
	Note    string `json:"note,omitempty"`
	At      string `json:"at"`
}

// AckEvent records an agent's outcome for one event. A repeat replaces the earlier outcome.
func (s *Store) AckEvent(agentID string, seq int64, outcome, note string) error {
	_, err := s.exec(`INSERT INTO event_acks(agent_id,seq,outcome,note,at) VALUES(?,?,?,?,?)
		ON CONFLICT(agent_id,seq) DO UPDATE SET outcome=excluded.outcome, note=excluded.note, at=excluded.at`, agentID, seq, outcome, note, Now())
	return err
}

// BatchAcks returns the per-event acknowledgements of one agent for the events of a batch, by seq.
func (s *Store) BatchAcks(agentID, batchID string) map[int64]EventAck {
	out := map[int64]EventAck{}
	rows, err := s.DB.Query("SELECT seq,outcome,COALESCE(note,''),at FROM event_acks WHERE agent_id=? AND seq IN (SELECT seq FROM batch_events WHERE batch_id=?)", agentID, batchID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "landline: BatchAcks query failed: %v\n", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var a EventAck
		if err := rows.Scan(&a.Seq, &a.Outcome, &a.Note, &a.At); err != nil {
			fmt.Fprintf(os.Stderr, "landline: BatchAcks scan failed: %v\n", err)
			continue
		}
		out[a.Seq] = a
	}
	if err := rows.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "landline: BatchAcks iteration failed: %v\n", err)
	}
	return out
}

// BatchesWithEvent lists the batches of one agent that hold an event.
func (s *Store) BatchesWithEvent(agentID string, seq int64) []Batch {
	return s.batchesWhere("WHERE agent_id=? AND id IN (SELECT batch_id FROM batch_events WHERE seq=?) ORDER BY opened_at", agentID, seq)
}

func (s *Store) BatchEvents(batchID string) []Event {
	rows, err := s.DB.Query("SELECT "+evCols+" FROM events WHERE seq IN (SELECT seq FROM batch_events WHERE batch_id=?) ORDER BY seq", batchID)
	if err != nil {
		return nil
	}
	return scanEvents(rows)
}

func (s *Store) MaxSeq() int64 {
	var n sql.NullInt64
	s.DB.QueryRow("SELECT MAX(seq) FROM events").Scan(&n)
	return n.Int64
}

// ---- agents ----

type Agent struct {
	ID     string            `json:"id"`
	Kind   string            `json:"kind"`
	Name   string            `json:"name"`
	Scopes string            `json:"scopes"`
	Config map[string]string `json:"config"`
}

func (s *Store) SaveAgent(a Agent, tokenHash string) {
	cfg, _ := json.Marshal(a.Config)
	if tokenHash == "" {
		s.exec("UPDATE agents SET kind=?,name=?,scopes=?,config=? WHERE id=?", a.Kind, a.Name, a.Scopes, string(cfg), a.ID)
		return
	}
	s.exec(`INSERT INTO agents(id,kind,name,token_hash,scopes,config,created_at) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET kind=excluded.kind,name=excluded.name,token_hash=excluded.token_hash,scopes=excluded.scopes,config=excluded.config`,
		a.ID, a.Kind, a.Name, tokenHash, a.Scopes, string(cfg), Now())
}

func (s *Store) agentsWhere(where string, args ...any) []Agent {
	rows, err := s.DB.Query("SELECT id,kind,name,scopes,config FROM agents "+where, args...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "landline: agentsWhere query failed: %v\n", err)
		return nil
	}
	defer rows.Close()
	out := []Agent{}
	for rows.Next() {
		var a Agent
		var cfg string
		if err := rows.Scan(&a.ID, &a.Kind, &a.Name, &a.Scopes, &cfg); err != nil {
			fmt.Fprintf(os.Stderr, "landline: agentsWhere scan failed: %v\n", err)
			continue
		}
		json.Unmarshal([]byte(cfg), &a.Config)
		if a.Config == nil {
			a.Config = map[string]string{}
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "landline: agentsWhere iteration failed: %v\n", err)
	}
	return out
}
func (s *Store) Agents() []Agent { return s.agentsWhere("ORDER BY created_at") }
func (s *Store) Agent(id string) *Agent {
	if a := s.agentsWhere("WHERE id=?", id); len(a) == 1 {
		return &a[0]
	}
	return nil
}
func (s *Store) AgentByToken(token string) *Agent {
	if token == "" {
		return nil
	}
	if a := s.agentsWhere("WHERE token_hash=?", Hash(token)); len(a) == 1 {
		return &a[0]
	}
	// OAuth access tokens: short-lived, one row per token.
	var id, scopes string
	s.DB.QueryRow("SELECT agent_id,scopes FROM oauth_tokens WHERE hash=? AND kind='access' AND expires_at>?", Hash(token), Now()).Scan(&id, &scopes)
	if id == "" {
		return nil
	}
	a := s.Agent(id)
	if a != nil { // a token never carries more than it was issued with, and never more than the agent holds now
		a.Scopes = Intersect(scopes, a.Scopes)
	}
	return a
}
func (s *Store) DeleteAgent(id string) {
	s.exec("DELETE FROM agents WHERE id=?", id)
	s.exec("DELETE FROM oauth_tokens WHERE agent_id=?", id)
}

// ---- batches ----

type Batch struct {
	ID          string `json:"id"`
	AgentID     string `json:"agent_id"`
	Key         string `json:"key"`
	Mode        string `json:"mode"`
	State       string `json:"state"`
	OpenedAt    string `json:"opened_at"`
	LastEventAt string `json:"last_event_at"`
	DeliveredAt string `json:"delivered_at"`
	AckedAt     string `json:"acked_at"`
	GatedAt     string `json:"gated_at"`
	Outcome     string `json:"outcome"`
	Note        string `json:"note"`
	LastError   string `json:"last_error"`
	NextTry     string `json:"next_try"`
	Attempts    int    `json:"attempts"`
	Count       int    `json:"count"`
}

const batchCols = "id,agent_id,key,mode,state,opened_at,last_event_at,COALESCE(delivered_at,''),COALESCE(acked_at,''),COALESCE(gated_at,''),COALESCE(outcome,''),COALESCE(note,''),COALESCE(last_error,''),COALESCE(next_try,''),attempts,(SELECT COUNT(*) FROM batch_events WHERE batch_id=batches.id)"

var allowedBatchCols = map[string]bool{
	"mode":          true,
	"state":         true,
	"opened_at":     true,
	"last_event_at": true,
	"delivered_at":  true,
	"acked_at":      true,
	"gated_at":      true,
	"outcome":       true,
	"note":          true,
	"attempts":      true,
	"last_error":    true,
	"next_try":      true,
}

func (s *Store) batchesWhere(where string, args ...any) []Batch {
	rows, err := s.DB.Query("SELECT "+batchCols+" FROM batches "+where, args...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "landline: batchesWhere query failed: %v\n", err)
		return nil
	}
	defer rows.Close()
	out := []Batch{}
	for rows.Next() {
		var b Batch
		if err := rows.Scan(&b.ID, &b.AgentID, &b.Key, &b.Mode, &b.State, &b.OpenedAt, &b.LastEventAt, &b.DeliveredAt, &b.AckedAt, &b.GatedAt, &b.Outcome, &b.Note, &b.LastError, &b.NextTry, &b.Attempts, &b.Count); err != nil {
			fmt.Fprintf(os.Stderr, "landline: batchesWhere scan failed: %v\n", err)
			continue
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "landline: batchesWhere iteration failed: %v\n", err)
	}
	return out
}
func (s *Store) BatchesInState(states ...string) []Batch {
	q, args := "WHERE state IN (", []any{}
	for i, st := range states {
		if i > 0 {
			q += ","
		}
		q += "?"
		args = append(args, st)
	}
	return s.batchesWhere(q+") ORDER BY opened_at", args...)
}
func (s *Store) RecentBatches(limit int) []Batch {
	return s.batchesWhere("ORDER BY opened_at DESC LIMIT ?", limit)
}
func (s *Store) Batch(id string) *Batch {
	if b := s.batchesWhere("WHERE id=?", id); len(b) == 1 {
		return &b[0]
	}
	return nil
}

// AddToBatch puts an event in the open batch for (agent, key), or opens one.
func (s *Store) AddToBatch(agentID, key, mode, newID string, seq int64) string {
	return s.AddToBatchMax(agentID, key, mode, newID, seq, 0)
}

// AddToBatchMax is AddToBatch with a size limit for a batch that waits for a later delivery. With no open
// batch, a batch that is ready but must wait (next_try is in the future) takes the event while it holds
// fewer than maxCount events (0 = no limit). So events that arrive during a wait reach the agent in one wake.
func (s *Store) AddToBatchMax(agentID, key, mode, newID string, seq int64, maxCount int) string {
	s.mu.Lock() // two publishes at the same moment must not open two batches for one conversation
	defer s.mu.Unlock()
	var id string
	s.DB.QueryRow("SELECT id FROM batches WHERE agent_id=? AND key=? AND mode=? AND state='open'", agentID, key, mode).Scan(&id)
	if id == "" {
		s.DB.QueryRow(`SELECT id FROM batches WHERE agent_id=? AND key=? AND mode=? AND state='ready' AND COALESCE(next_try,'')>?
			AND (?<=0 OR (SELECT COUNT(*) FROM batch_events WHERE batch_id=batches.id)<?) ORDER BY opened_at LIMIT 1`,
			agentID, key, mode, Now(), maxCount, maxCount).Scan(&id)
	}
	if id == "" {
		id = newID
		s.exec("INSERT INTO batches(id,agent_id,key,mode,state,opened_at,last_event_at) VALUES(?,?,?,?,'open',?,?)", id, agentID, key, mode, Now(), Now())
	}
	s.exec("INSERT OR IGNORE INTO batch_events(batch_id,seq) VALUES(?,?)", id, seq)
	s.exec("UPDATE batches SET last_event_at=? WHERE id=?", Now(), id)
	return id
}

// MarkOpenBatchesReady atomically moves due open batches to state='ready' under s.mu so AddToBatchMax
// can never attach an event to a batch that is concurrently transitioning to ready.
// An optional maxCount closes open batches that have already reached maxCount events.
func (s *Store) MarkOpenBatchesReady(quiet, maxWait time.Duration, maxCount ...int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	qCut := Stamp(now.Add(-quiet))
	wCut := Stamp(now.Add(-maxWait))
	mc := 0
	if len(maxCount) > 0 {
		mc = maxCount[0]
	}
	var res sql.Result
	var err error
	if mc > 0 {
		res, err = s.exec(`UPDATE batches SET state='ready' WHERE state='open' AND (last_event_at<=? OR opened_at<=? OR (SELECT COUNT(*) FROM batch_events WHERE batch_id=batches.id)>=?)`, qCut, wCut, mc)
	} else {
		res, err = s.exec(`UPDATE batches SET state='ready' WHERE state='open' AND (last_event_at<=? OR opened_at<=?)`, qCut, wCut)
	}
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return int(n)
}

// ExpireWaiting closes batches that wait for an agent that checks by itself and did not read them: the ones
// older than maxAge, and the oldest ones above keep for each agent. Such an agent can be away for weeks, and
// without a limit its list grows by one batch for each conversation. The events stay saved. It returns the count.
func (s *Store) ExpireWaiting(maxAge time.Duration, keep int) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.exec(`UPDATE batches SET state='skipped', acked_at=?, outcome='expired', note='the agent did not read it in time; the messages stay saved'
		WHERE state='waiting' AND (COALESCE(delivered_at,opened_at)<? OR id IN (
			SELECT id FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY agent_id ORDER BY COALESCE(delivered_at,opened_at) DESC) AS n FROM batches WHERE state='waiting') WHERE n>?))`,
		Now(), Stamp(time.Now().Add(-maxAge)), keep)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return n
}

// Unfinished counts the batches of an agent that are not handled yet and not in flight.
func (s *Store) Unfinished(agentID string) (n int) {
	s.DB.QueryRow("SELECT COUNT(*) FROM batches WHERE agent_id=? AND state IN ('open','ready','waiting','delivered','stalled')", agentID).Scan(&n)
	return
}

// ClearBatches closes every batch of an agent that is not handled yet, on the user's request. A batch that is
// being delivered at this moment is left alone. The events stay saved. It returns the count.
func (s *Store) ClearBatches(agentID string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.exec(`UPDATE batches SET state='acked', acked_at=?, outcome='no_action', note='cleared by the user'
		WHERE agent_id=? AND state IN ('open','ready','waiting','delivered','stalled')`, Now(), agentID)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return n
}

// batchSetClause validates columns against allowedBatchCols and builds a deterministic SET clause.
func batchSetClause(set map[string]any, skipState bool) ([]string, []any, error) {
	keys := make([]string, 0, len(set))
	for k := range set {
		if skipState && k == "state" {
			continue
		}
		if !allowedBatchCols[k] {
			return nil, nil, fmt.Errorf("disallowed batch column %q", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	cols := make([]string, 0, len(keys))
	args := make([]any, 0, len(keys))
	for _, k := range keys {
		cols = append(cols, k+"=?")
		args = append(args, set[k])
	}
	return cols, args, nil
}

// TransitionBatch atomically moves a batch from one of the expected `from` states to `to` while
// applying additional column updates in `set` (validated against allowedBatchCols).
func (s *Store) TransitionBatch(id string, from []string, to string, set map[string]any) bool {
	if id == "" || to == "" || len(from) == 0 {
		return false
	}
	extraCols, extraArgs, err := batchSetClause(set, true)
	if err != nil {
		s.WriteErrors.Add(1)
		fmt.Fprintf(os.Stderr, "landline: TransitionBatch rejected: %v\n", err)
		return false
	}
	cols := append([]string{"state=?"}, extraCols...)
	args := make([]any, 0, 1+len(extraArgs)+1+len(from))
	args = append(args, to)
	args = append(args, extraArgs...)
	args = append(args, id)
	in := make([]string, len(from))
	for i, st := range from {
		in[i] = "?"
		args = append(args, st)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.exec("UPDATE batches SET "+strings.Join(cols, ",")+" WHERE id=? AND state IN ("+strings.Join(in, ",")+")", args...)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

func (s *Store) UpdateBatch(id string, set map[string]any) {
	cols, args, err := batchSetClause(set, false)
	if err != nil || len(cols) == 0 {
		if err != nil {
			s.WriteErrors.Add(1)
			fmt.Fprintf(os.Stderr, "landline: UpdateBatch rejected: %v\n", err)
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.exec("UPDATE batches SET "+strings.Join(cols, ",")+" WHERE id=?", append(args, id)...)
}

// SetBatchIf changes a batch only while it is still in the expected state. It reports whether it did.
// The delivery loop uses it so that it can never overwrite an acknowledgement that arrived in the meantime.
func (s *Store) SetBatchIf(id, fromState string, set map[string]any) bool {
	cols, args, err := batchSetClause(set, false)
	if err != nil || len(cols) == 0 {
		if err != nil {
			s.WriteErrors.Add(1)
			fmt.Fprintf(os.Stderr, "landline: SetBatchIf rejected: %v\n", err)
		}
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.exec("UPDATE batches SET "+strings.Join(cols, ",")+" WHERE id=? AND state=?", append(args, id, fromState)...)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// Intersect returns the scopes present in both lists.
func Intersect(a, b string) string {
	out := []string{}
	for _, x := range strings.Fields(a) {
		if strings.Contains(" "+b+" ", " "+x+" ") {
			out = append(out, x)
		}
	}
	return strings.Join(out, " ")
}

// Counts returns simple totals for status output.
func (s *Store) Counts() map[string]int {
	out := map[string]int{}
	rows, err := s.DB.Query("SELECT state,COUNT(*) FROM batches GROUP BY state")
	if err != nil {
		fmt.Fprintf(os.Stderr, "landline: Counts query failed: %v\n", err)
	} else {
		for rows.Next() {
			var k string
			var n int
			if err := rows.Scan(&k, &n); err != nil {
				fmt.Fprintf(os.Stderr, "landline: Counts scan failed: %v\n", err)
				continue
			}
			out["batches_"+k] = n
		}
		if err := rows.Err(); err != nil {
			fmt.Fprintf(os.Stderr, "landline: Counts iteration failed: %v\n", err)
		}
		rows.Close()
	}
	var n int
	s.DB.QueryRow("SELECT COUNT(*) FROM events").Scan(&n)
	out["events"] = n
	return out
}

// ConversationEvents returns saved events of one conversation, oldest first. Used for sources with no history store of their own.
func (s *Store) ConversationEvents(source, conversation string, limit int) []Event {
	rows, err := s.DB.Query("SELECT "+evCols+" FROM (SELECT * FROM events WHERE source=? AND conversation=? ORDER BY seq DESC LIMIT ?) ORDER BY seq", source, conversation, limit)
	if err != nil {
		return nil
	}
	return scanEvents(rows)
}

// SeenActor reports whether an earlier event from this actor exists.
func (s *Store) SeenActor(actor string) bool {
	var n int
	s.DB.QueryRow("SELECT COUNT(*) FROM (SELECT 1 FROM events WHERE actor=? LIMIT 1)", actor).Scan(&n)
	return n > 0
}

// PendingBatches lists batches an agent has not acknowledged yet. Polling agents use it.
func (s *Store) PendingBatches(agentID string) []Batch {
	return s.batchesWhere("WHERE agent_id=? AND state IN ('waiting','delivered','stalled') ORDER BY opened_at LIMIT 50", agentID)
}

// ---- OAuth ----

type OAuthClient struct {
	ID, Name     string
	RedirectURIs []string
}

func (s *Store) SaveClient(c OAuthClient) {
	b, _ := json.Marshal(c.RedirectURIs)
	s.exec("INSERT INTO oauth_clients(id,name,redirect_uris,created_at) VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name, redirect_uris=excluded.redirect_uris", c.ID, c.Name, string(b), Now())
}
func (s *Store) Client(id string) *OAuthClient {
	c := OAuthClient{ID: id}
	var uris string
	if s.DB.QueryRow("SELECT name,redirect_uris FROM oauth_clients WHERE id=?", id).Scan(&c.Name, &uris) != nil {
		return nil
	}
	json.Unmarshal([]byte(uris), &c.RedirectURIs)
	return &c
}

type OAuthToken struct{ Kind, AgentID, ClientID, Scopes, Data, Family string }

func (s *Store) maybePruneTokens() {
	if s.tokenPuts.Add(1)%100 == 0 {
		s.exec("DELETE FROM oauth_tokens WHERE expires_at<?", Now())
	}
}

// PutToken stores the hash of a code or token. The value itself is never saved.
func (s *Store) PutToken(value string, t OAuthToken, ttl time.Duration) {
	s.exec("INSERT OR REPLACE INTO oauth_tokens(hash,kind,agent_id,client_id,scopes,expires_at,data,family) VALUES(?,?,?,?,?,?,?,?)",
		Hash(value), t.Kind, t.AgentID, t.ClientID, t.Scopes, Stamp(time.Now().Add(ttl)), t.Data, t.Family)
	s.maybePruneTokens()
}

// PutTokenIfFamilyActive checks that family has not been revoked and inserts the token atomically
// under s.mu. Returns false without inserting if family is revoked or the write fails.
func (s *Store) PutTokenIfFamilyActive(tok, kind, agentID, clientID, family, scopes, redirectURI, resource, challenge string, exp time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if family != "" && s.familyRevokedLocked(family) {
		return false
	}
	data := ""
	if redirectURI != "" || resource != "" || challenge != "" {
		b, _ := json.Marshal(map[string]string{"redirect": redirectURI, "resource": resource, "challenge": challenge})
		data = string(b)
	}
	_, err := s.exec("INSERT OR REPLACE INTO oauth_tokens(hash,kind,agent_id,client_id,scopes,expires_at,data,family) VALUES(?,?,?,?,?,?,?,?)",
		Hash(tok), kind, agentID, clientID, scopes, Stamp(exp), data, family)
	if err != nil {
		return false
	}
	s.maybePruneTokens()
	return true
}

// TakeToken consumes a single-use code or a rotating refresh token in ONE statement, so two requests at the
// same moment can never both succeed. A used refresh token is kept, marked as used, to detect a replay.
func (s *Store) TakeToken(value, kind string) *OAuthToken {
	t := OAuthToken{Kind: kind}
	q := "DELETE FROM oauth_tokens WHERE hash=? AND kind=? AND expires_at>? RETURNING agent_id,client_id,scopes,COALESCE(data,''),COALESCE(family,'')"
	if kind == "refresh" {
		q = "UPDATE oauth_tokens SET kind='refresh_used' WHERE hash=? AND kind=? AND expires_at>? RETURNING agent_id,client_id,scopes,COALESCE(data,''),COALESCE(family,'')"
	}
	if s.DB.QueryRow(q, Hash(value), kind, Now()).Scan(&t.AgentID, &t.ClientID, &t.Scopes, &t.Data, &t.Family) != nil {
		return nil
	}
	return &t
}

// ReusedRefresh reports the family of a refresh token that was already used. A second use means the token
// leaked, so the caller revokes the whole family.
func (s *Store) ReusedRefresh(value string) (family string, reused bool) {
	err := s.DB.QueryRow("SELECT COALESCE(family,'') FROM oauth_tokens WHERE hash=? AND kind='refresh_used'", Hash(value)).Scan(&family)
	return family, err == nil
}

// RevokeFamily deletes every token that came from one grant and leaves a marker, so a request that was
// already in flight when the leak was seen cannot add a new token to the family afterwards.
func (s *Store) RevokeFamily(family string) {
	if family == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.exec("DELETE FROM oauth_tokens WHERE family=?", family)
	s.exec("INSERT OR REPLACE INTO oauth_tokens(hash,kind,agent_id,client_id,scopes,expires_at,data,family) VALUES(?,?,?,?,?,?,?,?)",
		"revoked:"+family, "revoked", "", "", "", Stamp(time.Now().Add(100*24*time.Hour)), "", "")
}

func (s *Store) familyRevokedLocked(family string) bool {
	var n int
	s.DB.QueryRow("SELECT COUNT(*) FROM oauth_tokens WHERE hash=? AND kind='revoked'", "revoked:"+family).Scan(&n)
	return n > 0
}

// FamilyRevoked reports whether a grant was revoked.
func (s *Store) FamilyRevoked(family string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.familyRevokedLocked(family)
}

// ---- send ledger ----

type Send struct {
	ID         string `json:"id"`
	AgentID    string `json:"agent_id"`
	Idem       string `json:"idempotency_key"`
	Channel    string `json:"channel"`
	Recipient  string `json:"recipient"`
	Preview    string `json:"preview"`
	State      string `json:"state"`
	Detail     string `json:"detail"`
	ExternalID string `json:"external_id"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
}

const sendCols = "id,agent_id,idem,channel,recipient,preview,state,COALESCE(detail,''),COALESCE(external_id,''),created_at,updated_at"

func (s *Store) sendsWhere(where string, args ...any) []Send {
	rows, err := s.DB.Query("SELECT "+sendCols+" FROM sends "+where, args...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "landline: sendsWhere query failed: %v\n", err)
		return nil
	}
	defer rows.Close()
	out := []Send{}
	for rows.Next() {
		var x Send
		if err := rows.Scan(&x.ID, &x.AgentID, &x.Idem, &x.Channel, &x.Recipient, &x.Preview, &x.State, &x.Detail, &x.ExternalID, &x.CreatedAt, &x.UpdatedAt); err != nil {
			fmt.Fprintf(os.Stderr, "landline: sendsWhere scan failed: %v\n", err)
			continue
		}
		out = append(out, x)
	}
	if err := rows.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "landline: sendsWhere iteration failed: %v\n", err)
	}
	return out
}

// NewSend outcomes.
const (
	SendNew       = "new"       // recorded now; the caller may send
	SendDuplicate = "duplicate" // the same key and the same message were seen before; do not send
	SendConflict  = "conflict"  // the same key was used for a different message
)

// NewSend records a send before it is attempted. The insert is atomic: of two calls with the same key at the
// same moment, exactly one gets SendNew. bodyHash covers channel, recipient and the full text.
func (s *Store) NewSend(x Send, bodyHash string) (Send, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x.CreatedAt, x.UpdatedAt, x.State = Now(), Now(), "pending"
	res, err := s.exec(`INSERT INTO sends(id,agent_id,idem,channel,recipient,preview,state,created_at,updated_at,body_hash) VALUES(?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(agent_id,idem) DO NOTHING`, x.ID, x.AgentID, x.Idem, x.Channel, x.Recipient, x.Preview, x.State, x.CreatedAt, x.UpdatedAt, bodyHash)
	if err == nil {
		if n, _ := res.RowsAffected(); n == 1 {
			return x, SendNew
		}
	}
	old := s.sendsWhere("WHERE agent_id=? AND idem=?", x.AgentID, x.Idem)
	if len(old) != 1 {
		return x, SendConflict // the write failed and nothing is recorded: never send without a ledger row
	}
	var oldHash string
	s.DB.QueryRow("SELECT COALESCE(body_hash,'') FROM sends WHERE id=?", old[0].ID).Scan(&oldHash)
	if oldHash != "" && oldHash != bodyHash {
		return old[0], SendConflict
	}
	if old[0].State == "refused" || old[0].State == "failed" { // nothing left this Mac, so the same key may try again
		res, err := s.exec("UPDATE sends SET state='pending', detail='', updated_at=? WHERE id=? AND state IN ('refused','failed')", Now(), old[0].ID)
		if err == nil {
			if n, _ := res.RowsAffected(); n == 1 {
				old[0].State = "pending"
				return old[0], SendNew
			}
		}
	}
	return old[0], SendDuplicate
}
func (s *Store) SetSend(id, state, detail, externalID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.exec("UPDATE sends SET state=?, detail=?, external_id=?, updated_at=? WHERE id=?", state, detail, externalID, Now(), id)
}

// SetSendIf changes a send only while it is still in the expected state. It reports whether it did.
func (s *Store) SetSendIf(id, fromState, state, detail string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.exec("UPDATE sends SET state=?, detail=?, updated_at=? WHERE id=? AND state=?", state, detail, Now(), id, fromState)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// RecoverSendsOnBoot reconciles in-flight sends left behind by a previous process crash:
// handing_over -> uncertain (may have left this Mac, never auto-retry),
// pending -> refused (interrupted before handover, safe for the agent to retry with the same key).
func (s *Store) RecoverSendsOnBoot() (uncertain, refused int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := Now()
	if res, err := s.exec("UPDATE sends SET state='uncertain', detail='interrupted during handover on restart', updated_at=? WHERE state='handing_over'", now); err == nil {
		uncertain, _ = res.RowsAffected()
	}
	if res, err := s.exec("UPDATE sends SET state='refused', detail='interrupted before handover on restart', updated_at=? WHERE state='pending'", now); err == nil {
		refused, _ = res.RowsAffected()
	}
	return uncertain, refused
}
func (s *Store) SendByID(id string) *Send {
	if x := s.sendsWhere("WHERE id=?", id); len(x) == 1 {
		return &x[0]
	}
	return nil
}
func (s *Store) RecentSends(limit int) []Send {
	return s.sendsWhere("ORDER BY created_at DESC LIMIT ?", limit)
}
func (s *Store) SendsSince(agentID string, d time.Duration) int {
	var n int
	s.DB.QueryRow("SELECT COUNT(*) FROM sends WHERE agent_id=? AND created_at>? AND state<>'refused'", agentID, Stamp(time.Now().Add(-d))).Scan(&n)
	return n
}

// Clip shortens a string to at most n bytes without cutting a character in half.
func Clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
