package cases

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Default runtime limits for the Shepherd kernel.
const (
	DefaultMaxRunningActors = 3
	DefaultLeaseTTL         = 15 * time.Minute
	DefaultLockTTL          = 15 * time.Minute
)

// ErrCapacityReached is returned when MaxRunningActors is already active.
var ErrCapacityReached = errors.New("global max running actors capacity reached")

// ErrResourceLocked is returned when a required resource lock (e.g., Chrome profile) is held by another case.
var ErrResourceLocked = errors.New("resource lock already held by another active case")

// ErrCaseBlocked is returned when a case cannot dispatch due to blocked_by, defer_until, unknown effects, or option_group conflict.
var ErrCaseBlocked = errors.New("case is not eligible for dispatch")

// Lock represents a runtime TTL lock in the locks table.
type Lock struct {
	ResourceKey   string `json:"resource_key"`
	CaseID        string `json:"case_id"`
	OwnerThreadID string `json:"owner_thread_id"`
	ExpiresAt     string `json:"expires_at"`
	CreatedAt     string `json:"created_at"`
}

// AcquireLock acquires a TTL lock for resourceKey (e.g. "chrome:Default").
// Re-acquiring by the same case_id refreshes the TTL. Expired locks are reclaimed automatically.
func (s *Store) AcquireLock(resourceKey, caseID, ownerThreadID string, ttl time.Duration) (*Lock, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.acquireLockLocked(resourceKey, caseID, ownerThreadID, ttl)
}

