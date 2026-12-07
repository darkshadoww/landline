# Landline Audit Decisions and Fix Status — Single Source of Truth (SSOT)

**Created:** 2026-12-03
**Last Verified:** 2026-12-03 (commits `9f79742` -> `e045a08` + SSOT commit)
**Audit source:** Full codebase, prompt, live dashboard (`http://127.0.0.1:47600/`), and legacy prototype parity audit.
**Rule:** Every issue moves `Pending -> Fixed -> Verified` ONLY after real code changes AND passing test evidence (`go test -race`, `scripts/e2e.sh`, `swiftc`, or live isolated Chrome browser check).

---

## 1. Locked Product and UX Decisions (2026-12-03)

Locked product decisions (2026-12-03):

1. **Email recommendation:** Gmail API is the recommended email mode across `README.md`, `docs/SPEC.md`, and the Web UI.
2. **OAuth public pages:** Host `docs/app/` directly from this repository (GitHub Pages) and remove hardcoded external personal Pages URLs.
3. **Inbox thread model:** One single inbox thread per agent handles all events (work and personal rules stay scoped by account inside `INSTRUCTIONS.md` and per-mailbox gate presets).
4. **Decision-model providers:** Expose Anthropic and OpenAI in the Rules UI alongside Jev, Gemini Decisions, and Clef.
5. **Email rule actions:** Use three states per mail rule: `Send`, `Skip` (keep in inbox), and `Skip + Archive`.
6. **Navigation and Debug:** Hide Debug during onboarding, and move `Health`, `Storage`, `Logs`, and `Reset` into a top-right `Settings` menu.
7. **Mac app Permissions flow:** Use the native Mac window for Full Disk Access and Contacts, auto-skip Web Tab 1 when both are granted, and request `Automation (Messages)` only when enabling `Texts: Send`.
8. **Agents and Public Address:** Show detected local agents first, standard web and desktop apps second, collapse experimental/custom agents (`Webhook`, `Local MCP`, `Muse`, `OpenAI Dots`, `Grok Bot`) under `More`, and hide `Public Address` until a cloud agent or Workspace Gmail Push needs it.
9. **Group Chats:** Move Group Chats into a collapsed `Manage` view (defaulting to active 30-day groups) with three modes: `All`, `Mentions & replies`, and `Muted`.
10. **Rules precedence:** Always let Landline `Mode` (`Notify only` / `Assist`) override proactive rules in global `AGENTS.md` or `CLAUDE.md`, while keeping global files for style and context.

---

## 2. Master Issue & Fix Status Tracker (45/45 Verified)

### A. Security Fixes (`SEC`)

