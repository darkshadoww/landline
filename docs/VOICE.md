# Landline Voice (iPhone Companion App)

Landline Voice (`ios/`) is a voice-first iOS companion app for Landline. Speak a short or long instruction from your iPhone or Siri, and Landline routes it directly into your Landline inbox (or a selected project thread on your Mac) with fast transcription and an automatic self-learning vocabulary loop.

---

## How it works

```mermaid
flowchart LR
    U["iPhone App / Siri / Action Button"] -->|"16 kHz PCM stream (WS) or audio/text (HTTPS)"| L["Landline on Mac (/v1/voice/stream or /dispatch)"]
    L -->|"Keyterms + audio"| STT["Deepgram Nova-3 (default) or OpenAI / Gemini / Apple"]
    STT -->|"Raw transcript"| CORR["<1 ms Learned Corrections"]
    CORR -->|"Default: source=voice, kind=user_prompt (USER_PROMPT)"| INBOX["Landline Inbox Agent (Any Harness: Antigravity, Codex, Claude Code, Dots, Muse, Grok Bot)"]
    INBOX -->|"Auto-fix ASR errors"| VL["voice_learn(heard, intended, dispatch_id)"]
    VL -.->|"Feeds future keyterms + rules"| STT
    INBOX -->|"Owning active thread"| TS["thread_send (immediate, even if busy)"]
    INBOX -->|"New task"| TC["thread_create (new visible thread)"]
    INBOX -->|"Quick task"| ACT["Handle directly in inbox"]
```

### 1. Default routing: Landline Inbox (`USER_PROMPT`)

By default (`routing_mode: "inbox"`), every spoken prompt is delivered to your **Landline inbox agent** as a first-class Landline event (`source="voice"`, `kind="user_prompt"`):

- **Works with any inbox harness:** Landline resolves whichever connected agent hosts your inbox (Antigravity, Codex, Claude Code, OpenAI Dots, Muse, Grok Bot, or a custom webhook) and wakes it over its native channel. You can also pin a specific inbox agent on the Mac **iPhone** tab.
- **Same event-driven routing intelligence:** Your Landline inbox agent reuses the exact same `Procedure` and `threads_search` / `thread_read` routing logic it uses for incoming texts and emails:
  1. **Existing thread matches:** ALWAYS route the cleaned prompt into the existing owning active thread (`thread_send`, delivered immediately even if the thread is busy).
  2. **Small quick task:** Handle inside the Landline inbox thread ONLY for quick single-turn checks, replies, or actions with no logins, waits, or retries (so non-trivial work never gets lost in busy inbox traffic).
  3. **Anything else (dedicated thread + persistence):** Spawn a brand-new visible thread (`thread_create`) for any task involving logins/2FA, research, multi-step work, waiting on user action, retries, or multi-day follow-up (or hand off via `agent_send`). Never give up on user prompts blocked on sign-in, 2FA push, or user action: persist state, sleep via a wake/retry timer, send follow-up reminders, retry signing in, and keep going until done.
- **Never spam-filtered:** Authenticated `source="voice"` events bypass Landline's pre-triage noise filter gate (`GATE-*.md`) and carry `sender_trust: "authenticated_user_voice"`.
- **Direct overrides anytime:** Tap the target pill in the iOS app to speak directly into a specific active thread across apps, start a `New thread`, pick another connected agent, or switch to the optional `Direct fast router` (`routing_mode: "direct"`).

### 2. Automatic self-learning transcription loop (zero manual edits required)

Speech-to-text models frequently mishear domain terms, product names, CLI flags, and people's names. Landline solves this with a two-stage, inspectable, resettable loop:

1. **Automatic agent self-correction (primary):** When your Landline inbox receives a `USER_PROMPT` event, `Procedure` instructs it to compare the raw transcript against active thread titles, workspace names, contacts, and installed skills. It silently repairs obvious speech-to-text errors before routing or executing, and calls the MCP tool:
   ```text
   voice_learn(heard="<misheard>", intended="<correct>", dispatch_id="vdp_...")
   ```
   Landline immediately saves the correction rule, adds the intended term to STT biasing vocabulary, and updates the originating dispatch record.
