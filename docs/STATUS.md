# Status against the spec

Version 0.2, 2026-11-25 (updated 2026-12-03). Every row was tested with real programs and real accounts on one Mac (macOS 26.4), or it says why not. `scripts/e2e.sh` repeats most of this on a clean slate.

> **2026-12-03 Audit & Fix Tracker:** See [AUDIT-STATUS.md](./AUDIT-STATUS.md) for the single source of truth covering the 10 locked product/UX decisions, all security/concurrency/runtime/UX/performance audit fixes, and verification gates.

**Verified** means a real test passed. **Built** means the code exists and compiles, and the reason it is not verified is given.

## Sources

| Part | State | How it was tested, or what blocks the test |
|---|---|---|
| iMessage, SMS, RCS: new-message events | Verified | A real iMessage sent to the user's own address became an event in under 1 second (kqueue on the WAL file). A message from another person was not available in the test |
| iMessage history tools (`conversations_recent`, `conversation_read`, `messages_search`) | Verified | Real reads of `chat.db`, including text held only in `attributedBody`. Sources without a scope are filtered from history too |
| iMessage send | Verified | Real send through Messages, confirmed by the new row in the database |
| Contacts | Verified | 1,273 contacts from 3 address-book accounts, merged; names appear on calls and chats |
| Call log reads (`calls_recent`) | Verified | 622 real rows |
| Call log: new-call event | Built | Same watcher as Messages. No call arrived during the test |
| Voicemail | Built | macOS 26 has a voicemail store (`FaceTimeMessageStore`); it has 0 rows on this Mac, so the column meanings are not confirmed |
| WhatsApp | Built | The daemon gets a real pairing code from WhatsApp and shows it (terminal and dashboard). Nobody scanned it, so events and sends are not exercised |
| Email by IMAP (events, `email_search`, `email_read`, SMTP send) | Verified against real local servers | `go test -race ./internal/imapsrc`: the production client talks to a real IMAP server and a real SMTP server on loopback over TLS. New mail arrives through IDLE; old mail is not imported; encoded subjects, HTML-only mail in another charset, invites and attachments are read; a save error does not move the cursor and both messages arrive after the reconnect; search and read work; SMTP send encodes the subject, accepts display names, refuses header injection, reports `uncertain` when the connection dies after the body, and stops at the deadline. Gmail itself is covered by the next row |
| Email with Google sign-in (OAuth, no app password): `landline setup --email <addr> --oauth --client-json <file>` | Verified on a real Workspace mailbox | Live on `work@example.com` (IMAP read-only, so the production Gmail watch is not touched): XOAUTH2 sign-in on IMAP and SMTP; `email_search` and `email_read` on the server; an SMTP self-send; the same key again returned `duplicate` and sent nothing; the same key with another text returned 409; the new mail became an event 3 seconds later through IDLE; 0 connection drops in 150 seconds. Found and fixed here: the command timeout closed every IDLE after 60 seconds |
| Email by the Gmail API, pull and push, in the user's own Google project (`landline email gmail-setup` and dashboard) | Verified live on a test mailbox | On project `<test-gcp-project>` with `test@example.com` only (never the production mailboxes). Landline ran the `gcloud` provisioning itself: APIs, topic, Gmail's publish right, one subscription for this mailbox, and the mailbox account's right to read it. **Pull:** watch active, `email_search` and `email_read` worked, a real incoming mail became an event, and a Gmail API send became an event 2 seconds later. **Push over Tailscale Funnel:** Landline created the service account and the push subscription; Google posted to `/webhooks/gmail/<hash>` with a signed token and got 204; the event was saved 2 seconds after the send; a forged push with no token got 401. 26 more cases run against local HTTP servers in `go test -race ./internal/gmailapi` (history gone, rate limits, a failing message, 21 token cases, a push storm). Found live and fixed: the mailbox account could not read its subscription (403) when it does not own the project; health said ok before the first pull worked. Later added and verified: guided Gmail API setup in the dashboard (see below), and full account removal (`DELETE /v1/gmail`, `landline email remove`, and `landline reset`) stopping the Gmail watch and deleting Pub/Sub subscriptions. Open: a switch from pull to push leaves the previous pull subscription |
| Publish your own events (`POST /v1/events`) | Verified | Idempotency, bucket, wake |

