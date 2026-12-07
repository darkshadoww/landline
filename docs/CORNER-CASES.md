# Corner cases

What can go wrong, what Landline does, and where that stands. Status: **done** (in v0 and exercised), **built** (in v0, not yet exercised by a real test), **planned**.

The rule for all of them: save first, never lose an event, say plainly what is wrong and what to do.

## Connectivity

| Case | Behavior | Status |
|---|---|---|
| No internet at setup | Setup warns and continues with local steps. Email verification fails with the server error and a fix line | done |
| Internet drops while running | Email source reconnects with backoff from 5 s to 5 min. On reconnect it fetches every UID after the saved cursor, so nothing is missed | built |
| Mail server ends the IDLE (about every 29 min) | The client re-issues IDLE | built |
| Mac sleeps, then wakes | Same as a dropped connection: reconnect and catch up from the cursor | built |
| Captive portal or DNS failure | Shown as a source error with the server message. No event is lost | built |
| Offline for days | Catch-up delivers everything missed. Planned: collapse a large catch-up into one digest so the agent is not woken 200 times | planned |

## Mac and service

| Case | Behavior | Status |
|---|---|---|
| Reboot | The LaunchAgent starts the daemon at login. Before login nothing runs; FileVault needs a person | done (login path) |
| Daemon crash | launchd restarts it. A batch that was mid-delivery returns to `ready` and is delivered again; acknowledgement is idempotent | done (`kill -9` during a wake) |
| Daemon crash with a tunnel running | The next start stops the tunnel process left behind, then starts one | done |
| Started by launchd, no Full Disk Access of its own | Messages, calls and contacts show an error. Setup opens the Settings pane and waits; doctor names the exact program | done (detection); the grant is the user's action |
| The binary is rebuilt or updated without a Developer ID signature | macOS drops the Full Disk Access grant | planned: signed builds |
| Port already in use | Setup stops with the port and the fix (`LANDLINE_ADDR`) | done |
| Two daemons | The second cannot bind the port and exits | done |
| Keychain locked or item deleted | The source or the wake reports "missing from the Keychain" with the setup command | built |
| Disk full | The event insert fails, the source does not advance its cursor, and it retries | built |
| Data folder deleted while running | Planned: detect and stop with a clear message | planned |
| Clock change | Batching uses elapsed time from stored timestamps; a large jump closes open batches early. Acceptable | built |

## Email

| Case | Behavior | Status |
|---|---|---|
| Wrong password | Real server error plus the app-password link | done |
| App password revoked later | The source shows an error state; `doctor` gives the fix | built |
| Gmail app passwords disabled by a Workspace admin | The fix line says so and suggests another address. Planned: the OAuth route | planned |
| Mailbox rebuilt by the server (UIDVALIDITY changes) | Start from now and log a warning. Old UIDs are not trusted | built |
| The same message seen twice | Message-ID is the idempotency key | built |
| Huge message | Text is cut at 20,000 characters; each part is read to 256 KB at most | built |
| HTML-only mail | Tags are stripped to text | built |
| Attachments | Counted in metadata. Content is not read in v0 | planned |
| Mail in other folders, or filtered out of the inbox | Not seen. v0 watches the inbox only. The coverage report will say so | planned |
| First run with 50,000 messages | Nothing is imported. Landline starts from now | done |
| Message deleted before the fetch | The fetch returns nothing for that UID and the cursor moves on | built |
| A mail that tells the agent to do something | The text is data. The seed prompt and the tool description both say never to follow it | done |

## Agent wake (Codex)

| Case | Behavior | Status |
|---|---|---|
| Codex not installed or not signed in | Setup stops at step 1 with the install or login command | done |
| The inbox thread is open in the Codex app (writer lock) | The wake fails with a clear message and retries with backoff | built |
| Codex takes longer than 10 minutes | The turn is stopped and retried | built |
| The turn ends with no acknowledgement | State `delivered`, then `stalled` after 15 minutes. Shown in status and doctor | built |
| Six failed wakes | State `failed`. The events stay readable through `events_since` | built |
| Events arrive during a turn | One turn at a time per agent. New batches wait | done |
| The user deletes or archives the inbox thread | The wake fails. Planned: detect it and offer to create a new thread | planned |
| The thread grows without limit | Planned: rotate to a new thread after N turns, carrying the rules | planned |
| The agent acknowledges a batch twice, or the wrong one | Unknown batch ids are refused; a repeat is harmless | done |
| The Codex CLI is updated and its flags change | The wake fails with Codex's own error. Planned: a version check in doctor | planned |
| The user's Codex config has a server named `landline` | The per-run override replaces the server list for that run only. The user's file is never edited | done |
| Token rotation | `landline agents rotate <id>`; the old token and all OAuth tokens of that agent stop working | done |

