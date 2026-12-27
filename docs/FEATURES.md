# Landline Features & Capabilities

Landline runs locally on macOS and connects your real-time personal communications and voice instructions to your AI apps with strict per-agent permissions.

---

## 1. Personal communication sources

| Source | How Landline reads it | Real-time trigger | Opt-in send |
| --- | --- | --- | --- |
| **iMessage / SMS / RCS** | Reads macOS Messages SQLite database (requires Full Disk Access) | `<1s` WAL watcher | Messages.app Automation (per-agent opt-in) |
| **Gmail & Google Workspace** | Gmail API via your own Google Cloud project (guided OAuth setup) | Pub/Sub push + pull fallback | Gmail API send + triage labels + safe auto-archive |
| **IMAP / SMTP Email** | Standard IMAP / SMTP (iCloud, Fastmail, Proton Bridge, custom) | Live IMAP IDLE | SMTP send (per-agent opt-in) |
| **Contacts** | macOS Address Book (resolves handles to real names and known-sender status) | Synced in memory | `contact_create` (Mac approval) |
| **Calls & Voicemail** | macOS Call History and Voicemail stores | Real-time watcher | Read-only |
| **WhatsApp** | Optional linked-device client (off by default) | Live event stream | Linked-device send (per-agent opt-in) |
| **Custom Local Events** | `landline events publish` CLI or local API | Instant | — |

---

## 2. Connected AI apps & real-time wakes

- **Local Mac coding agents (1-click setup, zero tunnel required):**
  - **Antigravity** (App via `landline-agy-bridge` + CLI)
  - **Codex** (ChatGPT Mac app RPC + CLI)
  - **Claude Code** (Remote Control PTY + CLI)
  - **Claude Desktop** (automatic MCP stdio setup, pull on demand)
  - **OpenClaw / Hermes / local hooks** (`/hooks/agent`)
- **Cloud & web AI apps (via your own Tailscale Funnel, Cloudflare Tunnel, or ngrok public HTTPS address):**
  - **ChatGPT / OpenAI Dots** (OAuth MCP + zero-clutter single-account archived Gmail doorbell auto-trashed after `batch_read`)
  - **xAI Grok Bot** (MCP + signed HTTPS webhook wakes)
  - **Muse** (MCP / REST + metadata-only email wakes)
  - **Claude.ai** (OAuth MCP + Cloud Routines `/fire`)
  - **ChatGPT Web / Gemini Web / Grok Web** (OAuth MCP pull via `batches_pending`)
  - **Custom MCP / Standard Webhooks**

See [docs/ARCHITECTURE.md](./ARCHITECTURE.md) for the five-layer thin-shim wake architecture.

---

## 3. Pre-triage noise filter & safe auto-archive

An optional lightweight classifier (`GATE-*.md`) screens incoming batches before waking your main agent:

- **Supported providers (bring your own key):** Jev (TypeSafe), Gemini Decisions, Clef (Cloudflare Workers AI), OpenAI, Anthropic, or a custom local shell command.
- **Three-state mail verdicts:** `Send` (wake agent), `Skip` (stay quiet), or `Skip + Archive` (remove Gmail `INBOX` label only — never permanently deletes user mail).
- **Normal evaluation for all mail:** Mail with or without attachments is evaluated normally by the gate rules; threads where you previously replied always bypass the gate safely.
- **Simulation & spend caps:** Preview verdicts on recent messages in the dashboard before enabling auto-archive, and set daily/monthly USD spend caps (fail-open to waking on cap or error).

---

## 4. Gmail triage labels (`email_label`)

Agents mark Gmail threads cleanly using colored labels created automatically on first use:

- **`handled` (`✅ <Agent>` green + mark read):** Applied only after handling is completely finished. Stale handled labels are removed automatically when a new reply arrives.
- **`action_required` (`⚠️ Action` red-orange + keep unread):** Applied strictly when the user personally must decide, approve, supply an unfindable personal fact, or perform a physical step — never for FYIs or routine checks an agent can complete. Automatically cleared when the user replies.
- **`unhandled`:** Removes all triage labels and marks unread.
- **Works from child threads too:** `email_label` requires only `events:read` scope so routed task threads in Codex, Claude Code, or Antigravity can mark Gmail threads done without duplicating email wakes.

---

## 5. Cross-agent handoffs & project thread routing ($N^2$ routing)

- **Cross-thread routing on your Mac (`threads_search`, `thread_read`, `thread_create`, `thread_send`):**
  - Searches active threads across **Antigravity**, **Codex**, and **Claude Code** (last 14 days).
  - Delivers updates **immediately even when the target thread is busy** (never blocks waiting for idle).
  - Newly created threads (`thread_create` / `agent_send(new_thread=true)`) automatically appear in the app sidebar in Antigravity and Codex.
- **Cross-agent handoffs (`agents_list`, `agent_send`):**
  - Any connected local or cloud agent can wake any other connected agent with a structured task handoff and automatic HTTP-style callback routing (`handoff_id` + `in_reply_to`).
  - Internal cross-agent handoffs, callbacks, local thread routing, and triage labels are always allowed in every Landline Mode (`Notify only`, `Assist`, `Act automatically`).

See [docs/ROUTING.md](./ROUTING.md) for routing and permission rules.

---

## 6. iPhone Voice Companion (`ios/`) & `USER_PROMPT` routing

Talk to Landline from your iPhone, Siri, Action Button, or Lock Screen:

