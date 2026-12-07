#!/bin/zsh
# Full-fidelity end-to-end test with a clean slate. Real daemon, real Codex or Claude Code turns, real HTTP,
# a real webhook receiver and a real OAuth client. Nothing is mocked.
# It runs in its own data folder, Keychain service and port, and removes all of it at the end.
# Left behind on purpose: one inbox thread per run (the agents have no delete command); its id is printed.
#
#   scripts/e2e.sh                         agent path with synthetic events (no private data is read)
#   LANDLINE_E2E_AGENT=claude-code scripts/e2e.sh
#   LANDLINE_E2E_SOURCES=1 scripts/e2e.sh  also turn on Messages, calls and contacts and check real reads (counts only)
#   LANDLINE_TEST_EMAIL=you@example.com LANDLINE_TEST_PASSWORD_FILE=/path scripts/e2e.sh   adds the email source
set -uo pipefail
cd "$(dirname "$0")/.."
# scripts/e2e.sh --clean   stops a run that is still going (or was killed) and removes everything it made.
STATE=/tmp/landline-e2e.current
if [[ "${1:-}" == --clean ]]; then
  [[ -f $STATE ]] || { print "no earlier run is recorded"; exit 0; }
  source $STATE
  kill -9 $E2E_PID 2>/dev/null; pkill -9 -f "scripts/e2e/webhook_receiver.py" 2>/dev/null
  ./bin/landline reset --yes 2>&1 | grep -E "ok |warn"
  [[ -d "$LANDLINE_HOME" && "$LANDLINE_HOME" == /tmp/landline-e2e.* ]] && rm -r "$LANDLINE_HOME"
  rm -f $STATE; exit 0
fi
go build -o bin/landline ./cmd/landline || exit 1
# A daemon left by an earlier run would answer on the port with another run's key. Refuse to start on top of it.
if curl -s --max-time 2 -o /dev/null http://127.0.0.1:47695/healthz; then print "port 47695 is in use by an earlier run. Stop it first: lsof -iTCP:47695 -sTCP:LISTEN"; exit 9; fi
export LANDLINE_HOME=$(mktemp -d /tmp/landline-e2e.XXXXXX) LANDLINE_KEYCHAIN=landline-e2e-$$ LANDLINE_ADDR=127.0.0.1:47695 LANDLINE_QUIET_SECONDS=3
# Agent configs (~/.codex, ~/.claude, ~/.gemini, ~/.agents/skills) are redirected: the test never writes to the real ones.
export LANDLINE_AGENT_HOME=$LANDLINE_HOME/agent-home; mkdir -p $LANDLINE_AGENT_HOME
export LANDLINE_LAUNCHD_LABEL=com.landline.e2e-$$   # its own launchd job: the real one is never touched
export LANDLINE_ADMIN_TOKEN_FILE=1   # the admin token lives in the Keychain; this also writes it to a file for this script
export LANDLINE_TEST_CONSENT=Send,Allow   # answers the native dialogs; honored only because LANDLINE_HOME is set
print "export E2E_PID=$$ LANDLINE_HOME=$LANDLINE_HOME LANDLINE_KEYCHAIN=$LANDLINE_KEYCHAIN LANDLINE_ADDR=$LANDLINE_ADDR LANDLINE_AGENT_HOME=$LANDLINE_AGENT_HOME LANDLINE_LAUNCHD_LABEL=$LANDLINE_LAUNCHD_LABEL" > $STATE
L=$PWD/bin/landline; fails=0; AGENT=${LANDLINE_E2E_AGENT:-codex}; BASE=http://$LANDLINE_ADDR
step(){ print -- "\n== $1"; }
check(){ if eval "$2"; then print "  pass  $1"; else print "  FAIL  $1"; fails=$((fails+1)); fi }
cleanup(){ pkill -P $$ -f "landline (setup|agents|email)" 2>/dev/null; [[ -n "${RECV:-}" ]] && kill $RECV 2>/dev/null; $L reset --yes >/dev/null 2>&1; [[ -d "$LANDLINE_HOME" && "$LANDLINE_HOME" == /tmp/landline-e2e.* ]] && rm -r "$LANDLINE_HOME"; rm -f $STATE; }
trap cleanup EXIT
trap 'exit 130' INT TERM   # a stopped run still cleans up
db(){ sqlite3 -readonly $LANDLINE_HOME/landline.db "$1"; }
# batch_state <agent> <marker>: state of the batch that holds the event with this marker
batch_state(){ db "select b.state||':'||coalesce(b.outcome,'') from batches b join batch_events be on be.batch_id=b.id join events e on e.seq=be.seq where b.agent_id='$1' and e.text like '%$2%'"; }
wait_state(){ local n=0; until [[ "$(batch_state $1 $2)" == $3* ]] || (( n >= ${4:-60} )); do sleep 2; n=$((n+1)); done; [[ "$(batch_state $1 $2)" == $3* ]]; }
tool(){ local body=${3:-}; [[ -z "$body" ]] && body='{}'; curl -s --max-time 20 -X POST $BASE/v1/tools/$2 -H "Authorization: Bearer $(security find-generic-password -s $LANDLINE_KEYCHAIN -a agent:$1 -w)" -d "$body"; }