## Agents

| Part | State | How it was tested |
|---|---|---|
| Codex: inbox thread, wake, read, acknowledge | Verified | Real Codex turns. A real Messages row woke it and it acknowledged |
| Claude Code: inbox session, wake, read, acknowledge | Verified | Real `claude -p --resume` turns, from the CLI and from the dashboard |
| ChatGPT (web): custom MCP plugin with OAuth | Verified | Real plugin added in chatgpt.com through a tunnel; a real chat called `whoami` and `batches_pending` |
| Grok, Gemini, Claude.ai through this server | Built | Their client behavior was measured with the probe and the server implements it. A scripted client that acts like them passes 21 checks, on loopback and through the tunnel |
| Muse (web), device pairing over Tailscale Funnel | Verified | Real Muse read `/skill.md`, called `POST /oauth/device` from its VM, the real consent prompt on the Mac showed its code, and after approval Muse stored its tokens and called `whoami` and `batches_pending` (seen in Landline's access log). Muse asks its user for a one-time permission before each request to a new site. It first tried to join the tailnet, which is not needed and was denied. Found and fixed here: its first token polls sent JSON with a form header and were not understood |
| MCP over stdio for desktop apps (`landline mcp`) | Verified | Real Claude Code started the command as a local MCP server and called a tool |
| Claude desktop config writer | Verified on a copy | Adds and removes only Landline's entry; other entries stay. Not run on the real config |
| Signed webhook | Verified | A real receiver checked the signature, read the batch with its token and acknowledged |
| Polling agents (`batches_pending`) | Verified | By REST and by ChatGPT |

## Security and correctness fixes from the audit (2026-11-25)

All of these are covered by `go test -race ./internal/store ./internal/api` (21 tests on the real store and the real HTTP handler; no race reported) and the regression still passes.

| Fix | Test |
|---|---|
| An agent without `events:read`, or without a source's scope, can no longer list events; OAuth token scopes are enforced | TestEventsNeedScopeAndFilterBySource |
| One send for one key, even with 64 callers at once; a different message with the same key is a 409 | TestNewSendIsAtomic, TestSendControls |
| Codes and refresh tokens work once; a replayed refresh token revokes the whole grant; a refresh never widens scopes | TestCodesAndRefreshTokensWorkOnce, TestRefreshRotationReplayAndScopes |
| Client metadata fetch cannot reach this Mac, the home network, the tailnet or a metadata service, and follows no redirect | TestMetadataFetchCannotReachPrivateAddresses |
| Nobody outside can stack consent dialogs or block pairing; client names cannot fake dialog text | TestConsentRequestsAreLimited, TestClientNamesCannotSpoofTheDialog |
| Pause also stops wakes, webhooks, token issue and sends approved while paused | TestPauseStopsWakesAndTokens |
| The admin token is not in process arguments (one-time launch code) | TestLaunchCodeIsSingleUseAndLocal |
| Logs hold no message text, token or query string | TestLogsNeverHoldContentOrTokens |
| Claude Code wakes have no file access; rules come through `rules_read` | regression with `LANDLINE_E2E_AGENT=claude-code` |

Closed later the same day: the admin token is now a Keychain item; a proxy secret header and the peer address decide what is remote; Codex wakes pass `--disable shell_tool` (Codex has no sandbox narrower than read-only).

## Added on 2026-11-25 evening (all covered by `go test -race ./...`: 13 packages, no race report)

| Part | State | How it was tested, or what is missing |
|---|---|---|
| Sources hardening: contacts same-name fix and match reason, call schema check, voicemail in recent calls, iMessage account pinning, one event for a message to yourself, reaction types, WhatsApp lock, logout handling, receipts, edits, group modes, revoke | Verified on fixture databases | 32 tests build SQLite files with the apps' own table names and run the production code. Not run live: the send and contact-create scripts; the WhatsApp parts (no paired phone) |
| Claude.ai cloud routine wake (`/fire`), 30 an hour, budget kept across restarts; batches wait and join instead of failing | Verified against a local HTTP server | Not run against Anthropic |
| OpenClaw and Hermes wake (`/hooks/agent`) | Verified | Tests, and a live run: `landline agents add openclaw` posted to a real local receiver with the bearer and no message text |
| Antigravity installer (config file edit with backup), Grok Build | Antigravity: verified on files. Grok Build: not installed on this Mac, so the installer says so | |
| Codex: `codex queue` fallback when the thread is open in the app; no shell tool on wakes | Shell flag verified by the regression. Queue fallback not exercised | It needs the thread open in the desktop app |
| New tools: `event_ack`, `send_revoke`, `contact_create` (own scope, approval prompt); `truncated` on list tools; snake_case JSON | Verified by tests | `contact_create` was not run on the real address book |
| Dashboard: Claude desktop, local command, webhook, manual tunnel, setup flag, write errors | Claude desktop clicked through in a browser; the rest only loaded | |
| Gmail account removal (`landline email remove`, and at reset) | Verified for subscriptions | Three real test subscriptions deleted. The stop-watch call was not exercised with a live sign-in |

## Muse real-time wake (2026-11-25 night)

| Part | State | How it was tested |
|---|---|---|
| Long-poll `GET /v1/batches/wait` (answers `{"pending":true,"count":N}` only) and the wake-signal token that opens nothing else | Verified | Race test with 8 waiters, timeout, pause, clamping, and the signal token refused on 8 other paths. Live: the answer left Landline in the same millisecond the batch became pending |
| Tailnet-only address: `landline ingress tailscale --private` (`tailscale serve`) | Verified live | Reachable from the tailnet, nothing public; `ingress off` and `reset` removed it |
| Muse over the tailnet-only address | Verified live | Muse's VM (on the tailnet, through its Tailscale proxy) read the skill, paired with the device flow, got its wake-signal token, wrote its script, called `whoami`, and its script's long-poll got 200 when a test event was published |
| Muse wakes by itself from a native hook | **Blocked by Muse** | Muse's own safety screen stopped the call that registers the hook ("a persistent hook that wakes an agent to read batches of texts and email"). Muse said it cannot get around the block from the chat, and Landline does not try to. So the last step (hook fires, Muse reads and acknowledges with no person involved) is not verified. A second try with a shorter two-message prompt in a new chat was stopped earlier, at the pairing call. Landline does not try further wordings against Muse's guard. The script and the tokens work when Muse runs them by hand |

## Additions of 2026-11-25 late night (FEEDBACK-5)

| Part | State | How it was tested |
|---|---|---|
| Standard Webhooks signer | Verified | Race tests against the standard's vector |
| Dots: MCP `events/list`, `events/subscribe`, `events/unsubscribe`, signed push | Built, tested locally | Race tests with real local HTTPS-style receivers: SSRF refusals, challenge, signature check, retry with the same id, pause. **Not tested with a real Dot** |
| Grok Bot: `agents add grokbot`, signed push | Built, tested locally | Race test with a real local receiver. **Not tested with a real Grok Bot** |
| Permissions endpoints and CLI | Built, tested with fixtures | Race tests; the dashboard step clicked through. No real `tccutil reset` and no real Settings open was run in tests |
| Landline.app permissions window (drag the icon, live check) | Built by the supervisor | Compiles; see the notarized build row |
| Deboarding receipt, full reset | Verified | Race tests with the real `codex`, `claude`, `gemini` programs on a redirected home; gates G7 and G1 |
| Dashboard: email mode table, agent permissions, storage, permissions step, Dots/Grok Bot kinds, clean-up dialogs | Verified | Playwright click-through, 0 console errors, light and dark, 1280 and 390 wide |
| First start: app and command at the same moment | Verified (bug fixed) | They made two different admin tokens. Now one process creates under a file lock. Trial: 6 commands at once on a fresh home, 4 rounds, tokens equal; the old build mismatched in 4 of 4 |
| Notarized build with all of the above | Verified | `app/build.sh --notarize` unattended: Accepted; `codesign --verify --deep --strict`, `stapler validate`, `spctl` ok; the notarized app started its service on a test home, reported the real Full Disk Access state, and reset cleanly |
| Tests | Verified | `go test -race -count=1 ./...`: 16 packages, 0 races. `scripts/e2e.sh`: 76 checks, all passed |
| Dashboard prompts for Dots, Grok Bot and Muse with a public address | Verified | Playwright on a test instance with a quick tunnel: all shown, 0 console errors |
| Dashboard: Start at login switch | Verified (2 bugs fixed) | Real launchd job on a test label, test home, port 47697, 16 checks. Before the fix: ON from a service started by hand left a job that failed to bind every 10 seconds; OFF under launchd stopped the service with no answer and left the file. Now: ON hands the port to the launchd job (answers again in under 25 s), OFF and ON under launchd keep the same process, `kill -9` recovery works |
| Dashboard: Automation (Messages) row | Verified (bug fixed) | Without Full Disk Access the permission database cannot be read, so the row stayed "Needs access" after macOS allowed the call. Now the last allowed real call is the proof until the database can be read. Headless click on a test instance: real `osascript` call, row shows Granted, toast shown, 0 console errors |
| Dashboard layout: 7-step onboarding (Permissions → Sources → Agents → Rules → iPhone → Keep awake → Updates), then Activity and Settings | Verified | Headless click-through + live verification across onboarding and steady-state tabs |
| Codex = the ChatGPT app: pinned thread "Landline inbox", wake through the app's own runtime | Verified | Real service, 2026-11-26: connect in 25 s (thread created, named, moved to the Pinned section, `whoami`, READY), test event acknowledged in 16 s. The wake runtime has Landline's tools only (the user's other MCP servers are not loaded, 18 features off): a shell request answered NO_SHELL. See `work/codex-app-thread/FINDINGS.md` |
| Codex wake while the ChatGPT app holds the thread (the app keeps a viewed thread loaded for up to 3 hours) | Built, not working yet | The notice goes into the thread's queue and the app runs it (seen: 3 queued turns ran). The app's turn used the ChatGPT connector, which does not know the batch, because the `landline` entry in `~/.codex/config.toml` (added at connect) loads only after a restart of the app. Not tested after a restart |
| Claude = a session with Remote Control that Landline keeps running in its own terminal | Verified | Real service: connect in 7 s, test events acknowledged in 12 s and 9 s, the process ended by hand came back after 6 s with the same session. Only `mcp__landline` and the skill file are allowed (`--strict-mcp-config`, `dontAsk`). The view inside the Claude app was not looked at |
| Gmail API setup from the dashboard (gcloud sign-in by Landline, new project, organization policy, billing link, console steps, sign-in names the mailbox, test mail) | Verified | Real service: project `<user-gcp-project>`, two mailboxes connected, a test mail received in 2 to 24 s and archived |
| Gmail API setup: organization policy denied (`orgpolicy.policies.create`) gives the exact grant command | Built | Found live 2026-12-12: an Owner of the Landline project who is also Organization Administrator could not set `iam.managed.allowedPolicyMembers` (only an organization-level `roles/orgpolicy.policyAdmin` gives it). The failed step now names the one `gcloud organizations add-iam-policy-binding` command, for the account itself when it holds an org IAM admin role, else for an administrator, with `--configuration landline`. Verified: `go test ./internal/gmailapi` (fake gcloud replaying the live errors) and a read-only live run of the fix text on the real org. Not run: the grant and the setup after it, which change the user's organization IAM |
| Gmail API setup: a saved Landline project that the signed-in gcloud account cannot open is replaced by a new one | Built | Found live 2026-12-13: a Workspace account made the project, the organization policy blocked Gmail, and the suggested fix (sign in with a personal Google account) still reused the saved project, which that account cannot open. Setup now checks the saved project with `gcloud projects describe`; on "does not have permission to access projects instance" or NOT_FOUND it creates a new project and stops reusing the OAuth client of the old one (a named `--project` is never replaced; other errors do not create a project). Verified: `go test -race ./internal/gmailapi` (fake gcloud replaying the live error) and a read-only live `gcloud projects describe` showing that error text. Not run: a full setup with a personal account, which needs the user's sign-in |
| Source tests: iMessage send to yourself, WhatsApp send to yourself (phone receipt), Gmail test mail | Verified | Real service, each with a real message |
| WhatsApp history import after a link | Built | WhatsApp sends the history only at a new link; the link on this Mac is older than the change |
| Group chats: one switch for each iMessage and WhatsApp group (a muted group wakes nobody) | Built | List verified on the real service (8 iMessage groups from the Messages database, 139 WhatsApp groups). A real message into a muted group was not seen |
| Public address test (`POST /v1/ingress/test`) | Verified | Tailscale Funnel address: Landline answers; dashboard and admin API 404 from outside; a tool call with no sign-in gets 401 |
| MCP clients and wake | Measured | No client declares `sampling` (Claude Code: elicitation, roots; ChatGPT: experimental, extensions). An MCP server cannot start a model turn in them: a connector has no wake |
| Not covered | Open | WhatsApp logout with a paired phone; stopping a real Funnel from reset; dashboard IMAP sign-in with Google (built; a test needs a Google OAuth client file and the Google sign-in) |

## Programmatic install into agent programs

| Program | State | How it was tested |
|---|---|---|
| Codex, Claude Code, Gemini CLI: MCP entry by the program's own `mcp add`, three-file skill, undo | Verified with redirected config folders | All three real CLIs listed the entry; Claude Code reported it connected; a client call through the installed command worked; reset left 0 entries and 0 skill folders; the real config files did not change. Not yet run on the real configs |

## Platform

| Part | State | How it was tested |
|---|---|---|
| OAuth server: dynamic registration, client ID metadata documents, PKCE, single-use codes, refresh rotation, scopes, device flow | Verified | 21 checks by a real client flow; ChatGPT used the metadata-document path |
| Consent on the Mac | Verified | The real dialog opened with no test setting. It showed the agent name, the scopes and the same code the agent got. A click on Allow issued the token; a click on Deny returned `access_denied` |
| Scopes per tool; tools outside the grant are not listed | Verified | |
| Sends: off by default, approve-on-Mac, rate limit, idempotent ledger, uncertain state | Verified for iMessage | Refused when off; one message for two calls with the same key |
| What wakes an agent: only the single Primary Inbox agent wakes automatically for incoming messages (except the user's own activity and group chats filtered by mode: `All`, `Mentions & replies`, `Muted`). Optional decision model uses 3-state email rules (`Send`, `Skip`, `Skip + Archive`) | Verified | Updated for single Primary Inbox routing (`POST /v1/inbox`) and 3-state gate rules |
| Mention in a group → people; strangers; echo | Verified by events, strangers by code path | |
| Classifier gate | Verified | With a command, and with a real Anthropic call: small talk skipped, a real request woke. A failing classifier wakes |
| Tunnel: Cloudflare quick | Verified | Real tunnel; public address checked from outside |
| Tunnel: Tailscale Funnel | Verified | Real Funnel on a stable `ts.net` name: verified from outside, guard holds, 21 OAuth and MCP checks pass through it, pause works. When Funnel is off for a tailnet, Landline reports the exact admin link |
| Tunnel: Cloudflare named, ngrok | Built | Needs a domain or a reserved name |
| Outside-access guard | Verified through the tunnel | Dashboard and admin API answer 404 from outside; the admin token is refused from outside |
| Pause (kill switch) | Verified | 503 from outside, local still works; in CLI, dashboard and the app menu |
| Start at login (LaunchAgent) | Verified | Installed, running under launchd, removed by reset |
| Crash recovery | Verified | `kill -9` in the middle of a wake: launchd restarted the service in 1 second, the batch was delivered again and acknowledged, the stale tunnel process was replaced |
| Full Disk Access under launchd | Verified | Bundled `landline` binary is signed with `com.landline.app` + `AssociatedBundleIdentifiers` on `com.landline.serve.plist` so macOS TCC grants survive every automatic update |
| Dashboard | Verified | 7-step onboarding, Activity, Sources, Agents, iPhone, Rules, Permissions, Settings, pause/resume |
| Mac app | Verified | Developer ID signed & notarized builds via `.github/workflows/release.yml` and `app/build.sh --notarize`; in-app auto-updater checks every 3 hours + Mac wake + heartbeat |
| Reset | Verified | Service, LaunchAgent, Antigravity bridge, Keychain items, tunnel process and data folder removed |
| Telemetry | Verified | Minimal 10-field anonymous usage counts (no PII, no IP, opt-out via Settings / `landline telemetry off` / `DO_NOT_TRACK=1`) sent to `https://landline-telemetry.vercel.app` |
| macOS & iOS auto-updates | Verified | Signed & notarized GitHub Releases + `latest.json` (macOS 3h + wake auto-update) and automatic TestFlight distribution (`ios-release.yml`) |

## Found by real tests and fixed

1. The store has one SQLite connection; a query inside an open row loop stopped the whole service.
2. An empty success for `server/discover` made ChatGPT stop after one call. It must be "method not found".
3. Claude Code's `--allowedTools` takes a list and consumed the prompt; the prompt now goes on stdin.
4. A tunnel name that is seconds old is cached as "not found" by the Mac's resolver; verification now asks a public resolver.
5. A `kill -9` left the tunnel process running; the next start now stops it.
6. A LaunchAgent with a custom port lost the port; the plist now carries it.

## iPhone Voice Companion & `USER_PROMPT` Inbox Routing (2026-12-17)

| Part | State | How it was tested |
|---|---|---|
| Pairing (`POST /v1/voice/pair/start`, `/pair/complete`, QR + 6-digit single-use code, remote admin block) | Verified | `go test -race ./internal/api` + live iPhone 17 Pro Simulator pairing against isolated test daemon; reused code returns 401; remote admin endpoints return 404 |
| Live WebSocket streaming (`/v1/voice/stream` -> Deepgram Nova-3 with `keyterm` biasing) + multipart long audio (`/v1/voice/dispatch`) | Verified | Live Simulator button-press tests: 120 ms STT (319 ms total) on short prompt, 138 ms STT (320 ms total) after learning, 467 ms STT (676 ms total) on 62.6s 188-word prompt (`long_1.m4a`) |
| Default `USER_PROMPT` routing (`source="voice"`, `kind="user_prompt"`) to Landline Inbox across any harness | Verified | `go test -race ./internal/api` (Codex -> Claude Code inbox switch) + live Simulator test waking a real webhook-backed Claude inbox agent and switching to a second inbox harness |
| Automatic inbox transcription self-correction (`voice_learn` + `dispatch_id`) & inspect/reset loop | Verified | Live end-to-end: real inbox agent read `USER_PROMPT` batch, auto-fixed `"Kube control"` -> `"kubectl"` via `voice_learn(..., dispatch_id=...)` with zero manual edits, updated dispatch transcript + routed title, called `batch_ack`; next live button-press transcribed `"kubectl"` directly from raw audio via Deepgram `keyterm`; `Reset Learned` kept manual entries and `Reset All` cleared all entries |
| Active threads across apps (`GET /v1/voice/targets`, iOS `ActiveThreadsView`, Mac `iPhone` tab) | Verified | Live Simulator tap-through (light & dark, harness filter pills, thread selection updating target pill, `Settings` showing `AGENT` badge) + live Mac dashboard Chrome verification (0 console errors) |
| Native iOS app + Siri App Intents + Lock Screen / Control Center widgets (`ios/`) | Verified (Simulator) | Clean `xcodebuild` on iPhone 17 Pro iOS 26.5 Simulator with 0 errors and 0 warnings; physical iPhone install requires selecting your Apple Developer Team in Xcode |
| Dots wake notice in the Inbox (`wake_inbox`) for Gmail triggers that skip archived mail | Built | Found live: a ChatGPT Dots Gmail trigger never fired on archived, read wake notices (5 tries, 2+ min each), and fired on the same notice inserted with INBOX+UNREAD. `go test ./internal/gmailapi ./internal/emailwake ./internal/api -run 'InsertWake|InboxWake|WakeInbox|DotsSetupPrompt'` pass: labels and `X-Landline-Wake-Inbox` header only when asked, the Gmail source does not auto-archive such a notice, setup prompt wording. Not yet run live in Inbox mode (the live account used a two-account wake as a workaround). |

## Browser Gate (2026-12-27)

| Part | State | How it was tested |
|---|---|---|
| Opt-in config, remote auth guard (`/v1/voice/gate/*` Bearer only, `/v1/browser-gate/*` loopback only), TTL clamp (60s–900s), pause kill-switch, and cross-harness resume callback | Verified | `go test -race -count=1 ./...` (all packages green, 0 races), including `TestBrowserGateAuthSecurityAndLifecycle` verifying disabled-by-default block, unauthenticated 401, remote admin 404, paired-iPhone Bearer WebSocket streaming, immediate revoke/pause close, and `OnComplete` thread callback |
| Native Swift ScreenCaptureKit + CGEvent driver (`app/GateDriver/main.swift` -> `landline-gate-driver`, signed with `com.landline.app`) | Verified | Built universal binary via `zsh app/build.sh --adhoc`; verified `--check-permissions` (`screen_recording: true`, `accessibility: true`), live Retina cropped JPEG streaming, and macOS Passkey sheet capture |
| Native iOS `BrowserGateView`, Home verification banner, Settings toggle, and `landline://gate?id=<id>` deep link | Verified (Simulator) | Clean `xcodegen generate` + `xcodebuild` (0 errors); live iPhone 17 Simulator E2E against isolated daemon (`127.0.0.1:47692`): paired device, verified Home green `Puzzle Slider Check · Verify` banner, opened `landline://gate?id=<id>` streaming live puzzle CAPTCHA (`status: connected`), verified `Direct`/`Trackpad` + `Fit`/`Wide` controls, verified API revoke (`close_reason: revoked_by_owner`), and verified Settings → Browser Gate toggle |
| Bundled generic skill (`skills/browser-gate/SKILL.md`), CLI (`landline browser-gate`), and MCP tools (`browser_gate_open`, `browser_gate_status`, `browser_gate_close`) | Verified | Covered by `TestToolsListIsTheCanonicalSetAndOldNamesAreHidden`, CLI `browser-gate enable` against isolated daemon, and `./scripts/check-no-personal-data.sh --all` (0 matches) |
| Native Apple APNs push notifications (`POST /v1/voice/push-token`, `internal/push`, stateless relay `telemetry-server/api/v1/push.js`, `PushRegistrar.swift`) | Verified (Real iPhone) | `go test -race ./internal/push ./internal/api` (`TestIOSPushRegistrationAndBrowserGatePrefersIOSPushOverNtfy`) + live wired iPhone E2E: registered real APNs token (`push_ready: true`), delivered Browser Gate alerts via `ios_push` (skipping `ntfy`), opened live Puzzle Slider & 6-Digit PIN streams on real iPhone, verified immediate close on `Done` and cross-harness resume callback |

## What needs you

- **An app password** (or permission to create one) for the real email test.
- **Tailscale Funnel**: one click by a tailnet admin, at the link `landline ingress tailscale` prints.
- **A phone scan** for WhatsApp.
- **Apple Developer ID** for a signed binary, so Full Disk Access survives updates.
