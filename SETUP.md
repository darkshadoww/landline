# Landline Agent Setup & Customization Playbook

This file is the single, idempotent playbook for any AI coding agent (Claude Code, Codex, Cursor, Windsurf, Antigravity) to **install, configure, verify, or customize** Landline directly on a user's Mac — with **no repo checkout required**.

---

## 0. Rules for the agent (read first)

1. **Be idempotent.** Always inspect current state before acting. Never reinstall a healthy `/Applications/Landline.app`, overwrite custom user rules, duplicate existing agents, or re-trigger OAuth for already-connected accounts.
2. **Never print or copy secrets.** Read the local admin bearer token from macOS Keychain into a shell variable only — never echo, log, or write it into chat or files:
   ```bash
   LL_TOKEN="$(security find-generic-password -s landline -a admin -w 2>/dev/null || true)"
   ```
3. **Use the local API or bundled CLI for structured settings.** Never edit `~/.landline/landline.db` directly. Edit only the plain-text Markdown rule files under `~/.landline/` directly on disk.
4. **Automate everything possible; pause cleanly only for OS/OAuth clicks.** Apple TCC permissions (Full Disk Access, Contacts, Automation), Google OAuth consent, WhatsApp QR scan, and macOS admin prompts require one human click. Open the exact pane/window, state the one click clearly, and poll until green.
5. **Respect privacy.** Do not read or paste private message bodies into chat unless the user explicitly asks.

---

## 1. Files and Paths on This Mac

| Path / Resource | Purpose | How to Modify |
|---|---|---|
| `/Applications/Landline.app` | Signed, notarized macOS app bundle | Install from latest GitHub Release `Landline.dmg` |
| `/Applications/Landline.app/Contents/MacOS/landline` | Bundled CLI binary | Run directly (for example `doctor`, `status`, `open`) |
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

Apply these defaults during fresh setup unless the user asks for something else:

| Setting | Recommended Default | API Endpoint |
|---|---|---|
| Start at login | `enabled: true` | `POST /v1/permissions/start-at-login` |
| Keep Mac awake | `enabled: true`, `min_battery_percent: 20`, `fallback_battery_minutes: 60` (`closed_lid: true` optional) | `POST /v1/power` |
| Agent autonomy Mode | `Notify only` (`mode: "none"`) for safe start, or user choice (`assist`, `act`) | `POST /v1/rules` |
| Noise filter | `enabled: true`, `daily_usd: 5`, Auto-archive **On** (`email-personal: true`, `email-work: true`) | `POST /v1/gate` |
| Cross-thread routing | `global_mcp: true` (adds Landline MCP to all Claude Code, Codex, and Antigravity threads) + Antigravity bridge on if installed | `POST /v1/threads/global-mcp`, `POST /v1/threads/agy-bridge` |
| Notifications | `macos: true` (optional `ntfy_url`) | `POST /v1/notify` |
| Local history retention | `90` days | `POST /v1/retention` |
| Public address (cloud agents / Gmail push) | `tailscale` (Tailscale Funnel) | `POST /v1/ingress` |

---

## 3. Probe Current State First (Idempotent Entry Point)

Run this read-only check first to decide whether this is a **fresh setup**, **partial resume**, or **customization**:

```bash
LL_BIN="/Applications/Landline.app/Contents/MacOS/landline"
echo "app_installed=$(test -d /Applications/Landline.app && echo yes || echo no)"
curl -fsS --max-time 3 http://127.0.0.1:47600/healthz 2>/dev/null || echo "daemon=stopped"

LL_TOKEN="$(security find-generic-password -s landline -a admin -w 2>/dev/null || true)"
if [ -n "$LL_TOKEN" ]; then
  for ep in /v1/status /v1/permissions /v1/rules /v1/gate /v1/power /v1/retention /v1/notify /v1/ingress /v1/threads/harnesses; do
    echo "=== $ep ==="
    curl -fsS --max-time 5 -H "Authorization: Bearer $LL_TOKEN" "http://127.0.0.1:47600$ep"
    echo ""
  done
fi
```

