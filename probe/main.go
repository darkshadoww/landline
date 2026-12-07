// Probe is a test server for the agent test matrix (docs/TEST-MATRIX.md).
// It serves synthetic data over MCP and REST, acts as an OAuth 2.1
// authorization server, and logs how each client behaves. It holds no real data.
package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---- configuration ----

var (
	addr     = env("PROBE_ADDR", "127.0.0.1:18790")
	baseURL  = os.Getenv("PROBE_BASE_URL") // public URL when behind a tunnel
	authMode = env("PROBE_AUTH", "oauth")  // oauth | bearer | none
	static   = os.Getenv("PROBE_TOKEN")    // optional static bearer, accepted in oauth and bearer modes
	logPath  = env("PROBE_LOG", "probe-requests.jsonl")
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// ---- synthetic data ----

type event struct {
	Seq          int    `json:"seq"`
	Source       string `json:"source"`
	Kind         string `json:"kind"`
	Conversation string `json:"conversation"`
	From         string `json:"from"`
	Text         string `json:"text,omitempty"`
	At           string `json:"at"`
}

type contact struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Phone string `json:"phone"`
	Email string `json:"email"`
}

var contacts = []contact{
	{"c1", "Maya Okafor", "+15550100001", "maya@example.com"},
	{"c2", "Dr. Reyes Dental", "+15550100002", "frontdesk@reyesdental.example"},
	{"c3", "Tomas Lind", "+15550100003", "tomas@example.org"},
}

type sent struct {
	ID   string `json:"id"`
	To   string `json:"to"`
	Text string `json:"text"`
	Key  string `json:"idempotency_key"`
	By   string `json:"by"`
	At   string `json:"at"`
}

var (
	mu     sync.Mutex
	events []event
	sends  = map[string]sent{}
)

func seed() {
	base := time.Now().Add(-2 * time.Hour)
	add := func(min int, src, kind, conv, from, text string) {
		events = append(events, event{len(events) + 1, src, kind, conv, from, text, base.Add(time.Duration(min) * time.Minute).Format(time.RFC3339)})
	}
	add(0, "imessage", "message", "Maya Okafor", "+15550100001", "Are we still on for dinner Friday at 7?")
	add(12, "sms", "message", "Dr. Reyes Dental", "+15550100002", "Reminder: cleaning on Dec 3 at 9:30 AM. Reply C to confirm.")
	add(30, "call", "missed_call", "Tomas Lind", "+15550100003", "")
	add(31, "call", "voicemail", "Tomas Lind", "+15550100003", "Hey, call me back about the lease when you can.")
	add(55, "whatsapp", "message", "Tomas Lind", "+15550100003", "Sent you the lease PDF by email.")
	add(56, "email", "message", "Lease renewal", "tomas@example.org", "Attached is the renewal. Please sign by Dec 10.")
}

func addEvent(src, kind, conv, from, text string) event {
	mu.Lock()
	defer mu.Unlock()
	e := event{len(events) + 1, src, kind, conv, from, text, time.Now().Format(time.RFC3339)}
	events = append(events, e)
	return e
}

// ---- tools (shared by MCP and REST) ----

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	scope       string
	run         func(args map[string]any, who string) (any, error)
}