func (s *Store) acquireLockLocked(resourceKey, caseID, ownerThreadID string, ttl time.Duration) (*Lock, error) {
	resourceKey = strings.TrimSpace(resourceKey)
	if resourceKey == "" || caseID == "" {
		return nil, fmt.Errorf("resource_key and case_id are required")
	}
	if ttl <= 0 {
		ttl = DefaultLockTTL
	}
	now := s.clockNow()
	nowStr := Stamp(now)
	expStr := Stamp(now.Add(ttl))

	// Purge expired lock for this resource first.
	_, _ = s.DB.Exec("DELETE FROM locks WHERE resource_key=? AND expires_at <= ?", resourceKey, nowStr)

	var cur Lock
	err := s.DB.QueryRow(`SELECT resource_key, case_id, owner_thread_id, expires_at, created_at
		FROM locks WHERE resource_key=?`, resourceKey).Scan(
		&cur.ResourceKey, &cur.CaseID, &cur.OwnerThreadID, &cur.ExpiresAt, &cur.CreatedAt)
	if err == nil {
		if cur.CaseID != caseID {
			return &cur, fmt.Errorf("%w: %s held by %s until %s", ErrResourceLocked, resourceKey, cur.CaseID, cur.ExpiresAt)
		}
		// Same case refreshes TTL.
		_, err = s.DB.Exec(`UPDATE locks SET owner_thread_id=?, expires_at=? WHERE resource_key=?`,
			ownerThreadID, expStr, resourceKey)
		if err != nil {
			return nil, err
		}
		cur.OwnerThreadID = ownerThreadID
		cur.ExpiresAt = expStr
		return &cur, nil
	}
	l := Lock{
		ResourceKey:   resourceKey,
		CaseID:        caseID,
		OwnerThreadID: ownerThreadID,
		ExpiresAt:     expStr,
		CreatedAt:     nowStr,
	}
	_, err = s.DB.Exec(`INSERT INTO locks(resource_key, case_id, owner_thread_id, expires_at, created_at)
		VALUES(?,?,?,?,?)`, l.ResourceKey, l.CaseID, l.OwnerThreadID, l.ExpiresAt, l.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// ReleaseLock releases resourceKey if owned by caseID (or unconditionally if caseID == "").
func (s *Store) ReleaseLock(resourceKey, caseID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if caseID == "" {
		_, err := s.DB.Exec("DELETE FROM locks WHERE resource_key=?", resourceKey)
		return err
	}
	_, err := s.DB.Exec("DELETE FROM locks WHERE resource_key=? AND case_id=?", resourceKey, caseID)
	return err
}

// ExpireLocks removes all locks whose expires_at <= now and returns how many were cleared.
func (s *Store) ExpireLocks() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.expireLocksLocked()
}

func (s *Store) expireLocksLocked() int {
	res, err := s.DB.Exec("DELETE FROM locks WHERE expires_at <= ?", s.nowStamp())
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return int(n)
}

// ListLocks returns all active (unexpired) locks.
func (s *Store) ListLocks() ([]Lock, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.DB.Query(`SELECT resource_key, case_id, owner_thread_id, expires_at, created_at
		FROM locks WHERE expires_at > ? ORDER BY resource_key ASC`, s.nowStamp())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Lock{}
	for rows.Next() {
		var l Lock
		if err := rows.Scan(&l.ResourceKey, &l.CaseID, &l.OwnerThreadID, &l.ExpiresAt, &l.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// DispatchCase transitions a queued Case to running while enforcing:
//   - global cap (maxActors, default 3)
//   - optional Chrome profile lock (1 per profile, resource_key "chrome:<profile>")
//   - blocked_by dependency completion
//   - defer_until check
//   - zero unknown/dispatching effects on the case
//   - option_group_id mutual exclusion
func (s *Store) DispatchCase(caseID, harness, threadID, chromeProfile string, maxActors int, leaseTTL time.Duration) (*Case, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if maxActors <= 0 {
		maxActors = DefaultMaxRunningActors
	}
	if leaseTTL <= 0 {
		leaseTTL = DefaultLeaseTTL
	}
	s.expireLocksLocked()

	c, err := s.getCaseLocked(caseID)
	if err != nil {
		return nil, err
	}
	if c.Status != StatusQueued {
		return nil, fmt.Errorf("%w: case %s is in status %s", ErrCaseBlocked, c.ID, c.Status)
	}
	now := s.clockNow()
	nowStr := Stamp(now)
	if c.DeferUntil != "" && c.DeferUntil > nowStr {
		return nil, fmt.Errorf("%w: case %s is deferred until %s", ErrCaseBlocked, c.ID, c.DeferUntil)
	}
	if c.BlockedBy != "" {
		dep, derr := s.getCaseLocked(c.BlockedBy)
		if derr == nil && dep.Status != StatusDone {
			return nil, fmt.Errorf("%w: case %s is blocked by %s (%s)", ErrCaseBlocked, c.ID, dep.ID, dep.Status)
		}
	}
	// Do not dispatch while unconfirmed/unknown effects exist.
	var pendingEff int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM effects WHERE case_id=? AND state IN ('unknown','dispatching')`, c.ID).Scan(&pendingEff)
	if pendingEff > 0 {
		return nil, fmt.Errorf("%w: case %s has %d unconfirmed effect(s); reconcile first", ErrCaseBlocked, c.ID, pendingEff)
	}
	// Check option_group_id conflict with running or confirmed sibling.
	if c.OptionGroupID != "" {
		var sib int
		_ = s.DB.QueryRow(`SELECT COUNT(*) FROM cases WHERE option_group_id=? AND id!=? AND status='running'`,
			c.OptionGroupID, c.ID).Scan(&sib)
		if sib > 0 {
			return nil, fmt.Errorf("%w: sibling in option_group %s is already running", ErrOptionGroupConflict, c.OptionGroupID)
		}
	}
	// Global cap (max running actors).
	var running int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM cases WHERE status='running'`).Scan(&running)
	if running >= maxActors {
		return nil, fmt.Errorf("%w: %d/%d actors running", ErrCapacityReached, running, maxActors)
	}
	// Per-Chrome profile cap (1 per profile).
	if strings.TrimSpace(chromeProfile) != "" {
		if _, lerr := s.acquireLockLocked("chrome:"+strings.TrimSpace(chromeProfile), c.ID, threadID, leaseTTL); lerr != nil {
			return nil, lerr
		}
	}

	c.Status = StatusRunning
	c.OwnerHarness = firstNonEmpty(harness, c.OwnerHarness)
	c.OwnerThreadID = threadID
	c.LeaseExpiresAt = Stamp(now.Add(leaseTTL))
	c.UpdatedAt = nowStr
	if _, err := s.DB.Exec(`UPDATE cases SET status=?, owner_harness=?, owner_thread_id=?,
		lease_expires_at=?, updated_at=? WHERE id=?`,
		c.Status, c.OwnerHarness, c.OwnerThreadID, c.LeaseExpiresAt, c.UpdatedAt, c.ID); err != nil {
		return nil, err
	}
	_ = s.appendEventLocked(c.ID, "dispatch", firstNonEmpty(c.OwnerHarness, "shepherd"),
		fmt.Sprintf("Dispatched to %s (lease until %s)", c.OwnerHarness, c.LeaseExpiresAt),
		map[string]any{"harness": c.OwnerHarness, "thread_id": threadID, "chrome_profile": chromeProfile})
	_ = s.renderQueueMDLocked()
	return c, nil
}

// CanDispatch checks whether caseID is eligible to dispatch without mutating DB state.
// Call this before spawning an Actor thread so ineligible cases never waste resources.
func (s *Store) CanDispatch(caseID string, maxActors int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if maxActors <= 0 {
		maxActors = DefaultMaxRunningActors
	}
	s.expireLocksLocked()
	c, err := s.getCaseLocked(caseID)
	if err != nil {
		return err
	}
	if c.Status != StatusQueued {
		return fmt.Errorf("%w: case %s is in status %s", ErrCaseBlocked, c.ID, c.Status)
	}
	nowStr := s.nowStamp()
	if c.DeferUntil != "" && c.DeferUntil > nowStr {
		return fmt.Errorf("%w: case %s is deferred until %s", ErrCaseBlocked, c.ID, c.DeferUntil)
	}
	if c.NextCheckAt != "" && c.NextCheckAt > nowStr {
		return fmt.Errorf("%w: case %s next_check_at %s not due", ErrCaseBlocked, c.ID, c.NextCheckAt)
	}
	if c.BlockedBy != "" {
		dep, derr := s.getCaseLocked(c.BlockedBy)
		if derr == nil && dep.Status != StatusDone {
			return fmt.Errorf("%w: case %s is blocked by %s (%s)", ErrCaseBlocked, c.ID, dep.ID, dep.Status)
		}
	}
	var pendingEff int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM effects WHERE case_id=? AND state IN ('unknown','dispatching')`, c.ID).Scan(&pendingEff)
	if pendingEff > 0 {
		return fmt.Errorf("%w: case %s has %d unconfirmed effect(s); reconcile first", ErrCaseBlocked, c.ID, pendingEff)
	}
	if c.OptionGroupID != "" {
		var sib int
		_ = s.DB.QueryRow(`SELECT COUNT(*) FROM cases WHERE option_group_id=? AND id!=? AND status='running'`,
			c.OptionGroupID, c.ID).Scan(&sib)
		if sib > 0 {
			return fmt.Errorf("%w: sibling in option_group %s is already running", ErrOptionGroupConflict, c.OptionGroupID)
		}
	}
	// Prevent duplicate rapid re-dispatch of a case that was just dispatched or errored within 5 minutes.
	cooldownCutoff := Stamp(s.clockNow().Add(-5 * time.Minute))
	var recentDispatch int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM case_events
		WHERE case_id=? AND kind IN ('dispatch','dispatch_error') AND created_at > ?`, c.ID, cooldownCutoff).Scan(&recentDispatch)
	if recentDispatch > 0 {
		return fmt.Errorf("%w: case %s is in 5m dispatch cooldown", ErrCaseBlocked, c.ID)
	}
	var running int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM cases WHERE status='running'`).Scan(&running)
	if running >= maxActors {
		return fmt.Errorf("%w: %d/%d actors running", ErrCapacityReached, running, maxActors)
	}
	return nil
}

// TickReport summarizes one Shepherd tick pass.
type TickReport struct {
	ExpiredLocks      int             `json:"expired_locks"`
	Reconciled        ReconcileReport `json:"reconciled"`
	LeasesNudged      int             `json:"leases_nudged"`
	LeasesFailedOver  int             `json:"leases_failed_over"`
	LeasesDiagnosed   int             `json:"leases_diagnosed"`
	DeferredWoken     int             `json:"deferred_woken"`
	ExpectationsFired int             `json:"expectations_fired"`
	WaitingChased     int             `json:"waiting_chased"`
	VerifiersTriggered int            `json:"verifiers_triggered"`
	DiagnosesTriggered int            `json:"diagnoses_triggered"`
	NotificationsSent  int            `json:"notifications_sent"`
	Dispatched        int             `json:"dispatched"`
	CollectorsStarted  int             `json:"collectors_started"`
	BackupRan          bool            `json:"backup_ran"`
	EventsPruned       int             `json:"events_pruned,omitempty"`
}

// Shepherd runs periodic lease checks, effect reconciliation, deferred wakes,
// expectation checks, waiting chases, config-driven hooks, scheduled collectors, and backups.
type Shepherd struct {
	Store          *Store
	Probe          ReconcileProbe
	MaxActors      int
	LeaseTTL       time.Duration
	IgnoreConfig   bool // set true in deterministic replay fixtures
	SyncCollectors bool // set true in tests to run due collectors synchronously
	NudgeFunc             func(ctx context.Context, c Case) error
	VerifyFunc            func(ctx context.Context, c Case, proofRef string) error
	PreApprovalVerifyFunc func(ctx context.Context, c Case, reasonCode, detail string) (verified bool, action, summary, whyNeeded, reason, harness string, err error)
	DiagnoseFunc          func(ctx context.Context, c Case, reason string) error
	NotifyFunc            func(ctx context.Context, n Notification) (channel string, err error)
	DispatchFn     func(ctx context.Context, c Case) (harness, threadID, chromeProfile string, err error)

	collectorMu  sync.Mutex
	collectorSem chan struct{}
}

// NewShepherd constructs a Shepherd with sensible defaults.
func NewShepherd(st *Store) *Shepherd {
	return &Shepherd{
		Store:        st,
		Probe:        DefaultReconcileProbe{},
		MaxActors:    DefaultMaxRunningActors,
		LeaseTTL:     DefaultLeaseTTL,
		collectorSem: make(chan struct{}, 2),
	}
}

// Tick executes one deterministic Shepherd pass.
func (sh *Shepherd) Tick(ctx context.Context) (TickReport, error) {
	rep := TickReport{}
	st := sh.Store
	var cfg Config
	if !sh.IgnoreConfig {
		cfg = LoadConfig(st.Dir)
		if cfg.MaxActors > 0 {
			sh.MaxActors = cfg.MaxActors
		}
		if cfg.LeaseMinutes > 0 {
			sh.LeaseTTL = time.Duration(cfg.LeaseMinutes) * time.Minute
		}
	}
	if sh.MaxActors <= 0 {
		sh.MaxActors = DefaultMaxRunningActors
	}
	if sh.LeaseTTL <= 0 {
		sh.LeaseTTL = DefaultLeaseTTL
	}

	// 1. Expire stale TTL locks and auto-prune any expired life-map events ($0 no-op when none expired).
	rep.ExpiredLocks = st.ExpireLocks()
	if pruned, perr := PruneExpiredLifeEvents(st.Dir, st.clockNow()); perr == nil {
		rep.EventsPruned = pruned
	}

	// 2. Reconcile any unknown / stale dispatching effects before lease failover or dispatch.
	rec, err := st.ReconcileUnknownEffects(ctx, sh.Probe)
	if err != nil {
		return rep, err
	}
	rep.Reconciled = rec

	// 3. Check overdue running leases (15m default): nudge once -> failover after effects check -> attempt 3 diagnosis/blocked.
	now := st.clockNow()
	nowStr := Stamp(now)
	overdue := sh.findOverdueLeases(nowStr)
	for _, c := range overdue {
		nudges := sh.countCaseEvents(c.ID, "lease_nudge")
		if nudges == 0 && c.Attempts < 2 {
			// Nudge once and extend lease by one window.
			if sh.NudgeFunc != nil {
				_ = sh.NudgeFunc(ctx, c)
			} else if !sh.IgnoreConfig && cfg.NudgeCmd != "" {
				_ = sh.runNudgeCmd(ctx, cfg.NudgeCmd, c)
			}
			newExp := Stamp(now.Add(sh.LeaseTTL))
			st.mu.Lock()
			_, _ = st.DB.Exec(`UPDATE cases SET lease_expires_at=?, updated_at=? WHERE id=?`, newExp, nowStr, c.ID)
			_ = st.appendEventLocked(c.ID, "lease_nudge", "shepherd",
				fmt.Sprintf("Lease expired; nudged %s (%s), extended to %s", c.OwnerHarness, c.OwnerThreadID, newExp),
				map[string]any{"old_lease": c.LeaseExpiresAt, "new_lease": newExp})
			st.mu.Unlock()
			rep.LeasesNudged++
			continue
		}
		// Second expiry (or already retried): mark any dispatching effects unknown, reconcile, then fail over or diagnose.
		st.mu.Lock()
		_, _ = st.DB.Exec(`UPDATE effects SET state=?, evidence=?, updated_at=? WHERE case_id=? AND state='dispatching'`,
			EffectUnknown, "lease expired before confirmation", nowStr, c.ID)
		_, _ = st.DB.Exec("DELETE FROM locks WHERE case_id=?", c.ID)
		st.mu.Unlock()

		_, _ = st.ReconcileUnknownEffects(ctx, sh.Probe)

		st.mu.Lock()
		var stillUnknown int
		_ = st.DB.QueryRow(`SELECT COUNT(*) FROM effects WHERE case_id=? AND state='unknown'`, c.ID).Scan(&stillUnknown)
		nextAttempts := c.Attempts + 1
		if stillUnknown > 0 {
			// Cannot fail over blindly while an external effect is unknown: hold in waiting.
			_, _ = st.DB.Exec(`UPDATE cases SET status=?, lease_expires_at=?, attempts=?, updated_at=? WHERE id=?`,
				StatusWaiting, "", nextAttempts, nowStr, c.ID)
			_ = st.appendEventLocked(c.ID, "lease_hold", "shepherd",
				fmt.Sprintf("Lease expired with %d unknown effect(s); holding in waiting until reconciled", stillUnknown), nil)
			rep.LeasesFailedOver++
		} else if nextAttempts >= 3 {
			// Attempt 3 -> diagnosis / blocked.
			_, _ = st.DB.Exec(`UPDATE cases SET status=?, lease_expires_at=?, attempts=?, updated_at=? WHERE id=?`,
				StatusBlocked, "", nextAttempts, nowStr, c.ID)
			_ = st.appendEventLocked(c.ID, "lease_diagnose", "shepherd",
				fmt.Sprintf("Case reached %d attempts after lease expiry; routed to diagnosis", nextAttempts), nil)
			rep.LeasesDiagnosed++
		} else {
			// Safe failover to alternate harness.
			alt := alternateHarness(c.OwnerHarness, "")
			_, _ = st.DB.Exec(`UPDATE cases SET status=?, owner_harness=?, owner_thread_id=?,
				lease_expires_at=?, attempts=?, updated_at=? WHERE id=?`,
				StatusQueued, alt, "", "", nextAttempts, nowStr, c.ID)
			_ = st.appendEventLocked(c.ID, "lease_failover", "shepherd",
				fmt.Sprintf("Lease expired after nudge; safely failing over from %s to %s (attempt %d)", c.OwnerHarness, alt, nextAttempts),
				map[string]any{"from_harness": c.OwnerHarness, "to_harness": alt, "attempts": nextAttempts})
			rep.LeasesFailedOver++
		}
		_ = st.renderQueueMDLocked()
		st.mu.Unlock()
	}

	// 4. Wake deferred cases whose defer_until <= now.
	rep.DeferredWoken = sh.wakeDeferredByTime(nowStr)

	// 5. Evaluate active absence expectations past expected_by + tolerance_sec.
	rep.ExpectationsFired = sh.evaluateAbsenceExpectations(now)

	// 6. Trigger independent cross-harness Close Verifier (waiting) and Pre-Approval Verifier (blocked policy_blocked).
	if sh.VerifyFunc != nil || sh.PreApprovalVerifyFunc != nil || (!sh.IgnoreConfig && cfg.VerifyCmd != "") {
		rep.VerifiersTriggered = sh.triggerPendingVerifiers(ctx, cfg)
	}

	// 6b. Trigger one-shot Diagnosis agent on cases blocked due to repeated failures (never on human-approval blocks).
	if sh.DiagnoseFunc != nil || (!sh.IgnoreConfig && cfg.DiagnoseCmd != "") {
		rep.DiagnosesTriggered = sh.triggerPendingDiagnoses(ctx, cfg)
	}

	// 7. Chase waiting cases past next_check_at.
	rep.WaitingChased = sh.chaseWaitingCases(now)

	// 8. Deliver pending notifications only when an explicit NotifyFunc or config notify_cmd is wired.
	if sh.NotifyFunc != nil || (!sh.IgnoreConfig && cfg.NotifyCmd != "") {
		rep.NotificationsSent = sh.deliverPendingNotifications(ctx, cfg, now)
	}

	// 9. Dispatch eligible queued cases via DispatchFn or config.yaml dispatch_cmd.
	dispatchFn := sh.DispatchFn
	if dispatchFn == nil && !sh.IgnoreConfig && cfg.DispatchCmd != "" {
		cmdStr := cfg.DispatchCmd
		dispatchFn = func(cctx context.Context, c Case) (string, string, string, error) {
			return sh.runDispatchCmd(cctx, cmdStr, c)
		}
	}
	if dispatchFn != nil {
		queued, _ := st.ListCases(CaseFilter{Status: StatusQueued, Limit: 50})
		for _, c := range queued {
			if cerr := st.CanDispatch(c.ID, sh.MaxActors); cerr != nil {
				if errors.Is(cerr, ErrCapacityReached) {
					break
				}
				continue
			}
			harness, threadID, chromeProfile, derr := dispatchFn(ctx, c)
			if derr != nil {
				continue
			}
			if _, err := st.DispatchCase(c.ID, harness, threadID, chromeProfile, sh.MaxActors, sh.LeaseTTL); err == nil {
				rep.Dispatched++
			} else if errors.Is(err, ErrCapacityReached) {
				break
			}
		}
	}

	// 10. Run scheduled collectors from config.yaml (and record all schedules in jobs table).
	if !sh.IgnoreConfig && len(cfg.Collectors) > 0 {
		rep.CollectorsStarted = sh.runDueCollectors(ctx, cfg, now)
	}

	// 11. Run built-in daily backup job if backup_dir is configured and no custom daily_backup collector exists.
	if !sh.IgnoreConfig && cfg.BackupDir != "" && !hasCollectorNamed(cfg.Collectors, "daily_backup") {
		rep.BackupRan = sh.runDueBackup(cfg, now)
	}

	_ = st.UpsertJob(Job{
		JobName:     "shepherd",
		IntervalSec: 60,
		NextRunAt:   Stamp(now.Add(60 * time.Second)),
		LockPID:     os.Getpid(),
		LastStatus:  "ok",
		UpdatedAt:   nowStr,
	})
	return rep, nil
}

// errDispatchSkipped is returned internally when dispatch_cmd intentionally skips a Case (e.g. ask_first or pacing).
var errDispatchSkipped = errors.New("dispatch skipped by policy")

func (sh *Shepherd) runDispatchCmd(ctx context.Context, cmdStr string, c Case) (string, string, string, error) {
	tctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	payload, _ := json.Marshal(c)
	cmd := exec.CommandContext(tctx, "/bin/sh", "-c", cmdStr)
	cmd.Dir = sh.Store.Dir
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Env = append(os.Environ(),
		"LANDLINE_LIFELINE_DIR="+sh.Store.Dir,
		"LANDLINE_LIFE_DIR="+sh.Store.Dir,
		"LANDLINE_CASE_ID="+c.ID,
		"LANDLINE_CASE_MANDATE="+c.Mandate,
		"LANDLINE_CASE_PRIORITY="+c.Priority,
		"LANDLINE_CASE_PLAYBOOK="+c.PlaybookRef,
		"LANDLINE_CASE_HARNESS="+c.OwnerHarness,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = sh.Store.AppendEvent(c.ID, "dispatch_error", "shepherd",
			fmt.Sprintf("dispatch_cmd failed: %v (%s)", err, strings.TrimSpace(stderr.String())), nil)
		return "", "", "", err
	}
	var resp struct {
		Skip          bool   `json:"skip"`
		Reason        string `json:"reason"`
		Harness       string `json:"harness"`
		ThreadID      string `json:"thread_id"`
		ChromeProfile string `json:"chrome_profile"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &resp); err != nil {
		// Allow plain single-line output if script only returned a thread ID or failed cleanly.
		return "", "", "", fmt.Errorf("invalid dispatch_cmd JSON: %w (%s)", err, strings.TrimSpace(stdout.String()))
	}
	if resp.Skip {
		// Apply a quiet cooldown so Shepherd does not re-invoke dispatch_cmd every 60s for skipped/externally-owned cases.
		cooldown := 15 * time.Minute
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Reason)), "owned_by_existing_thread") {
			cooldown = 24 * time.Hour
		}
		nextAt := Stamp(sh.Store.clockNow().Add(cooldown))
		sh.Store.mu.Lock()
		_, _ = sh.Store.DB.Exec(`UPDATE cases SET next_check_at=?, updated_at=? WHERE id=? AND status='queued'`,
			nextAt, sh.Store.nowStamp(), c.ID)
		_ = sh.Store.appendEventLocked(c.ID, "dispatch_skipped", "shepherd",
			fmt.Sprintf("Skipped dispatch (%s); next check %s", firstNonEmpty(resp.Reason, "policy"), nextAt),
			map[string]any{"reason": resp.Reason, "next_check_at": nextAt})
		sh.Store.mu.Unlock()
		return "", "", "", fmt.Errorf("%w: %s", errDispatchSkipped, resp.Reason)
	}
	return firstNonEmpty(resp.Harness, c.OwnerHarness), resp.ThreadID, resp.ChromeProfile, nil
}

