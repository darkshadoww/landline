package cases

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const defaultGitignore = `# Runtime databases, logs, backups, and raw attachments stay out of git.
life.db
life.db-wal
life.db-shm
life.db.pre-rollback.*
backups/
cases/*/attachments/
*.jsonl
telemetry/
cases-serve.lock
cases-serve.pid
git.lock
QUEUE.md.tmp
`

const defaultConfigYAML = `# Lifeline configuration (generic starter template)
instance:
  backup_dir: "backups"
  backfill_cmd: "python3 scripts/backfill_starter.py"

mandates:
  create: 50
  protect: 30
  compound: 20

concurrency:
  max_running_actors: 3
  max_per_chrome_profile: 1
  lease_minutes: 15

pacing:
  daily_api_cap_usd: 5.00
  normal_min_pct: 40
  shift_min_pct: 15
  night_shift_enabled: true

attention_budget:
  max_non_p0_per_day: 3
  quiet_hours_start: "22:00"
  quiet_hours_end: "08:00"

hooks:
  auto_dispatch: true
  default_harness: "codex"

# Impact-Based Approval Policy:
# - Auto-execute (via idempotent effects WAL): routine low-impact support, bank/KYC, utility,
#   SaaS, billing-desk follow-ups, spam/regulatory reports, unsubscribes, and $0 free-cancel holds.
# - Pause under ask_first (policy_blocked): interpersonal/friend/family/colleague messages,
#   sales/investor/networking outreach, named business/landlord relationships, peer-to-peer
#   payment requests (always reconcile all rails +/-14d first), legal/immigration filings,
#   closing accounts, spend outside envelopes, and irreversible physical-world actions.
ask_first:
  - outbound_human_contact
  - peer_payment_request
  - close_financial_account
  - execute_trade_or_wire
  - file_formal_lawsuit
  - modify_immigration_filing

collectors:
  quota:
    cmd: "python3 scripts/quota.py"
    interval_sec: 1800
    ingest: true
    enabled: true
  resources:
    cmd: "python3 scripts/resources.py"
    interval_sec: 900
    ingest: true
    enabled: true
`

const defaultAgentsMD = `# Lifeline Agent Contract

## Temporal Inbox vs. Meta Lifeline Boundary
- Inbox triage agents handle incoming emails, texts, calls, chats, OTPs, login alerts, and topics already owned by active or timer-armed threads directly.
- Never open a Lifeline Case for a single routine message or a topic already owned by an active external thread.
- Lifeline owns unowned multi-step meta-work across Create, Protect, and Compound mandates.

## Living Life Map (life-map/)
- Read ` + "`life-map/INDEX.md`" + ` and ` + "`life-map/decisions.md`" + ` before proposing or executing any Case.
- Update relevant entity cards and dated decisions when a Case changes durable reality.
- Run ` + "`landline lifeline map lint`" + ` after modifying ` + "`life-map/`" + `.

## 3-Pillar General Discovery & Dynamic Synthesis
- **Pillar 1 (Workspace State & Stop Rules):** Scan recently modified workspace ` + "`STATE.md`" + `, ` + "`ledger.md`" + `, and ` + "`README.md`" + ` headers to extract status (` + "`active`" + `, ` + "`closed_canceled`" + `, ` + "`stalled`" + `), owner thread IDs, schedules, and blockers. Strictly honor ` + "`CLOSED/CANCELED`" + ` stop rules and retire contradictory expectations.
- **Pillar 2 (All-Harness & Cloud Workstreams):** Sweep active and scheduled threads across all installed harnesses plus cloud agent open worries. Mark actively owned threads ` + "`owned_externally: true`" + ` to prevent duplicates while surfacing cross-source meta-gaps and stalled unowned projects.
- **Pillar 3 (Dynamic Stage 4 Synthesis):** During onboarding backfill and recurring Scout runs, synthesize ` + "`life_map_updates`" + `, cross-source ` + "`expectations`" + `, and unowned META ` + "`proposed_cases`" + ` dynamically from a bounded, redacted Discovery Packet against ` + "`life-map/`" + ` — never from hardcoded Case lists.

## Impact-Based Approval Policy & ask_first Guardrails
- **Auto-Execute (using idempotent ` + "`effects`" + ` WAL):** Investigate, verify facts, and execute routine low-impact bureaucratic, customer-support, bank/KYC, utility, SaaS, and refund-desk follow-ups, spam reports, unsubscribes, and $0 free-cancel holds autonomously.
- **Pause for Approval (` + "`ask_first`" + `):** Stop before interpersonal/friend/family/colleague messages, sales/investor/networking outreach, named business/landlord relationships, peer-to-peer payment requests (always reconcile all payment rails and messages across ±14 days first), legal/immigration filings, closing accounts, spend outside approved envelopes, or irreversible physical-world actions.
- When blocked by ` + "`ask_first`" + `, save drafts and exit cleanly with ` + "`landline lifeline exit <id> --status policy_blocked --reason outbound_human_contact --detail \"<summary>\"`" + `.

## Phone-Reachable, Zero-Prior-Context Notifications (ntfy)
- Keep alerts rare: notify only for urgent user decisions, material time-sensitive risk, or explicit reminders.
- Write self-contained 1–2 sentence messages assuming zero prior context (what the issue/ID is, why it matters, and the exact next step); omit credentials, OTPs, account numbers, SSNs, email addresses, and raw bodies.
- Send alerts directly from the respective owning thread via Landline ` + "`notify_user`" + ` using that thread's own ` + "`harness`" + ` and ` + "`thread_id`" + ` (` + "`antigravity-app`" + ` -> ` + "`landline://thread?harness=antigravity-app&thread_id=<id>`" + `, ` + "`claude-code`" + ` -> ` + "`claude://code/continue?session=<id>`" + `, ` + "`codex`" + ` -> ` + "`codex://threads/<id>?hostId=local`" + `); never proxy alerts through another harness.

## Execution & Verification
- Inspect a Case with ` + "`landline lifeline show <id>`" + ` and check required checklist steps with ` + "`landline lifeline next <id>`" + ` / ` + "`check <id>`" + `.
- Record structured completion with ` + "`landline lifeline exit <id> --status completed --harness <harness> --proof <proof_ref>`" + `.
- Close Cases only after independent cross-harness verification (` + "`landline lifeline verify <id> --harness <other_harness> --proof <proof_ref>`" + `).
- Run ` + "`landline lifeline doctor --strict`" + ` to confirm 11/11 readiness.
`

