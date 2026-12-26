package store

import (
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// ---- retention ----

// DefaultRetentionDays is how long events, finished batches and finished sends stay when the user set nothing.
const DefaultRetentionDays = 90

// vacuumMaxBytes is the largest file that Open rewrites to turn on incremental vacuum. A larger file would
// hold the single connection for too long, so it stays as it is and a line in the log says so.
var vacuumMaxBytes int64 = 200 << 20

// pruneChunk is the largest number of rows one delete statement removes, so the single connection is never held long.
const pruneChunk = 2000

// vacuumPages is the number of free pages one prune gives back to the file system.
const vacuumPages = 200

// incrementalVacuum makes sure the file is in auto_vacuum mode INCREMENTAL (2). A new file gets the mode from
// the connection string. An existing file needs one VACUUM to change mode; all rows stay. It returns a note
// for the log when the mode could not be changed.
func incrementalVacuum(db *sql.DB, path string) (note string) {
	var mode int
	if db.QueryRow("PRAGMA auto_vacuum").Scan(&mode) != nil || mode == 2 {
		return ""
	}
	if st, err := os.Stat(path); err == nil && st.Size() >= vacuumMaxBytes {
		note = "the database is too large to turn on incremental vacuum at start; deleted rows free space inside the file only"
		fmt.Fprintf(os.Stderr, "landline: %s (%d MB)\n", note, st.Size()>>20)
		return note
	}
	if _, err := db.Exec("PRAGMA auto_vacuum=2"); err == nil {
		_, err = db.Exec("VACUUM")
		if err != nil {
			note = "incremental vacuum could not be turned on: " + err.Error()
			fmt.Fprintf(os.Stderr, "landline: %s\n", note)
		}
	}
	return note
}

// RetentionDays is the kv setting retention_days: 90 when it is not set, 0 = keep forever.
func (s *Store) RetentionDays() int {
	v := strings.TrimSpace(s.Get("retention_days"))
	n, err := strconv.Atoi(v)
	if v == "" || err != nil || n < 0 {
		return DefaultRetentionDays
	}
	return n
}

// SetRetentionDays saves the setting. 0 = keep forever.
func (s *Store) SetRetentionDays(days int) error {
	if days < 0 {
		return fmt.Errorf("retention must be 0 (keep forever) or a number of days")
	}
	s.Set("retention_days", strconv.Itoa(days))
	return nil
}

// PruneResult counts what one prune removed.
type PruneResult struct {
	Events      int64  `json:"events"`
	Batches     int64  `json:"batches"`
	BatchEvents int64  `json:"batch_events"`
	EventAcks   int64  `json:"event_acks"`
	Sends       int64  `json:"sends"`
	FreedPages  int64  `json:"freed_pages"`
	Cutoff      string `json:"cutoff,omitempty"`
}

const finishedStates = "'acked','skipped','failed'"

// Prune deletes what is older than retentionDays and finished:
//   - batches in state acked, skipped or failed, with their batch_events rows;
//   - per-event acknowledgements of events that no batch holds any more;
//   - events that are in no batch that is still unfinished (open, ready, delivering, delivered, waiting, stalled);
//   - sends in state accepted, failed, refused or revoked. A pending or uncertain send always stays.
//
// It never touches kv, agents, OAuth rows or the archive log. 0 days = keep forever.
// Rows go in chunks, so other writers get the connection between two statements. At the end up to 200 free
// pages go back to the file system.
func (s *Store) Prune(retentionDays int) (PruneResult, error) {
	var r PruneResult
	if retentionDays <= 0 {
		return r, nil
	}
	cutoff := Stamp(time.Now().Add(-time.Duration(retentionDays) * 24 * time.Hour))
	r.Cutoff = cutoff
	// 1. Finished batches and their event links.
	for {
		ids, err := s.strings("SELECT id FROM batches WHERE state IN ("+finishedStates+
			") AND COALESCE(NULLIF(acked_at,''),NULLIF(delivered_at,''),last_event_at,opened_at)<? LIMIT 500", cutoff)
		if err != nil {
			return r, err
		}
		if len(ids) == 0 {
			break
		}
		in, args := "("+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+")", make([]any, len(ids))
		for i, id := range ids {
			args[i] = id
		}
		tx, err := s.DB.Begin()
		if err != nil {
			return r, err
		}
		links, err := tx.Exec("DELETE FROM batch_events WHERE batch_id IN "+in, args...)
		if err != nil {
			tx.Rollback()
			return r, err
		}
		gone, err := tx.Exec("DELETE FROM batches WHERE id IN "+in+" AND state IN ("+finishedStates+")", args...)
		if err != nil {
			tx.Rollback()
			return r, err
		}
		if err := tx.Commit(); err != nil {
			return r, err
		}
		n, _ := links.RowsAffected()
		r.BatchEvents += n
		n, _ = gone.RowsAffected()
		r.Batches += n
	}
	var err error
	// 2. Acknowledgements of events that are in no batch any more.
	if r.EventAcks, err = s.deleteChunks(`DELETE FROM event_acks WHERE rowid IN (SELECT rowid FROM event_acks
		WHERE at<? AND seq NOT IN (SELECT seq FROM batch_events) LIMIT ?)`, cutoff); err != nil {
		return r, err
	}
	// 3. Events, unless a batch that is not finished still holds them.
	if r.Events, err = s.deleteChunks(`DELETE FROM events WHERE seq IN (SELECT seq FROM events WHERE created_at<?
		AND seq NOT IN (SELECT be.seq FROM batch_events be JOIN batches b ON b.id=be.batch_id WHERE b.state NOT IN (`+finishedStates+`))
		LIMIT ?)`, cutoff); err != nil {
		return r, err
	}
	// 4. Sends that have ended. "pending" and "uncertain" are never in this list.
	if r.Sends, err = s.deleteChunks(`DELETE FROM sends WHERE id IN (SELECT id FROM sends
		WHERE state IN ('accepted','failed','refused','revoked') AND updated_at<? LIMIT ?)`, cutoff); err != nil {
		return r, err
	}
	// 5. Expired OAuth tokens. Active tokens and non-expired revocation markers are never touched.
	s.exec("DELETE FROM oauth_tokens WHERE expires_at<?", Now())
	// 6. Finished queued alerts older than retention cutoff. Pending queued alerts are never pruned.
	s.PruneOldAlerts(cutoff)
	r.FreedPages = s.vacuum(vacuumPages)
	return r, nil
}

// deleteChunks runs a delete whose last parameter is the row limit until a pass removes fewer rows than the limit.
func (s *Store) deleteChunks(q string, args ...any) (int64, error) {
	var total int64
	for {
		res, err := s.exec(q, append(args, pruneChunk)...)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
		if n < pruneChunk {
			return total, nil
		}
	}
}

// strings reads one text column. All rows are read and the cursor is closed before it returns.
func (s *Store) strings(q string, args ...any) ([]string, error) {
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return out, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) pragmaInt(name string) int64 {
	var n int64
	s.DB.QueryRow("PRAGMA " + name).Scan(&n)
	return n
}

// vacuum gives up to pages free pages back to the file system and returns how many went.
func (s *Store) vacuum(pages int) int64 {
	before := s.pragmaInt("freelist_count")
	if before == 0 {
		return 0
	}
	rows, err := s.DB.Query(fmt.Sprintf("PRAGMA incremental_vacuum(%d)", pages))
	if err != nil {
		return 0
	}
	for rows.Next() { // the pragma works one page a step: read to the end
	}
	if err := rows.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "landline: incremental_vacuum failed: %v\n", err)
	}
	rows.Close()
	return before - s.pragmaInt("freelist_count")
}