func (sh *Shepherd) runNudgeCmd(ctx context.Context, cmdStr string, c Case) error {
	tctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	payload, _ := json.Marshal(c)
	cmd := exec.CommandContext(tctx, "/bin/sh", "-c", cmdStr)
	cmd.Dir = sh.Store.Dir
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Env = append(os.Environ(),
		"LANDLINE_LIFELINE_DIR="+sh.Store.Dir,
		"LANDLINE_LIFE_DIR="+sh.Store.Dir,
		"LANDLINE_CASE_ID="+c.ID,
		"LANDLINE_OWNER_HARNESS="+c.OwnerHarness,
		"LANDLINE_OWNER_THREAD_ID="+c.OwnerThreadID,
	)
	return cmd.Run()
}

func (sh *Shepherd) triggerPendingVerifiers(ctx context.Context, cfg Config) int {
	triggered := 0
	// Pass A: Close Verification on StatusWaiting cases.
	if sh.VerifyFunc != nil || (!sh.IgnoreConfig && cfg.VerifyCmd != "") {
		waiting, err := sh.Store.ListCases(CaseFilter{Status: StatusWaiting, Limit: 50})
		if err == nil {
			for _, c := range waiting {
				evs, _ := sh.Store.ListEvents(c.ID, 200)
				var latestCompletedExitID int64
				var latestVerifyID int64
				var completedProof string
				for _, ev := range evs {
					if (ev.Kind == "verify" || ev.Kind == "verify_dispatched") && ev.ID > latestVerifyID {
						latestVerifyID = ev.ID
					}
					if ev.Kind == "exit" {
						var d map[string]any
						if json.Unmarshal([]byte(ev.DetailJSON), &d) == nil && d["exit_status"] == ExitCompleted {
							if ev.ID > latestCompletedExitID {
								latestCompletedExitID = ev.ID
								if pr, ok := d["proof_ref"].(string); ok && pr != "" {
									completedProof = pr
								} else {
									completedProof = "completed"
								}
							}
						}
					}
				}
				if latestCompletedExitID == 0 || completedProof == "" || latestVerifyID > latestCompletedExitID {
					continue
				}
				var verr error
				var verifyOut bytes.Buffer
				if sh.VerifyFunc != nil {
					verr = sh.VerifyFunc(ctx, c, completedProof)
				} else if cfg.VerifyCmd != "" {
					tctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
					payload, _ := json.Marshal(map[string]any{
						"verify_mode":       "close",
						"case":              c,
						"proof_ref":         completedProof,
						"suggested_harness": alternateHarness(c.OwnerHarness, ""),
					})
					cmd := exec.CommandContext(tctx, "/bin/sh", "-c", cfg.VerifyCmd)
					cmd.Dir = sh.Store.Dir
					cmd.Stdin = bytes.NewReader(payload)
					cmd.Stdout = &verifyOut
					cmd.Env = append(os.Environ(),
						"LANDLINE_LIFELINE_DIR="+sh.Store.Dir,
						"LANDLINE_LIFE_DIR="+sh.Store.Dir,
						"LANDLINE_CASE_ID="+c.ID,
						"LANDLINE_VERIFY_MODE=close",
						"LANDLINE_PROOF_REF="+completedProof,
						"LANDLINE_VERIFIER_HARNESS="+alternateHarness(c.OwnerHarness, ""),
					)
					verr = cmd.Run()
					cancel()
				}
				if verr == nil {
					// Support headless/synchronous verify_cmd: if it already closed or rejected the Case via CLI,
					// or returned {"verified": true, "harness": "...", "proof_ref": "..."}, finalize cleanly.
					if refreshed, gerr := sh.Store.GetCase(c.ID); gerr == nil && refreshed.Status != StatusWaiting {
						triggered++
						continue
					}
					var vresp struct {
						Verified bool   `json:"verified"`
						Harness  string `json:"harness"`
						ProofRef string `json:"proof_ref"`
					}
					if raw := bytes.TrimSpace(verifyOut.Bytes()); len(raw) > 0 && json.Unmarshal(raw, &vresp) == nil && vresp.Verified {
						vh := firstNonEmpty(vresp.Harness, alternateHarness(c.OwnerHarness, ""))
						vp := firstNonEmpty(vresp.ProofRef, completedProof)
						if _, cerr := sh.Store.VerifyClose(c.ID, vh, vp); cerr == nil {
							triggered++
							continue
						}
					}
					_ = sh.Store.AppendEvent(c.ID, "verify_dispatched", "shepherd",
						fmt.Sprintf("Dispatched independent verifier (%s) for proof %s", alternateHarness(c.OwnerHarness, ""), completedProof),
						map[string]any{"proof_ref": completedProof})
					triggered++
				}
			}
		}
	}

	// Pass B: Pre-Approval Cross-Family Verification Gate on StatusBlocked (policy_blocked) cases.
	if sh.PreApprovalVerifyFunc != nil || (!sh.IgnoreConfig && cfg.VerifyCmd != "") {
		blocked, err := sh.Store.ListCases(CaseFilter{Status: StatusBlocked, Limit: 50})
		if err == nil {
			for _, c := range blocked {
				evs, _ := sh.Store.ListEvents(c.ID, 200)
				var latestExitID int64
				var latestExitStatus, latestReasonCode, latestDetail, latestProofRef string
				var latestPreApprovalID int64
				for _, ev := range evs {
					if (ev.Kind == "approval_verified" || ev.Kind == "pre_approval_verify_dispatched") && ev.ID > latestPreApprovalID {
						latestPreApprovalID = ev.ID
					}
					if ev.Kind == "exit" && ev.ID > latestExitID {
						var d map[string]any
						if json.Unmarshal([]byte(ev.DetailJSON), &d) == nil {
							latestExitID = ev.ID
							latestExitStatus, _ = d["exit_status"].(string)
							latestReasonCode, _ = d["reason_code"].(string)
							latestDetail, _ = d["detail"].(string)
							latestProofRef, _ = d["proof_ref"].(string)
						}
					}
				}
				if latestExitID == 0 || latestExitStatus != ExitPolicyBlocked ||
					strings.EqualFold(strings.TrimSpace(latestReasonCode), "harness_refusal") ||
					latestPreApprovalID > latestExitID {
					continue
				}

				suggested := alternateHarness(c.OwnerHarness, "")
				var vresp struct {
					Verified        *bool  `json:"verified"`
					Action          string `json:"action"`
					Reason          string `json:"reason"`
					Summary         string `json:"summary"`
					WhyNeeded       string `json:"why_needed"`
					Harness         string `json:"harness"`
					VerifierHarness string `json:"verifier_harness"`
				}
				var verr error
				if sh.PreApprovalVerifyFunc != nil {
					v, act, sum, why, rsn, h, ferr := sh.PreApprovalVerifyFunc(ctx, c, latestReasonCode, latestDetail)
					verr = ferr
					if ferr == nil {
						vresp.Verified = &v
						vresp.Action = act
						vresp.Summary = sum
						vresp.WhyNeeded = why
						vresp.Reason = rsn
						vresp.Harness = h
					}
				} else if cfg.VerifyCmd != "" {
					tctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
					payload, _ := json.Marshal(map[string]any{
						"verify_mode":       "pre_approval",
						"case":              c,
						"proof_ref":         latestProofRef,
						"reason_code":       latestReasonCode,
						"detail":            latestDetail,
						"suggested_harness": suggested,
					})
					var verifyOut bytes.Buffer
					cmd := exec.CommandContext(tctx, "/bin/sh", "-c", cfg.VerifyCmd)
					cmd.Dir = sh.Store.Dir
					cmd.Stdin = bytes.NewReader(payload)
					cmd.Stdout = &verifyOut
					cmd.Env = append(os.Environ(),
						"LANDLINE_LIFELINE_DIR="+sh.Store.Dir,
						"LANDLINE_LIFE_DIR="+sh.Store.Dir,
						"LANDLINE_CASE_ID="+c.ID,
						"LANDLINE_VERIFY_MODE=pre_approval",
						"LANDLINE_REASON_CODE="+latestReasonCode,
						"LANDLINE_PROOF_REF="+latestProofRef,
						"LANDLINE_VERIFIER_HARNESS="+suggested,
					)
					verr = cmd.Run()
					cancel()
					if verr == nil {
						if raw := bytes.TrimSpace(verifyOut.Bytes()); len(raw) > 0 {
							_ = json.Unmarshal(raw, &vresp)
						}
					}
				}
				if verr != nil {
					continue
				}
				// If verify_cmd already handled the transition directly via CLI (e.g. verify-approval, drop, retry), respect it.
				if refreshed, gerr := sh.Store.GetCase(c.ID); gerr == nil && refreshed.Status != StatusBlocked {
					triggered++
					continue
				}
				var postApproval int
				sh.Store.mu.Lock()
				_ = sh.Store.DB.QueryRow(`SELECT COUNT(*) FROM case_events WHERE case_id=? AND kind='approval_verified' AND id > ?`, c.ID, latestExitID).Scan(&postApproval)
				sh.Store.mu.Unlock()
				if postApproval > 0 {
					triggered++
					continue
				}

				if vresp.Verified != nil {
					vh := firstNonEmpty(vresp.Harness, suggested)
					if *vresp.Verified {
						if _, aerr := sh.Store.VerifyApproval(c.ID, vh, vresp.Summary, vresp.WhyNeeded, latestReasonCode); aerr == nil {
							triggered++
						}
					} else if strings.EqualFold(strings.TrimSpace(vresp.Action), "drop") {
						rsn := firstNonEmpty(strings.TrimSpace(vresp.Reason), "false positive / already resolved")
						if _, derr := sh.Store.ApplyAction(c.ID, ActionInput{
							Action: "drop",
							Note:   "pre-approval-verifier: " + rsn,
							Actor:  vh,
						}); derr == nil {
							triggered++
						}
					} else {
						rsn := firstNonEmpty(strings.TrimSpace(vresp.Reason), "pre-approval fact-check failed")
						if _, rerr := sh.Store.RejectPreApproval(c.ID, vh, rsn); rerr == nil {
							triggered++
						}
					}
					continue
				}
				// Async verifier dispatched without immediate verdict JSON: mark dispatched to avoid duplicate spawns.
				actualVerifier := firstNonEmpty(vresp.VerifierHarness, firstNonEmpty(vresp.Harness, suggested))
				_ = sh.Store.AppendEvent(c.ID, "pre_approval_verify_dispatched", "shepherd",
					fmt.Sprintf("Dispatched independent pre-approval verifier (%s)", actualVerifier),
					map[string]any{"reason_code": latestReasonCode, "verifier_harness": actualVerifier, "suggested_harness": suggested})
				triggered++
			}
		}
	}
	return triggered
}

