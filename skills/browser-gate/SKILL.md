---
name: browser-gate
description: Hand off a browser CAPTCHA, Cloudflare challenge, human-only 2FA/PIN prompt, or macOS Passkey sheet on a local Chrome tab to the user's authenticated Landline iOS app as a focused remote view, and automatically wake the originating agent thread (Codex, Claude Code, or Antigravity) via Landline once solved. Use whenever automated login or browsing hits a human-only CAPTCHA, Passkey sheet, or interactive verification step.
---

# Browser Gate (Authenticated via Landline)

Hand off a single focused verification widget (CAPTCHA, Cloudflare Turnstile, slider puzzle, Press & Hold, image grid, human-only 2FA/PIN prompt, or macOS Passkey sheet) from a local Chrome tab to the user's paired **Landline iOS app**, with an automatic resume callback to the calling thread when done.

## Security model

- **Paired-device authentication only:** No unauthenticated public links or tokens are ever generated. Every session requires the paired Landline iPhone Bearer token over Landline's existing HTTPS ingress.
- **Opaque deep links:** Alerts use `landline://gate?id=<session_id>` (zero server URLs, zero tokens, zero secrets).
- **Strict automatic closing:** Sessions default to a **5-minute TTL** (max 15 minutes), close **immediately** when the user taps **Done**, close **3 seconds** after verification succeeds or the tab navigates, close **60 seconds** after disconnect if idle, and stop screen capture immediately on disconnect, pause, or disable.
- **Focused crop only:** Streams only the detected widget (`Fit` or `Wide`) clamped inside the Chrome tab viewport — never the full desktop — and switches to display-region capture only while a Chrome or macOS Passkey/Auth sheet is active over that window.
- **Opt-in setting:** Off by default. Enable in **Landline Settings → Browser Gate** (macOS or iOS) or via `landline browser-gate enable`.

## When to use

- A website displays a CAPTCHA (slider, Cloudflare Turnstile, Press & Hold, hCaptcha, reCAPTCHA, Arkose, GeeTest) that requires human solving.
- A website triggers a browser or macOS Passkey sheet (`Passwords`, password manager extension, or Chrome WebAuthn dialog) after checking for automated fallbacks.
- A website displays a human-only 2FA/PIN prompt that cannot be completed automatically.

Do **not** use for routine automated logins, SMS/TOTP codes, or pages that can be completed autonomously.

## How to invoke (MCP tool — preferred)

Every local agent thread connected to Landline MCP can call `browser_gate_open` directly:

```json
{
  "page_id": 123,
  "title": "Security Check",
  "selector": null,
  "keyboard_mode": "auto",
  "done_on_navigate": true,
  "ttl_seconds": 300,
  "harness": "antigravity-app",
  "thread_id": "<YOUR_THREAD_UUID>",
  "notify": true,
  "notify_message": "Security check needs your input on your Mac browser. Tap to verify in Landline."
}
```

### CLI equivalent

```bash
landline browser-gate open \
  --page-id <PAGE_ID> \
  --title "<Short Challenge Title>" \
  --keyboard auto \
  --harness <codex|claude-code|antigravity-app|antigravity-cli> \
  --thread-id <YOUR_THREAD_UUID> \
  --notify
```

## Parameters

- `page_id`: Chrome tab `pageId` from `chrome-devtools` `list_pages`.
- `title`: Short sanitized label shown in the Landline iOS header (max 80 chars, no secrets).
- `selector` *(optional)*: CSS selector of the challenge card; omit to auto-detect CAPTCHAs, OTP/PIN inputs, and extension popups.
- `keyboard_mode` *(optional)*: `auto` (default — automatically opens the iOS numeric keypad for PIN/OTP inputs), `numeric`, or `text`.
- `done_selector` / `done_on_navigate` *(optional)*: Automatic solved detection (in addition to the user's **Done** button).
- `ttl_seconds` *(optional)*: Session lifetime in seconds (`60..900`, defaults to Settings value of `300`).
- `harness` + `thread_id`: Your own thread's harness (`codex`, `claude-code`, `antigravity-app`, or `antigravity-cli`) and UUID so Landline wakes you via `thread_send` once verification finishes.

## After opening a session

- **Do not poll in a loop.** End your turn and wait for the Landline callback (`Browser Gate done: ...`) to wake your thread.
- When woken, inspect the Chrome tab (`page_id`) and resume your work.
- If the task is cancelled before the user acts, call `browser_gate_close` (`landline browser-gate close <id>`) to revoke the session immediately.
