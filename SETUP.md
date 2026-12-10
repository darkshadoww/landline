# Landline Agent Setup & Customization Playbook

This file is the single, idempotent playbook for any AI coding agent (Claude Code, Codex, Cursor, Windsurf, Antigravity) to **install, configure, verify, or customize** Landline directly on a user's Mac — with **no repo checkout required**.

---

## 0. Execution Model: 3-Wave Async DAG (Minimal Back-and-Forth)

Run setup like a **DAG**, never as a slow serial Q&A:

1. **Wave 1 — Run EVERYTHING automated first without blocking or asking:**
   - Probe current state.
   - Install `/Applications/Landline.app`, start the daemon, symlink the CLI into `~/.local/bin/landline` (if `~/.local/bin` is on `PATH` or creatable), and install any missing helper tools (`tailscale`, `gcloud` only if needed for cloud agents / Gmail API).
   - Apply all non-blocking recommended defaults immediately (Start at login, Keep Mac awake at 20% battery floor, 90-day retention, macOS notifications, Global MCP, Antigravity bridge, local Mac agents that are installed & signed in, and Noise filter + Auto-archive if a supported provider key already exists in `~/.env`).
   - Do **NOT** block on Full Disk Access before connecting local agents, setting power/retention/MCP defaults, or enabling Tailscale Funnel. Run every independent branch first.
2. **Wave 2 — Batch ALL remaining human clicks/inputs into ONE single checklist:**
   - Never ask for macOS permissions, OAuth sign-ins, API keys, or cloud-agent pastes one by one across 5 turns.
   - Pre-open the needed macOS Settings panes and the Landline dashboard, list **only** the unchecked human items in ONE crisp checklist so the user can knock them all out asynchronously in any order, and wait once.
3. **Wave 3 — Verify everything automatically once unlocked:**
   - Run all source read tests, agent self-test wakes, `landline doctor`, and `POST /v1/setup/done {"done":"true"}`. Report one compact green/red status table.

### Core Safety & Idempotency Rules

- **Idempotent always:** Check current state before every action. Never reinstall a healthy app, overwrite custom rules, duplicate connected agents, or re-run OAuth for already-connected accounts.
- **Never print secrets:** Read the admin bearer token from macOS Keychain into shell memory only — never echo, log, or paste it in chat or files:
  ```bash
  LL_TOKEN="$(security find-generic-password -s landline -a admin -w 2>/dev/null || true)"
  ```
- **Never edit SQLite directly:** Use `http://127.0.0.1:47600/v1/*` or `/Applications/Landline.app/Contents/MacOS/landline` for all structured settings. Edit only `~/.landline/*.md` directly on disk.
- **Keep private content out of chat:** Do not read or paste private message bodies unless the user explicitly asks.

---

## 1. Files and Paths on This Mac

| Path / Resource | Purpose | How to Modify |
|---|---|---|
| `/Applications/Landline.app` | Signed, notarized macOS app bundle | Install from latest GitHub Release `Landline.dmg` |
| `/Applications/Landline.app/Contents/MacOS/landline` | Bundled CLI binary (`status`, `doctor`, `open`, `agents`, `logs`, `sends`) | Run directly or symlink to `~/.local/bin/landline` |
| `~/Library/LaunchAgents/com.landline.serve.plist` | Background daemon (`http://127.0.0.1:47600`) | Managed by `POST /v1/permissions/start-at-login` |
| `~/.landline/INSTRUCTIONS.md` | Agent autonomy Mode (`Notify only`, `Assist`, `Act automatically`) + `## Exceptions` | Edit directly or `POST /v1/rules` |
| `~/.landline/LEARNINGS.md` | Durable factual notes agents read every wake (16 KB cap) | Edit directly or `POST /v1/rules` |
| `~/.landline/GATE-email-personal.md` | Personal mail noise-filter & auto-archive rules (`## Send`, `## Skip`, `## Archive`, `## How to judge`) | Edit directly or `POST /v1/gate/prompt` |
| `~/.landline/GATE-email-work.md` | Work mail noise-filter & auto-archive rules | Edit directly or `POST /v1/gate/prompt` |
| `~/.landline/GATE-messages.md` | iMessage, WhatsApp, and Calls noise-filter rules (`## Send`, `## Skip`, `## How to judge`) | Edit directly or `POST /v1/gate/prompt` |
| `~/.landline/gate-audit.jsonl` | Recent noise-filter decisions (metadata + scores only) | Read-only audit log |
| `~/.landline/landline.db` | Local SQLite store (events, agents, batches, config) | Managed via `http://127.0.0.1:47600/v1/*` only |
| macOS Keychain (`service="landline"`, `account="admin"`) | Local admin API bearer token (localhost only) | Read into `$LL_TOKEN` in shell memory |
| `~/.agents/skills/landline-inbox/SKILL.md`, `~/.claude/skills/landline-inbox/SKILL.md`, `~/.gemini/config/skills/landline-inbox/SKILL.md` | Auto-managed thin skill files for local agents | Managed by Landline (do not duplicate user rules here) |