| ID | Commit | Issue | Target File(s) | Status | Verification Evidence |
|---|---|---|---|---|---|
| `SEC-01` | `f22f4f2` | Validate CIMD `redirect_uris` (block `javascript:` XSS / open redirect) + JS scheme guard | `internal/api/oauth.go` | **Verified** | `go test -race ./internal/api` (`security_wave2_test.go`), `scripts/e2e.sh` G4 (21 OAuth checks) |
| `SEC-02` | `f22f4f2` | Guard `s.Admin != ""` before `ConstantTimeCompare` | `internal/api/api.go` | **Verified** | `go test -race ./internal/api` (`security_wave2_test.go`) |
| `SEC-03` | `f22f4f2` | Verify `Landline-Proxy-Secret` value via `ConstantTimeCompare` | `internal/api/oauth.go` | **Verified** | `go test -race ./internal/api`, `scripts/e2e.sh` G4 proxy secret |
| `SEC-04` | `f22f4f2` | Cap `confirm`-mode sends to full visible dialog (1,000 runes, no silent truncation) | `internal/api/sends.go` | **Verified** | `go test -race ./internal/api` (`security_wave2_test.go`) |
| `SEC-05` | `e21171a`, `f22f4f2` | Disable HTTP redirects in `webhook.Adapter.Deliver`; enforce `webhook.CheckURL` in `manage.go` | `internal/webhook/webhook.go`, `internal/api/manage.go` | **Verified** | `go test -race ./internal/webhook ./internal/api` |
| `SEC-06` | `f22f4f2` | Harden `clientIP()` (`X-Forwarded-For` rightmost hop, Cloudflare-scoped `Cf-Connecting-Ip`, global consent cap, BiDi stripping) | `internal/api/oauth.go` | **Verified** | `go test -race ./internal/api` (`security_wave2_test.go`) |
| `SEC-07` | `e21171a`, `f22f4f2` | Move `osascript` scripts/text off argv to `stdin`/env (`osx.Dialog`, `imsg.Send`, `contacts.Create`); shorten launch-code TTL to 20 s | `internal/osx/watch.go`, `internal/imsg/send.go`, `internal/contacts/create.go`, `internal/api/manage.go` | **Verified** | `go test -race ./internal/osx ./internal/imsg ./internal/contacts ./internal/api` |
| `SEC-08` | `e21171a`, `f22f4f2` | Fix prompt-injection holes: handle `self_test` by `kind` (not `event.Text` instructions), `untrusted` suffix on `calls_recent`, `<untrusted_events>` in gate, 16 KB cap & factual framing on `LEARNINGS.md` | `internal/api/setup.go`, `internal/api/selftest.go`, `internal/api/tools.go`, `internal/gate/gate.go`, `internal/api/manage.go` | **Verified** | `go test -race ./internal/gate ./internal/api`, `scripts/e2e.sh` G1/G3 |
| `SEC-09` | `f22f4f2` | Enforce `events:read` on `lls_` signal tokens + pause unblock; exact channel scope + `paused` on `revoke`; in-memory OAuth client JSON (no `/tmp`); tightened `SafeToRemove` & loopback-only `X-Landline-Bridge` | `internal/api/manage.go`, `internal/api/sends.go`, `internal/api/selftest.go`, `internal/api/deboard.go`, `internal/api/api.go` | **Verified** | `go test -race ./internal/api`, `scripts/e2e.sh` G7 |
| `SEC-10` | `e21171a`, `f22f4f2` | Strict `Content-Security-Policy` + `nosniff` + `no-referrer`; escape/validate URLs in `A(u,t)` & `authorize_url`; tighten `WKWebView` `decidePolicyFor` & `WKScriptMessageHandler` | `web/web.go`, `web/ui/index.html`, `internal/api/api.go`, `app/Landline/main.swift` | **Verified** | `swiftc -O -warnings-as-errors`, `go test -race ./internal/api`, live Chrome UI check |

### B. State Machine & Concurrency Fixes (`SM`)