step "G1 setup"
REAL_CODEX_HASH=$(shasum -a 256 ~/.codex/config.toml 2>/dev/null | awk '{print $1}')
args=(--no-start-at-login --agent $AGENT --yes)
[[ -n "${LANDLINE_E2E_SOURCES:-}" ]] && args+=(--sources auto) || args+=(--sources none)
if [[ -n "${LANDLINE_TEST_EMAIL:-}" ]]; then args+=(--email "$LANDLINE_TEST_EMAIL" --password-file "$LANDLINE_TEST_PASSWORD_FILE"); else args+=(--skip-email); fi
$L setup $args; check "setup exits 0 (includes a real wake of $AGENT)" "[[ $? -eq 0 ]]"
check "daemon answers" "curl -sf --max-time 3 $BASE/healthz >/dev/null"
check "doctor passes" "$L doctor >/dev/null 2>&1"
check "setup is idempotent" "$L setup $args >/dev/null 2>&1"
T=$(cat $LANDLINE_HOME/admin.token)
pub(){ curl -s --max-time 10 -X POST $BASE/v1/events -H "Authorization: Bearer $T" -d "$1"; }

step "G1 programmatic install (redirected agent home)"
check "the agent program lists Landline after setup" "[[ -n \"\$(find $LANDLINE_AGENT_HOME -name SKILL.md -path '*landline-inbox*')\" ]]"
check "the real Codex config was not modified" "[[ \"\$(shasum -a 256 ~/.codex/config.toml 2>/dev/null | awk '{print \$1}')\" == \"\$REAL_CODEX_HASH\" ]]"

step "G2 event API, buckets, idempotency"
check "no token is refused" "[[ \$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' -X POST $BASE/v1/events -d '{}') == 401 ]]"
check "person message is bucket people" "pub '{\"source\":\"e2e\",\"kind\":\"message\",\"actor\":\"maya@example.com\",\"subject\":\"Dinner Friday?\",\"text\":\"m-people Still on for 7?\",\"idempotency_key\":\"k1\"}' | grep -q '\"bucket\":\"people\"'"
check "retry with the same key is a duplicate" "pub '{\"source\":\"e2e\",\"kind\":\"message\",\"actor\":\"maya@example.com\",\"text\":\"m-people Still on for 7?\",\"idempotency_key\":\"k1\"}' | grep -q '\"duplicate\":true'"
check "missing source is refused with a reason" "pub '{\"kind\":\"x\"}' | grep -q 'source and kind'"

