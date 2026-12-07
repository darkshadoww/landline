# Landline spec and plan

**What is built and verified: [STATUS.md](./STATUS.md).** Working name: Landline. Written 2026-11-25 from the product discussion and from earlier single-Mac prototype setups. Items marked **(unverified)** need a test before we rely on them.

## 1. Goal

A Mac app that exposes a person's messages, contacts, call log and email to their personal AI agents, and wakes those agents when something new arrives. The user runs everything. We host no user data.

Out of scope for v1: placing calls, Apple Mail database, Windows or Linux, a cloud install, an App Store build.

## 2. Decisions (2026-11-25)

| # | Decision |
|---|---|
| Sources | iMessage, SMS, RCS, WhatsApp, contacts, call log, email. All in v1. |
| Form | First release: a CLI and daemon (`brew install landline`, `landline setup`), signed with a Developer ID so the Full Disk Access grant survives updates. Later: a Mac app as a thin wrapper around the same daemon, outside the App Store. Apple Developer account ($99 per year), organization enrollment. Release builds run in public CI with checksums and attestations. (Changed 2026-11-25.) |
| Interface | MCP server with OAuth, plus a REST API, plus skill files. One server serves all three. |
| Ingress | Tailscale, Cloudflare Tunnel and ngrok are all supported. Local-only mode needs none. |
| Events | One inbox thread per agent. A default triage skill handles each batch. The user and the agent can edit the instructions. |
| Filtering | Batching, login-code removal, group filters, and an optional classifier model the user configures. |
| Sends | Supported, as a separate scope per agent. |
| WhatsApp | Shipped, opt-in, with a ban warning. |
| Email | IMAP IDLE first. Guided Gmail API setup in the user's own GCP project second. |
| Calls | Notifications, call log reads and voicemail. No call placement. |
| Agent fit | We test each combination of interface and wake method on each product and ship the most native one. The tables in sections 5 and 6 are starting assumptions. |
| Platform | Mac only. |
| We host | App download, update feed, anonymous usage telemetry. |

## 2a. Principle: programmatic first, detect everything

This is a top-level rule for onboarding and for every later change (2026-11-25).

1. **Landline does the step itself when a programmatic way exists.** A CLI command, a config file, a local API, a deep link. The user is never asked to do something Landline can do.
2. **Landline detects before it asks.** It finds installed apps and CLIs, signed-in state, existing config, existing connectors, granted macOS permissions, running tunnels and reachable ports. Onboarding shows what it found and asks only for choices.
3. **A UI step is a fallback, and it is made as short as possible.** Landline opens the exact page, puts the value on the clipboard or in a deep link, tells the user the one action, and then verifies the result itself. It does not ask the user to confirm that they did it.
4. **When both ways exist, Landline takes the faster and more durable one**, and says which it chose.
5. **Every step verifies with a real call.** Config written is not the same as agent connected. Landline checks its own request log for the agent's first call.
6. **Every step can be undone by Landline**, with the same method that made it.

### What is programmatic today

Verified on this Mac unless marked. "Syncs to app" means the desktop app reads the same state as the CLI.

| Agent | Programmatic setup | Syncs to app | UI fallback | Faster way |
|---|---|---|---|---|
| Codex | `codex mcp add` or `-c mcp_servers=...`; `~/.codex/config.toml`; skills in `~/.agents/skills`; `codex mcp login` for OAuth | Yes by docs: CLI, IDE and desktop share the config. The ChatGPT Mac app has the Codex bundle ID (`com.openai.codex`). **To test** | Not needed | Programmatic |
| Claude Code | `claude mcp add` / `add-json`; `--mcp-config` per run; skills in `.claude/skills`; token in Keychain | CLI and Claude Code in the desktop app share `~/.claude.json` **(to test)** | Not needed | Programmatic |
| Claude desktop (chat) | Local servers in `~/Library/Application Support/Claude/claude_desktop_config.json` (`mcpServers`), or an `.mcpb` extension; `claude mcp add-from-claude-desktop` imports them | Local to the desktop app only. Does not reach claude.ai web or mobile | Account connector in Settings | Programmatic for desktop-only use |
| Claude.ai (web, mobile, cloud tasks) | None found. Connectors are account state in the cloud | — | Settings → Connectors → add custom connector, paste URL, approve OAuth. Browser automation is refused on these pages, so the user does it | UI only. One paste, about 1 minute |
| ChatGPT (web, mobile) | None found for custom MCP plugins. **To test: does a server in `~/.codex/config.toml` appear in ChatGPT plugins** | — | chatgpt.com/plugins → Add → Add custom MCP server → URL → OAuth | UI today. About 1 minute |
| Gemini CLI / Antigravity | `gemini mcp add`; `~/.gemini/config/mcp_config.json`; skills in `.agents/skills` | Antigravity app reads its own config **(to test)** | Not needed | Programmatic |
| Gemini app (web, mobile) | None found | — | `gemini.google.com/devmode` → Create new → URL → consent. Needs a paid personal plan in our test; not on the free work account | UI only. About 2 minutes, 4 consent screens |
| Grok | Grok Build CLI config **(not installed here, to test)** | Unknown | grok.com connector by URL **(not tested)** | Unknown |
| Muse | No config file. Setup is a message to the agent: Landline writes the message, and Muse configures itself (skill, hook, connector doc). Muse can read a Landline folder on the Mac through its device reader | Muse state is one account across web, app and phone | The credential must be typed by the user in Muse's hosted connect page | Message plus one paste |