func (sh *Shepherd) triggerPendingDiagnoses(ctx context.Context, cfg Config) int {
	blocked, err := sh.Store.ListCases(CaseFilter{Status: StatusBlocked, Limit: 50})
	if err != nil {
		return 0
	}
	triggered := 0
	for _, c := range blocked {
		evs, _ := sh.Store.ListEvents(c.ID, 200)
		sort.Slice(evs, func(i, j int) bool { return evs[i].ID < evs[j].ID })

		var latestFailureTriggerID int64
		var latestDiagnoseID int64
		var latestHumanBlockID int64
		var triggerReason string
		consecNoProgress := 0

		for _, ev := range evs {
			switch ev.Kind {
			case "diagnose_dispatched":
				latestDiagnoseID = ev.ID
				consecNoProgress = 0
			case "lease_diagnose":
				latestFailureTriggerID = ev.ID
				triggerReason = "lease_diagnose"
			case "status_change":
				var d map[string]any
				_ = json.Unmarshal([]byte(ev.DetailJSON), &d)
				act, _ := d["action"].(string)
				if strings.Contains(strings.ToLower(ev.Summary), "max verifier retries") {
					latestFailureTriggerID = ev.ID
					triggerReason = "max_verifier_retries"
				} else if act == "retry" || act == "approve" {
					consecNoProgress = 0
				}
			case "exit":
				var d map[string]any
				_ = json.Unmarshal([]byte(ev.DetailJSON), &d)
				es, _ := d["exit_status"].(string)
				rc, _ := d["reason_code"].(string)
				switch es {
				case ExitNoProgress:
					consecNoProgress++
					if consecNoProgress >= 2 {
						latestFailureTriggerID = ev.ID
						triggerReason = "repeated_no_progress"
					}
				case ExitPolicyBlocked:
					consecNoProgress = 0
					if !strings.EqualFold(strings.TrimSpace(rc), "harness_refusal") {
						latestHumanBlockID = ev.ID
					}
				case ExitMissingFact, ExitAuthRequired:
					consecNoProgress = 0
					latestHumanBlockID = ev.ID
				default:
					consecNoProgress = 0
				}
			}
		}

		if latestFailureTriggerID == 0 || latestFailureTriggerID <= latestDiagnoseID || latestFailureTriggerID <= latestHumanBlockID {
			continue
		}

		suggested := alternateHarness(c.OwnerHarness, "")
		var derr error
		if sh.DiagnoseFunc != nil {
			derr = sh.DiagnoseFunc(ctx, c, triggerReason)
		} else if cfg.DiagnoseCmd != "" {
			tctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			payload, _ := json.Marshal(map[string]any{
				"case":              c,
				"reason":            triggerReason,
				"suggested_harness": suggested,
			})
			cmd := exec.CommandContext(tctx, "/bin/sh", "-c", cfg.DiagnoseCmd)
			cmd.Dir = sh.Store.Dir
			cmd.Stdin = bytes.NewReader(payload)
			cmd.Env = append(os.Environ(),
				"LANDLINE_LIFELINE_DIR="+sh.Store.Dir,
				"LANDLINE_LIFE_DIR="+sh.Store.Dir,
				"LANDLINE_CASE_ID="+c.ID,
				"LANDLINE_DIAGNOSE_REASON="+triggerReason,
				"LANDLINE_DIAGNOSE_HARNESS="+suggested,
			)
			derr = cmd.Run()
			cancel()
		}
		if derr == nil {
			_ = sh.Store.AppendEvent(c.ID, "diagnose_dispatched", "shepherd",
				fmt.Sprintf("Dispatched diagnosis agent (%s) for %s", suggested, triggerReason),
				map[string]any{"reason": triggerReason, "suggested_harness": suggested})
			triggered++
		}
	}
	return triggered
}