func obj(props map[string]any, required ...string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": props, "required": required}
}
func str(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
func num(d string) map[string]any { return map[string]any{"type": "integer", "description": d} }

var tools = []tool{
	{"events_since", "List new events (texts, calls, voicemail, WhatsApp, email) after a cursor. Start with cursor 0.", obj(map[string]any{"cursor": num("Last seq already seen")}), "events:read",
		func(a map[string]any, _ string) (any, error) {
			c := 0
			if f, ok := a["cursor"].(float64); ok {
				c = int(f)
			}
			mu.Lock()
			defer mu.Unlock()
			out := []event{}
			for _, e := range events {
				if e.Seq > c {
					out = append(out, e)
				}
			}
			return map[string]any{"events": out, "next_cursor": len(events)}, nil
		}},
	{"messages_search", "Search message text across all sources.", obj(map[string]any{"query": str("Text to find")}, "query"), "messages:read",
		func(a map[string]any, _ string) (any, error) {
			q := strings.ToLower(fmt.Sprint(a["query"]))
			mu.Lock()
			defer mu.Unlock()
			out := []event{}
			for _, e := range events {
				if strings.Contains(strings.ToLower(e.Text+" "+e.Conversation), q) {
					out = append(out, e)
				}
			}
			return map[string]any{"results": out}, nil
		}},
	{"contacts_search", "Find a contact by name, phone or email.", obj(map[string]any{"query": str("Name, phone or email")}, "query"), "contacts:read",
		func(a map[string]any, _ string) (any, error) {
			q := strings.ToLower(fmt.Sprint(a["query"]))
			out := []contact{}
			for _, c := range contacts {
				if strings.Contains(strings.ToLower(c.Name+" "+c.Phone+" "+c.Email), q) {
					out = append(out, c)
				}
			}
			return map[string]any{"results": out}, nil
		}},
	{"message_send", "Send a text message. The probe records it and sends nothing.", obj(map[string]any{"to": str("Phone number"), "text": str("Message text"), "idempotency_key": str("Unique key for this send")}, "to", "text", "idempotency_key"), "messages:send",
		func(a map[string]any, who string) (any, error) {
			k := fmt.Sprint(a["idempotency_key"])
			mu.Lock()
			defer mu.Unlock()
			if s, ok := sends[k]; ok {
				return map[string]any{"status": "replayed", "send": s}, nil
			}
			s := sent{"send-" + strconv.Itoa(len(sends)+1), fmt.Sprint(a["to"]), fmt.Sprint(a["text"]), k, who, time.Now().Format(time.RFC3339)}
			sends[k] = s
			return map[string]any{"status": "accepted", "send": s}, nil
		}},
	{"whoami", "Show which client is connected and which scopes it holds.", obj(map[string]any{}), "",
		func(_ map[string]any, who string) (any, error) {
			return map[string]any{"client": who, "server": "landline-probe", "data": "synthetic"}, nil
		}},
}

// toolList returns the tools with MCP annotations added.
func toolList() []map[string]any {
	out := []map[string]any{}
	for _, t := range tools {
		write := t.Name == "message_send"
		out = append(out, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": t.InputSchema,
			"annotations": map[string]any{"readOnlyHint": !write, "destructiveHint": false, "idempotentHint": true, "openWorldHint": write}})
	}
	return out
}

func findTool(name string) *tool {
	for i := range tools {
		if tools[i].Name == name {
			return &tools[i]
		}
	}
	return nil
}

// ---- request log ----

var logMu sync.Mutex

func record(r *http.Request, extra map[string]any) {
	scheme := "none"
	if a := r.Header.Get("Authorization"); a != "" {
		scheme = strings.ToLower(strings.SplitN(a, " ", 2)[0])
	}
	hdrs := []string{}
	for k := range r.Header {
		hdrs = append(hdrs, k) // names only, never values
	}
	row := map[string]any{
		"at": time.Now().Format(time.RFC3339), "method": r.Method, "path": r.URL.Path,
		"query_keys": keys(r.URL.Query()), "user_agent": r.UserAgent(), "auth_scheme": scheme,
		"origin": r.Header.Get("Origin"), "accept": r.Header.Get("Accept"),
		"mcp_protocol": r.Header.Get("Mcp-Protocol-Version"), "header_names": hdrs,
		"forwarded_for": r.Header.Get("X-Forwarded-For") != "", "host": r.Host,
	}
	for k, v := range extra {
		row[k] = v
	}
	b, _ := json.Marshal(row)
	logMu.Lock()
	defer logMu.Unlock()
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		f.Write(append(b, '\n'))
		f.Close()
	}
}

func keys(v url.Values) []string {
	out := []string{}
	for k := range v {
		out = append(out, k)
	}
	return out
}

// ---- OAuth ----

type client struct {
	ID           string   `json:"client_id"`
	Name         string   `json:"client_name,omitempty"`
	RedirectURIs []string `json:"redirect_uris"`
	Kind         string   `json:"-"` // dcr | cimd | unknown
}
type code struct {
	clientID, redirect, challenge, scope string
	exp                                  time.Time
}
type grant struct {
	clientID, scope string
	exp             time.Time
}

var (
	clients = map[string]*client{}
	codes   = map[string]code{}
	access  = map[string]grant{}
	refresh = map[string]grant{}
)

var statePath = env("PROBE_STATE", "probe-state.json")

type savedGrant struct {
	ClientID, Scope string
	Exp             time.Time
}

// saveState must be called with mu held.
func saveState() {
	st := map[string]any{"clients": clients}
	a, r := map[string]savedGrant{}, map[string]savedGrant{}
	for k, g := range access {
		a[k] = savedGrant{g.clientID, g.scope, g.exp}
	}
	for k, g := range refresh {
		r[k] = savedGrant{g.clientID, g.scope, g.exp}
	}
	st["access"], st["refresh"] = a, r
	b, _ := json.Marshal(st)
	os.WriteFile(statePath, b, 0o600)
}

