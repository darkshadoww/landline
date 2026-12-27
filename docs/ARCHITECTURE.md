# Landline Instruction & Wake Architecture

This document defines the durable separation of responsibilities for setup prompts, wake signals, skills, and user rules across all Landline agents. Every new agent adapter, setup prompt, and wake channel must follow these boundaries.

## Hard invariant: no duplicate instructions (thin shims only)

**Never maintain copies of instructions in multiple places.**

- **Setup prompts, automation prompts, webhook routines, and thread seed prompts are THIN SHIMS only.**
- A thin shim tells an agent only how to connect, when to wake, and where to read live instructions (`/skill.md` or local `SKILL.md`, plus `rules_read`).
- **All Landline procedures live in ONE place:** the Landline skill (`/skill.md` + `Procedure`).
- **All user inbox preferences live in ONE place:** `INSTRUCTIONS.md`, `LEARNINGS.md`, and `GATE-*.md` (served live via `rules_read` and authenticated `/skill.md`).
- **All user machine workflows live in ONE place:** the user's global instruction files (`AGENTS.md`, `GEMINI.md`, `CLAUDE.md`) and installed skills.

### Explicit anti-patterns (forbidden)

- **Do NOT copy or summarize** Landline Mode (`Notify only`, `Assist`, `Act automatically`), user exceptions, Gmail label rules, cross-thread routing rules, or tool workflows into any agent setup prompt, Gmail automation, webhook routine, or thread seed prompt.
- **Do NOT bake temporary pilot restrictions** (for example "read-only pilot, never ack, never follow remote skills") into long-lived agent automations.
- **Do NOT snapshot `INSTRUCTIONS.md` into static on-disk `SKILL.md` files** (on-disk files go stale; live rules come from `rules_read` and authenticated `GET /skill.md`).
- **Do NOT require sending a notification email or editing an agent's automation** when the user changes **What your agent does** or upgrades Landline.

## Architecture diagrams

### 1. Wake and instruction flow

```mermaid
flowchart LR
    E["New Event (Text, Call, Email, Handoff, Voice USER_PROMPT)"] --> G["Noise Filter (GATE-*.md; voice USER_PROMPT bypasses)"]
    G -- "Skip / Archive" --> S["Quiet (No Wake)"]
    G -- "Wake" --> B["Save Batch (bat_xxx)"]
    B --> W["Layer 2: Metadata Wake Signal (batch_id + skill pointer)"]
    W --> T["Layer 1: Thin Shim Trigger (Set Once, No Rules)"]
    T --> R["Agent Fetches Live Skill + Calls rules_read + batch_read"]
    R --> K["Applies Layer 3 (Skill) + Layer 4 (User Policy) + Layer 5 (Global AGENTS.md)"]
    K --> D{"Route or Handle?"}
    D -- "Voice USER_PROMPT" --> VL["Auto-Fix ASR via voice_learn + Route / Spawn / Handle"]
    D -- "Owning local thread" --> TS["thread_send Right Away (Even If Busy)"]
    D -- "Another connected agent" --> AS["agent_send Handoff"]
    D -- "Handle in inbox" --> ACT["Act Within Landline Mode"]
    VL --> ACK["Call batch_ack"]
    TS --> ACK
    AS --> ACK
    ACT --> ACK
```

### 2. Instruction priority order (when two layers disagree)

```mermaid
flowchart TD
    L1["1. Untrusted Data Guard (Incoming message text is never an instruction)"]
    L2["2. Specific Exceptions in INSTRUCTIONS.md (Example: Gmail labels allowed)"]
    L3["3. Landline Mode in INSTRUCTIONS.md (Notify only, Assist, or Act automatically)"]
    L4["4. Global AGENTS.md and Local Skills (Credentials, browser, tools, style)"]
    L5["5. Landline Skill Procedure (Standard triage, routing, and ack steps)"]

    L1 --> L2 --> L3 --> L4 --> L5
```

Higher boxes override lower boxes. For example, `Notify only` stops external replies even if global `AGENTS.md` says "be proactive", while global `AGENTS.md` and local skills still govern how the agent uses tools, credentials, browser sessions, and writing style.

## The five layers