2. **Optional manual edits:** You can also edit any dispatch transcript on iPhone or in the Mac **iPhone** tab; Landline automatically extracts word-level diffs (`heard -> intended`).
3. **Two-level runtime speedup:**
   - **Native STT biasing:** Learned and manual terms are injected as Deepgram Nova-3 `keyterm` parameters (or OpenAI/Gemini prompt hints) on every future call so the STT model hears the word accurately from audio.
   - **`<1 ms` deterministic post-processing:** Learned `heard -> intended` phrase pairs run locally in under 1 millisecond after transcription.
4. **Full inspection & reset:** View every learned or manual term and correction (with hit counts and source badges: `Agent`, `Learned`, `Manual`), delete individual entries, click **Reset Learned** (keeps manual terms), or **Reset All** (starts from scratch) from either the iOS **Settings** screen or the Mac **iPhone** tab.

### 3. Active threads across apps

Both the iOS app (**Active threads** button in the top bar and the target picker sheet) and the Mac **iPhone** tab (**Active threads across apps** card) show your recent active threads across all installed local coding harnesses (**Antigravity**, **Codex**, and **Claude Code**) from `GET /v1/voice/targets`. Filter by app, check workspace folder and last activity time, and tap any thread on iPhone to target it directly.

---

## Speech-to-text model benchmark

Landline's voice backend supports multiple STT providers and defaults to **Deepgram Nova-3** based on latency and vocabulary-adaptation benchmarks across short (5s), medium (12s), long (62.6s), and real human voice recordings:

| Provider | Model ID | Live WebSocket Streaming | Native Vocab Biasing | Typical Latency (60s+ prompt) | Notes |
| --- | --- | :---: | :---: | :---: | --- |
| **Deepgram Nova-3** *(Default)* | `deepgram-nova3` | ✅ | ✅ (`keyterm`, up to 80 terms) | **~370–650 ms** | Fastest end-to-end; strong domain-term recall with `keyterm` + loop |
| **OpenAI GPT-4o Mini Transcribe** | `openai-gpt4o-mini-transcribe` | — (upload) | ✅ (`prompt` hints) | ~1.5–3s | Strong accuracy fallback |
| **OpenAI GPT-4o Transcribe** | `openai-gpt4o-transcribe` | — (upload) | ✅ (`prompt` hints) | ~2–4s | Higher accuracy, higher latency |
| **Gemini 2.5 Flash / Flash Lite** | `gemini-2.5-flash` / `gemini-2.5-flash-lite` | — (upload) | ✅ (system prompt) | ~2–4s | Multimodal fallback |
| **Apple On-Device** | `apple-on-device` | Local iOS | `contextualStrings` | On-device | Zero cloud API key fallback |

API keys are stored securely in macOS Keychain (`voice:key:<provider>`) from the Mac **iPhone** tab (or read from standard environment variables `DEEPGRAM_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`).

---

## Voice entry points on iPhone

- **Action Button, Lock Screen corner button, & Control Center (`Quick Record`, iOS 18+):** Conforms to both Apple's `LiveActivityIntent` (`SessionStarting`) and `AudioRecordingIntent` with `authenticationPolicy = .alwaysAllowed` and an `ActivityKit` **Live Activity**. Press once **even while your iPhone is locked (no unlock needed)** to feel a haptic tick and start Deepgram Nova-3 recording with live captions on the Lock Screen and Dynamic Island; press again (or tap **Route** on the Live Activity) to dispatch to your Landline inbox without opening the app.
- **Home Screen & Lock Screen widgets:**
  - **Quick Record widget (`.accessoryCircular` on Lock Screen + `.systemSmall` on Home Screen, iOS 18+):** Interactive `Button(intent: RecordVoiceIntent())` that records in the background without unlocking or leaving the screen (with automatic fallback to the hot mic if Live Activities are off).
  - **Listen widget (`.accessoryCircular` on Lock Screen + `.systemSmall` on Home Screen):** Tap to open `landline://listen` with the Deepgram Nova-3 mic already hot plus an inline text box (typing immediately stops and discards voice so only your typed text is sent).
  - **Type widget (`.accessoryCircular` on Lock Screen + `.systemSmall` on Home Screen):** Tap to open `landline://type` straight into the focused typing composer with zero microphone capture.
