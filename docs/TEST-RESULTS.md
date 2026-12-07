# Agent test results

Run date: 2026-11-25. Method and capability IDs: [TEST-MATRIX.md](./TEST-MATRIX.md). All tests used the probe server in `probe/` with synthetic data. "Claimed" means the agent said so and no test confirmed it.

## Summary

| Agent | Surface | Account | Custom MCP | Auth observed | Read | Send | Wake |
|---|---|---|---|---|---|---|---|
| Claude Code | CLI | personal | Yes, `--mcp-config` or `claude mcp add` | Static header | Yes | Yes, no prompt with the tool allowed | Yes: `claude -p --resume <session>` |
| Codex | CLI | personal | Yes, `-c mcp_servers=...` or `codex mcp add` | Static bearer from env var | Yes | Yes, no prompt | Yes: `codex exec resume <thread>` |
| Gemini CLI 0.45 | CLI | personal | Not connected from project settings | — | Yes, by skill + `curl` | Yes | Not tested |
| ChatGPT | Web | personal | Yes: Plugins → Add → Add custom MCP server | OAuth with client ID metadata document | Yes, no prompt | Yes, approval prompt | Not tested |
| Gemini | Web | personal, Ultra | Yes: `gemini.google.com/devmode` | OAuth with dynamic registration | Yes, approval prompt | Yes, approval prompt | Not tested |
| Gemini | Web | Workspace, free | No: Developer Mode is absent | — | — | — | — |
| Grok | Web | personal | Yes: Settings → Connect Apps → Developer → Add a custom connector | OAuth with dynamic registration; header fields also offered | Yes, no prompt | Yes, **no prompt** | Claimed: none; Automations 1 hour minimum and cannot call connectors |
| Muse | Web | personal | No custom MCP setting | Hosted connect page for a key (claimed) | Blocked on quick-tunnel hosts | — | Claimed: polling hook, 5 second minimum |
| Claude.ai | Web | — | Not tested: browser automation is refused on Claude settings | — | — | — | — |

Skill plus REST (a `SKILL.md` that documents `curl` calls) works on Claude Code, Codex and Gemini CLI.

## What each client sends

| Client | Registration | PKCE | `resource` | Client secret | MCP protocol | User agents |
|---|---|---|---|---|---|---|
| ChatGPT | Client ID metadata document (`https://chatgpt.com/oauth/<id>/client.json`) | S256 | Yes | No | 2025-11-25 | `openai-mcp/1.0.0`, `openai-connectors-oauth/1.0`, `Python aiohttp` for discovery |
| Gemini | Dynamic registration, client name "Google" | S256 | Yes | No | 2025-11-25 | `Google`, `OpenAuth` |
| Grok | Dynamic registration, client name "Grok", auth method `none` | S256 | Yes | No | 2025-11-25 | `grok-connectors-manager/0.1.0`, `Grok` |
| Claude Code | Static header in this test | — | — | — | 2025-11-25 | `claude-code/2.1.328` |
| Codex | Static bearer in this test | — | — | — | 2025-06-18 | `codex-mcp-client/0.169` |

## Server requirements this proves

1. Support both dynamic client registration and client ID metadata documents.
2. Serve `/.well-known/oauth-protected-resource` and the path-suffixed form `/.well-known/oauth-protected-resource/mcp`, plus `oauth-authorization-server` and `openid-configuration`.
3. Return 401 with a `WWW-Authenticate` header that carries `resource_metadata`.
4. Accept PKCE S256 with public clients and the `resource` parameter.
5. Answer `server/discover`, and answer HEAD and GET on `/mcp` without an error page. ChatGPT, Claude Code and Gemini send them.
6. Tolerate a fresh `initialize` before every tool call. Gemini and Grok do this.
7. Label tools with `readOnlyHint` and `destructiveHint`. Gemini uses them to decide when to ask the user.
8. The consent page must work in a popup window (Grok) and in a full-page redirect (ChatGPT, Gemini).
9. Enforce send limits on the server. Grok sends without asking the user, so the agent's own prompt cannot be the safety control.

## Ingress

- A Cloudflare quick tunnel worked for ChatGPT, Gemini and Grok.
- Muse's safety system stopped every call to a `trycloudflare.com` host, with and without a token. An existing integration on a stable ngrok domain works with Muse.
- The product needs a stable hostname. Quick tunnels are for a first trial only.

## Setup effort seen

| Agent | Steps for the user | Notes |
|---|---|---|
| Codex, Claude Code, Gemini CLI | 0 | Config and skill files only |
| ChatGPT web | Paste URL, tick a risk box, approve OAuth | 3 clicks |
| Grok web | Paste URL, approve OAuth in a popup | Also needs a completed account profile |
| Gemini web | Paste URL, tick a risk box, Google link consent, approve OAuth, save app | Paid personal plan needed |
| Muse | Message to the agent, key pasted on a hosted page | No MCP |