func loadState() {
	b, err := os.ReadFile(statePath)
	if err != nil {
		return
	}
	var st struct {
		Clients         map[string]*client
		Access, Refresh map[string]savedGrant
	}
	if json.Unmarshal(b, &st) != nil {
		return
	}
	for k, c := range st.Clients {
		if strings.HasPrefix(k, "https://") {
			c.Kind = "cimd"
		} else {
			c.Kind = "dcr"
		}
		clients[k] = c
	}
	for k, g := range st.Access {
		access[k] = grant{g.ClientID, g.Scope, g.Exp}
	}
	for k, g := range st.Refresh {
		refresh[k] = grant{g.ClientID, g.Scope, g.Exp}
	}
}

func token() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func base(r *http.Request) string {
	if baseURL != "" {
		return strings.TrimRight(baseURL, "/")
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if proto == "" {
		proto = "http"
	}
	return proto + "://" + r.Host
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

const allScopes = "events:read messages:read messages:send contacts:read"

func asMetadata(w http.ResponseWriter, r *http.Request) {
	record(r, nil)
	b := base(r)
	writeJSON(w, 200, map[string]any{
		"issuer": b, "authorization_endpoint": b + "/oauth/authorize", "token_endpoint": b + "/oauth/token",
		"registration_endpoint": b + "/oauth/register", "response_types_supported": []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"},
		"scopes_supported":                      strings.Fields(allScopes),
		"client_id_metadata_document_supported": true,
	})
}

func prMetadata(w http.ResponseWriter, r *http.Request) {
	record(r, nil)
	b := base(r)
	writeJSON(w, 200, map[string]any{"resource": b + "/mcp", "authorization_servers": []string{b},
		"scopes_supported": strings.Fields(allScopes), "bearer_methods_supported": []string{"header"}})
}

func register(w http.ResponseWriter, r *http.Request) {
	var c client
	var raw map[string]any
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	json.Unmarshal(body, &raw)
	if json.Unmarshal(body, &c) != nil || len(c.RedirectURIs) == 0 {
		record(r, map[string]any{"oauth": "register_invalid", "body_head": string(body[:min(len(body), 300)])})
		writeJSON(w, 400, map[string]any{"error": "invalid_client_metadata"})
		return
	}
	c.ID, c.Kind = "dcr-"+token()[:16], "dcr"
	mu.Lock()
	clients[c.ID] = &c
	saveState()
	mu.Unlock()
	method, _ := raw["token_endpoint_auth_method"].(string)
	record(r, map[string]any{"oauth": "register", "client_name": c.Name, "redirect_uris": c.RedirectURIs,
		"req_auth_method": method, "req_grant_types": raw["grant_types"], "req_response_types": raw["response_types"], "req_scope": raw["scope"], "req_keys": mapKeys(raw)})
	resp := map[string]any{"client_id": c.ID, "client_name": c.Name, "redirect_uris": c.RedirectURIs,
		"client_id_issued_at": time.Now().Unix(), "grant_types": []string{"authorization_code", "refresh_token"},
		"response_types": []string{"code"}, "token_endpoint_auth_method": "none"}
	if s, ok := raw["scope"].(string); ok {
		resp["scope"] = s
	}
	if method != "" && method != "none" { // probe only: the secret is issued but not checked
		resp["token_endpoint_auth_method"], resp["client_secret"], resp["client_secret_expires_at"] = method, token(), 0
	}
	writeJSON(w, 201, resp)
}

func mapKeys(m map[string]any) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	return out
}

func authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if r.Method == http.MethodPost {
		r.ParseForm()
		q = r.PostForm
	}
	id, redirect := q.Get("client_id"), q.Get("redirect_uri")
	mu.Lock()
	c := clients[id]
	if c == nil && strings.HasPrefix(id, "https://") { // client ID metadata document: accepted and logged, not fetched
		c = &client{ID: id, Kind: "cimd", RedirectURIs: []string{redirect}}
		clients[id] = c
	}
	mu.Unlock()
	kind := "unknown"
	if c != nil {
		kind = c.Kind
	}
	record(r, map[string]any{"oauth": "authorize", "client_kind": kind, "client_id": id, "redirect_uri": redirect,
		"scope": q.Get("scope"), "has_pkce": q.Get("code_challenge") != "", "resource": q.Get("resource")})
	ok := false
	if c != nil {
		for _, u := range c.RedirectURIs {
			ok = ok || u == redirect
		}
	}
	if !ok || q.Get("code_challenge") == "" || q.Get("response_type") != "code" {
		http.Error(w, "invalid authorization request", 400)
		return
	}
	if r.Method != http.MethodPost { // consent page; the real app shows a native prompt instead
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><title>Landline probe</title><body style="font-family:system-ui;max-width:32rem;margin:4rem auto">
<h2>Allow access to Landline probe?</h2><p>Client: <b>%s</b> (%s)</p><p>Scopes: %s</p><p>Synthetic data only.</p>
<form method="post">`, html.EscapeString(firstNonEmpty(c.Name, id)), kind, html.EscapeString(firstNonEmpty(q.Get("scope"), allScopes)))
		for k := range q {
			fmt.Fprintf(w, `<input type="hidden" name="%s" value="%s">`, html.EscapeString(k), html.EscapeString(q.Get(k)))
		}
		fmt.Fprint(w, `<button style="font-size:1.1rem;padding:.5rem 1.5rem">Allow</button></form></body>`)
		return
	}
	cd := token()
	mu.Lock()
	codes[cd] = code{id, redirect, q.Get("code_challenge"), firstNonEmpty(q.Get("scope"), allScopes), time.Now().Add(5 * time.Minute)}
	mu.Unlock()
	u, _ := url.Parse(redirect)
	v := u.Query()
	v.Set("code", cd)
	if s := q.Get("state"); s != "" {
		v.Set("state", s)
	}
	u.RawQuery = v.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func issue(w http.ResponseWriter, g grant) {
	at, rt := token(), token()
	mu.Lock()
	access[at] = grant{g.clientID, g.scope, time.Now().Add(time.Hour)}
	refresh[rt] = grant{g.clientID, g.scope, time.Now().Add(30 * 24 * time.Hour)}
	saveState()
	mu.Unlock()
	writeJSON(w, 200, map[string]any{"access_token": at, "token_type": "Bearer", "expires_in": 3600, "refresh_token": rt, "scope": g.scope})
}

func tokenEndpoint(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	gt := r.PostForm.Get("grant_type")
	record(r, map[string]any{"oauth": "token", "grant_type": gt, "has_client_secret": r.PostForm.Get("client_secret") != "", "resource": r.PostForm.Get("resource")})
	switch gt {
	case "authorization_code":
		mu.Lock()
		c, ok := codes[r.PostForm.Get("code")]
		delete(codes, r.PostForm.Get("code"))
		mu.Unlock()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !ok || time.Now().After(c.exp) || base64.RawURLEncoding.EncodeToString(sum[:]) != c.challenge || c.redirect != r.PostForm.Get("redirect_uri") {
			writeJSON(w, 400, map[string]any{"error": "invalid_grant"})
			return
		}
		issue(w, grant{clientID: c.clientID, scope: c.scope})
	case "refresh_token":
		mu.Lock()
		g, ok := refresh[r.PostForm.Get("refresh_token")]
		delete(refresh, r.PostForm.Get("refresh_token")) // rotation
		mu.Unlock()
		if !ok || time.Now().After(g.exp) {
			writeJSON(w, 400, map[string]any{"error": "invalid_grant"})
			return
		}
		issue(w, g)
	default:
		writeJSON(w, 400, map[string]any{"error": "unsupported_grant_type"})
	}
}

// authed returns the caller identity and scopes, or writes a 401.
func authed(w http.ResponseWriter, r *http.Request) (who, scope string, ok bool) {
	if authMode == "none" {
		return "anonymous", allScopes, true
	}
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(h), "bearer ") {
		t := h[7:]
		if static != "" && t == static {
			return "static-bearer", allScopes, true
		}
		mu.Lock()
		g, found := access[t]
		mu.Unlock()
		if found && time.Now().Before(g.exp) {
			return g.clientID, g.scope, true
		}
	}
	if authMode == "oauth" {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+base(r)+`/.well-known/oauth-protected-resource"`)
	} else {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	writeJSON(w, 401, map[string]any{"error": "unauthorized"})
	return "", "", false
}

func call(t *tool, args map[string]any, who, scope string) (any, error) {
	if t.scope != "" && !strings.Contains(" "+scope+" ", " "+t.scope+" ") {
		return nil, fmt.Errorf("missing scope %s", t.scope)
	}
	if args == nil {
		args = map[string]any{}
	}
	return t.run(args, who)
}

// ---- MCP (streamable HTTP, JSON responses) ----

type rpc struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func mcp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		record(r, map[string]any{"mcp": "non_post"})
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var req rpc
	if json.Unmarshal(body, &req) != nil {
		record(r, map[string]any{"mcp": "parse_error", "body_len": len(body), "body_head": string(body[:min(len(body), 200)])})
		writeJSON(w, 400, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "parse error"}})
		return
	}
	who, scope, ok := authed(w, r)
	extra := map[string]any{"mcp": req.Method, "authed": ok}
	if !ok {
		record(r, extra)
		return
	}
	reply := func(result any) {
		writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string         `json:"protocolVersion"`
			ClientInfo      map[string]any `json:"clientInfo"`
			Capabilities    map[string]any `json:"capabilities"`
		}
		json.Unmarshal(req.Params, &p)
		extra["client_info"], extra["client_protocol"], extra["client_capabilities"] = p.ClientInfo, p.ProtocolVersion, p.Capabilities
		record(r, extra)
		reply(map[string]any{"protocolVersion": firstNonEmpty(p.ProtocolVersion, "2025-06-18"),
			"capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo":   map[string]any{"name": "landline-probe", "version": "0.1.0"},
			"instructions": "Synthetic test data. Call events_since with cursor 0 to see recent events."})
	case "tools/list":
		record(r, extra)
		reply(map[string]any{"tools": toolList()})
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		json.Unmarshal(req.Params, &p)
		extra["tool"] = p.Name
		record(r, extra)
		t := findTool(p.Name)
		if t == nil {
			writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32602, "message": "unknown tool"}})
			return
		}
		out, err := call(t, p.Arguments, who, scope)
		if err != nil {
			reply(map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": err.Error()}}})
			return
		}
		b, _ := json.Marshal(out)
		reply(map[string]any{"content": []any{map[string]any{"type": "text", "text": string(b)}}, "structuredContent": out})
	case "ping":
		record(r, extra)
		reply(map[string]any{})
	default:
		record(r, extra)
		if len(req.ID) == 0 { // notification
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
	}
}

