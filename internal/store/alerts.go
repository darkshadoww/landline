package store

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"
)

// QueuedAlert is a user alert deferred (for example during quiet hours) and persisted in SQLite
// so a daemon restart never drops it and delivery is idempotent.
type QueuedAlert struct {
	ID        string `json:"id"`
	AgentID   string `json:"agent_id"`
	Title     string `json:"title"`
	Message   string `json:"message"`
	Priority  string `json:"priority"`
	ClickURL  string `json:"click_url,omitempty"`
	Harness   string `json:"harness,omitempty"`
	ThreadID  string `json:"thread_id,omitempty"`
	CaseID    string `json:"case_id,omitempty"`
	Reason    string `json:"reason"`
	DeliverAt string `json:"deliver_at"`
	State     string `json:"state"` // queued, sent, failed, cancelled
	Attempts  int    `json:"attempts"`
	NextTry   string `json:"next_try,omitempty"`
	LastError string `json:"last_error,omitempty"`
	Channels  string `json:"channels,omitempty"`
	CreatedAt string `json:"created_at"`
	SentAt    string `json:"sent_at,omitempty"`
}

const alertCols = `id,agent_id,title,message,priority,click_url,harness,thread_id,case_id,reason,deliver_at,state,attempts,next_try,last_error,channels,created_at,sent_at`

func newAlertID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "alt_" + hex.EncodeToString(b[:])
}

func (s *Store) alertsWhere(where string, args ...any) []QueuedAlert {
	rows, err := s.DB.Query("SELECT "+alertCols+" FROM queued_alerts "+where, args...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "landline: alertsWhere query failed: %v\n", err)
		return nil
	}
	defer rows.Close()
	out := []QueuedAlert{}
	for rows.Next() {
		var a QueuedAlert
		if err := rows.Scan(
			&a.ID, &a.AgentID, &a.Title, &a.Message, &a.Priority, &a.ClickURL,
			&a.Harness, &a.ThreadID, &a.CaseID, &a.Reason, &a.DeliverAt, &a.State,
			&a.Attempts, &a.NextTry, &a.LastError, &a.Channels, &a.CreatedAt, &a.SentAt,
		); err != nil {
			fmt.Fprintf(os.Stderr, "landline: alertsWhere scan failed: %v\n", err)
			continue
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "landline: alertsWhere iteration failed: %v\n", err)
	}
	return out
}

// EnqueueAlert persists a deferred alert durably. If an identical alert (same title, message, and
// click_url) is already queued, it returns the existing row with deduplicated=true instead of
// creating a duplicate delivery at wake time.
func (s *Store) EnqueueAlert(a QueuedAlert) (QueuedAlert, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing := s.alertsWhere(
		"WHERE state='queued' AND title=? AND message=? AND click_url=? ORDER BY created_at ASC LIMIT 1",
		a.Title, a.Message, a.ClickURL,
	)
	if len(existing) == 1 {
		return existing[0], true, nil
	}
	if strings.TrimSpace(a.ID) == "" {
		a.ID = newAlertID()
	}
	if strings.TrimSpace(a.Priority) == "" {
		a.Priority = "default"
	}
	if strings.TrimSpace(a.Reason) == "" {
		a.Reason = "quiet_hours"
	}
	if strings.TrimSpace(a.CreatedAt) == "" {
		a.CreatedAt = Now()
	}
	a.State = "queued"
	_, err := s.exec(
		`INSERT INTO queued_alerts(`+alertCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.ID, a.AgentID, a.Title, a.Message, a.Priority, a.ClickURL,
		a.Harness, a.ThreadID, a.CaseID, a.Reason, a.DeliverAt, a.State,
		a.Attempts, a.NextTry, a.LastError, a.Channels, a.CreatedAt, a.SentAt,
	)
	if err != nil {
		return QueuedAlert{}, false, err
	}
	return a, false, nil
}

// DueQueuedAlerts returns queued alerts whose deliver_at and retry backoff are due at or before now.
func (s *Store) DueQueuedAlerts(now time.Time, limit int) []QueuedAlert {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	stamp := Stamp(now)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.alertsWhere(
		"WHERE state='queued' AND deliver_at<=? AND (next_try='' OR next_try<=?) ORDER BY deliver_at ASC, created_at ASC LIMIT ?",
		stamp, stamp, limit,
	)
}

// ListQueuedAlerts returns alerts filtered by state (or all recent alerts when state is empty).
func (s *Store) ListQueuedAlerts(state string, limit int) []QueuedAlert {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state = strings.TrimSpace(state)
	if state != "" {
		return s.alertsWhere("WHERE state=? ORDER BY deliver_at ASC, created_at ASC LIMIT ?", state, limit)
	}
	return s.alertsWhere("ORDER BY created_at DESC LIMIT ?", limit)
}

// CountQueuedAlerts returns the number of alerts currently waiting in the queue.
func (s *Store) CountQueuedAlerts() int {
	var n int
	_ = s.DB.QueryRow("SELECT COUNT(*) FROM queued_alerts WHERE state='queued'").Scan(&n)
	return n
}

// MarkAlertSent transitions one queued alert to sent atomically so it is never delivered twice.
func (s *Store) MarkAlertSent(id string, channels []string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.exec(
		"UPDATE queued_alerts SET state='sent', channels=?, sent_at=?, last_error='', next_try='', attempts=attempts+1 WHERE id=? AND state='queued'",
		strings.Join(channels, ","), Stamp(now), id,
	)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// MarkAlertRetry records a failed delivery attempt and either schedules a retry or marks the alert failed.
// It returns true when maxAttempts was reached and the alert transitioned to state='failed'.
func (s *Store) MarkAlertRetry(id, errMsg string, maxAttempts int, nextTry time.Time) bool {
	if maxAttempts <= 0 {
		maxAttempts = 10
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var attempts int
	if err := s.DB.QueryRow("SELECT attempts FROM queued_alerts WHERE id=? AND state='queued'", id).Scan(&attempts); err != nil {
		return false
	}
	nextAttempts := attempts + 1
	errMsg = Clip(strings.TrimSpace(errMsg), 300)
	if nextAttempts >= maxAttempts {
		_, _ = s.exec(
			"UPDATE queued_alerts SET state='failed', attempts=?, last_error=?, next_try='' WHERE id=? AND state='queued'",
			nextAttempts, errMsg, id,
		)
		return true
	}
	_, _ = s.exec(
		"UPDATE queued_alerts SET attempts=?, last_error=?, next_try=? WHERE id=? AND state='queued'",
		nextAttempts, errMsg, Stamp(nextTry), id,
	)
	return false
}

// CancelQueuedAlert cancels one pending queued alert.
func (s *Store) CancelQueuedAlert(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.exec("UPDATE queued_alerts SET state='cancelled' WHERE id=? AND state='queued'", id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// PruneOldAlerts removes finished (sent/failed/cancelled) alerts older than cutoff. Pending queued alerts are kept.
func (s *Store) PruneOldAlerts(cutoff string) int64 {
	res, err := s.exec(
		"DELETE FROM queued_alerts WHERE state IN ('sent','failed','cancelled') AND COALESCE(NULLIF(sent_at,''), created_at) < ?",
		cutoff,
	)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return n
}