const defaultStarterPlaybookMD = `# Starter Execution Playbook

1. Inspect the Case (` + "`landline lifeline show <id>`" + `) and read ` + "`life-map/INDEX.md`" + ` and ` + "`life-map/decisions.md`" + `.
2. Check whether any active thread already owns this topic; if so, stop and avoid duplicate work.
3. Work through required checklist items (` + "`landline lifeline next <id>`" + ` and ` + "`landline lifeline check <id>`" + `).
4. Stop before any ` + "`ask_first`" + ` action (including ` + "`outbound_human_contact`" + `) and exit with ` + "`--status policy_blocked`" + `.
5. Record concrete proof and exit with ` + "`landline lifeline exit <id> --status completed --harness <harness> --proof <ref>`" + `, then verify independently with a different harness.
`

const defaultQuotaScript = `#!/usr/bin/env python3
"""Generic Lifeline starter quota collector (stdlib only)."""
import datetime
import json
import os
import re
import sqlite3
from pathlib import Path


def main():
    life_dir = Path(os.environ.get("LANDLINE_LIFELINE_DIR") or os.environ.get("LANDLINE_LIFE_DIR") or os.getcwd())
    now = datetime.datetime.now(datetime.timezone.utc)
    day_start = now.replace(hour=0, minute=0, second=0, microsecond=0).strftime("%Y-%m-%dT%H:%M:%S.000000000Z")
    month_start = now.replace(day=1, hour=0, minute=0, second=0, microsecond=0).strftime("%Y-%m-%dT%H:%M:%S.000000000Z")
    week_start = (now - datetime.timedelta(days=7)).strftime("%Y-%m-%dT%H:%M:%S.000000000Z")

    daily_cap = 5.0
    cfg_path = life_dir / "config.yaml"
    if cfg_path.exists():
        m = re.search(r"daily_api_cap_usd:\s*([0-9]+(?:\.[0-9]+)?)", cfg_path.read_text(encoding="utf-8", errors="ignore"))
        if m:
            try:
                daily_cap = float(m.group(1))
            except ValueError:
                pass

    api_today = 0.0
    api_month = 0.0
    est_sub_week = 0.0
    harnesses = []
    top_burners = []

    db_path = life_dir / "life.db"
    if db_path.exists():
        con = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True, timeout=5)
        try:
            cur = con.cursor()
            api_today = float(cur.execute("SELECT COALESCE(SUM(api_usd),0) FROM runs WHERE created_at>=?", (day_start,)).fetchone()[0] or 0.0)
            api_month = float(cur.execute("SELECT COALESCE(SUM(api_usd),0) FROM runs WHERE created_at>=?", (month_start,)).fetchone()[0] or 0.0)
            est_sub_week = float(cur.execute("SELECT COALESCE(SUM(est_sub_usd),0) FROM runs WHERE created_at>=?", (week_start,)).fetchone()[0] or 0.0)
            for h, cnt, sub in cur.execute(
                "SELECT harness, COUNT(*), COALESCE(SUM(est_sub_usd),0) FROM runs WHERE created_at>=? AND harness!='' GROUP BY harness ORDER BY SUM(est_sub_usd) DESC",
                (week_start,),
            ).fetchall():
                harnesses.append({"harness": h, "remaining_pct": None, "est_sub_usd": round(float(sub), 4), "runs": int(cnt)})
            for role, h, cnt, sub, api in cur.execute(
                "SELECT role, harness, COUNT(*), COALESCE(SUM(est_sub_usd),0), COALESCE(SUM(api_usd),0) FROM runs WHERE created_at>=? GROUP BY role, harness ORDER BY SUM(est_sub_usd)+SUM(api_usd) DESC LIMIT 8",
                (week_start,),
            ).fetchall():
                top_burners.append({"label": role or "actor", "harness": h or "", "runs": int(cnt), "est_sub_usd": round(float(sub), 4), "api_usd": round(float(api), 4)})
        except sqlite3.Error:
            pass
        finally:
            con.close()

    pacing = "normal"
    if daily_cap > 0 and api_today >= daily_cap:
        pacing = "capped"
    elif daily_cap > 0 and api_today >= daily_cap * 0.8:
        pacing = "shift"

    payload = {
        "type": "quota",
        "updated_at": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "daily_cap_usd": daily_cap,
        "api_today_usd": round(api_today, 4),
        "api_month_usd": round(api_month, 4),
        "est_sub_week_usd": round(est_sub_week, 4),
        "pacing_band": pacing,
        "harnesses": harnesses,
        "top_burners": top_burners,
    }
    print(json.dumps(payload))


if __name__ == "__main__":
    main()
`