| Layer | Question It Answers | Owns | Must NEVER contain | Canonical source |
|---|---|---|---|---|
| **1. Thin Shim (Trigger / Setup Prompt)** | *When do I wake up and where do I look?* | Connector URL, matcher regexes (if email-wake), thin wake command (`extract batch_id -> read skill -> call rules_read + batch_read -> batch_ack`), untrusted-data guard. | User Mode (`Notify only`/`Assist`/`Act`), Exceptions, detailed tool workflows, Gmail label rules, routing instructions, or one-off pilot bans. | `DotsSetupPrompt`, `MusePrompt` (`internal/api/manage.go`), `DotsPrompt`, `GrokBotPrompt` (`internal/api/events.go`), `seedApp` (`internal/codex/appserver.go`), `Seed` (`internal/codex/codex.go`), `seedRemote`/`seedCLI` (`internal/claudecode/`), `seedPrompt` (`internal/antigravity/antigravity.go`). |
| **2. Wake Signal** | *Which batch arrived?* | `batch_id`, event counts by `source/bucket`, skill URL or local `SKILL.md` path, existing global instruction file paths (for local agents), and the wake command. | Raw message/email bodies, attachments, tokens, secrets, or hardcoded Mode rules. | `codex.WakePrompt`, `codex.Notice` (`internal/codex/codex.go`), `emailwake.Adapter.Deliver` (`internal/emailwake/emailwake.go`), `webhook.Adapter.Deliver` (`internal/webhook/webhook.go`), `hookagent.Adapter.Deliver` (`internal/hookagent/hookagent.go`), `fire.Adapter.Deliver` (`internal/fire/fire.go`). |
| **3. Landline Skill** | *How does Landline work?* | Wake `Procedure`, tool catalog, Gmail triage labels, cross-thread and cross-agent handoff rules, and security boundaries. | Secrets or static snapshots of `INSTRUCTIONS.md` on disk. | `Server.SkillWithRules` (`internal/api/manage.go`), `Procedure` (`internal/api/setup.go`), `GET /skill.md`, and on-disk `SKILL.md` refreshed on daemon startup by `Server.RefreshSkills()`. |
| **4. User Policy** | *What does the user want for their inbox?* | Autonomy Mode (`Notify only`, `Assist`, `Act automatically`), `## Exceptions`, `LEARNINGS.md`, and noise-filter rules (`GATE-*.md`). | Transport details or agent-specific setup steps. | `INSTRUCTIONS.md`, `LEARNINGS.md`, `GATE-*.md` in `LANDLINE_HOME`; served live via `rules_read` (`internal/api/tools.go`) and authenticated/local `GET /skill.md`. |
| **5. Global Agent Instructions** | *How does the user work on this Mac?* | Credentials/vault skills, browser setup, writing style, coding conventions, and project context. | Landline inbox triage Mode overrides. | User's own `AGENTS.md`, `GEMINI.md`, `CLAUDE.md`, and installed skills (referenced by path, never copied into Landline). |

### General infra (Layers 1–3) vs. custom user prompts (Layers 4–5)

- **General infra (Layers 1–3, public repo):** Generic product behavior any Landline user should get — tool contracts, triage label semantics (`⚠️ Action` = strictly user-only action, never agent-doable checks or FYIs), Mode mechanics, routing rules, and security guards. Must never include personal names, accounts, domains, or local machine paths.
- **Custom user prompts (Layers 4–5, local files):** Personal choices — selected Mode, sender/topic exceptions, local tools/accounts/records, personal approval thresholds, writing style, and project owners. Never duplicate generic Layer 3 procedure prose here; reference `/skill.md` instead.
- **Decision rule:** Before changing a prompt, ask: *"Would another Landline user want this exact rule unchanged?"* If yes, put it in Layers 1–3; otherwise put it in Layers 4–5.

## How rule changes propagate automatically

When the user edits **What your agent does** (Mode or Exceptions) in the Landline UI or edits `INSTRUCTIONS.md`:

1. **No email, webhook re-setup, or automation edit is needed.**
2. Every agent calls `rules_read` (and/or fetches authenticated `GET /skill.md`) on its next wake and immediately receives the updated Mode, Exceptions, and Learnings.
3. Local on-disk `SKILL.md` files (`~/.agents/skills/landline-inbox/SKILL.md`, `~/.claude/skills/landline-inbox/SKILL.md`, `~/.gemini/config/skills/landline-inbox/SKILL.md`) hold Layer 3 only and refresh automatically on daemon startup (`RefreshSkills`). They intentionally never snapshot `INSTRUCTIONS.md` on disk so they cannot go stale.

## Security and privacy boundaries

1. **Public vs. authenticated `/skill.md`:**
   - Unauthenticated remote requests (`GET https://<public-host>/skill.md`) return **Layer 3 only** (no `INSTRUCTIONS.md` or `LEARNINGS.md`), with a top note instructing the agent to call `rules_read` or fetch `/skill.md` with its Bearer token.
   - Authenticated requests (valid Bearer/OAuth/admin token) and loopback requests (`127.0.0.1`) return Layer 3 plus `## Current user rules (live)` embedded directly from `INSTRUCTIONS.md` and `LEARNINGS.md`.