- If `/Applications/Landline.app` is missing or the daemon is stopped -> run **Section 4** (Install) and continue sequentially.
- If Landline is already installed and healthy, and the user asked to **customize** rules, filters, agents, or settings -> jump directly to **Section 5** (Customization & Direct API Reference).

---

## 4. Full Idempotent Onboarding Flow

### Step 1: Install and launch Landline (skip if `/Applications/Landline.app` is installed and `/healthz` returns `ok:true`)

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

if ! curl -fsS --max-time 3 http://127.0.0.1:47600/healthz >/dev/null 2>&1; then
  open -a /Applications/Landline.app
  for i in $(seq 1 20); do
    curl -fsS --max-time 2 http://127.0.0.1:47600/healthz && break
    sleep 1
  done
fi
```

Refresh `$LL_TOKEN` from macOS Keychain after launch (Landline generates it on first start).

### Step 2: macOS permissions and Start at login

1. Enable Start at login if not already enabled:
   ```bash
   curl -fsS --max-time 5 -X POST -H "Authorization: Bearer $LL_TOKEN" \
     -H "Content-Type: application/json" \
     -d '{"enabled":true}' http://127.0.0.1:47600/v1/permissions/start-at-login
   ```
2. Check `GET /v1/permissions`:
   - If `full_disk_access.granted` is `false`: call `POST /v1/permissions/open` with `{"pane":"full_disk_access"}` (and `POST /v1/permissions/reveal` to reveal `Landline.app` in Finder), tell the user to drag `Landline.app` into Full Disk Access and toggle it on, then poll `GET /v1/permissions` until `true`.
   - If `contacts.granted` is `false`: call `POST /v1/permissions/request` with `{"service":"contacts"}` (or open `{"pane":"contacts"}`), let the user click Allow, and poll until `true`.
   - Leave `automation` (Messages send) off until the user enables sending for an agent.
3. Verify Mac sources with live non-destructive read tests:
   ```bash
   for src in imessage calls contacts; do
     curl -fsS --max-time 15 -X POST -H "Authorization: Bearer $LL_TOKEN" \
       -H "Content-Type: application/json" \
       -d "{\"type\":\"$src\"}" http://127.0.0.1:47600/v1/sources/test
     echo ""
   done
   ```

### Step 3: Sources (Email and optional WhatsApp)

1. Check `/v1/status` and `/v1/gmail` for already-connected accounts. Do not duplicate existing mailboxes.
2. Ask the user which email accounts (and optionally WhatsApp) they want connected:
   - **Gmail API (recommended — enables Auto-archive & instant push):** Open Landline's dashboard (`"$LL_BIN" open`) to the **Sources** tab or run `"$LL_BIN" email gmail-setup` so the user completes Google sign-in once. Verify with `POST /v1/sources/test {"type":"gmail","account":"<email>"}`.
   - **IMAP (iCloud, Fastmail, app-password mail):** `POST /v1/setup/email {"email":"<addr>","password":"<app-password>"}`.
   - **WhatsApp (optional):** `POST /v1/whatsapp/link` (shows QR code in Landline dashboard for the user to scan).

### Step 4: Connect AI agents and verify live wakes

1. Check `GET /v1/setup/detect` and `GET /v1/status` to see installed vs already-connected agents.
2. **Local Mac agents (zero tunnel needed):** Ask which detected local agents to connect (`claude-code`, `codex`, `antigravity`, `claude-desktop`), skip already-connected IDs, and connect each via:
   ```bash
   curl -fsS --max-time 90 -X POST -H "Authorization: Bearer $LL_TOKEN" \
     -H "Content-Type: application/json" \
     -d '{"kind":"claude-code"}' http://127.0.0.1:47600/v1/agents
   ```
   (Repeat with `"codex"`, `"antigravity"`, or `"claude-desktop"` as requested.)
3. Enable cross-thread routing defaults:
   ```bash
   curl -fsS --max-time 15 -X POST -H "Authorization: Bearer $LL_TOKEN" \
     -H "Content-Type: application/json" \
     -d '{"enabled":true}' http://127.0.0.1:47600/v1/threads/global-mcp
   ```
   If Antigravity is installed (`agy_bridge.app_installed == true` in `/v1/threads/harnesses`), also enable the Antigravity bridge:
   ```bash
   curl -fsS --max-time 15 -X POST -H "Authorization: Bearer $LL_TOKEN" \
     -H "Content-Type: application/json" \
     -d '{"enabled":true}' http://127.0.0.1:47600/v1/threads/agy-bridge
   ```
4. **Cloud agents (optional — OpenAI Dots, Grok Bot, Muse, ChatGPT, Claude.ai, Gemini, Grok):**
   - Ensure public ingress is active (`GET /v1/ingress`); if `off`, recommend Tailscale Funnel (`POST /v1/ingress {"provider":"tailscale"}`) and test with `POST /v1/ingress/test`.
   - Fetch the agent's thin setup prompt (`GET /v1/dots-prompt`, `GET /v1/muse-prompt`, or `GET /v1/agents/prompt?kind=grokbot`) and give it to the user to paste once.
5. **Live wake self-test** for each connected wakeable agent:
   ```bash
   curl -fsS --max-time 20 -X POST -H "Authorization: Bearer $LL_TOKEN" \
     -H "Content-Type: application/json" \
     -d '{}' "http://127.0.0.1:47600/v1/agents/<agent-id>/test"
   ```
   Poll `GET /v1/status` until the returned `batch_id` reaches `acked`.

### Step 5: Recommended rules, Noise filter, and Auto-archive

1. **Autonomy Mode:** Check `GET /v1/rules`. If the user has not customized `INSTRUCTIONS.md`, confirm whether they want `Notify only` (`"none"`, safest default), `Assist` (`"assist"`), or `Act automatically` (`"act"`), then set:
   ```bash
   curl -fsS --max-time 5 -X POST -H "Authorization: Bearer $LL_TOKEN" \
     -H "Content-Type: application/json" \
     -d '{"mode":"none"}' http://127.0.0.1:47600/v1/rules
   ```
2. **Noise filter + Auto-archive (recommended):** Check `GET /v1/gate`. If not yet enabled, ask the user which decision-model provider they want (`jev`, `gemini`, `cloudflare`, `anthropic`, `openai`, or `command`) and obtain the API key (check `~/.env` first if present; never print the key). Enable with `daily_usd: 5` and Auto-archive **On** for both personal and work mail:
   ```bash
   curl -fsS --max-time 30 -X POST -H "Authorization: Bearer $LL_TOKEN" \
     -H "Content-Type: application/json" \
     -d '{"enabled":"true","provider":"jev","key":"<KEY>","daily_usd":"5","archive_personal":"true","archive_work":"true"}' \
     http://127.0.0.1:47600/v1/gate
   ```
   (Landline runs a live test call before saving; if the key is invalid, nothing changes.)
3. **Notifications, retention, and mark onboarding done:**
   ```bash
   curl -fsS --max-time 5 -X POST -H "Authorization: Bearer $LL_TOKEN" -H "Content-Type: application/json" -d '{"macos":"true"}' http://127.0.0.1:47600/v1/notify
   curl -fsS --max-time 5 -X POST -H "Authorization: Bearer $LL_TOKEN" -H "Content-Type: application/json" -d '{"days":90}' http://127.0.0.1:47600/v1/retention
   curl -fsS --max-time 5 -X POST -H "Authorization: Bearer $LL_TOKEN" -H "Content-Type: application/json" -d '{"done":"true"}' http://127.0.0.1:47600/v1/setup/done
   ```

### Step 6: Keep Mac awake & battery safety floor

1. Enable Keep Mac awake with the 20% battery safety floor and 60-minute fallback timer:
   ```bash
   curl -fsS --max-time 10 -X POST -H "Authorization: Bearer $LL_TOKEN" \
     -H "Content-Type: application/json" \
     -d '{"enabled":true,"closed_lid":false,"min_battery_percent":20,"fallback_battery_minutes":60}' \
     http://127.0.0.1:47600/v1/power
   ```
2. Ask if the user also wants Landline to stay awake when the laptop lid is closed (warn about heat inside a closed bag/sleeve). If yes:
   - Call `POST /v1/power/authorize-closed-lid` (user approves one macOS administrator prompt).
   - Call `POST /v1/power` with `"closed_lid":true`.

### Step 7: Final Verification Report

Run `"$LL_BIN" doctor` (and re-check `GET /v1/status`, `GET /v1/permissions`, `GET /v1/power`, `GET /v1/gate`). Summarize a short checklist:
- Daemon health & version
- Permissions (`Full Disk Access`, `Contacts`, `Start at login`)
- Connected sources & read test results
- Connected agents & self-test wake results
- Mode, Noise filter, Auto-archive, Keep Mac awake, Retention, Global MCP

---

## 5. Customizing & Tuning Landline Anytime (Direct Reference)

Use this section whenever the user wants to adjust rules, filters, permissions, group chats, or settings on an already-installed Mac.

### A. Customize Inbox Rules & Noise Filter (Interactive Loop)

1. **Inspect first:** Read existing files under `~/.landline/` (`INSTRUCTIONS.md`, `LEARNINGS.md`, `GATE-email-personal.md`, `GATE-email-work.md`, `GATE-messages.md`) and the last ~60 lines of `~/.landline/gate-audit.jsonl` to spot false positives (noise sent to agents) or false negatives (important items skipped).
2. **Short interview (1–2 questions at a time):**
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
   curl -fsS --max-time 10 -X POST -H "Authorization: Bearer $LL_TOKEN" \
     -H "Content-Type: application/json" -d '{"per_source":50}' \
     http://127.0.0.1:47600/v1/gate/simulate
   ```
   Poll `GET /v1/gate/simulate` until finished and report any unexpected `Send`, `Skip`, or `Archive` matches to the user.

