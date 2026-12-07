# Routing data: what one Mac sees, and what triage did with it

Date: 2026-11-25. Read-only analysis. No message content, names, addresses, numbers or codes appear here.

## 0. Sources and limits

| Channel | Source | Window | Events |
|---|---|---|---|
| Messages (iMessage/SMS/RCS) + WhatsApp | local prototype messaging store, `triage.jsonl` | 2026-11-20 to 11-25 (4.9 days; the service started 11-20) | 715 |
| Work Gmail | local prototype work mail store | 2026-10-26 to 11-25 (31 days) | 1,525 |
| Personal Gmail | same events folder, `decision-gate/personal`, local prototype personal mail store (streamed, joined by event ID, so the 10-23 bulk rows drop out) | 31 days | 1,621 |

- Event types come from cheap rules (sender shape, Gmail labels, subject words). Treat shares as ±5 points.
- Messaging has 5 days of data only. The email gate started 2026-11-03.
- Calls, missed calls and voicemail: **no source exists on this Mac today**. No data.
- Rate: about 146 messaging events/day and 101 email events/day. Total about 250 events/day.

## 1. Event types and volume

### 1a. Messages + WhatsApp (715 events, 4.9 days)

| Type | Events | Share | Notes |
|---|---|---|---|
| Group chat, no mention/reply | 407 | 57% | 13 WhatsApp groups, 3 Messages groups |
| Group chat, reply to self | 2 | 0.3% | Mention flag was never true in 5 days |
| Own outgoing message | 137 | 19% | 144 with own reactions |
| Reaction / tapback | 43 | 6% | Arrive as text ("Liked ..."); the `reaction` flag was true 0 times |
| 1:1 from a person (iMessage) | 42 | 6% | |
| 1:1 from a person (WhatsApp) | 18 | 2.5% | |
| 1:1 from a phone number (SMS/RCS) | 17 | 2.4% | Mix of people and business numbers |
| Login / 2FA code | 27 | 3.8% | 24 SMS/RCS, 1 iMessage, 2 WhatsApp |
| Business SMS: delivery | 11 | 1.5% | Short codes |
| Business SMS: promotion | 5 | 0.7% | |
| Business SMS: bank/bill, appointment, other | 6 | 0.8% | |
| Media attached (any type) | 38 | 5% | Overlaps the rows above |

1:1 incoming from a chat with no outgoing message in the window ("unknown or one-way"): 70 of 123 events. Rules or the gate kept 50 of these 70 away from the agent.

### 1b. Email (31 days)

| Type | Work | Share | Personal | Share |
|---|---|---|---|---|
| Newsletter / promotion | 436 | 29% | 426 | 26% |
| Automated account updates (other) | 405 | 27% | 461 | 28% |
| Human, new direct mail | 253 | 17% | 55 | 3% |
| of which cold pitch (ended in Trash) | ~240 | ~16% | ~0 | Personal archives pitches |
| Human reply in an existing thread | 181 | 12% | 198 | 12% |
| Receipt / bill / bank | 102 | 7% | 255 | 16% |
| System alert (CI, cloud, monitoring, dev tools) | 94 | 6% | 26 | 2% |
| Social platform notification | 21 | 1% | 72 | 4% |
| Delivery / shipping | 3 | 0.2% | 61 | 4% |
| Calendar invite / scheduling | 15 | 1% | 24 | 1.5% |
| Security alert | 6 | 0.4% | 32 | 2% |
| Login / verification code | 7 | 0.5% | 6 | 0.4% |
| Own outgoing | 2 | 0.1% | 5 | 0.3% |

Other email facts: 28% (work) and 23% (personal) of mail arrives 22:00-07:00 local. The top 20 sender domains give about 50% of volume. 25% of work events and 15% of personal events are in threads with more than one event (maximum 19).

## 2. What the current setup does per type

### 2a. Pipeline stages

| Stage | Messages/WhatsApp | Email |
|---|---|---|
| Rule drop before any model | Codes, reactions (flag), WhatsApp groups in `mentions_or_replies` or `off` mode, history before start | None. Every push goes to the gate |
| Local rule shortcuts | All-outgoing batch with no plan words = quiet. Health words = always review. Self-test marker = test | Attachment or thread with an outgoing message = always to agent |
| Cheap model gate | Jev `jev-1.14.0`, wake if P(wake) >= 0.30 | OpenAI Decisions `gpt-6-luna`, archive / not_archive, one prompt per mailbox |
| Gate action | Quiet (no wake) | Remove INBOX only, keep unread, then verify by a second read |
| Agent wake | One metadata-only notice per batch to one triage chat | Same chat pattern, one chat per mailbox |
| Agent actions | no_action, notify (phone), calendar, route (other task chat), replied, test | preserve, archive, trash, route, notify, test |

