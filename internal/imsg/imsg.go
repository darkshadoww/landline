// Package imsg reads iMessage, SMS and RCS from the Mac's Messages database (read-only) and sends through
// the Messages app. A fresh install starts at the current row: old messages are not imported as events.
package imsg

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

// fixture reports whether this instance reads a fixture Messages database. The override is honored only in
// a test instance (LANDLINE_HOME set), and such an instance never talks to the real Messages app.
func fixture() bool {
	return os.Getenv("LANDLINE_HOME") != "" && os.Getenv("LANDLINE_CHAT_DB") != ""
}

func DBPath() string {
	if fixture() { // a test instance reads a fixture database, never the real one
		return os.Getenv("LANDLINE_CHAT_DB")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Messages", "chat.db")
}

const appleEpoch = 978307200

func appleTime(ns int64) time.Time {
	if ns > 1e12 { // nanoseconds since 2001
		return time.Unix(appleEpoch+ns/1e9, ns%1e9).UTC()
	}
	return time.Unix(appleEpoch+ns, 0).UTC()
}
func toApple(t time.Time) int64 { return (t.Unix() - appleEpoch) * 1e9 }

const cols = `m.ROWID, m.guid, COALESCE(m.text,''), m.attributedBody, m.is_from_me, m.date, COALESCE(m.service,''),
 COALESCE(m.associated_message_type,0), COALESCE(m.item_type,0), COALESCE(h.id,''), COALESCE(c.guid,''), COALESCE(c.chat_identifier,''),
 COALESCE(c.display_name,''), COALESCE(c.style,0), COALESCE(m.cache_has_attachments,0), COALESCE(m.thread_originator_guid,''), COALESCE(m.associated_message_guid,''),
 (SELECT COUNT(*) FROM chat_handle_join hj WHERE hj.chat_id=c.ROWID)`
const from = ` FROM message m LEFT JOIN handle h ON h.ROWID=m.handle_id
 LEFT JOIN chat_message_join j ON j.message_id=m.ROWID LEFT JOIN chat c ON c.ROWID=j.chat_id `

type row struct {
	id         int64
	ev         store.Event
	itemType   int
	originator string
	fromMe     bool
	date       int64  // raw value of message.date
	chat       string // chat guid, "" when the row has no chat
}

// reactionNames maps associated_message_type to a tapback name. 3000-3007 are the same types, removed.
// iOS 18 added 2006 (any emoji) and 2007 (a sticker used as a tapback).
var reactionNames = map[int]string{2000: "love", 2001: "like", 2002: "dislike", 2003: "laugh", 2004: "emphasize", 2005: "question", 2006: "emoji", 2007: "sticker"}

func reactionName(t int) string {
	removed := t >= 3000
	if removed {
		t -= 1000
	}
	n := reactionNames[t]
	if n == "" {
		n = "other"
	}
	if removed {
		return "removed_" + n
	}
	return n
}

// reactionTarget strips the part prefix from associated_message_guid ("p:0/GUID", "bp:GUID").
func reactionTarget(g string) string {
	if i := strings.LastIndex(g, "/"); i >= 0 {
		return g[i+1:]
	}
	if strings.HasPrefix(g, "bp:") {
		return g[3:]
	}
	return g
}

func scan(rows *sql.Rows) ([]row, error) {
	defer rows.Close()
	out := []row{}
	for rows.Next() {
		var r row
		var text, service, handle, chatGUID, chatID, chatName, guid, assocGUID string
		var body []byte
		var fromMe, assoc, style, att, others int
		var date int64
		if err := rows.Scan(&r.id, &guid, &text, &body, &fromMe, &date, &service, &assoc, &r.itemType, &handle, &chatGUID, &chatID, &chatName, &style, &att, &r.originator, &assocGUID, &others); err != nil {
			return nil, err
		}
		r.date, r.chat = date, chatGUID
		if text == "" && len(body) > 0 {
			text = decodeBody(body)
		}
		text = strings.TrimSpace(strings.ReplaceAll(text, "\uFFFC", ""))
		if text == "" && att > 0 {
			text = "[attachment]"
		}
		e := store.Event{Source: "imessage", Kind: "message", Idem: guid, Text: text, At: appleTime(date).Format(time.RFC3339Nano),
			Actor: osx.Phone(handle), Conversation: firstNonEmpty(chatGUID, osx.Phone(handle)), Meta: map[string]string{"service": strings.ToLower(service)}}
		if att > 0 {
			e.Meta["has_media"] = "1"
		}
		if style == 43 {
			e.Meta["group"] = "1"
			e.Meta["members"] = strconv.Itoa(others + 1) // the other people and the user
			if chatName != "" {
				e.Meta["chat_name"] = chatName
			}
		}
		r.fromMe = fromMe == 1
		switch {
		case assoc >= 2000 && assoc < 4000:
			e.Kind, e.Bucket = "reaction", "echo" // the literal text ('Liked "..."') stays in Text
			e.Meta["reaction"] = reactionName(assoc)
			if t := reactionTarget(assocGUID); t != "" {
				e.Meta["reaction_to"] = t
			}
		case r.fromMe:
			e.Kind, e.Bucket, e.Actor = "sent", "echo", "me"
			e.Meta["to"] = firstNonEmpty(osx.Phone(handle), chatID)
		}
		r.ev = e
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// decodeBody pulls the text out of an attributedBody typedstream. Newer macOS versions leave `text` empty.
func decodeBody(b []byte) string {
	i := bytes.Index(b, []byte("NSString"))
	if i < 0 {
		return ""
	}
	b = b[i+8:]
	j := bytes.IndexByte(b, '+')
	if j < 0 || j+2 > len(b) {
		return ""
	}
	b = b[j+1:]
	n := int(b[0])
	b = b[1:]
	switch n {
	case 0x81:
		if len(b) < 2 {
			return ""
		}
		n = int(b[0]) | int(b[1])<<8
		b = b[2:]
	case 0x82:
		if len(b) < 4 {
			return ""
		}
		n = int(b[0]) | int(b[1])<<8 | int(b[2])<<16 | int(b[3])<<24
		b = b[4:]
	}
	if n > len(b) {
		n = len(b)
	}
	return string(b[:n])
}

// Check does a real read and returns the newest row id. It is how setup verifies Full Disk Access.
func Check() (maxRow int64, err error) {
	db, err := osx.OpenRO(DBPath())
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var n sql.NullInt64
	if err := db.QueryRow("SELECT MAX(ROWID) FROM message").Scan(&n); err != nil {
		return 0, err
	}
	return n.Int64, nil
}

// Account returns the signed-in iMessage address, read from the newest chat.
func Account() string {
	db, err := osx.OpenRO(DBPath())
	if err != nil {
		return ""
	}
	defer db.Close()
	return accountOf(db)
}

func cleanLogin(a string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(a), "E:"), "P:"))
}

