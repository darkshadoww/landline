# Landline Agent Setup & Customization Playbook

This file is the single, idempotent playbook for any AI coding agent (Claude Code, Codex, Cursor, Windsurf, Antigravity) to **install, configure, verify, or customize** Landline directly on a user's Mac — with **no repo checkout required**.

---

## 0. Execution Model: 3-Wave Async DAG (Minimal Back-and-Forth)

Run setup like a **DAG**, never as a slow serial Q&A:

1. **Wave 1 — Run EVERYTHING automated first without blocking or asking:**
   - Probe current state.
   - Install `/Applications/Landline.app`, start the daemon, symlink the CLI into `~/.local/bin/landline` (if `~/.local/bin` is on `PATH` or creatable), and install any missing helper tools (`tailscale`, `gcloud` only if needed for cloud agents / Gmail API).
   - Apply all non-blocking recommended defaults immediately (Start at login, Keep Mac awake at 20% battery floor, 90-day retention, macOS notifications, `Act automatically` Rules mode, Global MCP, Antigravity bridge, all installed & signed-in local Mac agents with **one Primary Inbox** in preferred order Antigravity → Claude Code → Codex, and Decision-model routing + Email auto-archive if a supported key already exists in `~/.env`).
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
- **Never edit SQLite directly:** Use `http://127.0.0.1:47600/v1/*` or `/Applications/Landline.app/Contents/MacOS/landline` for all structured settings. Edit only `~/Library/Application Support/Landline/*.md` directly on disk.
- **Keep private content out of chat:** Do not read or paste private message bodies unless the user explicitly asks.
- **Debug deeply, submit PRs, & report issues (in order of preference):** If you hit setup failures, bugs, or recurring friction while installing or using Landline, debug deeply to root cause instead of silently working around it. Keep everything sanitized with zero personal data or secrets, and follow up in this order:
  1. **Submit a Pull Request** to `https://github.com/darkshadoww/landline` for any general infrastructure fix: read `README.md`, `CONTRIBUTING.md`, `AGENTS.md`, and relevant `docs/`, test in an isolated temp environment, verify with `go test -race ./...` and `./scripts/check-no-personal-data.sh --all`, and open a clean PR (`gh pr create` or fork PR).
  2. **Notify in the Landline Discord** (`https://discord.gg/ax6b7yfGnR`) — including via browser use if available — to share a PR link or flag recurring issues/improvements.
  3. **File a GitHub Issue** at `https://github.com/darkshadoww/landline/issues` if you cannot submit a PR or post in Discord.

---

## 1. Files and Paths on This Mac