### 2b. Messaging: outcome per type

| Type | Events | Dropped by rule | Quiet by gate | Woke agent | Terminal actions of woken events |
|---|---|---|---|---|---|
| Group chat | 409 | 244 (60%) | 80 | 85 | 79 no_action, 5 notify, 1 calendar |
| Own outgoing | 137 | 0 | 90 | 47 | 37 no_action, 2 calendar, 8 test |
| Reaction (text tapback) | 43 | 0 | 26 | 17 | 17 no_action |
| 1:1 person (all services) | 77 | 0 | 27 | 50 | 37 no_action, 6 notify, 1 calendar, 6 test |
| Login code | 27 | 27 (100%) | - | 0 | - |
| Business SMS | 22 | 0 | 20 | 2 | 2 no_action |

Batch level: 310 batches. 65 closed by the outgoing-only rule, 113 quiet by the model, 132 woke the agent. Agent results per woken batch: 112 no_action (85%), 11 notify, 4 calendar, 5 test. Routes: 4 queued, 0 verified. Replies sent by the agent: 0.

### 2c. Email: outcome per type (gate period and before, 31 days)

Work mailbox (1,525):

| Type | Gate archive | Agent archive | Trash | Preserve (stay in Inbox) | Route OK | Notify |
|---|---|---|---|---|---|---|
| Newsletter / promotion | 283 | 129 | 15 | 7 | 1 | 0 |
| Automated updates | 217 | 42 | 23 | 119 | 7 | 2 |
| Human new direct | 10 | 5 | 183 | 53 | 6 | 6 |
| Human reply in thread | 5 | 3 | 57 | 99 | 30 | 2 |
| Receipt / bill / bank | 17 | 2 | 3 | 79 | 5 | 0 |
| System / CI / cloud | 22 | 3 | 1 | 68 | 3 | 3 |
| All types | 576 | 189 | 285 | 449 | 52 | 13 |

Personal mailbox (1,621):

| Type | Gate archive | Agent archive | Trash | Preserve | Route OK | Notify |
|---|---|---|---|---|---|---|
| Automated updates | 332 | 65 | 0 | 64 | 6 | 10 |
| Newsletter / promotion | 331 | 91 | 0 | 4 | 2 | 0 |
| Receipt / bill / bank | 156 | 85 | 0 | 14 | 5 | 7 |
| Human reply in thread | 7 | 5 | 0 | 186 | 138 | 40 |
| Human new direct | 13 | 13 | 0 | 27 | 15 | 7 |
| Delivery / shipping | 39 | 9 | 0 | 13 | 1 | 1 |
| Security alert | 14 | 4 | 0 | 14 | 0 | 0 |
| All types | 968 | 307 | 0 | 344 | 168 (+19 open) | 68 |

Route and notify are extra actions on top of the mailbox action. Open items: 26 work events have no terminal row; 20 routes are accepted but not verified.

### 2d. Terminal action distribution (all channels)

| Action | Messaging (201 woken events) | Work email (1,525) | Personal email (1,621) |
|---|---|---|---|
| No change (no_action / preserve) | 172 (86%) | 449 (29%) | 344 (21%) |
| Archive by gate | - | 576 (38%) | 968 (60%) |
| Archive by agent | - | 189 (12%) | 307 (19%) |
| Trash | - | 285 (19%) | 0 |
| Route to another task chat (verified) | 0 (4 queued) | 52 (3%) | 168 (10%) |
| Phone notify | 11 (5%) | 13 (0.9%) | 68 (4%) |
| Calendar write | 4 (2%) | not a ledger action | not a ledger action |
| Agent reply sent | 0 | 0 | 0 |
| Test | 14 | 0 | 2 |

## 3. Rules and filters that exist today

