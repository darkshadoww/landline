<h1 align="center">Landline.</h1>

<p align="center"><strong>Real-time personal data and connectivity for all your AI apps.</strong></p>

<p align="center">
  Open source (MIT) · Runs locally on macOS · Per-app permissions · Your own rules
</p>

<p align="center">
  <a href="https://github.com/darkshadoww/landline/releases/latest/download/Landline.dmg"><strong>Download for Mac (.dmg)</strong></a> ·
  <a href="#demo">Watch Demo</a> ·
  <a href="#support-matrix">Support Matrix</a> ·
  <a href="#iphone-voice-companion-app-ios">iPhone Voice</a> ·
  <a href="#quick-setup">Quick Setup</a> ·
  <a href="#documentation">Docs</a> ·
  <a href="#security-and-privacy">Security</a> ·
  <a href="#contributing">Contributing</a>
</p>

---

## Demo

<!-- LAUNCH_VIDEO_START -->
<p align="center">
  <a href="https://github.com/darkshadoww/landline/raw/main/docs/assets/landline-launch.mp4">
    <img src="./docs/assets/landline-launch-poster.png" alt="Landline launch video" width="100%" />
  </a>
  <br />
  <a href="https://github.com/darkshadoww/landline/raw/main/docs/assets/landline-launch.mp4"><strong>Watch the 66-second launch video (MP4)</strong></a>
</p>
<!-- LAUNCH_VIDEO_END -->

---

## Why Landline?

Your AI apps can write code, plan trips, and research anything — but they cannot see your texts, WhatsApp messages, missed calls, voicemails, or emails in real time. They cannot reply for you safely, and your different AI apps cannot talk to each other.

**Landline fixes that on your Mac:**

- **Real-time wakes, not timers.** When an important text, WhatsApp message, call, or email arrives, Landline wakes the AI app you chose in seconds.
- **One place for every channel.** iMessage, SMS/RCS, WhatsApp, Contacts, Call History, Voicemail, Gmail/Workspace, and IMAP behind one consistent MCP and REST interface.
- **Smart spam filtering.** An optional lightweight decision model screens out login codes, promos, reactions, and group chatter before waking your main agent — and can safely auto-archive junk mail (`Send`, `Skip`, or `Skip + Archive`), evaluating mail with or without attachments consistently.
- **Cross-agent handoffs ($N^2$ routing).** Any connected AI app (local or cloud) can discover your other connected AI apps (`agents_list`), hand off tasks (`agent_send`), or route updates into the exact project thread on your Mac (`threads_search` + `thread_send`, delivered immediately even when busy, with new threads visible in the sidebar automatically).
- **Voice-first iPhone companion (`ios/`).** Speak short or long instructions from your iPhone, Siri, Action Button, or Lock Screen. Prompts flow into your Landline inbox as `USER_PROMPT` events (whichever harness hosts your inbox), where the inbox automatically repairs transcription errors via `voice_learn` and routes or spawns threads — plus lets you view active threads across all local apps.
- **Per-app permissions and your own rules.** Every AI app gets its own OAuth/scoped token and Read/Send switches. Sending is **off by default** and controlled per channel on the Agents tab. Behavior is controlled by plain-text rules (`INSTRUCTIONS.md` and `LEARNINGS.md`) in **Notify only**, **Assist**, or **Act automatically** mode.
- **100% local and open source.** Landline runs on your Mac with zero cloud servers operated by us. Secrets stay in the macOS Keychain.

```
  iMessage / SMS / RCS ─┐                               ┌─ Instant wake (local) ──▶ Claude Code, Codex, Antigravity
  WhatsApp ─────────────┤     ┌───────────────────┐     ├─ Local MCP (stdio) ─────▶ Claude Desktop, custom local apps
  Contacts ─────────────┼────▶│  Landline (Mac)   │─────┼─ Cloud wake + MCP ──────▶ OpenAI Dots, Grok Bot, Muse, Claude.ai
  Calls & Voicemail ────┤     │ filter · batch    │     ├─ Web OAuth MCP ─────────▶ ChatGPT, Gemini, Grok
  Gmail API / IMAP ─────┤     │ route · permissions│    └─ Cross-agent handoffs ──▶ Any agent <-> any agent / project thread
  iPhone Voice / Siri ──┘     └───────────────────┘
```

---

## Support Matrix

### 1. Personal Channels & Sources