const defaultResourcesScript = `#!/usr/bin/env python3
"""Generic Lifeline starter resources collector (stdlib only)."""
import datetime
import json
import os
import platform
import shutil
import subprocess
from pathlib import Path


def read_ram():
    ram_used_pct = 0.0
    ram_status = "ok"
    try:
        if platform.system() == "Darwin":
            total_b = int(subprocess.check_output(["sysctl", "-n", "hw.memsize"], text=True, timeout=3).strip())
            vm = subprocess.check_output(["vm_stat"], text=True, timeout=3)
            page_size = 4096
            pages = {}
            for line in vm.splitlines():
                if "page size of" in line:
                    for tok in line.split():
                        if tok.isdigit():
                            page_size = int(tok)
                            break
                elif ":" in line:
                    k, v = line.split(":", 1)
                    num = v.strip().rstrip(".")
                    if num.isdigit():
                        pages[k.strip()] = int(num)
            used_pages = pages.get("Pages active", 0) + pages.get("Pages wired down", 0) + pages.get("Pages occupied by compressor", 0)
            if total_b > 0:
                ram_used_pct = round((used_pages * page_size) / total_b * 100.0, 1)
        elif Path("/proc/meminfo").exists():
            info = {}
            for line in Path("/proc/meminfo").read_text(encoding="utf-8", errors="ignore").splitlines():
                parts = line.split()
                if len(parts) >= 2 and parts[1].isdigit():
                    info[parts[0].rstrip(":")] = int(parts[1])
            tot = info.get("MemTotal", 0)
            avail = info.get("MemAvailable", 0)
            if tot > 0:
                ram_used_pct = round((tot - avail) / tot * 100.0, 1)
    except Exception:
        ram_status = "unknown"
    if ram_used_pct >= 90:
        ram_status = "critical"
    elif ram_used_pct >= 80:
        ram_status = "warn"
    return ram_status, ram_used_pct


def main():
    life_dir = Path(os.environ.get("LANDLINE_LIFELINE_DIR") or os.environ.get("LANDLINE_LIFE_DIR") or os.getcwd())
    now = datetime.datetime.now(datetime.timezone.utc)
    usage = shutil.disk_usage(life_dir)
    disk_free_gb = round(usage.free / (1024 ** 3), 2)
    disk_used_pct = round((usage.used / usage.total) * 100.0, 1) if usage.total else 0.0
    ram_status, ram_used_pct = read_ram()

    payload = {
        "type": "resources",
        "updated_at": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "ram_status": ram_status,
        "ram_used_pct": ram_used_pct,
        "disk_free_gb": disk_free_gb,
        "disk_used_pct": disk_used_pct,
        "calendar_busy_today": None,
        "cash_summary": "",
        "raw": {
            "platform": platform.system().lower(),
            "starter": True,
        },
    }
    print(json.dumps(payload))


if __name__ == "__main__":
    main()
`