func sameHandle(a, b string) bool {
	a, b = cleanLogin(a), cleanLogin(b)
	if a == "" || b == "" {
		return false
	}
	if strings.EqualFold(a, b) {
		return true
	}
	ka, kb := osx.HandleKey(a), osx.HandleKey(b)
	return len(ka) >= 4 && ka == kb
}

func accountOf(db *sql.DB) string {
	var a string
	db.QueryRow(`SELECT COALESCE(account_login,'') FROM chat WHERE service_name='iMessage' AND account_login<>'' ORDER BY ROWID DESC LIMIT 1`).Scan(&a)
	return cleanLogin(a)
}

// accountMatchesPinned checks whether the newest chat's account_login matches the pinned account or is
// another alias (e.g. phone vs email) of the same Apple account.
func accountMatchesPinned(db *sql.DB, pinned, latest string) bool {
	if sameHandle(pinned, latest) {
		return true
	}
	// 1. Check account_id if the column exists (real macOS chat.db uses one UUID per Apple account).
	var latestID string
	if db.QueryRow(`SELECT COALESCE(account_id,'') FROM chat WHERE service_name='iMessage' AND account_login<>'' ORDER BY ROWID DESC LIMIT 1`).Scan(&latestID) == nil && latestID != "" {
		rows, err := db.Query(`SELECT COALESCE(account_login,'') FROM chat WHERE service_name='iMessage' AND account_id=?`, latestID)
		if err == nil {
			matched := false
			for rows.Next() {
				var a string
				rows.Scan(&a)
				if sameHandle(a, pinned) {
					matched = true
				}
			}
			rows.Close()
			if matched {
				return true
			}
		}
	}
	// 2. Check recent iMessage chats for direct alias linkage (account_login + last_addressed_handle)
	// or phone-vs-email alias coexistence on the same account.
	rows, err := db.Query(`SELECT COALESCE(account_login,''), COALESCE(last_addressed_handle,'') FROM chat WHERE service_name='iMessage' ORDER BY ROWID DESC LIMIT 50`)
	if err != nil {
		// Fallback on older schemas without last_addressed_handle.
		rows, err = db.Query(`SELECT COALESCE(account_login,''), '' FROM chat WHERE service_name='iMessage' ORDER BY ROWID DESC LIMIT 50`)
		if err != nil {
			return false
		}
	}
	defer rows.Close()
	pinnedSeen := false
	for rows.Next() {
		var login, addr string
		rows.Scan(&login, &addr)
		if (sameHandle(login, pinned) && sameHandle(addr, latest)) || (sameHandle(login, latest) && sameHandle(addr, pinned)) {
			return true
		}
		if sameHandle(login, pinned) || sameHandle(addr, pinned) {
			pinnedSeen = true
		}
	}
	// If one alias is an email and the other is a phone number, and pinned is still present in recent
	// iMessage chats, treat them as aliases of the same Apple account rather than a foreign login.
	pinnedEmail := strings.Contains(pinned, "@")
	latestEmail := strings.Contains(latest, "@")
	return pinnedSeen && pinnedEmail != latestEmail
}