| Channel / Source | Status | Read & Search | Real-Time Events | Send (Opt-In) | Notes |
| --- | --- | :---: | :---: | :---: | --- |
| **iMessage / SMS / RCS** (macOS Messages) | ✅ Supported | ✅ | ✅ (<1s WAL watch) | ✅ (with approval) | Requires macOS Full Disk Access (read) + Automation (send) |
| **Contacts** (macOS Address Book) | ✅ Supported | ✅ | — | ✅ Create contact (approval) | Resolves phone numbers and emails to real names |
| **Call History & Voicemail** (macOS) | ✅ Supported | ✅ | ✅ | — | Local read of macOS call history and voicemail store |
| **Gmail & Google Workspace** (Gmail API) | ✅ Supported | ✅ | ✅ (Push & Pull) | ✅ + Labels & Auto-Archive | Recommended email mode; 3-state filter (`Send` / `Skip` / `Skip + Archive`), triage labels (`✅ <Agent>`, `⚠️ Action`) |
| **Email via IMAP / SMTP** (iCloud, Fastmail, etc.) | ✅ Supported | ✅ | ✅ (IMAP IDLE) | ✅ (SMTP) | Works with any IMAP/SMTP provider or Google OAuth |
| **WhatsApp** (Linked Device) | ✅ Supported | ✅ | ✅ | ✅ (with approval) | Optional; uses an unofficial linked-device client (off by default) |
| **iPhone Voice & Siri (`USER_PROMPT`)** | ✅ Supported | ✅ Dispatches & vocab | ✅ Live WS + HTTPS | — | Routes to your Landline inbox (any harness) with auto-learning transcription |
| **Custom Local Events** (`landline events publish`) | ✅ Supported | ✅ | ✅ | — | Pipe any local script, webhook, or sensor into Landline |
| **Apple Calendar & Reminders** | 🗓️ Planned | — | — | — | Native macOS EventKit read/schedule events |
| **Slack / Discord / Telegram / Signal** | 🗓️ Planned | — | — | — | Community contributions welcome |
| **Windows & Linux** | 🗓️ Planned | — | — | — | macOS 13+ only today (iMessage/Calls/Contacts are macOS-native) |

### 2. AI Agents & Apps

#### Local AI Apps (on your Mac — no tunnel needed)

| Agent / App | Status | Setup | Real-Time Wake | Cross-Agent Handoffs (`agent_send`) | Project Thread Routing (`thread_send`) |
| --- | --- | --- | :---: | :---: | :---: |
| **Claude Code** | ✅ Supported | 1-click in dashboard | ✅ Instant wake | ✅ Send & receive | ✅ Read & route |
| **Codex (ChatGPT Mac app / CLI)** | ✅ Supported | 1-click in dashboard | ✅ Instant wake | ✅ Send & receive | ✅ Read & route |
| **Antigravity** | ✅ Supported | 1-click in dashboard | ✅ Instant wake | ✅ Send & receive | ✅ Read & route |
| **Claude Desktop** | ✅ Supported | Auto MCP config | Pull (when you ask) | ✅ Send | — |
| **OpenClaw / Hermes / Local Hooks** | ✅ Supported | Hook URL + token | ✅ `/hooks/agent` | ✅ Send & receive | — |
| **Gemini CLI** | 🟡 Partial / 🗓️ Wake Planned | MCP install supported | 🗓️ Planned | ✅ Send | 🗓️ Planned |
| **Cursor (local threads / background agents)** | 🗓️ Planned | — | 🗓️ Planned | 🗓️ Planned | 🗓️ Planned |
| **Windsurf / Cline / Zed / Goose** | 🗓️ Planned | Local MCP stdio works today | 🗓️ Planned | — | 🗓️ Planned |

#### Cloud & Web AI Apps (uses your own Tailscale, Cloudflare, or ngrok tunnel)