### What Landline detects

- **Apps and CLIs:** bundle IDs in `/Applications` (`com.openai.codex`, `com.anthropic.claudefordesktop`, `com.google.GeminiMacOS`, `com.google.antigravity`, `com.meta.endo`, Grok), and `codex`, `claude`, `gemini` on the PATH.
- **Sign-in state:** each CLI's own status command or config, never a credential read.
- **Existing setup:** a Landline entry already in `config.toml`, `~/.claude.json`, `claude_desktop_config.json`, `mcp_config.json`; installed skills.
- **Sources:** Messages signed in and which account, WhatsApp pairing state, Full Disk Access and Automation grants (tested with a real read), Contacts access.
- **Ingress:** Tailscale installed and Funnel enabled, `cloudflared` and `ngrok` installed and authenticated, an existing stable hostname.
- **Plan limits it can see:** for example a Gemini account with no Developer Mode. Landline then offers the path that works (CLI or skill) and does not send the user to a page that will fail.

### Fallback rules

- If the programmatic way fails, Landline says what failed, tries the next method, and only then shows the UI step.
- A UI step that needs a secret typed into a vendor page is always the user's action. Landline never types it.
- A UI step that needs a paid plan or an admin is shown as a limit with the alternative, not as a task.
- Cloud-side state (claude.ai, ChatGPT, Gemini app) covers web and mobile in one step. Local config covers only that Mac. Onboarding does both when the user uses both.

## 2b. Product decisions of 2026-11-25 (evening)

These replace the matching parts of later sections where they differ. What is built and verified is in [STATUS.md](./STATUS.md).

### Email: two modes, one clear choice

| | IMAP with a Google sign-in (recommended) | Gmail API with Pub/Sub |
|---|---|---|
| Choose it when | You want the fast path. Gmail, Workspace, iCloud, Fastmail and other IMAP servers | You want Google's own change notices, safe auto-archive by label, or IMAP is off for the account |
| Speed | New mail in about 2 seconds (IMAP IDLE) | About 2 seconds (push or pull) |
| Needs a Google Cloud project | No (only an OAuth client file for a Google sign-in; other servers use an app password) | Yes. Landline can create it |
| Needs a public address | No | Only for push. Pull needs none |
| What you do | Pick the OAuth client file, or type an app password. Click Allow in the browser | Have `gcloud` signed in. Do two steps in the Google console (consent screen, Desktop OAuth client). Click Allow once |
| What Landline sets up | The sign-in (PKCE), the token in the Keychain, the live IDLE watcher, SMTP send with the same sign-in, token refresh, the cursor | The project if you ask, the APIs, the topic, Gmail's right to publish, one subscription for each mailbox and the rights on it, the push check of Google's signed token, the daily watch renewal, and the removal of the watch and subscriptions when the account is removed |

### Storage: 90 days by default

- The database keeps 90 days (`retention_days`; `0` keeps everything).
- A daily pass deletes old events that no unfinished batch needs, finished batches with their links, and finished sends. It never touches settings, cursors, agents, unfinished batches, or sends that are pending or uncertain.
- The file uses incremental vacuum, so freed space goes back to the disk without a long lock.

