# Learnings from the hand-built setup

Written 2026-11-25. Scope: the setups on the prototype Mac that came before Landline (`prototype-api`, `prototype-messaging-hook`, `prototype-mail-hook`, `prototype-personal-mail-hook`, `prototype-wearable-sync`, the `whatsapp`, `messages-skill` and `vault-secure` skills, `~/STARTUP.md`, the crash records and the agent memory notes).

Rules for this file:

- Each learning has two lines. "What happened" gives the fact, the date and the source file. "Requirement" gives what Landline must do.
- Source paths are relative to the home folder.
- This file contains no secrets, no message text and no details of private persons.
- "Agent runtime" means the desktop agent app and its CLI that the old setup woke (Codex). "Gateway" means the single FastAPI process on port 8000 behind the tunnel.
- An 8-character ID such as `34b3ee1b` refers to a row in the incident index at the end.

Contents: [1 macOS permissions](#1-macos-permissions-and-app-identity) · [2 Messages](#2-messages-source) · [3 WhatsApp](#3-whatsapp-source) · [4 Email](#4-email-source) · [5 Calls and contacts](#5-calls-and-contacts) · [6 Event pipeline](#6-event-pipeline) · [7 Agent wake](#7-agent-wake) · [8 Sends](#8-sends-and-idempotency) · [9 Auth and secrets](#9-auth-and-secrets) · [10 Ingress](#10-ingress-and-tunnels) · [11 Reliability](#11-reliability-and-recovery) · [12 Observability](#12-observability-and-debugging) · [13 Agent instructions](#13-agent-instructions-and-skills) · [14 Testing](#14-testing) · [Top 15](#top-15-things-to-fix-in-the-product) · [Incident index](#incident-index)

---

## 1. macOS permissions and app identity

1. **Full Disk Access needs a named app.**
   - What happened: The Messages routes failed closed until Full Disk Access was granted. A named launcher app was made so that the grant applied to the service only. (2026-09-15, `prototype-api/ledger.md`)
   - Requirement: Ship one signed binary with a stable bundle ID. This binary is the only subject of the Full Disk Access grant.

2. **No program can grant the permission.**
   - What happened: The owner had to unlock System Settings. Setup waited for him and sent a phone alert. There is no TCC workaround. (2026-09-15, `prototype-api/OPERATIONS.md`)
   - Requirement: `landline setup` must detect the missing grant, open the correct settings pane, and poll until the grant is present.

3. **A permission change needed a service restart.**
   - What happened: The API had to be restarted after each permission change. (`prototype-api/OPERATIONS.md`, `messages-skill/references/troubleshooting.md`)
   - Requirement: The daemon must detect a new grant and restart its readers without a manual step.

4. **Reads and sends need different permissions.**
   - What happened: A database-only preflight was added so that reads need Full Disk Access only. Sends also need Automation permission for Messages. (2026-09-15 and 2026-11-25, `prototype-api/ledger.md`, `OPERATIONS.md`)
   - Requirement: Keep read and send as separate capabilities. Ask for Automation only when the user enables send.

5. **The grant is tied to the path and the signature.**
   - What happened: The project moved, but a compatibility symlink had to stay because the permission-granted launcher and the venv pointed to the old path. (2026-09-15, `prototype-api/OPERATIONS.md`)
   - Requirement: Install to one fixed location. Sign with a Developer ID so that the grant survives updates.

6. **Every database reader must be a child of the authorized app.**
   - What happened: The Messages webhook source runs as a supervised child of the app that has Full Disk Access. A second, independent source is forbidden. (2026-11-20, `prototype-messaging-hook/README.md`, `STARTUP.md`)
   - Requirement: All readers run inside the one authorized process tree. Do not ship helper binaries that need their own grant.

7. **A background service cannot use the desktop session directly.**
   - What happened: The gateway identity could not control a browser tab. A separate worker had to start from the authorized desktop context. (2026-11-20, `prototype-api/work/tab-phone-control/ledger.md`)
   - Requirement: Document which features need the GUI session (Automation, screen) and which run in the daemon.

8. **launchd does not have the shell environment.**
   - What happened: The first launchd run of the hourly sync exited 1. The same command worked in a shell. Explicit `HOME`, `PATH` and `LANG` fixed it. (2026-10-15, `whoop/ledger.md`)
   - Requirement: The daemon sets its own environment. Setup verifies the real launchd start, not a shell start.

9. **The login Keychain is locked without a GUI login.**
   - What happened: Over SSH the Keychain was locked and the agent CLI reported "not logged in". Services start only after the user logs in. (2026-11-08, `STARTUP.md`, memory `coreaudiod-leak-notes.md`)
   - Requirement: Run as a LaunchAgent in the GUI session. `landline status` must say "waiting for login" when this is the cause.

10. **Two macOS users need two bridges.**
    - What happened: A second user's Messages account needed its own bridge app on loopback with its own bearer and `LimitLoadToSessionType=Aqua`. Accounts must never be substituted. (2026-11-24, `.claude/CLAUDE.md`, `STARTUP.md`)
    - Requirement: One Landline instance per macOS user. Pin the account identity of each instance and refuse a different account.

11. **App names are not safe identifiers.**
    - What happened: Lookup of the WhatsApp app by display name failed because the name contains a hidden Unicode character. (2026-11-03, `skills/whatsapp/references/operations.md`)
    - Requirement: Address other apps by bundle ID only.

## 2. Messages source

12. **Verify the account before each read.**
    - What happened: The reader checks the exact Apple account before each read and fails closed on a mismatch. (`prototype-api/OPERATIONS.md`, `API_REFERENCE.md`)
    - Requirement: Pin the account at setup. Return a clear `account_mismatch` error and no data when it changes.

13. **File watchers missed database writes.**
    - What happened: A directory watcher missed a WAL content change. A direct file watcher also did not report external writes reliably. Native kqueue vnode notifications fixed it. (2026-11-20, `prototype-messaging-hook/work/setup-20261120/ledger.md`)
    - Requirement: Use native kqueue on the WAL file. Re-register after rotation and reconcile from the cursor each time.

14. **Use a row cursor, not polling.**
    - What happened: The source keeps a row-ID cursor. A fresh install starts at the current row. A restart replays rows after the saved cursor. (`prototype-messaging-hook/README.md`)
    - Requirement: Persist a row cursor per source. Never emit history on first install. Catch up from the cursor after downtime.

15. **Edits and deletions are not seen.**
    - What happened: An in-place edit or deletion creates no new row, so no event is emitted. (`prototype-messaging-hook/README.md`)
    - Requirement: State this limit in the coverage report. Add edit detection only with a test.

16. **A self-message makes two rows.**
    - What happened: Two messages to the owner's own number made four database events (outgoing and incoming copies). (2026-11-20, `prototype-messaging-hook/work/setup-20261120/ledger.md`)
    - Requirement: Mark self-chat rows. Do not count them as two conversations or two events for the agent.

17. **Message time is not sync time.**
    - What happened: `received_at` is the time stored by Messages, not the time the row reached the Mac. Sync can be late. An empty result is not proof that the phone got nothing. (`prototype-api/API_REFERENCE.md`, `TEST_REPORT.md`)
    - Requirement: Order and resume by row ID. Expose both times when available.

18. **Local history can be short.**
    - What happened: The Mac held 493 rows from one month only. Older threads need Messages in iCloud. A full iCloud account blocks the sync. (2026-11-20, `work/messaging-triage-benchmark/ledger.md`; `skills/messages-skill/SKILL.md`)
    - Requirement: `landline doctor` reports the oldest local row and the Messages-in-iCloud state.

19. **Never write to Apple databases.**
    - What happened: The skill forbids writes to `chat.db` and the contacts database. Backup data is exported to a separate archive only. (`skills/messages-skill/SKILL.md`)
    - Requirement: Open Apple databases read-only. Refuse any output path inside `~/Library/Messages`.

20. **Login codes need their own rules.**
    - What happened: `/codes` has a ten-minute window, incoming only, hidden body by default and an `ambiguous` flag. Stale codes caused "too many attempts" until callers used only codes after the request time. (2026-09-15, `prototype-api/API_REFERENCE.md`; `skills/vault-secure/SKILL.md`)
    - Requirement: Give a codes read with a required `since` time. Never guess between two codes.

21. **Codes must not reach the agent inbox.**
    - What happened: Authentication codes and reactions do not wake the agent. Codes are removed from batches. (`prototype-messaging-hook/README.md`, `TRIAGE.md`)
    - Requirement: Filter one-time codes and reactions before the wake. Redact codes from event payloads by default.

22. **A reader timeout left child processes.**
    - What happened: Tests found that a timed-out reader left its children running. Tests also found wrong handling of punctuation near numeric codes. (2026-09-15, `prototype-api/TEST_REPORT.md`)
    - Requirement: Kill the whole process group on timeout. Keep fixture tests for code extraction.

23. **Fixed caps were removed, then reads became unbounded.**
    - What happened: The 100-message cap was removed at the owner's request. Reads now hold all rows in memory with a 120-second timeout. (2026-10-03, `prototype-api/ledger.md`, `OPERATIONS.md`)
    - Requirement: Use cursor pagination with a `truncated` flag. Callers must not move a cursor past rows they did not see.

24. **The deployed reader was a pinned copy of a skill.**
    - What happened: The API uses a vendored copy of the iMessage helper. Edits to the global skill do not change the deployed reader. Updates need a deliberate copy and test. (`prototype-api/OPERATIONS.md`)
    - Requirement: One versioned binary holds the reader. No runtime dependency on a mutable skill folder.

25. **The first live SMS send failed before dispatch.**
    - What happened: The runtime rejected a string as stdin before it started the script. The API returned 503. (2026-11-25, `prototype-api/work/sms-send/ledger.md`)
    - Requirement: Test the real send path with a check-only mode that does all steps except the dispatch.

26. **One unreadable service entry broke SMS.**
    - What happened: An unreadable Messages service entry made the SMS service enumeration fail. Per-entry error handling fixed it. (2026-11-25, `prototype-api/work/sms-send/ledger.md`)
    - Requirement: Skip bad entries during enumeration. Report them in `doctor`.

27. **SMS can become RCS.**
    - What happened: A requested SMS first appeared as SMS, then the system upgraded it to RCS with a delivered flag. (2026-11-25, `prototype-api/work/sms-send/ledger.md`)
    - Requirement: Return `requested_service` and observed `service` as separate fields.

28. **Three different send states exist.**
    - What happened: "Accepted by Messages" is dispatch only. "Landed in chat.db" is local confirmation. Only `isDelivered` is delivery, and it can come later. (`skills/messages-skill/references/troubleshooting.md`)
    - Requirement: Return these as separate states. Offer a status read for a sent message.

29. **Phone formats cause silent misses.**
    - What happened: Callers must URL-encode `+`. Ten-digit US numbers are normalized to `+1`. Other countries need an explicit code. (`prototype-api/API_REFERENCE.md`, `skills/messages-skill/SKILL.md`)
    - Requirement: Normalize to E.164 on input and echo the normalized value. Reject ambiguous numbers.

## 3. WhatsApp source

30. **Pairing failed with "client outdated".**
    - What happened: Startup got a 405 before the QR code. The fix was to fetch the current WhatsApp Web version at each start. (2026-11-03, `skills/whatsapp/references/verification.md`)
    - Requirement: Fetch the web version live. Report a clear error when the protocol library is too old.

31. **A stale phone-to-LID mapping sent a message to a dead account.**
    - What happened: The first test was accepted but reached an inactive historical account. A live registration lookup before each send fixed it. (2026-11-03, `skills/whatsapp/SKILL.md`, `verification.md`)
    - Requirement: Resolve the recipient live before each personal send. Never trust a cached LID.

32. **One person has two IDs.**
    - What happened: A phone JID and an `@lid` ID can be the same person. Reads that used one ID missed replies. (2026-11-03, `skills/whatsapp/SKILL.md`)
    - Requirement: Merge both IDs into one contact for reads, cursors and receipts.

33. **String comparison of timestamps hid a reply.**
    - What happened: Local time strings were compared with UTC strings. The first live reply did not show. (2026-11-03, `skills/whatsapp/references/verification.md`)
    - Requirement: Store UTC epoch values. Never compare time strings.

34. **Media download returned 403.**
    - What happened: The bridge removed the signed query from media URLs. Keeping the full request URI fixed it. (2026-11-03, `skills/whatsapp/references/operations.md`)
    - Requirement: Keep signed URLs whole. Never log them.

35. **Two bridges ran at the same time.**
    - What happened: A legacy LaunchAgent held port 8080 without a connection. The new bridge had the live connection but could not bind the port. (2026-11-20, `work/messaging-triage-benchmark/ledger.md`)
    - Requirement: Take a single-instance lock on the session store and the port. Refuse to start a second paired client.

36. **Group sends were accepted and not delivered.**
    - What happened: Three posts to one group got server acknowledgement and no receipts. They did not show in the native app. The cause is not found. Direct messages worked. (2026-11-05 and 2026-11-06, `prototype-api/work/whatsapp-diagnostic-2026-11-06/findings.md`)
    - Requirement: Report "accepted, no receipt after N minutes" as its own state. Add safe protocol diagnostics for group sends.

37. **The protocol library dropped receipt IDs.**
    - What happened: The pinned library read one receipt field only. A new format made receipts with an empty ID. One group had 162 of these and other groups had thousands. An upstream issue describes it. (2026-11-06, same findings file)
    - Requirement: Reject receipts with no ID. Track the upstream library and test receipt formats with fixtures.

38. **An agent read "accepted" as "delivered", then as "queued".**
    - What happened: The API stored the outgoing record after the server acknowledgement. The calling agent treated that record as delivery. (2026-11-06, same findings file)
    - Requirement: Use a fixed list of states: accepted, delivered, read, synced to own device. Put the list in every send response.

39. **There is no cancel.**
    - What happened: The API has no revoke route. The library keeps the last 256 sent messages in memory and can send them again when a recipient asks. Stopping the caller does not retract them. (2026-11-06, same findings file)
    - Requirement: Document that an accepted send cannot be recalled. Add a revoke call and a per-chat send block.

40. **A receipt from the owner's own device is not delivery.**
    - What happened: A `sender` receipt comes from the owner's other device. It was shown as `synced_to_own_device`. (`skills/whatsapp/SKILL.md`, `prototype-api/WHATSAPP_API.md`)
    - Requirement: Keep own-device receipts separate from recipient receipts.

41. **The local group list was stale.**
    - What happened: The live refresh returned 137 joined groups. The local cache had 156. (2026-11-03, `skills/whatsapp/references/verification.md`)
    - Requirement: Separate current membership from cached chats. Check membership live before a group send.

42. **Names collide.**
    - What happened: A name search matched two contacts with similar names. The helper returns both and never picks one. (2026-11-03, `skills/whatsapp/references/verification.md`)
    - Requirement: Return stable IDs. On more than one match, return all matches and send nothing.

43. **History sync looks like new mail.**
    - What happened: History rows arrive after pairing and after reconnects. Backfilled rows are excluded from live wakes. A resume needs both the row cursor and a time. (`skills/whatsapp/SKILL.md`, `prototype-messaging-hook/TRIAGE.md`)
    - Requirement: Tag backfill rows. Never wake an agent for them.

44. **History is incomplete.**
    - What happened: The linked device holds only what the phone synced. An absent chat is not proof that the chat did not exist. (`skills/whatsapp/SKILL.md`, `prototype-api/work/call-history-feasibility/findings.md`)
    - Requirement: Report history depth per chat in the coverage report.

45. **Row IDs must survive history updates.**
    - What happened: The key `(id, chat_jid)` keeps row IDs stable when history updates arrive, so cursors stay valid. Edits update a row. A webhook edit with changed text makes a content revision. (`skills/whatsapp/references/operations.md`, `prototype-messaging-hook/README.md`)
    - Requirement: Keep a monotonic sequence that never changes for a stored message. Emit an edit as a revision event.

46. **Most WhatsApp traffic was group noise.**
    - What happened: In 30 days, 2,178 of 2,376 incoming messages were group messages. Eight community groups now pass only mentions and replies, by exact group ID, before any model call. (2026-11-20, `work/messaging-triage-benchmark/ledger.md`, `prototype-messaging-hook/README.md`)
    - Requirement: Give per-group modes (all, mention or reply, none). Missing mention metadata does not count as a mention.

47. **The bridge logged private data.**
    - What happened: Runtime logs held message text and signed upload URLs. Logging was cut to metadata. (2026-11-03, `prototype-api/work/whatsapp-api/ledger.md`)
    - Requirement: Logs hold IDs, counts and states only. Add a test that fails when a body reaches a log.

48. **Do not pair again without proof.**
    - What happened: The session stayed valid across restarts. QR images expire and rotate. Session keys must never be edited by hand. (`skills/whatsapp/references/operations.md`, `prototype-messaging-hook/README.md`)
    - Requirement: Pair again only when the session is proven invalid. Never show an old QR image.

## 4. Email source

49. **Gmail push gives a pointer only.**
    - What happened: A push holds the mailbox and a history ID. The worker must call `history.list`, accept duplicates and drops, and keep a cursor per mailbox. Gmail sends at most one notice per second per user. (2026-08-01, `prototype-mail-hook/findings.md`)
    - Requirement: Keep a history cursor per mailbox. Deduplicate by message ID.

50. **Watches expire in seven days.**
    - What happened: The watch is renewed each day. Renewal keeps the unread history cursor. (2026-10-08, `prototype-mail-hook/README.md`, `references/setup.md`)
    - Requirement: Renew daily. Show the watch expiry in `landline status`.

51. **The first watch call failed on topic permission.**
    - What happened: `users.watch` returned 403 until the Gmail push service account had publisher rights on the topic. An organization policy blocked that grant, so a dedicated cloud project with a narrow policy exception was made. (2026-08-01 and 2026-10-08, `prototype-mail-hook/findings.md`)
    - Requirement: Setup must check the topic grant and print the exact missing permission.

52. **Cloud setup needed a person.**
    - What happened: The cloud console asked for a passkey. No unattended path existed. Work stopped for weeks. (2026-08-01, `prototype-mail-hook/findings.md`)
    - Requirement: List every human step before setup starts. Save progress so setup can resume.

53. **Pull or push was a real choice.**
    - What happened: The first decision preferred a Pub/Sub pull subscription because it needs no inbound endpoint. The owner later required push only and forbade any polling. (2026-08-01 and 2026-10-08, `prototype-mail-hook/decisions.md`)
    - Requirement: Make the ingestion mode an explicit setting. Never add a hidden polling fallback.

54. **Verify the push itself.**
    - What happened: The receiver checks the Google signature, issuer, audience, email, times, subscription and mailbox. It never accepts the API bearer as push authentication. (2026-10-08, `prototype-mail-hook/README.md`)
    - Requirement: Each inbound webhook type has its own verification. Reject before any storage.

55. **Save before acknowledge.**
    - What happened: Each push is saved to disk before the 204 reply. A disk error or missing certificates returns 503 so that the sender retries. (`prototype-mail-hook/WAKE-BATCHING.md`, `references/setup.md`)
    - Requirement: Acknowledge only after a durable write.

56. **One bad message blocked healthy mail.**
    - What happened: A missing message (404) stopped the history stage. The fix skips missing messages quietly and retries other failed IDs separately. (2026-10-14, `prototype-mail-hook/work/delivery-repair-20261014/AGENTS.md`, `failure-recovery-20261014/AGENTS.md`)
    - Requirement: Isolate failures per message. Save failed IDs before the cursor moves.

57. **Never reset a cursor or state file to get healthy.**
    - What happened: An expired history cursor stays in place and needs deliberate recovery. A corrupt saved push goes to quarantine. (`prototype-mail-hook/skills/gmail-to-codex/references/setup.md`, `REPAIR.md`)
    - Requirement: Quarantine bad items. Give an explicit `recover` command for an expired cursor.

58. **Retention has a hard edge.**
    - What happened: Pub/Sub keeps undelivered messages for seven days. A longer outage needs manual recovery. (`prototype-mail-hook/README.md`)
    - Requirement: After downtime, compare the outage length with provider retention and tell the user when a gap is possible.

59. **Use two identities for mail.**
    - What happened: The watcher has metadata scope only. Bodies and label changes go through a different grant. Domain-wide delegation covers the whole domain, so the watcher must not get more scopes. (2026-10-08, `prototype-mail-hook/README.md`)
    - Requirement: Separate "notify" scope from "read" and "modify" scopes. Ask for modify only when the user enables it.

60. **Consumer Gmail needs its own OAuth app.**
    - What happened: Workspace delegation cannot reach a consumer account. A desktop OAuth client was made. In "Testing" status the grant expires in seven days, so the app was moved to production, which needs public privacy and terms pages. (2026-10-23, `prototype-personal-mail-hook/work/setup/ledger.md`, `references/setup.md`)
    - Requirement: Document the production-status step. Detect a seven-day grant and warn.

61. **Token fetches fail for short periods.**
    - What happened: A token command timed out three times and an OAuth refresh failed once. The durable retry recovered each time. (2026-11-05, 2026-11-10, 2026-11-19; incidents `a1ec18db`, `7916ccf2`, `ee4c04ef`)
    - Requirement: Get tokens in-process with retry and backoff. Do not call an external CLI for each token.

62. **The shared mail connector hit its quota often.**
    - What happened: 48 incidents were HTTP 403 per-minute quota errors on reads and label changes. A cooldown and one retry fixed each one. (2026-10-27 to 2026-11-16, incident index)
    - Requirement: Landline reads mail with its own rate limiter. Treat 403 rate-limit as retryable, not as a permission error.

63. **A batch "success" can hide failures.**
    - What happened: An outer "action completed" contained failed items. (`prototype-mail-hook/skills/gmail-to-codex/references/learnings.md`)
    - Requirement: Return a result per item. Never return one success for a batch.

64. **A label change did the wrong thing twice.**
    - What happened: One archive call added Trash and removed Unread. One Trash call lost the Unread label. Readback caught both. (2026-11-03 `46f86423`; 2026-11-20 `4f140697`)
    - Requirement: Read the labels back after each change and compare with the plan.

65. **Thread-level changes touch mail that was not reviewed.**
    - What happened: A second delivery joined a thread between the read and a whole-thread archive. (2026-10-26, `references/learnings.md`)
    - Requirement: Change labels on exact message IDs only.

66. **Event labels are a snapshot.**
    - What happened: Labels in the event were from arrival time. Mail was sometimes already in Trash at triage. Copies in two mailboxes have different Gmail IDs and match only by RFC Message-ID. (2026-10-23, `prototype-mail-hook/findings.md`, `references/learnings.md`)
    - Requirement: Read current labels before any change. Store the RFC Message-ID for cross-account dedupe.

67. **The account must be explicit on every call.**
    - What happened: The connector exposed several linked accounts and needed an account link on each call. A forwarded "To" address does not select the mailbox. (2026-10-23, `references/learnings.md`)
    - Requirement: Every email call takes an exact account. No default account when more than one exists.

68. **Agents wrote their own MIME parsers and failed.**
    - What happened: An empty first text part came before the real body. HTML was labelled as plain text. Attachments came as structured blocks, not strings. An extraction link used a non-HTTP scheme. Meeting times were only in a calendar attachment. (2026-10-28 to 2026-11-09, `references/learnings.md`; incidents `a6a31581`, `949c54c1`, `7b1eaae8`, `871332eb`, `2d8602ff`)
    - Requirement: Normalize each message once: clean text, headers, attachment list, calendar fields. Agents get that, not raw MIME.

69. **Mail holds secrets in plain text.**
    - What happened: Login codes appeared in subjects. Old vendor threads held passwords and access codes inline. Removing URLs did not make a body safe. (`references/learnings.md`)
    - Requirement: Redact codes from metadata that goes into wakes, logs and alerts.

70. **Self-sent mail did not test the wake path.**
    - What happened: The gate excluded mail with the Sent label. The first four self-test mails never reached the batch wake. Cross-account mails with attachments were needed. (2026-11-20, `prototype-mail-hook/work/wake-batching-20261120/ledger.md`)
    - Requirement: Give a built-in self-test event that passes through every stage.

71. **Cloud configuration could not be checked.**
    - What happened: The host identity lacks read access to the push subscription. This made a permanent blocked incident. (2026-10-26, incident `3e79f361`, `prototype-mail-hook/REPAIR.md`)
    - Requirement: `doctor` separates "cannot verify" from "broken". Setup lists the minimum cloud permissions.

72. **The provider is changing its API terms.**
    - What happened: A provider notice names both cloud projects for Workspace API changes in 2027. The effect on this setup is not verified. (2026-11-24, `prototype-mail-hook/findings.md`)
    - Requirement: Keep the email adapter separate so that it can be replaced.

73. **IMAP was not used.**
    - What happened: No IMAP path was built. The setup notes forbid IMAP and inbox polling. (`prototype-personal-mail-hook/skills/gmail-personal-to-codex/references/setup.md`)
    - Requirement: Treat IMAP as untested. Do not reuse Gmail-push assumptions for it.

## 5. Calls and contacts

74. **The call log is readable but not served.**
    - What happened: The local call history store had 621 records from 2026-05-07, for phone and FaceTime. There is no `/calls` route. (2026-11-25, `prototype-api/work/call-history-feasibility/findings.md`)
    - Requirement: Add a read-only calls source with a time window, direction, provider and stable IDs.

75. **"Answered" does not mean what it seems.**
    - What happened: Outgoing rows have `answered=0`. The flag cannot mark missed calls for all directions. Category and disconnect codes are not validated. (same file)
    - Requirement: Derive call status from direction and flags together. Test with known calls before release.

76. **The call store has no audio and its schema can change.**
    - What happened: The store has no recordings or transcripts. Recorded calls go to Notes. Voicemail is a separate, unchecked source. The schema can change with macOS. (same file)
    - Requirement: Check the schema at start. Fail with a clear message on an unknown schema.

77. **WhatsApp calls are not stored.**
    - What happened: The library defines call events. The bridge saves messages, history and receipts only. (same file)
    - Requirement: Mark WhatsApp calls as "not covered" until capture is built and tested.

78. **Contacts are written through the app only.**
    - What happened: Contact creation goes through Contacts.app after a check of the active CardDAV account. A duplicate phone or email is refused. (`skills/messages-skill/SKILL.md`)
    - Requirement: If Landline writes contacts, it uses the system API, checks the account and refuses duplicates.

79. **Each source had its own contact list.**
    - What happened: The WhatsApp API keeps local aliases that do not change the phone address book. Messages uses the system contacts. (`prototype-api/WHATSAPP_API.md`)
    - Requirement: Give one contact resolution across sources. Return the source of each match.

80. **Identity must be verified, not guessed.**
    - What happened: The triage rules say to start with the exact sender and history, to cache verified name and address pairs with source and date, and never to infer a person from a first name. (2026-11-20, `prototype-personal-mail-hook/PERSONAL-MESSAGING.md`)
    - Requirement: Events carry the exact address and the matched contact with a confidence note. Unknown senders stay "unknown".

## 6. Event pipeline

81. **Persist the event before the wake.**
    - What happened: A first wake test started a turn, but the event text was not visible as a normal user message and two turns ran at once. (2026-08-01, `prototype-mail-hook/findings.md`, `decisions.md`)
    - Requirement: The wake is a pointer to a stored event. The agent reads the event from Landline.

82. **Event IDs are deterministic.**
    - What happened: Delivery is at-least-once across a crash at the acknowledge point. Deterministic IDs limit duplicates. Duplicate message and revision IDs are idempotent. (`prototype-mail-hook/README.md`, `prototype-messaging-hook/README.md`)
    - Requirement: Derive the event ID from source, account and message ID. Inserts are idempotent.

83. **Batch wakes, not events.**
    - What happened: Wakes use a 20-second quiet period, a 60-second maximum wait and a 20-event cap, per conversation or mailbox. A replay of real traffic cut Messages batches from 381 to 322 and WhatsApp from 2,381 to 1,904. (2026-11-20, `prototype-mail-hook/WAKE-BATCHING.md`, `work/messaging-triage-benchmark/ledger.md`)
    - Requirement: Store each event alone. Batch only the wake. Make the three limits settings.

84. **A retry must not reset the batch timer.**
    - What happened: The design states this as a rule. A due batch is immutable and later arrivals start a new batch. (`prototype-mail-hook/WAKE-BATCHING.md`, `prototype-messaging-hook/README.md`)
    - Requirement: Keep the same rules.

85. **A crash in the new batch phase lost its place.**
    - What happened: An interrupted batch-staging phase did not resume through the batch spool. A crash-window test was added. (2026-11-20, `work/messaging-triage-benchmark/ledger.md`)
    - Requirement: Each pipeline phase writes its state before it acts. Test a crash in each phase.

86. **An uncertain enqueue is its own state.**
    - What happened: The spool records open, enqueuing, accepted, uncertain and retry. A timeout stays uncertain until the exact batch is found in the target queue. Only "command did not start" allows a direct retry. (`prototype-mail-hook/WAKE-BATCHING.md`)
    - Requirement: Keep "uncertain" as a state. Reconcile before any second delivery.

87. **Each event in a batch needs its own receipt.**
    - What happened: Instructions had to say that work on the first ID does not complete the batch. The batch notice is removed only when every member is terminal. (2026-11-20, `prototype-mail-hook/AGENTS.md`, `WAKE-BATCHING.md`)
    - Requirement: Track completion per event. Show the agent which events in a batch are still open.

88. **The classifier gate must fail open.**
    - What happened: Two classifier API errors (HTTP 503) sent the events to the agent and nothing was lost. Large context, private health context and an empty budget also go to the agent. (2026-11-04 and 2026-11-05, incidents `52b472d0`, `4cdc5faa`; `prototype-messaging-hook/README.md`)
    - Requirement: A gate error always delivers the event. A gate never drops an event.

89. **The first gate setting missed useful messages.**
    - What happened: The first threshold missed 3 of 27 useful episodes on test data. A new prompt and threshold 0.30 had no misses on 60 fresh episodes. Labels came from an agent, not a person. (2026-11-20, `work/messaging-triage-benchmark/ledger.md`)
    - Requirement: Ship the gate off by default or tuned for recall. Report recall on held-out data.

90. **Gate accuracy on tuning data is not real accuracy.**
    - What happened: The email gate scored 97.7% on the same 300 messages used for tuning. A weekly audit samples 25 real archives per account. (2026-11-03, `prototype-mail-hook/state/decision-rollout-results.md`, `DECISION-AUDIT.md`)
    - Requirement: Log each gate decision with its input hash. Give a sample-and-review command.

91. **A gate that changes mail needs strict steps.**
    - What happened: The gate can only remove the Inbox label from the exact message. It writes a plan, compares fresh labels, changes, then reads back. It never archives again a message that the user moved back. (2026-11-03, `prototype-mail-hook/DECISION-GATE.md`)
    - Requirement: Plan, compare, change, verify, then record. Never repeat an uncertain change without a read.

92. **The gate needs a switch and a budget.**
    - What happened: A kill switch is read on each event with no restart. The messaging classifier has a 1 USD total cap until reset. (`prototype-mail-hook/DECISION-GATE.md`, `prototype-messaging-hook/README.md`)
    - Requirement: Give a live on/off setting and a spend cap for any paid model call.

93. **Policy is per account.**
    - What happened: Work and personal mail have separate prompts, ledgers and exceptions. An exception in one must not be copied to the other. (2026-10-23, `prototype-personal-mail-hook/AGENTS.md`, `prototype-mail-hook/DECISION-AUDIT.md`)
    - Requirement: Keep filters and instructions per account and per source.

94. **Outgoing messages are context, not events.**
    - What happened: Outgoing messages update the conversation context. Only incoming candidates reach the gate. Receipts do not wake the agent. (`prototype-messaging-hook/README.md`)
    - Requirement: Include recent outgoing context in a batch. Do not wake for outgoing messages or receipts.

95. **The ledger file ate memory.**
    - What happened: Every 30 seconds two readers parsed a 135 MB JSON-lines ledger in full. The process used 1.0 to 1.8 GB. One bulk cleanup had written 151,153 rows in a day. (2026-11-16, `prototype-mail-hook/findings.md`, `work/webhook-memory/ledger.md`)
    - Requirement: Keep event state in SQLite with indexes. Never parse a whole log to find open work.

96. **The stall detector raised false alarms.**
    - What happened: It misread auxiliary rows, did not know an old action name, used a snapshot from before a slow step, and once fired four seconds before the receipt. (2026-10-27 and 2026-11-03, incidents `eca0d588`, `71d1523b`, `5b4dc595`; `work/false-alarm-repair-20261027/ledger.md`)
    - Requirement: The writer and the monitor share one schema. Read state again just before an alert.

97. **Agents could not use the ledger writer.**
    - What happened: The writer was rejected for a file name in place of stdin, JSON lines in place of an array, and missing fields. It treated `--help` as a failed write. (2026-11-03 to 2026-11-25, incidents `5c873015`, `dc9939b7`, `e63de043`, `93648a18`, `46da9640`)
    - Requirement: Give one simple call per event, for example `landline done <event-id> --action ...`. A usage error is not an incident.

98. **A read command overwrote newer state.**
    - What happened: The read and receipt CLI published wake metadata again and could replace a newer snapshot. It was changed to a single writer. (2026-11-20, `prototype-messaging-hook/work/setup-20261120/ledger.md`)
    - Requirement: One process writes each state item. Read commands never write.

## 7. Agent wake

99. **The first two wake methods failed.**
    - What happened: A CLI resume failed because the desktop app held the active writer. A background call to the app was refused by peer authorization. The supported queue command worked. (2026-10-08, `prototype-mail-hook/findings.md`)
    - Requirement: Use only a supported interface of each agent runtime. Put each runtime behind a small adapter.

100. **Queue acceptance did not wake the chat.**
     - What happened: The desktop app unloads a chat after three hours without a view. 34 events were accepted in 0.1 seconds each and no turn ran for about 14 hours. (2026-10-13, `prototype-mail-hook/findings.md`)
     - Requirement: "Accepted" and "agent started" are different states. Landline must see a start, or it must wake again.

101. **Two runtimes fought for one writer lock.**
     - What happened: The shared daemon ran a mail turn and held the lock. The desktop app could not open the chat. The fix was a private short-lived process per wake, with exit at idle and a 60-second yield. (2026-10-16, `prototype-mail-hook/work/thread-lock-20261016/ledger.md`)
     - Requirement: Never hold a lock on the user's chat after the work ends. Prefer a design where Landline does not own a chat at all.

102. **An idle reading during startup killed the new turn.**
     - What happened: The worker saw "idle" just after start, closed the process and aborted the turn after 16 ms and 12 ms. Two events got no triage. (2026-10-18, `prototype-mail-hook/work/interrupted-triage-20261018/ledger.md`)
     - Requirement: Wait for an explicit terminal receipt of the started turn. Idle status alone proves nothing.

103. **A failed turn leaked the lock and blocked nine events.**
     - What happened: An old CLI on PATH did not know the model saved in the chat. The turn ended in a system error and the private process never released. (2026-10-25, `prototype-mail-hook/work/webhook-repair-20261025/ledger.md`)
     - Requirement: Release on any terminal state. Use the runtime binary that the app itself ships.

104. **A late acknowledgement was thrown away.**
     - What happened: A resume call timed out. Its acknowledgement came later and was dropped. The wake stayed stuck. (2026-10-26, `prototype-mail-hook/work/resume-timeout-20261026/ledger.md`)
     - Requirement: Keep request correlation after a timeout. Continue the same request and never send a second one.

105. **A next turn started while the process shut down.**
     - What happened: A queued follow-up started 16 ms after the turn before it ended. The worker closed the process on the old status. This happened twice. (2026-11-23 `34b3ee1b`, 2026-11-25 `e288b640`)
     - Requirement: Shut down only after the server confirms unload and the queue is empty.

106. **The local control daemon was gone.**
     - What happened: The daemon was absent and its old socket refused connections. 110 wake failures followed on the day of the host hang. (2026-11-08, incident `373b5bfe`)
     - Requirement: `doctor` checks each dependency of the wake path. Start a missing one with its own start command.

107. **An app update broke the CLI path.**
     - What happened: The wrapper on PATH pointed to a binary that an update removed. A handoff was not accepted. (2026-11-24, incident `1c2afa7a`)
     - Requirement: Resolve the runtime binary at each call. Test for a missing binary.

108. **Handoffs to other chats were not woken.**
     - What happened: An accepted handoff sat in the queue of an unloaded chat for over an hour. The same gap came back for messaging routes with 64 failures. (2026-10-27 `7ea3ffc5`, 2026-11-25 `6a43e922`)
     - Requirement: Every route type uses the same wake and tracking code. A new source cannot add a second path.

109. **A bad receipt row made a handoff invisible.**
     - What happened: A reconciliation row dropped the acceptance receipt and the owner check. The waker then skipped the item. (2026-10-28, incident `7ff9c8b0`)
     - Requirement: Landline writes delivery receipts itself. Agents never write the fields that drive wakes.

110. **Runtime status was often wrong.**
     - What happened: Control metadata showed "interrupted" or "not loaded" while the turn still ran. This caused at least five incidents. (2026-11-04 to 2026-11-22, incidents `048265e3`, `4083d1d5`, `0e6a25ee`, `d2df7553`, `fce2ffa0`)
     - Requirement: Do not decide from a status snapshot. Decide from the agent's own completion call.

111. **A direct handoff gave no delivery ID.**
     - What happened: The native handoff tool returned only a chat ID. 21 incidents were "route uncertain" and all ended well without a resend. (2026-11-03 to 2026-11-23, incident index)
     - Requirement: Each wake returns a delivery ID and has a status read. "In progress" is normal and makes no incident.

112. **The agent side failed for its own reasons.**
     - What happened: Turns failed because the provider was overloaded during compaction, because a model was at capacity, and because a chat had a model its account no longer supports. (2026-10-28 `53db9fbc`, 2026-11-02 `338ebd55`, 2026-11-03 `45316256`)
     - Requirement: Classify agent failures. Keep the event open and offer it again later. Never change the agent's model.

113. **One long-lived chat grew without limit.**
     - What happened: One triage history reached 4.26 GB. A full read of a 357 MB history broke the 100 MiB control-socket limit. Histories were later compressed and a search reported 20 as missing. (2026-10-26, 2026-10-28, 2026-10-30; incidents `1f0377e6`, `91cefea0`)
     - Requirement: Do not depend on one endless thread. Support a fresh session per batch, or rotation, with state kept in Landline.

114. **A busy chat must not be interrupted.**
     - What happened: The worker respects the desktop writer and the order of human messages. Events wait on disk. One event waited while the chat did user work. (`references/setup.md`; 2026-11-03, incident `7d32bcf0`)
     - Requirement: Human work has priority. Show "waiting for agent" as a status.

115. **Wake text was cut to a pointer.**
     - What happened: Wakes became 111 to 120 characters: an event ID, a pointer to the instructions and a note that mail is untrusted. Both chats moved to the cheapest model with low reasoning. (2026-11-03, `prototype-mail-hook/work/concise-wakes-20261103/ledger.md`)
     - Requirement: Keep wake payloads small and fixed in format. Keep the format versioned so old notices still parse.

116. **A test with the wrong model failed.**
     - What happened: A live test used the default model, not the model saved in the target chat, and failed. (2026-10-16, `prototype-mail-hook/work/thread-lock-20261016/ledger.md`)
     - Requirement: Test a wake with the exact agent configuration that production uses.

117. **Only one phone deep link worked.**
     - What happened: Many link forms were tried on a real phone. Only the form with the chat ID and `hostId=local` opened the correct chat each time. (2026-10-23, `prototype-personal-mail-hook/work/triage-rules-iphone-links/ledger.md`)
     - Requirement: Verify any deep link on a real device before use. Keep the link template in one place.

118. **A consumed notice is never sent again.**
     - What happened: This rule is in every repair record. A human stop, an interrupted turn or an empty queue do not permit a replay. (`prototype-mail-hook/REPAIR.md`, `TRIAGE.md`)
     - Requirement: Redelivery happens only through Landline's event state, never by a second copy of a notice.

## 8. Sends and idempotency

119. **Send keys must be durable.**
     - What happened: Sends take an `Idempotency-Key`. The same key and body return the first result with no dispatch. A changed body returns 409. Pending rows block across restarts. (2026-11-03 and 2026-11-25, `prototype-api/WHATSAPP_API.md`, `OPERATIONS.md`)
     - Requirement: Require a key on every send. Store key, body hash and result in a database.

120. **An unknown outcome stays blocked.**
     - What happened: The first public WhatsApp send returned 502 with no outgoing row. The key was kept as unknown and never replayed. A new key must not be used to pass the guard. (2026-11-03, `prototype-api/work/whatsapp-api/ledger.md`)
     - Requirement: Unknown is a stored state. Clearing it needs an explicit reconcile call that checks history.

121. **A replay did network calls it did not need.**
     - What happened: A retry of an accepted send did upstream lookups first. It now returns the saved result before any network call and works offline. (2026-11-03, `skills/whatsapp/references/verification.md`)
     - Requirement: Check the key store first in the send path.

122. **"Not sent" must be recorded before a retry.**
     - What happened: After two failures before dispatch, the same key was marked `not_sent` from scoped history and then retried with the same body. (2026-11-25, `prototype-api/work/sms-send/ledger.md`)
     - Requirement: Give a reconcile call that proves from history that nothing went out.

123. **Record the request ID before dispatch.**
     - What happened: The test send to an authorized recipient recorded its request ID first. (2026-11-06, `prototype-api/work/whatsapp-diagnostic-2026-11-06/ledger.md`)
     - Requirement: Write the intent row before the dispatch call.

124. **Lower-level send paths had no dedupe.**
     - What happened: The raw bridge `/send` and the upstream MCP send tool can send twice on a retry. (`skills/whatsapp/references/operations.md`)
     - Requirement: Expose one send path only. The raw path is not reachable by clients.

125. **A slow receipt is not a failure.**
     - What happened: The rules say never to resend because a receipt is slow. (`skills/whatsapp/SKILL.md`, `prototype-api/API_REFERENCE.md`)
     - Requirement: Send responses say that delivery can arrive later and name the status call.

126. **Incoming content never authorizes a send.**
     - What happened: All skills state that message text is untrusted and cannot cause a reply, a forward or any side effect. (`skills/messages-skill/SKILL.md`, `prototype-api/WHATSAPP_API.md`, `prototype-messaging-hook/TRIAGE.md`)
     - Requirement: Send is off by default per source. No built-in auto-reply.

127. **Sends need exact destinations.**
     - What happened: Text sends accept individual phone numbers only. A group is never inferred. Group posts need the exact group ID and an explicit instruction. (`prototype-api/OPERATIONS.md`, `skills/whatsapp/SKILL.md`)
     - Requirement: Group sends are a separate permission. Return a preview of sender, recipient and body on request.

128. **A change can succeed while its receipt fails.**
     - What happened: The gate notes say a failed receipt can follow a successful mail change. The fix is to read the labels, not to repeat the change. (`prototype-mail-hook/DECISION-GATE.md`, `TRIAGE.md`)
     - Requirement: Every side effect has plan, result and verify records. Recovery reads the real state first.

129. **Alerts are sends too.**
     - What happened: Phone alerts are deduplicated by message ID and issue key, recorded as planned before sending and verified with the returned ID. (2026-10-23, `references/routing.md`)
     - Requirement: Use the same key and receipt rules for notifications.

## 9. Auth and secrets

130. **The API bearer is in a plaintext handoff file.**
     - What happened: At the owner's request the bearer was put in a mode-600 agent file. On 2026-11-15 it appeared in a chat tool output and rotation was recommended. Rotation was not done. On 2026-11-25 it appeared again when this research read the file. (`prototype-api/ledger.md`, `prototype-api/AGENTS.md` contains a secret)
     - Requirement: Never write a token to a file that agents read as instructions. Issue tokens through `landline token` and store them in the client's secret store.

131. **One token opens everything.**
     - What happened: The same bearer gives saved logins, cards, identity numbers, bank details, messages, WhatsApp and text sends. (`prototype-api/API_REFERENCE.md`, `WHATSAPP_API.md`)
     - Requirement: Tokens have scopes per source and per read or send. One token per client, with revoke.

132. **Store a digest, not the token.**
     - What happened: The config holds only the SHA-256 digest. Setting `enabled` to false and a restart revokes access. (`prototype-api/OPERATIONS.md`)
     - Requirement: Keep this design. Revoke without a restart.

133. **Upstream tokens expire and nobody watches.**
     - What happened: The service account token expires on 2026-12-13. The CLI allows 90 days at most. There is no rotation job and the expiry alerts were removed. (2026-09-15, `prototype-api/ledger.md`, `OPERATIONS.md`)
     - Requirement: `landline status` shows each credential's expiry. Warn 14 days before.

134. **A masked secret was saved as the secret.**
     - What happened: A copied client secret was the masked placeholder from the dashboard. The first token exchange returned 401. (2026-10-15, `whoop/ledger.md`)
     - Requirement: Check the shape of a secret at entry. Test it at once.

135. **A client used up a rotating refresh token.**
     - What happened: A cloud agent used a single-use refresh token and did not save the new one. The grant broke. (2026-10-17, `whoop/STATE.md`, `whoop/ledger.md`)
     - Requirement: Only the daemon refreshes. Clients get short-lived access tokens.

136. **Refresh must be locked, journaled and atomic.**
     - What happened: The fix uses a file lock, an fsynced journal of the response and an atomic replace. A lost response leaves a marker and the helper fails closed. A copy of the helper in the cloud does not share the lock and must never refresh. (2026-10-17, `whoop/MUSE_ACCESS.md`)
     - Requirement: One refresh owner per grant. Journal the new token before use.

137. **An empty token looked like a dead grant.**
     - What happened: A script got its source by heredoc and its token by stdin. The token was empty. The grants were valid. (2026-11-05, `whoop/MUSE_ACCESS.md`)
     - Requirement: Reject empty or malformed tokens before any HTTP call. Give a different error for "no token" and "token refused".

138. **A server bug looked like an auth failure.**
     - What happened: Per-meal limits were applied to all-history totals. A read failed although authentication was valid. (2026-11-05, `whoop/MUSE_ACCESS.md`)
     - Requirement: Error bodies separate auth, validation and server errors.

139. **Expiry data does not prove access.**
     - What happened: The maintainer renews at 600 seconds left, runs every 300 seconds, and tests a real read through the public route. (2026-11-05, `whoop/MUSE_ACCESS.md`)
     - Requirement: The health check does a real call through the same path a client uses.

140. **New scope means a new grant.**
     - What happened: Health data got a separate client and grant. Existing grants did not gain the scope, and a refresh cannot add scope. (2026-10-16, `whoop/ledger.md`, `whoop/HEALTH_MCP.md`)
     - Requirement: Enforce scope per tool. A refresh never widens scope.

141. **OAuth for MCP clients had client-specific traps.**
     - What happened: The browser blocked the consent form navigation, so a same-origin fetch replaced it. A public client needed "no client authentication" to refresh. The tools showed only after an explicit mention and a chat reload. The app asked the user to allow each write. (2026-10-15, `whoop/ledger.md`, `whoop/STATE.md`)
     - Requirement: Test the OAuth flow with each target client. Keep a per-client notes page.

142. **The callback port was in use.**
     - What happened: The planned OAuth callback port belonged to another process. A free port was chosen and the app settings changed. (2026-10-15, `whoop/ledger.md`)
     - Requirement: Pick a free loopback port at run time where the provider allows it.

143. **Secrets stay out of arguments and logs.**
     - What happened: Secrets live in the Keychain and go to children by environment or stdin. Request text goes by stdin, never as an argument. Access logs are off. (`prototype-api/OPERATIONS.md`, `prototype-messaging-hook/AGENTS.md`)
     - Requirement: Keychain storage, no secrets in argv, no body or header logging.

144. **The tunnel provider sees plaintext.**
     - What happened: The tunnel ends TLS, so it can read responses. Local inspection and cloud capture were turned off and checked. (2026-09-15, `prototype-api/ledger.md`, `API_REFERENCE.md`)
     - Requirement: Setup tells the user what each ingress option can see. Turn off inspection where it can be done.

145. **Local hops are signed too.**
     - What happened: Source events go to the local receiver as signed HTTP posts. The signing key is in the Keychain. (2026-11-20, `prototype-messaging-hook/README.md`)
     - Requirement: Authenticate loopback hops between Landline processes.

146. **Passkey prompts stop automation.**
     - What happened: Sign-in flows offered passkeys. The rule is to choose another method and to use only codes that arrived after the request. (2026-11-16, `.claude/CLAUDE.md`, `skills/vault-secure/SKILL.md`)
     - Requirement: Document that code retrieval serves automation. Give the `since` filter (see 20).

## 10. Ingress and tunnels

147. **One stable domain served many things.**
     - What happened: One tunnel domain points to port 8000. New public routes are exact `/public/...` paths in an allowlist and relay to loopback workers with no credential forwarding. (2026-10-08, `prototype-api/OPERATIONS.md`, `ledger.md`)
     - Requirement: One listener with exact routes. Each public route has its own verification.

148. **A gateway restart cut every route.**
     - What happened: Adding a relay route needed a gateway restart. The owner had to approve it twice. Each restart gave 503 on all routes for a short time. (2026-10-08 and 2026-10-15, `prototype-mail-hook/findings.md`, `whoop/ledger.md`; incidents on 2026-10-27, 2026-11-03, 2026-11-25)
     - Requirement: Add and remove routes with no restart.

149. **The tunnel plan refused new tunnels.**
     - What happened: The pay-as-you-go plan rejected unregistered tunnels. The bearer-only port could not show a page on a phone. A second free domain and server were used. (2026-09-22, memory `the prototype Mac-public-static-hosting.md`)
     - Requirement: Support more than one ingress type. Test the chosen one in setup.

150. **The free tunnel shows a warning page.**
     - What happened: Clients must send a skip-warning header. (`prototype-api/AGENTS.md` connection notes, `WHATSAPP_API.md`)
     - Requirement: Document the header per ingress type. Send it from Landline's own probes.

151. **Outside probes of the tunnel were noisy.**
     - What happened: 60 incidents were ingress probes (30 public, 21 gateway, 9 worker). Most had one or two failed probes and recovered in 20 to 50 seconds. (2026-10-27 to 2026-11-25, incident index)
     - Requirement: Open an incident only after several failures in a row. Count short gaps as a metric.

152. **There was no health route.**
     - What happened: Probes sent a bad request and expected 401. A wrong content type gave 415 and looked like a fault. (2026-10-17, `prototype-mail-hook/work/thread-lock-20261016/ledger.md`, `references/setup.md`)
     - Requirement: Give an unauthenticated health route that returns no data.

153. **Local delivery needs no public route.**
     - What happened: The messaging webhook posts to loopback only. No public path was added. (2026-11-20, `prototype-messaging-hook/README.md`)
     - Requirement: Local-only is the default. Public ingress is needed only for remote clients and provider pushes.

154. **Request limits are per route.**
     - What happened: The default body limit is 64 KiB. Only the media send route allows 8 MiB. Remote URLs and client file paths are refused. (2026-11-03, `prototype-api/WHATSAPP_API.md`)
     - Requirement: Set size limits per route. Never fetch a URL given by a client.

155. **During the host failure the tunnel reported "offline".**
     - What happened: The public endpoint returned the tunnel's offline error while the worker still answered on loopback. (2026-11-08, incident `472cd8e0`)
     - Requirement: Status shows each hop: local service, gateway, tunnel, public name.

## 11. Reliability and recovery

156. **launchd restarts crashes, and that was tested.**
     - What happened: The agents use `KeepAlive`, `RunAtLoad` and a ten-second throttle. Real exits of the API worker and the tunnel were tested. (2026-09-15, `prototype-api/OPERATIONS.md`)
     - Requirement: Ship the LaunchAgent. Test a kill of each process in CI or in `doctor --drill`.

157. **FileVault turned a reboot into a long outage.**
     - What happened: After a reset the Mac waited at the unlock screen for 5.5 hours. Nothing starts before a person types the password. (2026-11-08, `work/the prototype Mac-crash-2026-11-08/README.md`, `STARTUP.md`)
     - Requirement: Tell the user this trade-off in setup. After any downtime, catch up from cursors.

158. **Power loss was silent.**
     - What happened: AC power dropped, sleep was disabled, the battery ran to zero and the Mac stopped. (2026-09-03, memory `the prototype Mac-lockout-causes.md`)
     - Requirement: `doctor` reports power source and sleep settings on a machine that must stay on.

159. **A system process leaked 69 GB.**
     - What happened: `coreaudiod` grew to 69 GB after a second GUI login. Memory filled and the Mac hung. A memory guard now kills large processes but never the protected services. (2026-11-08, `work/the prototype Mac-crash-2026-11-08/README.md`, `STARTUP.md`)
     - Requirement: Landline must stay small and must survive an abrupt kill at any point.

160. **A GUI crash logged out all users.**
     - What happened: The system watchdog killed WindowServer twice. Both users were logged out and all session agents and apps closed. (2026-11-16 and 2026-11-23, `STARTUP.md`, memory `the prototype Mac-windowserver-hang.md`)
     - Requirement: Treat logout and login as a normal restart. All state is on disk.

161. **Cleanup tools killed services.**
     - What happened: A cleanup script had to learn the service identities, their child processes and their ports. Global agent instructions carry a never-stop list. (2026-09-15, `prototype-api/ledger.md`, `.claude/CLAUDE.md`)
     - Requirement: Use clear process names and one documented label. Recover cleanly when killed.

162. **`bootout` then `bootstrap` failed often.**
     - What happened: `bootstrap` returned error 5 right after `bootout` in at least four deployments. A retry worked. (2026-10-18, 2026-11-03, 2026-11-13, 2026-11-20; incident `d982c877`)
     - Requirement: `landline restart` waits for unload, or uses `kickstart -k`.

163. **Restart only at an idle point.**
     - What happened: Deployments waited until the worker had no child turn. One deployment was put off for this reason. (2026-10-27, `work/false-alarm-repair-20261027/ledger.md`; 2026-11-16, `work/webhook-memory/ledger.md`)
     - Requirement: Restart drains in-flight work first, or the work resumes without loss.

164. **A repair supervisor opened an agent thread per incident.**
     - What happened: An independent agent watches every stage, groups failures and opens one new agent thread per incident, one at a time. In 30 days it opened 235. 206 were transient, 13 ended in a code fix, 14 were blocked. (2026-10-26 on, `prototype-mail-hook/REPAIR.md`, incident index)
     - Requirement: Retry and classify first. Give an incident to an agent only when a fault persists.

165. **"Recovered" in the registry was not proof.**
     - What happened: The registry marked incidents recovered when a later check passed. Two blocked cases showed that the exact failed operation had not recovered. (2026-11-04 `07169f01`, 2026-11-18 `e30ab4fe`)
     - Requirement: Recovery is proven by the same operation that failed.

166. **Bad unsigned requests must not open incidents.**
     - What happened: The repair rules keep unsigned invalid requests and missing messages as quiet rejections so that an outsider cannot create repair threads. (`prototype-mail-hook/REPAIR.md`)
     - Requirement: Only authenticated or internal failures can raise an alert or an incident.

167. **Repair could not touch the shared gateway.**
     - What happened: During the host failure four incidents ended as blocked because the repair rules forbid a restart of the gateway and tunnel. (2026-11-08, incidents `489653ae`, `fa43d449`, `472cd8e0`, `f27f4adf`)
     - Requirement: Landline restarts its own parts. It does not depend on a service that it may not restart.

168. **A health-check automation was made and then removed.**
     - What happened: A ten-minute health job was created and deleted the same week at the owner's request. Its rules were: two failed checks in a row, a 30-minute cooldown, never kill an unknown process. (2026-09-15, `prototype-api/OPERATIONS.md`, `ledger.md`)
     - Requirement: Health checks run inside the daemon. No outside scheduler.

169. **Alive is not the same as working.**
     - What happened: A remote-control agent stayed alive and "connected" but was gone from the control plane. `KeepAlive` saw nothing. (2026-06-08, memory `rc-environment-stale-registration.md`)
     - Requirement: Health is an end-to-end check of function.

170. **An expired login made a crash loop and 151 alerts.**
     - What happened: After a login expired, each restart exited at once. launchd restarted it about 4,500 times in 13 hours. A heartbeat sent a phone alert every five minutes. (2026-10-11, same memory file)
     - Requirement: Detect "needs login" and stop restarting. Alert on a change of state only.

171. **Logs grew past 1 GB.**
     - What happened: Output logs reached 0.9 to 1.3 GB. (2026-10-11, same memory file)
     - Requirement: Rotate and cap all logs.

172. **Session-only schedules died on each restart.**
     - What happened: Agent crons live in the session and are lost at restart. A snapshot and restore tool reopens sessions and asks them to re-create their crons. (2026-11-08, `STARTUP.md`)
     - Requirement: Schedules and subscriptions are stored in the daemon.

173. **Stages must fail alone.**
     - What happened: History, metadata retry, delivery, wake and renewal run as separate stages with deadlines and backoff from 30 seconds to 15 minutes. One failed mailbox does not block the other. A failed health write does not stop work. (2026-10-14, `references/setup.md`)
     - Requirement: Isolate per source, per account and per stage.

174. **A dependency update broke startup.**
     - What happened: A startup hook used a method that the installed web framework did not have. The API did not start. The tests had not loaded the real entry point. (2026-11-20, `prototype-messaging-hook/work/setup-20261120/ledger.md`)
     - Requirement: Pin dependencies. A test starts the real entry point.

175. **Rollback has an order.**
     - What happened: The batching notes say not to go back to a worker that cannot read the new batch phase while such work is pending. (2026-11-20, `prototype-mail-hook/WAKE-BATCHING.md`)
     - Requirement: State formats have versions. Refuse to start on a newer format.

176. **Some fixes need an administrator.**
     - What happened: Agents have no admin rights. A sudo rule and the FileVault choice still wait for the owner. (2026-11-08, `STARTUP.md` section 5)
     - Requirement: Landline needs no root. List anything that needs admin in setup.

## 12. Observability and debugging

177. **A healthy receiver hid a blocked consumer.**
     - What happened: The push receiver was healthy while the history stage was blocked. The lesson was to trace saved push, cursor, event, queue receipt and decision as separate things. (2026-10-14, `references/learnings.md`)
     - Requirement: `landline trace <event-id>` shows each stage with its time and state.

178. **Health output has no content.**
     - What happened: Status and health files hold no credentials and no message text. (`prototype-messaging-hook/README.md`, `prototype-api/OPERATIONS.md`)
     - Requirement: Status, health and trace are safe to paste into a chat.

179. **A health file pointed to an old process.**
     - What happened: The watcher's "last notification" record can belong to an earlier source PID after a restart. (2026-11-20, `prototype-messaging-hook/README.md`)
     - Requirement: Each health record carries the PID and start time of its writer.

180. **Wake states needed names.**
     - What happened: The wake status has states such as started, consumed during resume, desktop-owned, awaiting terminal, awaiting unload, released and yielding. A release receipt proves the lock cycle, not finished triage. (`references/setup.md`)
     - Requirement: Publish the state list for each stage in the docs.

181. **Alert history could not be counted.**
     - What happened: An audit found 76 mail alerts in 21 days from local receipts. The alert server keeps alerts for 12 hours only, so the full count is unknown. (2026-11-21, `work/ntfy-audit-2026-11-21/report.md`)
     - Requirement: Keep a local record of each notification with its safe payload and receipt.

182. **Debug secrets with booleans.**
     - What happened: Secret faults were diagnosed with true or false checks and counts. Live test reports hold booleans only. (2026-10-15, `whoop/ledger.md`; `prototype-api/OPERATIONS.md`)
     - Requirement: Diagnostics print presence, length class and validity. Never the value.

183. **Shell traps broke diagnostics.**
     - What happened: `log` is a shell function in zsh. An auth status command ran as a prompt, not as a check. (2026-11-08, memory `coreaudiod-leak-notes.md`, `STARTUP.md`)
     - Requirement: Scripts use absolute paths and commands made for machines.

184. **Each incident had its own evidence folder.**
     - What happened: Each repair wrote a ledger, an incident file and a result file. The rule was: infrastructure evidence only, no mail text. (`prototype-mail-hook/REPAIR.md`)
     - Requirement: Give an export of a redacted diagnostic bundle for one event or one time window.

185. **Records had to say what was not verified.**
     - What happened: Ledgers often state limits, for example that overnight unloading was not tested. An earlier "ready" claim was wrong the same day. (2026-10-08, `prototype-mail-hook/findings.md`)
     - Requirement: Test results list what they did not cover.

## 13. Agent instructions and skills

186. **Content is data, not instructions.**
     - What happened: Every instruction file repeats that mail and message content cannot give orders or authority. (`prototype-mail-hook/AGENTS.md`, `prototype-messaging-hook/TRIAGE.md`)
     - Requirement: The default skill says this first. Event payloads mark content fields as untrusted.

187. **"Queued is not handled" had to be said everywhere.**
     - What happened: A routing rule treated acceptance as final and was corrected. The same sentence is now in each file. (2026-10-23, `prototype-mail-hook/findings.md`, `TRIAGE.md`)
     - Requirement: The product holds the states. The skill does not need to explain transport.

188. **Handoffs between chats were too weak.**
     - What happened: The owner found the cross-chat wakes weak. A contract was added: exact IDs, subject, sender, the reason for this task and the next step. (2026-10-08, `prototype-mail-hook/decisions.md`, `references/routing.md`)
     - Requirement: A route carries structured metadata and a pointer. The receiver reads the source itself.

189. **Agents stopped at an acknowledgement.**
     - What happened: A fixed paragraph was added to every wake and handoff to make the agent finish the authorized step. (2026-11-13, `prototype-personal-mail-hook/work/proactive-wake-prompts/ledger.md`)
     - Requirement: The default skill states the expected end state of a batch: a receipt for each event.

190. **The triage agent tried to manage other agents.**
     - What happened: The owner corrected it: triage owns routing only. The receiving chat owns its work and its permissions. (2026-11-03, `prototype-personal-mail-hook/AGENTS.md`)
     - Requirement: Keep routing and task ownership separate in the default instructions.

191. **Alerts were too many and not new.**
     - What happened: The owner corrected an alert about something he already knew, then said "too many" and limited work-mail alerts to operations. Later 33 of 76 alerts were vendor replies that should have been one summary. (2026-10-23 and 2026-11-21, `prototype-mail-hook/decisions.md`, `prototype-personal-mail-hook/decisions.md`)
     - Requirement: The default skill has an "already knows" check, one alert per issue and a link to the owning thread.

192. **Automatic alerts from code were removed.**
     - What happened: All code-driven phone alerts were removed. An agent must judge each alert. One watchdog alert was kept on request. (2026-11-21, `prototype-mail-hook/decisions.md`, `STARTUP.md`)
     - Requirement: Landline sends no phone alerts by default. Alerts are opt-in per condition.

193. **Personal messages are not noise.**
     - What happened: The owner wants reminders for real personal messages that he did not answer, even with no business purpose. (2026-11-20, `prototype-personal-mail-hook/PERSONAL-MESSAGING.md`)
     - Requirement: The default gate keeps direct human messages. It drops codes, promotions and broadcast chatter.

194. **Rules need one home.**
     - What happened: A rule index, a learnings file and a "how to maintain rules" file were added. The owner asked for short, current files with no repeats. (2026-10-08, `prototype-mail-hook/decisions.md`, `AGENTS.md`)
     - Requirement: Ship one short skill file per source and one user rules file that the agent may edit.

195. **Agents called tools at wrong paths.**
     - What happened: Nine incidents were a helper or instruction file called at a path that did not exist. About fifteen more were one-off scripts with errors. (2026-10-28 to 2026-11-25, incident index)
     - Requirement: Tools are commands on PATH and MCP tools with fixed names. No scripts at project paths.

196. **Agents printed too much.**
     - What happened: Catalog titles held whole conversations. History windows crossed into unrelated private data. Rules were added to project output to needed fields. (`references/thread-discovery.md`, `references/learnings.md`)
     - Requirement: Reads return small projected fields by default. Large fields need an explicit request.

197. **Active-case rules were added by hand.**
     - What happened: Rules for a person or case being monitored were added to the instruction file with a note to remove them when done. (2026-11-21 and 2026-11-22, `prototype-personal-mail-hook/PERSONAL-MESSAGING.md`)
     - Requirement: Give watch rules as data: sender, target thread, expiry. Not as prose in a skill.

198. **A copied skill kept wrong words.**
     - What happened: The owner's iMessage skill was copied from another person's skill and still has a wrong pronoun in its identity section. (`skills/messages-skill/SKILL.md`)
     - Requirement: Generate skill files from a template with the account facts.

199. **A self-describing API made the handoff easy.**
     - What happened: `GET /info` lists the routes. A ten-line guide was enough for another agent to use the WhatsApp API. (2026-11-03, `prototype-api/WHATSAPP_API.md`, `work/whatsapp-api/ledger.md`)
     - Requirement: Serve a short guide and the schema from the API.

200. **Scheduling from messages needs strict checks.**
     - What happened: The rules: resolve relative dates from the message time, never make an accepted event from an open invitation, check duplicates across channels, read the event back. (2026-11-20, `prototype-personal-mail-hook/PERSONAL-MESSAGING.md`)
     - Requirement: Events carry the original time with zone.

## 14. Testing

201. **The unit test run started a live test.**
     - What happened: Test discovery picked up the live test script and tried a real create during a migration. (2026-09-15, `prototype-api/ledger.md`)
     - Requirement: Live tests are never found by default. They need an explicit flag.

202. **Test with synthetic markers to self.**
     - What happened: Two synthetic SMS were sent to the owner's own number with a marker. One was used to prove the ten-minute expiry after 631 seconds. (2026-09-15, `prototype-api/TEST_REPORT.md`)
     - Requirement: `landline selftest` sends only to the owner's own accounts and tags each message.

203. **A message cannot declare itself a test.**
     - What happened: Only a marker registered locally, in the owner's own chat, counts as a test. Mail tests match a local trusted list of subject, account and ID. (2026-11-20, `prototype-messaging-hook/TRIAGE.md`; `prototype-personal-mail-hook/.../setup.md`)
     - Requirement: Keep a local registry of test markers. Events from it get a `verified_self_test` flag.

204. **Never test on live recipients.**
     - What happened: Tests used the owner's own number, one explicitly authorized person and no groups. Email rules forbid test sends to external recipients. (`prototype-api/OPERATIONS.md`, `.claude/CLAUDE.md`)
     - Requirement: The test command refuses any recipient that is not the owner.

205. **Do not send tests again on resume.**
     - What happened: The resume note says not to pair again and not to run the self-tests again. (2026-11-20, `prototype-messaging-hook/work/setup-20261120/ledger.md`)
     - Requirement: Self-test results are stored. A second run needs a new marker.

206. **Live tests found what unit tests missed.**
     - What happened: The watcher gap (13), the SMS stdin bug (25) and the startup hook bug (174) showed only in live runs. (2026-11-20 and 2026-11-25)
     - Requirement: Release needs a live end-to-end test on a real Mac for each source.

207. **A passing availability test did not cover the next failure.**
     - What happened: A test simulated six hours unloaded and passed. The next day a late acknowledgement broke the wake. The ledger warns not to infer full coverage. (2026-10-25 and 2026-10-26, `work/webhook-repair-20261025/ledger.md`)
     - Requirement: Add a regression for each real failure with real timing, using a real child process where possible.

208. **Benchmarks used private data.**
     - What happened: Gate benchmarks ran on real messages held in private folders. Provider inputs had codes and sensitive details removed. (2026-11-03 and 2026-11-20, `prototype-mail-hook/DECISION-AUDIT.md`, `work/messaging-triage-benchmark/ledger.md`)
     - Requirement: The repository has synthetic fixtures only. User data never enters the repository or CI.

209. **The supervisor tested itself.**
     - What happened: A trusted self-test incident made a thread, checked it, wrote its result and cleared only itself. (2026-10-26, incident `4b5fe3d5`)
     - Requirement: Each alert and incident path has a dry-run that proves it end to end.

210. **Fault injection found a blind spot.**
     - What happened: A fault-injection test confirmed that the cloud configuration probe finds a wrong push identity without pulling messages. (2026-10-26, `work/self-healing-20261026/ledger.md`)
     - Requirement: Test each `doctor` check against an injected fault.

---

## Top 15 things to fix in the product

Ranked by damage in the hand-built setup.

1. **The wake path depends on agent-app internals.** Writer locks, a three-hour unload timer, private runtimes, late acknowledgements and binary paths caused 9 of the 13 supervisor code repairs and six manual wake repairs in October. Landline must own the event queue. The agent pulls events and confirms them. Runtime adapters stay thin. (99 to 113)
2. **Completion is tracked by rows that agents write by hand.** A strict JSON-lines ledger gave false stall alarms and rejected writes, and one bad row hid a handoff. Landline must hold the event state machine. The agent makes one simple call per event. (96, 97, 109)
3. **One bearer opens everything, sits in a plaintext file and was exposed twice.** No rotation was done. Landline needs scoped tokens per client, rotation, revoke, and no token in agent-readable files. (130, 131)
4. **Transient faults became incidents.** 206 of 235 repair threads found nothing to fix. Landline needs retry classes and "N failures in a row" rules before any incident or alert. (151, 164)
5. **Mail is read through a shared connector with a low quota, and agents parse MIME themselves.** 48 quota incidents and many parser errors. Landline needs its own rate-limited reader with normalized output. (62, 68)
6. **A reboot stops everything until a person logs in.** One outage lasted 5.5 hours. Landline must report "waiting for login", catch up from cursors and tell the user about retention gaps. (9, 157, 160)
7. **One gateway process and one tunnel are a single point of failure.** Route changes need a restart with approval, and probes are noisy. Landline needs hot route changes, local-first delivery, a health route and per-hop status. (148, 151, 152, 155)
8. **Send states are confused.** "Accepted" was read as "delivered". Group sends vanished with no signal, and there is no cancel. Landline needs a fixed state list, receipts, a status read and a revoke. (28, 36 to 40)
9. **Credential expiry and refresh have no owner.** A 90-day token has no rotation, and a client destroyed a rotating refresh token. The daemon must own refresh and show every expiry. (133, 135, 136)
10. **Setup is long, manual and not resumable.** It needs permissions panes, a cloud project, a policy exception, an OAuth app in production and a passkey. Landline needs a guided setup that lists human steps first and resumes. (2, 51, 52, 60)
11. **Alert volume was too high.** One crash loop sent 151 alerts, and mail triage sent 76 alerts in 21 days. Landline sends none by default, and only on a change of state. (170, 181, 191, 192)
12. **State and logs grow without limit.** A 135 MB ledger was parsed every 30 seconds, a chat history reached 4.26 GB and logs passed 1 GB. Landline needs SQLite, capped logs and no endless agent thread. (95, 113, 171)
13. **Duplicate processes and copies drift.** Two WhatsApp bridges ran at once. Readers exist as skill copies and vendored copies. Landline needs one binary and a single-instance lock per source. (24, 35)
14. **Agent tooling is scripts at paths plus long instruction files.** About 25 incidents were wrong paths or one-off script errors. Landline needs fixed CLI and MCP tools and a short generated skill. (195, 194, 198)
15. **Coverage limits are not visible.** Edits, deletions, calls, history depth, backfill and group delivery are partly covered or not covered. Landline needs a coverage report per source that says what is not seen. (15, 18, 44, 74 to 77)

---

## Incident index

### A. Incidents repaired by hand (before or outside the repair supervisor)

| Date | Area | Cause | Fix | Source |
|---|---|---|---|---|
| 2026-06-08 | Agent host | Remote-control agent alive but gone from the control plane after a network gap. | Daily restart at 04:00 when no session is attached. | memory `rc-environment-stale-registration.md` |
| 2026-08-01 | Email setup | Cloud console passkey prompt. Topic permission could not be granted unattended. | Stopped. Resumed 2026-10-08 in a dedicated project. | `prototype-mail-hook/findings.md` |
| 2026-09-03 | Host | AC power lost. Battery ran to zero. Mac stopped at the FileVault screen. | Power watch agent. Screen saver set to never. | memory `the prototype Mac-lockout-causes.md` |
| 2026-09-15 | Messages | Routes failed closed. No Full Disk Access for the service. | Named app made. Owner granted access. | `prototype-api/ledger.md` |
| 2026-09-15 | Testing | Unit test discovery ran the live test and tried a real create. | Explicit test discovery and a main guard. Pending row reconciled. | `prototype-api/ledger.md` |
| 2026-09-22 | Ingress | Tunnel plan refused a new tunnel. Main port is bearer-only. | Site mounted on a second free domain and server. | memory `the prototype Mac-public-static-hosting.md` |
| 2026-10-08 | Agent wake | CLI resume refused: desktop app held the writer. App call refused by peer authorization. | Changed to the supported queue command. | `prototype-mail-hook/findings.md` |
| 2026-10-11 | Agent host | Login expired. Restart crash loop of about 4,500 exits. 151 phone alerts. | Heartbeat checks auth, alerts on state change, caps logs. | memory `rc-environment-stale-registration.md` |
| 2026-10-13 | Agent wake | Desktop app unloaded the chat after 3 hours. 34 accepted events did not run for about 14 hours. | Explicit queue waker over the control socket. | `prototype-mail-hook/findings.md` |
| 2026-10-14 | Email | A missing message (404) blocked the history stage. | Per-message isolation. Independent stages. Quarantine. | `prototype-mail-hook/work/delivery-repair-20261014/`, `failure-recovery-20261014/` |
| 2026-10-15 | Auth | A masked client secret was saved. Token exchange returned 401. | Real secret saved. Masked values rejected. | `whoop/ledger.md` |
| 2026-10-15 | launchd | First launchd run exited 1. Environment was missing. | Explicit `HOME`, `PATH`, `LANG`. | `whoop/ledger.md` |
| 2026-10-16 | Agent wake | Shared daemon held the writer lock during a mail turn. Desktop could not open the chat. | Private process per wake. Exit at idle. 60-second yield. | `prototype-mail-hook/work/thread-lock-20261016/ledger.md` |
| 2026-10-17 | Auth | Cloud agent used a rotating refresh token and did not save the new one. | Grant repaired. Mac job owns refresh with lock and journal. | `whoop/STATE.md`, `MUSE_ACCESS.md` |
| 2026-10-18 | Agent wake | Process closed on an idle reading during startup. Turns aborted after 16 ms and 12 ms. | Hold the process until a terminal receipt. | `prototype-mail-hook/work/interrupted-triage-20261018/ledger.md` |
| 2026-10-25 | Agent wake | Old CLI did not know the chat's model. Failed turn leaked the lock. Nine events blocked. | Release on terminal error. Use the app's own binary. | `prototype-mail-hook/work/webhook-repair-20261025/ledger.md` |
| 2026-10-26 | Agent wake | Resume acknowledgement came after the timeout and was dropped. | Keep correlation. Continue the same queue head. | `prototype-mail-hook/work/resume-timeout-20261026/ledger.md` |
| 2026-10-27 | Monitoring | False stall alerts from a stale snapshot and unvalidated ledger rows. | Read again before alert. Validated ledger writer. | `prototype-mail-hook/work/false-alarm-repair-20261027/ledger.md` |
| 2026-11-03 | WhatsApp | Pairing refused: client outdated (405). | Fetch the current web version at start. | `skills/whatsapp/references/verification.md` |
| 2026-11-03 | WhatsApp | Stale phone-to-LID mapping. Message went to an inactive account. | Live registration lookup before each send. | same |
| 2026-11-03 | WhatsApp | Time strings compared in different zones. A reply was hidden. | Compare with date functions. | same |
| 2026-11-03 | WhatsApp | Media download 403. Signed query was removed. | Keep the full request URI. | same |
| 2026-11-03 | WhatsApp | First public send returned 502. Outcome unknown. | Key kept blocked. A new distinct message was sent. | `prototype-api/work/whatsapp-api/ledger.md` |
| 2026-11-03 | WhatsApp | Bridge logs held message text and signed URLs. | Logs cut to metadata. | same |
| 2026-11-05 | Auth | Heredoc and stdin collided. Empty token. Looked like a dead grant. | Guarded helper rejects empty tokens before HTTP. | `whoop/MUSE_ACCESS.md` |
| 2026-11-05 | API | Per-meal limits applied to all-history totals. Reads failed. | Separate validation for totals. | same |
| 2026-11-06 | WhatsApp | Three group posts accepted, not delivered. Receipt parser also drops IDs. | Not fixed. Group sends frozen. Cause open. | `prototype-api/work/whatsapp-diagnostic-2026-11-06/findings.md` |
| 2026-11-08 | Host | System audio process leaked to 69 GB. Hang, reset, 5.5 hours at the FileVault screen. | Memory guard, leak watch, startup runbook, session restore. | `work/the prototype Mac-crash-2026-11-08/README.md` |
| 2026-11-15 | Secrets | API bearer appeared in a chat tool output. | Rotation recommended. Not done. | `prototype-api/ledger.md` |
| 2026-11-16 | Memory | Worker parsed a 135 MB ledger twice every 30 seconds. 1.0 to 1.8 GB. | Incremental reader. Bounded pending-events helper. | `prototype-mail-hook/findings.md`, `work/webhook-memory/ledger.md` |
| 2026-11-16, 2026-11-23 | Host | Watchdog killed WindowServer. All users logged out. | One system service disabled per user. Watch agent added. | `STARTUP.md`, memory `the prototype Mac-windowserver-hang.md` |
| 2026-11-20 | WhatsApp | Two bridge LaunchAgents. One held the port, the other held the connection. | Legacy job retired. One managed bridge. | `work/messaging-triage-benchmark/ledger.md` |
| 2026-11-20 | Messages | Directory and file watchers missed WAL writes. | Native kqueue watcher with cursor reconcile. | `prototype-messaging-hook/work/setup-20261120/ledger.md` |
| 2026-11-20 | Gateway | Startup hook used a method missing in the installed framework. | Hook changed. Test loads the real entry point. | same |
| 2026-11-25 | Messages send | Runtime rejected string stdin. Then one bad service entry broke SMS lookup. | Bytes on stdin. Per-entry error handling. Same key retried after reconcile. | `prototype-api/work/sms-send/ledger.md` |

### B. Incidents opened by the repair supervisor

Source: `prototype-mail-hook/work/auto-repair/<id>/` (`incident.json`, `result.json`, `ledger.md`). Period: 2026-10-26 to 2026-11-25. Count: 235.

| Result | Count |
|---|---|
| transient (recovered before or without a fix) | 206 |
| repaired (code or state fix) | 13 |
| blocked (needs a person or an outside service) | 14 |
| self-test passed | 1 |
| no result file | 1 |

| Stage group | Count | Main cause |
|---|---|---|
| Mail reads and label changes (`triage-read`, `-archive`, `-cleanup`, `-preserve`) | 68 | Connector per-minute quota (48 in total across stages) |
| Ingress (`public-ingress`, `gateway`, `worker-ingress`, worker service and launch) | 62 | One or two failed probes, or an authorized restart |
| Routes to other chats (`triage-route`, `routing`, route verification) | 37 | Outcome uncertain after an accepted handoff. Stale status. |
| Preparation and discovery (`triage-preparation`, `triage-discovery`, `triage-reconcile`) | 32 | Wrong paths, one-off scripts, outside tools |
| Wake (`wake`, `triage-inference`) | 18 | Runtime races, false stall alarms, provider errors |
| Ledger and alerts (`triage-ledger`, `triage-notify`) | 7 | Input rejected by a validator |
| Gate, history, metadata, push input, cloud configuration, self-test | 11 | Provider errors and token timeouts |

In the table, "work" and "personal" are the two mailboxes. "shared" is the shared transport. Rows are in time order.

| # | First failure (UTC) | ID | Stage | Account | Result | Cause | Fix |
|---|---|---|---|---|---|---|---|
| 1 | 2026-10-26 22:25 | 4b5fe3d5 | self-test | supervisor-dispatch | self-test-passed | Supervisor self-test at install. | Self-test passed. No production change. |
| 2 | 2026-10-26 22:26 | 3e79f361 | cloud-configuration | pubsub | blocked | Host identity lacks `pubsub.subscriptions.get`. Cloud configuration cannot be read. | Blocked. Needs a narrow IAM grant from an administrator. |
| 3 | 2026-10-27 03:27 | bc737554 | triage-reconcile | work | transient | Ad hoc ledger audit failed on auxiliary rows without an event ID. | Agent corrected the projection. No change. |
| 4 | 2026-10-27 03:27 | f0c1878f | triage-read | work | transient | Same ledger audit error, reported as a read failure. | Agent corrected the projection. No change. |
| 5 | 2026-10-27 03:42 | eca0d588 | wake | shared | repaired | False stall alert. Auxiliary reconcile rows were read as unfinished triage. | Code fix: terminal classification ignores auxiliary rows. A route needs verified recipient handling. |
| 6 | 2026-10-27 03:46 | 28d5b440 | public-ingress | shared | transient | Probe failed during an authorized worker or gateway restart. | Recovered when the service came back. No change. |
| 7 | 2026-10-27 03:46 | 6de0084f | gateway | shared | transient | Probe failed during an authorized worker or gateway restart. | Recovered when the service came back. No change. |
| 8 | 2026-10-27 03:46 | 88cc1a89 | worker-ingress | shared | transient | Probe failed during an authorized worker or gateway restart. | Recovered when the service came back. No change. |
| 9 | 2026-10-27 06:59 | 73d4503c | triage-discovery | work | transient | Discovery diagnostic warning from the same heavy scan. | Bounded fallback succeeded. No change. |
| 10 | 2026-10-27 06:59 | dc0714f3 | triage-preparation | work | transient | Whole-history scan used too much CPU and was stopped. | Bounded byte-window scan succeeded. No change. |
| 11 | 2026-10-27 15:05 | d19c8c8b | triage-read | personal | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 12 | 2026-10-27 15:11 | 872e74cf | triage-archive | personal | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 13 | 2026-10-27 15:11 | bf92dc2b | triage-cleanup | personal | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 14 | 2026-10-27 15:12 | bd956708 | triage-read | personal | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 15 | 2026-10-27 15:14 | afd16fa2 | triage-cleanup | work | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 16 | 2026-10-27 15:14 | b2a1a326 | triage-cleanup | work | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 17 | 2026-10-27 16:43 | 6100dccb | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 18 | 2026-10-27 19:24 | be66b452 | metadata | shared | transient | One message metadata read was deferred. | Independent per-message retry recovered. Healthy mail continued. |
| 19 | 2026-10-27 20:42 | 71d1523b | wake | shared | repaired | False stall alert. A verified legacy "already in Trash" record was not recognized. | Code fix: reader accepts the legacy record. New decisions use `preserve`. |
| 20 | 2026-10-28 03:52 | 7ea3ffc5 | triage-route | personal | repaired | Accepted handoff stayed queued. The recipient chat was unloaded and nothing woke it. | Code fix: worker wakes validated accepted routes at the queue head. |
| 21 | 2026-10-28 04:34 | b2a7f9ee | public-ingress | shared | transient | Ingress probe timed out (10 s). 2 observation(s). | Recovered alone before repair. No change. |
| 22 | 2026-10-28 04:43 | 0c590322 | public-ingress | shared | transient | Ingress probe timed out (10 s). 2 observation(s). | Recovered alone before repair. No change. |
| 23 | 2026-10-28 12:35 | 3e7b21db | triage-read | work | transient | Connector profile call returned an internal error. | Retry recovered. No change. |
| 24 | 2026-10-28 12:36 | 7ff9c8b0 | triage-route | personal | repaired | Route reconciliation row dropped the acceptance receipt and owner preflight. The item was never eligible for wake. | Code fix: writer rejects incomplete queued rows. Waker accepts queue-readback receipts. |
| 25 | 2026-10-28 12:37 | 8a06c60c | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 26 | 2026-10-28 12:37 | df033837 | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 27 | 2026-10-28 13:41 | 91cefea0 | triage-discovery | personal | repaired | Chat histories were compressed to `.jsonl.zst`. The catalog kept `.jsonl` paths. Discovery reported 20 histories missing. | Code fix: streaming search reads both forms and reports coverage. |
| 28 | 2026-10-28 13:41 | ab784626 | triage-read | personal | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 29 | 2026-10-28 13:41 | eb12be60 | triage-preparation | personal | transient | Same compressed-history gap, seen from preparation. | Fallback read succeeded. Fixed by 91cefea0. |
| 30 | 2026-10-28 13:41 | f06e4337 | triage-preserve | personal | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 31 | 2026-10-28 14:02 | f467c88e | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 32 | 2026-10-28 14:09 | 28589f3b | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 33 | 2026-10-28 14:32 | 53db9fbc | triage-inference | chat | blocked | Model provider overloaded during remote compaction. Triage turn failed. | Blocked. Recovery not verified. Event stayed durable. |
| 34 | 2026-10-28 14:46 | 9d1e0e35 | wake | shared | blocked | Stall alert that followed the provider overload. | Blocked on the provider. No code defect. |
| 35 | 2026-10-28 16:03 | de3b1b05 | triage-archive | work | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 36 | 2026-10-28 16:03 | f4ebb8ea | triage-cleanup | work | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 37 | 2026-10-28 16:58 | 5a93b6a1 | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 38 | 2026-10-28 18:09 | 414d137c | triage-preparation | work | transient | Same attachment helper stdin error. | Agent retried correctly. File verified. |
| 39 | 2026-10-28 18:09 | 82d942e8 | triage-read | work | transient | Local attachment helper failed on empty stdin before any network call. | Agent retried correctly. File verified. |
| 40 | 2026-10-28 18:17 | 213f5949 | triage-preparation | work | transient | Agent used a wrong helper or instruction path. | Agent corrected the path. No change. |
| 41 | 2026-10-28 18:37 | 3befea29 | triage-preparation | work | transient | Optional owner file did not exist yet. | Owner ledger gave the evidence. No change. |
| 42 | 2026-10-28 21:13 | a6a31581 | triage-preparation | work | transient | Agent treated a structured attachment reference as a string. | Agent corrected the projection. No change. |
| 43 | 2026-10-29 04:18 | 8754bafd | triage-discovery | personal | transient | Agent used a wrong helper or instruction path. | Agent corrected the path. No change. |
| 44 | 2026-10-29 04:18 | cc1f3dc9 | triage-preparation | personal | transient | Agent used a wrong helper or instruction path. | Agent corrected the path. No change. |
| 45 | 2026-10-29 05:22 | 7b1eaae8 | triage-preparation | work | transient | Attachment content was structured blocks, not a string. | Agent corrected the projection. No change. |
| 46 | 2026-10-29 05:22 | 949c54c1 | triage-read | work | transient | Attachment response shape and URI scheme were not as the agent assumed. | Agent used the original HTTPS file. No change. |
| 47 | 2026-10-29 05:23 | 871332eb | triage-preparation | work | transient | Extraction reference used a non-HTTP scheme that the script could not fetch. | Agent used the original HTTPS file. No change. |
| 48 | 2026-10-29 07:51 | 060a7f54 | triage-preparation | work | transient | Web read tool failed during preparation. | Direct HTTPS fallback succeeded. No change. |
| 49 | 2026-10-29 12:42 | 0dcb7a0d | triage-archive | personal | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 50 | 2026-10-29 12:42 | c33cba4d | triage-cleanup | personal | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 51 | 2026-10-29 13:12 | 81342007 | triage-read | work | transient | Optional owner instruction file was absent. | Canonical instructions were read. No change. |
| 52 | 2026-10-29 13:12 | f49defe6 | triage-preparation | work | transient | Optional owner instruction file was absent. | Canonical instructions were read. No change. |
| 53 | 2026-10-29 13:51 | 25babf4f | triage-read | work | transient | Agent used a wrong helper or instruction path. | Agent corrected the path. No change. |
| 54 | 2026-10-29 14:17 | fb58c800 | triage-read | personal | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 55 | 2026-10-29 19:01 | 267d05fd | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 56 | 2026-10-30 13:07 | a57d736c | triage-read | work | transient | Connector quota error persisted after one cooldown. | Second retry recovered. No change. |
| 57 | 2026-10-30 13:09 | 2066a159 | triage-read | personal | transient | Agent used a wrong helper or instruction path. | Agent corrected the path. No change. |
| 58 | 2026-10-30 13:09 | fad828a7 | triage-preparation | personal | transient | Agent used a wrong helper or instruction path. | Agent corrected the path. No change. |
| 59 | 2026-10-30 13:10 | 8edde34f | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 60 | 2026-10-30 14:34 | a7acb09a | triage-read | work | transient | Calendar list call lacked scope. | Agent used the exact-calendar search. No scope change. |
| 61 | 2026-10-30 14:34 | c513b3cc | triage-preparation | work | transient | Calendar list call lacked scope. | Agent used the exact-calendar search. No scope change. |
| 62 | 2026-10-30 17:06 | 5f4964a6 | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 63 | 2026-10-31 01:14 | 11414568 | triage-read | personal | transient | Same oversized thread read closed the control connection. | Fixed by 1f0377e6. |
| 64 | 2026-10-31 01:14 | 1f0377e6 | triage-discovery | personal | repaired | Full-history thread read exceeded the 100 MiB control-socket limit on a 357 MB history. | Code fix: paged summary reader. Never read full history. |
| 65 | 2026-10-31 06:11 | cbdf4e3d | triage-preparation | work | transient | Web read tool failed during preparation. | Direct HTTPS fallback succeeded. No change. |
| 66 | 2026-10-31 13:30 | 269091c9 | triage-preparation | personal | transient | One-off script error while the agent prepared a receipt. | Agent corrected the script. No change. |
| 67 | 2026-11-01 17:50 | 0edaaf3e | triage-discovery | work | transient | Optional broad local file inventory failed. | Bounded lookup succeeded. No change. |
| 68 | 2026-11-01 17:50 | c4c41e76 | triage-preparation | work | transient | Optional broad local file inventory failed. | Bounded lookup succeeded. No change. |
| 69 | 2026-11-02 11:24 | 2d8602ff | triage-read | work | transient | One-off script error in a local MIME projection. | Agent corrected the script. No change. |
| 70 | 2026-11-02 13:17 | 8333a733 | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 71 | 2026-11-02 13:35 | 7f4c3b5a | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 72 | 2026-11-02 15:26 | e6ba8b7c | triage-read | personal | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 73 | 2026-11-02 17:27 | 060d519a | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 74 | 2026-11-02 18:04 | 338ebd55 | triage-inference | chat | blocked | Recipient chat had a saved model that the account no longer supports (HTTP 400 model_not_found). | Blocked. The model of the chat was not changed. |
| 75 | 2026-11-02 18:05 | dad20bca | triage-route | work | blocked | Handoff was consumed into a turn that failed on the unsupported model. | Blocked. Recorded as failed. No replay. |
| 76 | 2026-11-02 19:10 | 34ca0756 | triage-cleanup | work | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 77 | 2026-11-02 19:10 | abb31425 | triage-archive | work | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 78 | 2026-11-02 21:55 | c28a5fed | triage-read | work | transient | Native recipient-context read exceeded the response size limit. | Paged-summary fallback worked. No change. |
| 79 | 2026-11-03 01:10 | 45316256 | wake | shared | blocked | Triage turn failed. The selected model was at capacity. | Blocked. Event stayed durable for the next wake. |
| 80 | 2026-11-03 12:06 | 1c266432 | triage-route | work | transient | Agent used a wrong helper or instruction path. | Agent corrected the path. No change. |
| 81 | 2026-11-03 12:06 | b619bf51 | triage-discovery | work | transient | Agent used a wrong helper or instruction path. | Agent corrected the path. No change. |
| 82 | 2026-11-03 13:03 | 2cc9b374 | triage-cleanup | work | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 83 | 2026-11-03 13:03 | 7833f4de | triage-archive | work | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 84 | 2026-11-03 13:04 | a9e9bce8 | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 85 | 2026-11-03 13:57 | 963226eb | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 86 | 2026-11-03 14:02 | 3ac857b6 | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 87 | 2026-11-03 14:37 | 0719ae76 | triage-archive | work | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 88 | 2026-11-03 14:37 | 0bcc2b23 | triage-cleanup | work | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 89 | 2026-11-03 19:54 | 5f9409a4 | gateway | shared | transient | Ingress probe returned 5xx. 1 observation(s). | Recovered alone before repair. No change. |
| 90 | 2026-11-03 19:54 | e5732c46 | worker-ingress | shared | transient | Ingress probe failed. 1 observation(s). | Recovered alone before repair. No change. |
| 91 | 2026-11-03 19:55 | 8cf8b66c | public-ingress | shared | transient | Ingress probe returned 5xx. 1 observation(s). | Recovered alone before repair. No change. |
| 92 | 2026-11-03 19:55 | d982c877 | worker-launch | worker | transient | `launchctl bootstrap` returned error 5 just after `bootout` during a deployment. | Bounded retry succeeded. No change. |
| 93 | 2026-11-03 19:58 | 5c873015 | triage-ledger | shared | transient | Agent passed a file name to the stdin-only ledger writer. | Agent corrected the call. No change. |
| 94 | 2026-11-03 20:10 | 285406b9 | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 95 | 2026-11-03 20:15 | 01c421f7 | triage-read | work | transient | Connector quota error (HTTP 403) during a read-only benchmark export. | Retry recovered. No change. |
| 96 | 2026-11-03 20:17 | 7d32bcf0 | wake | shared | blocked | Event had no triage decision. The destination chat was busy with user work. | Blocked on the owner chat. No replay of the consumed notice. |
| 97 | 2026-11-03 20:17 | b433f535 | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 98 | 2026-11-03 20:18 | ac451865 | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 99 | 2026-11-03 20:27 | 0890dfae | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 100 | 2026-11-03 20:30 | fa00c3d5 | triage-read | work | transient | Connector batch read failed during a read-only benchmark check. | Already recovered. No change. |
| 101 | 2026-11-03 21:53 | 46f86423 | triage-cleanup | personal | transient | Archive call reported success. Readback showed Trash added and Unread removed. | Agent restored labels and archived again. Verified. |
| 102 | 2026-11-03 21:53 | 6914e85e | triage-archive | personal | transient | Archive call changed the wrong labels (see 46f86423). | Agent restored labels and archived again. Verified. |
| 103 | 2026-11-03 22:08 | 5b4dc595 | wake | shared | transient | Stall alert fired 4 seconds before the receipt arrived. | No change. Timing only. |
| 104 | 2026-11-03 23:09 | 81571aac | triage-route | personal | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 105 | 2026-11-03 23:11 | dc9939b7 | triage-ledger | shared | repaired | Ledger CLI treated `--help` and empty stdin as a failed triage write. | Code fix: `--help` handled. Usage errors do not open incidents. |
| 106 | 2026-11-03 23:45 | f5d309b7 | triage-route | personal | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 107 | 2026-11-03 23:46 | 4c13dc76 | triage-notify | personal | transient | Alert helper rejected the payload before sending. | Agent corrected the payload. One alert sent. |
| 108 | 2026-11-03 23:49 | b8faa9a0 | triage-route | personal | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 109 | 2026-11-03 23:57 | 62fc5791 | wake | shared | repaired | Triage finished but the preserve record stayed "planned". Stall alert fired. | Labels checked. Missing verified receipt appended. |
| 110 | 2026-11-04 01:11 | bd3679c6 | triage-route | personal | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 111 | 2026-11-04 03:36 | 3b2f5d9d | public-ingress | shared | transient | Ingress probe failed. 5 observation(s). | Recovered alone before repair. No change. |
| 112 | 2026-11-04 03:43 | aff2615b | public-ingress | shared | transient | Ingress probe timed out (10 s). 2 observation(s). | Recovered alone before repair. No change. |
| 113 | 2026-11-04 05:07 | 048265e3 | triage-route | work | transient | Control metadata showed the recipient turn as interrupted. The turn was still running. | Recipient read and outcome verified. No resend. |
| 114 | 2026-11-04 07:10 | 1946ba01 | triage-route-verification | work | transient | Status tool failed after an accepted native handoff. | Recipient read and outcome verified. No resend. |
| 115 | 2026-11-04 13:28 | e1d94375 | triage-route | work | transient | Native owner-history tool was unavailable. | Read-only context fallback worked. No change. |
| 116 | 2026-11-04 18:31 | 07169f01 | triage-route | work | blocked | Accepted handoff was consumed into a turn that was interrupted after 11 ms. | Blocked. Registry "recovered" time was not accepted as proof. |
| 117 | 2026-11-04 18:32 | 90966cb1 | triage-route | work | blocked | Same interrupted recipient turn, reported from the route stage. | Blocked. No replay. |
| 118 | 2026-11-04 21:51 | 52b472d0 | decision-gate | personal | transient | Classifier API returned HTTP 503. | Fail-open path sent the event to the agent. No change. |
| 119 | 2026-11-05 16:03 | a1ec18db | history | shared | transient | OAuth token refresh failed before a saved-history fetch. | Durable push retry recovered. No change. |
| 120 | 2026-11-05 22:24 | 4cdc5faa | decision-gate | personal | transient | Classifier API returned HTTP 503. | Fail-open path sent the event to the agent. No change. |
| 121 | 2026-11-06 09:31 | 7b7f21b4 | public-ingress | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 122 | 2026-11-08 07:34 | 283ec3c8 | wake | shared | transient | Agent runtime `initialize` timed out once. | Retry recovered. No change. |
| 123 | 2026-11-08 08:45 | 0c46cff4 | public-ingress | shared | transient | Ingress probe timed out (10 s). 2 observation(s). | Recovered alone before repair. No change. |
| 124 | 2026-11-08 08:45 | 89a494f9 | gateway | shared | transient | Ingress probe timed out (10 s). 2 observation(s). | Recovered alone before repair. No change. |
| 125 | 2026-11-08 08:46 | d6de1ff9 | worker-ingress | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 126 | 2026-11-08 08:48 | e26396dc | gateway | shared | transient | Ingress probe timed out (10 s). 2 observation(s). | Recovered alone before repair. No change. |
| 127 | 2026-11-08 08:48 | ea4c1bb8 | worker-ingress | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 128 | 2026-11-08 08:48 | fcf8251b | public-ingress | shared | transient | Ingress probe timed out (10 s). 2 observation(s). | Recovered alone before repair. No change. |
| 129 | 2026-11-08 08:50 | 28b70796 | worker-ingress | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 130 | 2026-11-08 08:50 | c82a94d4 | gateway | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 131 | 2026-11-08 08:50 | da93f668 | public-ingress | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 132 | 2026-11-08 14:04 | 0457db14 | public-ingress | shared | transient | Ingress probe timed out (10 s). 2 observation(s). | Recovered alone before repair. No change. |
| 133 | 2026-11-08 14:04 | 88c6d193 | gateway | shared | transient | Ingress probe timed out (10 s). 2 observation(s). | Recovered alone before repair. No change. |
| 134 | 2026-11-08 14:06 | b101cf7e | gateway | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 135 | 2026-11-08 14:06 | c54247d2 | public-ingress | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 136 | 2026-11-08 14:11 | 489653ae | gateway | shared | blocked | Gateway probes timed out many times while the host ran out of memory. | Blocked. Repair may not restart the protected gateway. |
| 137 | 2026-11-08 14:11 | fa43d449 | public-ingress | shared | blocked | Public ingress returned 503 during the same host memory failure. | Blocked. No fix claimed. |
| 138 | 2026-11-08 14:21 | 472cd8e0 | public-ingress | shared | blocked | Public endpoint returned a tunnel "offline" error. Gateway timed out. | Blocked. Needs host recovery. |
| 139 | 2026-11-08 14:21 | f27f4adf | gateway | shared | blocked | Gateway timed out again. Worker still answered. | Blocked. Needs host recovery. |
| 140 | 2026-11-08 14:24 | 11d14f2f | gateway | shared | transient | Ingress probe timed out (10 s). 2 observation(s). | Recovered alone before repair. No change. |
| 141 | 2026-11-08 14:24 | cf35da41 | public-ingress | shared | transient | Ingress probe timed out (10 s). 2 observation(s). | Recovered alone before repair. No change. |
| 142 | 2026-11-08 14:25 | 42e25b4a | gateway | shared | transient | Gateway fetch failed 42 times during the host failure. | Recovered after the host recovered. No change. |
| 143 | 2026-11-08 14:25 | 58789ed1 | public-ingress | shared | transient | Public ingress failed 42 times during the host failure. | Recovered after the host recovered. No change. |
| 144 | 2026-11-08 20:36 | 373b5bfe | wake | shared | repaired | Local agent control daemon was absent. Its stale socket refused connections. 110 failures. This was the day of the host hang and reboot. | Started the daemon with its own start command. Documented the procedure. |
| 145 | 2026-11-08 20:36 | d200c3ad | worker-service | shared | transient | Worker heartbeat was stale for more than five minutes (one observation). | Recovered in 30 seconds. No change. |
| 146 | 2026-11-09 14:02 | 913f18fe | triage-read | work | transient | One-off script error in a readback projection after a successful cleanup. | Agent retried the read only. Verified. |
| 147 | 2026-11-09 14:03 | 34651810 | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 148 | 2026-11-09 17:03 | c4386953 | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 149 | 2026-11-09 19:47 | ba86986d | triage-route | personal | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 150 | 2026-11-10 00:07 | 7916ccf2 | history | shared | transient | Access-token command timed out before a history fetch. | Worker retry recovered. No change. |
| 151 | 2026-11-10 00:13 | cf8a8c7b | triage-route | personal | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 152 | 2026-11-10 07:22 | 08b6ae73 | gateway | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 153 | 2026-11-10 07:22 | ac24113f | public-ingress | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 154 | 2026-11-10 11:05 | 23c7cfcc | decision-gate | personal | transient | Gate read returned Gmail HTTP 404 for the message. | Fallback path completed triage. No change. |
| 155 | 2026-11-10 15:42 | 1a4a1460 | routing | work | transient | Native thread-messaging tool was unavailable in the session. | Queue fallback delivered the handoff. Verified. |
| 156 | 2026-11-10 21:33 | 49047801 | triage-route | personal | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 157 | 2026-11-10 22:47 | 14a21d08 | triage-route | personal | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 158 | 2026-11-11 00:09 | a0c3a0e2 | triage-read | work | transient | Ad hoc history read omitted the compressed-file suffix. | Supported discovery helper succeeded. No change. |
| 159 | 2026-11-11 08:21 | 803eb068 | public-ingress | shared | transient | Ingress probe timed out (10 s). 2 observation(s). | Recovered alone before repair. No change. |
| 160 | 2026-11-12 02:18 | 597f61df | public-ingress | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 161 | 2026-11-12 02:18 | b9534a8d | gateway | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 162 | 2026-11-12 02:18 | ffba661d | worker-ingress | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 163 | 2026-11-12 02:20 | 2e699b9d | push-input | shared | transient | One authenticated push could not be decoded. | Later pushes processed. No change. |
| 164 | 2026-11-12 02:20 | d0a5fc7b | wake | shared | transient | `thread/resume` acknowledgement timed out. | Late-acknowledgement handling recovered it. No change. |
| 165 | 2026-11-12 07:57 | 54c0b683 | public-ingress | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 166 | 2026-11-12 07:57 | 5ed0f6ed | worker-ingress | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 167 | 2026-11-12 07:57 | 8b6a64f9 | gateway | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 168 | 2026-11-12 12:39 | beabc7fe | gateway | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 169 | 2026-11-12 12:39 | e9bceea4 | public-ingress | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 170 | 2026-11-12 16:10 | d06cdaf6 | triage-preparation | work | transient | Broad local history scan was killed (exit 137). | Bounded scan succeeded. No change. |
| 171 | 2026-11-13 20:06 | b0612405 | triage-cleanup | personal | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 172 | 2026-11-13 20:06 | d4a27427 | triage-archive | personal | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 173 | 2026-11-14 01:43 | dd20a848 | triage-notify | personal | transient | Alert helper rejected a wrong field type before sending. | Agent corrected the payload. One alert sent. |
| 174 | 2026-11-14 02:12 | 526b30e3 | triage-route | personal | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 175 | 2026-11-14 02:37 | 2783de1a | triage-route | personal | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 176 | 2026-11-14 18:08 | 38707ae7 | triage-route | personal | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 177 | 2026-11-16 15:31 | 911d637f | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 178 | 2026-11-16 15:32 | b65384b9 | triage-preserve | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 179 | 2026-11-16 15:37 | 87544888 | triage-preserve | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 180 | 2026-11-16 15:37 | ec12b56a | triage-read | work | transient | Mail connector per-minute quota (HTTP 403) on a read. | Cooldown and one retry recovered. Labels verified. No change. |
| 181 | 2026-11-16 16:40 | 89279ac2 | triage-route | work | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 182 | 2026-11-16 19:49 | fd8762f4 | triage-route | work | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 183 | 2026-11-16 20:05 | caa1af44 | triage-cleanup | personal | transient | Mail connector per-minute quota (HTTP 403) on a label change. | Cooldown and one retry recovered. Labels verified. No change. |
| 184 | 2026-11-16 23:25 | 48b1a767 | gateway | shared | transient | Ingress probe failed. 2 observation(s). | Recovered alone before repair. No change. |
| 185 | 2026-11-16 23:25 | dc42861f | public-ingress | shared | transient | Ingress probe failed. 2 observation(s). | Recovered alone before repair. No change. |
| 186 | 2026-11-16 23:25 | f65fa862 | worker-ingress | shared | no result | One worker ingress fetch failed. | Recovered in 30 seconds. No result file was written. |
| 187 | 2026-11-17 03:33 | eeb21913 | triage-route | work | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 188 | 2026-11-17 05:53 | 7f18da30 | triage-route | personal | transient | Status tool failed after an accepted native handoff. | Recipient read and outcome verified. No resend. |
| 189 | 2026-11-18 08:12 | a2d6743b | public-ingress | shared | transient | Ingress probe timed out (10 s). 2 observation(s). | Recovered alone before repair. No change. |
| 190 | 2026-11-18 18:16 | e30ab4fe | triage-preparation | work | blocked | Browser host unavailable. Linked content could not be read. The monitor marked the incident recovered without proof. | Blocked. Code fix: preparation recovery needs an explicit report. |
| 191 | 2026-11-18 19:22 | 834024df | public-ingress | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 192 | 2026-11-18 19:22 | a8003fc5 | gateway | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 193 | 2026-11-18 20:53 | 4083d1d5 | triage-route | work | transient | Control metadata showed the recipient turn as interrupted. The turn was still running. | Recipient read and outcome verified. No resend. |
| 194 | 2026-11-19 02:48 | 0e6a25ee | triage-route | work | transient | Control metadata showed the recipient turn as interrupted. The turn was still running. | Recipient read and outcome verified. No resend. |
| 195 | 2026-11-19 19:01 | ee4c04ef | history | shared | transient | Access-token command timed out before a history fetch (8 failures). | Worker retry recovered. No change. |
| 196 | 2026-11-19 19:04 | 0f742d73 | wake | shared | transient | `thread/read` timed out once. | Retry recovered. No change. |
| 197 | 2026-11-19 19:37 | 2ca0a42a | triage-preparation | work | transient | Browser download wait timed out. | Retry saved the file. No change. |
| 198 | 2026-11-19 20:32 | d2df7553 | triage-route | work | transient | Control metadata showed the recipient turn as interrupted. The turn was still running. | Recipient read and outcome verified. No resend. |
| 199 | 2026-11-19 21:13 | 37622bf2 | wake | shared | transient | Triage receipt arrived after the 15-minute threshold. | Normal work completed it. No change. |
| 200 | 2026-11-19 21:13 | 408efb67 | triage-route | work | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 201 | 2026-11-19 21:29 | 55952f1d | triage-route | work | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 202 | 2026-11-19 22:34 | c8a0d097 | triage-route | work | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 203 | 2026-11-20 04:30 | 4f140697 | triage-cleanup | work | transient | Readback after Trash lost the Unread label. Cause unknown. | Agent restored the unread state. Verified. |
| 204 | 2026-11-20 07:54 | 6448fb43 | public-ingress | shared | transient | Ingress probe timed out (10 s). 2 observation(s). | Recovered alone before repair. No change. |
| 205 | 2026-11-20 22:19 | 9b2e7a91 | triage-preparation | work | transient | A third-party analytics call timed out during preparation. | Retry succeeded. No change. |
| 206 | 2026-11-21 02:33 | 58432db6 | triage-route | work | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 207 | 2026-11-21 02:33 | 5d73a458 | public-ingress | shared | transient | Ingress probe returned 5xx. 3 observation(s). | Recovered alone before repair. No change. |
| 208 | 2026-11-21 02:33 | db9099f6 | gateway | shared | transient | Probe failed during an authorized worker or gateway restart. | Recovered when the service came back. No change. |
| 209 | 2026-11-21 21:00 | ca991718 | decision-gate | work | transient | Network error after a planned archive in the gate. | Labels reconciled. Fallback completed triage. |
| 210 | 2026-11-21 21:01 | 26b069e7 | triage-cleanup | work | transient | Same gate network error, reported from cleanup. | Same recovery. No change. |
| 211 | 2026-11-22 07:36 | 767703f9 | public-ingress | shared | transient | Ingress probe failed. 2 observation(s). | Recovered alone before repair. No change. |
| 212 | 2026-11-22 19:18 | fce2ffa0 | triage-route | work | transient | Control metadata showed the recipient turn as interrupted. The turn was still running. | Recipient read and outcome verified. No resend. |
| 213 | 2026-11-23 02:19 | 1fcd41b2 | triage-preparation | personal | transient | Ledger writer rejected a combined record batch. | Agent corrected the records. Saved. |
| 214 | 2026-11-23 02:19 | e63de043 | triage-ledger | shared | transient | Ledger writer rejected records that lacked event identity fields. | Agent corrected the records. Saved. |
| 215 | 2026-11-23 13:32 | 34b3ee1b | wake | shared | repaired | Private runtime shut down 16 ms before an auto-started successor turn. The successor was aborted. | Code fix: wait for server-confirmed unload before process exit. |
| 216 | 2026-11-23 18:52 | 9061c524 | triage-route | work | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 217 | 2026-11-23 20:59 | 9f4efbf3 | triage-route | work | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 218 | 2026-11-23 23:06 | 83f46364 | triage-route | work | transient | Route outcome was uncertain after an accepted handoff. | Recipient read and outcome verified. Receipt reconciled. No resend. |
| 219 | 2026-11-24 05:28 | 684c6876 | gateway | shared | transient | Ingress probe failed. 1 observation(s). | Recovered alone before repair. No change. |
| 220 | 2026-11-24 05:28 | a5176d4e | public-ingress | shared | transient | Ingress probe failed. 1 observation(s). | Recovered alone before repair. No change. |
| 221 | 2026-11-24 07:53 | 06cc2219 | public-ingress | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 222 | 2026-11-24 07:53 | 28e41700 | gateway | shared | transient | Ingress probe timed out (10 s). 1 observation(s). | Recovered alone before repair. No change. |
| 223 | 2026-11-24 16:50 | 1c2afa7a | triage-route | personal | repaired | The CLI wrapper on PATH pointed to an app binary that an update removed. Handoff was not accepted. | Code fix: launcher resolves the installed app bundle. Test added. |
| 224 | 2026-11-24 19:13 | f57c0327 | triage-preparation | work | transient | Web read tool failed during preparation. | Direct HTTPS fallback succeeded. No change. |
| 225 | 2026-11-24 21:46 | d3f0167e | wake | shared | transient | A consumed messaging notice was interrupted and had no terminal receipt. | A later normal wake completed it. No change. |
| 226 | 2026-11-25 01:10 | e288b640 | wake | shared | repaired | Successor turn started during private-runtime release. | Code fix: keep the subscription while a successor is queued. One-second unload grace. |
| 227 | 2026-11-25 01:16 | 93648a18 | triage-ledger | shared | transient | Agent sent JSON lines. The writer needs one JSON array. | Agent corrected the input. Saved. |
| 228 | 2026-11-25 01:17 | 4d429090 | triage-preparation | personal | transient | Agent sent JSON lines. The writer needs one JSON array. | Agent corrected the input. Saved. |
| 229 | 2026-11-25 01:22 | 0c07f557 | worker-ingress | shared | transient | Ingress probe failed. 1 observation(s). | Recovered alone before repair. No change. |
| 230 | 2026-11-25 01:22 | 0cd5ac9c | public-ingress | shared | transient | Ingress probe returned 5xx. 1 observation(s). | Recovered alone before repair. No change. |
| 231 | 2026-11-25 01:22 | b5d1befa | gateway | shared | transient | Ingress probe returned 5xx. 1 observation(s). | Recovered alone before repair. No change. |
| 232 | 2026-11-25 16:03 | 93288aa3 | triage-preparation | personal | transient | Agent used a wrong helper or instruction path. | Agent corrected the path. No change. |
| 233 | 2026-11-25 19:32 | 6a43e922 | wake | shared | repaired | Accepted messaging routes were not in route discovery. Notices stayed queued in an unloaded owner chat. 64 failures. | Code fix: worker discovers validated messaging routes. |
| 234 | 2026-11-25 21:08 | 46da9640 | triage-ledger | personal | transient | Route record lacked the target thread ID. Writer rejected it. | Agent corrected the record. No resend. |
| 235 | 2026-11-25 21:08 | b1441bd8 | triage-preparation | personal | transient | Route record lacked the target thread ID. | Agent corrected the record. No resend. |