// Size is the number of bytes the database uses on disk: the file and its write-ahead log.
func (s *Store) Size() int64 {
	var total int64
	for _, p := range []string{s.path, s.path + "-wal"} {
		if st, err := os.Stat(p); err == nil {
			total += st.Size()
		}
	}
	return total
}

// PruneLoop prunes once now and then once every interval, with the saved retention setting, until stop closes.
// Each run writes one info line with the counts.
func (s *Store) PruneLoop(stop <-chan struct{}, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		days := s.RetentionDays()
		r, err := s.Prune(days)
		if err != nil {
			s.Log("warn", "store", "prune failed", map[string]any{"error": err.Error(), "retention_days": days})
		} else {
			s.Log("info", "store", "pruned", map[string]any{"retention_days": days, "events": r.Events, "batches": r.Batches,
				"batch_events": r.BatchEvents, "event_acks": r.EventAcks, "sends": r.Sends, "freed_pages": r.FreedPages, "bytes": s.Size()})
		}
		select {
		case <-stop:
			return
		case <-t.C:
		}
	}
}

// ---- the archive log ----

// ArchiveRow is one line of the archive log. It holds ids only, never a subject or a sender.
type ArchiveRow struct {
	ID        int64  `json:"id"`
	AgentID   string `json:"agent_id"`
	Seq       int64  `json:"seq"`
	Account   string `json:"account"`
	MessageID string `json:"message_id"`
	At        string `json:"at"`
	Result    string `json:"result"` // pending | archived | failed: <reason>
	Reason    string `json:"reason"` // why Landline archived it: the answer of the decision model
	// From the saved event, when it is still in the store.
	From    string `json:"from"`
	Subject string `json:"subject"`
	Bucket  string `json:"bucket"`
}