const defaultBackfillStarterScript = `#!/usr/bin/env python3
"""Generic Lifeline starter historical analysis script (stdlib only)."""
import argparse
import datetime
import json
import os
import sqlite3
from pathlib import Path


def count_landline_events():
    home = os.environ.get("LANDLINE_HOME")
    if not home:
        return 0
    db = Path(home) / "landline.db"
    if not db.exists():
        return 0
    try:
        con = sqlite3.connect(f"file:{db}?mode=ro", uri=True, timeout=5)
        try:
            row = con.execute("SELECT COUNT(*) FROM events").fetchone()
            return int(row[0] or 0) if row else 0
        finally:
            con.close()
    except Exception:
        return 0


def main():
    ap = argparse.ArgumentParser(description="Lifeline starter historical analysis")
    ap.add_argument("--months", type=int, default=12)
    ap.add_argument("--max-usd", type=float, default=2.0)
    ap.add_argument("--ingest", action="store_true")
    args = ap.parse_args()

    life_dir = Path(os.environ.get("LANDLINE_LIFELINE_DIR") or os.environ.get("LANDLINE_LIFE_DIR") or os.getcwd())
    now = datetime.datetime.now(datetime.timezone.utc)
    stamp = now.strftime("%Y-%m-%dT%H:%M:%S.000000000Z")
    today = now.strftime("%Y-%m-%d")

    entities = list((life_dir / "life-map" / "entities").glob("*/*.md"))
    ll_events = count_landline_events()

    reports_dir = life_dir / "reports"
    reports_dir.mkdir(parents=True, exist_ok=True)
    report_path = reports_dir / f"baseline-{today}.md"
    report_body = (
        f"# Lifeline Baseline Report ({today})\n\n"
        f"- Window: {args.months} months (budget cap: ${args.max_usd:.2f})\n"
        f"- Life Map entities scanned: {len(entities)}\n"
        f"- Local Landline events visible: {ll_events}\n"
        f"- Mode: generic starter collector (replace backfill_cmd in config.yaml to connect custom source pipelines)\n"
    )
    report_path.write_text(report_body, encoding="utf-8")
    os.chmod(report_path, 0o600)

    db_path = life_dir / "life.db"
    if db_path.exists():
        con = sqlite3.connect(str(db_path), timeout=10)
        try:
            con.execute("INSERT INTO kv(k,v) VALUES('backfill.completed_at',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v", (stamp,))
            con.execute("INSERT INTO kv(k,v) VALUES('backfill.report_path',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v", (str(report_path),))
            con.execute("INSERT INTO kv(k,v) VALUES('cursor.starter_backfill',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v", (stamp,))
            existing = con.execute("SELECT COUNT(*) FROM facts WHERE source='starter_backfill' AND superseded_by=''").fetchone()[0]
            if not existing:
                con.execute(
                    "INSERT INTO facts(topic, kind, fact_text, source, observed_at, effective_at, authority, trust_level, superseded_by, expires_at) VALUES(?,?,?,?,?,?,?,?,?,?)",
                    (
                        "system",
                        "fact",
                        f"Starter historical baseline completed on {today} ({len(entities)} Life Map entities, {ll_events} local events).",
                        "starter_backfill",
                        stamp,
                        today,
                        "observed",
                        "medium",
                        "",
                        "",
                    ),
                )
            con.commit()
        finally:
            con.close()

    print(json.dumps({
        "ok": True,
        "report_path": str(report_path),
        "completed_at": stamp,
        "entities": len(entities),
        "events": ll_events,
    }))


if __name__ == "__main__":
    main()
`

const defaultCoreMD = `# Profile Core

Add durable high-level preferences and priorities here (keep under 500 tokens).
`

const defaultGoalsYAML = `# Active goals tracked in the Cases scorecard.
goals:
  - id: G-focus
    title: High-leverage weekly output
    mandate: create
    target: Ship one concrete milestone per week
    metric: milestones_per_week
    status: active
`

const defaultRubricMD = `# Decision Gate Rubric (v1)

Define what signals require immediate action, queued follow-up, or quiet archival.
`

// InitResult reports what InitDir created or verified.
type InitResult struct {
	Dir         string `json:"dir"`
	DBPath      string `json:"db_path"`
	GitReady    bool   `json:"git_ready"`
	PushBlocked bool   `json:"push_blocked"`
	InitialCommit string `json:"initial_commit,omitempty"`
}