type Source struct {
	S        *store.Store
	Publish  func(*store.Event) (bool, error)
	lastAcct string
}

func (s *Source) health(state, detail string) {
	s.S.SetJSON("imessage.health", map[string]string{"state": state, "detail": detail, "at": store.Now()})
}

// Run watches the database file and its WAL, and publishes every row after the saved cursor.
func (s *Source) Run(stop <-chan struct{}) {
	p := DBPath()
	tick := osx.Watch([]string{p, p + "-wal"}, 5*time.Second, stop)
	lastErr := ""
	wroteOK := false
	for {
		n, err := s.sync()
		switch {
		case errors.Is(err, ErrAccountMismatch): // sync set the health; nothing is published until Repin
			if lastErr != err.Error() {
				lastErr = err.Error()
				wroteOK = false
				s.S.Log("error", "imessage", "the signed-in account changed; publishing is stopped until it is confirmed", nil)
			}
		case err != nil && err.Error() != lastErr:
			lastErr = err.Error()
			wroteOK = false
			s.health("error", lastErr)
			s.S.Log("error", "imessage", "cannot read the Messages database", map[string]any{"error": lastErr})
		case err == nil:
			if !wroteOK || lastErr != "" || n > 0 || s.S.Get("imessage.health") == "" {
				s.health("ok", "watching "+firstNonEmpty(s.lastAcct, "Messages"))
				wroteOK = true
			}
			lastErr = ""
		}
		select {
		case <-stop:
			return
		case <-tick:
			time.Sleep(250 * time.Millisecond) // let Messages finish its write
		}
	}
}

func (s *Source) sync() (int, error) {
	db, err := osx.OpenRO(DBPath())
	if err != nil {
		return 0, err
	}
	defer db.Close()
	// Account pinning: the first account seen is remembered. A different one later stops the source (fail closed).
	acct, pinned := accountOf(db), s.S.Get(accountKey)
	if acct != "" {
		s.lastAcct = acct
	}
	switch {
	case pinned == "" && acct != "":
		s.S.Set(accountKey, acct)
		pinned = acct
	case pinned != "" && acct != "" && !accountMatchesPinned(db, pinned, acct):
		s.health("account_mismatch", fmt.Sprintf("Messages is now signed in as %s, but Landline was set up with %s. Nothing is published until you confirm the new account. Fix: confirm the account in Landline (re-pin iMessage), or sign back in to %s", acct, pinned, pinned))
		return 0, ErrAccountMismatch
	}
	var own map[string]bool // the user's own addresses, read on first need
	cur := s.S.Get("imessage.cursor")
	if cur == "" { // first run: start from now
		var n sql.NullInt64
		if err := db.QueryRow("SELECT MAX(ROWID) FROM message").Scan(&n); err != nil {
			return 0, err
		}
		s.S.Set("imessage.cursor", fmt.Sprint(n.Int64))
		s.S.Log("info", "imessage", "starting from the current message; old messages are not imported", map[string]any{"row": n.Int64})
		return 0, nil
	}
	cursor, _ := strconv.ParseInt(cur, 10, 64)
	total := 0
	for {
		rows, err := db.Query("SELECT "+cols+from+"WHERE m.ROWID>? GROUP BY m.ROWID ORDER BY m.ROWID LIMIT 200", cursor)
		if err != nil {
			return total, err
		}
		batch, err := scan(rows)
		if err != nil {
			return total, err
		}
		for _, r := range batch {
			cursor = r.id
			if r.itemType != 0 || (r.ev.Text == "" && r.ev.Kind != "reaction") { // group renames, joins, empty edits
				continue
			}
			e := r.ev
			if !r.fromMe && e.Kind == "message" && r.chat != "" { // a text to my own address makes two rows: keep the outgoing one
				if own == nil {
					own = ownAddresses(db, pinned)
				}
				if own[osx.HandleKey(e.Actor)] && hasOutgoingTwin(db, r) {
					continue
				}
			}
			if e.Kind == "reaction" && strings.HasSuffix(e.Meta["reaction"], "emoji") { // iOS 18; the column does not exist on older macOS
				var emoji string
				if db.QueryRow("SELECT COALESCE(associated_message_emoji,'') FROM message WHERE ROWID=?", r.id).Scan(&emoji) == nil && emoji != "" {
					e.Meta["emoji"] = emoji
				}
			}
			if e.Meta["group"] == "1" && r.originator != "" && !r.fromMe { // a reply to my message in a group
				var mine int
				db.QueryRow("SELECT is_from_me FROM message WHERE guid=?", r.originator).Scan(&mine)
				if mine == 1 {
					e.Meta["mentions_me"] = "1"
				}
			}
			if _, err := s.Publish(&e); err != nil {
				return total, err
			}
			total++
		}
		s.S.Set("imessage.cursor", fmt.Sprint(cursor))
		if len(batch) < 200 {
			return total, nil
		}
	}
}

