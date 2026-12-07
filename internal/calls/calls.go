// Package calls reads the Mac's call history and voicemail stores (read-only). iPhone calls arrive here
// through iCloud sync, so an event can be minutes late. Landline does not place calls.
package calls

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

func home() string { h, _ := os.UserHomeDir(); return h }

// override returns a test path. It is honored only in a test instance (LANDLINE_HOME set).
func override(name string) string {
	if os.Getenv("LANDLINE_HOME") == "" {
		return ""
	}
	return os.Getenv(name)
}

func DBPath() string {
	if p := override("LANDLINE_CALLS_DB"); p != "" {
		return p
	}
	return filepath.Join(home(), "Library", "Application Support", "CallHistoryDB", "CallHistory.storedata")
}

// VoicemailPath is the store the Phone app uses for voicemail and video messages (macOS 26).
func VoicemailPath() string {
	if p := override("LANDLINE_VOICEMAIL_DB"); p != "" {
		return p
	}
	return filepath.Join(home(), "Library", "Group Containers", "group.com.apple.FaceTime", "com.apple.facetimemessagestored", "Data Store", "FaceTimeMessageStore-local.sqlitedb")
}

const epoch = 978307200

const cols = `Z_PK, COALESCE(ZUNIQUE_ID,''), COALESCE(CAST(ZADDRESS AS TEXT),''), COALESCE(ZNAME,''), COALESCE(ZDATE,0), COALESCE(ZDURATION,0), COALESCE(ZORIGINATED,0),
 COALESCE(ZANSWERED,0), COALESCE(ZCALLTYPE,1), COALESCE(ZSERVICE_PROVIDER,''), COALESCE(ZHASMESSAGE,0), COALESCE(ZJUNKCONFIDENCE,0), COALESCE(ZLOCATION,'')`

// The columns Landline reads. A macOS update that renames one must give a clear error, not empty data.
var (
	callColumns      = []string{"Z_PK", "ZUNIQUE_ID", "ZADDRESS", "ZNAME", "ZDATE", "ZDURATION", "ZORIGINATED", "ZANSWERED", "ZCALLTYPE", "ZSERVICE_PROVIDER", "ZHASMESSAGE", "ZJUNKCONFIDENCE", "ZLOCATION"}
	voicemailColumns = []string{"Z_PK", "ZFROM", "ZDATECREATED", "ZDATEDELETED", "ZDURATION", "ZTRANSCRIPT", "ZPROVIDER", "ZRECORDUUID"}
)

// SchemaError names the table or column that Landline reads and the database does not have.
type SchemaError struct{ Store, Table, Column string }

func (e *SchemaError) Error() string {
	what := "table " + e.Table
	if e.Column != "" {
		what = "column " + e.Table + "." + e.Column
	}
	return fmt.Sprintf("the %s database has no %s: macOS changed its schema. Fix: update Landline", e.Store, what)
}

func checkSchema(db *sql.DB, storeName, table string, want []string) error {
	rows, err := db.Query("SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var n string
		rows.Scan(&n)
		have[strings.ToUpper(n)] = true
	}
	rows.Close()
	if len(have) == 0 {
		return &SchemaError{storeName, table, ""}
	}
	for _, c := range want {
		if !have[c] {
			return &SchemaError{storeName, table, c}
		}
	}
	return nil
}