// SetArchiveReason records why a claimed message is archived.
func (s *Store) SetArchiveReason(account, messageID, reason string) {
	s.exec("UPDATE archive_log SET reason=? WHERE account=? AND message_id=?", Clip(reason, 300), account, messageID)
}

// ClaimArchive records that a message is about to be archived. It returns true for the first caller only, so
// a message is never archived twice, whatever number of agents and batches hold it.
func (s *Store) ClaimArchive(agentID string, seq int64, account, messageID string) bool {
	res, err := s.exec("INSERT INTO archive_log(agent_id,seq,account,message_id,at,result) VALUES(?,?,?,?,?,'pending') ON CONFLICT(account,message_id) DO NOTHING",
		agentID, seq, account, messageID, Now())
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// SetArchiveResult records how the archive of a claimed message ended.
func (s *Store) SetArchiveResult(account, messageID, result string) {
	s.exec("UPDATE archive_log SET result=?, at=? WHERE account=? AND message_id=?", Clip(result, 300), Now(), account, messageID)
}

// ReleaseArchive removes a claim that was never acted on (archive is off for the mailbox), so a later try is possible.
func (s *Store) ReleaseArchive(account, messageID string) {
	s.exec("DELETE FROM archive_log WHERE account=? AND message_id=? AND result='pending'", account, messageID)
}

// RecoverPendingArchives removes archive_log rows stuck in result='pending' older than maxAge
// so a crash during archiving never permanently blocks retry. It returns the number of rows removed.
func (s *Store) RecoverPendingArchives(maxAge time.Duration) int64 {
	cutoff := Stamp(time.Now().Add(-maxAge))
	res, err := s.exec("DELETE FROM archive_log WHERE result='pending' AND at<=?", cutoff)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return n
}

// ArchiveLog lists the newest archive records, newest first.
func (s *Store) ArchiveLog(limit int) []ArchiveRow {
	out := []ArchiveRow{}
	rows, err := s.DB.Query(`SELECT l.id,COALESCE(l.agent_id,''),l.seq,l.account,l.message_id,l.at,l.result,COALESCE(l.reason,''),
		COALESCE(NULLIF(e.actor_name,''),e.actor,''),COALESCE(e.subject,''),COALESCE(e.bucket,'')
		FROM archive_log l LEFT JOIN events e ON e.seq=l.seq ORDER BY l.id DESC LIMIT ?`, limit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "landline: ArchiveLog query failed: %v\n", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var r ArchiveRow
		if err := rows.Scan(&r.ID, &r.AgentID, &r.Seq, &r.Account, &r.MessageID, &r.At, &r.Result, &r.Reason, &r.From, &r.Subject, &r.Bucket); err != nil {
			fmt.Fprintf(os.Stderr, "landline: ArchiveLog scan failed: %v\n", err)
			continue
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "landline: ArchiveLog iteration failed: %v\n", err)
	}
	return out
}

// ConversationHasSent reports whether the user wrote in a conversation (an event of kind "sent" exists).
func (s *Store) ConversationHasSent(source, conversation string) bool {
	var n int
	s.DB.QueryRow("SELECT COUNT(*) FROM (SELECT 1 FROM events WHERE source=? AND conversation=? AND kind='sent' LIMIT 1)", source, conversation).Scan(&n)
	return n > 0
}

// ConversationHasSentForAccount reports whether the user wrote in a conversation for a specific account.
// When account is empty, it behaves like ConversationHasSent.
func (s *Store) ConversationHasSentForAccount(source, account, conversation string) bool {
	if account == "" {
		return s.ConversationHasSent(source, conversation)
	}
	var n int
	s.DB.QueryRow("SELECT COUNT(*) FROM (SELECT 1 FROM events WHERE source=? AND conversation=? AND kind='sent' AND json_extract(meta, '$.account')=? LIMIT 1)",
		source, conversation, account).Scan(&n)
	return n > 0
}

// ConversationEventsBefore returns the last events of one conversation before a seq, oldest first.
// The decision model gets them as context for a new message.
func (s *Store) ConversationEventsBefore(source, conversation string, beforeSeq int64, limit int) []Event {
	rows, err := s.DB.Query("SELECT "+evCols+" FROM (SELECT * FROM events WHERE source=? AND conversation=? AND seq<? ORDER BY seq DESC LIMIT ?) ORDER BY seq",
		source, conversation, beforeSeq, limit)
	if err != nil {
		return nil
	}
	return scanEvents(rows)
}
