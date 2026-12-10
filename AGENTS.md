# Rules for agents that work on Landline

Read `docs/ARCHITECTURE.md` (separation of responsibilities for triggers, wakes, skills, and rules), `docs/SPEC.md` (what to build), `docs/STATUS.md` (what is verified) and `work/build/AGENTS.md` (ledger and cursor) before you change anything.

## Running commands (strict)

1. **Never run a slow command in the foreground.** Anything that can take more than about 10 seconds (a build of the app, a test script, an agent turn, a tunnel, a daemon, a wait loop) runs in the background with its output in a log file.
2. **Never leave a background command unwatched.** After you start one, read its log until it ends. Check it at least every 30 seconds while you have nothing else to do, and after every other step you take. A command you started is yours until it has ended and you have read its result.
3. **Never hide output.** Do not pipe a slow command into `tail`, `head` or `grep`. Write the full output to the log, then read the log.
4. **Every network call has a timeout.** `curl --max-time N`. Every wait loop has a maximum count and prints its state on each pass.
5. **A hang is a bug to find, not to wait for.** If a log does not move for 30 seconds and the step is not known to be slow, stop the command, inspect (is the daemon answering `/healthz`? what are its children? what is the last log line?), and fix the cause.
6. **Print progress.** A script prints a line at each step and each state change, so a reader of the log can see where it is.
7. **Stop what you start.** Kill your daemons, tunnels, receivers and browsers before you end. Check ports 47600 and 47690–47699, `pgrep -x cloudflared`, and `~/Library/LaunchAgents/com.landline.serve.plist`.

## Testing

- Full-fidelity only: real daemon, real agents, real accounts, real HTTP. No unit tests, no mocks.
- A test instance always sets `LANDLINE_HOME`, `LANDLINE_KEYCHAIN` and `LANDLINE_ADDR`. Never test against the default home.
- Never run `bin/landline <anything>` without the test settings, not even `status` or `gate status`: most commands start the service, and without `LANDLINE_HOME` that is the user's real home on port 47600. (A stray default-home service was found and removed on 2026-11-25 21:56; it was empty.)
- A test instance also sets `LANDLINE_AGENT_HOME` to a temp folder. Without it, `landline setup` and `landline agents add` write to the real `~/.codex`, `~/.claude`, `~/.gemini` and `~/.agents/skills`. (A regression run did this once on 2026-11-25; the entry was removed again by `landline reset`.)
- To stop a regression run, use `scripts/e2e.sh --clean`. A plain `kill` does not stop it: the run goes on and restarts its daemon, and the next run then meets a daemon with another run's key (this cost three runs on 2026-11-25).
- `scripts/e2e.sh` is the regression run. Run it (in the background, log watched) after every change to `internal/` or `cmd/`.
- "Verified" in `docs/STATUS.md` means a real test passed in this repo's history. If a test did not run, the row says "Built" and gives the reason.
- After each test, update `docs/STATUS.md` and the ledger in `work/build/AGENTS.md`.

## Code

- **No duplicate instructions (thin shims only):** Setup prompts, agent automations, webhook routines, and thread seeds must stay thin shims pointing to `/skill.md` (or local `SKILL.md`) and `rules_read`. Never copy Mode, user exceptions, or Landline procedures into setup prompts or wake payloads. See `docs/ARCHITECTURE.md`.
- The store has **one** SQLite connection. Never call the store while a `rows` loop is open: read all rows, close, then query. A violation stops the whole daemon.
- Secrets go to the Keychain, on stdin or in the environment of a child process. Never in arguments, logs, config files or chat.
- Logs hold metadata only: no message text, no tokens, no query strings.
- Every error a user can see has a fix line.

## This Mac

- Never stop or change the persistent services on ports 8000, 8080, 8767, 8788, or their LaunchAgents, or the ngrok tunnel.
- Never pair a second WhatsApp client with the production store, and never call Gmail `users.watch` on the real accounts.
- Do not delete things in the user's accounts. List them in `work/test-matrix/accounts.md`.