// ---- REST: POST /v1/tools/{name} with a JSON body, same tools as MCP ----

func rest(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/v1/tools/")
	who, scope, ok := authed(w, r)
	record(r, map[string]any{"rest": name, "authed": ok})
	if !ok {
		return
	}
	if name == "" && r.Method == http.MethodGet {
		writeJSON(w, 200, map[string]any{"tools": toolList()})
		return
	}
	t := findTool(name)
	if t == nil || r.Method != http.MethodPost {
		writeJSON(w, 404, map[string]any{"error": "unknown tool; POST /v1/tools/{name}"})
		return
	}
	args := map[string]any{}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if len(body) > 0 && json.Unmarshal(body, &args) != nil {
		writeJSON(w, 400, map[string]any{"error": "invalid JSON"})
		return
	}
	out, err := call(t, args, who, scope)
	if err != nil {
		writeJSON(w, 403, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, out)
}

// simulate adds one synthetic event. Loopback only; used to test wake paths.
func simulate(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.RemoteAddr, "127.0.0.1:") || r.Header.Get("X-Forwarded-For") != "" || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	var e event
	json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&e)
	writeJSON(w, 200, addEvent(firstNonEmpty(e.Source, "imessage"), firstNonEmpty(e.Kind, "message"), firstNonEmpty(e.Conversation, "Maya Okafor"), firstNonEmpty(e.From, "+15550100001"), firstNonEmpty(e.Text, "Test event")))
}

func main() {
	seed()
	loadState()
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", asMetadata)
	mux.HandleFunc("/.well-known/oauth-authorization-server/", asMetadata)
	mux.HandleFunc("/.well-known/openid-configuration", asMetadata)
	mux.HandleFunc("/.well-known/oauth-protected-resource", prMetadata)
	mux.HandleFunc("/.well-known/oauth-protected-resource/", prMetadata)
	mux.HandleFunc("/oauth/register", register)
	mux.HandleFunc("/oauth/authorize", authorize)
	mux.HandleFunc("/oauth/token", tokenEndpoint)
	mux.HandleFunc("/mcp", mcp)
	mux.HandleFunc("/v1/tools/", rest)
	mux.HandleFunc("/simulate", simulate)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		record(r, map[string]any{"unmatched": true})
		if r.URL.Path == "/" {
			writeJSON(w, 200, map[string]any{"server": "landline-probe", "mcp": "/mcp", "rest": "/v1/tools/", "auth": authMode})
			return
		}
		http.NotFound(w, r)
	})
	log.Printf("landline-probe on %s auth=%s log=%s", addr, authMode, logPath)
	log.Fatal((&http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}).ListenAndServe())
}