### Decision model: SEND or SKIP, and archive that cannot lose mail

- Every message that an agent may read goes into a wake batch. There are no categories with an action, and no presets. The user's own activity and a chat that the user turned off are saved only.
- The decision model reads a batch and answers SEND or SKIP. Three default prompts, with no personal names or addresses in them: `messages`, `email-personal`, `email-work`. The user edits them on the Rules page.
- Auto-archive is one switch for each mail prompt: skipped mail leaves the inbox. Mail that wakes the agent is never archived.
- **No email is ever deleted or put in the trash.** Archive removes the Inbox label only, keeps Unread as it is, checks the result, and writes a record. It skips mail in a thread the user answered and mail with attachments. It works in Gmail API mode.
- Landline has no keyword rules. Only a flag that a publisher set (`incident` or `urgent`) and a self-test skip the decision model.

### Permissions: toggles, in setup and in the dashboard

- For each source (texts, WhatsApp, email, contacts, calls) each agent has a Read toggle and, where it applies, a Send or Write toggle.
- One sensitive setting sits next to them: confirm on the Mac before a send (on by default).
- No scope names in the interface. The toggles map to scopes.

### Agent tools: a small set with one job each

- Session: `whoami`, `rules_read`, `learnings_add`.
- Inbox: `batches_pending`, `batch_read`, `batch_ack` (whole batch or one event), `events_since`.
- Messages: `messages_list` (recent conversations, or a search of the full history), `conversation_read` (one thread), `message_send`.
- People and calls: `contacts_find`, `contact_create` (own permission), `calls_recent` (with voicemail).
- Sends: `send_status` (can also revoke).
- Email: `email_search`, `email_read`, `email_send`.
- A tool is listed only when the agent may call it. Older names keep working but are not listed.

### Email for agents that have their own Gmail connector