// open opens the call history and validates its schema.
func open() (*sql.DB, error) {
	db, err := osx.OpenRO(DBPath())
	if err != nil {
		return nil, err
	}
	if err := checkSchema(db, "call history", "ZCALLRECORD", callColumns); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// openVoicemail opens the voicemail store and validates its schema. A Mac without the store gives an os.IsNotExist error.
func openVoicemail() (*sql.DB, error) {
	db, err := osx.OpenRO(VoicemailPath())
	if err != nil {
		return nil, err
	}
	if err := checkSchema(db, "voicemail", "ZSTOREDMESSAGE", voicemailColumns); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func scan(rows *sql.Rows) (out []store.Event, last int64) {
	defer rows.Close()
	for rows.Next() {
		var pk int64
		var uid, addr, name, provider, location string
		var date, dur float64
		var originated, answered, ctype, hasMsg, junk int
		rows.Scan(&pk, &uid, &addr, &name, &date, &dur, &originated, &answered, &ctype, &provider, &hasMsg, &junk, &location)
		last = pk
		e := store.Event{Source: "calls", Idem: firstNonEmpty(uid, fmt.Sprint(pk)), Actor: osx.Phone(addr), ActorName: name,
			At: time.Unix(epoch+int64(date), 0).UTC().Format(time.RFC3339), Meta: map[string]string{"duration_s": fmt.Sprint(int(dur))}}
		e.ID = e.Idem
		switch {
		case strings.Contains(provider, "FaceTime") && ctype == 8:
			e.Meta["service"] = "facetime_video"
		case strings.Contains(provider, "FaceTime"):
			e.Meta["service"] = "facetime_audio"
		default:
			e.Meta["service"] = "phone"
		}
		if location != "" {
			e.Meta["location"] = location
		}
		who := firstNonEmpty(name, firstNonEmpty(e.Actor, "an unknown number"))
		switch {
		case originated == 1:
			e.Kind, e.Bucket, e.Text = "call_out", "echo", fmt.Sprintf("You called %s (%d s)", who, int(dur))
		case answered == 1:
			e.Kind, e.Bucket, e.Text = "call", "echo", fmt.Sprintf("Call from %s, answered (%d s)", who, int(dur))
		case hasMsg == 1:
			e.Kind, e.Text = "voicemail", fmt.Sprintf("Missed call from %s with a voicemail", who)
		default:
			e.Kind, e.Text = "missed_call", fmt.Sprintf("Missed call from %s", who)
		}
		if junk > 0 && originated == 0 && answered == 0 { // an answered call stays "echo", junk or not
			e.Meta["junk"] = "1"
			e.Bucket = "strangers"
		}
		out = append(out, e)
	}
	return
}

// Check does a real read. It is how setup verifies access to the call history.
func Check() (count int, err error) {
	db, err := open()
	if err != nil {
		return 0, err
	}
	defer db.Close()
	err = db.QueryRow("SELECT COUNT(*) FROM ZCALLRECORD").Scan(&count)
	return
}

// Recent lists calls, newest first. direction is "", "in", "out" or "missed".
func Recent(since time.Time, direction string, limit int) ([]store.Event, error) {
	db, err := open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	where, args := "WHERE 1=1", []any{}
	if !since.IsZero() {
		where += " AND ZDATE>=?"
		args = append(args, since.Unix()-epoch)
	}
	switch direction {
	case "in":
		where += " AND ZORIGINATED=0"
	case "out":
		where += " AND ZORIGINATED=1"
	case "missed":
		where += " AND ZORIGINATED=0 AND ZANSWERED=0"
	}
	rows, err := db.Query("SELECT "+cols+" FROM ZCALLRECORD "+where+" ORDER BY ZDATE DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	out, _ := scan(rows)
	if out == nil {
		out = []store.Event{}
	}
	if direction == "out" {
		return out, nil
	}
	// Voicemails from the voicemail store are merged in by time. A Mac without that store, or with a store this
	// version cannot read, still lists its calls; Voicemails and CheckVoicemail report the store's own error.
	if vms, err := Voicemails(since, limit); err == nil && len(vms) > 0 {
		out = append(out, vms...)
		sort.SliceStable(out, func(i, j int) bool { return out[i].At > out[j].At })
		if len(out) > limit {
			out = out[:limit]
		}
	}
	return out, nil
}

const vmCols = `Z_PK, COALESCE(CAST(ZFROM AS TEXT),''), COALESCE(ZDATECREATED,0), COALESCE(ZDURATION,0), ZTRANSCRIPT, COALESCE(ZPROVIDER,''), COALESCE(hex(ZRECORDUUID),'')`

type vm struct {
	pk int64
	e  store.Event
}

func scanVoicemail(rows *sql.Rows) []vm {
	defer rows.Close()
	out := []vm{}
	for rows.Next() {
		var pk int64
		var sender, provider, uuid string
		var date, dur float64
		var transcript []byte
		rows.Scan(&pk, &sender, &date, &dur, &transcript, &provider, &uuid)
		text := printable(transcript)
		e := store.Event{Source: "calls", Kind: "voicemail", Idem: "vm-" + firstNonEmpty(uuid, fmt.Sprint(pk)), Actor: osx.Phone(handleIn(sender)),
			At: time.Unix(epoch+int64(date), 0).UTC().Format(time.RFC3339), Meta: map[string]string{"duration_s": fmt.Sprint(int(dur)), "provider": provider},
			Text: firstNonEmpty(text, "New voicemail (no transcript yet)")}
		e.ID = e.Idem
		if text != "" {
			e.Meta["transcript"] = "1"
		}
		out = append(out, vm{pk, e})
	}
	return out
}

// Voicemails lists the voicemails in the voicemail store, newest first. A Mac without the store gives an empty list.
func Voicemails(since time.Time, limit int) ([]store.Event, error) {
	out := []store.Event{}
	db, err := openVoicemail()
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer db.Close()
	where, args := "WHERE ZDATEDELETED IS NULL", []any{}
	if !since.IsZero() {
		where += " AND ZDATECREATED>=?"
		args = append(args, since.Unix()-epoch)
	}
	rows, err := db.Query("SELECT "+vmCols+" FROM ZSTOREDMESSAGE "+where+" ORDER BY ZDATECREATED DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	for _, v := range scanVoicemail(rows) {
		out = append(out, v.e)
	}
	return out, nil
}

// CheckVoicemail does a real read of the voicemail store. present is false on a Mac that has no store.
func CheckVoicemail() (count int, present bool, err error) {
	db, err := openVoicemail()
	if os.IsNotExist(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, true, err
	}
	defer db.Close()
	err = db.QueryRow("SELECT COUNT(*) FROM ZSTOREDMESSAGE WHERE ZDATEDELETED IS NULL").Scan(&count)
	return count, true, err
}

const (
	maxPendingTranscripts = 100
	pendingTranscriptTTL  = time.Hour
)

type Source struct {
	S         *store.Store
	Publish   func(*store.Event) (bool, error)
	pendingVM map[int64]time.Time // voicemail Z_PKs published without transcript yet, to re-check on subsequent ticks
}

func (s *Source) healthDetail(vmErr string) string {
	detail := "watching the call history"
	if vmErr != "" {
		detail += "; voicemail is not read: " + vmErr
	}
	return detail
}

func (s *Source) Run(stop <-chan struct{}) {
	p, v := DBPath(), VoicemailPath()
	tick := osx.Watch([]string{p, p + "-wal", v, v + "-wal"}, 15*time.Second, stop)
	lastErr, lastVM := "", ""
	wroteOK := false
	for {
		err := s.sync()
		if err == nil {
			vmErr := ""
			if verr := s.syncVoicemail(); verr != nil {
				vmErr = verr.Error()
			}
			if vmErr != lastVM { // the call history still works; say once that voicemail does not
				lastVM = vmErr
				if vmErr != "" {
					s.S.Log("error", "calls", "cannot read the voicemail store", map[string]any{"error": vmErr})
				}
				s.S.SetJSON("calls.health", map[string]string{"state": "ok", "detail": s.healthDetail(vmErr), "at": store.Now()})
				wroteOK = true
			}
		}
		switch {
		case err != nil && err.Error() != lastErr:
			lastErr = err.Error()
			wroteOK = false
			s.S.SetJSON("calls.health", map[string]string{"state": "error", "detail": lastErr, "at": store.Now()})
			s.S.Log("error", "calls", "cannot read the call history", map[string]any{"error": lastErr})
		case err == nil && (!wroteOK || lastErr != "" || s.S.Get("calls.health") == ""):
			lastErr = ""
			wroteOK = true
			s.S.SetJSON("calls.health", map[string]string{"state": "ok", "detail": s.healthDetail(lastVM), "at": store.Now()})
		}
		select {
		case <-stop:
			return
		case <-tick:
			time.Sleep(300 * time.Millisecond)
		}
	}
}

func (s *Source) sync() error {
	db, err := open()
	if err != nil {
		return err
	}
	defer db.Close()
	cur := s.S.Get("calls.cursor")
	if cur == "" {
		var n sql.NullInt64
		if err := db.QueryRow("SELECT MAX(Z_PK) FROM ZCALLRECORD").Scan(&n); err != nil {
			return err
		}
		s.S.Set("calls.cursor", fmt.Sprint(n.Int64))
		return nil
	}
	cursor, _ := strconv.ParseInt(cur, 10, 64)
	rows, err := db.Query("SELECT "+cols+" FROM ZCALLRECORD WHERE Z_PK>? ORDER BY Z_PK LIMIT 200", cursor)
	if err != nil {
		return err
	}
	evs, last := scan(rows)
	for i := range evs {
		if _, err := s.Publish(&evs[i]); err != nil {
			return err
		}
	}
	if last > cursor {
		s.S.Set("calls.cursor", fmt.Sprint(last))
	}
	return nil
}

// syncVoicemail reads new rows from the Phone app's message store. The store was empty on our test Mac,
// so the column meanings (sender format, transcript encoding) are read defensively.
func (s *Source) syncVoicemail() error {
	db, err := openVoicemail()
	if os.IsNotExist(err) {
		return nil // no store on this Mac
	}
	if err != nil {
		return err
	}
	defer db.Close()
	cur := s.S.Get("voicemail.cursor")
	if cur == "" {
		var n sql.NullInt64
		if err := db.QueryRow("SELECT MAX(Z_PK) FROM ZSTOREDMESSAGE").Scan(&n); err != nil {
			return err
		}
		s.S.Set("voicemail.cursor", fmt.Sprint(n.Int64))
		return nil
	}
	cursor, _ := strconv.ParseInt(cur, 10, 64)
	rows, err := db.Query("SELECT "+vmCols+" FROM ZSTOREDMESSAGE WHERE Z_PK>? AND ZDATEDELETED IS NULL ORDER BY Z_PK LIMIT 50", cursor)
	if err != nil {
		return err
	}
	pending := scanVoicemail(rows) // rows are closed before the store is used
	saved := cursor
	for _, v := range pending { // the cursor never passes an unsaved voicemail
		if _, err = s.Publish(&v.e); err != nil {
			break
		}
		saved = v.pk
		if v.e.Meta["transcript"] != "1" {
			s.trackPendingTranscript(v.pk)
		}
	}
	if saved > cursor {
		s.S.Set("voicemail.cursor", fmt.Sprint(saved))
	}
	if err == nil {
		err = s.recheckPendingTranscripts(db)
	}
	return err
}

func (s *Source) trackPendingTranscript(pk int64) {
	if s.pendingVM == nil {
		s.pendingVM = map[int64]time.Time{}
	}
	if len(s.pendingVM) >= maxPendingTranscripts {
		var oldestPK int64
		var oldestAt time.Time
		for k, at := range s.pendingVM {
			if oldestAt.IsZero() || at.Before(oldestAt) {
				oldestPK, oldestAt = k, at
			}
		}
		if oldestPK != 0 {
			delete(s.pendingVM, oldestPK)
		}
	}
	s.pendingVM[pk] = time.Now()
}

func (s *Source) recheckPendingTranscripts(db *sql.DB) error {
	if len(s.pendingVM) == 0 {
		return nil
	}
	now := time.Now()
	pks := make([]int64, 0, len(s.pendingVM))
	for pk, at := range s.pendingVM {
		if now.Sub(at) > pendingTranscriptTTL {
			delete(s.pendingVM, pk)
			continue
		}
		pks = append(pks, pk)
	}
	sort.Slice(pks, func(i, j int) bool { return pks[i] < pks[j] })
	for _, pk := range pks {
		rows, err := db.Query("SELECT "+vmCols+" FROM ZSTOREDMESSAGE WHERE Z_PK=? AND ZDATEDELETED IS NULL", pk)
		if err != nil {
			return err
		}
		found := scanVoicemail(rows) // closes rows before Publish
		if len(found) == 0 {
			delete(s.pendingVM, pk) // deleted
			continue
		}
		v := found[0]
		if v.e.Meta["transcript"] != "1" {
			continue
		}
		v.e.Idem = v.e.Idem + ":transcript"
		v.e.ID = v.e.Idem
		v.e.Meta["transcript_update"] = "1"
		if _, err := s.Publish(&v.e); err != nil {
			return err
		}
		delete(s.pendingVM, pk)
	}
	return nil
}

// handleIn finds a phone number or an email inside a stored sender value.
func handleIn(s string) string {
	for _, f := range strings.FieldsFunc(s, func(r rune) bool {
		return !(unicode.IsDigit(r) || unicode.IsLetter(r) || strings.ContainsRune("+@._-", r))
	}) {
		if strings.Contains(f, "@") || (len(f) >= 7 && strings.Trim(f, "+0123456789") == "") {
			return f
		}
	}
	return s
}

// printable returns the readable text in a blob (a plain string or an archived one).
func printable(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	best, cur := "", strings.Builder{}
	flush := func() {
		if cur.Len() > len(best) {
			best = cur.String()
		}
		cur.Reset()
	}
	for _, r := range string(b) {
		if r == unicode.ReplacementChar || (r < 32 && r != '\n') {
			flush()
			continue
		}
		cur.WriteRune(r)
	}
	flush()
	if len(strings.Fields(best)) < 2 {
		return ""
	}
	return strings.TrimSpace(best)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
