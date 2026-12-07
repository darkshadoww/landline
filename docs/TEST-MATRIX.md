# Agent test matrix

Goal: find the most native way for each agent product to read Landline data, send through it, and wake on an event. The results replace the assumed tables in [SPEC.md](./SPEC.md) sections 5 and 6.

Results are recorded per cell as `pass`, `fail`, `partial`, `blocked` or `n/a`, with the date and the evidence.

## Rules

- Tests use test accounts, per-run config and scratch folders. Existing services, agent configs, skills and threads are not changed.
- Agents connect to a probe server with synthetic data. No real messages go to a test account.
- The probe records what each client does: transport, registration method, auth headers, token use, retries.

## Products and surfaces

Every product is tested on four interfaces: CLI, desktop app, web and mobile app.

| Product | CLI | Desktop app | Web | Mobile app |
|---|---|---|---|---|
| ChatGPT / Codex | Codex CLI | ChatGPT app, Codex app | chatgpt.com, Codex cloud | ChatGPT iOS |
| Claude | Claude Code | Claude app (chat, Cowork, Code) | claude.ai | Claude iOS |
| Gemini | Gemini CLI, Antigravity CLI | Gemini app, Antigravity | gemini.google.com | Gemini iOS |
| Grok | Grok Build CLI | Grok app | grok.com | Grok iOS |
| Muse | Muse Code CLI | Muse app | Muse web | Muse iOS, WhatsApp |
| Dots | to confirm | to confirm | to confirm | to confirm |

The eight apps in the first pass: Grok, Muse, ChatGPT, Codex, Dots, Claude, Claude Code, Gemini.

## Account variants

Each product is tested across these, where the product has them.

| Axis | Values |
|---|---|
| Plan | Free, lowest paid plan, team or business plan |
| Identity | Personal email, work email on a company domain |
| Tenancy | Individual account, organization workspace with admin controls |

## Capabilities

| ID | Question |
|---|---|
| C1 | Can the user add a custom remote MCP server? Where in the UI? |
| C2 | Which auth works: OAuth with dynamic registration, OAuth with a client ID metadata document, a pre-registered client, a static header, none? |
| C3 | Can it reach localhost or a private network address, or only a public URL? |
| C4 | Does a read tool call work end to end? |
| C5 | Does a write tool call work? Does the product ask the user to confirm each call? |
| C6 | Can a skill be installed? From a folder, a paste, or an upload? |
| C7 | Can the agent call a REST API from its own shell or VM, with a credential it stores? |
| C8 | Where does the credential end up? Can the user see or revoke it? |
| C9 | Can an outside event start a turn? By API, channel, email trigger, or message? |
| C10 | Scheduled tasks: minimum interval, maximum count, and can a task call the MCP tools? |
| C11 | Can the agent run a listener in its own VM that receives a signed webhook and starts a turn? (Grok, Muse) |
| C12 | Can events always go to one named inbox thread? |
| C13 | Do edited instructions persist across turns and sessions? |
| C14 | After setup on the web, does the connector work in the phone app? |
| C15 | In an organization workspace, which of the above need an admin? |

## Ingress variants

Each cloud surface that passes C1 is tested against the probe behind Tailscale Funnel, Cloudflare Tunnel and ngrok. Local surfaces are tested against localhost.

## Order

1. Paid individual accounts, personal email, main surface of each product. This shows the ceiling.
2. Free accounts on the same surfaces.
3. Work email and organization workspaces.
4. Phone apps and secondary surfaces.
5. Wake experiments: C9, C10, C11 for every product that passed C4.

## Output

One page per product with the recommended setup path, the fallback path, and the limits a user should know. One summary table for the README.
