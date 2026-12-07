# Which messages wake an agent, and what an agent may do

Data behind this: [research/routing-data.md](./research/routing-data.md), measured on our own Mac. That file describes the first design (categories with an action for each). This page describes the current two-layer design.

## The two-layer model

Landline separates **whether to wake an agent** from **what the agent does after waking**:

1. **Layer 1 — Noise filter (`GATE-*.md`, optional decision model):** Runs *before* waking the agent. It reads a batched conversation and decides whether to wake the agent (`Send`) or stay quiet (`Skip` — and for Gmail API mailboxes, optionally `Archive`).
2. **Layer 2 — Agent instructions (`INSTRUCTIONS.md` + `Mode`):** Runs *after* the agent wakes. `Mode` (**Notify only** vs **Act automatically** / **Assist**) controls whether the agent only informs you or can take actions under your rules. Landline's `Mode` always overrides proactive rules in global `AGENTS.md` or `CLAUDE.md`, while global files stay active for writing style and personal context.

## Pipeline rules

1. Each message is saved locally.
2. Each agent that may access the source (its **Read** toggle for texts, WhatsApp, calls, or its **Wake** / **Read** toggle for email) gets the message in a wake batch.
3. Saved only and wake nobody: the user's own activity (`echo`: messages sent, reactions, calls made or answered), and group chats filtered by their group mode.
4. A batch holds one conversation: 20 s quiet, 60 s maximum, 20 messages.
5. When the decision model is on (`landline gate`, the Rules page), it evaluates each batch against the matching prompt (`GATE-MESSAGES.md`, `GATE-EMAIL-PERSONAL.md`, or `GATE-EMAIL-WORK.md`). An error, a spend cap, or an unclear answer always fails open and wakes the agent.
6. A message that its publisher marked `incident` or `urgent`, and a Landline self-test (`kind: self_test`), go straight to the agent without waiting on the decision model.

## Email rules (3 states) and auto-archive

For email, each rule in `GATE-EMAIL-PERSONAL.md` and `GATE-EMAIL-WORK.md` has three states:

| State | Wakes agent? | Inbox action |
|---|---|---|
| **Send** | Yes | Kept in inbox |
| **Skip** | No | Kept in inbox |
| **Archive** (*Skip + Archive*) | No | Removes the `INBOX` label only (Gmail API mailboxes with auto-archive enabled) |

**No email is ever deleted or put in the trash.** Archive removes the `INBOX` label only and keeps `UNREAD` intact. It works for Gmail API mailboxes only (not IMAP). Safety guards always keep mail in the inbox when it has real attachments (ignoring inline signature images and `.ics` invites), belongs to a thread where the user replied, or is marked `incident` or `urgent`. If archiving fails, Landline fails open and wakes the agent. Each message is archived at most once.

## Group chats (3 modes)

Every iMessage and WhatsApp group chat can be set to one of three modes (under **Sources → Group Chats → Manage**, which defaults to groups active in the last 30 days):

| Mode | Behavior |
|---|---|
| **All** | Every incoming message in the group can wake an agent |
| **Mentions & replies** | Only direct `@mentions` of you or replies to your messages wake an agent (default for groups larger than 15 people) |
| **Muted** | Messages are saved for history/context only and never wake an agent |

## Buckets

A bucket is a fact about a message, not a setting. Landline does not read the text to choose it.

| Bucket | What it is |
|---|---|
| `people` | A person wrote to you or called you. The default |
| `strangers` | A text or call from a sender who is not in Contacts and whom you have not messaged before |
| `groups` | A message in a group chat. A direct mention or reply to the user is classified as `people` |
| `echo` | The user's own activity. Context only; never wakes |

A publisher can set one of these four in `POST /v1/events`. Any other value is ignored.

## Several agents

Two agents that may read the same source both get the same messages, and each can act on them. Status, doctor and the dashboard warn about this. Turn the source off for one of them (the toggles on the Agents page, or `landline agents permissions <id>`).

## Permissions

**What may the agent access?** Per-source toggles on the Agents page (or `landline agents permissions <id>`):

- **Email** is the only source with a separate **Wake** (`email:notify`) toggle alongside **Read** and **Send**. Agents with their own native Gmail connector (ChatGPT, Claude.ai, Claude Desktop, Gemini, Gemini CLI, Antigravity) default to **Wake** on and **Read** off so they receive email notices (sender, subject, time) and read mail via their own connector. Codex, Claude Code, and agents without a native Gmail connector default to **Read** on.
- **Texts (iMessage/SMS)** and **WhatsApp** use **Read** and **Send**. Enabling **Texts: Send** triggers the macOS Automation (Messages) permission just-in-time.
- **Contacts** uses **Read** and **Write**.
- **Calls** uses **Read** only.

An agent sees a source, and the tools for it, only when it holds the matching toggle.

**What may the agent send?**

| Policy (`landline agents send <id> …`) | Meaning |
|---|---|
| `off` (default) | The agent cannot send |
| `confirm` | Each send shows the recipient and the text in a prompt on the Mac |
| `allow` | No prompt. The rate limit (20 an hour) and the ledger still apply |

Every send needs an idempotency key. `landline sends` lists what was sent. The server enforces these, not the agent.

## What the agent sees on a wake

The wake notice carries a batch id and counts. It carries no content. The agent calls `rules_read` (which returns the procedure, Landline `Mode`, `INSTRUCTIONS.md`, and `LEARNINGS.md`), calls `batch_read`, acts by the user's rules, and calls `batch_ack` with one outcome: `no_action`, `notified`, `replied`, `calendar`, `routed` or `failed`. A delivered batch with no acknowledgement after 15 minutes shows as stalled.