- **Control Center (`Listen`, `Type`, and `Quick Record`):** Swipe down and tap any control.
- **Back Tap:** Bind double-tap or triple-tap on the back of your iPhone (Settings -> Accessibility -> Touch -> Back Tap) to the `Quick Record` or `Listen` Shortcut.
- **Siri App Intents (hands-free & AirPods):**
  - *"Tell Landline"* / *"Send to Landline"* (`SendToLandlineIntent` — works locked without opening the app; Siri asks what to send and delivers to your Landline inbox).
  - *"Talk to Landline"* (`ListenIntent` — opens Landline with the Deepgram Nova-3 hot mic).
  - *Note on Side Button direct replacement:* Apple's `com.apple.developer.side-button-access.allow` entitlement is region-locked by Apple to Japan only (Mobile Software Competition Act) and is not enabled by default so personal/US builds sign cleanly in Xcode.
- **Home Screen app icon long-press:** Long-press the Landline icon -> **Listen** or **Type**.
- **iOS Share Sheet (`LandlineVoiceShare`):** Tap **Share** in Photos, Voice Memos, Safari, Chrome, Files, Notes, Mail, X, YouTube, or any other iOS app and select **Landline** to send photos, audio (automatically transcribed via your configured STT provider), videos, web links, text, PDFs, or files (with an optional instruction and target picker) straight to `POST /v1/voice/share`. Files are stored locally on your Mac under `~/Library/Application Support/Landline/shared/<YYYY-MM-DD>/` (`0600`) and routed directly into your Landline inbox or selected thread.
- **Tap-to-latch or press-and-hold mic:** Pre-warmed audio session starts capture immediately; supports both quick 3-second commands and long multi-minute instructions (up to 10+ minutes over WebSocket streaming, with automatic 32 MB multipart upload fallback and offline queue retry if signal drops).

---

## Pairing & networking (no VPN / Tailnet required)

Landline Voice pairs with your Mac over **Landline's existing public HTTPS address** (Tailscale Funnel, Cloudflare Tunnel, or ngrok) — your iPhone does **not** need Tailscale or a VPN installed. Private Tailnet and local Wi-Fi LAN (`http://<lan-ip>:47600`) also work.

1. Open **Landline** on your Mac and select the **iPhone** tab.
2. Click **Pair iPhone** to generate a single-use 6-digit code and QR code (valid for 10 minutes).
3. Scan the QR code (or enter the server URL and 6-digit code) in the Landline Voice iOS app.
4. The iPhone exchanges the 6-digit code (`POST /v1/voice/pair/complete`) for a dedicated `llv_...` device token stored in the iOS Keychain.
5. Revoke any paired iPhone at any time from the Mac **iPhone** tab (`DELETE /v1/voice/devices/<id>`).

### Security boundaries

- Admin pairing endpoints (`/v1/voice/pair/start`, `/v1/voice/devices/*`) are strictly loopback-only (`404` over public URLs). Saving STT API keys is allowed from localhost admin or a paired iPhone (`llv_...` token) and stored exclusively in macOS Keychain (never returned in plaintext).
- Pairing codes are single-use, expire in 10 minutes, and are rate-limited.
- Device tokens (`llv_...`) can only access `/v1/voice/*` endpoints and cannot read your messages, emails, or admin settings.

---

## API endpoints

