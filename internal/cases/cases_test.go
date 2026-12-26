package cases

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSchemaLifecycleAndQueueMD(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life")
	res, err := InitDir(dir)
	if err != nil {
		t.Fatalf("InitDir failed: %v", err)
	}
	if !res.GitReady || !res.PushBlocked {
		t.Fatalf("expected git ready with push blocked: %+v", res)
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("expected dir mode 0700, got %v (err=%v)", info.Mode().Perm(), err)
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	// Open case + dedupe_key uniqueness on open cases.
	c1, created, err := st.OpenCase(Case{
		Title:     "Verify monthly subscription invoice",
		Mandate:   MandateProtect,
		Priority:  PriorityP1High,
		DedupeKey: "inv:2026-12",
		ValueUSD:  49.50,
	})
	if err != nil || !created {
		t.Fatalf("OpenCase c1 failed: created=%v err=%v", created, err)
	}
	cDup, created2, err := st.OpenCase(Case{
		Title:     "Duplicate invoice check",
		DedupeKey: "inv:2026-12",
	})
	if err != nil || created2 || cDup.ID != c1.ID {
		t.Fatalf("expected dedupe hit %s, got id=%s created=%v err=%v", c1.ID, cDup.ID, created2, err)
	}

	// QUEUE.md should be auto-rendered with c1.
	qBytes, err := os.ReadFile(filepath.Join(dir, "QUEUE.md"))
	if err != nil || !strings.Contains(string(qBytes), c1.ID) {
		t.Fatalf("QUEUE.md missing %s: err=%v", c1.ID, err)
	}

	// Complete c1 -> dedupe_key can be reused for a fresh open Case.
	if _, err := st.ApplyAction(c1.ID, ActionInput{Action: "complete", Note: "refund posted"}); err != nil {
		t.Fatalf("complete failed: %v", err)
	}
	c2, created3, err := st.OpenCase(Case{
		Title:     "Re-opened invoice check",
		DedupeKey: "inv:2026-12",
	})
	if err != nil || !created3 || c2.ID == c1.ID {
		t.Fatalf("expected new case after close, got id=%s created=%v err=%v", c2.ID, created3, err)
	}

	// Dependency tree via CreateEventTree.
	parent, children, err := st.CreateEventTree("Relocate home office", MandateCreate, "G-focus", []string{"Compare leases", "Transfer utilities", "Update address"})
	if err != nil || len(children) != 3 {
		t.Fatalf("CreateEventTree failed: len=%d err=%v", len(children), err)
	}
	if children[1].ParentID != parent.ID || children[1].BlockedBy != children[0].ID {
		t.Fatalf("unexpected dependency link: %+v", children[1])
	}
	// Step 2 must not dispatch while Step 1 is still queued.
	if _, err := st.DispatchCase(children[1].ID, "codex", "th-1", "", 3, DefaultLeaseTTL); !errors.Is(err, ErrCaseBlocked) {
		t.Fatalf("expected ErrCaseBlocked for blocked child, got %v", err)
	}
}

func TestFTS5FactsAndImprovementsScope(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life")
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.UpsertFact(Fact{
		Topic:      "travel",
		Kind:       "preference",
		FactText:   "Prefers aisle seats on red-eye flights",
		Source:     "profile",
		Authority:  "user",
		TrustLevel: "high",
	}); err != nil {
		t.Fatalf("UpsertFact failed: %v", err)
	}
	if _, err := st.UpsertFact(Fact{
		Topic:        "travel",
		Kind:         "preference",
		FactText:     "Old superseded window seat preference",
		Source:       "archive",
		SupersededBy: "1",
	}); err != nil {
		t.Fatalf("UpsertFact superseded failed: %v", err)
	}

	got, err := st.RecallFacts("aisle flights", "", "", 10)
	if err != nil {
		t.Fatalf("RecallFacts failed: %v", err)
	}
	if len(got) != 1 || !strings.Contains(got[0].FactText, "aisle") {
		t.Fatalf("unexpected FTS5 results: %+v", got)
	}

	// Dual-track improvements (private vs landline_infra).
	if _, err := st.RecordImprovement(Improvement{
		Kind:        "playbook",
		TargetScope: ScopePrivate,
		Title:       "Add refund portal pitfall",
		GitCommit:   "abc1234",
		RevertCmd:   "landline cases rollback config abc1234",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordImprovement(Improvement{
		Kind:        "infra",
		TargetScope: ScopeLandlineInfra,
		Title:       "Harden Shepherd lock expiry query",
		GitCommit:   "def5678",
	}); err != nil {
		t.Fatal(err)
	}
	infra, err := st.ListImprovements(ScopeLandlineInfra, "", 20)
	if err != nil || len(infra) != 1 || infra[0].TargetScope != ScopeLandlineInfra {
		t.Fatalf("expected 1 landline_infra improvement, got %+v (err=%v)", infra, err)
	}
}

func TestAttentionBudgetAndIngestJSONL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life")
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Set clock to 14:00 local time (outside quiet hours).
	midday := time.Date(2026, 12, 16, 14, 0, 0, 0, time.Local).UTC()
	st.SetClock(func() time.Time { return midday })

	for i := 0; i < 4; i++ {
		_, push, err := st.RecordNotification(Notification{
			ShortID:          "#L-1",
			CaseID:           "L-1",
			StoryHash:        HashString(string(rune('a' + i))),
			Severity:         "normal",
			Title:            "Normal alert",
			DeliveredChannel: "ntfy",
		})
		if err != nil {
			t.Fatal(err)
		}
		if i < 3 && !push {
			t.Fatalf("expected push=true for alert %d", i)
		}
		if i == 3 && push {
			t.Fatalf("expected push=false after 3 non-p0 alerts/day")
		}
	}
	// p0_now always breaks through the daily cap.
	_, pushP0, err := st.RecordNotification(Notification{
		ShortID:          "#L-9",
		CaseID:           "L-9",
		StoryHash:        "p0-urgent-1",
		Severity:         PriorityP0Now,
		Title:            "Urgent compliance deadline",
		DeliveredChannel: "ntfy",
	})
	if err != nil || !pushP0 {
		t.Fatalf("expected p0_now to break through attention budget: push=%v err=%v", pushP0, err)
	}

	// Test JSONL collector ingestion.
	jsonl := strings.Join([]string{
		`{"type":"case","title":"Ingested case","mandate":"create","priority":"p1_high"}`,
		`{"type":"fact","topic":"billing","kind":"fact","fact_text":"Vendor invoice due on the 15th","source":"collector"}`,
		`{"type":"expectation","mode":"absence","title":"Monthly rebate","entity_key":"rebate:1","expected_by":"2026-12-20T00:00:00Z"}`,
		`{"type":"run","case_id":"L-1","role":"gate","harness":"jev","model_tier":"tier1","input_tokens":50000,"api_usd":0.0021}`,
		`{"type":"improvement","kind":"skill","target_scope":"landline_infra","title":"Improve replay output"}`,
		`{"type":"quota","daily_cap_usd":5.0,"pacing_band":"normal","est_sub_week_usd":12.5}`,
		`{"type":"resources","ram_status":"ok","ram_used_pct":45,"disk_free_gb":250}`,
		`{"type":"cursor","key":"landline_seq","value":"7423"}`,
	}, "\n")
	sum, err := st.IngestJSONL(strings.NewReader(jsonl))
	if err != nil {
		t.Fatalf("IngestJSONL failed: %v", err)
	}
	if sum.Cases != 1 || sum.Facts != 1 || sum.Expectations != 1 || sum.Runs != 1 || sum.Improvements != 1 || sum.Telemetry != 2 || sum.Cursors != 1 || len(sum.Errors) != 0 {
		t.Fatalf("unexpected ingest summary: %+v", sum)
	}
	if st.GetKV("cursor.landline_seq") != "7423" {
		t.Fatalf("expected cursor 7423, got %q", st.GetKV("cursor.landline_seq"))
	}
	if r := st.ResourcesSummary(); r.RAMStatus != "ok" || r.DiskFreeGB != 250 {
		t.Fatalf("unexpected resources summary: %+v", r)
	}
}

func TestFiveLayerRollbackAndDBReconcile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life")
	backupDir := filepath.Join(t.TempDir(), "backups")
	if _, err := InitDir(dir); err != nil {
		t.Fatal(err)
	}

	// Layer 2: Config change commit + rollback.
	cfgPath := filepath.Join(dir, "rules", "sample.yaml")
	if err := os.WriteFile(cfgPath, []byte("rule: test-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sha, err := CommitConfigChange(dir, "auto: add sample rule", "rules/sample.yaml")
	if err != nil || sha == "" {
		t.Fatalf("CommitConfigChange failed: sha=%q err=%v", sha, err)
	}
	if _, err := RollbackConfig(dir, sha); err != nil {
		t.Fatalf("RollbackConfig failed: %v", err)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("expected rules/sample.yaml reverted away")
	}

	// Layer 3: DB backup -> create post-backup confirmed effect -> rollback DB -> mandatory effects reconciliation preserves it!
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := st.OpenCase(Case{ID: "L-1", Title: "Send vendor notice", Mandate: MandateProtect})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	bk, err := BackupDB(dir, backupDir)
	if err != nil || bk.Integrity != "ok" {
		t.Fatalf("BackupDB failed: %+v err=%v", bk, err)
	}

	// After backup, send and confirm an effect.
	st2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st2.PrepareEffect(Effect{EffectKey: "eff-post-backup", CaseID: c.ID, Operation: "email_send", Target: "vendor@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st2.MarkEffectDispatching("eff-post-backup"); err != nil {
		t.Fatal(err)
	}
	if _, err := st2.ConfirmEffect("eff-post-backup", "provider-msg-77", "sent after backup"); err != nil {
		t.Fatal(err)
	}
	_ = st2.Close()

	// Rollback DB to pre-send snapshot: mandatory reconciliation MUST carry over & confirm eff-post-backup so it cannot be re-sent!
	rbDB, err := RollbackDB(context.Background(), dir, bk.SnapshotPath, DefaultReconcileProbe{})
	if err != nil {
		t.Fatalf("RollbackDB failed: %v", err)
	}
	if rbDB.Reconciled == nil || rbDB.Reconciled.Confirmed != 1 {
		t.Fatalf("expected mandatory post-restore reconciliation to confirm 1 post-snapshot effect, got %+v", rbDB.Reconciled)
	}
	st3, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st3.PrepareEffect(Effect{EffectKey: "eff-post-backup", CaseID: c.ID, Operation: "email_send", Target: "vendor@example.com"}); !errors.Is(err, ErrDuplicateEffect) {
		t.Fatalf("expected ErrDuplicateEffect after DB rollback reconciliation, got %v", err)
	}
	_ = st3.Close()

	// Layer 4: Gate rollback.
	if _, err := RollbackGate(dir, "v2"); err != nil {
		t.Fatal(err)
	}
	if _, err := RollbackGate(dir, "v1"); err != nil {
		t.Fatal(err)
	}
	st4, _ := Open(dir)
	if st4.GetKV("active_gate_version") != "v1" {
		t.Fatalf("expected gate version v1, got %q", st4.GetKV("active_gate_version"))
	}

	// Layer 5: Improvement rollback.
	if err := os.WriteFile(filepath.Join(dir, "rules", "imp.yaml"), []byte("enabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	impSHA, err := CommitConfigChange(dir, "auto: improvement I-1", "rules/imp.yaml")
	if err != nil {
		t.Fatal(err)
	}
	imp, err := st4.RecordImprovement(Improvement{
		ID:          "I-1",
		Kind:        "rule",
		TargetScope: ScopePrivate,
		Title:       "Test improvement",
		GitCommit:   impSHA,
		RevertCmd:   "landline cases rollback config " + impSHA,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = st4.Close()

	if _, err := RollbackImprovement(context.Background(), dir, imp.ID, DefaultReconcileProbe{}); err != nil {
		t.Fatalf("RollbackImprovement failed: %v", err)
	}
	st5, _ := Open(dir)
	defer st5.Close()
	imps, _ := st5.ListImprovements("", "reverted", 10)
	if len(imps) != 1 || imps[0].ID != "I-1" {
		t.Fatalf("expected I-1 marked reverted, got %+v", imps)
	}
}

func TestAllEightReplayFixtures(t *testing.T) {
	fixtures, err := filepath.Glob(filepath.Join("fixtures", "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(fixtures) != 8 {
		t.Fatalf("expected 8 synthetic replay fixtures, found %d: %v", len(fixtures), fixtures)
	}
	for _, f := range fixtures {
		t.Run(filepath.Base(f), func(t *testing.T) {
			rep, err := ReplayFile(f, filepath.Join(t.TempDir(), "replay"))
			if err != nil {
				t.Fatalf("ReplayFile(%s) error: %v", f, err)
			}
			if !rep.Passed {
				t.Fatalf("fixture %s failed: %v", f, rep.Failures)
			}
			if rep.Assertions == 0 {
				t.Fatalf("fixture %s had zero assertions", f)
			}
		})
	}
}

func TestConfigDrivenShepherdHooksCollectorsAndBackup(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life")
	backupDir := filepath.Join(t.TempDir(), "offdisk-backups")
	if _, err := InitDir(dir); err != nil {
		t.Fatal(err)
	}
	markerNudge := filepath.Join(dir, "nudge.marker")
	markerVerify := filepath.Join(dir, "verify.marker")
	markerNotify := filepath.Join(dir, "notify.marker")

	cfgText := "instance:\n" +
		"  backup_dir: \"" + backupDir + "\"\n" +
		"  backup_keep_daily: 2\n" +
		"caps:\n" +
		"  max_actors: 2\n" +
		"  lease_minutes: 10\n" +
		"hooks:\n" +
		"  dispatch_cmd: 'printf \"{\\\"harness\\\":\\\"codex\\\",\\\"thread_id\\\":\\\"th-auto-$LANDLINE_CASE_ID\\\"}\"'\n" +
		"  nudge_cmd: 'echo \"$LANDLINE_CASE_ID\" >> \"" + markerNudge + "\"'\n" +
		"  verify_cmd: 'echo \"$LANDLINE_CASE_ID:$LANDLINE_PROOF_REF\" >> \"" + markerVerify + "\"'\n" +
		"  notify_cmd: 'echo \"$LANDLINE_NOTIFY_SHORT_ID\" >> \"" + markerNotify + "\"'\n" +
		"collectors:\n" +
		"  sample_feed:\n" +
		"    cmd: 'printf \"{\\\"type\\\":\\\"fact\\\",\\\"topic\\\":\\\"ops\\\",\\\"kind\\\":\\\"fact\\\",\\\"fact_text\\\":\\\"Collector ran cleanly\\\",\\\"source\\\":\\\"sample_feed\\\"}\\n\"'\n" +
		"    interval_sec: 300\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := LoadConfig(dir)
	if cfg.MaxActors != 2 || cfg.LeaseMinutes != 10 || len(cfg.Collectors) != 1 || cfg.BackupDir != backupDir {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	clock := time.Date(2026, 12, 16, 14, 0, 0, 0, time.Local).UTC()
	st.SetClock(func() time.Time { return clock })

	// Open 3 queued cases -> max_actors=2 should dispatch exactly 2!
	c1, _, _ := st.OpenCase(Case{Title: "Case 1", Mandate: MandateProtect, Priority: PriorityP0Now})
	c2, _, _ := st.OpenCase(Case{Title: "Case 2", Mandate: MandateCreate, Priority: PriorityP1High})
	_, _, _ = st.OpenCase(Case{Title: "Case 3", Mandate: MandateCompound, Priority: PriorityP2Normal})

	// Record an urgent notification pending delivery.
	_, _, _ = st.RecordNotification(Notification{ShortID: "#L-1", CaseID: c1.ID, Severity: PriorityP0Now, Title: "Urgent notice"})

	sh := NewShepherd(st)
	sh.SyncCollectors = true
	rep, err := sh.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick 1 failed: %v", err)
	}
	if rep.Dispatched != 2 || rep.CollectorsStarted != 1 || !rep.BackupRan || rep.NotificationsSent != 1 {
		t.Fatalf("unexpected Tick 1 report: %+v", rep)
	}

	// Verify collector fact was ingested and jobs table populated.
	facts, _ := st.RecallFacts("Collector ran cleanly", "", "", 5)
	if len(facts) != 1 {
		t.Fatalf("expected collector fact ingested, got %+v", facts)
	}
	jobs, _ := st.ListJobs()
	jobNames := map[string]string{}
	for _, j := range jobs {
		jobNames[j.JobName] = j.LastStatus
	}
	if jobNames["collector:sample_feed"] != "ok" || jobNames["backup"] != "ok" || jobNames["shepherd"] != "ok" {
		t.Fatalf("unexpected jobs table: %+v", jobNames)
	}
	if b, err := os.ReadFile(markerNotify); err != nil || !strings.Contains(string(b), "#L-1") {
		t.Fatalf("notify_cmd did not run: err=%v body=%q", err, string(b))
	}

	// Complete c1 -> Tick triggers verify_cmd!
	if _, err := st.HandleActorExit(ActorExitInput{CaseID: c1.ID, Harness: "codex", ExitStatus: ExitCompleted, ProofRef: "proof:ok"}); err != nil {
		t.Fatal(err)
	}
	// Advance 11m -> c2 lease expires -> nudge_cmd runs!
	clock = clock.Add(11 * time.Minute)
	rep2, err := sh.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick 2 failed: %v", err)
	}
	if rep2.VerifiersTriggered != 1 || rep2.LeasesNudged != 1 {
		t.Fatalf("expected VerifiersTriggered=1 and LeasesNudged=1, got %+v", rep2)
	}
	if b, err := os.ReadFile(markerVerify); err != nil || !strings.Contains(string(b), c1.ID+":proof:ok") {
		t.Fatalf("verify_cmd marker missing: err=%v body=%q", err, string(b))
	}
	if b, err := os.ReadFile(markerNudge); err != nil || !strings.Contains(string(b), c2.ID) {
		t.Fatalf("nudge_cmd marker missing: err=%v body=%q", err, string(b))
	}
}

func TestNullableQuotaAndResourcesTelemetry(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life")
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Write telemetry with missing remaining_pct, turns instead of runs, and string calendar_busy_today.
	_ = os.MkdirAll(filepath.Join(dir, "telemetry"), 0o700)
	_ = os.WriteFile(filepath.Join(dir, "telemetry", "quota.json"), []byte(`{
		"daily_cap_usd": 2.0,
		"pacing_band": "normal",
		"harnesses": [
			{"harness": "antigravity", "remaining_pct": 85, "est_sub_usd": 3.0},
			{"harness": "codex", "est_sub_usd": 4.5}
		],
		"top_burners": [
			{"label": "inbox-triage", "harness": "codex", "est_sub_usd": 2.1, "turns": 14}
		]
	}`), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "telemetry", "resources.json"), []byte(`{
		"ram_status": "ok",
		"ram_used_pct": 22.5,
		"disk_free_gb": 250,
		"calendar_busy_today": "check_via_gcal",
		"cash_summary": "healthy"
	}`), 0o600)

	q := st.QuotaSummary()
	if len(q.Harnesses) != 2 {
		t.Fatalf("expected 2 harnesses, got %+v", q.Harnesses)
	}
	// Sorted alphabetically: antigravity, codex
	if q.Harnesses[0].RemainingPct == nil || *q.Harnesses[0].RemainingPct != 85 {
		t.Fatalf("expected antigravity remaining_pct=85, got %+v", q.Harnesses[0])
	}
	if q.Harnesses[1].RemainingPct != nil {
		t.Fatalf("expected codex remaining_pct=nil, got %v", *q.Harnesses[1].RemainingPct)
	}
	if len(q.TopBurners) != 1 || q.TopBurners[0].Runs != 14 {
		t.Fatalf("expected turns->runs mapping 14, got %+v", q.TopBurners)
	}

	r := st.ResourcesSummary()
	if r.CalendarBusyToday != nil {
		t.Fatalf("expected non-numeric calendar_busy_today to decode as nil, got %v", *r.CalendarBusyToday)
	}
	if r.RAMStatus != "ok" || r.DiskFreeGB != 250 {
		t.Fatalf("unexpected resources: %+v", r)
	}
}

func TestPolicyBlockedNoRerouteAndHeadlessVerify(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life")
	if _, err := InitDir(dir); err != nil {
		t.Fatal(err)
	}
	cfgText := "caps:\n" +
		"  max_actors: 3\n" +
		"hooks:\n" +
		"  dispatch_cmd: 'printf \"{\\\"skip\\\":true,\\\"reason\\\":\\\"owned_by_existing_thread:antigravity:abc\\\"}\"'\n" +
		"  verify_cmd: 'printf \"{\\\"verified\\\":true,\\\"harness\\\":\\\"claude-code\\\",\\\"proof_ref\\\":\\\"headless:ok\\\"}\"'\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgText), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	clock := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return clock })

	// 1. policy_blocked with outbound_human_contact, ask_first, or empty reason MUST go straight to blocked (0 reroute).
	for _, reason := range []string{"outbound_human_contact", "ask_first", "spend_limit", ""} {
		c, _, _ := st.OpenCase(Case{Title: "Policy case " + reason, Mandate: MandateCreate})
		_, _ = st.DispatchCase(c.ID, "codex", "th-p", "", 3, DefaultLeaseTTL)
		out, err := st.HandleActorExit(ActorExitInput{
			CaseID:     c.ID,
			Harness:    "codex",
			ExitStatus: ExitPolicyBlocked,
			ReasonCode: reason,
		})
		if err != nil || out.NewStatus != StatusBlocked || out.NextAction != "needs_user" {
			t.Fatalf("reason=%q: expected immediate StatusBlocked/needs_user, got out=%+v err=%v", reason, out, err)
		}
	}

	// 2. policy_blocked with reason_code=harness_refusal reroutes ONCE, then blocks on 2nd refusal.
	cr, _, _ := st.OpenCase(Case{Title: "Harness refusal case", Mandate: MandateProtect})
	_, _ = st.DispatchCase(cr.ID, "antigravity", "th-r1", "", 3, DefaultLeaseTTL)
	out1, err := st.HandleActorExit(ActorExitInput{CaseID: cr.ID, Harness: "antigravity", ExitStatus: ExitPolicyBlocked, ReasonCode: "harness_refusal"})
	if err != nil || out1.NewStatus != StatusQueued || out1.NextAction != "reroute" {
		t.Fatalf("first harness_refusal should reroute once, got out=%+v err=%v", out1, err)
	}
	_, _ = st.DispatchCase(cr.ID, "claude-code", "th-r2", "", 3, DefaultLeaseTTL)
	out2, err := st.HandleActorExit(ActorExitInput{CaseID: cr.ID, Harness: "claude-code", ExitStatus: ExitPolicyBlocked, ReasonCode: "harness_refusal"})
	if err != nil || out2.NewStatus != StatusBlocked {
		t.Fatalf("second harness_refusal should block, got out=%+v err=%v", out2, err)
	}

	// 3. Headless synchronous verify_cmd closes a completed waiting case directly to done.
	cv, _, _ := st.OpenCase(Case{Title: "Headless verify case", Mandate: MandateCompound})
	_, _ = st.DispatchCase(cv.ID, "codex", "th-v", "", 3, DefaultLeaseTTL)
	if _, err := st.HandleActorExit(ActorExitInput{CaseID: cv.ID, Harness: "codex", ExitStatus: ExitCompleted, ProofRef: "proof:1"}); err != nil {
		t.Fatal(err)
	}
	// 4. Skipped externally-owned queued case sets 24h cooldown so Shepherd doesn't loop on it.
	cs, _, _ := st.OpenCase(Case{Title: "Externally owned topic", Mandate: MandateProtect})

	sh := NewShepherd(st)
	rep, err := sh.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick failed: %v", err)
	}
	if rep.VerifiersTriggered != 5 {
		t.Fatalf("expected VerifiersTriggered=5 (1 close + 4 pre-approval), got %+v", rep)
	}
	gotCV, _ := st.GetCase(cv.ID)
	if gotCV.Status != StatusDone {
		t.Fatalf("expected headless verify_cmd to close %s to done, got %s", cv.ID, gotCV.Status)
	}
	gotCS, _ := st.GetCase(cs.ID)
	if gotCS.NextCheckAt == "" || gotCS.NextCheckAt <= Stamp(clock) {
		t.Fatalf("expected 24h cooldown next_check_at on skipped owned case, got %q", gotCS.NextCheckAt)
	}
}

func TestRetryReverifiesAfterNewCompletedExit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life-reverify")
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	clock := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return clock })

	// Attempt 1: open -> dispatch -> completed exit -> waiting.
	c, _, err := st.OpenCase(Case{Title: "Retry re-verification case", Mandate: MandateProtect})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DispatchCase(c.ID, "codex", "th-att1", "", 3, DefaultLeaseTTL); err != nil {
		t.Fatal(err)
	}
	if _, err := st.HandleActorExit(ActorExitInput{
		CaseID:     c.ID,
		Harness:    "codex",
		ExitStatus: ExitCompleted,
		ProofRef:   "proof:attempt-1",
	}); err != nil {
		t.Fatal(err)
	}

	var verifyProofs []string
	sh := NewShepherd(st)
	sh.IgnoreConfig = true
	sh.VerifyFunc = func(ctx context.Context, cs Case, proofRef string) error {
		verifyProofs = append(verifyProofs, proofRef)
		return nil
	}

	// First tick triggers verifier for Attempt 1 and records verify_dispatched.
	rep1, err := sh.Tick(context.Background())
	if err != nil || rep1.VerifiersTriggered != 1 || len(verifyProofs) != 1 || verifyProofs[0] != "proof:attempt-1" {
		t.Fatalf("expected 1st verify_dispatched for proof:attempt-1, got rep=%+v proofs=%v err=%v", rep1, verifyProofs, err)
	}
	// Repeating tick while still waiting on Attempt 1 must NOT duplicate verify_dispatched.
	rep1Dup, err := sh.Tick(context.Background())
	if err != nil || rep1Dup.VerifiersTriggered != 0 {
		t.Fatalf("expected 0 duplicate verifier dispatches before new exit, got rep=%+v err=%v", rep1Dup, err)
	}

	// Verifier rejects Attempt 1 -> action retry -> must clear next_check_at so CanDispatch succeeds cleanly!
	clock = clock.Add(10 * time.Minute)
	if _, err := st.ApplyAction(c.ID, ActionInput{Action: "retry", Note: "missing second account proof", Actor: "verifier"}); err != nil {
		t.Fatal(err)
	}
	requeued, _ := st.GetCase(c.ID)
	if requeued.NextCheckAt != "" {
		t.Fatalf("expected retry to clear next_check_at, got %q", requeued.NextCheckAt)
	}
	if err := st.CanDispatch(c.ID, 3); err != nil {
		t.Fatalf("expected CanDispatch to succeed after retry + cooldown, got %v", err)
	}

	// Attempt 2: dispatch -> completed exit with new proof_ref -> waiting.
	if _, err := st.DispatchCase(c.ID, "codex", "th-att2", "", 3, DefaultLeaseTTL); err != nil {
		t.Fatal(err)
	}
	if _, err := st.HandleActorExit(ActorExitInput{
		CaseID:     c.ID,
		Harness:    "codex",
		ExitStatus: ExitCompleted,
		ProofRef:   "proof:attempt-2",
	}); err != nil {
		t.Fatal(err)
	}

	// Second tick MUST fire a fresh verify_dispatched for proof:attempt-2!
	rep2, err := sh.Tick(context.Background())
	if err != nil || rep2.VerifiersTriggered != 1 || len(verifyProofs) != 2 || verifyProofs[1] != "proof:attempt-2" {
		t.Fatalf("expected 2nd verify_dispatched for proof:attempt-2 after retry, got rep=%+v proofs=%v err=%v", rep2, verifyProofs, err)
	}
	if _, err := st.VerifyClose(c.ID, "claude-code", "proof:attempt-2"); err != nil {
		t.Fatalf("VerifyClose after Attempt 2 failed: %v", err)
	}

	// Bug 2 regression: chaseWaitingCases requeues waiting -> queued and MUST clear next_check_at so CanDispatch is NOT blocked for 24h!
	cw, _, _ := st.OpenCase(Case{Title: "Waiting chase case", Mandate: MandateCreate})
	_, _ = st.DispatchCase(cw.ID, "claude-code", "th-chase", "", 3, DefaultLeaseTTL)
	_, _ = st.HandleActorExit(ActorExitInput{CaseID: cw.ID, Harness: "claude-code", ExitStatus: ExitCompleted, ProofRef: "proof:chase"})
	// Advance clock past 24h so chaseWaitingCases triggers.
	clock = clock.Add(25 * time.Hour)
	chased := sh.chaseWaitingCases(clock)
	if chased != 1 {
		t.Fatalf("expected chaseWaitingCases=1, got %d", chased)
	}
	gotCW, _ := st.GetCase(cw.ID)
	if gotCW.Status != StatusQueued || gotCW.NextCheckAt != "" {
		t.Fatalf("expected chased case queued with empty next_check_at, got status=%s next_check_at=%q", gotCW.Status, gotCW.NextCheckAt)
	}
	if err := st.CanDispatch(cw.ID, 3); err != nil {
		t.Fatalf("expected CanDispatch to succeed immediately after chaseWaitingCases, got %v", err)
	}
}

func TestVerifierRetryCapPreventsInfiniteLoop(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life-retry-cap")
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	clock := time.Date(2026, 12, 16, 20, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return clock })

	c, _, err := st.OpenCase(Case{Title: "Repeated verifier rejection case", Mandate: MandateProtect})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate 3 verifier rejections from waiting -> 1st & 2nd requeue, 3rd transitions cleanly to blocked!
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err := st.DispatchCase(c.ID, "claude-code", fmt.Sprintf("th-cap-%d", attempt), "", 3, DefaultLeaseTTL); err != nil {
			t.Fatalf("attempt %d dispatch failed: %v", attempt, err)
		}
		if _, err := st.HandleActorExit(ActorExitInput{
			CaseID:     c.ID,
			Harness:    "claude-code",
			ExitStatus: ExitCompleted,
			ProofRef:   fmt.Sprintf("proof:%d", attempt),
		}); err != nil {
			t.Fatalf("attempt %d exit failed: %v", attempt, err)
		}
		got, err := st.ApplyAction(c.ID, ActionInput{Action: "retry", Note: fmt.Sprintf("verifier reject %d", attempt), Actor: "verifier"})
		if err != nil {
			t.Fatalf("attempt %d retry failed: %v", attempt, err)
		}
		if got.Attempts != attempt {
			t.Fatalf("attempt %d: expected attempts=%d, got %d", attempt, attempt, got.Attempts)
		}
		wantStatus := StatusQueued
		if attempt == 3 {
			wantStatus = StatusBlocked
		}
		if got.Status != wantStatus {
			t.Fatalf("attempt %d: expected status=%s, got %s", attempt, wantStatus, got.Status)
		}
		clock = clock.Add(10 * time.Minute)
	}

	// Verify persisted in SQLite as blocked with attempts=3.
	persisted, err := st.GetCase(c.ID)
	if err != nil || persisted.Status != StatusBlocked || persisted.Attempts != 3 {
		t.Fatalf("expected persisted blocked attempts=3, got %+v err=%v", persisted, err)
	}

	// Explicit human retry from blocked MUST reset attempts=0 and re-queue cleanly!
	humanRetry, err := st.ApplyAction(c.ID, ActionInput{Action: "retry", Note: "human unblocked", Actor: "user"})
	if err != nil || humanRetry.Status != StatusQueued || humanRetry.Attempts != 0 {
		t.Fatalf("expected human retry from blocked -> queued with attempts=0, got %+v err=%v", humanRetry, err)
	}

	// Explicit human retry from done / dropped MUST also reset attempts=0 and re-queue cleanly!
	_, _ = st.ApplyAction(c.ID, ActionInput{Action: "drop", Actor: "user"})
	droppedRetry, err := st.ApplyAction(c.ID, ActionInput{Action: "retry", Actor: "user"})
	if err != nil || droppedRetry.Status != StatusQueued || droppedRetry.Attempts != 0 {
		t.Fatalf("expected human retry from dropped -> queued with attempts=0, got %+v err=%v", droppedRetry, err)
	}
}

func TestAlternateHarnessHeadlessAndFailover(t *testing.T) {
	cases := []struct {
		current string
		want    string
	}{
		{"claude-code-headless", "codex-headless"},
		{"codex-headless", "antigravity-headless"},
		{"antigravity-headless", "claude-code-headless"},
		{"antigravity", "claude-code"},
		{"antigravity-app", "claude-code"},
		{"claude-code", "codex"},
		{"codex", "antigravity"},
	}
	for _, tc := range cases {
		got := alternateHarness(tc.current, "")
		if got != tc.want {
			t.Fatalf("alternateHarness(%q) = %q, want %q", tc.current, got, tc.want)
		}
		if harnessFamily(tc.current) == harnessFamily(got) {
			t.Fatalf("alternateHarness(%q) -> %q stayed in same family %q", tc.current, got, harnessFamily(got))
		}
	}

	// Same-family explicit fallback must be ignored in favor of a different family!
	if got := alternateHarness("claude-code-headless", "claude-code"); got != "codex-headless" {
		t.Fatalf("expected same-family fallback to be skipped, got %q", got)
	}

	dir := filepath.Join(t.TempDir(), "life-failover")
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clock := time.Date(2026, 12, 17, 1, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return clock })

	// 1. tool_unavailable rotates claude-code-headless -> codex-headless -> antigravity-headless -> claude-code-headless.
	c1, _, _ := st.OpenCase(Case{Title: "Tool failover case", Mandate: MandateProtect})
	_, _ = st.DispatchCase(c1.ID, "claude-code-headless", "th-1", "", 3, DefaultLeaseTTL)
	out1, err := st.HandleActorExit(ActorExitInput{CaseID: c1.ID, Harness: "claude-code-headless", ExitStatus: ExitToolUnavailable})
	if err != nil || out1.SuggestedHarness != "codex-headless" {
		t.Fatalf("tool_unavailable from claude-code-headless: got %+v err=%v", out1, err)
	}
	_, _ = st.DispatchCase(c1.ID, "codex-headless", "th-2", "", 3, DefaultLeaseTTL)
	out2, err := st.HandleActorExit(ActorExitInput{CaseID: c1.ID, Harness: "codex-headless", ExitStatus: ExitToolUnavailable})
	if err != nil || out2.SuggestedHarness != "antigravity-headless" {
		t.Fatalf("tool_unavailable from codex-headless: got %+v err=%v", out2, err)
	}

	// 2. harness_refusal rotates across headless provider family.
	c2, _, _ := st.OpenCase(Case{Title: "Harness refusal headless", Mandate: MandateCreate})
	_, _ = st.DispatchCase(c2.ID, "antigravity-headless", "th-r1", "", 3, DefaultLeaseTTL)
	outRef, err := st.HandleActorExit(ActorExitInput{CaseID: c2.ID, Harness: "antigravity-headless", ExitStatus: ExitPolicyBlocked, ReasonCode: "harness_refusal"})
	if err != nil || outRef.NewStatus != StatusQueued || outRef.SuggestedHarness != "claude-code-headless" {
		t.Fatalf("harness_refusal from antigravity-headless: got %+v err=%v", outRef, err)
	}

	// 3. Shepherd lease_failover rotates claude-code-headless -> codex-headless.
	c3, _, _ := st.OpenCase(Case{Title: "Lease failover headless", Mandate: MandateCompound})
	_, _ = st.DispatchCase(c3.ID, "claude-code-headless", "th-lf1", "", 3, 15*time.Minute)
	sh := NewShepherd(st)
	sh.IgnoreConfig = true
	clock = clock.Add(20 * time.Minute)
	_, _ = sh.Tick(context.Background()) // nudge
	clock = clock.Add(20 * time.Minute)
	_, _ = sh.Tick(context.Background()) // failover
	gotC3, _ := st.GetCase(c3.ID)
	if gotC3.Status != StatusQueued || gotC3.OwnerHarness != "codex-headless" {
		t.Fatalf("expected lease_failover to codex-headless, got status=%s owner=%q", gotC3.Status, gotC3.OwnerHarness)
	}

	// 4. VerifyClose rejects same-family verifier (claude-code vs claude-code-headless) and accepts cross-family.
	c4, _, _ := st.OpenCase(Case{Title: "Cross-family close check", Mandate: MandateProtect})
	_, _ = st.DispatchCase(c4.ID, "claude-code-headless", "th-v1", "", 3, DefaultLeaseTTL)
	_, _ = st.HandleActorExit(ActorExitInput{CaseID: c4.ID, Harness: "claude-code-headless", ExitStatus: ExitCompleted, ProofRef: "proof:ok"})
	if _, err := st.VerifyClose(c4.ID, "claude-code", "proof:ok"); err == nil {
		t.Fatalf("expected VerifyClose to reject same-family claude-code verifying claude-code-headless")
	}
	if _, err := st.VerifyClose(c4.ID, "codex-headless", "proof:ok"); err != nil {
		t.Fatalf("expected VerifyClose to accept cross-family codex-headless, got %v", err)
	}
}