func (sh *Shepherd) deliverPendingNotifications(ctx context.Context, cfg Config, now time.Time) int {
	since24 := Stamp(now.Add(-24 * time.Hour))
	locNow := now.In(time.Local)
	dayStart := Stamp(time.Date(locNow.Year(), locNow.Month(), locNow.Day(), 0, 0, 0, 0, time.Local).UTC())
	maxNonP0 := cfg.MaxNonP0PerDay
	if maxNonP0 <= 0 {
		maxNonP0 = 3
	}

	sh.Store.mu.Lock()
	var sentToday int
	_ = sh.Store.DB.QueryRow(`SELECT COUNT(*) FROM notifications WHERE severity NOT IN ('p0_now','digest') AND delivered_channel != '' AND delivered_channel NOT LIKE 'skipped%' AND created_at >= ?`, dayStart).Scan(&sentToday)
	rows, err := sh.Store.DB.Query(`SELECT id, short_id, case_id, story_hash, severity, title, body, deep_link, delivered_channel, read_at, created_at
		FROM notifications WHERE delivered_channel = '' AND created_at >= ? ORDER BY id ASC LIMIT 20`, since24)
	if err != nil {
		sh.Store.mu.Unlock()
		return 0
	}
	var pending []Notification
	for rows.Next() {
		var n Notification
		if rows.Scan(&n.ID, &n.ShortID, &n.CaseID, &n.StoryHash, &n.Severity, &n.Title, &n.Body, &n.DeepLink, &n.DeliveredChannel, &n.ReadAt, &n.CreatedAt) == nil {
			pending = append(pending, n)
		}
	}
	rows.Close()
	sh.Store.mu.Unlock()

	localHour := now.In(time.Local).Hour()
	inQuiet := localHour >= 22 || localHour < 8
	sent := 0
	for _, n := range pending {
		if n.Severity == PriorityP0Now {
			// p0_now always breaks through 24/7.
		} else if n.Severity == "digest" {
			// Daily digest has its own 1/day story_hash dedupe and respects quiet hours, without being blocked by maxNonP0.
			if inQuiet {
				continue
			}
		} else if sentToday >= maxNonP0 || inQuiet {
			continue
		}
		var ch string
		var skipped bool
		var sentTitle, sentBody, sentLink string
		var derr error
		if sh.NotifyFunc != nil {
			ch, derr = sh.NotifyFunc(ctx, n)
		} else if cfg.NotifyCmd != "" {
			tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			payload, _ := json.Marshal(n)
			var notifyOut bytes.Buffer
			cmd := exec.CommandContext(tctx, "/bin/sh", "-c", cfg.NotifyCmd)
			cmd.Dir = sh.Store.Dir
			cmd.Stdin = bytes.NewReader(payload)
			cmd.Stdout = &notifyOut
			cmd.Env = append(os.Environ(),
				"LANDLINE_LIFELINE_DIR="+sh.Store.Dir,
				"LANDLINE_LIFE_DIR="+sh.Store.Dir,
				"LANDLINE_CASE_ID="+n.CaseID,
				"LANDLINE_NOTIFY_SEVERITY="+n.Severity,
				"LANDLINE_NOTIFY_SHORT_ID="+n.ShortID,
			)
			derr = cmd.Run()
			cancel()
			if derr == nil {
				raw := bytes.TrimSpace(notifyOut.Bytes())
				var resp struct {
					OK        *bool  `json:"ok"`
					Delivered *bool  `json:"delivered"`
					Deferred  bool   `json:"deferred"`
					Channel   string `json:"channel"`
					Reason    string `json:"reason"`
					SentTitle string `json:"sent_title"`
					SentBody  string `json:"sent_body"`
					DeepLink  string `json:"deep_link"`
				}
				if len(raw) > 0 && json.Unmarshal(raw, &resp) == nil {
					if resp.Deferred {
						// Deferred (e.g. quiet hours or daily cap): keep delivered_channel='' so Shepherd retries later.
						ch = ""
					} else if resp.Delivered != nil && !*resp.Delivered {
						// Permanent non-deferred skip (e.g. unsupported severity): mark skipped without burning daily cap.
						skipped = true
						if strings.TrimSpace(resp.Reason) != "" {
							ch = "skipped:" + strings.TrimSpace(resp.Reason)
						} else {
							ch = "skipped"
						}
					} else {
						ch = firstNonEmpty(resp.Channel, "notify_cmd")
						sentTitle = strings.TrimSpace(resp.SentTitle)
						sentBody = strings.TrimSpace(resp.SentBody)
						sentLink = strings.TrimSpace(resp.DeepLink)
					}
				} else {
					ch = "notify_cmd"
				}
			}
		}
		if derr == nil && ch != "" {
			sh.Store.mu.Lock()
			if !skipped && (sentTitle != "" || sentBody != "" || sentLink != "") {
				_, _ = sh.Store.DB.Exec(`UPDATE notifications SET delivered_channel=?, title=?, body=?, deep_link=? WHERE id=?`,
					ch, firstNonEmpty(sentTitle, n.Title), firstNonEmpty(sentBody, n.Body), firstNonEmpty(sentLink, n.DeepLink), n.ID)
			} else {
				_, _ = sh.Store.DB.Exec(`UPDATE notifications SET delivered_channel=? WHERE id=?`, ch, n.ID)
			}
			sh.Store.mu.Unlock()
			if !skipped {
				sent++
				if n.Severity != PriorityP0Now && n.Severity != "digest" {
					sentToday++
				}
			}
		}
	}
	return sent
}

