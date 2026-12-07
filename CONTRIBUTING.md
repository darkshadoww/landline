# Contributing to Landline

Thanks for helping improve Landline! Landline is an open-source, local-first macOS gateway that gives AI apps real-time access to your personal channels under strict per-app permissions.

## Getting Started

1. Fork and clone `https://github.com/darkshadoww/landline`.
2. Ensure you have **macOS 13+** and **Go 1.22+** installed.
3. Read [docs/SPEC.md](./docs/SPEC.md) and [docs/STATUS.md](./docs/STATUS.md) before making large architectural changes.
4. For substantial new features or new agent integrations, open an issue first so we can align on the design.

## Repository Layout

- `cmd/landline/` — Daemon entrypoint and CLI commands (`setup`, `serve`, `status`, `doctor`, `mcp`, `agents`, `email`, `gate`, `ingress`, `reset`).
- `app/Landline/` — Native macOS Swift menu-bar app, WKWebView dashboard wrapper, and drag-and-drop permissions window.
- `web/ui/` — Local dashboard SPA (`index.html`, embedded into the Go binary).
- `internal/api/` — Local admin HTTP API, OAuth 2.1 + MCP server, tools (`batch_read`, `agent_send`, `email_label`, `threads_search`, etc.).
- `internal/core/` — Event pipeline, batching, routing, and safe auto-archive orchestration.
- `internal/store/` — Single-connection SQLite store with retention pruning.
- `internal/imsg/`, `internal/calls/`, `internal/contacts/`, `internal/gmailapi/`, `internal/imapsrc/`, `internal/wa/` — Channel watchers and readers.
- `internal/codex/`, `internal/claudecode/`, `internal/antigravity/`, `internal/emailwake/`, `internal/webhook/`, `internal/fire/`, `internal/hookagent/` — Agent wake adapters.
- `internal/gate/` — Optional decision-model noise filter and simulation engine.
- `internal/awake/` — Battery-safe Keep Mac Awake manager (`caffeinate` + optional `pmset`).

## Safe Local Testing

**Never run `bin/landline` without isolated test variables** if you have a live Landline install on the same Mac. Always isolate your test run:

```bash
export LANDLINE_HOME=$(mktemp -d)
export LANDLINE_KEYCHAIN=landline-dev
export LANDLINE_ADDR=127.0.0.1:47691
export LANDLINE_AGENT_HOME=$(mktemp -d)
```

Run the Go test suite with the race detector:

```bash
go test -race ./...
```

Run the isolated end-to-end regression suite:

```bash
scripts/e2e.sh
# Clean up if interrupted:
scripts/e2e.sh --clean
```

Build the Mac app locally:

```bash
zsh app/build.sh --adhoc
```

## Coding & Security Rules

1. **SQLite single connection:** Never issue a second store query while iterating an open `sql.Rows` cursor. Read all rows, close the cursor, then run follow-up queries.
2. **Secrets discipline:** Secrets go in macOS Keychain, stdin, or child process environment — never in CLI arguments, config JSON, logs, or error messages.
3. **Metadata-only logs:** Never log raw message text, email bodies, tokens, or query strings.
4. **Actionable errors:** Every error surfaced to the user must include a clear `fix` hint.
5. **Mailbox safety:** Never weaken `TestNoRequestCanDeleteOrBinMail` in `internal/gmailapi/archive_test.go`. User mail is never deleted or trashed.
6. **Zero personal info:** Keep tests, comments, and docs strictly free of real emails, phone numbers, hostnames, or credentials (use RFC 2606 domains like `example.com` and `555-01xx` phone numbers).

## Pull Request Checklist

- [ ] `go test -race ./...` passes cleanly.
- [ ] New behavior is covered by real HTTP / SQLite / integration tests (avoid unnecessary mocks).
- [ ] `README.md` support matrix and `docs/STATUS.md` updated if adding or verifying a source or agent.
- [ ] No secrets, personal paths, or generated binaries (`bin/`, `dist/`, `work/`) staged.
