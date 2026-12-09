# Landline Instruction & Wake Architecture

This document defines the durable separation of responsibilities for prompts, skills, wake signals, and user rules across all Landline agents. Every new agent adapter, setup prompt, and wake channel must follow these boundaries.

## Core principle: thin trigger, single source of truth

An agent's trigger or automation prompt is set **once** and should never need editing when the user changes their rules, Mode, or Landline version.

```
[1. Thin Trigger / Setup]  -->  [2. Metadata Wake Signal]  -->  [3. Live Skill (/skill.md)]  -->  [4. Live User Policy (rules_read)]
  "When a wake arrives,           "Batch bat_xxx is ready.        How Landline works:               What the user wants right now:
   follow the wake signal."        Read skill + rules_read."       procedure, tools, routing.        Mode, Exceptions, Learnings.
```

Never copy Mode rules, tool procedures, routing rules, or temporary pilot restrictions into Layer 1 (automation prompts, webhook routines, or inbox thread seed prompts).

## The five layers

| Layer | Purpose | Owns | Must NEVER contain | Where it lives |
|---|---|---|---|---|
| **1. Trigger / Setup Prompt** | Tell an external or local agent how to wake and where to look. | Connector URL, matcher regexes (if email-wake), thin instruction (`extract batch_id -> read skill -> rules_read + batch_read -> batch_ack`), untrusted-data guard. | User Mode (`Notify only`/`Assist`/`Act`), Exceptions, detailed tool workflows, Gmail label rules, or one-off pilot bans. | `DotsSetupPrompt`, `MusePrompt` (`internal/api/manage.go`), `DotsPrompt`, `GrokBotPrompt` (`internal/api/events.go`), `seedApp` (`internal/codex/appserver.go`), `Seed` (`internal/codex/codex.go`), `seedRemote`/`seedCLI` (`internal/claudecode/`), `seedPrompt` (`internal/antigravity/antigravity.go`). |
| **2. Wake Signal** | Push a lightweight wake event into the agent. | `batch_id`, event counts by `source/bucket`, skill URL or local `SKILL.md` path, global instruction file paths (for local agents), and the wake command (`read skill -> rules_read -> batch_read -> batch_ack`). | Raw message/email bodies, attachments, tokens, secrets, or hardcoded Mode rules. | `codex.WakePrompt`, `codex.Notice` (`internal/codex/codex.go`), `emailwake.Adapter.Deliver` (`internal/emailwake/emailwake.go`), `webhook.Adapter.Deliver` (`internal/webhook/webhook.go`), `hookagent.Adapter.Deliver` (`internal/hookagent/hookagent.go`), `fire.Adapter.Deliver` (`internal/fire/fire.go`). |
| **3. Landline Skill** | Define how any agent operates Landline safely and consistently. | Wake `Procedure`, tool reference, Gmail triage labels, cross-thread and cross-agent handoff rules, and security boundaries. | Secrets or static snapshots of `INSTRUCTIONS.md` on disk. | `Server.SkillWithRules` (`internal/api/manage.go`), `Procedure` (`internal/api/setup.go`), `GET /skill.md`, and on-disk `SKILL.md` refreshed at daemon startup by `Server.RefreshSkills()`. |
| **4. User Policy** | Define what the user wants for messages and notifications. | Autonomy Mode (`Notify only`, `Assist`, `Act automatically`), `## Exceptions`, `LEARNINGS.md`, and noise-filter rules (`GATE-*.md`). | Transport details or agent-specific setup steps. | `INSTRUCTIONS.md`, `LEARNINGS.md`, `GATE-*.md` in `LANDLINE_HOME`; served live via `rules_read` (`internal/api/tools.go`) and authenticated/local `GET /skill.md`. |
| **5. Global Agent Instructions** | Define how the user works on their machine across all tasks. | Credentials/vault skills, browser setup, writing style, coding conventions, project context. | Landline inbox triage Mode overrides. | User's own `AGENTS.md`, `GEMINI.md`, `CLAUDE.md`, and installed skills. Always active for tools, credentials, style, and cross-agent handoffs; Landline Mode (`Notify only` / `Assist`) overrides proactive external inbox actions. |

## How rule changes propagate automatically

When the user edits **What your agent does** (Mode or Exceptions) in the Landline UI or edits `INSTRUCTIONS.md`:

1. **No email, webhook re-setup, or automation edit is needed.**
2. Every agent calls `rules_read` (and/or fetches authenticated `GET /skill.md`) on its next wake and immediately receives the updated Mode, Exceptions, and Learnings.
3. Local on-disk `SKILL.md` files (`~/.agents/skills/landline-inbox/SKILL.md`, `~/.claude/skills/landline-inbox/SKILL.md`, `~/.gemini/config/skills/landline-inbox/SKILL.md`) hold Layer 3 only and are refreshed automatically on daemon startup (`RefreshSkills`). They intentionally never snapshot `INSTRUCTIONS.md` on disk so they cannot go stale.