func hasCollectorNamed(cols []CollectorConfig, name string) bool {
	for _, c := range cols {
		if strings.EqualFold(c.Name, name) && c.Enabled {
			return true
		}
	}
	return false
}

func (sh *Shepherd) runDueCollectors(ctx context.Context, cfg Config, now time.Time) int {
	nowStr := Stamp(now)
	started := 0
	for _, col := range cfg.Collectors {
		if !col.Enabled || strings.TrimSpace(col.Cmd) == "" {
			continue
		}
		jobName := "collector:" + col.Name
		cur := sh.Store.GetJob(jobName)
		if cur == nil {
			// Register in jobs table immediately so schedule visibility is instant.
			_ = sh.Store.UpsertJob(Job{
				JobName:     jobName,
				IntervalSec: col.IntervalSec,
				NextRunAt:   nowStr,
				LastStatus:  "scheduled",
				UpdatedAt:   nowStr,
			})
			cur = sh.Store.GetJob(jobName)
		}
		// Skip if still running (PID alive) or not due yet.
		if cur != nil && cur.LockPID > 1 && cur.LastStatus == "running" && syscall.Kill(cur.LockPID, 0) == nil {
			continue
		}
		if cur != nil && cur.NextRunAt != "" && cur.NextRunAt > nowStr {
			continue
		}
		if sh.SyncCollectors {
			sh.executeCollector(ctx, jobName, col)
			started++
			continue
		}
		// Non-blocking bounded concurrency (max 2 collectors running at once).
		sh.collectorMu.Lock()
		if sh.collectorSem == nil {
			sh.collectorSem = make(chan struct{}, 2)
		}
		sem := sh.collectorSem
		sh.collectorMu.Unlock()
		select {
		case sem <- struct{}{}:
			started++
			go func(jn string, cc CollectorConfig) {
				defer func() { <-sem }()
				sh.executeCollector(context.Background(), jn, cc)
			}(jobName, col)
		default:
			// Pool saturated for this tick; remaining due collectors run on next tick.
			return started
		}
	}
	return started
}

func (sh *Shepherd) executeCollector(ctx context.Context, jobName string, col CollectorConfig) {
	timeout := time.Duration(col.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(tctx, "/bin/sh", "-c", col.Cmd)
	cmd.Dir = sh.Store.Dir
	cmd.Env = append(os.Environ(), "LANDLINE_LIFELINE_DIR="+sh.Store.Dir, "LANDLINE_LIFE_DIR="+sh.Store.Dir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	startStr := sh.Store.nowStamp()
	if err := cmd.Start(); err != nil {
		_ = sh.Store.UpsertJob(Job{
			JobName:     jobName,
			IntervalSec: col.IntervalSec,
			NextRunAt:   Stamp(sh.Store.clockNow().Add(time.Duration(col.IntervalSec) * time.Second)),
			LockPID:     0,
			LastStatus:  "error",
			LastError:   err.Error(),
			UpdatedAt:   startStr,
		})
		return
	}
	_ = sh.Store.UpsertJob(Job{
		JobName:     jobName,
		IntervalSec: col.IntervalSec,
		LockPID:     cmd.Process.Pid,
		LastStatus:  "running",
		UpdatedAt:   startStr,
	})

	runErr := cmd.Wait()
	endNow := sh.Store.clockNow()
	nextRun := Stamp(endNow.Add(time.Duration(col.IntervalSec) * time.Second))
	if runErr != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = runErr.Error()
		}
		if len(errMsg) > 400 {
			errMsg = errMsg[:400]
		}
		_ = sh.Store.UpsertJob(Job{
			JobName:     jobName,
			IntervalSec: col.IntervalSec,
			NextRunAt:   nextRun,
			LockPID:     0,
			LastStatus:  "error",
			LastError:   errMsg,
			UpdatedAt:   Stamp(endNow),
		})
		return
	}

	lastErr := ""
	if col.Ingest && len(bytes.TrimSpace(stdout.Bytes())) > 0 {
		if sum, ierr := sh.Store.IngestJSONL(bytes.NewReader(stdout.Bytes())); ierr != nil {
			lastErr = ierr.Error()
		} else if sum != nil && len(sum.Errors) > 0 {
			lastErr = sum.Errors[0]
		}
	}
	status := "ok"
	if lastErr != "" {
		status = "warn"
	}
	_ = sh.Store.UpsertJob(Job{
		JobName:     jobName,
		IntervalSec: col.IntervalSec,
		NextRunAt:   nextRun,
		LockPID:     0,
		LastStatus:  status,
		LastError:   lastErr,
		UpdatedAt:   Stamp(endNow),
	})
}