| Path / Resource | Purpose | How to Modify |
|---|---|---|
| `/Applications/Landline.app` | Signed, notarized macOS app bundle | Install from latest GitHub Release `Landline.dmg` |
| `/Applications/Landline.app/Contents/MacOS/landline` | Bundled CLI binary (`status`, `doctor`, `open`, `agents`, `logs`, `sends`) | Run directly or symlink to `~/.local/bin/landline` |
| `~/Library/LaunchAgents/com.landline.serve.plist` | Background daemon (`http://127.0.0.1:47600`) | Managed by `POST /v1/permissions/start-at-login` |
| `~/Library/Application Support/Landline/INSTRUCTIONS.md` | Agent autonomy Mode (`Notify only`, `Assist`, `Act automatically`) + `## Exceptions` | Edit directly or `POST /v1/rules` |
| `~/Library/Application Support/Landline/LEARNINGS.md` | Durable factual notes agents read every wake (16 KB cap) | Edit directly or `POST /v1/rules` |
| `~/Library/Application Support/Landline/GATE-EMAIL-PERSONAL.md` | Personal mail noise-filter & auto-archive rules (`## Send`, `## Skip`, `## Archive`, `## How to judge`) | Edit directly or `POST /v1/gate/prompt` |
| `~/Library/Application Support/Landline/GATE-EMAIL-WORK.md` | Work mail noise-filter & auto-archive rules | Edit directly or `POST /v1/gate/prompt` |
| `~/Library/Application Support/Landline/GATE-MESSAGES.md` | iMessage, WhatsApp, and Calls noise-filter rules (`## Send`, `## Skip`, `## How to judge`) | Edit directly or `POST /v1/gate/prompt` |
| `~/Library/Application Support/Landline/gate-audit.jsonl` | Recent noise-filter decisions (metadata + scores only) | Read-only audit log |
| `~/Library/Application Support/Landline/landline.db` | Local SQLite store (events, agents, batches, config) | Managed via `http://127.0.0.1:47600/v1/*` only |
| macOS Keychain (`service="landline"`, `account="admin"`) | Local admin API bearer token (localhost only) | Read into `$LL_TOKEN` in shell memory |
| `~/.agents/skills/landline-inbox/SKILL.md`, `~/.claude/skills/landline-inbox/SKILL.md`, `~/.gemini/config/skills/landline-inbox/SKILL.md` | Auto-managed thin skill files for local agents | Managed by Landline (do not duplicate user rules here) |
| `skills/thread-watcher/SKILL.md` (in this repo) | Optional browser-tab watcher for live web chats without a native connector (Discord, Teams, Slack, Instagram, Messenger) | Install into `~/.agents/skills/thread-watcher/` if watching web chats |

---

## 2. Recommended Defaults

Apply all of these automatically in Wave 1 unless the user already customized them or asks otherwise:

| Setting | Recommended Default | API Endpoint |
|---|---|---|
| Start at login | `enabled: true` | `POST /v1/permissions/start-at-login` |
| Automatic updates | `auto_update: true` + live check verified (checks every 3 hours, on Mac wake, and on heartbeat release signal) | `POST /v1/update/config`, `POST /v1/update/check` |
| Keep Mac awake | `enabled: true`, `min_battery_percent: 20`, `fallback_battery_minutes: 60` (`closed_lid: true` optional) | `POST /v1/power` |
| Primary Inbox | Connect all installed agents freely; pick **one Primary Inbox** (recommended order: **Antigravity → Claude Code → Codex**) to receive automatic incoming wakes while other connected agents stay on-demand + handoff-capable | `POST /v1/agents`, `POST /v1/inbox` |
| Agent autonomy Mode | **`Act automatically`** (`mode: "act"`) by default (alternatives: `assist`, `none`) | `POST /v1/rules` |
| Decision-model routing & email archiving | `enabled: true`, decision model preferred (`jev` / `gemini` / `cloudflare`), `daily_usd: 5`, **Email auto-archive On** (`archive_personal: true`, `archive_work: true`) | `POST /v1/gate` |
| Cross-thread routing | `global_mcp: true` (makes all Antigravity, Claude Code, and Codex threads reachable by your main inbox agent) + Antigravity bridge on if installed | `POST /v1/threads/global-mcp`, `POST /v1/threads/agy-bridge` |
| iPhone Voice companion | **Recommended** — install iOS app (TestFlight with **Automatic Updates** on, or Xcode) and pair via QR on the **iPhone** tab; configure **Deepgram Nova-3 (Recommended)** API key in Mac Keychain (or OpenAI/Gemini/free Apple On-Device) | `POST /v1/voice/pair/start`, `PUT /v1/voice/config` |
| Anonymous usage stats | Optional minimal counts only (no PII, no IP, iOS sends nothing); opt out anytime | `POST /v1/telemetry/config` (`landline telemetry off`) |
| Notifications | `macos: true` (optional `ntfy_url`) | `POST /v1/notify` |
| Local history retention | `90` days | `POST /v1/retention` |
| Public address (for iPhone / cloud agents / Gmail push) | `tailscale` (Tailscale Funnel) | `POST /v1/ingress` |

---