---

## 2. Recommended Defaults

Apply all of these automatically in Wave 1 unless the user already customized them or asks otherwise:

| Setting | Recommended Default | API Endpoint |
|---|---|---|
| Start at login | `enabled: true` | `POST /v1/permissions/start-at-login` |
| Keep Mac awake | `enabled: true`, `min_battery_percent: 20`, `fallback_battery_minutes: 60` (`closed_lid: true` optional) | `POST /v1/power` |
| Agent autonomy Mode | `Notify only` (`mode: "none"`) for safe start (or user choice: `assist`, `act`) | `POST /v1/rules` |
| Noise filter | `enabled: true`, `daily_usd: 5`, Auto-archive **On** (`email-personal: true`, `email-work: true`) | `POST /v1/gate` |
| Cross-thread routing | `global_mcp: true` (adds Landline MCP to all Claude Code, Codex, and Antigravity threads) + Antigravity bridge on if installed | `POST /v1/threads/global-mcp`, `POST /v1/threads/agy-bridge` |
| Notifications | `macos: true` (optional `ntfy_url`) | `POST /v1/notify` |
| Local history retention | `90` days | `POST /v1/retention` |
| Public address (for cloud agents / Gmail push) | `tailscale` (Tailscale Funnel) | `POST /v1/ingress` |

---

## 3. Dependency Graph (DAG)

```text
[W1-A] Install Landline.app + start daemon + symlink CLI
   │
   ├──▶ [W1-B] Non-blocking defaults (start-at-login, keep-awake 20%, retention 90d, macOS notify, global MCP, agy bridge)
   ├──▶ [W1-C] Auto-connect installed & signed-in local Mac agents (claude-code, codex, antigravity, claude-desktop)
   ├──▶ [W1-D] Auto-enable Noise filter + Auto-archive if API key already present in ~/.env (never print key)
   ├──▶ [W1-E] Install optional CLI prereqs if missing (brew install tailscale / google-cloud-sdk only if needed)
   │
   ▼  (Collect ONLY what is still red/unconfigured into ONE user checklist)
[W2] Single async user batch (user completes in any order):
   ├── Full Disk Access (drag Landline.app + toggle on)
   ├── Contacts (click Allow)
   ├── Gmail API OAuth sign-in (or IMAP app password)
   ├── Optional: WhatsApp QR scan
   ├── Optional: Noise-filter API key (only if W1-D found none)
   ├── Optional: Closed-lid wake admin prompt (only if user wants lid-closed wake)
   └── Optional: Cloud agent paste (Dots / Grok Bot / Muse thin setup prompt)
   │
   ▼  (Once user finishes or polling detects green)
[W3] Automated verification (source read tests + agent self-test wakes + landline doctor + setup/done)
```

---

## 4. Wave 1: Automated Probe, Install & Non-Blocking Setup (Do Everything First)

### 4.1 Probe Current State (Idempotent Entry Point)

```bash
LL_BIN="/Applications/Landline.app/Contents/MacOS/landline"
echo "app_installed=$(test -d /Applications/Landline.app && echo yes || echo no)"
curl -fsS --max-time 3 http://127.0.0.1:47600/healthz 2>/dev/null || echo "daemon=stopped"

LL_TOKEN="$(security find-generic-password -s landline -a admin -w 2>/dev/null || true)"
if [ -n "$LL_TOKEN" ]; then
  for ep in /v1/status /v1/permissions /v1/setup/detect /v1/rules /v1/gate /v1/power /v1/retention /v1/notify /v1/ingress /v1/threads/harnesses; do
    echo "=== $ep ==="
    curl -fsS --max-time 5 -H "Authorization: Bearer $LL_TOKEN" "http://127.0.0.1:47600$ep"
    echo ""
  done
fi
```

If Landline is already installed and healthy and the user asked only to **customize** rules, filters, agents, or settings, jump straight to **Section 7**.

### 4.2 Install Landline.app, Launch Daemon & Symlink CLI (Idempotent)

