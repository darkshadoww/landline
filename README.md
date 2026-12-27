<h1 align="center">Landline.</h1>

<p align="center"><strong>Real-time personal data and connectivity for all your AI apps.</strong></p>

<p align="center">
  Open source (MIT) · Runs locally on macOS · Companion iPhone app on TestFlight · Per-app permissions · Your own rules
</p>

<p align="center">
  <a href="https://github.com/darkshadoww/landline/releases/latest/download/Landline.dmg"><strong>Download for Mac (.dmg)</strong></a> ·
  <a href="https://testflight.apple.com/join/DXfap1Ku"><strong>Install iPhone App (TestFlight)</strong></a> ·
  <a href="https://discord.gg/ax6b7yfGnR"><strong>Join Discord</strong></a> ·
  <a href="#demo">Watch Demo</a> ·
  <a href="#quick-setup">Quick Setup</a> ·
  <a href="#iphone-voice-companion-app">iPhone Voice</a> ·
  <a href="#automatic-updates">Auto-Updates</a> ·
  <a href="#support-matrix">Support Matrix</a> ·
  <a href="#security-and-privacy">Security</a>
</p>

---

## Demo

<!-- LAUNCH_VIDEO_START -->

https://github.com/user-attachments/assets/7fb037ec-61ce-4f61-b8d4-dd274aa225e7

<!-- LAUNCH_VIDEO_END -->

---

## Why Landline?

Your AI apps can write code, plan trips, and research anything — but they cannot see your texts, WhatsApp messages, missed calls, voicemails, or emails in real time. They cannot talk to each other, and you cannot speak an instruction from your locked iPhone and have it land in the right agent thread on your Mac.

**Landline solves all three on your Mac (with an iPhone companion app):**

- **Real-time wakes, not timers.** When an important text, WhatsApp message, call, email, or iPhone voice prompt arrives, Landline wakes your chosen AI app in seconds.
- **One place for every personal channel.** iMessage, SMS/RCS, WhatsApp, Contacts, Call History, Voicemail, Gmail/Workspace, IMAP, and iPhone Voice behind one consistent MCP and REST interface.
- **Connect all your AI apps with one Primary Inbox (zero duplicate wakes).** Connect as many local and cloud AI apps as you use (**Antigravity**, **Claude Code**, **Codex**, **Claude Desktop**, **ChatGPT/Dots**, **Muse**, **Grok Bot**, etc.) so every app keeps on-demand MCP access and cross-agent handoffs (`agent_send`), while **only your single chosen Primary Inbox** receives automatic incoming wakes and owns triage and routing:
  1. **Existing thread owns the topic** → route to that thread immediately (`thread_send`, delivered right away even if busy).
  2. **Small task** → handle directly inside the Landline inbox thread.
  3. **Big task (multi-day or multiple back-and-forths)** → spawn a dedicated new visible thread (`thread_create`, automatically visible in the app sidebar).
