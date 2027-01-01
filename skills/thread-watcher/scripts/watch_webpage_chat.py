#!/usr/bin/env python3
"""Generic realtime webpage chat watcher bundled with Landline.

Installs a MutationObserver inside an existing background Chrome tab via Chrome DevTools
MCP (default: http://127.0.0.1:9225/mcp), drains newly rendered chat messages on a short
interval, deduplicates against a cursor JSON file, and publishes into Landline or wakes an
agent thread when unseen messages arrive.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import time
import urllib.request
from pathlib import Path

DEFAULT_MCP_URL = os.environ.get("LANDLINE_CHROME_MCP_URL", "http://127.0.0.1:9225/mcp")
DEFAULT_AGY_BRIDGE_URL = os.environ.get("LANDLINE_AGY_BRIDGE_URL", "http://127.0.0.1:9229/send")

PRESETS: dict[str, dict[str, str]] = {
    "discord": {
        "urlPattern": r"https://discord\.com/channels/",
        "titleSelector": "h1",
        "rootSelector": 'ol[data-list-id="chat-messages"]',
        "itemSelector": 'li[id^="chat-messages-"]',
        "idAttr": "id",
        "authorSelector": '[id^="message-username-"]',
        "timeSelector": "time",
        "bodySelector": '[id^="message-content-"]',
        "imageSelector": "img",
    },
    "teams": {
        "urlPattern": r"https://teams\.cloud\.microsoft/",
        "titleSelector": '[data-tid="chat-title"], h2, [role="heading"]',
        "rootSelector": '[data-tid="message-pane-list-viewport"], [role="main"]',
        "itemSelector": '[data-tid="chat-pane-item"]',
        "idAttr": "data-mid",
        "authorSelector": '[data-tid="message-author-name"]',
        "timeSelector": 'time, [data-tid="message-timestamp"]',
        "bodySelector": '[data-tid="message-body"], [data-tid="messageBodyContent"], [id^="content-"]',
        "imageSelector": 'img[alt="image"], img[src^="blob:"]',
    },
    "messenger": {
        "urlPattern": r"https://(?:www\.)?(?:messenger\.com/|facebook\.com/messages/)",
        "titleSelector": '[role="main"] h2, [role="main"] h1',
        "rootSelector": '[role="log"][aria-label^="Messages in conversation"], [role="main"]',
        "itemSelector": 'div[aria-label]:not([role])',
        "idAttr": "aria-label",
        "authorSelector": "h4",
        "timeSelector": "time",
        "bodySelector": "",
        "imageSelector": 'img:not([src*="emoji.php"])',
    },
    "instagram": {
        "urlPattern": r"https://(?:www\.)?instagram\.com/direct/",
        "titleSelector": '[aria-label^="Open the profile page"] h2',
        "rootSelector": '[role="main"]',
        "itemSelector": '[role="group"]:has([aria-roledescription="message"])',
        "idAttr": "data-message-id",
        "authorSelector": 'a[aria-label^="Open the profile page of "]',
        "timeSelector": "time",
        "bodySelector": '[aria-roledescription="message"]',
        "imageSelector": "img, video",
    },
    "generic": {
        "urlPattern": r"https?://",
        "titleSelector": "h1, h2, [role='heading']",
        "rootSelector": "[role='log'], [role='main'], main",
        "itemSelector": "[role='listitem'], [data-message-id], article",
        "idAttr": "data-message-id",
        "authorSelector": "[data-author], .author, strong",
        "timeSelector": "time",
        "bodySelector": "[data-message-body], .message-body, p",
        "imageSelector": "img",
    },
}


def build_install_and_drain_js(
    cfg: dict[str, str],
    title_contains: str,
    namespace: str,
    tab_prefix: str = "🟢 ",
    mark_tab: bool = True,
) -> str:
    cfg_json = json.dumps(cfg)
    title_json = json.dumps(title_contains)
    ns_json = json.dumps(namespace)
    prefix_json = json.dumps(tab_prefix)
    mark_json = "true" if mark_tab else "false"
    return f"""() => {{
  const cfg = {cfg_json};
  const titleContains = {title_json};
  const ns = {ns_json};
  const tabPrefix = {prefix_json};
  const shouldMarkTab = {mark_json};
  const titleEl = cfg.titleSelector ? document.querySelector(cfg.titleSelector) : null;
  const title = (titleEl?.innerText || document.title || '').trim();
  if (titleContains && !title.includes(titleContains)) {{
    return {{ wrongChat: true, title, queued: [] }};
  }}
  const applyTabMark = () => {{
    if (!shouldMarkTab) return;
    if (tabPrefix && !document.title.startsWith(tabPrefix)) {{
      document.title = tabPrefix + document.title;
    }}
    const st = (window.__twIcon = window.__twIcon || {{ busy: false, lastSrc: '', dataUrl: '', origSrc: '', failedSrc: '' }});
    const siteIconEl = Array.from(document.querySelectorAll('link[rel*="icon"]')).find(
      (el) => el.getAttribute('data-tw-favicon') !== '1' && el.href
    );
    if (siteIconEl && siteIconEl.href) {{
      if (st.origSrc !== siteIconEl.href) st.failedSrc = '';
      st.origSrc = siteIconEl.href;
    }}
    const setComposited = (src, dataUrl) => {{
      st.lastSrc = src;
      st.dataUrl = dataUrl;
      st.failedSrc = '';
      let icon = document.querySelector('link[data-tw-favicon="1"]');
      document.querySelectorAll('link[rel*="icon"]').forEach((el) => {{
        if (el !== icon) el.remove();
      }});
      if (!icon) {{
        icon = document.createElement('link');
        icon.rel = 'icon';
        icon.setAttribute('data-tw-favicon', '1');
        document.head.appendChild(icon);
      }}
      icon.type = 'image/png';
      if (icon.href !== dataUrl) icon.href = dataUrl;
    }};
    if (st.dataUrl && (!siteIconEl || siteIconEl.href === st.lastSrc)) {{
      const cur = document.querySelector('link[data-tw-favicon="1"]');
      if (cur && cur.href === st.dataUrl) return;
      setComposited(st.lastSrc, st.dataUrl);
      return;
    }}
    if (st.busy || (st.failedSrc && st.failedSrc === (st.origSrc || location.origin + '/favicon.ico'))) return;
    st.busy = true;
    const drawWithBadge = (url) => new Promise((resolve) => {{
      const img = new Image();
      img.crossOrigin = 'anonymous';
      img.onload = () => {{
        try {{
          const c = document.createElement('canvas');
          c.width = 64;
          c.height = 64;
          const ctx = c.getContext('2d');
          ctx.drawImage(img, 0, 0, 64, 64);
          ctx.beginPath();
          ctx.arc(47, 47, 16, 0, Math.PI * 2);
          ctx.fillStyle = '#ffffff';
          ctx.fill();
          ctx.beginPath();
          ctx.arc(47, 47, 13.5, 0, Math.PI * 2);
          ctx.fillStyle = '#064e3b';
          ctx.fill();
          ctx.beginPath();
          ctx.arc(47, 47, 11.5, 0, Math.PI * 2);
          ctx.fillStyle = '#10b981';
          ctx.fill();
          ctx.beginPath();
          ctx.arc(47, 47, 4.5, 0, Math.PI * 2);
          ctx.fillStyle = '#ffffff';
          ctx.fill();
          resolve(c.toDataURL('image/png'));
        }} catch (_) {{
          resolve('');
        }}
      }};
      img.onerror = () => resolve('');
      img.src = url;
    }});
    (async () => {{
      try {{
        const candidates = [];
        if (st.origSrc) candidates.push(st.origSrc);
        const touch = document.querySelector('link[rel="apple-touch-icon"]');
        if (touch && touch.href) candidates.push(touch.href);
        try {{
          for (const r of performance.getEntriesByType('resource')) {{
            if (r.name && /favicon|\\bicon\\b/i.test(r.name) && /\\.(ico|png|svg|webp)(\\?|$)/i.test(r.name)) {{
              candidates.push(r.name);
            }}
          }}
        }} catch (_) {{}}
        const manifest = document.querySelector('link[rel="manifest"]');
        if (manifest && manifest.href) {{
          try {{
            const resp = await fetch(manifest.href);
            if (resp.ok) {{
              const j = await resp.json();
              for (const ic of (j.icons || [])) {{
                if (ic && ic.src) candidates.push(new URL(ic.src, manifest.href).href);
              }}
            }}
          }} catch (_) {{}}
        }}
        candidates.push(location.origin + '/favicon.ico');
        const tried = new Set();
        for (const u of candidates) {{
          if (!u || tried.has(u)) continue;
          tried.add(u);
          const dataUrl = await drawWithBadge(u);
          if (dataUrl) {{
            st.origSrc = u;
            setComposited(u, dataUrl);
            return;
          }}
        }}
        st.failedSrc = st.origSrc || (location.origin + '/favicon.ico');
      }} finally {{
        st.busy = false;
      }}
    }})();
  }};
  window.__twApplyTabMark = applyTabMark;
  window.__tw = window.__tw || {{}};
  if (!window.__tw[ns]) {{
    const MAX_SEEN_IDS = 2000;
    const state = {{ queue: [], seenDomIds: new Set(), observer: null, titleObserver: null, scanTimer: null, v2Icon: true }};
    const trimSeen = () => {{
      if (state.seenDomIds.size <= MAX_SEEN_IDS) return;
      const drop = state.seenDomIds.size - Math.floor(MAX_SEEN_IDS * 0.75);
      let n = 0;
      for (const k of state.seenDomIds) {{
        state.seenDomIds.delete(k);
        if (++n >= drop) break;
      }}
    }};
    const scan = () => {{
      const curTitleEl = cfg.titleSelector ? document.querySelector(cfg.titleSelector) : null;
      const curTitle = (curTitleEl?.innerText || document.title || '').trim();
      if (titleContains && !curTitle.includes(titleContains)) return;
      const items = document.querySelectorAll(cfg.itemSelector);
      for (const el of items) {{
        const id = (cfg.idAttr ? el.getAttribute(cfg.idAttr) : '') || el.id || '';
        const author = cfg.authorSelector ? (el.querySelector(cfg.authorSelector)?.innerText?.trim() || '') : '';
        const time = cfg.timeSelector
          ? (el.querySelector(cfg.timeSelector)?.getAttribute('datetime') || el.querySelector(cfg.timeSelector)?.innerText?.trim() || '')
          : '';
        const body = cfg.bodySelector
          ? (el.querySelector(cfg.bodySelector)?.innerText?.trim() || '')
          : (el.innerText?.trim() || '');
        const hasImage = cfg.imageSelector ? !!el.querySelector(cfg.imageSelector) : false;
        const key = id || (author + '|' + time + '|' + body.slice(0, 80));
        if (!key || state.seenDomIds.has(key)) continue;
        state.seenDomIds.add(key);
        if (!body && !hasImage) continue;
        state.queue.push({{ id: key, author, time, body: body.slice(0, 1200), hasImage }});
      }}
      trimSeen();
    }};
    const scheduleScan = () => {{
      if (state.scanTimer) return;
      state.scanTimer = setTimeout(() => {{
        state.scanTimer = null;
        scan();
      }}, 250);
    }};
    const root = document.querySelector(cfg.rootSelector) || document.body;
    scan();
    const obs = new MutationObserver(() => scheduleScan());
    obs.observe(root, {{ childList: true, subtree: true }});
    state.observer = obs;
    if (shouldMarkTab) {{
      applyTabMark();
      const headNode = document.head || document.querySelector('title');
      if (headNode) {{
        const tobs = new MutationObserver(() => window.__twApplyTabMark && window.__twApplyTabMark());
        tobs.observe(headNode, {{ childList: true, subtree: true, characterData: true }});
        state.titleObserver = tobs;
      }}
    }}
    window.__tw[ns] = state;
  }} else if (shouldMarkTab) {{
    if (!window.__tw[ns].v2Icon) {{
      try {{ window.__tw[ns].titleObserver?.disconnect(); }} catch (_) {{}}
      const headNode = document.head || document.querySelector('title');
      if (headNode) {{
        const tobs = new MutationObserver(() => window.__twApplyTabMark && window.__twApplyTabMark());
        tobs.observe(headNode, {{ childList: true, subtree: true, characterData: true }});
        window.__tw[ns].titleObserver = tobs;
      }}
      window.__tw[ns].v2Icon = true;
    }}
    applyTabMark();
  }}
  const st = window.__tw[ns];
  const out = st.queue.splice(0, st.queue.length);
  return {{ wrongChat: false, title, installed: true, marked: shouldMarkTab, queued: out }};
}}"""


def _default_mcp_token() -> str:
    env_tok = os.environ.get("LANDLINE_CHROME_MCP_TOKEN", "").strip()
    if env_tok:
        return env_tok
    try:
        tp = Path.home() / ".gemini/config/chrome-devtools-mux/token"
        if tp.is_file():
            return tp.read_text(encoding="utf-8").strip()
    except OSError:
        pass
    return ""


def mcp_call(mcp_url: str, req_id: int, method: str, params: dict, token: str | None = None) -> dict:
    body = json.dumps({"jsonrpc": "2.0", "id": req_id, "method": method, "params": params}).encode("utf-8")
    headers = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
    tok = _default_mcp_token() if token is None else token
    if tok:
        headers["Authorization"] = f"Bearer {tok}"
    req = urllib.request.Request(
        mcp_url,
        data=body,
        headers=headers,
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=15) as resp:
        raw = resp.read().decode("utf-8", errors="replace")
    for line in raw.splitlines():
        if line.startswith("data:"):
            return json.loads(line[5:].strip())
    return json.loads(raw)


def find_page_id(mcp_url: str, req_id: int, url_pattern: str, title_contains: str) -> int | None:
    res = mcp_call(mcp_url, req_id, "tools/call", {"name": "list_pages", "arguments": {}})
    text = "".join(
        item.get("text", "")
        for item in res.get("result", {}).get("content", [])
        if item.get("type") == "text"
    )
    url_re = re.compile(url_pattern)
    candidates: list[tuple[int, int]] = []
    for line in text.splitlines():
        m = re.match(r"^\s*(\d+):\s*(.*?)\s*\((https?://[^)]+)\)", line)
        if not m:
            continue
        pid, title, url = int(m.group(1)), m.group(2), m.group(3)
        if not url_re.search(url):
            continue
        score = 2 if (title_contains and title_contains.lower() in title.lower()) else 1
        candidates.append((score, pid))
    if not candidates:
        return None
    candidates.sort(key=lambda x: (-x[0], x[1]))
    return candidates[0][1]


def load_seen_ids(cursor_file: Path | None) -> set[str]:
    if not cursor_file or not cursor_file.exists():
        return set()
    try:
        data = json.loads(cursor_file.read_text(encoding="utf-8"))
        return set(data.get("seenIds") or []) | set(data.get("seenFallbacks") or [])
    except Exception:
        return set()


def save_seen_ids(cursor_file: Path | None, ids: list[str]) -> None:
    if not cursor_file or not ids:
        return
    cursor_file.parent.mkdir(parents=True, exist_ok=True)
    data = {"seenIds": [], "seenFallbacks": []}
    if cursor_file.exists():
        try:
            data = json.loads(cursor_file.read_text(encoding="utf-8"))
        except Exception:
            pass
    seen = list(dict.fromkeys(list(data.get("seenIds") or []) + ids))[-500:]
    data["seenIds"] = seen
    data["lastCheckedAt"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    cursor_file.write_text(json.dumps(data, indent=2) + "\n", encoding="utf-8")


def find_landline_bin() -> str:
    for cand in (
        "/Applications/Landline.app/Contents/MacOS/landline",
        shutil.which("landline") or "",
        str(Path.home() / ".local/bin/landline"),
    ):
        if cand and os.path.isfile(cand) and os.access(cand, os.X_OK):
            return cand
    return "landline"


def format_notification_text(
    msgs: list[dict],
    label: str,
    forward_to: str | None,
    cursor_file: Path | None,
    is_digest: bool = False,
) -> str:
    prefix = "[REALTIME DIGEST]" if is_digest else "[REALTIME]"
    lines = [f"{prefix} {len(msgs)} new message(s) in {label}:"]
    for m in msgs:
        who = m.get("author") or "Unknown"
        ts = f" ({m['time']})" if m.get("time") else ""
        img = " [image]" if m.get("hasImage") else ""
        body = (m.get("body") or "").replace("\n", " ")[:400]
        lines.append(f"- {who}{ts}{img}: {body}")
    if forward_to:
        lines.append(f"Forward to owning thread: {forward_to}")
    if cursor_file:
        lines.append(f"Cursor file: {cursor_file}")
    return "\n".join(lines)


def should_flush_digest(
    pending: list[dict],
    now: float,
    last_activity_at: float | None,
    first_buffered_at: float | None,
    debounce_seconds: int,
    max_wait_seconds: int,
) -> bool:
    if not pending or last_activity_at is None or first_buffered_at is None:
        return False
    if now - last_activity_at >= debounce_seconds:
        return True
    if max_wait_seconds > 0 and now - first_buffered_at >= max_wait_seconds:
        return True
    return False


def dispatch_notification(args: argparse.Namespace, msgs: list[dict], is_digest: bool = False) -> None:
    if args.dry_run:
        print(json.dumps({"dryRun": True, "digest": is_digest, "count": len(msgs), "messages": msgs}, indent=2), flush=True)
        return
    if args.agent == "landline":
        ll = find_landline_bin()
        text = format_notification_text(msgs, args.label, args.forward_to, args.cursor_file, is_digest=is_digest)
        actor = msgs[-1].get("author") or args.label
        subprocess.run(
            [
                ll,
                "events",
                "publish",
                "--source",
                "webchat",
                "--kind",
                "message",
                "--actor",
                actor,
                "--conversation",
                args.label,
                "--text",
                text,
            ],
            check=False,
        )
        save_seen_ids(args.cursor_file, [str(m.get("id") or "") for m in msgs if m.get("id")])
    elif args.agent == "agy":
        if not args.thread_id:
            raise ValueError("--thread-id is required when --agent agy")
        text = format_notification_text(msgs, args.label, args.forward_to, args.cursor_file, is_digest=is_digest)
        payload = json.dumps({"thread_id": args.thread_id, "message": text}).encode("utf-8")
        req = urllib.request.Request(
            args.agy_bridge_url,
            data=payload,
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=15):
            pass
        save_seen_ids(args.cursor_file, [str(m.get("id") or "") for m in msgs if m.get("id")])
    elif args.notify_cmd:
        payload = json.dumps({"label": args.label, "messages": msgs}).encode("utf-8")
        subprocess.run(args.notify_cmd, input=payload, shell=True, check=False)
        save_seen_ids(args.cursor_file, [str(m.get("id") or "") for m in msgs if m.get("id")])
    else:
        print(json.dumps({"label": args.label, "messages": msgs}), flush=True)


def parse_args() -> argparse.Namespace:
    p = argparse.ArgumentParser(description="Realtime webpage chat watcher for Landline.")
    p.add_argument("--preset", choices=sorted(PRESETS.keys()), default="generic")
    p.add_argument("--selectors-file", type=Path, help="JSON file overriding selector config.")
    p.add_argument("--url-pattern", help="Regex matching target tab URL.")
    p.add_argument("--title-contains", default="", help="Substring required in active chat title.")
    p.add_argument("--label", default="Web chat", help="Human-readable label for notifications.")
    p.add_argument("--namespace", help="Unique JS namespace on window.__tw.")
    p.add_argument("--cursor-file", type=Path, help="Path to cursor JSON containing seenIds.")
    p.add_argument("--mcp-url", default=DEFAULT_MCP_URL)
    p.add_argument("--poll-seconds", type=int, default=10)
    p.add_argument("--debounce-seconds", type=int, default=0, help="Buffer unseen messages until quiet for N seconds.")
    p.add_argument("--max-wait-seconds", type=int, default=0, help="Maximum seconds to buffer before flushing digest.")
    p.add_argument("--ignore-id-regex", help="Regex matched against message id/author to skip.")
    p.add_argument("--agent", choices=["landline", "agy", "custom"], default="landline")
    p.add_argument("--thread-id", help="Target thread ID (required for --agent agy).")
    p.add_argument("--forward-to", help="Optional owning thread ID to mention in wake message.")
    p.add_argument("--agy-bridge-url", default=DEFAULT_AGY_BRIDGE_URL)
    p.add_argument("--notify-cmd", help="Shell command to invoke on new messages (receives JSON on stdin).")
    p.add_argument("--tab-prefix", default="🟢 ", help="Prefix prepended to document.title so the tab is visibly marked.")
    p.add_argument("--no-mark-tab", action="store_true", help="Disable favicon and title marking on the watched tab.")
    p.add_argument("--once", action="store_true", help="Run a single poll/install cycle and exit.")
    p.add_argument("--dry-run", action="store_true", help="Print detected messages instead of dispatching.")
    return p.parse_args()


def main() -> int:
    args = parse_args()
    cfg = dict(PRESETS[args.preset])
    if args.selectors_file:
        cfg.update(json.loads(args.selectors_file.read_text(encoding="utf-8")))
    if args.url_pattern:
        cfg["urlPattern"] = args.url_pattern

    ns = args.namespace or hashlib.sha1(f"{args.label}|{args.title_contains}".encode()).hexdigest()[:10]
    js = build_install_and_drain_js(
        cfg,
        args.title_contains,
        ns,
        tab_prefix=args.tab_prefix,
        mark_tab=not args.no_mark_tab,
    )

    notified_ids: dict[str, None] = {}
    MAX_NOTIFIED_IDS = 2000
    pending: list[dict] = []
    first_buffered_at: float | None = None
    last_activity_at: float | None = None
    ignore_re = re.compile(args.ignore_id_regex) if args.ignore_id_regex else None
    req_id = 1
    if not args.once:
        print(
            f"Starting thread-watcher ({args.label}, poll={args.poll_seconds}s, debounce={args.debounce_seconds}s, ns={ns})...",
            flush=True,
        )

    while True:
        now = time.monotonic()
        sleep_seconds = args.poll_seconds
        try:
            page_id = find_page_id(args.mcp_url, req_id, cfg["urlPattern"], args.title_contains)
            req_id += 1
            if page_id is not None:
                res = mcp_call(
                    args.mcp_url,
                    req_id,
                    "tools/call",
                    {
                        "name": "evaluate_script",
                        "arguments": {
                            "pageId": page_id,
                            "function": js,
                            "waitForStableDom": False,
                        },
                    },
                )
                req_id += 1
                text = "".join(
                    item.get("text", "")
                    for item in res.get("result", {}).get("content", [])
                    if item.get("type") == "text"
                )
                m = re.search(r"```json\s*(\{.*?\})\s*```", text, re.S)
                if m:
                    payload = json.loads(m.group(1))
                    if args.once:
                        print(json.dumps({"pageId": page_id, **payload}, indent=2), flush=True)
                    queued = payload.get("queued") or []
                    if queued:
                        seen = load_seen_ids(args.cursor_file)
                        fresh: list[dict] = []
                        for q in queued:
                            qid = q.get("id")
                            if not qid or qid in seen or qid in notified_ids:
                                continue
                            notified_ids[qid] = None
                            if len(notified_ids) > MAX_NOTIFIED_IDS:
                                for old_id in list(notified_ids.keys())[: len(notified_ids) - int(MAX_NOTIFIED_IDS * 0.75)]:
                                    notified_ids.pop(old_id, None)
                            if ignore_re and (ignore_re.search(str(qid)) or ignore_re.search(str(q.get("author") or ""))):
                                continue
                            fresh.append(q)
                        if fresh:
                            if args.debounce_seconds <= 0 or args.once:
                                dispatch_notification(args, fresh, is_digest=False)
                            else:
                                pending.extend(fresh)
                                if first_buffered_at is None:
                                    first_buffered_at = now
                                last_activity_at = now
            elif args.once:
                print(json.dumps({"pageId": None, "error": "No matching tab found"}), flush=True)
            else:
                sleep_seconds = min(max(args.poll_seconds * 4, 60), 120)
        except Exception as e:
            print(f"Watcher error: {e}", file=sys.stderr, flush=True)
            if args.once:
                return 1
            sleep_seconds = min(max(args.poll_seconds * 4, 60), 120)
        if should_flush_digest(
            pending,
            time.monotonic(),
            last_activity_at,
            first_buffered_at,
            args.debounce_seconds,
            args.max_wait_seconds,
        ):
            try:
                dispatch_notification(args, pending, is_digest=True)
                pending = []
                first_buffered_at = None
                last_activity_at = None
            except Exception as e:
                print(f"Digest dispatch error: {e}", file=sys.stderr, flush=True)
        if args.once:
            return 0
        time.sleep(sleep_seconds)


if __name__ == "__main__":
    raise SystemExit(main())