func TestShepherdTriggersDiagnoseOnceOnRepeatedFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life-diagnose")
	diagLog := filepath.Join(dir, "diag-calls.log")
	cfgYAML := fmt.Sprintf("hooks:\n  diagnose_cmd: 'printf \"%%s:%%s\\n\" \"$LANDLINE_CASE_ID\" \"$LANDLINE_DIAGNOSE_REASON\" >> %q'\n", diagLog)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clock := time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return clock })

	// 1. Normal outbound_human_contact policy_blocked MUST NEVER trigger diagnose_cmd.
	cHuman, _, _ := st.OpenCase(Case{Title: "Needs user email approval", Mandate: MandateProtect})
	_, _ = st.DispatchCase(cHuman.ID, "claude-code-headless", "th-h1", "", 3, DefaultLeaseTTL)
	_, _ = st.HandleActorExit(ActorExitInput{CaseID: cHuman.ID, Harness: "claude-code-headless", ExitStatus: ExitPolicyBlocked, ReasonCode: "outbound_human_contact"})

	// 2. Max verifier retries (3 retries from waiting -> blocked) MUST trigger diagnose_cmd ONCE.
	cVer, _, _ := st.OpenCase(Case{Title: "Max verifier retries case", Mandate: MandateCreate})
	for i := 1; i <= 3; i++ {
		_, _ = st.DispatchCase(cVer.ID, "codex-headless", fmt.Sprintf("th-vr%d", i), "", 3, DefaultLeaseTTL)
		_, _ = st.HandleActorExit(ActorExitInput{CaseID: cVer.ID, Harness: "codex-headless", ExitStatus: ExitCompleted, ProofRef: fmt.Sprintf("p:%d", i)})
		_, _ = st.ApplyAction(cVer.ID, ActionInput{Action: "retry", Actor: "verifier"})
		clock = clock.Add(10 * time.Minute)
	}

	// 3. Repeated no_progress exits (>= 2 consecutive -> blocked at attempt 3) MUST trigger diagnose_cmd ONCE.
	cNP, _, _ := st.OpenCase(Case{Title: "Repeated no_progress case", Mandate: MandateCompound})
	for i := 1; i <= 3; i++ {
		_, _ = st.DispatchCase(cNP.ID, "claude-code-headless", fmt.Sprintf("th-np%d", i), "", 3, DefaultLeaseTTL)
		_, _ = st.HandleActorExit(ActorExitInput{CaseID: cNP.ID, Harness: "claude-code-headless", ExitStatus: ExitNoProgress, Detail: "stuck"})
		clock = clock.Add(10 * time.Minute)
	}

	// 4. lease_diagnose (attempt 3 after lease expiry) MUST trigger diagnose_cmd ONCE.
	cLease, _, _ := st.OpenCase(Case{Title: "Lease diagnose case", Mandate: MandateProtect})
	_, _ = st.DispatchCase(cLease.ID, "claude-code-headless", "th-ld1", "", 3, 15*time.Minute)
	_, _ = st.DB.Exec(`UPDATE cases SET attempts=2 WHERE id=?`, cLease.ID)
	clock = clock.Add(20 * time.Minute)

	sh := NewShepherd(st)
	rep1, err := sh.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick 1 failed: %v", err)
	}
	if rep1.LeasesDiagnosed != 1 || rep1.DiagnosesTriggered != 3 {
		t.Fatalf("expected LeasesDiagnosed=1 and DiagnosesTriggered=3 (max_verifier_retries + repeated_no_progress + lease_diagnose; NOT human block), got %+v", rep1)
	}

	// Second tick MUST NOT re-trigger any diagnosis (0 loops!).
	clock = clock.Add(5 * time.Minute)
	rep2, err := sh.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick 2 failed: %v", err)
	}
	if rep2.DiagnosesTriggered != 0 {
		t.Fatalf("expected DiagnosesTriggered=0 on second tick (one-shot guard), got %+v", rep2)
	}

	rawLog, err := os.ReadFile(diagLog)
	if err != nil {
		t.Fatalf("expected hooks.diagnose_cmd to write %s: %v", diagLog, err)
	}
	logStr := string(rawLog)
	if strings.Contains(logStr, cHuman.ID) {
		t.Fatalf("diagnose_cmd MUST NOT run for outbound_human_contact case %s: %s", cHuman.ID, logStr)
	}
	for _, want := range []string{
		cVer.ID + ":max_verifier_retries",
		cNP.ID + ":repeated_no_progress",
		cLease.ID + ":lease_diagnose",
	} {
		if !strings.Contains(logStr, want) {
			t.Fatalf("expected %q in diagnose log, got:\n%s", want, logStr)
		}
	}
}

