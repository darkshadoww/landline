#!/usr/bin/env python3
"""Acts as a real OAuth + MCP client against Landline. usage: oauth_flow.py <base-url>"""
import sys, json, re, time, base64, hashlib, secrets, urllib.request, urllib.parse, urllib.error
BASE = sys.argv[1].rstrip("/")
import os, socket
if os.environ.get("RESOLVE_IP"):  # the Mac's resolver caches "not found" for a tunnel name that is seconds old
    _real = socket.getaddrinfo
    _host = urllib.parse.urlparse(BASE).hostname
    socket.getaddrinfo = lambda h, *a, **k: _real(os.environ["RESOLVE_IP"] if h == _host else h, *a, **k)
def req(method, path, data=None, headers=None, form=False):
    url = path if path.startswith("http") else BASE + path
    body = None; h = {"User-Agent": "landline-e2e/1"}; h.update(headers or {})
    if data is not None:
        if form: body = urllib.parse.urlencode(data).encode(); h["Content-Type"] = "application/x-www-form-urlencoded"
        else: body = json.dumps(data).encode(); h["Content-Type"] = "application/json"
    r = urllib.request.Request(url, data=body, method=method, headers=h)
    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, *a, **k): return None
    try:
        resp = urllib.request.build_opener(NoRedirect).open(r, timeout=20)
        return resp.status, dict(resp.headers), resp.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, dict(e.headers), e.read().decode()
ok = lambda name, cond, extra="": print(("PASS " if cond else "FAIL ") + name + (" " + str(extra) if extra else "")) or cond
def authorize(client_id, redirect, scope):
    verifier = secrets.token_urlsafe(40)
    chal = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).rstrip(b"=").decode()
    q = urllib.parse.urlencode({"response_type": "code", "client_id": client_id, "redirect_uri": redirect, "code_challenge": chal,
                                "code_challenge_method": "S256", "state": "st123", "scope": scope, "resource": BASE + "/mcp"})
    s, h, b = req("GET", "/oauth/authorize?" + q)
    m = re.search(r'const id="(req_[0-9a-f]+)"', b)
    if not m: return None, verifier, (s, b[:200])
    for _ in range(30):
        s, h, b = req("GET", "/oauth/pending?id=" + m.group(1)); j = json.loads(b)
        if j.get("redirect"):
            qs = urllib.parse.parse_qs(urllib.parse.urlparse(j["redirect"]).query)
            return qs, verifier, j["status"]
        time.sleep(1)
    return None, verifier, "timeout"

s, h, b = req("POST", "/mcp", {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {}})
ok("401 without a token carries resource_metadata", s == 401 and "resource_metadata=" in (h.get("Www-Authenticate") or h.get("www-authenticate") or ""), (h.get("Www-Authenticate") or h.get("www-authenticate") or "")[:90])
s, h, b = req("GET", "/.well-known/oauth-protected-resource/mcp"); prm = json.loads(b)
ok("protected-resource metadata (path-suffixed)", s == 200 and prm["resource"] == BASE + "/mcp", prm.get("authorization_servers"))
s, h, b = req("GET", "/.well-known/oauth-authorization-server"); asm = json.loads(b)
ok("authorization-server metadata", s == 200 and asm["issuer"] == BASE and "S256" in asm["code_challenge_methods_supported"] and asm["client_id_metadata_document_supported"])
s, h, b = req("GET", "/mcp"); ok("GET /mcp answers 405, no error page", s == 405)

redirect = "https://example.com/cb"
s, h, b = req("POST", "/oauth/register", {"client_name": "E2E Grok", "redirect_uris": [redirect]}); reg = json.loads(b)
ok("dynamic client registration", s == 201 and reg.get("client_id"), reg.get("client_id", "")[:14])
cid = reg["client_id"]
s, h, b = req("GET", "/oauth/authorize?" + urllib.parse.urlencode({"response_type": "code", "client_id": cid, "redirect_uri": "https://evil.example/cb", "code_challenge": "x"}))
ok("wrong redirect_uri refused, no redirect", s == 400)