- **Landline Inbox default (`USER_PROMPT`):** Voice prompts arrive as first-class `source="voice"`, `kind="user_prompt"` events in whichever harness hosts your Landline inbox (Antigravity, Codex, Claude Code, Dots, Muse, Grok Bot, etc.).
- **Automatic transcription self-correction:** Your inbox agent silently repairs obvious speech-to-text errors using active thread context and calls `voice_learn(..., dispatch_id=...)` automatically — feeding both Deepgram Nova-3 `keyterm` biasing and `<1 ms` deterministic post-STT rules. Fully inspectable, editable, and resettable.
- **Active threads across apps:** Browse recent/active threads across Antigravity, Codex, and Claude Code right from the iOS app or the Mac **iPhone** tab, and tap any thread to speak directly into it.
- **iOS Share Sheet (`LandlineVoiceShare`):** Share photos, audio/Voice Memos (auto-transcribed), videos, links, text, PDFs, and files from any iOS app directly into your Landline inbox or any active thread (`POST /v1/voice/share`, saved locally under `~/Library/Application Support/Landline/shared/`).
- **TestFlight & Quick Record while locked:** Install directly via [TestFlight](https://testflight.apple.com/join/DXfap1Ku) with automatic updates. **Quick Record** (`LiveActivityIntent` + `AudioRecordingIntent`) records from the Action Button, Lock Screen corner/widget, or Control Center **without unlocking your iPhone**, displaying live captions and Route/Cancel buttons on the Lock Screen and Dynamic Island.
- **No VPN / Tailnet needed on iPhone:** Pairs via 10-minute single-use 6-digit code / QR over Landline's public HTTPS endpoint (Tailnet and local LAN also supported).

See [docs/VOICE.md](./VOICE.md) for the complete Voice architecture, STT benchmarks, API reference, and Xcode build guide.

---

## 7. Rules, Modes, Power Management & Safety

- **Three plain-text Modes (`INSTRUCTIONS.md`):** `Notify only`, `Assist`, and `Act automatically`, plus per-sender/topic `## Exceptions` and factual `LEARNINGS.md`. Changes apply live on the very next wake with zero agent reconfiguration.
- **Per-agent least privilege:** Each agent holds its own scoped token and independent Read / Send switches (sending is off by default).
- **Keep Mac Awake (Settings):** Battery-safe sleep prevention (`caffeinate -i -m -s`) with configurable battery floor (`5%–80%`), unplugged fallback timer, and optional closed-lid wake (`pmset disablesleep`) that automatically restores sleep at your battery floor.
- **Instant kill switch & retention:** `landline pause` stops all wakes, sends, and remote access immediately; automatic cleanup prunes old events/batches after 90 days (configurable).
- **Automatic updates (macOS & iOS):** Signed and notarized macOS builds publish automatically to GitHub Releases with `latest.json` and SHA-256 checksums; `Landline.app` checks every 3 hours, on Mac wake, and via heartbeat release notifications, verifies SHA-256 + strict Developer ID code signature + TeamIdentifier match (preserving Full Disk Access across updates) + Apple notarization, atomically swaps the bundle, and relaunches (toggleable in **Settings → Updates**, menu bar, or `landline update`). iOS builds upload automatically to **TestFlight** (`https://testflight.apple.com/join/DXfap1Ku`) on every `ios/**` push to `main`.
- **Single Primary Inbox & multi-agent handoffs:** Connect as many AI agents as you use while designating **one Primary Inbox** for automatic event wakes; other connected agents stay on-demand and handoff-capable (`agent_send`).
- **Live web chats (`skills/thread-watcher/`):** Bundled browser-tab watcher skill for web chats lacking a native connector (Discord, Microsoft Teams, Slack, Instagram, Messenger), used with judgment when active replies are expected.
- **Local-first & open source:** All messages, transcripts, databases, and Keychain secrets stay on your Mac; optional minimal anonymous telemetry (10 count/version fields only, no PII, opt out anytime with `landline telemetry off` or `DO_NOT_TRACK=1`).

---

## 8. Browser Gate (`skills/browser-gate/`)

Authenticated remote handoff for human-only browser verification steps (CAPTCHAs, Cloudflare challenges, 2FA/PIN prompts, macOS Passkey sheets):

- **Opt-in & authenticated:** Disabled by default; toggle in Mac **Settings → Browser Gate**, iOS **Settings → Browser Gate**, or `landline browser-gate enable`. Streams only over `/v1/voice/gate/*` using your paired iPhone Bearer token (no unauthenticated public URL or extra Funnel port).
- **Focused capture & native iPhone solver:** Bundled `landline-gate-driver` (ScreenCaptureKit + CGEvent, signed with `com.landline.app`) crops strictly to the active challenge widget (`Fit` / `Wide`) or macOS Passkey sheet — never unrestricted full-desktop sharing. Supports Direct drag, Trackpad + Hold-to-Drag for sliders, and automatic iOS numeric keypad (`.numberPad` + `.oneTimeCode`) for PIN/OTP fields.
- **Strict TTL, auto-close & cross-harness callback:** Enforces short session TTLs (5 min default, 15 min max), auto-closes 3s after solved or 60s after disconnect, hard-closes on **Done**, **Revoke**, **Disable**, or `landline pause`, and wakes the originating agent thread automatically across **Antigravity**, **Claude Code**, and **Codex** via MCP tools (`browser_gate_open`, `browser_gate_status`, `browser_gate_close`).