func TestBlockedCaseQueuesApprovalNotificationAndRespectsDeferral(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life-blocked-notify")
	modeFile := filepath.Join(dir, "notify-mode.txt")
	scriptPath := filepath.Join(dir, "notify_stub.sh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	scriptBody := fmt.Sprintf(`#!/bin/sh
mode=$(cat %q 2>/dev/null || echo deliver)
if [ "$mode" = "defer" ]; then
  printf '{"ok":true,"delivered":false,"deferred":true,"reason":"quiet_hours"}\n'
elif [ "$mode" = "skip" ]; then
  printf '{"ok":true,"delivered":false,"deferred":false,"reason":"unsupported_severity"}\n'
else
  printf '{"ok":true,"delivered":true,"deferred":false,"channel":"landline_notify_user"}\n'
fi
`, modeFile)
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgYAML := fmt.Sprintf("hooks:\n  notify_cmd: %q\n", scriptPath)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Use explicit daytime local time (14:00 local) so Shepherd invokes notify_cmd deterministically.
	clock := time.Date(2026, 12, 17, 14, 0, 0, 0, time.Local)
	st.SetClock(func() time.Time { return clock })

	// 1. Policy-blocked Case queues a canonical needs_approval notification with deduped story_hash.
	c, _, err := st.OpenCase(Case{Title: "Send vendor dispute draft", Mandate: MandateProtect})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.DispatchCase(c.ID, "claude-code-headless", "th-bn1", "", 3, DefaultLeaseTTL)
	out, err := st.HandleActorExit(ActorExitInput{
		CaseID:     c.ID,
		Harness:    "claude-code-headless",
		ExitStatus: ExitPolicyBlocked,
		ReasonCode: "outbound_human_contact",
		Detail:     "Draft vendor dispute email ready; confirm before sending",
	})
	if err != nil || out.NewStatus != StatusBlocked {
		t.Fatalf("expected StatusBlocked, got out=%+v err=%v", out, err)
	}

	var count int
	var sev, title, body, hash, delivered string
	_ = st.DB.QueryRow(`SELECT COUNT(*) FROM notifications WHERE case_id=?`, c.ID).Scan(&count)
	if count != 1 {
		t.Fatalf("expected 1 queued notification for blocked case %s, got %d", c.ID, count)
	}
	_ = st.DB.QueryRow(`SELECT severity, title, body, story_hash, delivered_channel FROM notifications WHERE case_id=?`, c.ID).
		Scan(&sev, &title, &body, &hash, &delivered)
	wantHash := fmt.Sprintf("blocked:%s:outbound_human_contact", c.ID)
	wantBody := "outbound_human_contact: Draft vendor dispute email ready; confirm before sending"
	if sev != "needs_approval" || title != "Approval needed: Send vendor dispute draft" || body != wantBody || hash != wantHash || delivered != "" {
		t.Fatalf("unexpected notification row: sev=%q title=%q body=%q hash=%q delivered=%q", sev, title, body, hash, delivered)
	}

	// Repeating the same block within 24h MUST NOT create a duplicate notification (deduped by story_hash).
	_, _ = st.ApplyAction(c.ID, ActionInput{Action: "retry", Actor: "user"})
	_, _ = st.DispatchCase(c.ID, "claude-code-headless", "th-bn2", "", 3, DefaultLeaseTTL)
	_, _ = st.HandleActorExit(ActorExitInput{
		CaseID:     c.ID,
		Harness:    "claude-code-headless",
		ExitStatus: ExitPolicyBlocked,
		ReasonCode: "outbound_human_contact",
	})
	_ = st.DB.QueryRow(`SELECT COUNT(*) FROM notifications WHERE case_id=?`, c.ID).Scan(&count)
	if count != 1 {
		t.Fatalf("expected story_hash dedupe to keep notification count=1, got %d", count)
	}

	// 2. When notify_cmd returns {"deferred": true}, delivered_channel MUST remain empty so Shepherd retries later!
	_ = os.WriteFile(modeFile, []byte("defer"), 0o600)
	sh := NewShepherd(st)
	rep1, err := sh.Tick(context.Background())
	if err != nil || rep1.NotificationsSent != 0 {
		t.Fatalf("expected NotificationsSent=0 while deferred, got rep=%+v err=%v", rep1, err)
	}
	_ = st.DB.QueryRow(`SELECT delivered_channel FROM notifications WHERE case_id=?`, c.ID).Scan(&delivered)
	if delivered != "" {
		t.Fatalf("expected delivered_channel to stay empty when deferred, got %q", delivered)
	}

	// 3. Once notify_cmd delivers ({"delivered": true}), Shepherd marks delivered_channel and does not re-send!
	_ = os.WriteFile(modeFile, []byte("deliver"), 0o600)
	rep2, err := sh.Tick(context.Background())
	if err != nil || rep2.NotificationsSent != 1 {
		t.Fatalf("expected NotificationsSent=1 once daytime/delivery succeeds, got rep=%+v err=%v", rep2, err)
	}
	_ = st.DB.QueryRow(`SELECT delivered_channel FROM notifications WHERE case_id=?`, c.ID).Scan(&delivered)
	if delivered != "landline_notify_user" {
		t.Fatalf("expected delivered_channel='landline_notify_user', got %q", delivered)
	}
	rep3, err := sh.Tick(context.Background())
	if err != nil || rep3.NotificationsSent != 0 {
		t.Fatalf("expected NotificationsSent=0 on subsequent tick after delivery, got rep=%+v err=%v", rep3, err)
	}

	// 4. Permanent non-deferred skip marks skipped:<reason> without burning daily cap or looping.
	_, _, _ = st.RecordNotification(Notification{
		CaseID:    c.ID,
		Severity:  "info",
		Title:     "Non-urgent info",
		Body:      "info",
		StoryHash: "info:skip-test",
	})
	_ = os.WriteFile(modeFile, []byte("skip"), 0o600)
	rep4, err := sh.Tick(context.Background())
	if err != nil || rep4.NotificationsSent != 0 {
		t.Fatalf("expected NotificationsSent=0 on permanent skip, got rep=%+v err=%v", rep4, err)
	}
	_ = st.DB.QueryRow(`SELECT delivered_channel FROM notifications WHERE story_hash='info:skip-test'`).Scan(&delivered)
	if delivered != "skipped:unsupported_severity" {
		t.Fatalf("expected delivered_channel='skipped:unsupported_severity', got %q", delivered)
	}
}

func TestPreApprovalVerificationGateAndHumanView(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life-pre-approval")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	verifyModeFile := filepath.Join(dir, "verify-mode.txt")
	verifyScript := filepath.Join(dir, "verify_stub.sh")
	verifyBody := fmt.Sprintf(`#!/bin/sh
mode=$(cat %q 2>/dev/null || echo pass)
if [ "$mode" = "pass" ]; then
  printf '{"verified":true,"harness":"codex-headless","summary":"Verified invoice mismatch of $40 against primary checking ledger.","why_needed":"Approve sending the billing inquiry email or drop."}\n'
elif [ "$mode" = "drop" ]; then
  printf '{"verified":false,"action":"drop","harness":"codex-headless","reason":"Verified against 6-month ledger: charge is normal security deposit adjustment."}\n'
else
  printf '{"verified":false,"action":"retry","harness":"codex-headless","reason":"Actor cited card instead of checking ACH account; re-verify primary ledger."}\n'
fi
`, verifyModeFile)
	if err := os.WriteFile(verifyScript, []byte(verifyBody), 0o700); err != nil {
		t.Fatal(err)
	}
	notifyScript := filepath.Join(dir, "notify_stub.sh")
	notifyBody := `#!/bin/sh
printf '{"ok":true,"delivered":true,"deferred":false,"channel":"landline_notify_user","sent_title":"Lifeline #L-1: Verified billing inquiry draft","sent_body":"Verified invoice mismatch against primary ledger. Open review thread to approve or drop.","deep_link":"codex://threads/01999999-0000-7000-8000-000000000001?hostId=local"}\n'
`
	if err := os.WriteFile(notifyScript, []byte(notifyBody), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgYAML := fmt.Sprintf("hooks:\n  verify_cmd: %q\n  notify_cmd: %q\n", verifyScript, notifyScript)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clock := time.Date(2026, 12, 17, 14, 0, 0, 0, time.Local)
	st.SetClock(func() time.Time { return clock })

	// (a) policy_blocked with verify_cmd MUST preserve owner_harness and defer notification until VerifyApproval passes!
	c1, _, _ := st.OpenCase(Case{Title: "Resolve billing discrepancy", Mandate: MandateProtect})
	_, _ = st.DispatchCase(c1.ID, "claude-code-headless", "th-pa1", "", 3, DefaultLeaseTTL)
	out, err := st.HandleActorExit(ActorExitInput{
		CaseID:     c1.ID,
		Harness:    "claude-code-headless",
		ExitStatus: ExitPolicyBlocked,
		ReasonCode: "outbound_human_contact",
		Detail:     "Drafted email to vendor",
	})
	if err != nil || out.NewStatus != StatusBlocked {
		t.Fatalf("expected StatusBlocked, got out=%+v err=%v", out, err)
	}
	gotC1, _ := st.GetCase(c1.ID)
	if gotC1.OwnerHarness != "claude-code-headless" {
		t.Fatalf("expected OwnerHarness preserved on StatusBlocked, got %q", gotC1.OwnerHarness)
	}
	var notifCount int
	_ = st.DB.QueryRow(`SELECT COUNT(*) FROM notifications WHERE case_id=?`, c1.ID).Scan(&notifCount)
	if notifCount != 0 {
		t.Fatalf("expected 0 premature notifications while verify_cmd is configured, got %d", notifCount)
	}

	// HumanView before pre-approval verification MUST show bucket=verifying and cross-family fact-checker!
	hvPre := st.BuildCaseHumanView(*gotC1)
	if hvPre.Bucket != "verifying" || hvPre.PreApprovalVerified || !strings.Contains(hvPre.WhoIsWorking, "Codex") {
		t.Fatalf("unexpected pre-approval human view: %+v", hvPre)
	}
	if strings.Contains(strings.ToLower(hvPre.PlainSummary), "outbound_human_contact") {
		t.Fatalf("plain_summary must never leak raw outbound_human_contact: %q", hvPre.PlainSummary)
	}

	// Cross-family enforcement on VerifyApproval: same-family claude-code MUST fail!
	if _, err := st.VerifyApproval(c1.ID, "claude-code", "summary", "why", "outbound_human_contact"); err == nil {
		t.Fatalf("expected VerifyApproval to reject same-family claude-code verifying claude-code-headless")
	}

	// Run Shepherd tick with verify_stub=pass -> VerifyApproval runs, queues verified notification, and notify_cmd delivers & persists sent_title/sent_body/deep_link!
	_ = os.WriteFile(verifyModeFile, []byte("pass"), 0o600)
	sh := NewShepherd(st)
	rep1, err := sh.Tick(context.Background())
	if err != nil || rep1.VerifiersTriggered != 1 || rep1.NotificationsSent != 1 {
		t.Fatalf("expected VerifiersTriggered=1 and NotificationsSent=1, got rep=%+v err=%v", rep1, err)
	}
	gotC1After, _ := st.GetCase(c1.ID)
	hvPost := st.BuildCaseHumanView(*gotC1After)
	if hvPost.Bucket != "needs_you" || !hvPost.PreApprovalVerified || hvPost.WhoIsWorking != "Paused — waiting on YOU" {
		t.Fatalf("unexpected post-approval human view: %+v", hvPost)
	}
	if !strings.Contains(hvPost.PlainSummary, "Verified invoice mismatch") || !strings.Contains(hvPost.ActionNeeded, "Approve sending") {
		t.Fatalf("expected verified summary and action_needed in human view, got %+v", hvPost)
	}
	// (d) Verify deliverPendingNotifications persisted sent_title, sent_body, and deep_link into notifications!
	if hvPost.LastNotified == nil || !hvPost.LastNotified.Sent ||
		hvPost.LastNotified.Title != "Lifeline #L-1: Verified billing inquiry draft" ||
		!strings.HasPrefix(hvPost.LastNotified.DeepLink, "codex://threads/") {
		t.Fatalf("expected persisted sent_title/sent_body/deep_link in LastNotified, got %+v", hvPost.LastNotified)
	}

	// Second tick MUST NOT re-verify or re-notify c1.
	rep1Dup, err := sh.Tick(context.Background())
	if err != nil || rep1Dup.VerifiersTriggered != 0 || rep1Dup.NotificationsSent != 0 {
		t.Fatalf("expected 0 duplicate verify/notify on second tick, got rep=%+v err=%v", rep1Dup, err)
	}

	// (b) pre_approval reject bounces back to queued cross-family with 3-retry cap -> blocked + max verifier retries!
	_ = os.WriteFile(verifyModeFile, []byte("retry"), 0o600)
	c2, _, _ := st.OpenCase(Case{Title: "Check unverified fee", Mandate: MandateProtect})
	for attempt := 1; attempt <= 3; attempt++ {
		_, _ = st.DispatchCase(c2.ID, "claude-code-headless", fmt.Sprintf("th-r%d", attempt), "", 3, DefaultLeaseTTL)
		_, _ = st.HandleActorExit(ActorExitInput{CaseID: c2.ID, Harness: "claude-code-headless", ExitStatus: ExitPolicyBlocked, ReasonCode: "outbound_human_contact"})
		if _, err := sh.Tick(context.Background()); err != nil {
			t.Fatalf("retry attempt %d tick failed: %v", attempt, err)
		}
		got, _ := st.GetCase(c2.ID)
		if attempt < 3 {
			if got.Status != StatusQueued || got.Attempts != attempt || got.OwnerHarness != "codex-headless" {
				t.Fatalf("attempt %d: expected queued attempts=%d owner=codex-headless, got status=%s attempts=%d owner=%q",
					attempt, attempt, got.Status, got.Attempts, got.OwnerHarness)
			}
		} else {
			if got.Status != StatusBlocked || got.Attempts != 3 {
				t.Fatalf("attempt 3: expected capped blocked attempts=3, got status=%s attempts=%d", got.Status, got.Attempts)
			}
		}
		clock = clock.Add(10 * time.Minute)
	}
	// Ensure 0 notifications were ever sent for rejected c2!
	_ = st.DB.QueryRow(`SELECT COUNT(*) FROM notifications WHERE case_id=?`, c2.ID).Scan(&notifCount)
	if notifCount != 0 {
		t.Fatalf("expected 0 notifications for rejected case %s, got %d", c2.ID, notifCount)
	}
	// Explicit human retry on capped c2 MUST still reset attempts=0!
	humanC2, err := st.ApplyAction(c2.ID, ActionInput{Action: "retry", Actor: "user"})
	if err != nil || humanC2.Status != StatusQueued || humanC2.Attempts != 0 {
		t.Fatalf("expected human retry to reset attempts=0, got %+v err=%v", humanC2, err)
	}

	// (c) pre_approval drop closes cleanly without notifying!
	_ = os.WriteFile(verifyModeFile, []byte("drop"), 0o600)
	c3, _, _ := st.OpenCase(Case{Title: "False positive charge alert", Mandate: MandateProtect})
	_, _ = st.DispatchCase(c3.ID, "claude-code-headless", "th-d1", "", 3, DefaultLeaseTTL)
	_, _ = st.HandleActorExit(ActorExitInput{CaseID: c3.ID, Harness: "claude-code-headless", ExitStatus: ExitPolicyBlocked, ReasonCode: "outbound_human_contact"})
	if _, err := sh.Tick(context.Background()); err != nil {
		t.Fatalf("drop tick failed: %v", err)
	}
	gotC3, _ := st.GetCase(c3.ID)
	if gotC3.Status != StatusDropped {
		t.Fatalf("expected false positive case %s to be dropped, got %s", c3.ID, gotC3.Status)
	}
	_ = st.DB.QueryRow(`SELECT COUNT(*) FROM notifications WHERE case_id=?`, c3.ID).Scan(&notifCount)
	if notifCount != 0 {
		t.Fatalf("expected 0 notifications for dropped false positive case %s, got %d", c3.ID, notifCount)
	}

	// (e) Verify BuildCasesOverview bucket counts & scheduled defer_until view.
	c4, _, _ := st.OpenCase(Case{
		Title:      "Follow up after grace period",
		Mandate:    MandateProtect,
		DeferUntil: Stamp(clock.Add(5 * 24 * time.Hour)),
	})
	overview, counts := st.BuildCasesOverview(50)
	if len(overview) < 4 || counts["needs_you"] != 1 || counts["scheduled"] != 1 || counts["dropped"] != 1 {
		t.Fatalf("unexpected overview counts=%+v len=%d", counts, len(overview))
	}
	hvC4 := st.BuildCaseHumanView(*c4)
	if hvC4.Bucket != "scheduled" || !strings.HasPrefix(hvC4.WhoIsWorking, "Scheduled — wakes ") {
		t.Fatalf("unexpected deferred human view: %+v", hvC4)
	}
}

func TestCLIStylePreApprovalRetryActionCapAndVerifierName(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life-cli-preapproval-cap")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Configure an async verify_cmd returning {"verifier_harness":"codex-headless"} without immediate verdict.
	cfgYAML := "hooks:\n  verify_cmd: 'printf \"{\\\"ok\\\":true,\\\"dispatched\\\":true,\\\"verifier_harness\\\":\\\"codex-headless\\\"}\"'\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clock := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return clock })

	// 1. Legacy blocked Case with blank OwnerHarness + async verify_cmd -> HumanView MUST show Codex from pre_approval_verify_dispatched!
	cLeg, _, _ := st.OpenCase(Case{Title: "Legacy blocked draft", Mandate: MandateProtect})
	_, _ = st.DispatchCase(cLeg.ID, "", "th-leg", "", 3, DefaultLeaseTTL)
	_, _ = st.HandleActorExit(ActorExitInput{CaseID: cLeg.ID, Harness: "", ExitStatus: ExitPolicyBlocked, ReasonCode: "outbound_human_contact"})
	sh := NewShepherd(st)
	rep, err := sh.Tick(context.Background())
	if err != nil || rep.VerifiersTriggered != 1 {
		t.Fatalf("expected async pre_approval dispatch, got rep=%+v err=%v", rep, err)
	}
	gotLeg, _ := st.GetCase(cLeg.ID)
	hvLeg := st.BuildCaseHumanView(*gotLeg)
	if hvLeg.Bucket != "verifying" || hvLeg.WhoIsWorking != "Codex — fact-checking draft before asking you" {
		t.Fatalf("expected HumanView to use verifier_harness=codex-headless (Codex), got %+v", hvLeg)
	}

	// 2. CLI-style ApplyAction("retry", "pre-approval-verifier: bad facts") from StatusBlocked MUST increment attempts,
	// rotate owner_harness cross-family, and cap at attempt 3 -> StatusBlocked with max verifier retries!
	c, _, _ := st.OpenCase(Case{Title: "Async pre-approval retry cap", Mandate: MandateProtect})
	harnesses := []string{"claude-code-headless", "codex-headless", "antigravity-headless"}
	wantRot := []string{"codex-headless", "antigravity-headless"}
	for i := 1; i <= 3; i++ {
		h := harnesses[i-1]
		_, _ = st.DispatchCase(c.ID, h, fmt.Sprintf("th-ca%d", i), "", 3, DefaultLeaseTTL)
		_, _ = st.HandleActorExit(ActorExitInput{CaseID: c.ID, Harness: h, ExitStatus: ExitPolicyBlocked, ReasonCode: "outbound_human_contact"})
		got, err := st.ApplyAction(c.ID, ActionInput{Action: "retry", Note: "pre-approval-verifier: bad facts", Actor: "verifier"})
		if err != nil {
			t.Fatalf("attempt %d ApplyAction retry failed: %v", i, err)
		}
		if got.Attempts != i {
			t.Fatalf("attempt %d: expected attempts=%d, got %d", i, i, got.Attempts)
		}
		if i < 3 {
			if got.Status != StatusQueued || got.OwnerHarness != wantRot[i-1] {
				t.Fatalf("attempt %d: expected queued owner=%s, got status=%s owner=%q", i, wantRot[i-1], got.Status, got.OwnerHarness)
			}
		} else {
			if got.Status != StatusBlocked {
				t.Fatalf("attempt 3: expected StatusBlocked at retry cap, got %s", got.Status)
			}
		}
		clock = clock.Add(10 * time.Minute)
	}

	// Verify max verifier retries summary was recorded (so Diagnosis triggers cleanly).
	evs, _ := st.ListEvents(c.ID, 50)
	foundCapEvent := false
	for _, ev := range evs {
		if ev.Kind == "status_change" && strings.Contains(strings.ToLower(ev.Summary), "max verifier retries") {
			foundCapEvent = true
			break
		}
	}
	if !foundCapEvent {
		t.Fatalf("expected max verifier retries status_change event on cap")
	}

	// 3. Human ApplyAction("retry", "try again") WITHOUT pre-approval-verifier prefix MUST still reset attempts=0!
	human, err := st.ApplyAction(c.ID, ActionInput{Action: "retry", Note: "try again", Actor: "user"})
	if err != nil || human.Status != StatusQueued || human.Attempts != 0 {
		t.Fatalf("expected human retry to reset attempts=0 -> queued, got %+v err=%v", human, err)
	}
}

func TestVerifyCloseWithFYIAndDigestAndWorkspaceSummary(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life-rev34")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	notifyScript := filepath.Join(dir, "notify_stub.sh")
	if err := os.WriteFile(notifyScript, []byte("#!/bin/sh\nprintf '{\"ok\":true,\"delivered\":true,\"channel\":\"landline_notify_user\"}\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgYAML := fmt.Sprintf("attention_budget:\n  max_non_p0_per_day: 1\nhooks:\n  notify_cmd: %q\n", notifyScript)
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clock := time.Date(2026, 12, 17, 15, 0, 0, 0, time.Local)
	st.SetClock(func() time.Time { return clock })

	// 1. Open, dispatch, create workspace STATE.md + draft + proof + log, exit completed, VerifyCloseWithFYI.
	c, _, err := st.OpenCase(Case{Title: "Curate weekend shortlist", Mandate: MandateCreate})
	if err != nil {
		t.Fatal(err)
	}
	wsDir := filepath.Join(dir, "cases", c.ID)
	_ = os.MkdirAll(filepath.Join(wsDir, "drafts"), 0o700)
	_ = os.MkdirAll(filepath.Join(wsDir, "proof"), 0o700)
	_ = os.WriteFile(filepath.Join(wsDir, "STATE.md"), []byte("# Shortlist\n\n## Summary\n- Checked calendar availability and ranked **5 free-cancel options**.\n- Top choice saved in `drafts/options.md`.\n"), 0o600)
	_ = os.WriteFile(filepath.Join(wsDir, "drafts", "options.md"), []byte("# Options\n1. Option A\n2. Option B\n"), 0o600)
	_ = os.WriteFile(filepath.Join(wsDir, "proof", "calendar.txt"), []byte("free slots verified\n"), 0o600)
	_ = os.WriteFile(filepath.Join(wsDir, "actor.log"), []byte("step 1 checked\nstep 2 done\n"), 0o600)

	_, _ = st.DispatchCase(c.ID, "claude-code-headless", "th-fyi1", "", 3, DefaultLeaseTTL)
	gotRunning, _ := st.GetCase(c.ID)
	hvRun := st.BuildCaseHumanView(*gotRunning)
	if hvRun.WhereWorking != fmt.Sprintf("Claude Code (headless) · cases/%s/actor.log", c.ID) {
		t.Fatalf("unexpected running where_working: %q", hvRun.WhereWorking)
	}
	if !strings.Contains(hvRun.WhatWasDone, "Checked calendar availability") || len(hvRun.DeliverableFiles) != 2 {
		t.Fatalf("unexpected running human view: what=%q files=%v", hvRun.WhatWasDone, hvRun.DeliverableFiles)
	}

	_, _ = st.HandleActorExit(ActorExitInput{CaseID: c.ID, Harness: "claude-code-headless", ExitStatus: ExitCompleted, ProofRef: "proof/calendar.txt"})
	if _, err := st.VerifyCloseWithFYI(c.ID, "codex-headless", "proof/calendar.txt", "Five free-cancel options are ready for your pick."); err != nil {
		t.Fatalf("VerifyCloseWithFYI failed: %v", err)
	}

	// Verify fyi_deliverable row queued cleanly.
	var sev, title, body, hash string
	_ = st.DB.QueryRow(`SELECT severity, title, body, story_hash FROM notifications WHERE case_id=?`, c.ID).Scan(&sev, &title, &body, &hash)
	if sev != "fyi_deliverable" || title != "Ready for you: Curate weekend shortlist" || body != "Five free-cancel options are ready for your pick." || hash != "fyi:"+c.ID {
		t.Fatalf("unexpected fyi_deliverable row: sev=%q title=%q body=%q hash=%q", sev, title, body, hash)
	}

	// Also queue a second non-p0 notification (should be capped by max_non_p0_per_day=1) AND a daily digest (MUST NOT be blocked by max_non_p0_per_day!).
	_, _, _ = st.RecordNotification(Notification{
		CaseID:    c.ID,
		Severity:  "fyi_deliverable",
		Title:     "Second FYI",
		Body:      "Should defer under max_non_p0_per_day=1",
		StoryHash: "fyi:second",
	})
	_, _, _ = st.RecordNotification(Notification{
		Severity:  "digest",
		Title:     "Daily Lifeline Brief",
		Body:      "1 deliverable ready, 0 blocked.",
		StoryHash: "digest:2026-12-17",
	})

	sh := NewShepherd(st)
	rep, err := sh.Tick(context.Background())
	if err != nil || rep.NotificationsSent != 2 {
		t.Fatalf("expected 2 notifications delivered (1st fyi_deliverable + 1 digest; 2nd fyi capped), got rep=%+v err=%v", rep, err)
	}
	var chSecond, chDigest string
	_ = st.DB.QueryRow(`SELECT delivered_channel FROM notifications WHERE story_hash='fyi:second'`).Scan(&chSecond)
	_ = st.DB.QueryRow(`SELECT delivered_channel FROM notifications WHERE story_hash='digest:2026-12-17'`).Scan(&chDigest)
	if chSecond != "" || chDigest != "landline_notify_user" {
		t.Fatalf("expected second fyi deferred and digest delivered, got second=%q digest=%q", chSecond, chDigest)
	}

	// Digest MUST still respect quiet hours (23:00 local).
	clock = time.Date(2026, 12, 17, 23, 0, 0, 0, time.Local)
	_, _, _ = st.RecordNotification(Notification{
		Severity:  "digest",
		Title:     "Late Night Digest",
		Body:      "Should wait for daytime",
		StoryHash: "digest:2026-12-17-night",
	})
	repNight, err := sh.Tick(context.Background())
	if err != nil || repNight.NotificationsSent != 0 {
		t.Fatalf("expected digest deferred during quiet hours, got rep=%+v err=%v", repNight, err)
	}

	// At 08:01 next morning local, Shepherd flushes both the deferred night digest and the prior day's capped FYI
	// (because local midnight crossed and quiet hours ended).
	clock = time.Date(2026, 12, 18, 8, 1, 0, 0, time.Local)
	repMorning, err := sh.Tick(context.Background())
	if err != nil || repMorning.NotificationsSent != 2 {
		t.Fatalf("expected 2 deferred notifications flushed at 08:01 local, got rep=%+v err=%v", repMorning, err)
	}
	var chSecondMorning, chNightMorning string
	_ = st.DB.QueryRow(`SELECT delivered_channel FROM notifications WHERE story_hash='fyi:second'`).Scan(&chSecondMorning)
	_ = st.DB.QueryRow(`SELECT delivered_channel FROM notifications WHERE story_hash='digest:2026-12-17-night'`).Scan(&chNightMorning)
	if chSecondMorning != "landline_notify_user" || chNightMorning != "landline_notify_user" {
		t.Fatalf("expected both deferred notifications delivered at 08:01, got second=%q night=%q", chSecondMorning, chNightMorning)
	}

	// 2. Verify ReadCaseSummary + traversal rejection + BuildJobsSummary + ListRecentActivity.
	if _, err := st.ReadCaseSummary("../etc"); err == nil {
		t.Fatalf("expected ReadCaseSummary to reject path traversal")
	}
	sum, err := st.ReadCaseSummary(c.ID)
	if err != nil || !strings.Contains(sum.StateMD, "5 free-cancel options") || len(sum.Deliverables) != 1 || len(sum.Proofs) != 1 || len(sum.Logs) != 1 {
		t.Fatalf("unexpected ReadCaseSummary: %+v err=%v", sum, err)
	}
	_ = st.UpsertJob(Job{JobName: "collector:daily_digest", IntervalSec: 3600, LastStatus: "ok"})
	jobsSum := st.BuildJobsSummary()
	if len(jobsSum) < 1 || jobsSum[0].Label == "" {
		t.Fatalf("expected non-empty BuildJobsSummary, got %+v", jobsSum)
	}
	act := st.ListRecentActivity(15)
	if len(act) == 0 || act[0].CaseID != c.ID {
		t.Fatalf("expected ListRecentActivity with case %s, got %+v", c.ID, act)
	}
}

func TestLifeMapEventsUpsertPruneIngestAndShepherdTick(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "life-events")
	if _, err := InitDir(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "life-map", "events.md")); err != nil {
		t.Fatalf("expected starter life-map/events.md after InitDir: %v", err)
	}

	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	// 1. Upsert active, upcoming, recent, and expired events + test idempotency.
	created, err := UpsertLifeMapEventAt(dir, LifeMapEvent{
		Title:     "Team Offsite",
		StartDate: "2026-12-16",
		EndDate:   "2026-12-20",
		KeepUntil: "2026-12-24",
		Kind:      "travel",
		Entities:  []string{"proj-alpha"},
		Note:      "Out of office through Dec 20",
	}, now)
	if err != nil || !created {
		t.Fatalf("upsert active failed: created=%v err=%v", created, err)
	}
	// Updating overlapping dates for same title MUST update in place (created=false).
	created2, err := UpsertLifeMapEventAt(dir, LifeMapEvent{
		Title:     "Team Offsite",
		StartDate: "2026-12-16",
		EndDate:   "2026-12-21",
		KeepUntil: "2026-12-25",
		Kind:      "travel",
		Entities:  []string{"proj-alpha", "org-acme"},
		Note:      "Extended one day",
	}, now)
	if err != nil || created2 {
		t.Fatalf("expected idempotent update (created=false), got created=%v err=%v", created2, err)
	}
	// Single-day upcoming event with default keep_until = start + 7d.
	_, err = UpsertLifeMapEventAt(dir, LifeMapEvent{
		Title:     "Domain Renewal Deadline",
		StartDate: "2026-12-24",
		Kind:      "deadline",
		Note:      "Confirm registrar auto-renew",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	// Recent event (ended yesterday, keep_until in future).
	_, err = UpsertLifeMapEventAt(dir, LifeMapEvent{
		Title:     "Quarterly Launch",
		StartDate: "2026-12-15",
		EndDate:   "2026-12-16",
		KeepUntil: "2026-12-23",
		Kind:      "milestone",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	// Expired event (keep_until < today).
	_, err = UpsertLifeMapEventAt(dir, LifeMapEvent{
		Title:     "Old Conference",
		StartDate: "2026-11-01",
		EndDate:   "2026-11-03",
		KeepUntil: "2026-11-10",
		Kind:      "travel",
		Note:      "Completed in November",
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	events, _ := ParseLifeMapEvents(dir, now)
	if len(events) != 4 {
		t.Fatalf("expected 4 deduplicated events, got %d: %+v", len(events), events)
	}
	wantStates := []string{"active", "upcoming", "recent", "expired"}
	for i, ws := range wantStates {
		if events[i].State != ws {
			t.Fatalf("event[%d] (%s): expected state=%s, got %s", i, events[i].Title, ws, events[i].State)
		}
	}
	if events[1].EndDate != "2026-12-24" || events[1].KeepUntil != "2026-12-31" {
		t.Fatalf("expected single-day defaults end=2026-12-24 keep_until=2026-12-31, got %+v", events[1])
	}

	// SearchLifeMap MUST search events.md.
	matches := SearchLifeMap(dir, "Offsite", 10)
	foundEventsDoc := false
	for _, m := range matches {
		if m.Path == "events.md" {
			foundEventsDoc = true
		}
	}
	if !foundEventsDoc {
		t.Fatalf("expected SearchLifeMap to match events.md, got %+v", matches)
	}

	// 2. IngestJSONL supports type: "life_event".
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.SetClock(func() time.Time { return now })

	jsonl := `{"type":"life_event","title":"Annual Physical","start_date":"2026-12-29","kind":"health","entities":["self"],"note":"Morning clinic visit"}` + "\n"
	sum, err := st.IngestJSONL(strings.NewReader(jsonl))
	if err != nil || sum.LifeEvents != 1 || len(sum.Errors) > 0 {
		t.Fatalf("IngestJSONL life_event failed: sum=%+v err=%v", sum, err)
	}

	// 3. Shepherd.Tick auto-prunes expired events into events-archive.md and is a fast no-op on subsequent ticks!
	sh := NewShepherd(st)
	sh.IgnoreConfig = true
	rep1, err := sh.Tick(context.Background())
	if err != nil || rep1.EventsPruned != 1 {
		t.Fatalf("expected Shepherd.Tick to prune 1 expired event, got rep=%+v err=%v", rep1, err)
	}
	archRaw, err := os.ReadFile(filepath.Join(dir, "life-map", "events-archive.md"))
	if err != nil || !strings.Contains(string(archRaw), "Old Conference") || !strings.Contains(string(archRaw), "archived: 2026-12-17") {
		t.Fatalf("expected Old Conference archived in events-archive.md, got err=%v content=%s", err, string(archRaw))
	}
	afterEvents, _ := ParseLifeMapEvents(dir, now)
	if len(afterEvents) != 4 { // Team Offsite, Domain Renewal, Annual Physical, Quarterly Launch
		t.Fatalf("expected 4 remaining non-expired events after prune, got %d: %+v", len(afterEvents), afterEvents)
	}
	rep2, err := sh.Tick(context.Background())
	if err != nil || rep2.EventsPruned != 0 {
		t.Fatalf("expected 0 pruned on 2nd tick, got rep=%+v err=%v", rep2, err)
	}
}