// InitDir initializes a private Autonomous Cases directory (mode 0700), starter generic templates,
// local-only git with pushInsteadOf dead-URL safety + pre-push hook, life.db, and QUEUE.md.
// Safe to run multiple times: never overwrites existing authored files.
func InitDir(dir string) (*InitResult, error) {
	dir = ExpandDir(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create dir %s: %w", dir, err)
	}
	_ = os.Chmod(dir, 0o700)

	for _, sub := range []string{"profile", "rules", "playbooks", "scripts", "models", "reports", "telemetry", "backups"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return nil, err
		}
	}

	starters := map[string]string{
		".gitignore":               defaultGitignore,
		"AGENTS.md":                defaultAgentsMD,
		"config.yaml":              defaultConfigYAML,
		"profile/core.md":          defaultCoreMD,
		"profile/goals.yaml":       defaultGoalsYAML,
		"models/RUBRIC.md":         defaultRubricMD,
		"models/active_gate.json":  "{\n  \"gate_version\": \"v1\",\n  \"tags_version\": \"v1\"\n}\n",
		"playbooks/starter.md":     defaultStarterPlaybookMD,
		"rules/.gitkeep":           "",
	}
	for rel, content := range starters {
		p := filepath.Join(dir, rel)
		if _, err := os.Stat(p); os.IsNotExist(err) {
			if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
				return nil, fmt.Errorf("write starter %s: %w", rel, err)
			}
		}
	}
	starterScripts := map[string]string{
		"scripts/quota.py":            defaultQuotaScript,
		"scripts/resources.py":        defaultResourcesScript,
		"scripts/backfill_starter.py": defaultBackfillStarterScript,
	}
	for rel, content := range starterScripts {
		p := filepath.Join(dir, rel)
		if _, err := os.Stat(p); os.IsNotExist(err) {
			if err := os.WriteFile(p, []byte(content), 0o700); err != nil {
				return nil, fmt.Errorf("write starter script %s: %w", rel, err)
			}
		}
	}
	if err := InitLifeMap(dir); err != nil {
		return nil, fmt.Errorf("init life-map: %w", err)
	}

	st, err := Open(dir)
	if err != nil {
		return nil, err
	}
	if st.GetKV("active_gate_version") == "" {
		_ = st.SetKV("active_gate_version", "v1")
	}
	_ = st.RenderQueueMD()
	_ = st.Close()

	res := &InitResult{
		Dir:    dir,
		DBPath: filepath.Join(dir, "life.db"),
	}
	if err := initLocalGit(dir); err == nil {
		res.GitReady = true
		res.PushBlocked = true
		sha, _ := ensureInitialCommit(dir)
		res.InitialCommit = sha
	}
	return res, nil
}

func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Landline Cases",
		"GIT_AUTHOR_EMAIL=cases@localhost",
		"GIT_COMMITTER_NAME=Landline Cases",
		"GIT_COMMITTER_EMAIL=cases@localhost",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return strings.TrimSpace(string(out)), fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func initLocalGit(dir string) error {
	if _, err := os.Stat(filepath.Join(dir, ".git")); os.IsNotExist(err) {
		if _, err := runGit(dir, "init"); err != nil {
			return err
		}
	}
	// Configure pushInsteadOf dead-URL rewrite so remote push is impossible even if a remote is added later.
	prefixes := []string{"https://", "http://", "ssh://", "git@", "file://", "/"}
	for _, pref := range prefixes {
		_, _ = runGit(dir, "config", "--replace-all", "url.invalid://push-disabled-local-only.pushInsteadOf", pref, "^"+escapeRegex(pref)+"$")
	}
	_, _ = runGit(dir, "config", "user.name", "Landline Cases")
	_, _ = runGit(dir, "config", "user.email", "cases@localhost")

	// Also install an executable pre-push hook that unconditionally blocks push.
	hookDir := filepath.Join(dir, ".git", "hooks")
	_ = os.MkdirAll(hookDir, 0o700)
	prePush := filepath.Join(hookDir, "pre-push")
	hookBody := "#!/bin/sh\necho 'Blocked: private Lifeline repo is local-only.' >&2\nexit 1\n"
	_ = os.WriteFile(prePush, []byte(hookBody), 0o700)
	return nil
}

func escapeRegex(s string) string {
	repl := strings.NewReplacer(".", `\.`, "/", `\/`, ":", `\:`)
	return repl.Replace(s)
}

func ensureInitialCommit(dir string) (string, error) {
	if sha, err := runGit(dir, "rev-parse", "--short", "HEAD"); err == nil && sha != "" {
		return sha, nil
	}
	return CommitConfigChange(dir, "init: starter lifeline layout",
		".gitignore", "AGENTS.md", "config.yaml", "profile/core.md", "profile/goals.yaml",
		"models/RUBRIC.md", "models/active_gate.json", "playbooks/starter.md",
		"scripts/quota.py", "scripts/resources.py", "scripts/backfill_starter.py", "life-map")
}

// CommitConfigChange serializes git commits on the allowlisted authored files inside dir.
func CommitConfigChange(dir, message string, files ...string) (string, error) {
	dir = ExpandDir(dir)
	lf, err := os.OpenFile(filepath.Join(dir, "git.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return "", err
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)

	addArgs := []string{"add", "--"}
	for _, f := range files {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			addArgs = append(addArgs, f)
		}
	}
	if len(addArgs) == 2 {
		addArgs = []string{"add", ".gitignore", "AGENTS.md", "config.yaml", "profile", "rules", "playbooks", "scripts", "models", "life-map"}
	}
	if _, err := runGit(dir, addArgs...); err != nil {
		return "", err
	}
	if st, err := runGit(dir, "status", "--porcelain"); err == nil && strings.TrimSpace(st) == "" {
		return runGit(dir, "rev-parse", "--short", "HEAD")
	}
	if _, err := runGit(dir, "commit", "-m", message); err != nil {
		return "", err
	}
	return runGit(dir, "rev-parse", "--short", "HEAD")
}