| ID | Commit | Issue | Target File(s) | Status | Verification Evidence |
|---|---|---|---|---|---|
| `SM-01` | `e21171a`, `f22f4f2` | Serialize `AddToBatchMax` + `MarkOpenBatchesReady` under `s.mu`; add `TransitionBatch` (`WHERE state IN (...)`); add `gated_at` column; check `paused` before `waiting` | `internal/store/store.go`, `internal/core/core.go` | **Verified** | `go test -race ./internal/store ./internal/core ./internal/api`, `scripts/e2e.sh` G2/G3 |
| `SM-02` | `e21171a`, `f22f4f2` | Durable `handing_over` send state + `RecoverSendsOnBoot()`; guard WhatsApp revoke with `SetSendIf`; classify mid-flight EOF/reset as `uncertain` | `internal/store/store.go`, `internal/api/sends.go`, `cmd/landline/main.go` | **Verified** | `go test -race ./internal/store ./internal/api`, `scripts/e2e.sh` G5 |
| `SM-03` | `e21171a`, `f22f4f2` | Atomic `device_code` `consumed` flag; guard `decide()` against post-revoke approval; `PutTokenIfFamilyActive` tx; serialized agent ID allocation | `internal/api/oauth.go`, `internal/store/store.go` | **Verified** | `go test -race ./internal/store ./internal/api`, `scripts/e2e.sh` G4 |
| `SM-04` | `e21171a`, `f22f4f2` | Flock `<home>/daemon.lock` + Swift `isStartingDaemon` guard; graceful `hs.Shutdown(ctx)` + `DB.Close()` on `SIGTERM`/login handover; clean `daemon.pid` | `cmd/landline/main.go`, `internal/api/selftest.go`, `app/Landline/main.swift` | **Verified** | `swiftc -O -warnings-as-errors`, `scripts/e2e.sh` G6 (`kill -9` + launchd recovery) |
| `SM-05` | `e21171a`, `f22f4f2` | Fix `main.swift` Start-at-Login calling `POST /v1/permissions/start-at-login` (no `setup.done = 1` skip); fix `body(r)` JSON boolean decoding across all 5 endpoints | `app/Landline/main.swift`, `cmd/landline/main.go`, `internal/api/setup.go`, `internal/api/manage.go` | **Verified** | `go test -race ./internal/api` (`security_wave2_test.go`), `swiftc` |
| `SM-06` | `e21171a` | Monotonic generation counter in `ingress.Supervisor`; retry empty Tailscale URL; `-pid` group kill on `reapStale`; capped `bufio.Reader`; system DNS fallback | `internal/ingress/ingress.go` | **Verified** | `go test -race ./internal/ingress` (15 tests) |
| `SM-07` | `e21171a`, `f22f4f2` | Unify macOS permissions checks (`main.swift` uses `GET /v1/permissions` & `count of accounts`); stop `GET /v1/permissions` from mutating SQLite | `app/Landline/main.swift`, `internal/api/macperm.go` | **Verified** | `swiftc -O -warnings-as-errors`, `go test -race ./internal/api` |
| `SM-08` | `e21171a`, `f22f4f2` | Key Gmail jobs by `job_id` + re-key on OAuth email + `StopGmailJobs()`; prevent WhatsApp `Disconnected` overwriting fatal states & `LoggedOut`/`Pair` race; `RecoverPendingArchives()` | `internal/api/gmail.go`, `internal/wa/wa.go`, `internal/store/retention.go` | **Verified** | `go test -race ./internal/api ./internal/wa ./internal/store` |

### C. Runtime, Source & Adapter Bug Fixes (`BUG`)