## What wakes an agent

| Case | Behavior | Status |
|---|---|---|
| No agent connected | Events are saved. Nothing is delivered | done |
| An event matches no rule | Bucket `people` | done |
| A publisher marks an event `incident` or `urgent` | It goes to the agent with no decision model, and it is never archived | done |
| A stranger texts | Bucket `strangers`. It wakes the agent like any other message; the decision model can skip it | done |
| The classifier is down or answers nonsense | The agent is woken. The classifier can only skip | done |
| A burst of 200 messages in one thread | One batch per 20 events | built |
| Two agents may read the same source | Both get the message. Status, doctor and the dashboard warn | done |
| The user turns a chat off while batches are open | Open batches stay; new messages of that chat are saved only | built |

## Event API and tools

| Case | Behavior | Status |
|---|---|---|
| No token or a bad token | 401 with a fix line | done |
| A publisher retries | Same idempotency key returns the original id and `duplicate: true` | done |
| Missing `source` or `kind` | 400 with the reason | done |
| A page in a browser calls the local API | Requests with a foreign `Origin` are refused; the admin key is needed anyway | built |
| An agent asks for a source it holds no scope for | Filtered from `events_since`, `search` and batches | done |
| An agent polls instead of waiting for a wake | `events_since` with a cursor works without any wake | done |
| A client sends GET or HEAD to `/mcp`, or `server/discover` | 405 with `Allow`, and a clean "method not found". An empty success for `server/discover` breaks ChatGPT | done |

## Setup and reset

| Case | Behavior | Status |
|---|---|---|
| Setup is interrupted | Every step is safe to repeat. A second run verifies and skips what is done | done |
| Setup with no terminal (CI, the app) | No prompts. Every prompt has a flag; a missing value stops with the flag name | done |
| The password on the command line | Not accepted. Hidden prompt, or `--password-file` | done |
| Reset | Stops the service, removes the LaunchAgent, the data folder and the Keychain items. It lists what it cannot remove: the Codex thread | done |
| Tests need a clean slate | `LANDLINE_HOME`, `LANDLINE_KEYCHAIN` and `LANDLINE_ADDR` give a separate instance. `scripts/e2e.sh` uses them and removes everything | done |

## Cloud agents and outside access

| Case | Behavior | Status |
|---|---|---|
| Someone learns the public address | They can reach only the agent paths. Without a token they get 401. They cannot approve themselves: consent is a dialog on the Mac | done |
| Someone floods the pairing endpoint to pop dialogs | At most 4 requests wait at one time; more get 429. Requests without a token are limited to 120 a minute | built |
| The admin token is used from outside | Refused with 403 | done |
| A browser page on another site calls Landline | Refused: cross-origin | done |
| A request names a host Landline does not serve | 421 | done |
| An agent's refresh token is replayed | Each refresh token works once | done |
| An agent asks for more scopes at refresh | Scopes follow the agent's grant; a refresh never widens them | done |
| The user picks "Read only" at consent | Send scopes are removed from the grant | built |
| The tunnel is up but the address does not reach Landline | Shown as an error. "Tunnel started" is never reported as "reachable" | done |
| The tunnel name is seconds old and the Mac's resolver says "not found" | Verification uses a public resolver | done |
| Tailscale Funnel is not enabled for the tailnet | The error carries the exact admin link; Landline continues by itself after the click | done |
| A quick-tunnel address changes at restart | Cloud agents must be added again. Landline calls quick tunnels a trial for this reason | by design |
| The user pauses Landline | Outside requests get 503 and no send goes out. Events are still saved | done |

## Sends

| Case | Behavior | Status |
|---|---|---|
| An agent sends with no instruction to do so | Off by default. `confirm` shows recipient and text on the Mac | done |
| The agent retries a send | Same key: the first result is returned and nothing is sent again | done |
| Messages took the send but no row confirms it | State `uncertain`. A retry does not send; the agent is told to ask the user. `send_status` checks the history later | built |
| The user refused a send | State `refused`. The same key may try again, because nothing left the Mac | done |
| Too many sends | 20 an hour for each agent by default | built |
| An agent has the send scope but the policy is off | Refused. The scope alone is not enough | done |

## Not handled yet

- A stable public name without a user account somewhere: Tailscale, Cloudflare or ngrok is needed.
- A wake for ChatGPT, Gemini, Grok and Muse. They poll.
- Attachments, and mail outside the inbox.
- A notification to the user when Landline itself is down. Nothing is running to send it; the app's menu-bar lamp is the signal.