```bash
if [ ! -d "/Applications/Landline.app" ]; then
  TMP_DMG="$(mktemp -t landline).dmg"
  MNT_DIR="$(mktemp -d -t landline-mnt)"
  curl -fL --max-time 180 -o "$TMP_DMG" \
    "https://github.com/darkshadoww/landline/releases/latest/download/Landline.dmg"
  hdiutil attach "$TMP_DMG" -mountpoint "$MNT_DIR" -nobrowse -quiet
  rm -rf /Applications/Landline.app
  cp -R "$MNT_DIR/Landline.app" /Applications/Landline.app
  hdiutil detach "$MNT_DIR" -quiet || true
  rm -rf "$TMP_DMG" "$MNT_DIR"
fi

mkdir -p "$HOME/.local/bin"
ln -sf "/Applications/Landline.app/Contents/MacOS/landline" "$HOME/.local/bin/landline"

if ! curl -fsS --max-time 3 http://127.0.0.1:47600/healthz >/dev/null 2>&1; then
  open -a /Applications/Landline.app
  for i in $(seq 1 20); do
    curl -fsS --max-time 2 http://127.0.0.1:47600/healthz && break
    sleep 1
  done
fi

LL_TOKEN="$(security find-generic-password -s landline -a admin -w)"
```

### 4.3 Apply All Non-Blocking Recommended Defaults Immediately

Run these without waiting for macOS permissions or email sign-in (each call is idempotent):

```bash
api_post() {
  curl -fsS --max-time 30 -X POST -H "Authorization: Bearer $LL_TOKEN" \
    -H "Content-Type: application/json" -d "$2" "http://127.0.0.1:47600$1"
  echo ""
}

# 1. Start at login
api_post /v1/permissions/start-at-login '{"enabled":true}'

# 2. Keep Mac awake (20% battery floor, 60m fallback; closed_lid stays off until user opts in)
api_post /v1/power '{"enabled":true,"closed_lid":false,"min_battery_percent":20,"fallback_battery_minutes":60}'

# 3. Retention (90 days) & macOS notifications
api_post /v1/retention '{"days":90}'
api_post /v1/notify '{"macos":"true"}'

# 4. Cross-thread routing (Global MCP for all Claude Code / Codex / Antigravity threads)
api_post /v1/threads/global-mcp '{"enabled":true}'
```

Also check `/v1/threads/harnesses` and `/v1/rules`:
- If `agy_bridge.app_installed == true` and `agy_bridge.registered == false`: call `api_post /v1/threads/agy-bridge '{"enabled":true}'`.
- If `INSTRUCTIONS.md` has not been customized yet, set safe default Mode (`api_post /v1/rules '{"mode":"none"}'`) unless the user already requested `assist` or `act`.

### 4.4 Auto-Connect Detected Local Mac Agents (Skip Already-Connected)

Inspect `GET /v1/setup/detect` (`coding_agents` + `codex_signed_in`) and `GET /v1/status` (`agents`):
- For each installed local agent not already connected (`claude-code`, `codex`, `antigravity`, `claude-desktop`), connect it immediately via:
  ```bash
  api_post /v1/agents '{"kind":"claude-code"}'
  api_post /v1/agents '{"kind":"codex"}'
  api_post /v1/agents '{"kind":"antigravity"}'
  api_post /v1/agents '{"kind":"claude-desktop"}'
  ```
- If a CLI is installed but not signed in, do **not** block — flag `claude login` / `codex login` / `agy` in the Wave 2 checklist.

### 4.5 Auto-Enable Noise Filter + Auto-Archive (If Key Exists in `~/.env`)

Check `GET /v1/gate`. If `enabled` is already `true`, leave it untouched. Otherwise:
- Inspect **key names only** in `~/.env` (never print secret values!) for `JEV_API_KEY`, `GEMINI_API_KEY`, `ANTHROPIC_API_KEY`, or `OPENAI_API_KEY`.
- If a key is present (prefer `JEV_API_KEY` -> `provider:"jev"`, then `GEMINI_API_KEY` -> `provider:"gemini"`, then `ANTHROPIC_API_KEY` -> `provider:"anthropic"`, then `OPENAI_API_KEY` -> `provider:"openai"`), load it into a shell variable and call `POST /v1/gate` with `enabled:"true"`, `daily_usd:"5"`, `archive_personal:"true"`, `archive_work:"true"`.
- If no key exists yet, do **not** block — add it to the Wave 2 checklist.

### 4.6 Install Optional CLI Tools Only When Needed (Non-Blocking)

- If the user wants Gmail API or cloud agents and `gcloud` or `tailscale` is missing, install via Homebrew automatically when `brew` is available (skip if already installed):
  - `command -v tailscale >/dev/null || brew install --cask tailscale`
  - `command -v gcloud >/dev/null || brew install --cask gcloud-cli`