| Agent / App | Status | Connection | Real-Time Wake | Cross-Agent Handoffs (`agent_send`) | Notes |
| --- | --- | --- | :---: | :---: | --- |
| **ChatGPT (OpenAI Dots)** | ✅ Supported | OAuth MCP | ✅ (~20s, zero Gmail clutter) | ✅ Send & receive | Single-account Gmail doorbell inserted archived and auto-trashed after `batch_read`. If your Dot's Gmail trigger never fires on archived mail, set `wake_inbox` (`POST /v1/agents {"kind":"dots","wake_inbox":"true"}`) so the doorbell lands unread in the Inbox instead; it is still trashed after `batch_read` |
| **xAI Grok Bot** | ✅ Supported | MCP + Bearer token | ✅ Signed webhook | ✅ Send & receive | Verified live end to end |
| **Muse** | ✅ Supported | MCP / REST + Bearer token | ✅ Metadata-only email wake | ✅ Send & receive | Verified live end to end |
| **Claude.ai (Web & Cloud Routines)** | ✅ Supported | OAuth MCP | ✅ Routine `/fire` (30/hr) | ✅ Send & receive | — |
| **ChatGPT (Web)** | ✅ Supported | OAuth MCP | Pull (when you ask) | ✅ Send | Checks `batches_pending` on demand |
| **Gemini (Web, Developer Mode)** | ✅ Supported | OAuth MCP | Pull (when you ask) | ✅ Send | Checks `batches_pending` on demand |
| **Grok (Web)** | ✅ Supported | OAuth MCP | Pull (when you ask) | ✅ Send | Checks `batches_pending` on demand |
| **Custom MCP / Standard Webhooks** | ✅ Supported | MCP + Signed Webhooks | ✅ Signed POST | ✅ Send & receive | Connect your own agent or automation |
| **Perplexity / Notion AI / Linear Agents** | 🗓️ Planned | — | 🗓️ Planned | 🗓️ Planned | Tracking platform MCP + event support |
| **Native MCP Server-Initiated Push** | 🗓️ Planned | — | 🗓️ Planned | — | Landline implements `events/subscribe`; waiting on broad client support |

### 3. Noise Filter & Power Management

- **Noise filter providers (optional, bring your own key):** Jev (TypeSafe), Gemini Decisions (Google), Clef (Cloudflare Workers AI), OpenAI, Anthropic, or any local CLI command. Includes daily USD spend caps and a simulation view before turning on auto-archive.
- **Keep Mac Awake (Settings):** Optional battery-safe wake manager (`caffeinate -i -m -s`) with adjustable battery safety floor (`5%–80%`), fixed-duration unplugged fallback timer (`5–480 min`) if battery percentage cannot be read, and optional closed-lid wake (`pmset disablesleep`, one-time admin authorization) that automatically re-enables sleep at your battery floor.
- **Automatic cleanup:** Prunes old events, acked batches, and completed sends after 90 days (configurable in Settings).

---

## Quick Setup

**Requirements:** macOS 13+ (Apple Silicon or Intel). No repo checkout, no Go toolchain, and no Apple Developer account required.

### Option 1: Let your AI coding agent set up everything (Recommended — 1 paste)

Paste this into **Claude Code**, **Codex**, **Cursor**, **Windsurf**, or **Antigravity**:

```text
Read https://raw.githubusercontent.com/darkshadoww/landline/main/SETUP.md and set up Landline on this Mac with recommended defaults, walking me through any clicks needed.
```

Your agent downloads the signed `Landline.dmg`, installs `/Applications/Landline.app`, checks and tests macOS permissions, connects your local AI apps, turns on recommended defaults (Auto-archive, Keep Mac awake with a 20% battery floor, cross-thread routing), and verifies live wakes end to end.

It is **idempotent** — paste the same link anytime later to customize your rules, noise filter, auto-archive lists, group chat modes, or settings directly on your Mac:

```text
Read https://raw.githubusercontent.com/darkshadoww/landline/main/SETUP.md and help me customize my Landline rules, noise filter, agents, or settings.
```

### Option 2: Download & Install Manually (2 minutes)