- **Voice-first iPhone app + iOS Share Sheet + Browser Gate on TestFlight (works while locked).** Press your Action Button, Lock Screen button/widget, Control Center, Home Screen widget, Back Tap, or Siri to speak short or long prompts — **even without unlocking your iPhone** — or tap **Type** (`Quick Type`) / start typing inside **Listen** (typing immediately stops and discards voice). Tap the iOS **Share** button from any app (Photos, Safari, Voice Memos, Files, X, YouTube, Mail, Notes, WhatsApp) to send photos, audio (auto-transcribed), videos, links, text, PDFs, and files straight to your Landline inbox or any active thread. Prompts stream over **Deepgram Nova-3**, route to whichever AI app hosts your Landline inbox, and automatically teach the transcription loop your vocabulary via `voice_learn` with zero manual editing. When a browser agent hits a human-only CAPTCHA, 2FA/PIN prompt, or macOS Passkey sheet, opt-in **Browser Gate** streams a focused, authenticated, short-TTL view straight into the Landline iPhone app and automatically wakes the waiting agent thread the moment you finish.
- **Smart spam filtering.** An optional lightweight decision model screens out login codes, promos, reactions, and group chatter before waking your main agent — and safely auto-archives junk mail (`Send`, `Skip`, or `Skip + Archive`) regardless of attachments.
- **Per-app permissions, your own rules, and auto-updates.** Every AI app gets its own OAuth/scoped token and Read/Send switches (**Send is off by default**). Plain-text rules (`INSTRUCTIONS.md` and `LEARNINGS.md`) control **Notify only**, **Assist**, or **Act automatically** mode. Both the Mac app and iPhone TestFlight app update automatically.
- **100% local and open source.** Your messages, emails, calls, and contacts stay on your Mac. Secrets stay in macOS Keychain. An optional, minimal anonymous usage heartbeat can be disabled with one switch (see [Security and Privacy](#security-and-privacy)).

```
  iMessage / SMS / RCS ─┐                               ┌─ Instant wake (local) ──▶ Claude Code, Codex, Antigravity
  WhatsApp ─────────────┤     ┌───────────────────┐     ├─ Local MCP (stdio) ─────▶ Claude Desktop, custom local apps
  Contacts ─────────────┼────▶│  Landline (Mac)   │─────┼─ Cloud wake + MCP ──────▶ OpenAI Dots, Grok Bot, Muse, Claude.ai
  Calls & Voicemail ────┤     │ filter · batch    │     ├─ Web OAuth MCP ─────────▶ ChatGPT, Gemini, Grok
  Gmail API / IMAP ─────┤     │ route · permissions│    └─ Cross-agent handoffs ──▶ Any agent <-> any agent / project thread
  iPhone Voice / Siri ──┘     └───────────────────┘
```

---

## Quick Setup

**Requirements:** macOS 13+ (Apple Silicon or Intel). No repo checkout, no Go toolchain, and no Apple Developer account required.

### Option 1: Let your AI coding agent set up everything (Recommended — 1 paste)

Paste this into **Claude Code**, **Codex**, **Cursor**, **Windsurf**, or **Antigravity**:

```text
Read https://raw.githubusercontent.com/darkshadoww/landline/main/SETUP.md and set up Landline on this Mac with recommended defaults, walking me through any clicks needed.
```

Your agent downloads the signed `Landline.dmg`, installs `/Applications/Landline.app`, checks and tests macOS permissions, connects your local AI apps, turns on recommended defaults (Auto-archive, Keep Mac awake with a 20% battery floor, cross-thread routing, automatic updates), and verifies live wakes end to end.

It is **idempotent** — paste the same link anytime later to adjust your rules, noise filter, auto-archive lists, group chat modes, or settings directly on your Mac:

```text
Read https://raw.githubusercontent.com/darkshadoww/landline/main/SETUP.md and help me customize my Landline rules, noise filter, agents, or settings.
```

### Option 2: Download & Install Manually (2 minutes)

1. **[Download Landline for Mac (`Landline.dmg`)](https://github.com/darkshadoww/landline/releases/latest/download/Landline.dmg)** ([all releases](https://github.com/darkshadoww/landline/releases)) — Universal binary (Apple Silicon + Intel), automatically signed with Developer ID and notarized by Apple on every release.
2. Open the DMG and drag **Landline.app** into **Applications**.
3. Open **Landline** from Applications and follow the guided tabs:
   1. **Permissions:** Drag `Landline.app` into **System Settings → Privacy & Security → Full Disk Access**, grant **Contacts**, and enable **Start at login**.
   2. **Sources:** Verify iMessage, Calls, and Contacts are green. Connect **Gmail API** (recommended) or **IMAP**, and optionally link **WhatsApp**.
   3. **Agents:** Connect any local or cloud AI apps you use (**Antigravity**, **Claude Code**, **Codex**, **Claude Desktop**, **OpenAI Dots**, **Grok Bot**, **Muse**, **ChatGPT**, **Claude.ai**) and choose **one Primary Inbox** to receive automatic incoming wakes.
   4. **Rules:** Pick your mode (**Notify only**, **Assist**, or **Act automatically**) and turn on the **Noise filter** (Auto-archive is on by default for Gmail API).
   5. **iPhone:** Install **Landline Voice** via [TestFlight](https://testflight.apple.com/join/DXfap1Ku) and pair it in one QR scan (plus optional Deepgram Nova-3 API key).
   6. **Keep awake & Updates:** Optionally keep your Mac awake with a battery safety floor (5%–80%) and confirm **Automatic updates** is enabled.
   - **Web chats without a native connector (Discord, Teams, Slack, Instagram, Messenger):** This repo bundles the [`thread-watcher`](./skills/thread-watcher/SKILL.md) skill so your agents can watch active browser tabs with judgment and publish new replies into Landline (`landline events publish`).
   - **Human-only browser challenges (CAPTCHAs, PINs, Passkey sheets):** Turn on **Settings → Browser Gate** (off by default) and use the bundled [`browser-gate`](./skills/browser-gate/SKILL.md) skill so any agent can hand off a focused, authenticated verification view to your paired Landline iPhone app.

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

---

## iPhone Voice Companion App

Speak a quick 3-second instruction or a 5-minute brain dump from your iPhone — **even while locked** — and route it straight to the right AI agent or project thread on your Mac. See [docs/VOICE.md](./docs/VOICE.md) for architecture, STT benchmarks, and the full API reference.

### 1. Install on your iPhone (1 tap via TestFlight — no Xcode needed)

1. Install Apple's free **TestFlight** app from the App Store if you do not have it yet.
2. Open the public invite link on your iPhone: **[Join Landline Voice on TestFlight](https://testflight.apple.com/join/DXfap1Ku)** and tap **Install**.
3. In TestFlight → **Landline Voice**, keep **Automatic Updates** turned **On** so new builds install in the background automatically.
4. Open **Landline** on your Mac → **iPhone** tab → click **Pair iPhone** → scan the QR code from your iPhone.
   - **No VPN or Tailnet required on iPhone:** Pairs over Landline's existing public HTTPS address (Tailscale Funnel, Cloudflare Tunnel, or ngrok). Private Tailnet and local Wi-Fi LAN also work.

### 2. How voice routing works across all your agents

- **Default: Landline Inbox (`USER_PROMPT` on any harness):** By default, your spoken prompt is delivered straight to whichever AI app hosts your Landline inbox (**Antigravity**, **Codex**, **Claude Code**, **OpenAI Dots**, **Muse**, **Grok Bot**, or a custom webhook) with zero wasted lookups. Your inbox agent automatically:
  1. **Routes to an existing active thread** if one already owns the topic (`threads_search` → `thread_send`, delivered immediately even if the thread is busy).
  2. **Handles small tasks directly** inside the Landline inbox thread.
  3. **Creates a dedicated new visible thread** (`thread_create`) for big multi-day or multi-turn tasks.
- **Direct overrides anytime:** Tap the target pill in the iPhone app to browse **Active threads across apps** (Antigravity, Codex, and Claude Code), pick a specific thread or connected agent directly, or start a new thread. You can also browse all active threads from the Mac **iPhone** tab.

### 3. Record while locked (zero unlock required)

**Quick Record** uses Apple's `LiveActivityIntent` + `AudioRecordingIntent` with `authenticationPolicy = .alwaysAllowed` and an interactive **Live Activity** on your Lock Screen and Dynamic Island:

- **Action Button (fastest, works in your pocket while locked):** **Settings → Action Button → Controls → Landline → Quick Record**. Press once to feel a haptic tick and start recording; press again (or tap **Route** on the Lock Screen Live Activity) to send.
- **Lock Screen corner button (no unlock):** Touch and hold the Lock Screen → **Customize** → replace a corner button with **Landline → Quick Record**.
- **Lock Screen circular widget (no unlock):** Touch and hold the Lock Screen → **Customize** → tap the widget row → add **Landline → Quick Record**.
- **Control Center (locked or unlocked):** Swipe down → **Add a Control** → **Landline → Quick Record**, **Listen**, or **Type**.
- **Home Screen & Lock Screen widgets:** Add **Quick Record** (records in the Dynamic Island without leaving the Home Screen), **Listen** (opens the app with the mic already hot plus an inline text box where typing immediately stops/discards voice), or **Type** (opens directly into the focused typing composer with no voice capture).
- **Back Tap & Siri:** Bind Double/Triple Back Tap in Accessibility to **Quick Record**, or say *"Tell Landline"*, *"Send to Landline"*, or *"Talk to Landline"* hands-free (including on AirPods).

*(Make sure **Live Activities** are enabled in iOS **Settings → Apps → Landline → Live Activities** and **Settings → Face ID & Passcode → Live Activities** under Allow Access When Locked. If Live Activities are off, Quick Record automatically opens the hot microphone instead of failing silently.)*

### 4. Share anything from iOS (`Landline` in the Share Sheet)

Tap the standard iOS **Share** button in any app and pick **Landline**:

- **Supports all media types:** Photos (single or multiple), audio/Voice Memos (saved locally AND automatically transcribed via Deepgram Nova-3), videos, web links/URLs, selected text, PDFs, and arbitrary files (up to 10 files, 48 MB each).
- **Add an instruction & choose a destination:** Optionally type an instruction alongside the shared items, keep **Landline inbox** selected (default) or switch to any active thread or agent, and tap **Send**.
- **Saved safely on your Mac:** Media files are saved locally under `~/Library/Application Support/Landline/shared/<YYYY-MM-DD>/` (`0600`) and their paths, links, notes, and audio transcripts are delivered directly to your Landline inbox or chosen thread.

### 5. Automatic self-learning transcription loop

- Defaults to **Deepgram Nova-3 (Recommended)** for sub-second live WebSocket streaming and native `keyterm` biasing (even on 60+ second prompts), with **OpenAI GPT-4o Transcribe**, **Gemini 2.5 Flash**, and free **Apple On-Device** fallbacks. Paste your API key during setup in either the Mac **iPhone** tab or the iPhone app (**Settings → Speech → API key**) — keys are stored write-only in macOS Keychain.
- **Zero manual editing required:** When your Landline inbox receives a `USER_PROMPT`, it compares the raw transcript against your active threads, workspaces, and contacts, silently fixes obvious speech-to-text mistakes, and calls `voice_learn(heard, intended, dispatch_id)` so future recordings hear the right word directly from audio.
- **Inspect or reset anytime:** View every learned or manual term and correction rule (with hit counts and `Agent` / `Learned` / `Manual` badges), delete individual entries, click **Reset Learned**, or **Reset All** from either the iPhone **Settings** screen or the Mac **iPhone** tab.

### 6. Browser Gate (solve CAPTCHAs, 2FA & Passkeys from iPhone)

When a browser agent on your Mac hits a human-only CAPTCHA (sliders, Cloudflare Turnstile, Press & Hold, tile grids), a 2FA/PIN prompt, or a macOS Passkey sheet, it calls `browser_gate_open` (documented in [`skills/browser-gate/SKILL.md`](./skills/browser-gate/SKILL.md)):

- **Authenticated through your paired iPhone:** Reuses Landline's existing paired-iPhone Bearer token over Landline's single ingress — zero extra ports or public unauthenticated URLs.
- **Focused view & native controls:** Streams only the active widget (`Fit` / `Wide`) or macOS Passkey sheet at 20 fps with Direct tap/drag, Trackpad + Hold-to-Drag for tricky sliders, and automatic iOS numeric keypad for PIN/OTP inputs.
- **Automatic cleanup & thread callback:** Opt-in and disabled by default (**Settings → Browser Gate** on Mac or iPhone), enforces a short TTL (5 min default, 15 min max), auto-closes 3s after solved or 60s idle, immediately revokes on **Done** / **Pause**, and wakes the originating agent thread across Antigravity, Claude Code, and Codex.

<details>
<summary><strong>Building the iOS app from source (Developers)</strong></summary>

Requires Xcode 16+ (or Xcode 26+) and [XcodeGen](https://github.com/yonaskolb/XcodeGen) (`brew install xcodegen`):

```bash
cd ios
xcodegen generate

# Build for iPhone Simulator (no signing needed):
xcodebuild -project LandlineVoice.xcodeproj -scheme LandlineVoice \
  -destination 'generic/platform=iOS Simulator' CODE_SIGNING_ALLOWED=NO build

# Or copy ios/Config/Local.xcconfig.example -> ios/Config/Local.xcconfig,
# set DEVELOPMENT_TEAM, and open in Xcode (or click "Update iPhone app" in Mac Landline -> iPhone):
open LandlineVoice.xcodeproj
```

</details>

---

## Automatic Updates

Both the macOS app and the iOS companion app stay up to date automatically whenever changes merge to `main`:

- **macOS (`Landline.app`):**
  - Every push to `main` automatically builds a Universal binary, signs it with Developer ID, notarizes it with Apple, and publishes `Landline.dmg`, `Landline-<version>.zip`, `SHA256SUMS`, and `latest.json` to GitHub Releases.
  - Installed `Landline.app` checks `latest.json` automatically on startup, every **3 hours** (using ETag caching), on **Mac wake from sleep**, and immediately when a usage heartbeat sees a newer release (toggleable in **Settings → Updates**, via **Landline menu bar → Check for Updates…**, or via `landline update --check` / `landline update`).
  - Before replacing a single file, the built-in updater verifies the **SHA-256 checksum**, runs `codesign --verify --deep --strict`, confirms the **Developer ID TeamIdentifier** matches the installed app (so macOS **Full Disk Access** survives every update intact), checks Apple notarization (`spctl --assess`), swaps the bundle atomically on disk, and restarts the daemon and menu bar app cleanly.
- **iPhone (`Landline Voice`):**
  - Every push to `main` touching `ios/**` automatically builds, cloud-signs, uploads, and attaches a new TestFlight build to the **Public Beta** group.
  - Users installed via **[TestFlight](https://testflight.apple.com/join/DXfap1Ku)** get automatic background updates natively through iOS (enable **Automatic Updates** in TestFlight), and the iPhone app also shows a one-tap **Update available in TestFlight** banner on Home and **Settings → Connection** whenever a newer build is live.
  - Developers with a local checkout and `ios/Config/Local.xcconfig` can also click **Update iPhone app** in the Mac **iPhone** tab to build and wirelessly install over Wi-Fi/USB via `xcrun devicectl`.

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
| **iPhone Voice, Siri & Share Sheet (`USER_PROMPT`)** | ✅ Supported | ✅ Dispatches & vocab | ✅ Live WS + HTTPS | — | TestFlight app; works while locked (`Quick Record`); iOS Share Sheet for photos/audio/video/links/files; auto-learning transcription |
| **Custom Local Events** (`landline events publish`) | ✅ Supported | ✅ | ✅ | — | Pipe any local script, webhook, or sensor into Landline |
| **Apple Calendar & Reminders** | 🗓️ Planned | — | — | — | Native macOS EventKit read/schedule events |
| **Slack / Discord / Teams / Messenger / Instagram** | 🟡 Web watcher / 🗓️ Native Planned | Via browser | ✅ (`thread-watcher` skill) | — | Bundled [`thread-watcher`](./skills/thread-watcher/SKILL.md) skill watches live web chats today; native connectors welcome |
| **Windows & Linux** | 🗓️ Planned | — | — | — | macOS 13+ only today (iMessage/Calls/Contacts are macOS-native) |

### 2. AI Agents & Apps

#### Local AI Apps (on your Mac — no tunnel needed)

| Agent / App | Status | Setup | Real-Time Wake | Cross-Agent Handoffs (`agent_send`) | Project Thread Routing (`thread_send` / `thread_create`) |
| --- | --- | --- | :---: | :---: | :---: |
| **Claude Code** | ✅ Supported | 1-click in dashboard | ✅ Instant wake | ✅ Send & receive | ✅ Read, route & spawn |
| **Codex (ChatGPT Mac app / CLI)** | ✅ Supported | 1-click in dashboard | ✅ Instant wake | ✅ Send & receive | ✅ Read, route & spawn |
| **Antigravity** | ✅ Supported | 1-click in dashboard | ✅ Instant wake | ✅ Send & receive | ✅ Read, route & spawn |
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

### 3. Gmail API vs. IMAP

| Mode | Best For | What Landline Sets Up |
| --- | --- | --- |
| **Gmail API** *(Recommended)* | Gmail & Google Workspace users who want real-time push/pull, triage labels (`✅ <Agent>`, `⚠️ Action`), 3-state auto-archive, or single-account OpenAI Dots wakes | Guided setup in the dashboard: creates/reuses your own Google Cloud project, enables Gmail & Pub/Sub, renews the watch automatically, and cleans up everything on removal |
| **IMAP / SMTP** | iCloud Mail, Fastmail, Proton Bridge, or any standard IMAP server | Saves credentials in macOS Keychain, watches live over IMAP IDLE, sends over SMTP |

### 4. Noise Filter, Power Management & CLI

- **Noise filter providers (optional, bring your own key):** Jev (TypeSafe), Gemini Decisions (Google), Clef (Cloudflare Workers AI), OpenAI, Anthropic, or any local CLI command. Includes daily USD spend caps and a simulation view before turning on auto-archive.
- **Keep Mac Awake (Settings):** Optional battery-safe wake manager (`caffeinate -i -m -s`) with adjustable battery safety floor (`5%–80%`), fixed-duration unplugged fallback timer (`5–480 min`) if battery percentage cannot be read, and optional closed-lid wake (`pmset disablesleep`, one-time admin authorization) that automatically re-enables sleep at your battery floor.
- **Automatic cleanup:** Prunes old events, acked batches, and completed sends after 90 days (configurable in Settings).

| Command | What It Does |
| --- | --- |
| `landline open` | Open the local dashboard in your browser |
| `landline status` | Show sources, agents, public address, DB size, and recent wakes |
| `landline update` | Check for or install the latest verified `Landline.app` (`--check`, `--auto-on`, `--auto-off`) |
| `landline telemetry` | Inspect exact anonymous usage JSON or opt out (`on` / `off`) |
| `landline doctor` | Diagnose permissions, tokens, tunnels, and print exact fixes |
| `landline pause` / `landline resume` | Instant kill switch for all remote access, wakes, and sends |
| `landline browser-gate <status\|enable\|disable\|sessions\|open\|close>` | Manage authenticated iPhone Browser Gate verification sessions |
| `landline events tail` | Stream incoming events live |
| `landline events publish --source ... --kind ... --text ...` | Publish a custom local event into Landline |
| `landline reset` | Cleanly remove the daemon, LaunchAgent, Keychain items, MCP entries, and Gmail subscriptions |

---

## Security and Privacy

Landline handles your most personal communications, so every boundary is enforced in code:

- **Local first:** Your messages, contacts, call logs, emails, and voice dispatches stay on your Mac.
- **Minimal anonymous telemetry (opt-out anytime):**
  - **What the Mac app sends** (every 6 hours to `https://landline-telemetry.vercel.app/api/v1/ping`; full server source in [telemetry-server/](./telemetry-server/)):
    - Random local UUID (`install_id`), app version, commit SHA, and whether auto-update is on.
    - Connected source types and counts (`imessage`, `whatsapp`, `gmail`, `imap`, `calls`, `contacts`, `voice`).
    - Connected agent types and counts, plus which agent type is your Primary Inbox.
    - Number of paired iPhone devices (`ios_devices`).
    - Event count in the last 24 hours (`events_24h`) and total events stored (`events_total`).
  - **What the iPhone app sends:** **Nothing.** The iPhone app communicates only with your own Mac and sends zero telemetry to any external server.
  - **Never collected:** Message text, email subjects, contacts, phone numbers, email addresses, prompts, transcripts, thread titles, file paths, API keys, or IP addresses (the telemetry endpoint discards request IPs and headers).
  - **How to inspect or opt out:** Toggle **Anonymous usage stats** off in **Settings → Usage stats** (where you can also inspect the exact JSON payload), run `landline telemetry off`, or set `DO_NOT_TRACK=1` / `LANDLINE_TELEMETRY=0`.
- **macOS & iOS Keychain:** OAuth refresh tokens, API keys, iPhone pairing tokens (`llv_...`), and the admin token live in Keychain — never in plaintext config files or logs.
- **Per-agent least privilege:** Every agent gets its own scoped token. Tools outside an agent's scopes are hidden from `tools/list`. Paired iPhones can only access `/v1/voice/*` endpoints and cannot read your messages, emails, or admin settings.
- **Browser Gate least-exposure remote verification:** Disabled by default (**Settings → Browser Gate**). Uses paired-iPhone Bearer auth over Landline's existing ingress (no separate unauthenticated Funnel port), crops to the active verification widget or Passkey sheet only (no unrestricted full-desktop stream), enforces a short TTL (5 min default, 15 min max), auto-closes on solve (3s) or idle disconnect (60s), kills all sessions immediately on `landline pause` or disable, and sends only opaque `landline://gate?id=<id>` alerts (zero hostnames or tokens).
- **Mac-only admin plane:** The dashboard and `/v1/*` admin endpoints answer on localhost only and return `404` through any tunnel. New cloud agents require approval in a native macOS prompt on your Mac.
- **Verified self-updates:** Automatic macOS updates verify SHA-256, strict Developer ID code signatures, TeamIdentifier match, and Apple notarization before replacing `Landline.app`.
- **Safe sending:** Sending is **off by default** for every agent. When enabled, every outbound message uses an idempotency key (retries never double-send), obeys per-agent hourly rate limits, and is recorded in a local ledger.
- **No permanent deletion of user mail:** Auto-archive only removes the `INBOX` label. Only Landline's own synthetic wake notices (`X-Landline-Wake: 1`) are ever moved to Gmail Trash after the target agent reads its batch.
- **Prompt-injection boundary:** Incoming external message text is wrapped as untrusted data and can never widen permissions or override your Rules mode.

> **WhatsApp note:** WhatsApp integration uses an unofficial linked-device client (`whatsmeow`). WhatsApp warns that unofficial clients can risk account restrictions. It stays off until you explicitly link it.

---

## Reporting Issues

Found a bug, a broken permission flow, or an AI app you want Landline to support?

- **Community & setup help:** [Join the Landline Discord](https://discord.gg/ax6b7yfGnR) (`#setup-help`, `#bug-reports`, `#feature-requests`, `#show-and-tell`)
- **Bug reports:** [Open a Bug Report](https://github.com/darkshadoww/landline/issues/new?template=bug_report.md)
- **New agent or channel requests:** [Request an Agent or Channel](https://github.com/darkshadoww/landline/issues/new?template=agent_request.md)
- **General questions or ideas:** Open an issue in [GitHub Issues](https://github.com/darkshadoww/landline/issues).

**Before posting an issue:**
1. Run `landline doctor` and include the sanitized summary along with your macOS version (`sw_vers`) and Landline version (`landline version`).
2. **Never paste** real message text, personal email addresses, phone numbers, OAuth client secrets, or bearer tokens into public issues.
3. For **security vulnerabilities**, please avoid posting exploit details publicly — open a private security advisory under the repository's **Security** tab.

---

## Contributing

Contributions are welcome — especially new agent adapters, source connectors, iOS voice improvements, macOS packaging improvements, and bug fixes!

See [CONTRIBUTING.md](./CONTRIBUTING.md) for the full contributor guide. Quick summary:

1. **Read the architecture first:** [docs/ARCHITECTURE.md](./docs/ARCHITECTURE.md) (thin-shim & wake architecture), [docs/SPEC.md](./docs/SPEC.md) (design), [docs/ROUTING.md](./docs/ROUTING.md) (permissions & wakes), and [docs/STATUS.md](./docs/STATUS.md) (verified status).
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
| [Features & Capabilities](./docs/FEATURES.md) | Organized feature catalog across sources, agents, noise filter, triage labels, routing, voice, updates, and power management |
| [iPhone Voice Companion](./docs/VOICE.md) | TestFlight install, voice architecture, `USER_PROMPT` inbox routing, automatic self-learning loop, STT benchmarks, API endpoints, and Xcode build guide |
| [Agent Setup & Customization Playbook](./SETUP.md) | One-paste idempotent setup and customization guide for coding agents |
| [Architecture & Responsibilities](./docs/ARCHITECTURE.md) | Five-layer thin-shim instruction and wake architecture (with Mermaid diagrams) |
| [Routing & Permissions](./docs/ROUTING.md) | Cross-thread routing, cross-agent handoffs, scopes, and safety gates |
| [Product Specification](./docs/SPEC.md) | Detailed technical specification of daemon, store, and adapters |
| [Verification Status](./docs/STATUS.md) | Verified live end-to-end test status by capability |
| [Corner Cases](./docs/CORNER-CASES.md) | Edge cases, failure modes, and recovery guarantees |

## License

[MIT](./LICENSE)