- If Tailscale is already installed and signed in (`GET /v1/ingress` shows `available.tailscale == "ready"` and user wants cloud agents or Gmail Push), enable Funnel automatically (`api_post /v1/ingress '{"provider":"tailscale"}'`).

---

## 5. Wave 2: Single Batched Human Checklist (Async Unlock)

Inspect `/v1/permissions`, `/v1/status`, `/v1/gmail`, `/v1/gate`, and `/v1/ingress`. Collect **only** the items that still need a human click or decision, **open every required pane, app, and URL via CLI/API upfront** so the user never has to hunt for settings, and present **ONE** numbered checklist so the user can complete them all asynchronously:

1. **Open everything needed via CLI/API upfront (only for missing/red items):**
   ```bash
   # Full Disk Access pane + Finder highlighting Landline.app (only if full_disk_access.granted == false)
   api_post /v1/permissions/open '{"pane":"full_disk_access"}'
   api_post /v1/permissions/reveal '{}'

   # Contacts permission prompt (only if contacts.granted == false)
   api_post /v1/permissions/request '{"service":"contacts"}'

   # Landline dashboard (auto-authenticated via CLI) for Gmail API OAuth / WhatsApp QR
   "/Applications/Landline.app/Contents/MacOS/landline" open

   # Tailscale app (only if installed but not signed in, and user wants cloud agents or Gmail Push)
   open -a Tailscale

   # Provider API key page (only if Noise filter is still off and no key was found in ~/.env;
   # read the exact key_url from GET /v1/gate -> providers[].key_url and open it)
   open "<provider-key-url>"
   ```
   - Also open any CLI login URL or desktop app via `open` when needed (for example `open -a ChatGPT`, `open -a Claude`, or any Tailscale Funnel admin URL printed by `tailscale funnel`).
   - When the user opts into closed-lid wake, call `api_post /v1/power/authorize-closed-lid '{}'` directly to pop the native macOS Touch ID / password prompt.
2. **Present ONE short checklist of ONLY the unchecked items**, clearly separated into **Required** vs **Optional**:
   - **Required (if red):**
     - `Full Disk Access`: Drag `Landline.app` from Finder into the open System Settings window and toggle it On.
     - `Contacts`: Click **Allow** on the macOS prompt.
     - `Gmail`: In the open Landline window -> **Sources** -> click **Set up Gmail API** and sign in (or give IMAP email + app password).
   - **Optional (answer in the same reply if wanted):**
     - `Noise filter key`: Paste or point to a Jev / Gemini / Anthropic / OpenAI API key (if not already auto-enabled from `~/.env`).
     - `WhatsApp`: Click **Link WhatsApp** in Sources and scan the QR code.
     - `Closed-lid wake`: Say yes if you want Landline awake with the lid closed (triggers one macOS admin prompt via `POST /v1/power/authorize-closed-lid`).
     - `Cloud agents (Dots / Grok Bot / Muse)`: Say which ones you want; once ingress is active, fetch `/v1/dots-prompt`, `/v1/muse-prompt`, or `/v1/agents/prompt?kind=grokbot` and hand over the exact thin prompt(s).
     - `Autonomy Mode`: Confirm `Notify only` (default), `Assist`, or `Act automatically`.

Tell the user: **"Do whichever items you want in any order, then reply `done` (plus any optional preferences)."**

---

## 6. Wave 3: Automated Post-Unlock Verification & Finish

Once the user replies `done` (and after applying any optional choices from their reply):

1. **Apply any remaining user choices** (closed-lid authorization, Noise-filter key, Mode, cloud-agent prompts).
2. **Verify all Mac & Email sources (non-destructive read checks):**
   ```bash
   for src in imessage calls contacts; do
     api_post /v1/sources/test "{\"type\":\"$src\"}"
   done
   ```
   For each connected Gmail account from `GET /v1/gmail`, also run:
   ```bash
   api_post /v1/sources/test '{"type":"gmail","account":"<email>"}'
   ```
3. **Run live wake self-test for every connected wakeable agent:**
   ```bash
   api_post "/v1/agents/<agent-id>/test" '{}'
   ```
   Poll `GET /v1/status` until each self-test `batch_id` reaches `acked` (timeout 45s per agent; do not fail the whole run if one agent is offline, just flag it clearly).
4. **Mark onboarding done & run doctor:**
   ```bash
   api_post /v1/setup/done '{"done":"true"}'
   "/Applications/Landline.app/Contents/MacOS/landline" doctor
   ```