step "G3 wake and acknowledge (real $AGENT turn)"
check "the person message woke $AGENT and was acknowledged" "wait_state $AGENT m-people acked 90"
check "agent can read the person message" "tool $AGENT search '{\"query\":\"Dinner\"}' | grep -q Dinner"
check "a second acknowledgement is harmless" "tool $AGENT batch_ack \"{\\\"batch_id\\\":\\\"\$(db \"select b.id from batches b where b.agent_id='$AGENT' and b.state='acked' limit 1\")\\\",\\\"outcome\\\":\\\"no_action\\\"}\" | grep -q ok"

step "G2 scopes"
$L agents add local --id poller --name Poller >/dev/null 2>&1
check "whoami lists scopes" "tool poller whoami | grep -q 'messages:read'"
check "a send is refused while the policy is off" "tool poller message_send '{\"to\":\"+15555550100\",\"text\":\"x\",\"idempotency_key\":\"s1\"}' | grep -q 'does not hold'"
$L agents scopes poller -calls:read >/dev/null 2>&1
check "a removed scope blocks its tool" "tool poller calls_recent | grep -q 'does not hold the calls:read'"
$L agents rotate poller >/dev/null 2>&1
check "the rotated token works and the agent polls its batches" "tool poller batches_pending | grep -q batches"

if [[ -n "${LANDLINE_E2E_SOURCES:-}" ]]; then
step "G2 real sources on this Mac (counts only)"
check "contacts_search returns contacts" "tool $AGENT contacts_search '{\"query\":\"a\",\"limit\":3}' | grep -q '\"name\"'"
check "conversations_recent returns conversations" "tool $AGENT conversations_recent '{\"limit\":3}' | grep -q '\"last_at\"'"
check "calls_recent returns calls" "tool $AGENT calls_recent '{\"limit\":3}' | grep -q '\"source\":\"calls\"'"
check "status shows the three sources ok" "[[ \$($L status --json | python3 -c \"import sys,json;print(sum(s['state']=='ok' for s in json.load(sys.stdin)['sources']))\") -ge 3 ]]"
fi

step "G3 webhook (real receiver, signature checked)"
$L agents add webhook --url http://127.0.0.1:47694/hook 2>/dev/null | grep '^LANDLINE_' > $LANDLINE_HOME/hook.env
( set -a; . $LANDLINE_HOME/hook.env; set +a; LANDLINE_API=$BASE LANDLINE_HOOK_PORT=47694 python3 scripts/e2e/webhook_receiver.py > $LANDLINE_HOME/hook.log 2>&1 ) &
RECV=$!; sleep 1
pub '{"source":"e2e","kind":"message","actor":"dana@example.com","text":"hook-marker can you call me back?","idempotency_key":"h1"}' >/dev/null
check "signed POST → receiver read the batch → acknowledged" "wait_state webhook hook-marker acked 20"
check "the receiver verified the signature" "grep -q 'signature_ok=True' $LANDLINE_HOME/hook.log"
check "the POST body held no message text" "grep -q 'has_text_field_with_content=False' $LANDLINE_HOME/hook.log"

step "G2 classifier gate"
$L gate on --provider command --command 'cat >/dev/null; echo SKIP small talk' >/dev/null 2>&1
pub '{"source":"e2e","kind":"message","actor":"dana@example.com","text":"gate-skip ok thanks","idempotency_key":"g1"}' >/dev/null
check "SKIP stops the wake and keeps the event" "wait_state webhook gate-skip skipped 15 && tool poller search '{\"query\":\"gate-skip\"}' | grep -q gate-skip"
curl -s --max-time 5 -X POST $BASE/v1/gate -H "Authorization: Bearer $T" -d '{"provider":"command","command":"exit 3","test":"false"}' >/dev/null
pub '{"source":"e2e","kind":"message","actor":"dana@example.com","text":"gate-broken are you free at 5?","idempotency_key":"g2"}' >/dev/null
check "a failing classifier wakes the agent" "wait_state webhook gate-broken acked 20"
$L gate off >/dev/null 2>&1