- Email events and wakes are on for every agent. A vendor's Gmail connector cannot wake an agent; Landline can.
- For ChatGPT, Claude.ai, Claude Desktop, Gemini, Gemini CLI and Antigravity (agents that have their own native Gmail connector), Landline's own `email:read` and `email:send` are off by default. The wake carries `email:notify` metadata (sender, subject and time); the agent can then use its own Gmail tool, or the user can turn Landline's `email:read` and `email:send` on.
- For Codex and Claude Code (whose inbox threads Landline runs with Landline's tools only) and agents without a native Gmail connector (Muse, OpenClaw, Hermes, a webhook), `email:read` is on by default while `email:send` stays off by default.

### Release build

- `app/build.sh --notarize` signs the CLI and the app with the Developer ID (Hardened Runtime, timestamp), sends both to Apple, staples the ticket and checks Gatekeeper. The CLI inside and outside the app share one identifier, so one Full Disk Access grant covers both and survives updates.


## 2c. Wake for agents that can only wait: long-poll, signal token, tailnet-only address (2026-11-25 night)

Some agents (Muse) cannot receive a push but can run a small script on a timer. For them:

- `GET /v1/batches/wait?timeout=50` holds the request until a batch is pending for the agent. Timeout 1 to 55 seconds, default 50. Answers: `200 {"pending":true,"count":N}` at once when something waits or the moment it arrives; `204` at the timeout; `503` while Landline is paused. The answer never has ids, senders or text.
- It accepts the agent token (`events:read`) or a **wake-signal token** (`lls_…`). `POST /v1/signal-token` with the agent token makes one and ends the earlier one. The signal token opens only this one path. A script can hold it in a plain file: a thief learns "something waits" and nothing more. To read a batch the agent still needs its real token.
- `landline ingress tailscale --private` uses `tailscale serve`: HTTPS inside the user's tailnet only, nothing on the public internet. `ingress off` and `reset` remove it. The outside-request guard still applies (agent paths only).
- `landline agents add muse` prints two messages. Message 1: read the skill, pair by device flow, get the signal token, save and test the waiting script (`source "$HATCH_HOOK_RUNTIME"`, `wake` on 200, `silent` otherwise; inside a tailnet Muse must call through `--proxy "${HTTPS_PROXY%:*}:3130"`). Message 2: the user asks Muse in plain words to register the hook (`~/hooks/definitions/landline.json`, poll 60 s, script timeout 90 s; Muse limits: poll at least 5 s, timeout at most 600 s).
- Measured live: the long-poll answered in the same millisecond the batch became pending. The delay a user sees is the batching quiet time, not the wake.
- Limit found live: Muse's own safety screen stopped the hook registration, and on a second try the pairing call. Landline does not try to get around that. Without the hook, Muse reads batches when the user asks.


## 2d. Push for Dots and Grok Bot, permissions first, complete removal (2026-11-25 night)

**Standard Webhooks.** One signer (`internal/webhook/standard.go`): headers `webhook-id`, `webhook-timestamp`, `webhook-signature` = `v1,` + base64 HMAC-SHA256 over `<id>.<timestamp>.<body>` with the decoded `whsec_` secret. A retry keeps the same `webhook-id`.

**OpenAI Dots (MCP events).** Only when the client negotiates protocol `2026-07-28`, `initialize` shows `capabilities.events`; older clients see no change. `events/list` describes `landline.batch_ready` (filters: source, bucket). `events/subscribe` takes a public https callback (checked at connect time against private addresses), sends a challenge that the callback must echo, and stores the secret in the Keychain. `events/unsubscribe` removes it. When a batch waits for the agent, Landline posts a signed message with batch id and count only, never message text. Pause stops pushes. `landline agents add dots` prints the setup prompt.

**xAI Grok Bot.** `landline agents add grokbot --webhook-url <url> --secret-file <file>`: a webhook agent that signs with Standard Webhooks, plus a setup prompt. It works on a public address or on the tailnet-only address.

**Permissions first.** Setup starts with one Permissions step, before any source is read: Full Disk Access (texts, calls, voicemail), Contacts, Automation (only for sending), start at login, and a warning when the app is not in Applications. `GET /v1/permissions` reports status without causing a macOS prompt. `POST /v1/permissions/open` opens the Settings pane. `POST /v1/permissions/reset` runs `tccutil reset` for Landline's own two bundle ids only. Landline.app has a native window with a draggable app icon for the Full Disk Access list and checks every 2 seconds.

**Complete removal.** `landline agents remove <id>` and `DELETE /v1/agents/<id>` return a receipt: `automated_steps` (tokens of every kind revoked, event subscriptions dropped, the MCP entry removed with the program's own command or by exact key, the skill removed, then a check that zero entries remain), `manual_links` (the settings page of a web connector) and `cleanup_prompt` (for Muse, Dots, Grok Bot). An entry that Landline did not write stays, and the receipt says so. `landline reset` and `POST /v1/reset {"confirm":"reset"}` do this for every agent, then stop the Gmail watch and delete its subscriptions, log out WhatsApp when paired, stop the tunnel, remove the start-at-login job (only its own), the Keychain items and the data folder, and name the Google page where the user revokes access.

**Storage.** Events older than the retention time (default 90 days, `landline retention --days N`, 0 keeps all) are pruned daily. Skipped mail can be archived (the auto-archive switch on the Rules page); archive only removes the Inbox label.

## 2e. Product and UX decisions of 2026-12-03

Locked product decisions (2026-12-03). These supersede earlier choices where they differ; implementation and verification status is tracked in [AUDIT-STATUS.md](./AUDIT-STATUS.md).

1. **Email recommendation:** Gmail API is the recommended email mode across `README.md`, `docs/SPEC.md`, and the Web UI. IMAP remains available for iCloud, Fastmail, other IMAP servers, and fallback setups without Google Cloud.
2. **OAuth public pages:** Host `docs/app/` directly from this repository (GitHub Pages) instead of linking to an external personal repository URL.
3. **Inbox thread model:** One single inbox thread per agent handles all events. Work and personal rules stay scoped by account inside `INSTRUCTIONS.md` and per-mailbox gate presets.
4. **Decision-model providers:** Expose Anthropic and OpenAI in the Rules UI alongside Jev, Gemini Decisions, and Clef (plus custom local commands).
5. **Email rule actions:** Use three states per mail rule: **Send** (wake the agent), **Skip** (do not wake; keep in inbox), and **Skip + Archive** (do not wake; remove only the `INBOX` label and preserve `UNREAD`, Gmail API only; never deletes or trashes mail).
6. **Navigation and Debug:** Hide Debug during onboarding, and move `Health`, `Storage`, `Logs`, and `Reset` into a top-right `Settings` menu.
7. **Mac app Permissions flow:** Use the native Mac window for Full Disk Access, Contacts, and Start at Login; auto-skip Web Tab 1 inside `Landline.app` when Full Disk Access and Contacts are already granted; request `Automation (Messages)` only just-in-time when the user enables `Texts: Send` in Agents.
8. **Agents and Public Address:** Show detected local agents first, standard web and desktop apps second, collapse experimental/custom agents (`Webhook`, `Local MCP`, `Muse`, `OpenAI Dots`, `Grok Bot`) under `More`, and hide `Public Address` until a cloud agent or Workspace Gmail Push needs it.
9. **Group Chats:** Move Group Chats into a collapsed `Manage` view (defaulting to active 30-day groups) with three modes: `All`, `Mentions & replies`, and `Muted`.
10. **Rules precedence:** Always let Landline `Mode` (`Notify only` / `Assist`) override proactive rules in global `AGENTS.md` or `CLAUDE.md`, while keeping global files for writing style and personal context.

## 3. Architecture

```
Landline.app (Swift menu-bar shell: onboarding, permissions, consent prompts, status)
  └── landlined (core daemon, one binary, started at login)
        ├── sources/      imessage, whatsapp, contacts, calls, email
        ├── store/        SQLite: events, batches, cursors, grants, send ledger
        ├── pipeline/     normalize → dedupe → filter → batch → classify
        ├── api/          REST /v1, MCP /mcp, OAuth /oauth, health
        ├── delivery/     signed webhook POST, per-agent wake adapters
        ├── ingress/      tailscale | cloudflared | ngrok supervisors
        └── agents/       per-agent installers and skill templates
```

Recommended stack: a Go daemon and a thin Swift shell. The WhatsApp client library (whatsmeow) is Go, a single static binary is simple to sign, and the existing bridge already works in Go. The current Python gateway and Bun iMessage reader are the reference behavior to port. **Open decision.**

The app bundle is the single identity for macOS permissions. All database reads happen in a process that inherits the app's Full Disk Access grant. We learned this from an earlier macOS launcher app: a permission granted to a script path or an ad-hoc signature does not survive updates.

## 4. Sources

| Source | Read | Event trigger | Send | macOS permission |
|---|---|---|---|---|
| iMessage, SMS, RCS | `~/Library/Messages/chat.db`, read-only | kqueue on the WAL file, then read rows after the saved cursor | AppleScript to Messages | Full Disk Access; Automation for sends |
| Contacts | Contacts framework | Change notification | Contacts framework (create only) | Contacts |
| Call log | `~/Library/Application Support/CallHistoryDB/CallHistory.storedata`, read-only | kqueue on the WAL file | None | Full Disk Access |
| WhatsApp | whatsmeow linked device, local SQLite store | Live callbacks into a durable outbox | whatsmeow | None |
| Email (IMAP) | IMAP fetch | IMAP IDLE | SMTP | None |
| Email (Gmail API) | Gmail REST | Pub/Sub | Gmail REST | None |

Lessons from the current setup that the implementation must keep:

- **Messages.** Directory watchers miss WAL writes. Watch the WAL file with kqueue, re-register after rotation, and reconcile from the cursor each time. A fresh install starts at the current row. Self-sent messages create two rows. Edits that create no new row are not events.
- **WhatsApp.** Only one paired client may run. A phone number and its `@lid` are different identifiers; resolve the current mapping before each send. Linked devices drop after about two weeks with the phone offline. "Accepted by the server" is not "delivered".
- **Call log.** iPhone calls reach the Mac database through iCloud sync, with a delay. **(unverified: delay and coverage for carrier calls.)**
- **Voicemail.** In scope: a new-voicemail event, the caller, and the transcript or audio. The route on a Mac is not known yet. **(unverified: iPhone voicemail does not appear to sync to a Mac database. Candidates to test: carrier voicemail-to-text messages in `chat.db`, iPhone Mirroring, an iPhone backup.)**
- **Contacts.** Used to resolve names for every other source. Phone numbers are normalized to E.164.
- **Sends.** Every send carries an idempotency key. The ledger records pending, accepted, delivered or uncertain. An uncertain send blocks a retry until it is reconciled against the source history.

## 5. Agent interface

### 5.1 Why MCP, REST and a skill

The agents split into two groups, and neither interface covers both.

- **Chat apps with a connector setting** (ChatGPT, Claude, Gemini app, Grok). Their only route to an outside tool is a remote MCP server. They do not run code that could call a REST API with a key, and a skill file alone gives them nothing to call.
- **Agents with a shell or a VM** (Codex, Claude Code, Muse, OpenClaw, Hermes). They can call REST with curl, and a skill file teaches them how. Our Muse integration works this way today: Muse runs a helper script against our endpoint. Most of these also accept MCP.

So the daemon serves both from the same handlers. `/mcp` and `/v1` share auth, scopes and limits. The skill file documents whichever the agent can use.

| Agent | Interface we use | Verified |
|---|---|---|
| ChatGPT | Remote MCP, OAuth | Docs |
| Claude.ai | Remote MCP, OAuth | Docs |
| Grok (grok.com) | Remote MCP by URL | Docs; auth types **(unverified)** |
| Gemini app | Remote MCP in Developer Mode | Docs; eligible plans **(unverified)** |
| Muse | REST plus skill in its VM | Our own use, for MCP-over-HTTP by script; a native MCP setting **(unverified)** |
| Codex | Local MCP plus skill | Docs and our own use |
| Claude Code | Local MCP plus skill | Docs and our own use |
| Antigravity / Gemini CLI, Grok Build | Local MCP | Docs |
| OpenClaw, Hermes | Local MCP or REST | Docs |

### 5.2 Tools

Kept small so that any model can use them.

- `events_since(cursor, sources?)`, `read_batch(batch_id)`, `ack(batch_id, outcome)`
- `messages_search(query, person?, source?, since?)`, `conversation_read(id, limit, before?)`
- `contacts_search(query)`, `contact_get(id)`
- `calls_recent(since?, direction?)`
- `email_search(query)`, `email_read(id)`
- `message_send(to, text, source, idempotency_key)`, `email_send(...)`, `send_status(id)`
- `whoami()`: the accounts behind each source, the scopes this agent holds, source health

### 5.3 OAuth

The agent signs in to the user's own Landline. The daemon is the OAuth 2.1 authorization server. There is no third-party identity provider and no account with us.

1. The user pastes the Landline URL into the agent's connector setting.
2. The agent registers itself (dynamic client registration or a client ID metadata document) and opens the authorize URL.
3. The Landline app shows a native prompt on the Mac: which agent, which scopes. The user approves there. A browser page alone is not enough, so a stolen URL cannot be approved remotely.
4. The agent receives a short-lived access token and a rotating refresh token.

Scopes: `messages:read`, `messages:send`, `whatsapp:read`, `whatsapp:send`, `contacts:read`, `contacts:write`, `calls:read`, `email:read`, `email:send`, `events:read`. A refresh never widens scopes. Each tool checks its own scope.

Local agents skip the browser. The app writes a per-agent token straight into that agent's own credential store (Keychain or the agent's config file) at setup.

### 5.4 Where each credential is stored

| Side | Location |
|---|---|
| Landline signing key, source credentials (IMAP password, WhatsApp session, tunnel tokens) | macOS Keychain |
| Grants and token hashes | SQLite in the app's data folder, mode 600 |
| ChatGPT, Claude.ai, Gemini app, Grok tokens | The vendor's cloud |
| Codex, Claude Code, Gemini CLI, Grok Build tokens | Local keyring or the agent's config file |
| Muse | Its VM credential store **(unverified)**. Fallback from our setup: the Mac keeps the refresh token and Muse reads a fresh access token for each call. |

No token is ever written into a skill file, a README or a chat.

## 6. Events and wake

### 6.1 MCP does not deliver webhooks

MCP is request and response: the agent asks, Landline answers. The cloud chat apps hold no open session and do not start a turn when a server sends a notification. So event delivery is a separate path. MCP is how the woken agent reads the batch.

### 6.2 Pipeline

1. **Capture.** A source emits an event. It is saved before anything else happens.
2. **Dedupe.** Stable event IDs. A repeat is ignored.
3. **Rule filter.** Drop login codes, reactions, receipts and old backfill. Apply per-group rules (mention or reply only). Rules are user-editable.
4. **Batch.** Per conversation: 20 seconds quiet, 60 seconds maximum wait, 20 events. These are the values we run today.
5. **Classify (optional).** A model decides wake or skip. The user supplies a key for a provider, or a local model, and can edit the prompt. A classifier failure wakes the agent; it never drops a batch.
6. **Deliver.** One delivery record per connected agent. Retries never create a second batch.

### 6.3 Delivery

Base layer: a signed HTTP POST to any URL the user sets. The payload holds metadata and a batch ID, not message text. The receiver fetches the content with its token.

On top of that, one wake adapter per agent. Each adapter wakes a single **inbox thread** that Landline creates at setup and seeds with the triage skill.

| Agent | Wake mechanism | Status |
|---|---|---|
| Codex | Built: `codex exec resume <thread>` with a per-run MCP override. (Our hand-built setup uses `codex queue --thread` plus a private app-server.) | Verified. Desktop holds a writer lock on an open thread; the adapter reports it and retries. |
| Claude Code | Built: `claude -p --resume` | Verified. Channels not tested |
| Claude.ai | Cloud routine `/fire` API, 30 per hour | Docs **(unverified in our setup)** |
| OpenClaw | `/hooks/agent` | Docs |
| ChatGPT, Gemini, Grok, Muse | No inbound trigger exists. A scheduled task in the agent calls `events_since`. | Docs |

Ideas to prototype for the agents with no trigger, all **(unverified)**:

- Muse answers on WhatsApp. Landline could message the user's Muse chat to wake it.
- ChatGPT and Grok have email triggers. Landline could send a digest email that fires the trigger.

### 6.4 Triage skill

Landline installs a default skill, `landline-inbox`, with three files the user owns:

- `SKILL.md`: how to read a batch, how to ack, how to send safely. Managed by Landline.
- `INSTRUCTIONS.md`: what the user cares about. Defaults: remind about unanswered personal messages, record accepted appointments, stay quiet on promotions and finished conversations, never send without a matching instruction.
- `LEARNINGS.md`: the agent appends what it learned about the user's preferences.

Every batch must end in an `ack` with an outcome (`no_action`, `notified`, `replied`, `calendar`, `routed`). A delivered batch with no ack after 15 minutes shows as stalled in the app.

## 7. Agent setup

The app does the full setup where the agent has local config, and reduces the rest to one paste.

| Agent | What the app does | What the user does |
|---|---|---|
| Codex, Claude Code, Antigravity, Grok Build | Writes the MCP entry, stores the token, installs the skill, creates the inbox thread | Nothing |
| Claude.ai, ChatGPT, Gemini, Grok | Starts the tunnel, shows the connector URL, opens the agent's settings page | Pastes the URL and approves the consent prompt on the Mac |
| Muse | Shows a setup message to paste into Muse; it contains the URL and skill, never a token | Pastes it and approves the consent prompt |

The app cannot click inside a vendor's settings page. Browser automation for that step is out of scope for v1.

## 8. Ingress

Local-only is the default. A tunnel is needed only for cloud agents and for the Gmail API push path.

| Provider | User needs | Notes |
|---|---|---|
| Tailscale Funnel | Tailscale account | Free, `ts.net` name, no access control at the edge |
| Cloudflare Tunnel | Cloudflare account and a domain | Free, stable, optional Access rules |
| ngrok | ngrok account | Free tier is 20k requests per month; a stable setup costs $10 to $20 per month. Turn off local inspection and cloud Full Capture. Clients send `ngrok-skip-browser-warning`. |

The daemon supervises the tunnel process, checks the Host header, rejects browser origins and rate-limits unauthenticated requests. Only `/mcp`, `/v1`, `/oauth` and exact webhook paths are reachable from outside.

## 9. Security model

- Loopback bind. The tunnel is the only public path.
- OAuth grants per agent, scoped, revocable in the app. No shared bearer. Our current single token that unlocks everything, stored in a readable file, is the mistake this design removes.
- Consent happens in the native app.
- Inbound webhooks (Pub/Sub) are verified per source and never accept an agent token.
- No request or response bodies in logs. Access logs hold metadata only.
- Sends are rate-limited per agent and recorded in an audit view.
- Incoming content is data. The skill states this, and send tools never act on text found inside a message.
- A kill switch in the menu bar stops all external access at once.

## 10. The app

- **First run.** Pick sources, grant permissions with a guided screen per permission, pick agents, pick ingress. Each step verifies itself with a real read before it shows a green check.
- **Startup.** Registered as a login item (`SMAppService`). The daemon restarts on crash. After a reboot the user must log in; FileVault blocks an unattended start. The app says so plainly.
- **Updates.** Sparkle with a signed feed that we host. Updates keep the same signing identity so permissions persist.
- **Status.** Per-source health, last event time, stalled batches, per-agent last wake, token expiry warnings.
- **Telemetry.** Anonymous counts only: app version, enabled source types, connected agent types, event and error counts. No content, no names, no phone numbers, no stable identifier. A toggle sits on the first-run screen. **Open decision: on by default or opt-in.**

## 11. Email

### IMAP IDLE (first)

- **Capabilities.** Full message content, attachments, search, flags, move and archive. Sending uses SMTP. For Gmail, the IMAP extensions give thread IDs, labels and Gmail search syntax.
- **Limits.** IDLE watches one folder per connection, so we watch the inbox. Servers end an IDLE after about 29 minutes; the client re-issues it. A dropped connection is recovered by a UID comparison at reconnect, so no mail is missed.
- **Setup.** The user enters the address and an app password. Gmail app passwords need 2-step verification, and a Workspace admin can disable them. The password goes to the Keychain.
- **Batching.** Same pipeline as every other source.

### Gmail API in the user's own project (second)

For users who want native Gmail features or cannot use app passwords. The app runs the setup we did by hand:

1. The user creates a GCP project and signs in to `gcloud`.
2. A script enables the Gmail and Pub/Sub APIs, creates the topic, grants `gmail-api-push@system.gserviceaccount.com` publish rights, and creates the subscription.
3. The user creates the OAuth consent screen and a desktop client in the console. This step has no API.
4. The app runs the OAuth flow, stores the refresh token in the Keychain, calls `users.watch`, and renews it daily.

Known constraints: a watch expires in 7 days. Notifications carry only a history ID, so the worker keeps a cursor and calls `history.list`. A consent screen left in testing mode expires refresh tokens after 7 days, so the user must publish it. **(unverified for a single-user app in 2026.)** Pub/Sub pull over an outbound stream would remove the need for a tunnel; test it against push.

## 12. What we host

- The notarized app download and the Sparkle update feed.
- A telemetry endpoint for the anonymous counts.
- Docs.

No relay, no OAuth broker, no user accounts.

## 13. Plan

| Milestone | Contents | Done when |
|---|---|---|
| M0 Foundation | Repo, daemon skeleton, event store, signing and notarization pipeline | A signed build holds a Full Disk Access grant across an update |
| M1 Local sources | iMessage, SMS, contacts, call log; REST and MCP on localhost; rule filter and batching | Codex and Claude Code read and search all four sources |
| M2 Wake | Inbox thread, triage skill, Codex and Claude Code adapters, signed webhook POST | A real text wakes each agent and ends in an ack |
| M3 CLI release | `landline setup` guided onboarding, permission checks, LaunchAgent install, Homebrew tap, signed CI builds | A new user finishes setup from the terminal |
| M4 Cloud agents | OAuth server, native consent, three tunnel providers, ChatGPT, Claude.ai, Grok and Gemini connectors, scheduled-poll fallback | Each agent reads data through its own grant |
| M5 WhatsApp and email | whatsmeow source with pairing UI, IMAP IDLE, then guided Gmail API setup | Events and reads work for both |
| M6 Sends and classifier | Send scopes, idempotent ledger, audit view, optional classifier | A send survives a retry with no duplicate |
| M7 Mac app | Onboarding screens, native consent prompt, menu-bar status, Sparkle updates | A new user finishes setup without the terminal |
| M8 Muse and trigger bridges | Muse setup message, WhatsApp and email trigger prototypes, telemetry | Muse handles a batch end to end |

## 14. Open items

00. Programmatic-setup tests: Codex config → ChatGPT app and plugins; Claude Code config → desktop app; Antigravity config; Grok Build CLI.
0. Test matrix: for each product (ChatGPT, Claude, Codex, Gemini, Grok, Muse), test MCP, REST plus skill, and each wake method, and record which works natively. This replaces the assumed tables.
1. License (MIT assumed). Name is Landline.
2. Daemon language (Go recommended).
3. Telemetry default.
4. Plan requirements for custom MCP in ChatGPT and Gemini, and whether write tools need a business plan in ChatGPT.
5. Grok connector auth types.
6. Muse: native MCP support, credential storage, any inbound trigger.
7. Apple's announced Full Disk Access changes (October 2026, no date).
8. Whether a personal WhatsApp number has any official API route. Today it does not appear to.