5. **Output one compact green/red status summary:**
   - Daemon & version, Start at login, Keep Mac awake (battery floor + lid state)
   - Permissions (`Full Disk Access`, `Contacts`)
   - Sources (`iMessage`, `Calls`, `Contacts`, `Gmail`/`IMAP`, `WhatsApp`)
   - Agents & live self-test results + Global MCP / Antigravity bridge
   - Mode, Noise filter, Auto-archive (`email-personal`, `email-work`), Retention

---

## 7. Customizing & Tuning Landline Anytime (Direct Reference)

Use this section whenever the user wants to adjust rules, filters, permissions, group chats, or settings on an already-installed Mac.

### A. Customize Inbox Rules & Noise Filter (Interactive Loop)

1. **Inspect first:** Read existing files under `~/.landline/` (`INSTRUCTIONS.md`, `LEARNINGS.md`, `GATE-email-personal.md`, `GATE-email-work.md`, `GATE-messages.md`) and the last ~60 lines of `~/.landline/gate-audit.jsonl` to spot false positives (noise sent to agents) or false negatives (important items skipped).
2. **Batch targeted questions into one short message:**
   - VIP people, domains, companies, or active topics that must always wake (`## Send`).
   - Routine categories to keep quiet vs auto-archive (`## Skip` vs `## Archive`: receipts, statements, shipping, calendar reminders, CI alerts, newsletters, cold pitches).
   - Autonomy Mode (`Notify only`, `Assist`, or `Act automatically`) and hard boundaries for `INSTRUCTIONS.md`.
3. **Edit directly & preserve required headings:**
   - `INSTRUCTIONS.md`: `## Mode: Notify only` (or `Assist` / `Act automatically`) and `## Exceptions`.
   - `GATE-email-personal.md` / `GATE-email-work.md`: exact headings `## Send`, `## Skip`, `## Archive`, `## How to judge` with `- ` bullets.
   - `GATE-messages.md`: exact headings `## Send`, `## Skip`, `## How to judge` with `- ` bullets.
   - Remember: when Auto-archive is Off for a mailbox, Landline folds `## Archive` into `## Skip`. Auto-archive removes only the `INBOX` label (never deletes). Real non-image/non-ICS attachments always wake the agent.
4. **Dry-run verify before relying on new rules:**
   ```bash
   api_post /v1/gate/simulate '{"per_source":50}'
   ```
   Poll `GET /v1/gate/simulate` until finished and report any unexpected `Send`, `Skip`, or `Archive` matches.

### B. Direct Local API Cheat Sheet (`http://127.0.0.1:47600`, `Authorization: Bearer $LL_TOKEN`)

- **Change Mode:** `POST /v1/rules` with `{"mode":"none"|"assist"|"act"}`
- **Per-agent Read / Send permissions:**
  - Read: `GET /v1/agents/<id>/permissions`
  - Update: `POST /v1/agents/<id>/permissions` with `{"sources":{"messages":{"read":true,"send":false},"whatsapp":{"read":true,"send":false},"email":{"notify":true,"read":true,"send":false},"contacts":{"read":true,"write":false},"calls":{"read":true}}}`
- **Toggle Auto-archive per mailbox:** `POST /v1/gate` with `{"caps_only":"true","archive_personal":"true"|"false","archive_work":"true"|"false"}`
- **Change Noise-filter spend cap or threshold:** `POST /v1/gate` with `{"caps_only":"true","daily_usd":"5","monthly_usd":"50","wake_at":"0.3"}`
- **Pause / resume Noise filter:** `POST /v1/gate` with `{"enabled":"false"}`
- **Mute or filter specific group chats:** `GET /v1/chats`, then `POST /v1/chats` with `{"id":"<chat-id>","mode":"all"|"mention_or_reply"|"off"}`
- **Adjust Keep Mac awake / battery floor:** `POST /v1/power` with `{"enabled":true,"closed_lid":false,"min_battery_percent":20,"fallback_battery_minutes":60}`
- **Authorize closed-lid wake:** `POST /v1/power/authorize-closed-lid` with `{}`
- **Adjust notifications (macOS / ntfy):** `POST /v1/notify` with `{"macos":"true","ntfy_url":"https://ntfy.sh/<topic>"}` (test: `POST /v1/notify/test`)
- **Adjust history retention:** `POST /v1/retention` with `{"days":90}` (`0` keeps forever)
- **Emergency Pause / Resume all wakes & sends:** `POST /v1/pause` with `{"paused":"true"|"false"}`
- **CLI shortcuts (`landline` or `/Applications/Landline.app/Contents/MacOS/landline`):** `status`, `doctor`, `open`, `agents`, `logs`, `sends`, `pause`, `resume`