step "G4 OAuth and MCP (real client flow on loopback)"
python3 scripts/e2e/oauth_client.py $BASE > $LANDLINE_HOME/oauth.log 2>&1
check "every OAuth and MCP check passed ($(grep -c '^PASS' $LANDLINE_HOME/oauth.log) checks)" "! grep -q '^FAIL\|Traceback' $LANDLINE_HOME/oauth.log && grep -q '^AGENTS' $LANDLINE_HOME/oauth.log"
grep '^FAIL' $LANDLINE_HOME/oauth.log

step "G4 outside-access guard and pause"
check "a foreign Host is refused" "[[ \$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' $BASE/healthz -H 'Host: evil.example') == 421 ]]"
check "a cross-origin browser request is refused" "[[ \$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' $BASE/healthz -H 'Origin: https://evil.example') == 403 ]]"
check "a request that came through a proxy cannot reach the admin API" "[[ \$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' $BASE/v1/status -H \"Authorization: Bearer $T\" -H 'X-Forwarded-For: 1.2.3.4') == 404 ]]"
$L pause >/dev/null 2>&1
check "pause refuses outside requests and keeps local ones" "[[ \$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' $BASE/healthz -H 'X-Forwarded-For: 1.2.3.4') == 503 && \$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' $BASE/healthz) == 200 ]]"
$L resume >/dev/null 2>&1

step "G6 restart keeps state"
N=$(db "select count(*) from events")
kill $(cat $LANDLINE_HOME/daemon.pid); sleep 1; $L open --no-browser
check "events survive a restart" "[[ \$(db 'select count(*) from events') -ge $N ]]"
check "agents survive a restart" "[[ \$($L status --json | python3 -c \"import sys,json;print(len(json.load(sys.stdin)['agents']))\") -ge 3 ]]"

step "G2 per-event acknowledgement"
pub '{"source":"e2e","kind":"message","actor":"a@example.com","text":"ack-one first","idempotency_key":"ea1"}' >/dev/null
pub '{"source":"e2e","kind":"message","actor":"a@example.com","text":"ack-two second","idempotency_key":"ea2"}' >/dev/null
n=0; until [[ "$(batch_state poller ack-one)" == waiting* ]] || (( n >= 20 )); do sleep 1; n=$((n+1)); done
S1=$(db "select seq from events where text like '%ack-one%'"); S2=$(db "select seq from events where text like '%ack-two%'")
tool poller event_ack "{\"seq\":$S1,\"outcome\":\"no_action\"}" >/dev/null
check "one event acknowledged: the batch still waits" "[[ \"\$(batch_state poller ack-one)\" == waiting* ]]"
tool poller event_ack "{\"seq\":$S2,\"outcome\":\"notified\"}" >/dev/null
check "every event acknowledged: the batch is acknowledged with the stronger outcome" "[[ \"\$(batch_state poller ack-two)\" == acked:notified* ]]"

step "G3 rules and notes reach the agent through tools (no file access)"
print "Tell me about anything from my landlord. RULE-MARKER-42" >> $LANDLINE_HOME/INSTRUCTIONS.md
check "rules_read returns the user's rules" "tool $AGENT rules_read | grep -q RULE-MARKER-42"
check "learnings_add saves a note and rules_read shows it" "tool $AGENT learnings_add '{\"note\":\"prefers short answers NOTE-MARKER-7\"}' | grep -q ok && tool $AGENT rules_read | grep -q NOTE-MARKER-7"
check "the note is in LEARNINGS.md, not in INSTRUCTIONS.md" "grep -q NOTE-MARKER-7 $LANDLINE_HOME/LEARNINGS.md && ! grep -q NOTE-MARKER-7 $LANDLINE_HOME/INSTRUCTIONS.md"
check "the wake prompt enforces Landline Mode precedence and dedicated Codex MCP override" "grep -q 'Notify only / Assist' internal/codex/codex.go && grep -q 'mcp_servers.landline_wake' internal/codex/codex.go && grep -q 'landline' internal/claudecode/claudecode.go"