| Endpoint | Auth | Purpose |
| --- | --- | --- |
| `POST /v1/voice/pair/start` | Mac admin (loopback only) | Create a 10-minute single-use 6-digit pairing code + QR PNG |
| `POST /v1/voice/pair/complete` | Unauthenticated (rate-limited) | Exchange 6-digit code for a dedicated `llv_` iPhone Bearer token |
| `GET /v1/voice/status` | Admin or iPhone Bearer | Connection URL, config, resolved `inbox_agent`, STT providers, stats, paired devices, recent dispatches |
| `GET` / `PUT /v1/voice/config` | Admin or iPhone Bearer | Update STT provider, `routing_mode` (`inbox` / `direct`), `default_agent`, `default_harness`, `auto_learn`, or save Keychain STT keys |
| `GET /v1/voice/targets` | Admin or iPhone Bearer | Resolved `inbox_agent`, detected harnesses, up to 30 active threads across local apps, and connected agents |
| `GET /v1/voice/stream` | Admin or iPhone Bearer (WebSocket) | Stream 16 kHz mono PCM16 frames through Deepgram Nova-3 with live partial/final captions and instant `commit` dispatch |
| `POST /v1/voice/dispatch` | Admin or iPhone Bearer | Upload short/long audio (multipart up to 32 MB) or JSON text (Siri) and dispatch fire-and-forget |
| `POST /v1/voice/share` | Admin or iPhone Bearer | Receive photos, audio (auto-transcribed), videos, links, text, PDFs, and files from the iOS Share Sheet, save locally under `shared/<date>/`, and dispatch to the Landline inbox or chosen thread |
| `GET /v1/voice/dispatches` | Admin or iPhone Bearer | List recent voice dispatches (newest first) |
| `POST /v1/voice/dispatches/{id}/correct` | Admin or iPhone Bearer | Edit a transcript, learn word diffs automatically, and optionally re-route |
| `GET /v1/voice/vocab` | Admin or iPhone Bearer | Inspect learned & manual vocabulary terms, correction rules, and hit stats |
| `POST` / `DELETE /v1/voice/vocab/term[/{id}]` | Admin or iPhone Bearer | Add or remove a vocabulary term |
| `POST` / `DELETE /v1/voice/vocab/correction[/{id}]` | Admin or iPhone Bearer | Add or remove a `heard -> intended` correction rule |
| `POST /v1/voice/vocab/reset` | Admin or iPhone Bearer | Reset `scope: "learned"` (keep manual entries) or `scope: "all"` |
| `DELETE /v1/voice/devices/{id}` | Mac admin (loopback only) | Revoke a paired iPhone token |

---

## Installing & updating the iOS app

### Option 1: TestFlight (Recommended — automatic updates, no Xcode needed)

1. Install Apple's **TestFlight** app on your iPhone.
2. Open **[https://testflight.apple.com/join/DXfap1Ku](https://testflight.apple.com/join/DXfap1Ku)** on your iPhone and tap **Install**.
3. Keep **Automatic Updates** enabled in TestFlight for **Landline Voice**. Every push to `main` touching `ios/**` automatically builds, signs, and uploads a new TestFlight build, and the app displays an in-app **Update available** banner, a Settings badge, and a one-time notification when a newer build is live.

### Option 2: Building & running from source (Developers)

Requires Xcode 16+ (or Xcode 26+) and [XcodeGen](https://github.com/yonaskolb/XcodeGen) (`brew install xcodegen`).

```bash
cd ios
xcodegen generate

# Build for iPhone Simulator (no signing needed):
xcodebuild -project LandlineVoice.xcodeproj -scheme LandlineVoice \
  -destination 'generic/platform=iOS Simulator' \
  CODE_SIGNING_ALLOWED=NO build

# Or copy ios/Config/Local.xcconfig.example -> ios/Config/Local.xcconfig,
# set DEVELOPMENT_TEAM (shared across LandlineVoice, LandlineVoiceControls, and LandlineVoiceShare),
# and open in Xcode to run on your physical iPhone:
open LandlineVoice.xcodeproj
```