// ---- reads for agent tools (straight from the Messages database, so history is available) ----

// HasSentTo reports whether the user ever wrote to this handle. It separates known people from strangers.
func HasSentTo(handle string) bool {
	db, err := osx.OpenRO(DBPath())
	if err != nil {
		return false
	}
	defer db.Close()
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM (SELECT 1 FROM message m JOIN handle h ON h.ROWID=m.handle_id WHERE m.is_from_me=1 AND (h.id=? OR h.id LIKE ?) LIMIT 1)`,
		handle, "%"+osx.HandleKey(handle)).Scan(&n)
	return n > 0
}

func query(where string, args ...any) ([]store.Event, error) {
	db, err := osx.OpenRO(DBPath())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query("SELECT "+cols+from+where, args...)
	if err != nil {
		return nil, err
	}
	batch, err := scan(rows)
	if err != nil {
		return nil, err
	}
	out := []store.Event{}
	for _, r := range batch {
		if r.itemType == 0 && r.ev.Text != "" {
			r.ev.ID = r.ev.Idem
			out = append(out, r.ev)
		}
	}
	return out, nil
}

// Search finds messages by words, optionally limited to one person (phone, email) and a start time.
func Search(q, person string, since time.Time, limit int) ([]store.Event, error) {
	evs, err := search(q, person, since, limit*4)
	out := []store.Event{}
	for _, e := range evs { // the blob match can hit archive class names ("NSString"); keep rows whose decoded text matches
		if strings.Contains(strings.ToLower(e.Text), strings.ToLower(q)) {
			out = append(out, e)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, err
}

func search(q, person string, since time.Time, limit int) ([]store.Event, error) {
	// Text lives in `text` or, on newer macOS, only in attributedBody. The archive has NUL bytes before the text,
	// and LIKE stops at a NUL, so the match starts after the NSString marker: 14 bytes later for a short text
	// (one length byte), 16 for a long one (three). The caller checks the decoded text again.
	const marker = "instr(m.attributedBody, X'4E53537472696E67')"
	where := "WHERE (m.text LIKE ? OR (m.attributedBody IS NOT NULL AND (CAST(substr(m.attributedBody, " + marker + "+14) AS TEXT) LIKE ? OR CAST(substr(m.attributedBody, " + marker + "+16) AS TEXT) LIKE ?)))"
	args := []any{"%" + q + "%", "%" + q + "%", "%" + q + "%"}
	switch {
	case person == "":
	case len(osx.HandleKey(person)) < 4: // too short to be a number or an address: a wildcard would match unrelated chats
		where += " AND (h.id=? OR c.chat_identifier=? OR c.guid=?)"
		args = append(args, person, person, person)
	default:
		where += " AND (h.id LIKE ? OR c.chat_identifier LIKE ?)"
		args = append(args, "%"+osx.HandleKey(person), "%"+osx.HandleKey(person))
	}
	if !since.IsZero() {
		where += " AND m.date>=?"
		args = append(args, toApple(since))
	}
	return query(where+" GROUP BY m.ROWID ORDER BY m.date DESC LIMIT ?", append(args, limit)...)
}

// Conversation returns the newest messages of one chat, oldest first. id is a chat guid, a phone number or an email.
func Conversation(id string, limit int, before time.Time) ([]store.Event, error) {
	like := "%" + osx.HandleKey(id)
	if len(osx.HandleKey(id)) < 4 {
		like = id // too short to be a number or an address: exact match only
	}
	where, args := "WHERE (c.guid=? OR c.chat_identifier=? OR c.chat_identifier LIKE ?)", []any{id, id, like}
	if !before.IsZero() {
		where += " AND m.date<?"
		args = append(args, toApple(before))
	}
	ev, err := query(where+" GROUP BY m.ROWID ORDER BY m.date DESC LIMIT ?", append(args, limit)...)
	for i, j := 0, len(ev)-1; i < j; i, j = i+1, j-1 {
		ev[i], ev[j] = ev[j], ev[i]
	}
	return ev, err
}

type Chat struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	With     string `json:"with"`
	Group    bool   `json:"group"`
	LastAt   string `json:"last_at"`
	Messages int    `json:"messages"`
}

// Chats lists the most recent conversations.
func Chats(limit int) ([]Chat, error) {
	db, err := osx.OpenRO(DBPath())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT c.guid, COALESCE(c.display_name,''), COALESCE(c.chat_identifier,''), COALESCE(c.style,0), MAX(m.date), COUNT(*)
		FROM chat c JOIN chat_message_join j ON j.chat_id=c.ROWID JOIN message m ON m.ROWID=j.message_id GROUP BY c.ROWID ORDER BY MAX(m.date) DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Chat{}
	for rows.Next() {
		var c Chat
		var style int
		var last int64
		rows.Scan(&c.ID, &c.Name, &c.With, &style, &last, &c.Messages)
		c.Group, c.LastAt, c.With = style == 43, appleTime(last).Format(time.RFC3339), osx.Phone(c.With)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// BusyGroup is one group chat with its message count in a period.
type BusyGroup struct {
	ID       string   // the chat guid: the conversation id of its events
	Name     string   // the name the user gave the group, or ""
	Members  []string // the handles of the other people, for a group with no name
	Messages int
	People   int // everyone in the group, the user too
}

// BusyGroups reads the Messages database for the group chats with at least min messages in the last days.
// It counts the whole period, also the time before Landline was connected.
func BusyGroups(days, min int) ([]BusyGroup, error) {
	db, err := osx.OpenRO(DBPath())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	since := (time.Now().AddDate(0, 0, -days).Unix() - 978307200) * 1_000_000_000 // Apple time, nanoseconds
	rows, err := db.Query(`SELECT c.ROWID, c.guid, COALESCE(c.display_name,''), COUNT(*), (SELECT COUNT(*) FROM chat_handle_join hj WHERE hj.chat_id=c.ROWID)+1
		FROM chat c JOIN chat_message_join j ON j.chat_id=c.ROWID JOIN message m ON m.ROWID=j.message_id
		WHERE c.style=43 AND m.date>? GROUP BY c.ROWID HAVING COUNT(*)>=? ORDER BY COUNT(*) DESC LIMIT 100`, since, min)
	if err != nil {
		return nil, err
	}
	out, ids := []BusyGroup{}, []int64{}
	for rows.Next() {
		var g BusyGroup
		var id int64
		rows.Scan(&id, &g.ID, &g.Name, &g.Messages, &g.People)
		out, ids = append(out, g), append(ids, id)
	}
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		return nil, rerr
	}
	for i, id := range ids {
		if out[i].Name != "" {
			continue
		}
		hr, err := db.Query(`SELECT h.id FROM chat_handle_join j JOIN handle h ON h.ROWID=j.handle_id WHERE j.chat_id=? LIMIT 12`, id)
		if err != nil {
			continue
		}
		for hr.Next() {
			var h string
			hr.Scan(&h)
			out[i].Members = append(out[i].Members, h)
		}
		hr.Close()
	}
	return out, nil
}

// ErrUncertain means Messages took the send but no row confirmed it. The caller must not retry blindly.
var ErrUncertain = fmt.Errorf("Messages accepted the send, but it did not appear in the database yet")

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