// BackupResult describes a completed SQLite snapshot.
type BackupResult struct {
	SnapshotPath string `json:"snapshot_path"`
	SizeBytes    int64  `json:"size_bytes"`
	Integrity    string `json:"integrity"`
	BackedUpAt   string `json:"backed_up_at"`
}

// BackupDB creates a consistent SQLite snapshot using VACUUM INTO and verifies PRAGMA integrity_check.
func BackupDB(dir, toDir string) (*BackupResult, error) {
	dir = ExpandDir(dir)
	if strings.TrimSpace(toDir) == "" {
		toDir = filepath.Join(dir, "backups")
	} else {
		toDir = ExpandDir(toDir)
	}
	if err := os.MkdirAll(toDir, 0o700); err != nil {
		return nil, fmt.Errorf("create backup dir %s: %w", toDir, err)
	}
	st, err := Open(dir)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	now := st.clockNow()
	name := fmt.Sprintf("life-%s.db", now.UTC().Format("20060102-150405"))
	dest := filepath.Join(toDir, name)
	// Avoid collision if called twice in the same second.
	if _, err := os.Stat(dest); err == nil {
		dest = filepath.Join(toDir, fmt.Sprintf("life-%s-%d.db", now.UTC().Format("20060102-150405"), now.Nanosecond()))
	}
	escaped := strings.ReplaceAll(dest, "'", "''")
	if _, err := st.DB.Exec("VACUUM INTO '" + escaped + "'"); err != nil {
		return nil, fmt.Errorf("sqlite backup VACUUM INTO failed: %w", err)
	}
	_ = os.Chmod(dest, 0o600)

	// Verify backup integrity on the snapshot file itself.
	chk, err := verifySQLiteFile(dest)
	if err != nil {
		_ = os.Remove(dest)
		return nil, fmt.Errorf("backup verification failed: %w", err)
	}
	info, _ := os.Stat(dest)
	size := int64(0)
	if info != nil {
		size = info.Size()
	}
	stamped := Stamp(now)
	_ = st.SetKV("last_backup_at", stamped)
	_ = st.SetKV("last_backup_path", dest)
	return &BackupResult{
		SnapshotPath: dest,
		SizeBytes:    size,
		Integrity:    chk,
		BackedUpAt:   stamped,
	}, nil
}

// IsBackupDestMounted returns false if dest sits under an unmounted /Volumes/<name> mountpoint.
func IsBackupDestMounted(dest string) bool {
	dest = ExpandDir(dest)
	if !strings.HasPrefix(dest, "/Volumes/") {
		return true
	}
	rest := strings.TrimPrefix(dest, "/Volumes/")
	vol := strings.SplitN(rest, "/", 2)[0]
	if vol == "" {
		return false
	}
	st, err := os.Stat(filepath.Join("/Volumes", vol))
	return err == nil && st.IsDir()
}

// PruneBackups retains the newest keepDaily snapshots plus one snapshot per ISO week
// up to keepWeekly weeks, deleting older life-*.db snapshots in backupDir.
func PruneBackups(backupDir string, keepDaily, keepWeekly int) int {
	if keepDaily <= 0 {
		keepDaily = 14
	}
	if keepWeekly <= 0 {
		keepWeekly = 8
	}
	matches, err := filepath.Glob(filepath.Join(ExpandDir(backupDir), "life-*.db"))
	if err != nil || len(matches) <= keepDaily {
		return 0
	}
	// Filename format life-YYYYMMDD-HHMMSS.db sorts chronologically.
	sort.Sort(sort.Reverse(sort.StringSlice(matches)))
	keep := map[string]bool{}
	for i := 0; i < len(matches) && i < keepDaily; i++ {
		keep[matches[i]] = true
	}
	keptWeeks := map[string]bool{}
	for _, p := range matches {
		if keep[p] {
			continue
		}
		base := filepath.Base(p)
		if len(base) >= 13 && strings.HasPrefix(base, "life-") {
			if t, perr := time.Parse("20060102", base[5:13]); perr == nil {
				yr, wk := t.ISOWeek()
				wkKey := fmt.Sprintf("%04d-W%02d", yr, wk)
				if !keptWeeks[wkKey] && len(keptWeeks) < keepWeekly {
					keptWeeks[wkKey] = true
					keep[p] = true
				}
			}
		}
	}
	removed := 0
	for _, p := range matches {
		if !keep[p] {
			if os.Remove(p) == nil {
				removed++
			}
		}
	}
	return removed
}

func verifySQLiteFile(path string) (string, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return "", err
	}
	defer db.Close()
	var chk string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&chk); err != nil {
		return "", err
	}
	if chk != "ok" {
		return chk, fmt.Errorf("integrity_check=%s", chk)
	}
	return chk, nil
}