## Wake

- **Verified:** Claude Code and Codex. A saved inbox session was resumed with a wake notice after a simulated new text. Each agent read only the new event from its saved cursor.
- **Known limit:** Codex desktop holds a writer lock on a thread it has open, and unloads idle threads after 3 hours. The adapter must use the queue and a private runtime, as in our Gmail setup.
- **Not tested:** Claude Code channels, Claude cloud routines, scheduled tasks in ChatGPT, Gemini and Grok, the Muse hook.

## Account facts

- A plus-address is the same account as the base address on Claude. Test identities need separate mailboxes.
- Local agent config and account-level connectors are separate stores. A ChatGPT web plugin does not appear in `codex mcp list`.
- Muse can read a file on a paired Mac through its device reader.

## Still open

Claude.ai, desktop apps, mobile apps, team plans, the Grok header option, Grok Bot, and every wake path marked not tested.

## Desktop apps (read-only inspection, 2026-11-25)

Codex inspected each app's settings with computer use. Nothing was added or changed.

| App | Plan seen | Custom MCP | Fields shown | Web connector visible here | Skills | Shortest schedule | Local MCP |
|---|---|---|---|---|---|---|---|
| ChatGPT / Codex | — | Not inspected: computer use is blocked on this app | — | — | — | — | — |
| Claude | Ultra | Yes: Plugins → Add → Add custom connector | Name, MCP server URL | — (none added yet) | Upload `.skill`, `.zip` or `.md` | Hourly preset; custom cron | Settings → Desktop app → Extensions → Local MCP servers → Edit config |
| Gemini | Ultra | Yes: Connectors → Custom → Cloud MCP | Server URL; optional OAuth client ID and secret | No: the web Developer Mode app does not appear | Write instructions, or upload files or a folder | Hourly | Connectors → Custom → Local MCP (name, command) |
| Grok Bot | Premium | Yes: Connect apps → Add a custom connector | Name, Server URL, HTTP headers, Client ID; type Remote HTTPS or Command | **Yes: `landline-probe` shows as Connected** | Private skills (Markdown); no add control found | No interval form found | Custom connector type "Command" |
| Muse | Power | No add form | — | No | Not found | Not found | Not found |
| Antigravity | Google AI Ultra | Catalog only in the UI | — | No | `skills/<name>/SKILL.md` under `.agents/` or `~/.gemini/config/` | Every hour | `mcp_config.json` (path copy in the UI) |

What this adds:

- **Grok syncs connectors across web and desktop.** The connector added on grok.com was present and connected in the desktop app.
- **Gemini has two separate paths.** The desktop app has Connectors → Custom → Cloud MCP, which is not the web Developer Mode. An app made in Developer Mode does not appear there.
- **Gemini, Grok and Claude desktop apps accept a local command MCP server.** For a user on one Mac, that needs no tunnel and no OAuth.
- **Hourly is the shortest schedule preset** in Claude, Gemini and Antigravity. Claude also takes a custom cron.
- **Muse has no connector form in any surface.**

## The real server (v0.2, 2026-11-25)

The sections above used the probe. These results are from Landline itself. Full list: [STATUS.md](./STATUS.md).

| Client | Path | Result |
|---|---|---|
| Codex CLI | Local MCP with a per-run bearer; `codex exec resume` | Wake → `batch_read` → `batch_ack`, from a self-test and from a real Messages row |
| Claude Code CLI | Per-run `--mcp-config` file with the token from the environment; `claude -p --resume`; prompt on stdin | Same, about 10 seconds a turn |
| Claude Code as a stdio client | `landline mcp --agent <id>` as a command server | Tool call worked. This is the path for Claude desktop, Gemini desktop and Grok desktop |
| ChatGPT web | Plugins → Add custom MCP server, through a Cloudflare quick tunnel | OAuth with a client ID metadata document; then `server/discover` (must fail with "method not found"), `initialize`, `notifications/initialized`, `tools/list`. A chat called `whoami` and `batches_pending` with no approval prompt |
| Scripted OAuth client | Dynamic registration, PKCE, refresh, device flow | 21 checks pass on loopback and through the tunnel |

New facts:

- **ChatGPT stops if `server/discover` succeeds with an empty result.** Answer "method not found" and it continues with `initialize`.
- **ChatGPT asks for every scope in `scopes_supported`.** The consent prompt must let the user choose "Read only".
- **Each ChatGPT plugin has its own client ID document**, so each one becomes its own agent in Landline.
- **A new tunnel name fails DNS on the same Mac for a time** (the resolver caches the first "not found"). Clients in the cloud are not affected.
- **Under launchd the daemon has no Full Disk Access of its own.** A terminal's grant does not carry over.
- **Tailscale prints an admin link and waits** when Funnel is off for the tailnet. It does not exit.