step "G4 proxy secret: a request marked by the proxy is an outside request"
curl -s --max-time 5 -X POST $BASE/v1/ingress -H "Authorization: Bearer $T" -d '{"provider":"manual","hostname":"landline.example.com","proxy_secret":"e2e-proxy-secret-0123456789abcdef"}' >/dev/null
check "with the proxy header the admin API is not reachable" "[[ \$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' $BASE/v1/status -H \"Authorization: Bearer $T\" -H 'Landline-Proxy-Secret: e2e-proxy-secret-0123456789abcdef') == 404 ]]"
check "without it a local call still works" "[[ \$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' $BASE/v1/status -H \"Authorization: Bearer $T\") == 200 ]]"
n=0; until [[ "$(db "select v from kv where k='ingress.url'")" == https://landline.example.com ]] || (( n >= 10 )); do sleep 1; n=$((n+1)); done   # the supervisor applies a new setting within 2 seconds
check "public metadata names the public address" "curl -s --max-time 5 $BASE/.well-known/oauth-authorization-server -H 'Landline-Proxy-Secret: e2e-proxy-secret-0123456789abcdef' | grep -q 'https://landline.example.com'"
curl -s --max-time 5 -X POST $BASE/v1/ingress -H "Authorization: Bearer $T" -d '{"provider":"off","proxy_secret":""}' >/dev/null

step "G5 sends: one message for many calls"
$L agents send poller allow < /dev/null >/dev/null 2>&1
check "an unlinked channel fails cleanly and the same key with another message is a conflict" "tool poller message_send '{\"to\":\"+15555550100\",\"text\":\"one\",\"channel\":\"whatsapp\",\"idempotency_key\":\"g5a\"}' | grep -q send_failed && tool poller message_send '{\"to\":\"+15555550100\",\"text\":\"two\",\"channel\":\"whatsapp\",\"idempotency_key\":\"g5a\"}' | grep -q idempotency_conflict"
if [[ -n "${LANDLINE_E2E_SELF:-}" ]]; then
  K="storm-$$-$(date +%s)"; BODY="{\"to\":\"$LANDLINE_E2E_SELF\",\"text\":\"Landline send storm $K (automated, ignore)\",\"idempotency_key\":\"$K\"}"
  pids=(); for i in {1..20}; do tool poller message_send "$BODY" > $LANDLINE_HOME/storm.$i 2>&1 & pids+=($!); done
  wait $pids   # only these 20: a bare `wait` would also wait for the webhook receiver, which never ends
  sleep 3
  KHEX=$(print -n "$K" | xxd -p | tr -d '\n' | tr a-f A-F)   # newer macOS keeps the text only in a binary column
  check "20 calls at once with one key: one send in the ledger" "[[ \$(db \"select count(*) from sends where idem='$K'\") == 1 ]]"
  check "19 of the 20 answers say duplicate" "[[ \$(cat $LANDLINE_HOME/storm.* | grep -c '\"duplicate\":true') == 19 ]]"
  check "exactly one message left through Messages (counted in the Messages database)" "[[ \$(sqlite3 -readonly ~/Library/Messages/chat.db \"select count(*) from message where is_from_me=1 and (text like '%$K%' or instr(hex(attributedBody), '$KHEX') > 0)\") == 1 ]]"
  SID=$(db "select id from sends where idem='$K'")
  check "a text that left the Mac cannot be revoked" "tool poller send_revoke \"{\\\"id\\\":\\\"$SID\\\"}\" | grep -q not_revocable"
else
  print "  skip  real send storm (set LANDLINE_E2E_SELF to your own iMessage address to run it)"
fi

step "G6 doctor names the fault and the fix"
security delete-generic-password -s $LANDLINE_KEYCHAIN -a agent:poller >/dev/null 2>&1
$L doctor > $LANDLINE_HOME/doctor.out 2>&1; DR=$?
check "a missing agent token fails doctor with the repair command" "[[ $DR -ne 0 ]] && grep -q 'agents rotate poller' $LANDLINE_HOME/doctor.out"
$L agents rotate poller >/dev/null 2>&1
check "after the repair doctor passes" "$L doctor >/dev/null 2>&1"

step "G7 deboarding: agents remove gives a verified receipt"
mkdir -p $LANDLINE_AGENT_HOME/.gemini/config
$L agents add antigravity >/dev/null 2>&1
$L agents add local --id deboard-me --name Deboard >/dev/null 2>&1
DT=$(security find-generic-password -s $LANDLINE_KEYCHAIN -a agent:deboard-me -w)
check "the entry and the skill exist before the removal" "grep -q '\"landline\"' $LANDLINE_AGENT_HOME/.gemini/config/mcp_config.json && [[ -d $LANDLINE_AGENT_HOME/.gemini/config/skills/landline-inbox ]]"
$L agents remove antigravity --json > $LANDLINE_HOME/deboard.json 2>/dev/null
check "the receipt has its five fields and every step passed" "python3 -c 'import json,sys; r=json.load(open(sys.argv[1]))[\"receipt\"]; s=r[\"automated_steps\"]; assert r[\"agent\"]==\"antigravity\" and r[\"kind\"]==\"antigravity\" and isinstance(r[\"manual_links\"],list) and isinstance(r[\"cleanup_prompt\"],str); assert len(s)>=5 and all(x[\"ok\"] for x in s); assert any(\"MCP entry\" in x[\"step\"] and \"0 Landline entries\" in x[\"detail\"] for x in s)' $LANDLINE_HOME/deboard.json"
check "0 MCP entries and 0 skill folders after the removal" "! grep -q '\"landline\"' $LANDLINE_AGENT_HOME/.gemini/config/mcp_config.json && [[ ! -e $LANDLINE_AGENT_HOME/.gemini/config/skills/landline-inbox ]]"
check "DELETE over HTTP returns the receipt" "curl -s --max-time 60 -X DELETE $BASE/v1/agents/deboard-me -H \"Authorization: Bearer $T\" | python3 -c 'import json,sys; d=json.load(sys.stdin); r=d[\"receipt\"]; sys.exit(0 if d[\"ok\"] and r[\"agent\"]==\"deboard-me\" and all(x[\"ok\"] for x in r[\"automated_steps\"]) else 1)'"
check "the token of the removed agent is refused" "[[ \$(curl -s --max-time 10 -o /dev/null -w '%{http_code}' -X POST $BASE/v1/tools/whoami -H \"Authorization: Bearer $DT\") == 401 ]]"
check "0 agent rows, 0 tokens, 0 Keychain items of the removed agents" "[[ \$(db \"select count(*) from oauth_tokens where agent_id in ('antigravity','deboard-me')\") == 0 && \$(db \"select count(*) from agents where id in ('antigravity','deboard-me')\") == 0 ]] && ! security find-generic-password -s $LANDLINE_KEYCHAIN -a agent:deboard-me >/dev/null 2>&1"
check "reset over HTTP needs the confirmation" "[[ \$(curl -s --max-time 10 -o /dev/null -w '%{http_code}' -X POST $BASE/v1/reset -H \"Authorization: Bearer $T\" -d '{}') == 400 ]]"

step "G7 long-poll and wake-signal token"
$L agents add local --id poller-wait --name PollerWait >/dev/null 2>&1
PT=$(security find-generic-password -s $LANDLINE_KEYCHAIN -a agent:poller-wait -w)
SIG=$(curl -s --max-time 10 -X POST $BASE/v1/signal-token -H "Authorization: Bearer $PT" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("signal_token",""))')
check "a wake-signal token is made" "[[ $SIG == lls_* ]]"
check "nothing waits: the long-poll answers 204 at the timeout" "[[ \$(curl -s --max-time 10 -o /dev/null -w '%{http_code}' '$BASE/v1/batches/wait?timeout=1' -H \"Authorization: Bearer $SIG\") == 204 ]]"
check "the signal token opens no tool" "[[ \$(curl -s --max-time 10 -o /dev/null -w '%{http_code}' -X POST $BASE/v1/tools/batches_pending -H \"Authorization: Bearer $SIG\" -d '{}') == 401 ]]"
(curl -s --max-time 40 "$BASE/v1/batches/wait?timeout=30" -H "Authorization: Bearer $SIG" > $LANDLINE_HOME/wait.json) &
WP=$!
curl -s --max-time 10 -X POST $BASE/v1/events -H "Authorization: Bearer $T" -d '{"source":"doorbell","kind":"ring","actor":"door","text":"long-poll check","idempotency_key":"e2e-longpoll"}' >/dev/null
wait $WP
check "a held long-poll is released by a new batch, with a count and nothing else" "python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); assert d==dict(pending=True,count=d[\"count\"]) and d[\"count\"]>=1' $LANDLINE_HOME/wait.json"
$L agents remove poller-wait >/dev/null 2>&1
check "the signal token dies with its agent" "[[ \$(curl -s --max-time 10 -o /dev/null -w '%{http_code}' '$BASE/v1/batches/wait?timeout=1' -H \"Authorization: Bearer $SIG\") == 401 ]]"

step "G7 Grok Bot signed webhook delivery, independent consumer test, and deboarding"
GB_LOG=$LANDLINE_HOME/grokbot-recv.json
GB_PORT=47698
GB_SEC="whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
python3 - "$GB_PORT" "$GB_SEC" "$GB_LOG" <<'PY' &
import base64, hashlib, hmac, http.server, json, sys
port, secret, out = int(sys.argv[1]), sys.argv[2], sys.argv[3]
raw_key = base64.b64decode(secret.removeprefix("whsec_"))
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        wid = self.headers.get("webhook-id", "")
        wts = self.headers.get("webhook-timestamp", "")
        wsig = self.headers.get("webhook-signature", "")
        want = "v1," + base64.b64encode(hmac.new(raw_key, f"{wid}.{wts}.".encode() + body, hashlib.sha256).digest()).decode()
        with open(out, "w") as f:
            json.dump({"ok": hmac.compare_digest(wsig, want), "wid": wid, "bytes": len(body)}, f)
        self.send_response(200); self.end_headers()
    def log_message(self, *a): pass
http.server.HTTPServer(("127.0.0.1", port), H).handle_request()
PY
GB_PID=$!
sleep 0.4
check "Grok Bot connects with Standard Webhooks secret in Keychain" "curl -sf --max-time 10 -X POST $BASE/v1/agents -H \"Authorization: Bearer $T\" -d '{\"kind\":\"grokbot\",\"id\":\"e2e-grokbot\",\"name\":\"E2E Grok Bot\",\"url\":\"http://127.0.0.1:'$GB_PORT'/hook\",\"secret\":\"'$GB_SEC'\"}' | python3 -c 'import json,sys; d=json.load(sys.stdin); sys.exit(0 if d[\"agent\"][\"id\"]==\"e2e-grokbot\" else 1)'"
check "independent consumer test delivers valid Standard Webhooks HMAC to Grok Bot" "curl -sf --max-time 15 -X POST $BASE/v1/agents/e2e-grokbot/test -H \"Authorization: Bearer $T\" -d '{}' | python3 -c 'import json,sys; d=json.load(sys.stdin); sys.exit(0 if d[\"ok\"] and d[\"delivery_mode\"]==\"push\" else 1)' && python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); sys.exit(0 if d[\"ok\"] and d[\"bytes\"]>0 else 1)' $GB_LOG"
wait $GB_PID 2>/dev/null || true
check "Grok Bot deboarding revokes token and removes webhook secret" "curl -sf --max-time 15 -X DELETE $BASE/v1/agents/e2e-grokbot -H \"Authorization: Bearer $T\" | python3 -c 'import json,sys; d=json.load(sys.stdin); sys.exit(0 if d[\"ok\"] and all(x[\"ok\"] for x in d[\"receipt\"][\"automated_steps\"]) else 1)' && ! security find-generic-password -s $LANDLINE_KEYCHAIN -a hook:e2e-grokbot >/dev/null 2>&1"

step "G6 start at login, crash in the middle of a wake, recovery (own launchd job $LANDLINE_LAUNCHD_LABEL)"
$L setup ${args:#--no-start-at-login} --start-at-login > $LANDLINE_HOME/login.out 2>&1
check "the service runs under launchd" "launchctl print gui/$(id -u)/$LANDLINE_LAUNCHD_LABEL 2>/dev/null | grep -q 'state = running'"
# The real service can be installed on this Mac: its file may exist, but it must not name this run's data folder.
check "the real job name was not used" "! grep -qs \"$LANDLINE_HOME\" ~/Library/LaunchAgents/com.landline.serve.plist"
P1=$(launchctl print gui/$(id -u)/$LANDLINE_LAUNCHD_LABEL 2>/dev/null | awk '/pid =/{print $3; exit}')
pub '{"source":"e2e","kind":"message","actor":"bank@example.com","text":"crash-marker new sign-in","idempotency_key":"crash1"}' >/dev/null
n=0; until [[ "$(batch_state $AGENT crash-marker)" == delivering* ]] || (( n >= 40 )); do sleep 0.5; n=$((n+1)); done
check "the wake was in progress" "[[ \"\$(batch_state $AGENT crash-marker)\" == delivering* ]]"
kill -9 $P1
n=0; until curl -sf --max-time 2 $BASE/healthz >/dev/null || (( n >= 30 )); do sleep 1; n=$((n+1)); done
P2=$(launchctl print gui/$(id -u)/$LANDLINE_LAUNCHD_LABEL 2>/dev/null | awk '/pid =/{print $3; exit}')
check "launchd started the service again after kill -9" "[[ -n \"$P2\" && \"$P1\" != \"$P2\" ]]"
check "the interrupted batch was delivered again and acknowledged" "wait_state $AGENT crash-marker acked 90"
check "no event was lost in the crash" "[[ \$(db \"select count(*) from events where text like '%crash-marker%'\") == 1 ]]"

print "\nInbox thread left by this run: $(db "select config from agents where id='$AGENT'")"
step "G1 reset leaves nothing behind"
kill $RECV 2>/dev/null; RECV=
RJ=/tmp/landline-e2e-reset.$$.json
$L reset --yes --json > $RJ 2>/dev/null
check "reset printed receipts and steps, and every step passed" "python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); s=d[\"steps\"]; n=[x[\"step\"] for x in s]; assert len(d[\"receipts\"])>=1 and all(x[\"ok\"] for r in d[\"receipts\"] for x in r[\"automated_steps\"]); assert all(x[\"ok\"] for x in s); assert all(k in n for k in [\"WhatsApp\",\"public address\",\"start at login\",\"Keychain\",\"data folder\",\"final check\"]); assert any(\"myaccount.google.com/permissions\" in x[\"detail\"] for x in s)' $RJ"
rm -f $RJ
check "data folder removed" "[[ ! -e $LANDLINE_HOME/landline.db ]]"
check "Keychain items removed" "! security find-generic-password -s $LANDLINE_KEYCHAIN >/dev/null 2>&1"
check "daemon stopped" "! curl -sf --max-time 2 $BASE/healthz >/dev/null"
check "launchd job and its file removed" "! launchctl print gui/$(id -u)/$LANDLINE_LAUNCHD_LABEL >/dev/null 2>&1 && [[ ! -e ~/Library/LaunchAgents/$LANDLINE_LAUNCHD_LABEL.plist ]]"
check "no Landline entry or skill left in the agent home" "[[ -z \"\$(grep -rl landline $LANDLINE_AGENT_HOME --include='*.toml' --include='*.json' 2>/dev/null)\" && -z \"\$(find $LANDLINE_AGENT_HOME -name landline-inbox 2>/dev/null)\" ]]"
check "no process of this run is left" "! pgrep -f \"$LANDLINE_HOME\" >/dev/null"
print "\n$([[ $fails -eq 0 ]] && print 'ALL PASSED' || print "$fails FAILED")"; exit $fails