### B. Direct Local API Cheat Sheet (`http://127.0.0.1:47600`, `Authorization: Bearer $LL_TOKEN`)

- **Change Mode:** `POST /v1/rules` with `{"mode":"none"|"assist"|"act"}`
- **Per-agent Read / Send permissions:**
  - Read current: `GET /v1/agents/<id>/permissions`
  - Update: `POST /v1/agents/<id>/permissions` with `{"sources":{"messages":{"read":true,"send":false},"whatsapp":{"read":true,"send":false},"email":{"notify":true,"read":true,"send":false},"contacts":{"read":true,"write":false},"calls":{"read":true}}}`
- **Toggle Auto-archive per mailbox:** `POST /v1/gate` with `{"caps_only":"true","archive_personal":"true"|"false","archive_work":"true"|"false"}`
- **Change Noise-filter spend cap or threshold:** `POST /v1/gate` with `{"caps_only":"true","daily_usd":"5","monthly_usd":"50","wake_at":"0.3"}`
- **Pause / resume Noise filter:** `POST /v1/gate` with `{"enabled":"false"}` (or re-enable via `POST /v1/gate`)
- **Mute or filter specific group chats:** `GET /v1/chats`, then `POST /v1/chats` with `{"id":"<chat-id>","mode":"all"|"mention_or_reply"|"off"}`
- **Adjust Keep Mac awake / battery floor:** `POST /v1/power` with `{"enabled":true,"closed_lid":false,"min_battery_percent":20,"fallback_battery_minutes":60}`
- **Adjust notifications (macOS / ntfy):** `POST /v1/notify` with `{"macos":"true","ntfy_url":"https://ntfy.sh/<topic>"}` (test with `POST /v1/notify/test`)
- **Adjust history retention:** `POST /v1/retention` with `{"days":90}` (`0` keeps forever)
- **Emergency Pause / Resume all wakes & sends:** `POST /v1/pause` with `{"paused":"true"|"false"}`
- **CLI shortcuts (`/Applications/Landline.app/Contents/MacOS/landline`):** `status`, `doctor`, `open`, `agents`, `logs`, `sends`, `pause`, `resume`