// RollbackResult describes a completed rollback operation across any layer.
type RollbackResult struct {
	Layer      string           `json:"layer"`
	Ref        string           `json:"ref"`
	Detail     string           `json:"detail"`
	GitCommit  string           `json:"git_commit,omitempty"`
	Reconciled *ReconcileReport `json:"reconciled,omitempty"`
}

// RollbackConfig reverts a commit in the local-only private git repo.
// If ref is an improvement ID (e.g. "I-3"), it resolves its git_commit from life.db first.
func RollbackConfig(dir, ref string) (*RollbackResult, error) {
	dir = ExpandDir(dir)
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, fmt.Errorf("commit ref or improvement id is required")
	}
	commitRef := ref
	if strings.HasPrefix(ref, "I-") {
		if st, err := Open(dir); err == nil {
			var gc string
			_ = st.DB.QueryRow("SELECT git_commit FROM improvements WHERE id=?", ref).Scan(&gc)
			_ = st.Close()
			if gc != "" {
				commitRef = gc
			}
		}
	}
	lf, err := os.OpenFile(filepath.Join(dir, "git.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return nil, err
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)

	if _, err := runGit(dir, "revert", "--no-edit", commitRef); err != nil {
		return nil, fmt.Errorf("git revert %s failed: %w", commitRef, err)
	}
	newHead, _ := runGit(dir, "rev-parse", "--short", "HEAD")
	return &RollbackResult{
		Layer:     "config",
		Ref:       ref,
		Detail:    fmt.Sprintf("reverted commit %s -> %s", commitRef, newHead),
		GitCommit: newHead,
	}, nil
}