| ID | Commit | Issue | Target File(s) | Status | Verification Evidence |
|---|---|---|---|---|---|
| `BUG-01` | `e21171a` | Implement `WKUIDelegate` in `Landline.app` (`runJavaScriptConfirmPanel`, `runJavaScriptAlertPanel`, `createWebViewWith` for `target="_blank"`) | `app/Landline/main.swift` | **Verified** | `swiftc -O -warnings-as-errors` (0 errors, 0 warnings) |
| `BUG-02` | `e21171a`, `f22f4f2`, `c0bc804` | Fix fresh Codex/Claude install 0-byte `INSTRUCTIONS.md`; drop fragile skill symlinks; align `installed.claude-code.skill` & Codex `.agents/skills/landline-inbox` | `internal/agents/install.go`, `internal/api/manage.go`, `internal/codex/appserver.go` | **Verified** | `go test -race ./internal/agents ./internal/codex ./internal/api`, `scripts/e2e.sh` G1/G7 |
| `BUG-03` | `e21171a` | Fix `store.exec` slice-bounds panic and check `rows.Scan`/`rows.Err()` in all scan loops | `internal/store/store.go`, `internal/store/retention.go` | **Verified** | `go test -race ./internal/store` (35 tests) |
| `BUG-04` | `f22f4f2` | Fix `hasSubscriptions` (KV instead of missing SQL table), `testSource` health keys, `GET /v1/agents/<id>`, `POST` method checks, nil-pointer panics, and non-string `/v1/rules` reset | `internal/api/selftest.go`, `internal/api/manage.go`, `internal/api/sends.go`, `internal/api/tools.go`, `internal/api/rules.go` | **Verified** | `go test -race ./internal/api` (84 tests) |
| `BUG-05` | `e21171a`, `f22f4f2` | Fix `gateCfg` wiping `cfg.Archive` + validate before Keychain write; fix gate 6000-char cache key, text-model caching, and token double-counting | `internal/api/manage.go`, `internal/gate/gate.go`, `internal/gate/decision.go` | **Verified** | `go test -race ./internal/gate ./internal/api` |
| `BUG-06` | `e21171a` | Fix cross-account email `Idem` (`account/msgID` + `rfc_message_id` meta), use `ThreadID` for `e.Conversation`, add `html.UnescapeString` | `internal/gmailapi/gmailapi.go`, `internal/imapsrc/imap.go` | **Verified** | `go test -race ./internal/gmailapi ./internal/imapsrc` |
| `BUG-07` | `e21171a`, `f22f4f2` | Live Gmail thread `SENT` check (`ThreadHasSent`), fail-open wake on archive failure, ignore inline image/`.ics` attachments, relax benign read-race on archive verify | `internal/core/core.go`, `internal/core/archive.go`, `internal/gmailapi/archive.go`, `internal/gmailapi/gmailapi.go`, `cmd/landline/main.go` | **Verified** | `go test -race ./internal/core ./internal/gmailapi` |
| `BUG-08` | `e21171a`, `f22f4f2` | Fix IMAP XOAUTH2 without dummy password, `UidNext==0` flood, port 465 implicit TLS; wire `SetStartGmail` & `StopEmail` in `cmd/landline/main.go` | `internal/imapsrc/imap.go`, `internal/imapsrc/tools.go`, `internal/api/tools.go`, `internal/api/sends.go`, `cmd/landline/main.go` | **Verified** | `go test -race ./internal/imapsrc ./internal/api`, `go build ./cmd/landline` |
| `BUG-09` | `e21171a` | Fix iMessage multi-alias mismatch & whitespace `confirm()`; fix WhatsApp `HistorySync` RPC storm, group-edit `@mention`, `ownSeen` cap; fix Contacts 0-contact throttle & Voicemail async transcript polling | `internal/imsg/*`, `internal/wa/*`, `internal/contacts/*`, `internal/calls/calls.go` | **Verified** | `go test -race ./internal/imsg ./internal/wa ./internal/contacts ./internal/calls` |
| `BUG-10` | `e21171a`, `c0bc804` | Fix Codex `appserver.go` `rt.next` race, stderr tail, stdio deadlock, empty-queue check, `landline_wake` MCP override, `READY` check; fix Claude Remote Control `supervise()` backoff, `"trust this folder"` `\r` spam, `Path()` timeout, `CLAUDE_CONFIG_DIR`, `agentID` | `internal/codex/*`, `internal/claudecode/*`, `internal/fire/fire.go` | **Verified** | `go test -race ./internal/codex ./internal/claudecode ./internal/fire`, `scripts/e2e.sh` G1/G3/G6 (live Codex wake & recovery) |
| `BUG-11` | `e21171a`, `f22f4f2` | Fix `main.swift` `--bucket people`, `Send Test Event` feedback, confirmed Reset; fix `gmail.go` `Sources → Email` tab label; fix `cmds.go` `mcpStdio` JSON escaping, QR first-print, CLI SQLite closes | `app/Landline/main.swift`, `internal/api/gmail.go`, `cmd/landline/main.go`, `cmd/landline/cmds.go` | **Verified** | `swiftc -O -warnings-as-errors`, `go vet ./...`, `scripts/e2e.sh` |

### D. Prompts, Rules & Customization (`PRM`)