Messaging (prototype messaging pipeline):
- Batch per conversation: 20 s quiet, 60 s maximum wait, 20 messages. A retry does not reset the timer.
- Code rule: keyword (code, pin, otp, passcode, verification, one-time, security code) plus a 4-8 digit number, or a one-time link. The text is replaced before storage. The event never wakes an agent.
- Code API (prototype code API): context word + 4-8 digit number, or "code is XXXXXX" (6-10 alphanumeric). It serves recent codes only, flags `ambiguous` when a text has more than one candidate.
- Reactions do not wake (only when the source sets the flag).
- WhatsApp groups: exact-ID list of 8 groups, modes `all` / `mentions_or_replies` / `off`. Default `all`. Messages groups have no filter.
- Redaction before the model: links, email addresses and phone numbers become tokens; text cut at 1,800 characters; 6 context messages.
- Gate threshold 0.30. API failure, oversize input (>48 kB), health words, or spent budget (cap $1) go to the agent, not to quiet.
- Outgoing-only batch reaches the gate only with a plan/acceptance word and a time word.
- Events older than service start are `history` and never wake.
- Notice to the agent holds IDs only. The agent must write one receipt per event. `notify`, `calendar`, `route`, `replied` each need a real receipt ID.
- Agent policy: remind about real unanswered personal DMs; write mutually accepted appointments to the calendar; no social replies without a matching instruction; two active per-sender rules route replies to an owning task chat.

Email (prototype email pipeline):
- Push only. No polling. Each event is saved before the HTTP acknowledgement.
- Gate per mailbox with its own prompt. The gate can only remove INBOX on one message. It cannot trash, send or change unread.
- Wake batch per mailbox: 20 s quiet, 60 s maximum, 20 events (same numbers as messaging).
- Weekly audit: 25 gate archives per mailbox are checked by hand-style review.
- Notify dedupe by message ID and by issue key. One alert per unchanged issue across chats.
- Route only to task chats active in the last 14 days. Never create a chat automatically. Queue acceptance is not completion.

| Rule | Work mailbox | Personal mailbox |
|---|---|---|
| Cold pitch | Trash (agent only, after a Sent/history check) | Archive |
| Receipts, bills, bank records | Keep | Archive routine ones; keep failures |
| Delivery | Archive | Keep "delivered / ready for pickup" until collected |
| Login codes, routine sign-in notices | Not named; agent preserved them | Archive unless a real incident |
| Phone alert scope | Operational issues only, and only if the user likely does not know | Important personal mail, vendor replies combined, people who wrote |
| Per-sender exceptions | About 8 scoped rules (archive a vendor, hand off two threads) | Active watch rules with an owner chat |

## 4. Proposed routing buckets

Default actions: **wake now** (after the 20 s batch), **digest** (batched summary), **store** (searchable, no wake), **vault** (never shown to a general agent).

| # | Bucket | Definition | Cheap rule | Default | Data |
|---|---|---|---|---|---|
| 1 | Codes | Login, 2FA, one-time links | Keyword + 4-8 digits; email subject words | Vault. Only a login agent may ask, recent only | 27 of 27 dropped by rule; 0 errors seen. 4% of texts, 0.4% of mail |
| 2 | Echo | Own outgoing, reactions, receipts, edits | Direction flag; tapback verbs at start; reaction flag | Store as context | 25% of messaging. 64 woke; 54 no_action, 8 test, 2 calendar |
| 3 | People | 1:1 message or mail from a human | Not a short code; no bulk headers; not `noreply`; Gmail category personal | Wake now | 50 of 77 texts woke; 6 notify + 1 calendar. Highest value per event |
| 4 | Watched threads | Reply in a thread the user or an agent wrote in, or a sender on a watch rule | Thread has an outgoing message; `Re:`; sender in rule list | Wake now, deliver to the owning agent | 12% of mail. Personal: 138 of 198 routed, 40 notified |
| 5 | Plans | Calendar invites, accept/decline, time proposals | `.ics`, invite subject prefixes, time + plan words | Wake now (calendar agent) | 1-1.5% of mail; 4 calendar writes in 5 days of texts |
| 6 | Groups | Group chat traffic | Group flag. Mention or reply to self moves it to People | Digest per group. Per-group mode all / mentions / off | 57% of messaging. 60% dropped by rule; 85 woke; 6 useful |
| 7 | Money and parcels | Receipts, bills, bank, deliveries | Sender domain list; words (receipt, statement, shipped) | Store + daily digest. Wake on exception words (failed, declined, ready for pickup) | 7-16% of mail; 61-64% gate-archived on personal |
| 8 | Alerts | Security alerts, CI, cloud, monitoring | Sender domain list; words (failed, incident, new sign-in) | Wake on failure words; else store. Route to an ops agent | 6% of work mail; 3 notifies in 31 days |
| 9 | Bulk | Newsletters, promotions, social notifications, account updates | `List-Unsubscribe`, Gmail promotions/social, short-code promo | Store. Optional auto-archive | 55% of mail; 65-78% gate-archived, the rest archived by the agent |
| 10 | Strangers | Unknown sender, first contact, possible cold pitch | No earlier thread, not in contacts, no outgoing history | Digest with a proposed action (trash/archive needs the Tidy permission) | 16% of work mail ended in Trash; rules cannot tell a pitch from a real lead, so a model must |