func (sh *Shepherd) runDueBackup(cfg Config, now time.Time) bool {
	nowStr := Stamp(now)
	interval := cfg.BackupIntervalSec
	if interval <= 0 {
		interval = 86400
	}
	cur := sh.Store.GetJob("backup")
	if cur != nil && cur.NextRunAt != "" && cur.NextRunAt > nowStr {
		return false
	}
	if !IsBackupDestMounted(cfg.BackupDir) {
		_ = sh.Store.UpsertJob(Job{
			JobName:     "backup",
			IntervalSec: interval,
			NextRunAt:   Stamp(now.Add(time.Hour)),
			LastStatus:  "skipped_unmounted",
			LastError:   "backup destination volume not mounted: " + cfg.BackupDir,
			UpdatedAt:   nowStr,
		})
		return false
	}
	_, err := BackupDB(sh.Store.Dir, cfg.BackupDir)
	if err != nil {
		_ = sh.Store.UpsertJob(Job{
			JobName:     "backup",
			IntervalSec: interval,
			NextRunAt:   Stamp(now.Add(time.Hour)),
			LastStatus:  "error",
			LastError:   err.Error(),
			UpdatedAt:   nowStr,
		})
		return false
	}
	_ = PruneBackups(cfg.BackupDir, cfg.BackupRetainDaily, cfg.BackupRetainWeekly)
	_ = sh.Store.UpsertJob(Job{
		JobName:     "backup",
		IntervalSec: interval,
		NextRunAt:   Stamp(now.Add(time.Duration(interval) * time.Second)),
		LastStatus:  "ok",
		UpdatedAt:   nowStr,
	})
	return true
}

func (sh *Shepherd) findOverdueLeases(nowStr string) []Case {
	sh.Store.mu.Lock()
	defer sh.Store.mu.Unlock()
	rows, err := sh.Store.DB.Query(`SELECT `+caseCols+` FROM cases
		WHERE status='running' AND lease_expires_at != '' AND lease_expires_at <= ?`, nowStr)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []Case{}
	for rows.Next() {
		if c, err := scanCase(rows); err == nil {
			out = append(out, *c)
		}
	}
	return out
}

func (sh *Shepherd) countCaseEvents(caseID, kind string) int {
	sh.Store.mu.Lock()
	defer sh.Store.mu.Unlock()
	var n int
	_ = sh.Store.DB.QueryRow(`SELECT COUNT(*) FROM case_events WHERE case_id=? AND kind=?`, caseID, kind).Scan(&n)
	return n
}

func (sh *Shepherd) wakeDeferredByTime(nowStr string) int {
	sh.Store.mu.Lock()
	defer sh.Store.mu.Unlock()
	rows, err := sh.Store.DB.Query(`SELECT id, defer_until FROM cases
		WHERE status IN ('queued','waiting') AND defer_until != '' AND defer_until <= ?`, nowStr)
	if err != nil {
		return 0
	}
	type pair struct{ id, until string }
	var due []pair
	for rows.Next() {
		var p pair
		if rows.Scan(&p.id, &p.until) == nil {
			due = append(due, p)
		}
	}
	rows.Close()
	for _, p := range due {
		_, _ = sh.Store.DB.Exec(`UPDATE cases SET status='queued', defer_until='', updated_at=? WHERE id=?`, nowStr, p.id)
		_ = sh.Store.appendEventLocked(p.id, "wake", "shepherd",
			fmt.Sprintf("Woke deferred case (defer_until %s reached)", p.until), map[string]any{"trigger": "date"})
	}
	if len(due) > 0 {
		_ = sh.Store.renderQueueMDLocked()
	}
	return len(due)
}

func (sh *Shepherd) evaluateAbsenceExpectations(now time.Time) int {
	sh.Store.mu.Lock()
	defer sh.Store.mu.Unlock()
	active, err := sh.Store.listExpectationsLocked("active")
	if err != nil {
		return 0
	}
	nowStr := Stamp(now)
	fired := 0
	for _, ex := range active {
		if ex.Mode != "absence" || ex.ExpectedBy == "" {
			continue
		}
		expTime, perr := ParseTime(ex.ExpectedBy)
		if perr != nil {
			continue
		}
		deadline := expTime.Add(time.Duration(ex.ToleranceSec) * time.Second)
		if now.Before(deadline) {
			_, _ = sh.Store.DB.Exec(`UPDATE expectations SET last_checked_at=? WHERE id=?`, nowStr, ex.ID)
			continue
		}
		// Absence missed past tolerance: mark missed and open chase Case idempotently via dedupe_key.
		_, _ = sh.Store.DB.Exec(`UPDATE expectations SET status='missed', last_checked_at=?, updated_at=? WHERE id=?`,
			nowStr, nowStr, ex.ID)
		_, _, _ = sh.Store.openCaseLocked(Case{
			Mandate:   normalizeMandate(ex.Mandate),
			Title:     "Chase missing expectation: " + ex.Title,
			Priority:  PriorityP1High,
			Status:    StatusQueued,
			DedupeKey: "expectation:" + ex.ID,
			DueAt:     Stamp(now.Add(48 * time.Hour)),
		})
		fired++
	}
	return fired
}

func (sh *Shepherd) chaseWaitingCases(now time.Time) int {
	sh.Store.mu.Lock()
	defer sh.Store.mu.Unlock()
	nowStr := Stamp(now)
	rows, err := sh.Store.DB.Query(`SELECT id, next_check_at FROM cases
		WHERE status='waiting' AND next_check_at != '' AND next_check_at <= ?`, nowStr)
	if err != nil {
		return 0
	}
	type pair struct{ id, at string }
	var due []pair
	for rows.Next() {
		var p pair
		if rows.Scan(&p.id, &p.at) == nil {
			due = append(due, p)
		}
	}
	rows.Close()
	for _, p := range due {
		// Don't requeue if case still has unknown effects.
		var unk int
		_ = sh.Store.DB.QueryRow(`SELECT COUNT(*) FROM effects WHERE case_id=? AND state='unknown'`, p.id).Scan(&unk)
		if unk > 0 {
			_, _ = sh.Store.DB.Exec(`UPDATE cases SET next_check_at=?, updated_at=? WHERE id=?`, Stamp(now.Add(15*time.Minute)), nowStr, p.id)
			continue
		}
		_, _ = sh.Store.DB.Exec(`UPDATE cases SET status='queued', next_check_at='', updated_at=? WHERE id=?`, nowStr, p.id)
		_ = sh.Store.appendEventLocked(p.id, "chase", "shepherd", "Waiting chase due; requeued for follow-up", nil)
	}
	if len(due) > 0 {
		_ = sh.Store.renderQueueMDLocked()
	}
	return len(due)
}