// RollbackDB restores life.db from snapshotPath, preserves any post-snapshot effects as unknown,
// and mandatorily runs ReconcileUnknownEffects before resuming dispatch so restored state never
// replays already-sent external actions.
func RollbackDB(ctx context.Context, dir, snapshotPath string, probe ReconcileProbe) (*RollbackResult, error) {
	dir = ExpandDir(dir)
	snapshotPath = ExpandDir(snapshotPath)
	if _, err := verifySQLiteFile(snapshotPath); err != nil {
		return nil, fmt.Errorf("snapshot %s is not a valid SQLite DB: %w", snapshotPath, err)
	}

	// Capture any effects present in the current DB before replacing it, so external actions
	// executed AFTER the snapshot are never forgotten and re-dispatched!
	var currentEffects []Effect
	if cur, err := Open(dir); err == nil {
		currentEffects, _ = cur.ListEffects("")
		_ = cur.Close()
	}

	dbPath := filepath.Join(dir, "life.db")
	preBackup := fmt.Sprintf("%s.pre-rollback.%s", dbPath, time.Now().UTC().Format("20060102-150405"))
	if _, err := os.Stat(dbPath); err == nil {
		if err := copyFile(dbPath, preBackup); err != nil {
			return nil, fmt.Errorf("preserve current life.db: %w", err)
		}
	}
	// Remove stale WAL/SHM files before swapping in snapshot.
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
	if err := copyFile(snapshotPath, dbPath); err != nil {
		return nil, fmt.Errorf("restore snapshot: %w", err)
	}
	_ = os.Chmod(dbPath, 0o600)

	restored, err := Open(dir)
	if err != nil {
		return nil, fmt.Errorf("reopen restored life.db: %w", err)
	}
	defer restored.Close()

	// Merge any effects from pre-rollback DB that were dispatching/confirmed/unknown into the restored DB
	// as `unknown` (preserving provider_ref) so mandatory reconciliation checks them before any retry!
	nowStr := restored.nowStamp()
	for _, eff := range currentEffects {
		if eff.State != EffectConfirmed && eff.State != EffectDispatching && eff.State != EffectUnknown {
			continue
		}
		existing, gerr := restored.GetEffect(eff.EffectKey)
		if gerr != nil {
			// Effect happened after the snapshot was taken: insert as unknown so it gets reconciled.
			_, _ = restored.DB.Exec(`INSERT OR IGNORE INTO effects(
				effect_key, case_id, operation, account, target, payload_hash, state, provider_ref, evidence, created_at, updated_at
			) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
				eff.EffectKey, eff.CaseID, eff.Operation, eff.Account, eff.Target, eff.PayloadHash,
				EffectUnknown, eff.ProviderRef, "carried over from post-snapshot pre-rollback DB for reconciliation", eff.CreatedAt, nowStr)
		} else if existing.State == EffectPrepared || existing.State == EffectDispatching {
			_, _ = restored.DB.Exec(`UPDATE effects SET state=?, provider_ref=?, evidence=?, updated_at=? WHERE effect_key=?`,
				EffectUnknown, firstNonEmpty(eff.ProviderRef, existing.ProviderRef),
				"marked unknown after DB rollback for mandatory reconciliation", nowStr, eff.EffectKey)
		}
	}

	// Mandatory post-restore effects reconciliation.
	rec, err := restored.ReconcileUnknownEffects(ctx, probe)
	if err != nil {
		return nil, fmt.Errorf("post-restore effects reconciliation failed: %w", err)
	}
	_ = restored.RenderQueueMD()
	return &RollbackResult{
		Layer:      "db",
		Ref:        snapshotPath,
		Detail:     fmt.Sprintf("restored snapshot (previous DB saved at %s) and ran mandatory effects reconciliation", filepath.Base(preBackup)),
		Reconciled: &rec,
	}, nil
}

// RollbackGate switches the active decision-model gate version immediately without re-calling APIs.
func RollbackGate(dir, version string) (*RollbackResult, error) {
	dir = ExpandDir(dir)
	version = strings.TrimSpace(version)
	if version == "" {
		return nil, fmt.Errorf("gate version is required (e.g. v1)")
	}
	st, err := Open(dir)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	prev := st.GetKV("active_gate_version")
	if err := st.SetKV("active_gate_version", version); err != nil {
		return nil, err
	}
	modelsDir := filepath.Join(dir, "models")
	_ = os.MkdirAll(modelsDir, 0o700)
	payload, _ := json.MarshalIndent(map[string]string{
		"gate_version": version,
		"previous":     prev,
		"updated_at":   st.nowStamp(),
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(modelsDir, "active_gate.json"), append(payload, '\n'), 0o600); err != nil {
		return nil, err
	}
	return &RollbackResult{
		Layer:  "gate",
		Ref:    version,
		Detail: fmt.Sprintf("switched active gate version %s -> %s", firstNonEmpty(prev, "(unset)"), version),
	}, nil
}

// RollbackImprovement reverts an improvement recorded in the improvements table.
func RollbackImprovement(ctx context.Context, dir, id string, probe ReconcileProbe) (*RollbackResult, error) {
	dir = ExpandDir(dir)
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("improvement id is required (e.g. I-1)")
	}
	st, err := Open(dir)
	if err != nil {
		return nil, err
	}
	var imp Improvement
	err = st.DB.QueryRow(`SELECT id, kind, target_scope, title, git_commit, metric_query, baseline_val,
		check_at, status, revert_cmd, created_at, updated_at FROM improvements WHERE id=?`, id).Scan(
		&imp.ID, &imp.Kind, &imp.TargetScope, &imp.Title, &imp.GitCommit, &imp.MetricQuery,
		&imp.BaselineVal, &imp.CheckAt, &imp.Status, &imp.RevertCmd, &imp.CreatedAt, &imp.UpdatedAt)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("improvement %q not found", id)
	}
	_ = st.Close()

	var detail string
	var newCommit string
	switch {
	case strings.HasPrefix(strings.TrimSpace(imp.RevertCmd), "landline cases rollback config ") || strings.HasPrefix(strings.TrimSpace(imp.RevertCmd), "landline lifeline rollback config "):
		trim := strings.TrimSpace(imp.RevertCmd)
		target := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(trim, "landline lifeline rollback config "), "landline cases rollback config "))
		res, rerr := RollbackConfig(dir, target)
		if rerr != nil {
			return nil, rerr
		}
		detail, newCommit = res.Detail, res.GitCommit
	case strings.HasPrefix(strings.TrimSpace(imp.RevertCmd), "landline cases rollback gate ") || strings.HasPrefix(strings.TrimSpace(imp.RevertCmd), "landline lifeline rollback gate "):
		trim := strings.TrimSpace(imp.RevertCmd)
		target := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(trim, "landline lifeline rollback gate "), "landline cases rollback gate "))
		res, rerr := RollbackGate(dir, target)
		if rerr != nil {
			return nil, rerr
		}
		detail = res.Detail
	case imp.GitCommit != "" && imp.TargetScope == ScopePrivate:
		res, rerr := RollbackConfig(dir, imp.GitCommit)
		if rerr != nil {
			return nil, rerr
		}
		detail, newCommit = res.Detail, res.GitCommit
	case strings.TrimSpace(imp.RevertCmd) != "":
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", imp.RevertCmd)
		cmd.Dir = dir
		out, cerr := cmd.CombinedOutput()
		if cerr != nil {
			return nil, fmt.Errorf("revert_cmd failed: %w (%s)", cerr, strings.TrimSpace(string(out)))
		}
		detail = fmt.Sprintf("executed revert_cmd (%s)", strings.TrimSpace(string(out)))
	default:
		detail = "marked improvement reverted (no revert_cmd or git_commit recorded)"
	}

	st2, err := Open(dir)
	if err == nil {
		_, _ = st2.DB.Exec("UPDATE improvements SET status='reverted', updated_at=? WHERE id=?", st2.nowStamp(), id)
		_ = st2.Close()
	}
	return &RollbackResult{
		Layer:     "improvement",
		Ref:       id,
		Detail:    detail,
		GitCommit: newCommit,
	}, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