Order of evaluation: 1, 2, 4, 5, 3, 6, 8, 7, 9, 10. A message that fits no rule goes to a cheap model gate, and a gate failure goes to wake, as today.

## 5. Proposed permission buckets

Read scopes (choose one per agent, per bucket):

| Scope | The agent gets |
|---|---|
| Signal | Bucket, channel, time, thread ID. No sender, no text |
| Redacted | Sender label and text with codes, links, addresses and numbers removed |
| Full | Full text, attachments, thread history |
| Vault | Codes. A separate grant, time-limited, never mixed with Full |

Act scopes:

| Scope | The agent may | User confirmation |
|---|---|---|
| Observe | Read, write its own notes | None |
| Tidy | Archive, label, mark, move to Trash (all reversible) | None; weekly sample review |
| Calendar | Add or update events for accepted plans | None for later days; ask for changes to today |
| Nudge | Send the user a phone alert | None; rate limit and dedupe per issue |
| Reply in thread | Answer in a thread the user started or approved | Per thread or per sender, one time |
| Reach out / spend / delete | New recipients, payments, permanent deletion, credential use | Each time |

Suggested presets: **Watcher** (Signal + Observe), **Inbox keeper** (Redacted + Tidy + Nudge), **Assistant** (Full + Tidy + Calendar + Nudge), **Delegate** (Assistant + Reply in thread on named threads), **Login helper** (Vault only).

## 6. Pain points in the data

| Pain point | Evidence |
|---|---|
| False wakes on texts | 112 of 132 woken batches (85%) ended in no_action. About 27 wakes/day for about 3 useful results/day |
| Unfiltered Messages groups | 3 Messages group chats gave 96 of 201 woken events (48%). Only WhatsApp has group modes |
| Reactions not detected | The reaction flag was true 0 times. 43 text tapbacks passed the rule; 17 woke the agent; all no_action |
| Own messages wake the agent | 47 outgoing events woke; 2 gave a calendar write |
| Mention filter never fires | 0 mentions and 2 replies in 409 group events. Mention-only mode equals "off" in practice |
| Agent redoes gate work | Agent archived 189 work and 307 personal mails by hand. Before the gate, every mail woke the agent |
| Cold pitches need the costly path | 285 work mails (19%) need an agent read plus a history check before Trash |
| Preserve is the main agent result | 449 work and 344 personal events: agent woke, read, changed nothing |
| Stalled handoffs | 20 routes accepted but not verified; 34 `route uncertain` rows; 4 messaging routes still queued; 26 work events with no terminal row |
| Failures in the read path | 27 `read failed` rows; 235 repair incidents on record for the mail pipeline |
| Ledger cost | Personal ledger is 142 MB. Agent-handled personal mail needs 3.0 ledger rows per event (work 1.6) |
| Batching gives little for mail | 162 of 167 mail wake batches hold 1 event. Mail does not arrive in bursts per mailbox; texts do (mean 1.5, maximum 8) |
| Cross-channel duplicates | 66 of 172 no_action reasons name a duplicate or earlier receipt; 61 name a calendar item that already exists |
| Phone alert volume | Personal mail 68 alerts in 31 days (2.2/day) plus texts 11 in 5 days (2.2/day). Work mail 13 in 31 days after the operational-only rule |
| Night traffic | About 25% of mail arrives at night; no quiet-hours rule exists |
| No call data | Missed calls and voicemail have no source. Product gap |

Things that work and are worth keeping: the code rule (100% drop, no model), the archive gate (147 of 150 audited archives correct, 3 low-stakes disagreements, 0 harmful), gate cost (about $0.0002 per mail, $0.012 total for 240 text batches), speed (text to receipt p50 74 s; mail to terminal row p50 about 1 minute), fail-open to review, and one receipt per event.