## 3. Dependency Graph (DAG)

```text
[W1-A] Install Landline.app + start daemon + symlink CLI
   │
   ├──▶ [W1-B] Non-blocking defaults (start-at-login, keep-awake 20%, mode=act, retention 90d, macOS notify, global MCP, agy bridge)
   ├──▶ [W1-C] Connect installed local Mac agents + set ONE Primary Inbox (recommended: antigravity → claude-code → codex)
   ├──▶ [W1-D] Auto-enable Decision-model routing + Email auto-archive if API key already present in ~/.env (never print key)
   ├──▶ [W1-E] Install optional CLI prereqs if missing (brew install tailscale / google-cloud-sdk only if needed)
   │
   ▼  (Collect ONLY what is still red/unconfigured into ONE user checklist)
[W2] Single async user batch (user completes in any order):
   ├── Full Disk Access (drag Landline.app + toggle on)
   ├── Contacts (click Allow)
   ├── Gmail API OAuth sign-in (or IMAP app password)
   ├── Recommended: Decision-model API key (Jev / Gemini Decisions) if W1-D found none (enables smart routing + email auto-archive)
   ├── Recommended: Install & pair iPhone Voice app (QR code in iPhone tab — locked-screen Quick Record + routing to all agents) + paste **Deepgram Nova-3 (Recommended)** API key (stored in macOS Keychain; free Apple On-Device also works)
   ├── Optional: WhatsApp QR scan
   ├── Optional: Closed-lid wake admin prompt (only if user wants lid-closed wake)
   └── Optional: Cloud agent paste (Dots / Grok Bot / Muse — stays on-demand & handoff-capable without duplicating Primary Inbox wakes)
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

# 5. Automatic updates (required onboarding check: enable + verify live GitHub release check)
api_post /v1/update/config '{"auto_update":true}'
api_post /v1/update/check '{}'
```

Also check `/v1/threads/harnesses` and `/v1/rules`:
- If `agy_bridge.app_installed == true` and `agy_bridge.registered == false`: call `api_post /v1/threads/agy-bridge '{"enabled":true}'`.
- If `INSTRUCTIONS.md` has not been customized yet, ensure the default Mode is **`Act automatically`** (`api_post /v1/rules '{"mode":"act"}'`) unless the user explicitly requested `assist` or `none`.

### 4.4 Connect Detected Local Mac Agents & Set One Primary Inbox

Inspect `GET /v1/setup/detect` (`coding_agents` + `codex_signed_in`) and `GET /v1/status` (`agents`, `inbox_agent`):
- **Connect all installed & signed-in local agents** (`antigravity`, `claude-code`, `codex`, `claude-desktop`) so every AI app you use has on-demand Landline MCP access and cross-agent handoffs (`agent_send`).
- **Only ONE Primary Inbox receives automatic incoming wakes:** Landline routes automatic event wakes (texts, WhatsApp, calls/voicemails, emails, and iPhone Voice prompts) **strictly to your single Primary Inbox** — connecting multiple agents will **never** cause duplicate replies or actions.
- **Recommended Primary Inbox order:**
  1. **Antigravity** (`antigravity`)
  2. **Claude Code** (`claude-code`)
  3. **Codex** (`codex`)
- Connect installed local agents and pin the recommended Primary Inbox (unless the user already chose one):
  ```bash
  # Connect each installed & signed-in local agent:
  api_post /v1/agents '{"kind":"antigravity"}'
  api_post /v1/agents '{"kind":"claude-code"}'
  api_post /v1/agents '{"kind":"codex"}'
  api_post /v1/agents '{"kind":"claude-desktop"}'

  # Set the single Primary Inbox (automatic incoming wakes & routing owner):
  api_post /v1/inbox '{"agent_id":"antigravity"}'
  ```
- If an installed CLI is not signed in yet, do **not** block — flag `agy` / `claude login` / `codex login` in the Wave 2 checklist.

