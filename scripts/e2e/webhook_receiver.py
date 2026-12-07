#!/usr/bin/env python3
"""A real webhook receiver: verifies the signature, reads the batch with its token, acknowledges it."""
import os, sys, json, hmac, hashlib, urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer
SECRET, TOKEN, API = os.environ["LANDLINE_SIGNING_SECRET"], os.environ["LANDLINE_TOKEN"], os.environ["LANDLINE_API"]
def tool(name, args):
    r = urllib.request.Request(API + "/v1/tools/" + name, data=json.dumps(args).encode(), headers={"Authorization": "Bearer " + TOKEN})
    return json.loads(urllib.request.urlopen(r, timeout=10).read())
class H(BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"]))
        sig = dict(p.split("=", 1) for p in self.headers["Landline-Signature"].split(","))
        want = hmac.new(SECRET.encode(), sig["t"].encode() + b"." + body, hashlib.sha256).hexdigest()
        good = hmac.compare_digest(want, sig["v1"])
        j = json.loads(body)
        print("POST signature_ok=%s type=%s events=%s has_text_field_with_content=%s" % (good, j["type"], j["events"], "hook-marker" in body.decode()), flush=True)
        self.send_response(200 if good else 401); self.end_headers()
        if good:
            b = tool("batch_read", {"batch_id": j["batch_id"]})
            print("batch_read events=%d marker_in_content=%s" % (len(b["events"]), any("hook-marker" in e.get("text", "") for e in b["events"])), flush=True)
            print("batch_ack", tool("batch_ack", {"batch_id": j["batch_id"], "outcome": "no_action", "note": "webhook e2e"}), flush=True)
HTTPServer(("127.0.0.1", int(os.environ.get("LANDLINE_HOOK_PORT", "47698"))), H).serve_forever()