| ID | Commit | Issue | Target File(s) | Status | Verification Evidence |
|---|---|---|---|---|---|
| `PRM-01` | `e21171a`, `f22f4f2` | Implement 3-state email gate rules (`## Send`, `## Skip`, `## Archive`) across backend, presets, and `/v1/gate/prompts` | `internal/gate/presets.go`, `internal/gate/decision.go`, `internal/gate/gate.go`, `internal/api/manage.go` | **Verified** | `go test -race ./internal/gate ./internal/api`, live Chrome Rules UI check |
| `PRM-02` | `e21171a`, `f22f4f2`, `c0bc804` | Shrink `WakePrompt` to 3 lines, eliminate 3× `Procedure` duplication, remove user-specific hardcoding, enforce locked Rules precedence (`Mode` overrides global `AGENTS.md`/`CLAUDE.md` proactive rules) | `internal/codex/*`, `internal/claudecode/remote.go`, `internal/api/setup.go`, `internal/api/manage.go`, `internal/api/rules.go` | **Verified** | `go test -race ./internal/codex ./internal/claudecode ./internal/api`, `scripts/e2e.sh` G3 |
| `PRM-03` | `e21171a`, `f22f4f2` | Unify Claude/Codex seed prompt; standardize `SEND`/`SKIP`; add `rules_read` + untrusted warning to `DotsPrompt`/`GrokBotPrompt`; fix `MusePrompt` `mktemp` leak; fix tool docs | `internal/claudecode/claudecode.go`, `internal/api/events.go`, `internal/api/manage.go`, `internal/api/tools.go` | **Verified** | `go test -race ./internal/claudecode ./internal/api` |
| `PRM-04` | `e21171a` | Add deterministic PII scrubbing (URLs/emails/phones/codes) and private-health local bypass before external gate APIs | `internal/gate/decision.go`, `internal/gate/gate.go` | **Verified** | `go test -race ./internal/gate` |
| `PRM-05` | `f22f4f2` | Add `"Customize with your coding agent"` card on Rules with dynamic `Copy prompt`, `POST /v1/open-folder`, and `rules.mtime` external-edit reload | `internal/api/rules.go`, `internal/api/api.go`, `web/ui/index.html` | **Verified** | `go test -race ./internal/api`, live Chrome check (`OPEN FOLDER` toast + `COPY PROMPT`) |

### E. Onboarding UX, Frontend & Copy (`UX`)

| ID | Commit | Issue | Target File(s) | Status | Verification Evidence |
|---|---|---|---|---|---|
| `UX-01` | `f22f4f2`, `e045a08` | Local timezone formatting on all timestamps; in-flight poll mutex + `document.hidden` + tab-scoped polling; persisted inline `Test` results; protected unsaved Rules/Learnings edits; null-safe `drawChats`; timer/state leak cleanup | `web/ui/index.html` | **Verified** | `node --check`, live Chrome check on port `47696` (local PST timestamps verified, 0 JS errors) |
| `UX-02` | `f22f4f2` | Hide Debug during onboarding; move `Health`, `Storage`, `Live Log`, `App Info` (`Bundle ID`), and `Reset` into top-right `Settings`; auto-skip Web Tab 1 in `Landline.app` when FDA+Contacts granted; defer `Automation` until `Texts: Send` | `web/ui/index.html` | **Verified** | Live Chrome onboarding + Settings click-through (`new-step1-permissions.png`) |
| `UX-03` | `f22f4f2`, `e045a08` | Simplify Sources: collapse Email chooser behind `+ Add mailbox`, fix IMAP contradiction, remove hardcoded external Pages URL, add IMAP `Remove` & Mac Source `Disable`, collapse WhatsApp, collapse 3-state Group Chats (`All / Mentions / Muted`), fix duplicate Gmail-as-IMAP race | `web/ui/index.html`, `internal/api/manage.go` | **Verified** | Live Chrome Sources click-through (`new-step2-sources.png`, verified single `demo@gmail.com` row) |
| `UX-04` | `f22f4f2` | Simplify Agents & Public Address: call `/v1/setup/detect` (`DETECTED` badges), move `Muse`/experimental under `More`, hide `Public Address` until needed, collapse inactive tunnels, show only connected sources in Access drawer | `web/ui/index.html` | **Verified** | Live Chrome Agents + Access drawer click-through (`new-step3-agents.png`) |
| `UX-05` | `f22f4f2` | Upgrade Rules UI: expose Anthropic & OpenAI providers, collapse active provider config, warn/dim when Noise filter is off, render 3-state `Send / Skip / Archive` buttons for email, hide Auto-archive on IMAP, collapse `Edit as Markdown`, omit `WAKE KEEP` on non-email logs | `web/ui/index.html` | **Verified** | Live Chrome Rules click-through (`new-rules-3state.png`) |
| `UX-06` | `f22f4f2` | Apply Before->After copy improvements, WCAG AA `--dim` contrast, `.arch.on` CSS token, tab/modal ARIA roles & `Escape` dismissal, Activity live `sends` refresh | `web/ui/index.html`, `internal/api/rules.go` | **Verified** | `node --check`, live Chrome click-through across all views |