### 4.5 Auto-Enable Decision-Model Routing & Email Auto-Archive (Default On)

Check `GET /v1/gate`. Email auto-archive (`archive_personal`, `archive_work`) and decision-model routing should be **enabled by default** whenever a provider key is available:
- If `enabled` is already `true`, ensure email archiving is on (`archive_personal: "true"`, `archive_work: "true"`) unless the user explicitly disabled it.
- Otherwise, inspect **key names only** in `~/.env` (never print secret values!) and prefer dedicated **decision models** first (fast, pennies/day, native 3-state `SEND / SKIP / ARCHIVE` scoring):
  1. `JEV_API_KEY` -> `provider:"jev"`
  2. `GEMINI_API_KEY` -> `provider:"gemini"` (Gemini Decisions)
  3. `CLOUDFLARE_API_TOKEN` (+ account ID) -> `provider:"cloudflare"` (Clef)
  4. Fallback LLMs: `ANTHROPIC_API_KEY` -> `provider:"anthropic"`, `OPENAI_API_KEY` -> `provider:"openai"`
- Load the key into a shell variable (never print it) and call `POST /v1/gate` with `enabled:"true"`, `daily_usd:"5"`, `archive_personal:"true"`, `archive_work:"true"`.
- If no key exists yet, do **not** block — prominently include it under **Recommended** in the Wave 2 checklist so decision-model routing and email auto-archive are turned on right away.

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
   api_post /v1/permissions/request '{"permission":"contacts"}'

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
       - **Publish the OAuth app, or the sign-in dies in 7 days.** A Gmail API sign-in through an **External** OAuth app that is still in **Testing** is revoked by Google after 7 days (the Email card then shows `Token has been expired or revoked`). Do the steps in [Gmail API: make the sign-in last](#gmail-api-make-the-sign-in-last) during setup, not after it breaks. A Workspace mailbox in a project inside its own organization can use **Internal** instead and skips this.
       - **One project and client can serve several mailboxes**, including a Workspace mailbox whose organization blocks the Pub/Sub grant (`iam.allowedPolicyMemberDomains`): make the project with the personal Google account and add the other mailbox under **Audience -> Test users** while the app is still in Testing (otherwise Google answers `Error 403: access_denied`).
       - Open the sign-in link exactly as `GET /v1/gmail/setup?job_id=...` returns it in `authorize_url`. It already carries `login_hint`; adding a second one makes Google answer `Error 400: invalid_request`. To open it in a particular Chrome profile: `open -na "Google Chrome" --args --profile-directory="<Default|Profile N>" "<authorize_url>"` (the profile for an address is in `~/Library/Application Support/Google/Chrome/Local State` -> `profile.info_cache`).
   - **Recommended (for the full Landline experience):**
     - `Decision-model routing & email auto-archive`: Paste or point to a **Jev** or **Gemini Decisions** API key (if not already auto-enabled from `~/.env`) so Landline screens noise before waking your main agent and auto-archives junk mail without deleting anything.
     - `iPhone Voice companion app`: Install the Landline iPhone app via [TestFlight](https://testflight.apple.com/join/DXfap1Ku) (or Xcode from the **iPhone** tab) and scan the QR code — lets you speak, type, or share photos/links/files from anywhere even while locked (Action Button / Lock Screen Quick Record & Quick Type / Siri / Share Sheet) and auto-routes them into your main inbox agent or active project threads with self-learning transcription.
   - **Optional (answer in the same reply if wanted):**
     - `WhatsApp`: Click **Link WhatsApp** in Sources and scan the QR code.
     - `Closed-lid wake`: Say yes if you want Landline awake with the lid closed (triggers one macOS admin prompt via `POST /v1/power/authorize-closed-lid`).
     - `Additional / cloud agents (Dots / Grok Bot / Muse)`: Connect as many as you want — only your single Primary Inbox receives automatic incoming wakes, while other connected agents stay on-demand and handoff-capable (`agent_send`).
     - `Web chats without a native connector (Discord / Teams / Slack / Messenger)`: Install the bundled `thread-watcher` skill (no repo clone needed: `mkdir -p ~/.agents/skills/thread-watcher/scripts && curl -fsSL https://raw.githubusercontent.com/darkshadoww/landline/main/skills/thread-watcher/SKILL.md -o ~/.agents/skills/thread-watcher/SKILL.md && curl -fsSL https://raw.githubusercontent.com/darkshadoww/landline/main/skills/thread-watcher/scripts/watch_webpage_chat.py -o ~/.agents/skills/thread-watcher/scripts/watch_webpage_chat.py`) so agents can watch active browser tabs with judgment and publish new replies into Landline (`landline events publish`).
     - `Autonomy Mode`: Defaults to **`Act automatically`** (`act`); say if you prefer `Assist` or `Notify only`.

Tell the user: **"Do whichever items you want in any order, then reply `done` (plus any optional preferences)."**

### Gmail API: make the sign-in last

**Publish app** on the Audience page stays greyed out until the **Branding** page has an application home page URL, a privacy policy URL, and an **authorized domain that the project owner has verified**. A personal install has none of these, so make them:

1. **Two static pages on a domain the user owns.** A GitHub Pages user site works: a public repo `<github-user>/<github-user>.github.io` with an `index.html` (what the app is, used only by its owner) and a `privacy.html` (data stays on the owner's Mac, is not shared or sold, and follows the [Google API Services User Data Policy](https://developers.google.com/terms/api-services-user-data-policy) including Limited Use). `github.io` is a public suffix, so `<github-user>.github.io` is its own domain. Ask before creating a public repo.
2. **Verify the domain as the Google account that owns the project** (not another signed-in account: check with `curl "https://oauth2.googleapis.com/tokeninfo?access_token=$(gcloud auth application-default print-access-token)"`):
   ```bash
   gcloud services enable siteverification.googleapis.com --project <project>
   gcloud auth application-default login --scopes=https://www.googleapis.com/auth/siteverification,https://www.googleapis.com/auth/cloud-platform,openid,https://www.googleapis.com/auth/userinfo.email
   T=$(gcloud auth application-default print-access-token)
   # 1. get the file name, 2. publish it at the site root containing "google-site-verification: <file>", 3. verify
   curl -sS -X POST -H "Authorization: Bearer $T" -H "x-goog-user-project: <project>" -H 'Content-Type: application/json' \
     -d '{"site":{"type":"SITE","identifier":"https://<github-user>.github.io/"},"verificationMethod":"FILE"}' \
     https://www.googleapis.com/siteVerification/v1/token
   curl -sS -X POST -H "Authorization: Bearer $T" -H "x-goog-user-project: <project>" -H 'Content-Type: application/json' \
     -d '{"site":{"type":"SITE","identifier":"https://<github-user>.github.io/"}}' \
     "https://www.googleapis.com/siteVerification/v1/webResource?verificationMethod=FILE"
   gcloud auth application-default revoke --quiet   # not needed after this
   ```
   (Or verify it by hand in [Search Console](https://search.google.com/search-console) as a URL-prefix property.)
3. **The user clicks** (no API exists for these): on `https://console.cloud.google.com/auth/branding?project=<project>` fill **Application home page** `https://<github-user>.github.io/`, **Privacy policy** `https://<github-user>.github.io/privacy.html`, **Authorized domains** `<github-user>.github.io`, then **Save**. On `https://console.cloud.google.com/auth/audience?project=<project>` click **Publish app -> Confirm**. "Needs verification" can be ignored for a personal app; sign-ins show the unverified-app warning (**Advanced -> Go to Landline**) but no longer expire.
4. **Sign every mailbox in again** (sign-ins made while in Testing still expire): `POST /v1/gmail/setup` with `{"email":"<email>","project":"<project>","client_json":"<file contents>"}` (add `"push":true` for push mode), open its `authorize_url`, and wait for the job to reach `done`. The step `OAuth app: published: Google set no end for this sign-in` confirms it; `GET /v1/gmail` then shows no Testing warning.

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

1. **Inspect first:** Read existing files under `~/Library/Application Support/Landline/` (`INSTRUCTIONS.md`, `LEARNINGS.md`, `GATE-EMAIL-PERSONAL.md`, `GATE-EMAIL-WORK.md`, `GATE-MESSAGES.md`) and the last ~60 lines of `~/Library/Application Support/Landline/gate-audit.jsonl` to spot false positives (noise sent to agents) or false negatives (important items skipped).
2. **Batch targeted questions into one short message:**
   - VIP people, domains, companies, or active topics that must always wake (`## Send`).
   - Routine categories to keep quiet vs auto-archive (`## Skip` vs `## Archive`: receipts, statements, shipping, calendar reminders, CI alerts, newsletters, cold pitches).
   - Autonomy Mode (`Notify only`, `Assist`, or `Act automatically`) and hard boundaries for `INSTRUCTIONS.md`.
3. **Edit directly & preserve required headings:**
   - `INSTRUCTIONS.md`: `## Mode: Act automatically` (default; or `Assist` / `Notify only`) and `## Exceptions`.
   - `GATE-EMAIL-PERSONAL.md` / `GATE-EMAIL-WORK.md`: exact headings `## Send`, `## Skip`, `## Archive`, `## How to judge` with `- ` bullets.
   - `GATE-MESSAGES.md`: exact headings `## Send`, `## Skip`, `## How to judge` with `- ` bullets.
   - Remember: when Auto-archive is Off for a mailbox, Landline folds `## Archive` into `## Skip`. Auto-archive removes only the `INBOX` label (never deletes). Mail with attachments is evaluated normally by the gate rules.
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
- **Let an agent send (two switches):** the per-source `send` permissions above **and** the agent's own send policy, `landline agents send <id> allow` (`POST /v1/agents/<id>` with `{"send":"allow"}`). With only the first, sends still fail with "sending is off for this agent".
- **Toggle Auto-archive per mailbox:** `POST /v1/gate` with `{"caps_only":"true","archive_personal":"true"|"false","archive_work":"true"|"false"}`
- **Change Noise-filter spend cap or threshold:** `POST /v1/gate` with `{"caps_only":"true","daily_usd":"5","monthly_usd":"50","wake_at":"0.3"}`
- **Pause / resume Noise filter:** `POST /v1/gate` with `{"enabled":"false"}`
- **Mute or filter specific group chats:** `GET /v1/chats`, then `POST /v1/chats` with `{"id":"<chat-id>","mode":"all"|"mention_or_reply"|"muted"}`
- **Adjust Keep Mac awake / battery floor:** `POST /v1/power` with `{"enabled":true,"closed_lid":false,"min_battery_percent":20,"fallback_battery_minutes":60}`
- **Authorize closed-lid wake:** `POST /v1/power/authorize-closed-lid` with `{}`
- **Adjust notifications (macOS / ntfy):** `POST /v1/notify` with `{"macos":"true","ntfy_url":"https://ntfy.sh/<topic>"}` (test: `POST /v1/notify/test`)
- **Adjust history retention:** `POST /v1/retention` with `{"days":90}` (`0` keeps forever)
- **Emergency Pause / Resume all wakes & sends:** `POST /v1/pause` with `{"paused":"true"|"false"}`
- **CLI shortcuts (`landline` or `/Applications/Landline.app/Contents/MacOS/landline`):** `status`, `doctor`, `open`, `agents`, `inbox`, `update`, `telemetry`, `version`, `logs`, `sends`, `pause`, `resume`