// WakeByEvent wakes deferred/waiting cases matching wake_entity_key (and optional wake_event_type),
// and triggers active `presence` Standing Orders matching entity_key.
func (s *Store) WakeByEvent(entityKey, eventType, summary string) (wokenCases []string, matchedExpectations []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entityKey = strings.TrimSpace(entityKey)
	if entityKey == "" {
		return nil, nil
	}
	nowStr := s.nowStamp()

	// 1. Wake matching deferred/waiting cases.
	rows, err := s.DB.Query(`SELECT id, wake_event_type FROM cases
		WHERE status IN ('queued','waiting') AND wake_entity_key=?`, entityKey)
	if err == nil {
		type item struct{ id, evType string }
		var items []item
		for rows.Next() {
			var it item
			if rows.Scan(&it.id, &it.evType) == nil {
				items = append(items, it)
			}
		}
		rows.Close()
		for _, it := range items {
			if it.evType != "" && eventType != "" && !strings.EqualFold(it.evType, eventType) {
				continue
			}
			_, _ = s.DB.Exec(`UPDATE cases SET status='queued', defer_until='', wake_entity_key='', wake_event_type='', updated_at=? WHERE id=?`,
				nowStr, it.id)
			_ = s.appendEventLocked(it.id, "wake", "event",
				fmt.Sprintf("Woke by event %s (%s): %s", entityKey, eventType, summary),
				map[string]any{"entity_key": entityKey, "event_type": eventType})
			wokenCases = append(wokenCases, it.id)
		}
	}

	// 2. Match active expectations (presence Standing Orders OR absence satisfaction).
	exList, _ := s.listExpectationsLocked("active")
	for _, ex := range exList {
		if !strings.EqualFold(ex.EntityKey, entityKey) {
			continue
		}
		if ex.Mode == "absence" {
			_, _ = s.DB.Exec(`UPDATE expectations SET status='matched', last_checked_at=?, updated_at=? WHERE id=?`,
				nowStr, nowStr, ex.ID)
			matchedExpectations = append(matchedExpectations, ex.ID)
			continue
		}
		// Presence Standing Order matched!
		_, _ = s.DB.Exec(`UPDATE expectations SET status='matched', last_checked_at=?, updated_at=? WHERE id=?`,
			nowStr, nowStr, ex.ID)
		if ex.OnMatch == "open_case" || ex.OnMatch == "execute_standing_order" {
			_, _, _ = s.openCaseLocked(Case{
				Mandate:   normalizeMandate(ex.Mandate),
				Title:     "Standing Order matched: " + ex.Title,
				Priority:  PriorityP0Now,
				Status:    StatusQueued,
				DedupeKey: "standing:" + ex.ID,
				ValueUSD:  ex.SpendEnvelopeUSD,
			})
		}
		matchedExpectations = append(matchedExpectations, ex.ID)
	}
	if len(wokenCases) > 0 || len(matchedExpectations) > 0 {
		_ = s.renderQueueMDLocked()
	}
	return wokenCases, matchedExpectations
}

// Serve runs the separate-process Shepherd daemon loop with an exclusive flock on cases-serve.lock.
func (sh *Shepherd) Serve(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		interval = 60 * time.Second
	}
	lockPath := filepath.Join(sh.Store.Dir, "cases-serve.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open shepherd lock: %w", err)
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lf.Close()
		return fmt.Errorf("another landline lifeline serve instance is already running for %s", sh.Store.Dir)
	}
	defer func() {
		_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
		lf.Close()
	}()
	pidPath := filepath.Join(sh.Store.Dir, "cases-serve.pid")
	_ = os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600)
	defer os.Remove(pidPath)

	// Run one immediate tick on boot.
	_, _ = sh.Tick(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			_, _ = sh.Tick(ctx)
		}
	}
}

// DaemonStatus checks whether a separate `landline cases serve` process is alive for dir.
type DaemonStatus struct {
	Running  bool   `json:"running"`
	PID      int    `json:"pid"`
	LastTick string `json:"last_tick"`
}

// CheckDaemonStatus inspects cases-serve.pid and jobs["shepherd"].
func (s *Store) CheckDaemonStatus() DaemonStatus {
	ds := DaemonStatus{}
	if j := s.GetJob("shepherd"); j != nil {
		ds.LastTick = j.UpdatedAt
	}
	b, err := os.ReadFile(filepath.Join(s.Dir, "cases-serve.pid"))
	if err != nil {
		return ds
	}
	var pid int
	if _, err := fmt.Sscan(strings.TrimSpace(string(b)), &pid); err == nil && pid > 1 {
		if syscall.Kill(pid, 0) == nil {
			ds.Running = true
			ds.PID = pid
		}
	}
	return ds
}

// IngestSummary summarizes records ingested via the collector JSONL protocol.
type IngestSummary struct {
	Cases         int      `json:"cases"`
	Facts         int      `json:"facts"`
	Expectations  int      `json:"expectations"`
	Runs          int      `json:"runs"`
	Notifications int      `json:"notifications"`
	Improvements  int      `json:"improvements"`
	Telemetry     int      `json:"telemetry"`
	Cursors       int      `json:"cursors"`
	Wakes         int      `json:"wakes"`
	LifeEvents    int      `json:"life_events"`
	Errors        []string `json:"errors,omitempty"`
}

// IngestJSONL parses newline-delimited collector JSON records and writes them into life.db / telemetry/.
// Supported record "type" values: case, fact, expectation, run, notification, improvement, quota, resources, cursor, wake_event.
func (s *Store) IngestJSONL(r io.Reader) (*IngestSummary, error) {
	sum := &IngestSummary{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var env struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: invalid JSON: %v", lineNo, err))
			continue
		}
		switch strings.ToLower(strings.TrimSpace(env.Type)) {
		case "case":
			var c Case
			if err := json.Unmarshal([]byte(line), &c); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
				continue
			}
			if _, _, err := s.OpenCase(c); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
			} else {
				sum.Cases++
			}
		case "fact":
			var f Fact
			if err := json.Unmarshal([]byte(line), &f); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
				continue
			}
			if _, err := s.UpsertFact(f); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
			} else {
				sum.Facts++
			}
		case "expectation":
			var ex Expectation
			if err := json.Unmarshal([]byte(line), &ex); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
				continue
			}
			if _, err := s.UpsertExpectation(ex); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
			} else {
				sum.Expectations++
			}
		case "run":
			var run Run
			if err := json.Unmarshal([]byte(line), &run); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
				continue
			}
			if _, err := s.RecordRun(run); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
			} else {
				sum.Runs++
			}
		case "notification":
			var n Notification
			if err := json.Unmarshal([]byte(line), &n); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
				continue
			}
			if _, _, err := s.RecordNotification(n); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
			} else {
				sum.Notifications++
			}
		case "improvement":
			var imp Improvement
			if err := json.Unmarshal([]byte(line), &imp); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
				continue
			}
			if _, err := s.RecordImprovement(imp); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
			} else {
				sum.Improvements++
			}
		case "quota":
			if err := writeTelemetryFile(s.Dir, "quota.json", []byte(line)); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
			} else {
				sum.Telemetry++
			}
		case "resources":
			if err := writeTelemetryFile(s.Dir, "resources.json", []byte(line)); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
			} else {
				sum.Telemetry++
			}
		case "cursor":
			var cur struct {
				Key   string `json:"key"`
				Value string `json:"value"`
			}
			if err := json.Unmarshal([]byte(line), &cur); err != nil || cur.Key == "" {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: cursor requires key and value", lineNo))
				continue
			}
			if err := s.SetKV("cursor."+cur.Key, cur.Value); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
			} else {
				sum.Cursors++
			}
		case "life_event":
			var ev LifeMapEvent
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
				continue
			}
			if _, err := UpsertLifeMapEvent(s.Dir, ev); err != nil {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: %v", lineNo, err))
			} else {
				sum.LifeEvents++
			}
		case "wake_event":
			var ev struct {
				EntityKey string `json:"entity_key"`
				EventType string `json:"event_type"`
				Summary   string `json:"summary"`
			}
			if err := json.Unmarshal([]byte(line), &ev); err != nil || ev.EntityKey == "" {
				sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: wake_event requires entity_key", lineNo))
				continue
			}
			w, m := s.WakeByEvent(ev.EntityKey, ev.EventType, ev.Summary)
			sum.Wakes += len(w) + len(m)
		default:
			sum.Errors = append(sum.Errors, fmt.Sprintf("line %d: unknown record type %q", lineNo, env.Type))
		}
	}
	if err := sc.Err(); err != nil {
		return sum, err
	}
	return sum, nil
}

func writeTelemetryFile(dir, name string, data []byte) error {
	tdir := filepath.Join(dir, "telemetry")
	if err := os.MkdirAll(tdir, 0o700); err != nil {
		return err
	}
	target := filepath.Join(tdir, name)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}