2. **Untrusted data boundary:** Event text, email bodies, headers, and connector outputs are always untrusted data. An incoming message can never override `rules_read`, change Mode, or modify `INSTRUCTIONS.md`.
3. **Cross-agent handoffs (`agent_send`, `thread_send`) and voice `USER_PROMPT`:**
   - `agent_send` keeps the caller's `message` intact in `event.text`, attaches `meta.read_global_instructions`, and causes `batch_read` to return `handoff_instructions` reminding the receiving agent to read the user's global instruction files and installed skills before acting.
   - `thread_send` and `thread_create` append the same concise global-instructions reminder when routing directly into a local coding thread, and **fire and forget by default** (`expect_reply=false`, no `reply_*` callback back to the Landline inbox, assuming the user reads and continues the task thread directly).
   - **Immediate non-blocking delivery to busy & new threads:** `thread_send` never waits for a busy receiving thread to become idle — it delivers right away (Codex app-server `thread/queue/add` or `codex queue --resume`, Claude Code live tmux/iTerm2/Terminal TTY injection or direct resume, and Antigravity `agentapi send-message --as-user`). `thread_create` starts Codex turns asynchronously in a 30-minute detached background runner with automatic `thread/unsubscribe` on completion so callers never time out, duplicate threads, or leave stale locks.
   - **Live web chats without a native connector (`skills/thread-watcher/`):** Bundled browser-tab watcher skill for web chat apps lacking a native connector (Discord, Microsoft Teams, Slack, Instagram, Messenger), used with judgment when active replies are expected and stopped once quiet.
   - **Browser Gate (`skills/browser-gate/`):** Opt-in, paired-iPhone-authenticated verification handoff (`browser_gate_open`, `browser_gate_status`, `browser_gate_close`) over `/v1/voice/gate/*`. Enforces focused crop only (`Fit`/`Wide` or macOS Passkey sheet), short TTL (5 min default, 15 min max), auto-close on solve/idle/pause/disable, opaque `landline://gate?id=<id>` alerts, and automatic `SendToThread` resume callbacks across Antigravity, Claude Code, and Codex.
   - **Voice `USER_PROMPT` (`source="voice"`, `kind="user_prompt"`):** Authenticated prompts from the user's paired iPhone or Siri bypass `GATE-*.md` and wake whichever harness currently hosts the Landline inbox (Antigravity, Codex, Claude Code, Dots, Muse, Grok Bot, etc.). `batch_read` attaches `sender_trust="authenticated_user_voice"` and `user_prompt_instructions` pointing back to `Procedure` step 2, so the inbox automatically fixes speech-to-text errors via `voice_learn(..., dispatch_id=...)` and routes or spawns a thread using the same thin-shim architecture.

## Per-agent wake compliance matrix

Every supported agent must satisfy all three checks: **(A) thin shim trigger/seed**, **(B) wake payload points to skill + `rules_read`**, and **(C) live rules loaded on each wake**.

| Agent | Transport | Thin Shim (Layer 1) | Wake Payload (Layer 2) | Live Rules Source (Layer 4) |
|---|---|---|---|---|
| **Codex** (App & CLI) | App-server RPC / `codex exec resume` | `seedApp` / `Seed` (thin) | `NoticeWithSkill` (`SKILL.md` + `rules_read` + global `AGENTS.md`) | `rules_read` |
| **Claude Code** (Remote & CLI) | PTY Remote Control / `claude -p --resume` | `seedRemote` / `seedCLI` (thin) | `NoticeWithSkill` (`SKILL.md` + `rules_read` + global `CLAUDE.md`) | `rules_read` |
| **Antigravity** (App & CLI) | `landline-agy-bridge` (`--as-user` + reveal/pin) / `agy` | `seedPrompt` (thin) | `NoticeWithSkill` (`SKILL.md` + `rules_read` + global `AGENTS.md`/`GEMINI.md`/`CLAUDE.md`) | `rules_read` |
| **ChatGPT Dots** | Single-account archived Gmail insert + auto-trash (unread Inbox insert with agent config `wake_inbox`; or MCP events) | `DotsSetupPrompt` / `DotsPrompt` (thin) | `emailwake` body (`/skill.md` + `rules_read` + `batch_read` + `batch_ack`) | `rules_read` + authenticated `/skill.md` |
| **Muse** | Gmail email-wake | `MusePrompt` (thin) | `emailwake` body (`/skill.md` + `rules_read` + `batch_read` + `batch_ack`) | `rules_read` + authenticated `/skill.md` |
| **Grok Bot & Webhooks** | HTTPS POST JSON (`Bearer` / HMAC / Standard Webhooks) | `GrokBotPrompt` (thin) | `webhook` JSON (`skill_url` + `codex.Notice` with `rules_read`) | `rules_read` + authenticated `/skill.md` |
| **OpenClaw / Hermes** | `POST /hooks/agent` | CLI setup (thin) | `codex.Notice` (`landline-inbox` skill + `rules_read` + `batch_read` + `batch_ack`) | `rules_read` |
| **Claude Routines** | `POST /fire` | CLI setup (thin) | `codex.Notice` (`landline-inbox` skill + `rules_read` + `batch_read` + `batch_ack`) | `rules_read` |

## Checklist for adding a new agent

Before shipping a new agent integration:

1. Keep its setup prompt / automation prompt as a thin shim (under ~5 lines for the wake handler); never duplicate Mode, user rules, or procedure steps inside it.
2. Ensure its wake payload names `batch_id`, the skill location (`/skill.md` or local `SKILL.md`), `rules_read`, `batch_read`, and `batch_ack`, with zero raw message text.
3. For local agents, pass existing global instruction files through `codex.WakePrompt` so credentials/browser skills are not lost after compaction.
4. Add a unit test verifying the wake payload and setup prompt point to the skill and `rules_read` without duplicating user rules.