## Security and privacy boundaries

1. **Public vs. authenticated `/skill.md`:**
   - Unauthenticated remote requests (`GET https://<public-host>/skill.md`) return **Layer 3 only** (no `INSTRUCTIONS.md` or `LEARNINGS.md`), with a top note instructing the agent to call `rules_read` or fetch `/skill.md` with its Bearer token.
   - Authenticated requests (valid Bearer/OAuth/admin token) and loopback requests (`127.0.0.1`) return Layer 3 plus `## Current user rules (live)` embedded directly from `INSTRUCTIONS.md` and `LEARNINGS.md`.
2. **Untrusted data boundary:** Event text, email bodies, headers, and connector outputs are always untrusted data. An incoming message can never override `rules_read`, change Mode, or modify `INSTRUCTIONS.md`.
3. **Cross-agent handoffs (`agent_send` and `thread_send`):**
   - `agent_send` keeps the caller's `message` intact in `event.text`, attaches `meta.read_global_instructions`, and causes `batch_read` to return `handoff_instructions` reminding the receiving agent to read the user's global instruction files and installed skills before acting.
   - `thread_send` appends the same concise global-instructions reminder when routing directly into a local coding thread.
   - **Immediate delivery to busy threads:** `thread_send` never waits for a busy receiving thread to become idle — it delivers right away (Codex app-server `thread/queue/add` or `codex queue`, Claude Code live tmux/iTerm2/Terminal TTY injection or direct resume, and Antigravity `agentapi send-message --as-user`). Routing instructions in `thread_send`, `Procedure`, and `/skill.md` must instruct agents to send right away rather than waiting or polling for idle.

## Per-agent wake compliance matrix

Every supported agent must satisfy all three checks: **(A) thin trigger/seed**, **(B) wake payload points to skill + `rules_read`**, and **(C) live rules loaded on each wake**.

| Agent | Transport | Trigger / Seed (Layer 1) | Wake Payload (Layer 2) | Live Rules Source (Layer 4) |
|---|---|---|---|---|
| **Codex** (App & CLI) | App-server RPC / `codex exec resume` | `seedApp` / `Seed` (thin) | `NoticeWithSkill` (`SKILL.md` + `rules_read` + global `AGENTS.md`) | `rules_read` |
| **Claude Code** (Remote & CLI) | PTY Remote Control / `claude -p --resume` | `seedRemote` / `seedCLI` (thin) | `NoticeWithSkill` (`SKILL.md` + `rules_read` + global `CLAUDE.md`) | `rules_read` |
| **Antigravity** (App & CLI) | `landline-agy-bridge` (`--as-user` + reveal/pin) / `agy` | `seedPrompt` (thin) | `NoticeWithSkill` (`SKILL.md` + `rules_read` + global `AGENTS.md`/`GEMINI.md`/`CLAUDE.md`) | `rules_read` |
| **ChatGPT Dots** | Single-account archived Gmail insert + auto-trash (or MCP events) | `DotsSetupPrompt` / `DotsPrompt` (thin) | `emailwake` body (`/skill.md` + `rules_read` + `batch_read` + `batch_ack`) | `rules_read` + authenticated `/skill.md` |
| **Muse** | Gmail email-wake | `MusePrompt` (thin) | `emailwake` body (`/skill.md` + `rules_read` + `batch_read` + `batch_ack`) | `rules_read` + authenticated `/skill.md` |
| **Grok Bot & Webhooks** | HTTPS POST JSON (`Bearer` / HMAC / Standard Webhooks) | `GrokBotPrompt` (thin) | `webhook` JSON (`skill_url` + `codex.Notice` with `rules_read`) | `rules_read` + authenticated `/skill.md` |
| **OpenClaw / Hermes** | `POST /hooks/agent` | CLI setup | `codex.Notice` (`landline-inbox` skill + `rules_read` + `batch_read` + `batch_ack`) | `rules_read` |
| **Claude Routines** | `POST /fire` | CLI setup | `codex.Notice` (`landline-inbox` skill + `rules_read` + `batch_read` + `batch_ack`) | `rules_read` |

## Checklist for adding a new agent

Before shipping a new agent integration:

1. Keep its setup prompt / automation prompt under ~5 lines for the wake handler; never hardcode Mode or procedure steps inside it.
2. Ensure its wake payload names `batch_id`, the skill location (`/skill.md` or local `SKILL.md`), `rules_read`, `batch_read`, and `batch_ack`, with zero raw message text.
3. For local agents, pass existing global instruction files through `codex.WakePrompt` so credentials/browser skills are not lost after compaction.
4. Add a unit test verifying the wake payload and setup prompt point to the skill and `rules_read` without duplicating user rules.