qs, verifier, status = authorize(cid, redirect, "events:read messages:read contacts:read messages:send")
ok("consent approved on the Mac, code returned with state", bool(qs) and "code" in qs and qs.get("state") == ["st123"], status)
s, h, b = req("POST", "/oauth/token", {"grant_type": "authorization_code", "code": qs["code"][0], "code_verifier": "wrong", "client_id": cid, "redirect_uri": redirect}, form=True)
ok("wrong PKCE verifier refused", s == 400 and json.loads(b)["error"] == "invalid_grant")
s, h, b = req("POST", "/oauth/token", {"grant_type": "authorization_code", "code": qs["code"][0], "code_verifier": verifier, "client_id": cid, "redirect_uri": redirect}, form=True)
ok("a code works once only", s == 400)
qs, verifier, status = authorize(cid, redirect, "events:read messages:read contacts:read messages:send")
s, h, b = req("POST", "/oauth/token", {"grant_type": "authorization_code", "code": qs["code"][0], "code_verifier": verifier, "client_id": cid, "redirect_uri": redirect}, form=True)
tok = json.loads(b); ok("token exchange with PKCE", s == 200 and tok.get("access_token") and tok.get("refresh_token"), tok.get("scope"))
A = {"Authorization": "Bearer " + tok["access_token"]}
s, h, b = req("POST", "/mcp", {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-11-25", "clientInfo": {"name": "e2e"}}}, A)
ok("MCP initialize", s == 200 and json.loads(b)["result"]["serverInfo"]["name"] == "landline")
s, h, b = req("POST", "/mcp", {"jsonrpc": "2.0", "id": 2, "method": "tools/list"}, A); tools = [t["name"] for t in json.loads(b)["result"]["tools"]]
ok("tools/list shows only tools in scope", "contacts_find" in tools and "message_send" in tools and "calls_recent" not in tools and "email_send" not in tools and "contacts_search" not in tools, len(tools))
s, h, b = req("POST", "/mcp", {"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "whoami", "arguments": {}}}, A); who = json.loads(b)["result"]["structuredContent"]
ok("tools/call whoami", who["agent"].startswith("grok") and who["send_policy"] == "off", who["agent"] + " " + " ".join(who["scopes"]))
s, h, b = req("POST", "/mcp", {"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": {"name": "calls_recent", "arguments": {}}}, A)
ok("tool outside the granted scope refused", json.loads(b)["result"].get("isError") is True)
s, h, b = req("POST", "/mcp", {"jsonrpc": "2.0", "id": 5, "method": "tools/call", "params": {"name": "message_send", "arguments": {"to": "+15555550100", "text": "x", "idempotency_key": "e2e-1"}}}, A)
ok("send refused while the agent's send policy is off (scope alone is not enough)", json.loads(b)["result"].get("isError") is True, json.loads(b)["result"]["content"][0]["text"][:60])
s, h, b = req("GET", "/v1/status", None, A); ok("agent token cannot read admin status", s in (401, 404))
s, h, b = req("POST", "/oauth/token", {"grant_type": "refresh_token", "refresh_token": tok["refresh_token"], "client_id": cid}, form=True); tok2 = json.loads(b)
ok("refresh gives a new pair", s == 200 and tok2["refresh_token"] != tok["refresh_token"])
s, h, b = req("POST", "/oauth/token", {"grant_type": "refresh_token", "refresh_token": tok["refresh_token"], "client_id": cid}, form=True)
ok("old refresh token no longer works (rotation)", s == 400)

s, h, b = req("POST", "/oauth/device", {"client_name": "E2E Muse", "scope": "events:read email:read"}); dev = json.loads(b)
ok("device flow started with a user code", s == 200 and re.match(r"^[0-9A-F]{4}-[0-9A-F]{4}$", dev.get("user_code", "")) is not None)
got = None
for _ in range(20):
    s, h, b = req("POST", "/oauth/token", {"grant_type": "urn:ietf:params:oauth:grant-type:device_code", "device_code": dev["device_code"]}, form=True)
    j = json.loads(b)
    if s == 200: got = j; break
    time.sleep(1)
ok("device flow token after approval on the Mac", bool(got), got and got.get("scope"))
if got:
    s, h, b = req("POST", "/v1/tools/whoami", {}, {"Authorization": "Bearer " + got["access_token"]}); w = json.loads(b)
    ok("REST tool call with the device token", s == 200 and w["agent"].startswith("muse"), w.get("agent"))
print("AGENTS", who["agent"], got and w.get("agent"))