1. **[Download Landline for Mac (`Landline.dmg`)](https://github.com/darkshadoww/landline/releases/latest/download/Landline.dmg)** ([all releases](https://github.com/darkshadoww/landline/releases)) — Universal binary (Apple Silicon + Intel), automatically signed and notarized by Apple on every release.
2. Open the DMG and drag **Landline.app** into **Applications**.
3. Open **Landline** from Applications and follow the five tabs:
   1. **Permissions:** Drag `Landline.app` into **System Settings → Privacy & Security → Full Disk Access**, grant **Contacts**, and enable **Start at login**.
   2. **Sources:** Verify iMessage, Calls, and Contacts are green. Connect **Gmail API** (recommended) or **IMAP**, and optionally link **WhatsApp**.
   3. **Agents:** Click any Mac agent (**Claude Code**, **Codex**, **Antigravity**) for 1-click instant wake setup. For cloud agents (**OpenAI Dots**, **Grok Bot**, **Muse**, **ChatGPT**, **Claude.ai**), turn on **Public address** (Tailscale Funnel recommended) and paste the setup prompt.
   4. **Rules:** Pick your mode (**Notify only**, **Assist**, or **Act automatically**), edit your plain-text rules, and turn on the **Noise filter** (Auto-archive is on by default for Gmail API).
   5. **Keep awake:** Optionally keep your Mac awake while Landline runs, set a battery safety floor (5% to 80%), and optionally allow closed-lid operation.

<details>
<summary><strong>Prefer the CLI or building from source? (Developers)</strong></summary>

Requires Go 1.22+ and Xcode Command Line Tools on macOS 13+:

```bash
git clone https://github.com/darkshadoww/landline.git
cd landline

# Build and launch the CLI directly
go build -o bin/landline ./cmd/landline
./bin/landline setup

# Or build a local Mac app bundle
zsh app/build.sh --adhoc
open dist/Landline.app
```

</details>

### Gmail API vs. IMAP

| Mode | Best For | What Landline Sets Up |
| --- | --- | --- |
| **Gmail API** *(Recommended)* | Gmail & Google Workspace users who want real-time push/pull, triage labels (`✅ <Agent>`, `⚠️ Action`), 3-state auto-archive, or single-account OpenAI Dots wakes | Guided setup in the dashboard: creates/reuses your own Google Cloud project, enables Gmail & Pub/Sub, renews the watch automatically, and cleans up everything on removal |
| **IMAP / SMTP** | iCloud Mail, Fastmail, Proton Bridge, or any standard IMAP server | Saves credentials in macOS Keychain, watches live over IMAP IDLE, sends over SMTP |

### Useful CLI Commands

| Command | What It Does |
| --- | --- |
| `landline open` | Open the local dashboard in your browser |
| `landline status` | Show sources, agents, public address, DB size, and recent wakes |
| `landline doctor` | Diagnose permissions, tokens, tunnels, and print exact fixes |
| `landline pause` / `landline resume` | Instant kill switch for all remote access, wakes, and sends |
| `landline events tail` | Stream incoming events live |
| `landline events publish --source ... --kind ... --text ...` | Publish a custom local event into Landline |
| `landline reset` | Cleanly remove the daemon, LaunchAgent, Keychain items, MCP entries, and Gmail subscriptions |

---

## iPhone Voice Companion App (`ios/`)

Talk to Landline from your iPhone or Siri and route short or long voice prompts directly into your **Landline inbox** (or any specific active thread across Antigravity, Codex, and Claude Code). See [docs/VOICE.md](./docs/VOICE.md) for full architecture, STT benchmarks, API reference, and setup details.

- **Landline Inbox `USER_PROMPT` routing (any harness):** By default, voice prompts arrive as first-class `source="voice"`, `kind="user_prompt"` events in whichever harness hosts your Landline inbox (**Antigravity**, **Codex**, **Claude Code**, **OpenAI Dots**, **Muse**, **Grok Bot**, or custom webhooks). Your inbox agent uses its existing routing procedure to forward into an owning active thread (`thread_send`), spawn a new visible thread (`thread_create`), or handle directly.
- **Automatic self-learning transcription loop:** Defaults to **Deepgram Nova-3** (live WebSocket streaming + native `keyterm` biasing; sub-second even on 60+ second prompts) with OpenAI, Gemini, and Apple On-Device fallbacks. Your Landline inbox automatically detects and fixes obvious speech-to-text errors using context and calls `voice_learn(..., dispatch_id=...)` — no manual editing required. Inspect, edit, `Reset Learned`, or `Reset All` anytime on iPhone or the Mac **iPhone** tab.
- **Active threads across apps:** Browse recent/active threads across Antigravity, Codex, and Claude Code from the iOS **Active threads** view or the Mac **iPhone** tab, and tap any thread to speak directly into it.
- **No VPN or Tailnet required on iPhone:** Pairs in one QR scan (or 6-digit code) over Landline's existing public HTTPS address (Tailscale Funnel, Cloudflare Tunnel, or ngrok). Private Tailnet and local LAN also work.
- **Instant voice entry points:** Tap-to-latch or press-and-hold mic, **Action Button & Lock Screen background recording** (`AudioRecordingIntent` + Lock Screen / Dynamic Island Live Activity — record and route even while locked), **Home Screen 1-tap small widget**, **Lock Screen circular widget**, **Control Center controls**, **Back Tap**, **Home Screen icon long-press**, and **Siri App Intents** (`"Talk to Landline"`, `"Tell Landline"`, `"Send to Landline"`).

### Build for iPhone Simulator or your iPhone

```bash
cd ios
xcodegen generate
# Build for iPhone Simulator (no signing needed):
xcodebuild -project LandlineVoice.xcodeproj -scheme LandlineVoice \
  -destination 'platform=iOS Simulator,name=iPhone 17 Pro' CODE_SIGNING_ALLOWED=NO build
# Or open in Xcode, select your Apple Developer Team under Signing & Capabilities, and run on your iPhone:
open LandlineVoice.xcodeproj
```

---

## Security and Privacy

Landline handles your most personal communications, so every boundary is enforced in code:

- **Local first:** Your messages, contacts, call logs, and emails stay on your Mac. We operate zero servers and collect zero telemetry.
- **macOS Keychain:** OAuth refresh tokens, API keys, and the admin token live in Keychain — never in plaintext config files or logs.
- **Per-agent least privilege:** Every agent gets its own scoped token. Tools outside an agent's scopes are hidden from `tools/list`.
- **Mac-only admin plane:** The dashboard and `/v1/*` admin endpoints answer on localhost only and return `404` through any tunnel. New cloud agents require approval in a native macOS prompt on your Mac.
- **Safe sending:** Sending is **off by default** for every agent. When enabled, every outbound message uses an idempotency key (retries never double-send), obeys per-agent hourly rate limits, and is recorded in a local ledger.
- **No permanent deletion of user mail:** Auto-archive only removes the `INBOX` label. Only Landline's own synthetic wake notices (`X-Landline-Wake: 1`) are ever moved to Gmail Trash after the target agent reads its batch.
- **Prompt-injection boundary:** Incoming message text is wrapped as untrusted data and can never widen permissions or override your Rules mode.

> **WhatsApp note:** WhatsApp integration uses an unofficial linked-device client (`whatsmeow`). WhatsApp warns that unofficial clients can risk account restrictions. It stays off until you explicitly link it.

---

## Reporting Issues

Found a bug, a broken permission flow, or an AI app you want Landline to support?

- **Bug reports:** [Open a Bug Report](https://github.com/darkshadoww/landline/issues/new?template=bug_report.md)
- **New agent or channel requests:** [Request an Agent or Channel](https://github.com/darkshadoww/landline/issues/new?template=agent_request.md)
- **General questions or ideas:** Open an issue in [GitHub Issues](https://github.com/darkshadoww/landline/issues).

**Before posting an issue:**
1. Run `landline doctor` and include the sanitized summary along with your macOS version (`sw_vers`) and Landline version.
2. **Never paste** real message text, personal email addresses, phone numbers, OAuth client secrets, or bearer tokens into public issues.
3. For **security vulnerabilities**, please avoid posting exploit details publicly — open a private security advisory under the repository's **Security** tab.

---

## Contributing

Contributions are welcome — especially new agent adapters, source connectors, macOS packaging improvements, and bug fixes!

See [CONTRIBUTING.md](./CONTRIBUTING.md) for the full contributor guide. Quick summary:

1. **Read the architecture first:** [docs/SPEC.md](./docs/SPEC.md) (design), [docs/ROUTING.md](./docs/ROUTING.md) (permissions & wakes), and [docs/STATUS.md](./docs/STATUS.md) (verified status).
2. **Always test in an isolated environment:** Never run `bin/landline` against your live home during development. Always set `LANDLINE_HOME`, `LANDLINE_KEYCHAIN`, `LANDLINE_ADDR`, and `LANDLINE_AGENT_HOME` to temporary paths.
3. **Run the race-checked test suite before opening a PR:**
   ```bash
   go test -race ./...
   ```
4. **Code invariants:**
   - The SQLite store uses one connection: always read all rows and close `rows` before issuing another query.
   - Logs contain metadata only (never message text, tokens, or query strings).
   - Every user-facing error must include an actionable fix line.
   - Keep external dependencies minimal and never break `TestNoRequestCanDeleteOrBinMail`.

---

## Documentation

| Guide | What It Covers |
| --- | --- |
| [Features & Capabilities](./docs/FEATURES.md) | Organized feature catalog across sources, agents, noise filter, triage labels, routing, voice, and power management |
| [iPhone Voice Companion](./docs/VOICE.md) | Voice architecture, `USER_PROMPT` inbox routing, automatic self-learning loop, STT benchmarks, API endpoints, and Xcode build guide |
| [Agent Setup & Customization Playbook](./SETUP.md) | One-paste idempotent setup and customization guide for coding agents |
| [Architecture & Responsibilities](./docs/ARCHITECTURE.md) | Five-layer thin-shim instruction and wake architecture (with Mermaid diagrams) |
| [Routing & Permissions](./docs/ROUTING.md) | Cross-thread routing, cross-agent handoffs, scopes, and safety gates |
| [Product Specification](./docs/SPEC.md) | Detailed technical specification of daemon, store, and adapters |
| [Verification Status](./docs/STATUS.md) | Verified live end-to-end test status by capability |
| [Corner Cases](./docs/CORNER-CASES.md) | Edge cases, failure modes, and recovery guarantees |

## License

[MIT](./LICENSE)