### F. Performance Fixes (`PERF`)

| ID | Commit | Issue | Target File(s) | Status | Verification Evidence |
|---|---|---|---|---|---|
| `PERF-01` | `f22f4f2` | Cache `*caller` in `r.Context()` inside `guard` | `internal/api/api.go`, `internal/api/oauth.go` | **Verified** | `go test -race ./internal/api` |
| `PERF-02` | `e21171a`, `f22f4f2` | Add 5 SQLite indexes; batch `gateDecisions` with `EventsBySeqs`; O(N) `Logs()` reverse; cached `chats.modes`; throttled expired token GC | `internal/store/store.go`, `internal/store/retention.go`, `internal/core/core.go`, `internal/api/manage.go` | **Verified** | `go test -race ./internal/store ./internal/core ./internal/api` |
| `PERF-03` | `e21171a` | Cache Keychain `GetSecret` reads in memory with write invalidation; release `jwksMu` during HTTP fetch | `internal/osx/osx.go`, `internal/gmailapi/push.go` | **Verified** | `go test -race ./internal/osx ./internal/gmailapi` |

### G. Docs & Repo Hygiene (`DOC`)

| ID | Commit | Issue | Target File(s) | Status | Verification Evidence |
|---|---|---|---|---|---|
| `DOC-01` | `e21171a` | Fix `README.md` (`--key`, Gmail API recommendation, telemetry OFF, `email:read` alignment, 4-step mental model) | `README.md` | **Verified** | Reviewed against code & CLI flags |
| `DOC-02` | `e21171a` | Fix `docs/app/*` for repo-hosted GitHub Pages; update `docs/SPEC.md` (Section 2e), `docs/ROUTING.md`, `docs/STATUS.md`; remove empty `internal/setup/` | `docs/app/*`, `docs/SPEC.md`, `docs/ROUTING.md`, `docs/STATUS.md` | **Verified** | Directory removed; docs aligned with verified build |

---

## 3. Final Verification Gates (All 6 Passed)

| Gate | Command / Check | Status | Result |
|---|---|---|---|
| `G-VET` | `go vet ./...` | **PASS** | 0 warnings, 0 errors |
| `G-RACE` | `go test -race -count=1 ./...` | **PASS** | 18/18 test packages passed, 0 failures, 0 data races |
| `G-E2E` | `zsh scripts/e2e.sh < /dev/null` | **PASS** | `ALL PASSED` (`EXIT=0`): real Codex wake (14 s), 21 OAuth+MCP checks, webhook, gate, proxy secret, doctor drill, deboarding, long-poll 204/200, Grok Bot HMAC, `kill -9` launchd recovery, full clean reset |
| `G-SWIFT` | `swiftc -O -warnings-as-errors app/Landline/main.swift ...` | **PASS** | 0 errors, 0 warnings |
| `G-UI` | Live isolated Chrome check (`http://127.0.0.1:47696/`) | **PASS** | All onboarding & post-setup tabs, Settings menu, local PST timestamps, 3-state email rules, Anthropic/OpenAI providers, Coding Agent prompt card + `OPEN FOLDER`, detected agents, connected-sources-only Access drawer; 0 JS errors |
| `G-CLEAN` | Ports `47690–47699`, `cloudflared`, real port `47600` | **PASS** | `47690–47699` all free, 0 `cloudflared`, production `127.0.0.1:47600` healthy |
| `G-NOTARY` | `app/build.sh --notarize` + deploy to `/Applications/Landline.app` | **PASS** | App notarized & stapled (`c1269393-8317-4db4-8f90-43047bfe5161`), CLI notarized (`4d00a94b-25ac-45c3-bb3f-83adf6364865`), Gatekeeper `accepted (Notarized Developer ID)`, Full Disk Access survived live update on `127.0.0.1:47600` (all 6 sources + 5 agents + Tailscale Funnel active, 0 console errors) |
