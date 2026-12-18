package gmailapi

// Real HTTP servers run in this test process, on loopback, and speak the wire formats of Gmail, Pub/Sub,
// Google's token endpoint, Google's sign-in page and Google's signing-key list. The production client code
// talks to them over the network exactly as it talks to Google; only the base addresses point here.
// gcloud is a real child process too: a recording shell program, so no test reaches Google Cloud.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/delty/landline/internal/store"
)

// ---- the Google side ----

type reply struct {
	status int
	body   string
	hdr    map[string]string
}

type histRec struct {
	id     uint64
	msgID  string
	labels []string
}

type google struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	email       string
	token       string // the access token Google accepts now; "" = none until the next refresh
	tokenN      int
	refreshes   int
	historyID   uint64
	oldest      uint64 // history before this id is gone: history.list answers 404
	history     []histRec
	msgs        map[string]map[string]any
	attachments map[string]string
	fail        map[string][]reply // route → replies to give first
	hits        map[string]int
	watchBody   map[string]any
	queue       []map[string]any // Pub/Sub messages waiting for a pull
	modifyBody  []string         // the raw body of every messages.modify request
	modifyMode  string           // how Gmail answers a modify: "" does it; "ignore" changes nothing; "trash" also adds TRASH; "read" also removes UNREAD; "vanish" removes the message
	requests    []string         // "METHOD path" of every Gmail request that passed the token check
	acked       []string
	msgDelay    time.Duration

	// sign-in page
	challenge    string
	idTokenEmail string // "" = the token reply has no id_token
	userinfo     string // "" = userinfo answers 401

	// signing keys
	key  *rsa.PrivateKey
	kid  string
	keys map[string]*rsa.PublicKey
}

var (
	testKeyOnce sync.Once
	testKeyA    *rsa.PrivateKey
	testKeyB    *rsa.PrivateKey
)

func testKeys() (*rsa.PrivateKey, *rsa.PrivateKey) {
	testKeyOnce.Do(func() {
		testKeyA, _ = rsa.GenerateKey(rand.Reader, 2048)
		testKeyB, _ = rsa.GenerateKey(rand.Reader, 2048)
	})
	return testKeyA, testKeyB
}

// startGoogle starts the servers and points the client at them. Everything is restored when the test ends.
func startGoogle(t *testing.T, email string) *google {
	a, _ := testKeys()
	g := &google{t: t, email: email, historyID: 100, msgs: map[string]map[string]any{}, attachments: map[string]string{},
		fail: map[string][]reply{}, hits: map[string]int{}, key: a, kid: "key-a", keys: map[string]*rsa.PublicKey{"key-a": &a.PublicKey}}
	mux := http.NewServeMux()
	mux.HandleFunc("/token", g.tokenEndpoint)
	mux.HandleFunc("/auth", g.authPage)
	mux.HandleFunc("/certs", g.certs)
	mux.HandleFunc("/userinfo", g.userinfoEndpoint)
	mux.HandleFunc("/gmail/v1/users/me/", g.gmail)
	mux.HandleFunc("/v1/", g.pubsub)
	g.srv = httptest.NewServer(mux)

	old := []string{GmailBase, PubSubBase, TokenURL, AuthURL, JWKSURL, UserinfoURL}
	GmailBase, PubSubBase = g.srv.URL+"/gmail/v1/users/me", g.srv.URL+"/v1/"
	TokenURL, AuthURL, JWKSURL, UserinfoURL = g.srv.URL+"/token", g.srv.URL+"/auth", g.srv.URL+"/certs", g.srv.URL+"/userinfo"
	oldBase, oldRefetch, oldOpen := backoffBase, jwksMinRefetch, openBrowser
	backoffBase = 20 * time.Millisecond
	resetCaches()
	t.Cleanup(func() {
		g.srv.Close()
		GmailBase, PubSubBase, TokenURL, AuthURL, JWKSURL, UserinfoURL = old[0], old[1], old[2], old[3], old[4], old[5]
		backoffBase, jwksMinRefetch, openBrowser = oldBase, oldRefetch, oldOpen
		resetCaches()
	})
	return g
}

func resetCaches() {
	tokMu.Lock()
	clear(tokens)
	tokMu.Unlock()
	mailboxesMu.Lock()
	clear(mailboxes)
	mailboxesMu.Unlock()
	jwksMu.Lock()
	jwksKeys, jwksFetched = nil, time.Time{}
	jwksMu.Unlock()
}

func (g *google) hit(route string) (reply, bool) {
	g.hits[route]++
	if q := g.fail[route]; len(q) > 0 {
		g.fail[route] = q[1:]
		return q[0], true
	}
	return reply{}, false
}

func (g *google) count(route string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hits[route]
}

func (g *google) failNext(route string, r ...reply) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fail[route] = append(g.fail[route], r...)
}

func send(w http.ResponseWriter, r reply) {
	for k, v := range r.hdr {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(r.status)
	io.WriteString(w, r.body)
}

func sendJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// Error bodies copied from Google's replies.
var (
	notFound     = reply{404, `{"error":{"code":404,"message":"Requested entity was not found.","errors":[{"message":"Requested entity was not found.","domain":"global","reason":"notFound"}],"status":"NOT_FOUND"}}`, nil}
	unauthorized = reply{401, `{"error":{"code":401,"message":"Request had invalid authentication credentials.","errors":[{"message":"Invalid Credentials","domain":"global","reason":"authError","location":"Authorization","locationType":"header"}],"status":"UNAUTHENTICATED"}}`, nil}
	userRate     = reply{403, `{"error":{"code":403,"message":"User Rate Limit Exceeded","errors":[{"message":"User Rate Limit Exceeded","domain":"usageLimits","reason":"userRateLimitExceeded"}]}}`, nil}
	rate         = reply{403, `{"error":{"code":403,"message":"Rate Limit Exceeded","errors":[{"message":"Rate Limit Exceeded","domain":"usageLimits","reason":"rateLimitExceeded"}]}}`, nil}
	tooMany      = reply{429, `{"error":{"code":429,"message":"Too many concurrent requests for user.","errors":[{"message":"Too many concurrent requests for user.","domain":"usageLimits","reason":"rateLimitExceeded"}],"status":"RESOURCE_EXHAUSTED"}}`, map[string]string{"Retry-After": "1"}}
	forbidden    = reply{403, `{"error":{"code":403,"message":"Request had insufficient authentication scopes.","errors":[{"message":"Insufficient Permission","domain":"global","reason":"insufficientPermissions"}],"status":"PERMISSION_DENIED"}}`, nil}
	apiDisabled  = reply{403, `{"error":{"code":403,"message":"Gmail API has not been used in project 123 before or it is disabled.","errors":[{"message":"Gmail API has not been used in project 123 before or it is disabled.","domain":"usageLimits","reason":"accessNotConfigured"}],"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"SERVICE_DISABLED"}]}}`, nil}
	backendError = reply{500, `{"error":{"code":500,"message":"Backend Error","errors":[{"message":"Backend Error","domain":"global","reason":"backendError"}]}}`, nil}
)

func (g *google) authed(w http.ResponseWriter, r *http.Request) bool {
	if g.token == "" || r.Header.Get("Authorization") != "Bearer "+g.token {
		send(w, unauthorized)
		return false
	}
	return true
}

func (g *google) tokenEndpoint(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r.ParseForm()
	out := map[string]any{"expires_in": 3599, "token_type": "Bearer"}
	switch r.Form.Get("grant_type") {
	case "refresh_token":
		g.refreshes++
		if r.Form.Get("refresh_token") != "refresh-1" || r.Form.Get("client_secret") != "client-secret" || r.Form.Get("client_id") != "client-id" {
			send(w, reply{400, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`, nil})
			return
		}
	case "authorization_code":
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if r.Form.Get("code") != "code-1" || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			send(w, reply{400, `{"error":"invalid_grant","error_description":"Bad Request"}`, nil})
			return
		}
		out["refresh_token"] = "refresh-new"
		if g.idTokenEmail != "" {
			claims, _ := json.Marshal(map[string]any{"iss": "https://accounts.google.com", "email": g.idTokenEmail, "email_verified": true})
			out["id_token"] = "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".c2ln"
		}
	default:
		send(w, reply{400, `{"error":"unsupported_grant_type"}`, nil})
		return
	}
	g.tokenN++
	g.token = fmt.Sprintf("access-%d", g.tokenN)
	out["access_token"] = g.token
	sendJSON(w, out)
}

// authPage is Google's sign-in page after the user clicked Allow: it sends the browser back with a code.
func (g *google) authPage(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	q := r.URL.Query()
	g.hits["auth"]++
	g.hits["scope:"+q.Get("scope")]++
	g.challenge = q.Get("code_challenge")
	http.Redirect(w, r, q.Get("redirect_uri")+"/?code=code-1&state="+q.Get("state"), http.StatusFound)
}

func (g *google) userinfoEndpoint(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hits["userinfo"]++
	if !g.authed(w, r) {
		return
	}
	if g.userinfo == "" {
		send(w, unauthorized)
		return
	}
	sendJSON(w, map[string]any{"sub": "1", "email": g.userinfo, "email_verified": true})
}

func (g *google) certs(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hits["certs"]++
	var keys []map[string]string
	for kid, k := range g.keys {
		keys = append(keys, map[string]string{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": kid,
			"n": base64.RawURLEncoding.EncodeToString(k.N.Bytes()), "e": "AQAB"})
	}
	sendJSON(w, map[string]any{"keys": keys})
}

func (g *google) gmail(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	delay := time.Duration(0)
	defer func() { time.Sleep(delay) }()
	defer g.mu.Unlock()
	if !g.authed(w, r) {
		g.hits["401"]++
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/")
	g.requests = append(g.requests, r.Method+" "+path)
	switch {
	case strings.HasPrefix(path, "messages/") && strings.HasSuffix(path, "/modify") && r.Method == "POST":
		id := strings.TrimSuffix(strings.TrimPrefix(path, "messages/"), "/modify")
		raw, _ := io.ReadAll(r.Body)
		g.modifyBody = append(g.modifyBody, string(raw))
		if f, ok := g.hit("modify:" + id); ok {
			send(w, f)
			return
		}
		m, ok := g.msgs[id]
		if !ok {
			send(w, notFound)
			return
		}
		var in struct{ AddLabelIds, RemoveLabelIds []string }
		if json.Unmarshal(raw, &in) != nil {
			send(w, reply{400, `{"error":{"code":400,"message":"Invalid JSON payload received.","status":"INVALID_ARGUMENT"}}`, nil})
			return
		}
		labels := []string{}
		old, _ := m["labelIds"].([]string)
		for _, l := range old {
			drop := hasLabel(in.RemoveLabelIds, l) && g.modifyMode != "ignore"
			if !drop && !(g.modifyMode == "read" && l == "UNREAD") {
				labels = append(labels, l)
			}
		}
		labels = append(labels, in.AddLabelIds...)
		if g.modifyMode == "trash" {
			labels = append(labels, "TRASH")
		}
		if g.modifyMode == "unread" {
			labels = append(labels, "UNREAD")
		}
		m["labelIds"] = labels
		if g.modifyMode == "vanish" {
			delete(g.msgs, id)
		}
		sendJSON(w, map[string]any{"id": id, "threadId": m["threadId"], "labelIds": labels})
	case strings.HasPrefix(path, "threads/"):
		tid := strings.TrimPrefix(path, "threads/")
		var msgs []map[string]any
		for _, m := range g.msgs {
			if m["threadId"] == tid {
				msgs = append(msgs, map[string]any{"id": m["id"], "labelIds": m["labelIds"]})
			}
		}
		sendJSON(w, map[string]any{"id": tid, "messages": msgs})
	case path == "profile":
		if f, ok := g.hit("profile"); ok {
			send(w, f)
			return
		}
		sendJSON(w, map[string]any{"emailAddress": g.email, "messagesTotal": len(g.msgs), "historyId": strconv.FormatUint(g.historyID, 10)})
	case path == "watch" && r.Method == "POST":
		json.NewDecoder(r.Body).Decode(&g.watchBody)
		if f, ok := g.hit("watch"); ok {
			send(w, f)
			return
		}
		sendJSON(w, map[string]any{"historyId": strconv.FormatUint(g.historyID, 10), "expiration": strconv.FormatInt(time.Now().Add(7*24*time.Hour).UnixMilli(), 10)})
	case path == "stop" && r.Method == "POST":
		g.hits["stop"]++
		w.WriteHeader(http.StatusNoContent)
	case path == "history":
		if f, ok := g.hit("history"); ok {
			send(w, f)
			return
		}
		start, err := strconv.ParseUint(r.URL.Query().Get("startHistoryId"), 10, 64)
		if err != nil || start < g.oldest {
			send(w, notFound)
			return
		}
		recs := []map[string]any{}
		for _, h := range g.history {
			if h.id > start {
				recs = append(recs, map[string]any{"id": strconv.FormatUint(h.id, 10), "messagesAdded": []map[string]any{
					{"message": map[string]any{"id": h.msgID, "threadId": "t-" + h.msgID, "labelIds": h.labels}}}})
			}
		}
		out := map[string]any{"historyId": strconv.FormatUint(g.historyID, 10)}
		if len(recs) > 0 {
			out["history"] = recs
		}
		sendJSON(w, out)
	case strings.HasPrefix(path, "messages/") && strings.Contains(path, "/attachments/"):
		id := path[strings.LastIndex(path, "/")+1:]
		g.hits["attachment"]++
		sendJSON(w, map[string]any{"size": len(g.attachments[id]), "data": g.attachments[id]})
	case strings.HasPrefix(path, "messages/"):
		id := strings.TrimPrefix(path, "messages/")
		delay = g.msgDelay
		if f, ok := g.hit("msg:" + id); ok {
			send(w, f)
			return
		}
		m, ok := g.msgs[id]
		if !ok {
			send(w, notFound)
			return
		}
		sendJSON(w, m)
	default:
		send(w, notFound)
	}
}

func (g *google) pubsub(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	if !g.authed(w, r) {
		g.mu.Unlock()
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, ":pull"):
		g.hits["pull"]++
		g.hits["pull:"+strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/"), ":pull")]++
		for i := 0; i < 10 && len(g.queue) == 0; i++ { // Pub/Sub holds the request while the subscription is empty
			g.mu.Unlock()
			time.Sleep(10 * time.Millisecond)
			g.mu.Lock()
		}
		out := map[string]any{}
		if len(g.queue) > 0 {
			out["receivedMessages"] = g.queue
			g.queue = nil
		}
		sendJSON(w, out)
	case strings.HasSuffix(r.URL.Path, ":acknowledge"):
		var in struct{ AckIds []string }
		json.NewDecoder(r.Body).Decode(&in)
		g.acked = append(g.acked, in.AckIds...)
		sendJSON(w, map[string]any{})
	default:
		send(w, notFound)
	}
	g.mu.Unlock()
}

// notification is the data Gmail publishes for one mailbox change.
func notification(email string, historyID uint64) string {
	b, _ := json.Marshal(map[string]any{"emailAddress": email, "historyId": historyID})
	return base64.StdEncoding.EncodeToString(b)
}

// deliver puts a message in the mailbox, as new mail or a sent reply does. With notify, Gmail also publishes
// a notification that a pull returns.
func (g *google) deliver(m map[string]any, notify bool) uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.historyID++
	id := m["id"].(string)
	labels, _ := m["labelIds"].([]string)
	g.history = append(g.history, histRec{g.historyID, id, labels})
	g.msgs[id] = m
	if notify {
		g.queue = append(g.queue, map[string]any{"ackId": fmt.Sprintf("ack-%d", g.historyID),
			"message": map[string]any{"data": notification(g.email, g.historyID), "messageId": fmt.Sprint(g.historyID)}})
	}
	return g.historyID
}

// lose removes a message but keeps its history record: the user deleted it before Landline read it.
func (g *google) lose(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.msgs, id)
}

func hdrs(kv ...string) []map[string]string {
	var out []map[string]string
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, map[string]string{"name": kv[i], "value": kv[i+1]})
	}
	return out
}

func b64(s string) string { return base64.URLEncoding.EncodeToString([]byte(s)) }

func textMsg(id string, labels []string, from, subject, body string) map[string]any {
	return map[string]any{"id": id, "threadId": "t-" + id, "labelIds": labels, "internalDate": "1764100000000",
		"payload": map[string]any{"mimeType": "text/plain", "headers": hdrs("From", from, "To", "me@example.com", "Subject", subject, "Message-ID", "<"+id+"@mail.test>"),
			"body": map[string]any{"size": len(body), "data": b64(body)}}}
}

var inbox = []string{"UNREAD", "CATEGORY_PERSONAL", "INBOX"}

// ---- the Landline side ----

type kv struct {
	mu      sync.Mutex
	m       map[string]string
	cursors []uint64 // every value the cursor ever had, in order
}

func (k *kv) Get(key string) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.m[key]
}

func (k *kv) Set(key, v string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[key] = v
	if strings.HasSuffix(key, ".history_id") {
		n, _ := strconv.ParseUint(v, 10, 64)
		k.cursors = append(k.cursors, n)
	}
}

type capture struct {
	mu     sync.Mutex
	events []*store.Event
	calls  map[string]int // gmail id → Publish calls
	fail   map[string]int // gmail id → Publish calls that must fail first
}

func (c *capture) Publish(e *store.Event) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := e.Meta["gmail_id"]
	if c.fail[id] > 0 {
		c.fail[id]--
		return false, errors.New("database is locked")
	}
	c.calls[id]++
	c.events = append(c.events, e)
	return c.calls[id] == 1, nil
}

func (c *capture) callsFor(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[id]
}

func (g *google) ackedIDs() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return strings.Join(g.acked, ",")
}

func (c *capture) ids() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, e := range c.events {
		out = append(out, e.Meta["gmail_id"])
	}
	return strings.Join(out, ",")
}

func (c *capture) byID(id string) *store.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.events {
		if e.Meta["gmail_id"] == id {
			return e
		}
	}
	return nil
}

type rig struct {
	g   *google
	kv  *kv
	pub *capture
	src *Source
	sec Secrets
	cfg Config
}

func memSecrets(seed map[string]string) (Secrets, *sync.Map) {
	var m sync.Map
	for k, v := range seed {
		m.Store(k, v)
	}
	return Secrets{
		Get: func(a string) (string, error) {
			if v, ok := m.Load(a); ok {
				return v.(string), nil
			}
			return "", errors.New("not found")
		},
		Set: func(a, s string) error { m.Store(a, s); return nil },
	}, &m
}

func newRig(t *testing.T, email string) *rig {
	g := startGoogle(t, email)
	cfg := Config{Email: email, Project: "p1", ClientID: "client-id", Topic: "projects/p1/topics/landline-gmail",
		Subscription: "projects/p1/subscriptions/landline-gmail-pull-" + AccountHash(email)}
	sec, _ := memSecrets(map[string]string{refreshKey(email): "refresh-1", secretKey(email): "client-secret"})
	k := &kv{m: map[string]string{}}
	c := &capture{calls: map[string]int{}, fail: map[string]int{}}
	src := &Source{Cfg: cfg, Sec: sec, Publish: c.Publish, SetKV: k.Set, GetKV: k.Get,
		Log: func(level, msg string, data any) { t.Logf("[%s] %s %v", level, msg, data) }}
	return &rig{g: g, kv: k, pub: c, src: src, sec: sec, cfg: cfg}
}

func (r *rig) cursor() string { return r.kv.Get(kvKey(r.cfg.Email, "history_id")) }

func (r *rig) health() map[string]string {
	h := map[string]string{}
	json.Unmarshal([]byte(r.kv.Get(kvKey(r.cfg.Email, "health"))), &h)
	return h
}

func ctx10(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after 5 s waiting for: %s", what)
}

// ---- watch, pull, history, message ----

func TestWatchPullHistoryMessageBecomesEvent(t *testing.T) {
	r := newRig(t, "me@example.com")
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { r.src.Run(stop); close(done) }()
	defer func() { close(stop); <-done }()

	waitFor(t, "the watch and the first cursor", func() bool { return r.cursor() == "100" && r.health()["state"] == "ok" })
	r.g.mu.Lock()
	watch := fmt.Sprint(r.g.watchBody)
	r.g.mu.Unlock()
	if !strings.Contains(watch, "projects/p1/topics/landline-gmail") || !strings.Contains(watch, "INBOX") || !strings.Contains(watch, "SENT") {
		t.Fatalf("watch request = %s", watch)
	}
	if r.pub.ids() != "" {
		t.Fatalf("old mail was imported on a fresh install: %s", r.pub.ids())
	}

	r.g.deliver(textMsg("m1", inbox, "Ada Lovelace <ada@example.org>", "Re: Lunch on Friday", "Hello,\r\n\r\nIs noon fine?\r\n"), true)
	waitFor(t, "the event", func() bool { return r.pub.byID("m1") != nil })
	e := r.pub.byID("m1")
	if e.Source != "email" || e.Kind != "message" || e.Actor != "ada@example.org" || e.ActorName != "Ada Lovelace" || e.Subject != "Re: Lunch on Friday" ||
		e.Conversation != "t-m1" || e.Text != "Hello,\n\nIs noon fine?" || e.Idem != "me@example.com/m1" || e.Meta["rfc_message_id"] != "<m1@mail.test>" || e.Meta["account"] != "me@example.com" || e.Meta["thread_id"] != "t-m1" {
		t.Fatalf("event = %+v", e)
	}
	waitFor(t, "the acknowledge", func() bool { return r.g.ackedIDs() == "ack-101" })
	waitFor(t, "cursor 101", func() bool { return r.cursor() == "101" })
	if n := r.g.count("pull:" + r.cfg.Subscription); n == 0 || !strings.HasSuffix(r.cfg.Subscription, "landline-gmail-pull-"+AccountHash("me@example.com")) {
		t.Fatalf("pull did not use the per-account subscription %s (%d pulls)", r.cfg.Subscription, n)
	}
	h := r.health()
	exp, err := time.Parse(time.RFC3339, h["watch_expiration"])
	if err != nil || time.Until(exp) < 6*24*time.Hour || h["mode"] != "pull" {
		t.Fatalf("health = %v", h)
	}
	if n := r.pub.callsFor("m1"); n != 1 {
		t.Fatalf("m1 published %d times", n)
	}
}

func TestOtherMailboxNotificationDoesNotSync(t *testing.T) {
	r := newRig(t, "me@example.com")
	r.kv.Set(kvKey(r.cfg.Email, "history_id"), "100")
	r.g.mu.Lock()
	r.g.queue = append(r.g.queue, map[string]any{"ackId": "ack-other", "message": map[string]any{"data": notification("other@example.com", 7)}})
	r.g.mu.Unlock()
	next := time.Now().Add(time.Hour) // the watch is not due
	if err := r.src.cycle(ctx10(t), &next); err != nil {
		t.Fatal(err)
	}
	if acked := r.g.ackedIDs(); r.g.count("history") != 0 || acked != "ack-other" {
		t.Fatalf("history calls = %d, acked = %q; want 0 and the one ack", r.g.count("history"), acked)
	}
}

// ---- history gone: no silent reset ----

func TestHistoryGoneNeedsRecoveryThenRecover(t *testing.T) {
	r := newRig(t, "me@example.com")
	r.kv.Set(kvKey(r.cfg.Email, "history_id"), "50")
	r.g.mu.Lock()
	r.g.oldest = 90
	r.g.mu.Unlock()
	r.g.deliver(textMsg("gap", inbox, "a@example.org", "in the gap", "x"), false)

	err := r.src.Sync(ctx10(t))
	if !errors.Is(err, ErrNeedsRecovery) {
		t.Fatalf("Sync = %v, want ErrNeedsRecovery", err)
	}
	h := r.health()
	if r.cursor() != "50" || h["state"] != "needs_recovery" || !strings.Contains(h["fix"], "landline sources recover --email me@example.com") {
		t.Fatalf("cursor = %s, health = %v", r.cursor(), h)
	}
	if r.pub.ids() != "" || r.g.count("profile") != 0 {
		t.Fatalf("published %s, profile calls %d: the cursor must not be reset behind the user's back", r.pub.ids(), r.g.count("profile"))
	}
	// The mailbox stays stopped: no more history calls, also from the loop, and the state survives.
	before := r.g.count("history")
	if err := r.src.Sync(ctx10(t)); !errors.Is(err, ErrNeedsRecovery) {
		t.Fatalf("second Sync = %v", err)
	}
	next := time.Now().Add(time.Hour)
	if err := r.src.cycle(ctx10(t), &next); !errors.Is(err, ErrNeedsRecovery) {
		t.Fatalf("cycle = %v", err)
	}
	if r.g.count("history") != before || r.g.count("pull") != 0 || r.cursor() != "50" || r.health()["state"] != "needs_recovery" {
		t.Fatalf("a stopped mailbox still worked: history %d→%d, pulls %d, cursor %s", before, r.g.count("history"), r.g.count("pull"), r.cursor())
	}

	id, err := Recover(ctx10(t), r.cfg, r.sec, r.kv.Set)
	if err != nil || id != "101" || r.cursor() != "101" || r.kv.Get(kvKey(r.cfg.Email, "needs_recovery")) != "" || r.health()["state"] != "ok" {
		t.Fatalf("Recover = %q, %v; cursor %s; health %v", id, err, r.cursor(), r.health())
	}
	r.g.deliver(textMsg("after", inbox, "a@example.org", "after recovery", "x"), false)
	if err := r.src.Sync(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if r.pub.ids() != "after" || r.cursor() != "102" {
		t.Fatalf("published %q, cursor %s", r.pub.ids(), r.cursor())
	}
}

// ---- 401 ----

func TestExpiredAccessTokenIsRefreshedOnce(t *testing.T) {
	r := newRig(t, "me@example.com")
	r.kv.Set(kvKey(r.cfg.Email, "history_id"), "100")
	if err := r.src.Sync(ctx10(t)); err != nil { // the first call gets and caches a token
		t.Fatal(err)
	}
	r.g.mu.Lock()
	r.g.token = "" // Google ended the token early; the cached one now gets 401
	r.g.mu.Unlock()
	r.g.deliver(textMsg("m1", inbox, "a@example.org", "after the token ended", "x"), false)
	if err := r.src.Sync(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	r.g.mu.Lock()
	refreshes, unauth := r.g.refreshes, r.g.hits["401"]
	r.g.mu.Unlock()
	if r.pub.ids() != "m1" || refreshes != 2 || unauth != 1 {
		t.Fatalf("published %q, refreshes %d (want 2), 401 replies %d (want 1)", r.pub.ids(), refreshes, unauth)
	}
}

func TestRevokedSignInIsAnErrorWithAFix(t *testing.T) {
	r := newRig(t, "me@example.com")
	r.kv.Set(kvKey(r.cfg.Email, "history_id"), "100")
	r.sec.Set(refreshKey(r.cfg.Email), "old-refresh-token")
	err := r.src.Sync(ctx10(t))
	if err == nil || !strings.Contains(err.Error(), "expired or was revoked") || r.health()["state"] != "error" || !strings.Contains(r.health()["fix"], "gmail-setup") {
		t.Fatalf("err = %v, health = %v", err, r.health())
	}
	if all := err.Error() + r.kv.Get(kvKey(r.cfg.Email, "health")); strings.Contains(all, "old-refresh-token") || strings.Contains(all, "client-secret") {
		t.Fatalf("a secret is in the error: %s", all)
	}
}

// ---- quota and permission ----

func TestRateLimitsBackOffThenSucceed(t *testing.T) {
	r := newRig(t, "me@example.com")
	r.kv.Set(kvKey(r.cfg.Email, "history_id"), "100")
	r.g.deliver(textMsg("m1", inbox, "a@example.org", "one", "x"), false)
	r.g.failNext("history", rate, tooMany) // 403 rateLimitExceeded, then 429 with Retry-After: 1
	r.g.failNext("msg:m1", userRate)       // 403 userRateLimitExceeded
	start := time.Now()
	if err := r.src.Sync(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	if r.pub.ids() != "m1" || r.cursor() != "101" {
		t.Fatalf("published %q, cursor %s", r.pub.ids(), r.cursor())
	}
	if h, m := r.g.count("history"), r.g.count("msg:m1"); h != 3 || m != 2 {
		t.Fatalf("history calls %d (want 3), message calls %d (want 2)", h, m)
	}
	if took < time.Second || took > 4*time.Second {
		t.Fatalf("took %v: Retry-After: 1 was not honored", took)
	}
}

func TestRateLimitThatDoesNotEndIsReturnedAndCursorStays(t *testing.T) {
	r := newRig(t, "me@example.com")
	r.kv.Set(kvKey(r.cfg.Email, "history_id"), "100")
	r.g.deliver(textMsg("m1", inbox, "a@example.org", "one", "x"), false)
	r.g.failNext("history", rate, rate, rate, rate, rate, rate, rate)
	err := r.src.Sync(ctx10(t))
	if !isRateLimit(err) || r.cursor() != "100" || r.g.count("history") != backoffTries+1 || r.health()["state"] != "error" {
		t.Fatalf("err = %v, cursor %s, history calls %d, health %v", err, r.cursor(), r.g.count("history"), r.health())
	}
}

func TestPermission403IsAnErrorNotABackoff(t *testing.T) {
	r := newRig(t, "me@example.com")
	r.kv.Set(kvKey(r.cfg.Email, "history_id"), "100")
	r.g.deliver(textMsg("m1", inbox, "a@example.org", "one", "x"), false)
	r.g.failNext("history", forbidden)
	err := r.src.Sync(ctx10(t))
	if !isStatus(err, 403) || isRateLimit(err) {
		t.Fatalf("err = %v", err)
	}
	h := r.health()
	if r.g.count("history") != 1 || r.cursor() != "100" || h["state"] != "error" || !strings.Contains(h["detail"], "403") || h["fix"] == "" {
		t.Fatalf("history calls %d (want 1: no retry), cursor %s, health %v", r.g.count("history"), r.cursor(), h)
	}
	// The loop reports a watch that Google refuses in the same way.
	r.g.failNext("watch", forbidden)
	var next time.Time
	if err := r.src.cycle(ctx10(t), &next); !isStatus(err, 403) || !strings.Contains(err.Error(), "Gmail watch failed") {
		t.Fatalf("cycle = %v", err)
	}
}

// ---- one message fails ----

func TestDeletedMessageIsSkippedAndNextIsPublished(t *testing.T) {
	r := newRig(t, "me@example.com")
	r.kv.Set(kvKey(r.cfg.Email, "history_id"), "100")
	r.g.deliver(textMsg("gone", inbox, "a@example.org", "deleted", "x"), false)
	r.g.deliver(textMsg("kept", inbox, "a@example.org", "kept", "x"), false)
	r.g.lose("gone")
	if err := r.src.Sync(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if r.pub.ids() != "kept" || r.cursor() != "102" {
		t.Fatalf("published %q, cursor %s", r.pub.ids(), r.cursor())
	}
}

func TestServerErrorOnAMessageKeepsCursorAndRetryPublishesBoth(t *testing.T) {
	r := newRig(t, "me@example.com")
	r.kv.Set(kvKey(r.cfg.Email, "history_id"), "100")
	r.g.deliver(textMsg("m1", inbox, "a@example.org", "one", "x"), false)
	r.g.deliver(textMsg("m2", inbox, "a@example.org", "two", "x"), false)
	r.g.failNext("msg:m1", backendError)
	err := r.src.Sync(ctx10(t))
	if !isServerError(err) {
		t.Fatalf("Sync = %v, want the 500", err)
	}
	if r.pub.ids() != "" || r.cursor() != "100" || r.health()["state"] != "error" {
		t.Fatalf("after the 500: published %q, cursor %s, health %v", r.pub.ids(), r.cursor(), r.health())
	}
	if err := r.src.Sync(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if r.pub.ids() != "m1,m2" || r.cursor() != "102" || r.health()["state"] != "ok" {
		t.Fatalf("after the retry: published %q, cursor %s, health %v", r.pub.ids(), r.cursor(), r.health())
	}
}

func TestFailedSaveKeepsCursorBeforeThatMessage(t *testing.T) {
	r := newRig(t, "me@example.com")
	r.kv.Set(kvKey(r.cfg.Email, "history_id"), "100")
	r.g.deliver(textMsg("m1", inbox, "a@example.org", "one", "x"), false)
	r.g.deliver(textMsg("m2", inbox, "a@example.org", "two", "x"), false)
	r.g.deliver(textMsg("m3", inbox, "a@example.org", "three", "x"), false)
	r.pub.fail["m2"] = 1
	if err := r.src.Sync(ctx10(t)); err == nil {
		t.Fatal("Sync returned nil although a message was not saved")
	}
	if r.pub.ids() != "m1" || r.cursor() != "101" { // m1 is saved, so the cursor may pass m1, but never m2
		t.Fatalf("published %q, cursor %s (want m1 and 101)", r.pub.ids(), r.cursor())
	}
	if err := r.src.Sync(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if r.pub.ids() != "m1,m2,m3" || r.cursor() != "103" {
		t.Fatalf("published %q, cursor %s", r.pub.ids(), r.cursor())
	}
}

// ---- sent mail, drafts, spam ----

func TestSentMessageIsAnEchoAndDraftsAndSpamAreNot(t *testing.T) {
	r := newRig(t, "me@example.com")
	r.kv.Set(kvKey(r.cfg.Email, "history_id"), "100")
	r.g.deliver(textMsg("sent1", []string{"SENT"}, "Me <me@example.com>", "Re: Lunch on Friday", "Noon is fine."), false)
	r.g.deliver(textMsg("draft1", []string{"DRAFT"}, "me@example.com", "draft", "x"), false)
	r.g.deliver(textMsg("spam1", []string{"SPAM"}, "x@example.org", "win", "x"), false)
	r.g.deliver(textMsg("arch1", []string{"CATEGORY_UPDATES"}, "x@example.org", "skipped the inbox", "x"), false)
	r.g.deliver(textMsg("in1", inbox, "ada@example.org", "Re: Lunch on Friday", "Great."), false)
	if err := r.src.Sync(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if r.pub.ids() != "sent1,in1" {
		t.Fatalf("published %q, want sent1,in1", r.pub.ids())
	}
	e := r.pub.byID("sent1")
	if e.Kind != "sent" || e.Bucket != "echo" || e.Meta["echo"] != "1" || e.Conversation != "t-sent1" || e.Actor != "me@example.com" {
		t.Fatalf("sent event = %+v", e)
	}
	if in := r.pub.byID("in1"); in.Kind != "message" || in.Bucket != "" || in.Meta["echo"] != "" {
		t.Fatalf("inbox event = %+v", in)
	}
	if n := r.g.count("msg:draft1") + r.g.count("msg:spam1") + r.g.count("msg:arch1"); n != 0 {
		t.Fatalf("%d requests for messages that are never events", n)
	}
}

// ---- calendar ----

const invite = "BEGIN:VCALENDAR\r\nPRODID:-//Google Inc//Google Calendar 70.9054//EN\r\nVERSION:2.0\r\nMETHOD:REQUEST\r\nBEGIN:VTIMEZONE\r\nTZID:America/Los_Angeles\r\nBEGIN:STANDARD\r\nDTSTART:19701101T020000\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
	"BEGIN:VEVENT\r\nDTSTART;TZID=America/Los_Angeles:20261201T100000\r\nDTEND;TZID=America/Los_Angeles:20261201T103000\r\nORGANIZER;CN=\"Lovelace, Ada: CEO\":mailto:ada@example.org\r\n" +
	"UID:abc@google.com\r\nSUMMARY:Quarterly review\\, part 2: numbers and a very long title that the sen\r\n der folded\r\nBEGIN:VALARM\r\nTRIGGER:-PT10M\r\nEND:VALARM\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nSUMMARY:second event\r\nDTSTART:20270101T000000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func calendarMsg(id string, icsPart map[string]any) map[string]any {
	return map[string]any{"id": id, "threadId": "t-" + id, "labelIds": inbox, "internalDate": "1764100000000",
		"payload": map[string]any{"mimeType": "multipart/mixed", "headers": hdrs("From", "Ada <ada@example.org>", "Subject", "Invitation: Quarterly review", "Message-ID", "<"+id+"@mail.test>"),
			"parts": []map[string]any{
				{"mimeType": "text/plain", "body": map[string]any{"data": b64("You are invited.")}},
				icsPart,
			}}}
}

func TestCalendarFields(t *testing.T) {
	r := newRig(t, "me@example.com")
	r.kv.Set(kvKey(r.cfg.Email, "history_id"), "100")
	// Gmail gives a small calendar part inline, and a calendar file as a reference to fetch.
	r.g.deliver(calendarMsg("inline", map[string]any{"mimeType": "text/calendar; method=REQUEST", "body": map[string]any{"data": b64(invite)}}), false)
	r.g.deliver(calendarMsg("attached", map[string]any{"mimeType": "application/ics", "filename": "invite.ics", "body": map[string]any{"attachmentId": "att-1", "size": len(invite)}}), false)
	r.g.mu.Lock()
	r.g.attachments["att-1"] = b64(invite)
	r.g.mu.Unlock()
	if err := r.src.Sync(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"calendar": "1", "ics_method": "REQUEST", "ics_summary": "Quarterly review, part 2: numbers and a very long title that the sender folded",
		"ics_start": "20261201T100000", "ics_end": "20261201T103000", "ics_tzid": "America/Los_Angeles", "ics_organizer": "ada@example.org"}
	for _, id := range []string{"inline", "attached"} {
		e := r.pub.byID(id)
		if e == nil {
			t.Fatalf("%s was not published (%s)", id, r.pub.ids())
		}
		for k, v := range want {
			if e.Meta[k] != v {
				t.Errorf("%s: Meta[%s] = %q, want %q", id, k, e.Meta[k], v)
			}
		}
		if e.Text != "You are invited." {
			t.Errorf("%s: text = %q", id, e.Text)
		}
	}
	// Calendar .ics files are not counted as blocking attachments (calendar="1" is set instead).
	if r.pub.byID("attached").Meta["attachments"] != "" || r.g.count("attachment") != 1 {
		t.Fatalf("attachment count %q, attachment requests %d", r.pub.byID("attached").Meta["attachments"], r.g.count("attachment"))
	}
}

// ---- push: Google's signed token ----

func signJWT(key *rsa.PrivateKey, header, claims map[string]any) string {
	h, _ := json.Marshal(header)
	c, _ := json.Marshal(claims)
	body := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	sum := sha256.Sum256([]byte(body))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	return body + "." + base64.RawURLEncoding.EncodeToString(sig)
}

const (
	pushAud = "https://landline.example.ts.net/webhooks/gmail/0123abcd"
	pushSvc = "landline-push@p1.iam.gserviceaccount.com"
)

// pushClaims is the token Pub/Sub attaches to a push request. edit changes one field for a bad case.
func pushClaims(aud string, edit func(c map[string]any)) map[string]any {
	now := time.Now()
	c := map[string]any{"iss": "https://accounts.google.com", "aud": aud, "azp": "113774264463038321964", "email": pushSvc,
		"email_verified": true, "sub": "113774264463038321964", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	if edit != nil {
		edit(c)
	}
	return c
}

var rs256 = map[string]any{"alg": "RS256", "typ": "JWT", "kid": "key-a"}

func TestVerifyPush(t *testing.T) {
	g := startGoogle(t, "me@example.com")
	a, b := testKeys()
	good := signJWT(a, rs256, pushClaims(pushAud, nil))
	seg := strings.Split(good, ".")
	otherPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://accounts.google.com","aud":"` + pushAud + `","email":"` + pushSvc + `","email_verified":true,"iat":1,"exp":99999999999}`))
	none, _ := json.Marshal(map[string]any{"alg": "none", "kid": "key-a"})
	hs, _ := json.Marshal(map[string]any{"alg": "HS256", "kid": "key-a"})
	claimsSeg := seg[1]
	cases := []struct {
		name   string
		header string
		status int // 0 = accepted
	}{
		{"valid", "Bearer " + good, 0},
		{"valid, issuer without scheme", "Bearer " + signJWT(a, rs256, pushClaims(pushAud, func(c map[string]any) { c["iss"] = "accounts.google.com" })), 0},
		{"valid, expired 30 s ago (inside the skew)", "Bearer " + signJWT(a, rs256, pushClaims(pushAud, func(c map[string]any) { c["exp"] = time.Now().Add(-30 * time.Second).Unix() })), 0},
		{"missing header", "", 401},
		{"not a bearer token", "Basic " + good, 401},
		{"not a JWT", "Bearer abc", 401},
		{"bad signature: payload replaced", "Bearer " + seg[0] + "." + otherPayload + "." + seg[2], 401},
		{"bad signature: signed by another key under Google's key id", "Bearer " + signJWT(b, rs256, pushClaims(pushAud, nil)), 401},
		{"unknown kid", "Bearer " + signJWT(b, map[string]any{"alg": "RS256", "kid": "key-b"}, pushClaims(pushAud, nil)), 401},
		{"alg none", "Bearer " + base64.RawURLEncoding.EncodeToString(none) + "." + claimsSeg + ".", 401},
		{"alg HS256", "Bearer " + base64.RawURLEncoding.EncodeToString(hs) + "." + claimsSeg + "." + seg[2], 401},
		{"expired", "Bearer " + signJWT(a, rs256, pushClaims(pushAud, func(c map[string]any) { c["exp"] = time.Now().Add(-2 * time.Minute).Unix() })), 401},
		{"no exp", "Bearer " + signJWT(a, rs256, pushClaims(pushAud, func(c map[string]any) { delete(c, "exp") })), 401},
		{"issued in the future", "Bearer " + signJWT(a, rs256, pushClaims(pushAud, func(c map[string]any) { c["iat"] = time.Now().Add(5 * time.Minute).Unix() })), 401},
		{"wrong aud", "Bearer " + signJWT(a, rs256, pushClaims("https://landline.example.ts.net/webhooks/gmail/ffffffff", nil)), 403},
		{"aud is a prefix", "Bearer " + signJWT(a, rs256, pushClaims(pushAud+"/", nil)), 403},
		{"aud is a list", "Bearer " + signJWT(a, rs256, pushClaims(pushAud, func(c map[string]any) { c["aud"] = []string{pushAud, "https://evil.example"} })), 403},
		{"wrong iss", "Bearer " + signJWT(a, rs256, pushClaims(pushAud, func(c map[string]any) { c["iss"] = "https://accounts.google.com.evil.example" })), 403},
		{"wrong email", "Bearer " + signJWT(a, rs256, pushClaims(pushAud, func(c map[string]any) { c["email"] = "attacker@other-project.iam.gserviceaccount.com" })), 403},
		{"email not verified", "Bearer " + signJWT(a, rs256, pushClaims(pushAud, func(c map[string]any) { c["email_verified"] = false })), 403},
		{"no email", "Bearer " + signJWT(a, rs256, pushClaims(pushAud, func(c map[string]any) { delete(c, "email") })), 403},
	}
	for _, c := range cases {
		err := VerifyPush(context.Background(), c.header, pushAud, pushSvc)
		var pe *PushAuthError
		switch {
		case c.status == 0 && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.status != 0 && err == nil:
			t.Errorf("%s: ACCEPTED", c.name)
		case c.status != 0 && (!errors.As(err, &pe) || pe.Status != c.status):
			t.Errorf("%s: err = %v, want status %d", c.name, err, c.status)
		}
	}
	if err := VerifyPush(context.Background(), "Bearer "+good, "", pushSvc); err == nil {
		t.Error("accepted with no configured audience")
	}
	if n := g.count("certs"); n != 1 {
		t.Errorf("Google's key list was fetched %d times for %d tokens; want 1 (cached, and unknown kids limited to one refetch a minute)", n, len(cases))
	}
}

func TestSigningKeysRefetchOnUnknownKidAtMostOncePerInterval(t *testing.T) {
	g := startGoogle(t, "me@example.com")
	a, b := testKeys()
	ctx := context.Background()
	if err := VerifyPush(ctx, "Bearer "+signJWT(a, rs256, pushClaims(pushAud, nil)), pushAud, pushSvc); err != nil {
		t.Fatal(err)
	}
	// Google rotates: key-b is new. Inside the interval the list is not fetched again, so key-b is unknown.
	g.mu.Lock()
	g.keys["key-b"] = &b.PublicKey
	g.mu.Unlock()
	tokB := "Bearer " + signJWT(b, map[string]any{"alg": "RS256", "kid": "key-b"}, pushClaims(pushAud, nil))
	for i := 0; i < 5; i++ {
		if err := VerifyPush(ctx, tokB, pushAud, pushSvc); err == nil {
			t.Fatal("accepted a token of an unknown key without a refetch")
		}
	}
	if n := g.count("certs"); n != 1 {
		t.Fatalf("key list fetched %d times inside one interval; want 1", n)
	}
	jwksMinRefetch = 0 // the interval has passed
	if err := VerifyPush(ctx, tokB, pushAud, pushSvc); err != nil {
		t.Fatalf("after the refetch: %v", err)
	}
	if n := g.count("certs"); n != 2 {
		t.Fatalf("key list fetched %d times; want 2", n)
	}
	// The key list is down: known keys still work, and the answer for a new key is "refuse", not a crash.
	g.srv.CloseClientConnections()
	old := JWKSURL
	JWKSURL = "http://127.0.0.1:1/certs"
	defer func() { JWKSURL = old }()
	if err := VerifyPush(ctx, tokB, pushAud, pushSvc); err != nil {
		t.Fatalf("known key with the list down: %v", err)
	}
	var pe *PushAuthError
	if err := VerifyPush(ctx, "Bearer "+signJWT(b, map[string]any{"alg": "RS256", "kid": "key-c"}, pushClaims(pushAud, nil)), pushAud, pushSvc); !errors.As(err, &pe) || pe.Status != 401 {
		t.Fatalf("unknown key with the list down: %v", err)
	}
}

// ---- push: the webhook ----

type pushRig struct {
	*rig
	web   *httptest.Server
	url   string // the audience: the public address of the webhook
	syncs atomic.Int64
}

// newPushRig runs the real webhook handler on a real HTTP server, wired as cmd/landline wires it.
func newPushRig(t *testing.T, wrap func(http.Handler) http.Handler) *pushRig {
	p := &pushRig{rig: newRig(t, "me@example.com")}
	hash := AccountHash(p.cfg.Email)
	lookup := func(h string) (string, string, string, bool) {
		if h != hash {
			return "", "", "", false
		}
		return p.src.Cfg.Email, p.src.Cfg.PushEndpoint, p.src.Cfg.PushSA, true
	}
	sync := func(email string) error {
		p.syncs.Add(1)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return p.src.Sync(ctx)
	}
	var h http.Handler = PushHandler(lookup, sync)
	if wrap != nil {
		h = wrap(h)
	}
	p.web = httptest.NewServer(h)
	t.Cleanup(p.web.Close)
	p.url = "https://landline.example.ts.net" + PushPath + hash
	p.src.Cfg.PushEndpoint, p.src.Cfg.PushSA = p.url, pushSvc
	p.src.Cfg.Subscription = "projects/p1/subscriptions/landline-gmail-push-" + hash
	p.cfg = p.src.Cfg
	p.kv.Set(kvKey(p.cfg.Email, "history_id"), "100")
	return p
}

func (p *pushRig) token() string { return "Bearer " + signJWT(p.g.key, rs256, pushClaims(p.url, nil)) }

// post sends what Pub/Sub sends: the envelope with the Gmail notification, and the signed token.
func (p *pushRig) post(t *testing.T, path, auth, email string) int {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"subscription": p.cfg.Subscription,
		"message": map[string]any{"data": notification(email, 1), "messageId": "1", "publishTime": "2026-11-25T20:00:00Z"}})
	req, _ := http.NewRequest("POST", p.web.URL+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	res, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if strings.Contains(string(b), "Google API") || strings.Contains(string(b), "token ") {
		t.Errorf("the reply tells an outside caller too much: %q", b)
	}
	return res.StatusCode
}

func TestPushWebhookStatusCodes(t *testing.T) {
	p := newPushRig(t, nil)
	path := PushPath + AccountHash(p.cfg.Email)
	_, other := testKeys()
	p.g.deliver(textMsg("m1", inbox, "a@example.org", "one", "x"), false)

	check := func(name string, got, want int) {
		t.Helper()
		if got != want {
			t.Errorf("%s: HTTP %d, want %d", name, got, want)
		}
	}
	check("unknown hash", p.post(t, PushPath+"ffffffff", p.token(), p.cfg.Email), 404)
	check("not a hash", p.post(t, PushPath+"../../v1/status", p.token(), p.cfg.Email), 404)
	check("missing token", p.post(t, path, "", p.cfg.Email), 401)
	check("forged token", p.post(t, path, "Bearer "+signJWT(other, rs256, pushClaims(p.url, nil)), p.cfg.Email), 401)
	check("token for another endpoint", p.post(t, path, "Bearer "+signJWT(p.g.key, rs256, pushClaims("https://landline.example.ts.net"+PushPath+"ffffffff", nil)), p.cfg.Email), 403)
	check("token of another service account", p.post(t, path, "Bearer "+signJWT(p.g.key, rs256, pushClaims(p.url, func(c map[string]any) { c["email"] = "x@evil.iam.gserviceaccount.com" })), p.cfg.Email), 403)
	if res, err := http.Get(p.web.URL + path); err != nil || res.StatusCode != 405 {
		t.Errorf("GET: %v %v, want 405", res, err)
	}
	if p.syncs.Load() != 0 || p.pub.ids() != "" {
		t.Fatalf("a refused request started %d syncs and published %q", p.syncs.Load(), p.pub.ids())
	}

	check("another mailbox of the same topic", p.post(t, path, p.token(), "other@example.com"), 204)
	if p.syncs.Load() != 0 {
		t.Fatal("a notification for another mailbox started a sync")
	}
	p.g.failNext("history", backendError)
	check("sync fails", p.post(t, path, p.token(), p.cfg.Email), 500)
	if p.pub.ids() != "" || p.cursor() != "100" {
		t.Fatalf("after the failed sync: published %q, cursor %s", p.pub.ids(), p.cursor())
	}
	check("the retry from Pub/Sub", p.post(t, path, p.token(), p.cfg.Email), 204)
	if p.pub.ids() != "m1" || p.cursor() != "101" {
		t.Fatalf("after the retry: published %q, cursor %s", p.pub.ids(), p.cursor())
	}
	// History gone: the push is answered (a retry cannot help) and the mailbox is stopped, not reset.
	p.g.mu.Lock()
	p.g.oldest = 1000
	p.g.mu.Unlock()
	check("history gone", p.post(t, path, p.token(), p.cfg.Email), 204)
	if p.health()["state"] != "needs_recovery" || p.cursor() != "101" {
		t.Fatalf("health %v, cursor %s", p.health(), p.cursor())
	}
}

// The mail must be in the database before Pub/Sub gets its 204: after the 204 Pub/Sub never sends it again.
// This test uses the real store (SQLite on disk) for the events and for the cursor.
func TestPushIsDurableBefore204(t *testing.T) {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer st.DB.Close()
	var seq, savedAt, repliedAt atomic.Int64
	p := newPushRig(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(&orderWriter{ResponseWriter: w, at: func() { repliedAt.CompareAndSwap(0, seq.Add(1)) }}, r)
		})
	})
	p.src.SetKV, p.src.GetKV = st.Set, st.Get
	st.Set(kvKey(p.cfg.Email, "history_id"), "100")
	p.src.Publish = func(e *store.Event) (bool, error) {
		e.ID, e.Idem = "evt_"+e.Meta["gmail_id"], "email:"+e.Idem
		isNew, err := st.InsertEvent(e)
		if repliedAt.Load() != 0 {
			t.Errorf("the reply left before %s was saved", e.Meta["gmail_id"])
		}
		savedAt.Store(seq.Add(1))
		return isNew, err
	}
	p.g.deliver(textMsg("m1", inbox, "Ada <ada@example.org>", "durable", "Saved before the reply."), false)
	p.g.mu.Lock()
	p.g.msgDelay = 150 * time.Millisecond // a slow Gmail: an early 204 would show
	p.g.mu.Unlock()

	if code := p.post(t, PushPath+AccountHash(p.cfg.Email), p.token(), p.cfg.Email); code != 204 {
		t.Fatalf("HTTP %d, want 204", code)
	}
	// The reply is here. Read the database now, with no wait.
	var n int
	var text string
	st.DB.QueryRow("SELECT COUNT(*), COALESCE(MAX(text),'') FROM events WHERE idem=?", "email:"+p.cfg.Email+"/m1").Scan(&n, &text)
	if n != 1 || text != "Saved before the reply." {
		t.Fatalf("after the 204 the database has %d event(s) for m1 (text %q)", n, text)
	}
	if st.Get(kvKey(p.cfg.Email, "history_id")) != "101" {
		t.Fatalf("cursor in the database = %s, want 101", st.Get(kvKey(p.cfg.Email, "history_id")))
	}
	if savedAt.Load() == 0 || repliedAt.Load() == 0 || savedAt.Load() > repliedAt.Load() {
		t.Fatalf("order: saved at step %d, replied at step %d; the save must come first", savedAt.Load(), repliedAt.Load())
	}
}

type orderWriter struct {
	http.ResponseWriter
	at func()
}

func (w *orderWriter) WriteHeader(code int) { w.at(); w.ResponseWriter.WriteHeader(code) }
func (w *orderWriter) Write(b []byte) (int, error) {
	w.at()
	return w.ResponseWriter.Write(b)
}

func TestPushStormPublishesEachMessageOnceAndCursorNeverGoesBack(t *testing.T) {
	p := newPushRig(t, nil)
	path := PushPath + AccountHash(p.cfg.Email)
	p.g.mu.Lock()
	p.g.msgDelay = 3 * time.Millisecond
	p.g.mu.Unlock()
	for i := 1; i <= 5; i++ {
		p.g.deliver(textMsg(fmt.Sprintf("m%d", i), inbox, "a@example.org", fmt.Sprintf("mail %d", i), "x"), false)
	}
	tok := p.token()
	start := make(chan struct{})
	var wg sync.WaitGroup
	var bad atomic.Int64
	for i := 0; i < 20; i++ { // 20 pushes at the same moment
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if code := p.post(t, path, tok, p.cfg.Email); code != 204 {
				bad.Add(1)
			}
		}()
	}
	wg.Add(2)
	go func() { // more mail arrives during the storm, each with its own push
		defer wg.Done()
		<-start
		for i := 6; i <= 10; i++ {
			p.g.deliver(textMsg(fmt.Sprintf("m%d", i), inbox, "a@example.org", fmt.Sprintf("mail %d", i), "x"), false)
			if code := p.post(t, path, tok, p.cfg.Email); code != 204 {
				bad.Add(1)
			}
		}
	}()
	go func() { // and the loop's own sync runs at the same time
		defer wg.Done()
		<-start
		for i := 0; i < 10; i++ {
			if err := p.src.Sync(context.Background()); err != nil {
				bad.Add(1)
			}
		}
	}()
	close(start)
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("%d pushes or syncs failed", bad.Load())
	}
	p.pub.mu.Lock()
	for i := 1; i <= 10; i++ {
		if n := p.pub.calls[fmt.Sprintf("m%d", i)]; n != 1 {
			t.Errorf("m%d was published %d times, want 1", i, n)
		}
	}
	total := len(p.pub.events)
	p.pub.mu.Unlock()
	p.kv.mu.Lock()
	for i := 1; i < len(p.kv.cursors); i++ {
		if p.kv.cursors[i] < p.kv.cursors[i-1] {
			t.Errorf("the cursor went backwards: %v", p.kv.cursors)
			break
		}
	}
	steps := len(p.kv.cursors)
	p.kv.mu.Unlock()
	if total != 10 || p.cursor() != "110" {
		t.Fatalf("published %d events, cursor %s; want 10 and 110", total, p.cursor())
	}
	t.Logf("25 pushes and 10 loop syncs → %d history calls, %d cursor moves, 10 events", p.g.count("history"), steps)
	if n := p.g.count("history"); n >= 35 {
		t.Errorf("%d history calls for 35 requests: waiting callers repeated work that a later sync had done", n)
	}
}

// ---- sign-in ----

// browser plays the user: it opens the sign-in address, Google sends it back to Landline's loopback port.
func browser(fail bool) func(u string) error {
	return func(u string) error {
		go func() {
			if res, err := http.Get(u); err == nil {
				io.Copy(io.Discard, res.Body)
				res.Body.Close()
			}
		}()
		if fail {
			return errors.New("exit status 1") // "open" failed; the user used the printed address
		}
		return nil
	}
}

func captureStderr(t *testing.T) func() string {
	old := os.Stderr
	f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = f
	return func() string {
		os.Stderr = old
		f.Close()
		b, _ := os.ReadFile(f.Name())
		return string(b)
	}
}

func TestAuthorizeIMAPWorksWhenTheGmailAPIIsDisabled(t *testing.T) {
	for _, c := range []struct {
		name, mode, idToken, userinfo string
		openFails                     bool
		wantErr                       string
	}{
		{name: "IMAP sign-in, Gmail API off, id_token names the mailbox", mode: "imap", idToken: "Me@Example.com"},
		{name: "IMAP sign-in, Gmail API off, no id_token, userinfo answers; the browser did not open", mode: "imap", userinfo: "me@example.com", openFails: true},
		{name: "IMAP sign-in as another account", mode: "imap", idToken: "other@example.com", wantErr: "you signed in as other@example.com"},
		{name: "IMAP sign-in, Google names no mailbox", mode: "imap", wantErr: "Enable the Gmail API"},
		{name: "Gmail API sign-in, Gmail API off", mode: "", idToken: "me@example.com", wantErr: "gcloud services enable gmail.googleapis.com"},
	} {
		g := startGoogle(t, "me@example.com")
		g.idTokenEmail, g.userinfo = c.idToken, c.userinfo
		g.failNext("profile", apiDisabled)
		openBrowser = browser(c.openFails)
		sec, saved := memSecrets(nil)
		cfg := Config{Email: "me@example.com", ClientID: "client-id", Mode: c.mode, Project: "p1"}
		read := captureStderr(t)
		err := Authorize(ctx10(t), cfg, "client-secret", sec)
		printed := read()
		if !strings.Contains(printed, g.srv.URL+"/auth?") || !strings.Contains(printed, "code_challenge=") {
			t.Errorf("%s: the sign-in address was not printed: %q", c.name, printed)
		}
		if strings.Contains(printed, "client-secret") {
			t.Errorf("%s: the client secret was printed", c.name)
		}
		_, haveRefresh := saved.Load(cfg.rkey())
		switch {
		case c.wantErr == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.wantErr == "" && !haveRefresh:
			t.Errorf("%s: no refresh token was saved", c.name)
		case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
			t.Errorf("%s: err = %v, want %q", c.name, err, c.wantErr)
		case c.wantErr != "" && haveRefresh:
			t.Errorf("%s: a refresh token was saved after a failed check", c.name)
		}
		if c.mode == "imap" && g.count("scope:"+IMAPScope+" openid email") != 1 {
			t.Errorf("%s: the sign-in did not ask for %q", c.name, IMAPScope+" openid email")
		}
	}
}

func TestAuthorizeGmailAPISignIn(t *testing.T) {
	g := startGoogle(t, "me@example.com")
	openBrowser = browser(false)
	sec, saved := memSecrets(nil)
	cfg := Config{Email: "me@example.com", ClientID: "client-id", Project: "p1"}
	read := captureStderr(t)
	err := Authorize(ctx10(t), cfg, "client-secret", sec)
	read()
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := saved.Load(refreshKey("me@example.com")); v != "refresh-new" {
		t.Fatalf("refresh token = %v", v)
	}
	if g.count("userinfo") != 0 {
		t.Fatal("userinfo was called although the Gmail API answered")
	}
}

// ---- gcloud ----

// fakeGcloud writes a program that records every command line and answers as gcloud does. cases is shell
// "case" text for the commands that must fail or print something.
func fakeGcloud(t *testing.T, cases string) (logFile string) {
	dir := t.TempDir()
	logFile = filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\necho \"$*\" >> '" + logFile + "'\nDIR='" + dir + "'\ncase \"$*\" in\n" + cases + `
  "auth list"*) echo "owner@example.com"; exit 0;;
  "projects describe"*"projectNumber"*) echo "424242"; exit 0;;
esac
exit 0
`
	bin := filepath.Join(dir, "gcloud")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	old := gcloudBin
	gcloudBin = bin
	t.Cleanup(func() { gcloudBin = old })
	return logFile
}

func gcloudCalls(t *testing.T, logFile string) []string {
	b, _ := os.ReadFile(logFile)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	for _, l := range lines {
		if strings.Contains(l, "config set") || strings.Contains(l, "auth login") || strings.Contains(l, "auth application-default") {
			t.Errorf("Landline ran a command that changes the user's gcloud setup: gcloud %s", l)
		}
		if !strings.HasPrefix(l, "auth list") && !strings.HasPrefix(l, "projects ") && !strings.Contains(l, " --project ") && !strings.Contains(l, " --billing-project ") {
			t.Errorf("no --project in: gcloud %s", l)
		}
	}
	return lines
}

func has(lines []string, want string) bool {
	for _, l := range lines {
		if strings.Contains(l, want) {
			return true
		}
	}
	return false
}

func stepsText(steps []Step) string {
	var b strings.Builder
	for _, s := range steps {
		fmt.Fprintf(&b, "  ok=%v %s: %s | fix: %s\n", s.OK, s.Name, s.Detail, s.Fix)
	}
	return b.String()
}

func allOK(steps []Step) bool {
	for _, s := range steps {
		if !s.OK {
			return false
		}
	}
	return len(steps) > 0
}

func TestProvisionPullUsesOneSubscriptionPerAccount(t *testing.T) {
	logFile := fakeGcloud(t, `  *"topics create"*) echo "ERROR: (gcloud.pubsub.topics.create) Resource already exists in the project (resource=landline-gmail)." >&2; exit 1;;`)
	cfg, steps := Provision(ProvisionOptions{Email: "Me@Example.com", Project: "p1"})
	if !allOK(steps) {
		t.Fatalf("steps:\n%s", stepsText(steps))
	}
	hash := AccountHash("me@example.com")
	if len(hash) != 8 || hash != fmt.Sprintf("%x", sha256.Sum256([]byte("me@example.com")))[:8] {
		t.Fatalf("hash = %q", hash)
	}
	if cfg.Project != "p1" || cfg.Topic != "projects/p1/topics/landline-gmail" || cfg.Subscription != "projects/p1/subscriptions/landline-gmail-pull-"+hash || cfg.PushEndpoint != "" {
		t.Fatalf("cfg = %+v", cfg)
	}
	calls := gcloudCalls(t, logFile)
	for _, want := range []string{
		"services enable gmail.googleapis.com pubsub.googleapis.com --project p1 --quiet",
		"pubsub topics create landline-gmail --project p1 --quiet",
		"pubsub topics add-iam-policy-binding landline-gmail --member serviceAccount:gmail-api-push@system.gserviceaccount.com --role roles/pubsub.publisher --project p1 --quiet",
		"pubsub subscriptions create landline-gmail-pull-" + hash + " --topic landline-gmail --ack-deadline 60 --expiration-period never --project p1 --quiet",
	} {
		if !has(calls, want) {
			t.Errorf("missing: gcloud %s\ncalls:\n  %s", want, strings.Join(calls, "\n  "))
		}
	}
	if has(calls, "projects create") {
		t.Error("a project was created without --create-project")
	}
	other, _ := Provision(ProvisionOptions{Email: "second@example.com", Project: "p1"})
	if other.Subscription == cfg.Subscription || other.Topic != cfg.Topic {
		t.Fatalf("two mailboxes: %s and %s", cfg.Subscription, other.Subscription)
	}
}

func TestProvisionPush(t *testing.T) {
	logFile := fakeGcloud(t, "")
	hash := AccountHash("me@example.com")
	endpoint := "https://home.example.ts.net/webhooks/gmail/" + hash
	cfg, steps := Provision(ProvisionOptions{Email: "me@example.com", Project: "p1", PushBase: "https://home.example.ts.net/"})
	if !allOK(steps) {
		t.Fatalf("steps:\n%s", stepsText(steps))
	}
	sa := "landline-push@p1.iam.gserviceaccount.com"
	if cfg.PushEndpoint != endpoint || cfg.PushSA != sa || cfg.Subscription != "projects/p1/subscriptions/landline-gmail-push-"+hash {
		t.Fatalf("cfg = %+v", cfg)
	}
	calls := gcloudCalls(t, logFile)
	for _, want := range []string{
		"services enable gmail.googleapis.com pubsub.googleapis.com iam.googleapis.com --project p1",
		"iam service-accounts create landline-push --display-name Landline push sender --project p1 --quiet",
		"iam service-accounts add-iam-policy-binding " + sa + " --member serviceAccount:service-424242@gcp-sa-pubsub.iam.gserviceaccount.com --role roles/iam.serviceAccountTokenCreator --project p1 --quiet",
		"pubsub subscriptions create landline-gmail-push-" + hash + " --topic landline-gmail --ack-deadline 60 --expiration-period never --push-endpoint " + endpoint +
			" --push-auth-service-account " + sa + " --push-auth-token-audience " + endpoint + " --project p1 --quiet",
	} {
		if !has(calls, want) {
			t.Errorf("missing: gcloud %s\ncalls:\n  %s", want, strings.Join(calls, "\n  "))
		}
	}
	if has(calls, "subscriptions create landline-gmail-pull-") {
		t.Error("push mode also made a pull subscription")
	}

	// Run again after the public address changed: the subscription exists and is pointed at the new address.
	logFile = fakeGcloud(t, `  *"subscriptions create"*) echo "ERROR: Failed to create subscription [projects/p1/subscriptions/x]: Resource already exists in the project (resource=x)." >&2; exit 1;;
  *"service-accounts create"*) echo "ERROR: (gcloud.iam.service-accounts.create) Resource in projects [p1] is the subject of a conflict: Service account landline-push already exists within project projects/p1." >&2; exit 1;;`)
	cfg, steps = Provision(ProvisionOptions{Email: "me@example.com", Project: "p1", PushBase: "https://new.example.com", PushSA: ""})
	newEndpoint := "https://new.example.com/webhooks/gmail/" + hash
	if !allOK(steps) || cfg.PushEndpoint != newEndpoint {
		t.Fatalf("cfg = %+v, steps:\n%s", cfg, stepsText(steps))
	}
	if calls = gcloudCalls(t, logFile); !has(calls, "pubsub subscriptions modify-push-config landline-gmail-push-"+hash+" --push-endpoint "+newEndpoint+" --push-auth-service-account "+sa+" --push-auth-token-audience "+newEndpoint+" --project p1") {
		t.Errorf("the existing subscription was not updated:\n  %s", strings.Join(calls, "\n  "))
	}

	// Pub/Sub delivers only to https.
	logFile = fakeGcloud(t, "")
	if _, steps = Provision(ProvisionOptions{Email: "me@example.com", Project: "p1", PushBase: "http://127.0.0.1:47600"}); allOK(steps) || !strings.Contains(steps[len(steps)-1].Fix, "landline ingress") {
		t.Fatalf("a non-https push address was accepted:\n%s", stepsText(steps))
	}
	if has(gcloudCalls(t, logFile), "subscriptions create") {
		t.Error("a subscription was created for a non-https address")
	}
}

func TestProvisionCreatesAProjectAndRetriesATakenID(t *testing.T) {
	// The first id is taken by someone else; the second create works.
	logFile := fakeGcloud(t, `  "projects describe landline "*|"projects describe landline-box "*) echo "ERROR: (gcloud.projects.describe) [owner@example.com] does not have permission to access projects instance [x] (or it may not exist)" >&2; exit 1;;
  "projects create"*) if [ ! -f "$DIR/once" ]; then touch "$DIR/once"; echo "ERROR: (gcloud.projects.create) Project creation failed. The project ID you specified is already in use by another project. Please try an alternative ID." >&2; exit 1; fi;;`)
	cfg, steps := Provision(ProvisionOptions{Email: "me@example.com", Project: "landline-box", CreateProject: true})
	if !allOK(steps) {
		t.Fatalf("steps:\n%s", stepsText(steps))
	}
	calls := gcloudCalls(t, logFile)
	var creates []string
	for _, l := range calls {
		if strings.HasPrefix(l, "projects create ") {
			creates = append(creates, l)
		}
	}
	if len(creates) != 2 || creates[0] != "projects create landline-box --name=Landline --quiet" {
		t.Fatalf("creates = %q", creates)
	}
	if !reProjectID.MatchString(cfg.Project) || !strings.HasPrefix(cfg.Project, "landline-box-") || creates[1] != "projects create "+cfg.Project+" --name=Landline --quiet" {
		t.Fatalf("project = %q, second create = %q", cfg.Project, creates[1])
	}
	if !has(calls, "pubsub topics create landline-gmail --project "+cfg.Project+" --quiet") {
		t.Errorf("later commands do not name the new project:\n  %s", strings.Join(calls, "\n  "))
	}

	// No id given: Landline picks one.
	logFile = fakeGcloud(t, "")
	cfg, steps = Provision(ProvisionOptions{Email: "me@example.com", CreateProject: true})
	if !allOK(steps) || !reProjectID.MatchString(cfg.Project) || !strings.HasPrefix(cfg.Project, "landline-") || !has(gcloudCalls(t, logFile), "projects create "+cfg.Project+" --name=Landline") {
		t.Fatalf("project = %q, steps:\n%s", cfg.Project, stepsText(steps))
	}

	// The project already exists and is the user's: it is used, not created again.
	logFile = fakeGcloud(t, "")
	cfg, steps = Provision(ProvisionOptions{Email: "me@example.com", Project: "landline-mine", CreateProject: true})
	if !allOK(steps) || cfg.Project != "landline-mine" || has(gcloudCalls(t, logFile), "projects create") {
		t.Fatalf("project = %q, steps:\n%s", cfg.Project, stepsText(steps))
	}

	// No project and no --create-project.
	fakeGcloud(t, "")
	if _, steps = Provision(ProvisionOptions{Email: "me@example.com"}); allOK(steps) || !strings.Contains(steps[len(steps)-1].Fix, "--create-project") {
		t.Fatalf("steps:\n%s", stepsText(steps))
	}
}

func TestProvisionMakesANewProjectWhenTheSavedOneBelongsToAnotherAccount(t *testing.T) {
	// Found live: a Workspace account made landline-old, the organization's policy blocked Gmail, and the user
	// signed gcloud in with a personal account. That account cannot open landline-old.
	logFile := fakeGcloud(t, `  "projects describe landline-old "*) echo "ERROR: (gcloud.projects.describe) [me@gmail.com] does not have permission to access projects instance [landline-old] (or it may not exist): The caller does not have permission." >&2; exit 1;;`)
	cfg, steps := Provision(ProvisionOptions{Email: "me@gmail.com", Project: "landline-old", OwnProject: true})
	if !allOK(steps) || cfg.Project == "landline-old" || !strings.HasPrefix(cfg.Project, "landline-") {
		t.Fatalf("project = %q, steps:\n%s", cfg.Project, stepsText(steps))
	}
	calls := gcloudCalls(t, logFile)
	if !has(calls, "projects create "+cfg.Project+" --name=Landline") || has(calls, "--project landline-old") {
		t.Fatalf("calls:\n  %s", strings.Join(calls, "\n  "))
	}

	// The saved project opens: it is used, and nothing is created.
	logFile = fakeGcloud(t, "")
	cfg, steps = Provision(ProvisionOptions{Email: "me@gmail.com", Project: "landline-old", OwnProject: true})
	if !allOK(steps) || cfg.Project != "landline-old" || has(gcloudCalls(t, logFile), "projects create") {
		t.Fatalf("project = %q, steps:\n%s", cfg.Project, stepsText(steps))
	}

	// Another error (no network) is not taken for "another account": no project is made.
	logFile = fakeGcloud(t, `  "projects describe landline-old "*) echo "ERROR: (gcloud.projects.describe) There was a problem connecting: Network is unreachable" >&2; exit 1;;`)
	_, _ = Provision(ProvisionOptions{Email: "me@gmail.com", Project: "landline-old", OwnProject: true})
	if has(gcloudCalls(t, logFile), "projects create") {
		t.Fatal("a network error made a new project")
	}

	// A project the user named is never replaced.
	logFile = fakeGcloud(t, `  "projects describe theirs "*) echo "ERROR: (gcloud.projects.describe) [me@gmail.com] does not have permission to access projects instance [theirs] (or it may not exist)" >&2; exit 1;;`)
	cfg, _ = Provision(ProvisionOptions{Email: "me@gmail.com", Project: "theirs"})
	if cfg.Project != "theirs" || has(gcloudCalls(t, logFile), "projects create") {
		t.Fatalf("project = %q", cfg.Project)
	}
}

func TestProvisionSaysWhenGcloudIsNotSignedIn(t *testing.T) {
	logFile := fakeGcloud(t, `  "auth list"*) exit 0;;`)
	cfg, steps := Provision(ProvisionOptions{Email: "me@example.com", Project: "p1"})
	last := steps[len(steps)-1]
	if last.OK || !strings.Contains(last.Fix, "gcloud auth login") || cfg.Subscription != "" {
		t.Fatalf("steps:\n%s", stepsText(steps))
	}
	if calls := gcloudCalls(t, logFile); len(calls) != 1 {
		t.Fatalf("commands ran without a sign-in: %q", calls)
	}

	// The sign-in is there but has expired: the first real command says so.
	logFile = fakeGcloud(t, `  "services enable"*) echo "ERROR: (gcloud.services.enable) There was a problem refreshing your current auth tokens: ('invalid_grant: Bad Request', {'error': 'invalid_grant'})" >&2; echo "Please run:" >&2; echo "  $ gcloud auth login" >&2; exit 1;;`)
	_, steps = Provision(ProvisionOptions{Email: "me@example.com", Project: "p1"})
	last = steps[len(steps)-1]
	if last.OK || !strings.Contains(last.Fix, "gcloud auth login") || !strings.Contains(last.Detail, "not signed in") {
		t.Fatalf("steps:\n%s", stepsText(steps))
	}
	if has(gcloudCalls(t, logFile), "topics create") {
		t.Error("setup went on after the sign-in error")
	}
}

func TestProvisionExplainsTheOrgPolicyBlock(t *testing.T) {
	logFile := fakeGcloud(t, `  *"topics add-iam-policy-binding"*) echo "ERROR: (gcloud.pubsub.topics.add-iam-policy-binding) FAILED_PRECONDITION: One or more users named in the policy do not belong to a permitted customer,  perhaps due to an organization policy." >&2; exit 1;;`)
	cfg, steps := Provision(ProvisionOptions{Email: "me@example.com", Project: "p1"})
	last := steps[len(steps)-1]
	if last.OK || !strings.Contains(last.Detail, "constraints/iam.allowedPolicyMemberDomains") || !strings.Contains(last.Detail, GmailPublisher) || !strings.Contains(last.Fix, "--create-project") {
		t.Fatalf("steps:\n%s", stepsText(steps))
	}
	if has(gcloudCalls(t, logFile), "subscriptions create") || cfg.Subscription != "" {
		t.Error("a subscription was made although Gmail cannot publish to the topic")
	}
}

func TestConsoleStepsNameTheBrandingURLs(t *testing.T) {
	text := stepsText(ConsoleSteps("p1"))
	for _, want := range []string{"Branding", "home page URL", "privacy policy URL", "Publish app", "Desktop app", "?project=p1"} {
		if !strings.Contains(text, want) {
			t.Errorf("console steps do not mention %q:\n%s", want, text)
		}
	}
}

// ---- mode switch, shared remove, running sources ----

func stepNamed(steps []Step, part string) *Step {
	for i := range steps {
		if strings.Contains(steps[i].Name, part) {
			return &steps[i]
		}
	}
	return nil
}

func indexOf(lines []string, want string) int {
	for i, l := range lines {
		if strings.Contains(l, want) {
			return i
		}
	}
	return -1
}

func TestModeSwitchDeletesOnlyThisMailboxsOldSubscription(t *testing.T) {
	hash, other := AccountHash("me@example.com"), AccountHash("second@example.com")
	// Pull to push: the pull subscription of this mailbox goes, after the push subscription exists.
	logFile := fakeGcloud(t, "")
	_, steps := Provision(ProvisionOptions{Email: "me@example.com", Project: "p1", PushBase: "https://home.example.ts.net"})
	if !allOK(steps) || stepNamed(steps, "removed the old pull subscription landline-gmail-pull-"+hash) == nil {
		t.Fatalf("steps:\n%s", stepsText(steps))
	}
	calls := gcloudCalls(t, logFile)
	del, made := indexOf(calls, "pubsub subscriptions delete landline-gmail-pull-"+hash+" --project p1 --quiet"), indexOf(calls, "subscriptions create landline-gmail-push-"+hash)
	if del < 0 || made < 0 || del < made {
		t.Fatalf("the old pull subscription must be deleted after the push subscription is created:\n  %s", strings.Join(calls, "\n  "))
	}
	onlyMine := func(calls []string) {
		t.Helper()
		n := 0
		for _, l := range calls {
			if strings.Contains(l, " delete ") {
				n++
				if !strings.Contains(l, "subscriptions delete landline-gmail-") || !strings.Contains(l, hash) {
					t.Errorf("deleted something that is not this mailbox's subscription: gcloud %s", l)
				}
			}
			if strings.Contains(l, other) || strings.Contains(l, "topics delete") {
				t.Errorf("touched another mailbox or the topic: gcloud %s", l)
			}
		}
		if n != 1 {
			t.Errorf("%d delete commands, want 1:\n  %s", n, strings.Join(calls, "\n  "))
		}
	}
	onlyMine(calls)

	// Push to pull: the reverse.
	logFile = fakeGcloud(t, "")
	_, steps = Provision(ProvisionOptions{Email: "me@example.com", Project: "p1"})
	if !allOK(steps) || stepNamed(steps, "removed the old push subscription landline-gmail-push-"+hash) == nil {
		t.Fatalf("steps:\n%s", stepsText(steps))
	}
	calls = gcloudCalls(t, logFile)
	del, made = indexOf(calls, "pubsub subscriptions delete landline-gmail-push-"+hash+" --project p1 --quiet"), indexOf(calls, "subscriptions create landline-gmail-pull-"+hash)
	if del < 0 || made < 0 || del < made {
		t.Fatalf("the old push subscription must be deleted after the pull subscription is created:\n  %s", strings.Join(calls, "\n  "))
	}
	onlyMine(calls)

	// The usual case: there is no old subscription. That is silent.
	fakeGcloud(t, `  *"subscriptions delete"*) echo "ERROR: (gcloud.pubsub.subscriptions.delete) NOT_FOUND: Resource not found (resource=x)." >&2; exit 1;;`)
	for _, base := range []string{"", "https://home.example.ts.net"} {
		_, steps = Provision(ProvisionOptions{Email: "me@example.com", Project: "p1", PushBase: base})
		if !allOK(steps) || stepNamed(steps, "old p") != nil {
			t.Fatalf("a missing old subscription must be silent (push base %q):\n%s", base, stepsText(steps))
		}
	}

	// A delete that fails for another reason is reported with the command to run, and setup still completes.
	fakeGcloud(t, `  *"subscriptions delete"*) echo "ERROR: (gcloud.pubsub.subscriptions.delete) PERMISSION_DENIED: User not authorized." >&2; exit 1;;`)
	cfg, steps := Provision(ProvisionOptions{Email: "me@example.com", Project: "p1", PushBase: "https://home.example.ts.net"})
	st := stepNamed(steps, "old pull subscription")
	if !allOK(steps) || cfg.PushEndpoint == "" || st == nil || !strings.Contains(st.Detail, "gcloud pubsub subscriptions delete landline-gmail-pull-"+hash+" --project p1") {
		t.Fatalf("cfg = %+v, steps:\n%s", cfg, stepsText(steps))
	}

	// A failed create never reaches the delete.
	logFile = fakeGcloud(t, `  *"subscriptions create"*) echo "ERROR: (gcloud.pubsub.subscriptions.create) PERMISSION_DENIED: User not authorized." >&2; exit 1;;`)
	if _, steps = Provision(ProvisionOptions{Email: "me@example.com", Project: "p1", PushBase: "https://home.example.ts.net"}); allOK(steps) {
		t.Fatalf("steps:\n%s", stepsText(steps))
	}
	if has(gcloudCalls(t, logFile), "subscriptions delete") {
		t.Error("the old subscription was deleted although the new one was not created")
	}
}

func TestClientJSON(t *testing.T) {
	id, secret, err := ClientJSON([]byte(`{"installed":{"client_id":"abc.apps.googleusercontent.com","client_secret":"s3"}}`))
	if err != nil || id != "abc.apps.googleusercontent.com" || secret != "s3" {
		t.Fatalf("id=%q secret set=%v err=%v", id, secret != "", err)
	}
	for _, bad := range []string{`not json`, `{"web":{"client_id":"x","client_secret":"y"}}`, `{"installed":{}}`, `{}`} {
		if _, _, err := ClientJSON([]byte(bad)); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
	// ClientFile is the same logic on a file.
	p := filepath.Join(t.TempDir(), "client.json")
	os.WriteFile(p, []byte(`{"installed":{"client_id":"file-id","client_secret":"s4"}}`), 0o600)
	if id, _, err := ClientFile(p); err != nil || id != "file-id" {
		t.Fatalf("ClientFile: id=%q err=%v", id, err)
	}
}

// jsonKV adds the JSON methods of the store to the test kv.
type jsonKV struct{ *kv }

func (k jsonKV) GetJSON(key string, out any) bool {
	v := k.Get(key)
	return v != "" && json.Unmarshal([]byte(v), out) == nil
}
func (k jsonKV) SetJSON(key string, v any) { b, _ := json.Marshal(v); k.Set(key, string(b)) }

func TestRemoveAccountStopsDeletesAndClears(t *testing.T) {
	r := newRig(t, "me@example.com")
	logFile := fakeGcloud(t, "")
	store := jsonKV{r.kv}
	SaveAccount(store, Config{Email: "second@example.com", Project: "p1"}, "2026-01-01T00:00:00Z")
	SaveAccount(store, r.cfg, "2026-01-01T00:00:00Z")
	SaveAccount(store, r.cfg, "2026-01-02T00:00:00Z") // again: the list holds the mailbox once
	if got := r.kv.Get("gmail.accounts"); got != `["second@example.com","me@example.com"]` {
		t.Fatalf("accounts = %s", got)
	}
	stop := make(chan struct{})
	defer close(stop)
	go r.src.Run(stop)
	waitFor(t, "the source runs", func() bool { return r.health()["state"] == "ok" && Running("me@example.com") == r.src })

	var deleted sync.Map
	sec := r.sec
	saved := map[string]bool{}
	sec.Delete = func(a string) { deleted.Store(a, true); saved[a] = true }
	steps := RemoveAccount(ctx10(t), store, sec, "me@example.com", "")
	if !allOK(steps) || stepNamed(steps, "stop the Gmail watch") == nil || stepNamed(steps, "removed from Landline") == nil {
		t.Fatalf("steps:\n%s", stepsText(steps))
	}
	if Running("me@example.com") != nil {
		t.Error("the source still runs")
	}
	if r.g.count("stop") != 1 {
		t.Errorf("users.stop calls = %d", r.g.count("stop"))
	}
	hash := AccountHash("me@example.com")
	b, _ := os.ReadFile(logFile) // Remove names the project first, which gcloudCalls does not expect
	calls := strings.Split(strings.TrimSpace(string(b)), "\n")
	for _, sub := range []string{"landline-gmail-pull-" + hash, "landline-gmail-push-" + hash} {
		if !has(calls, "--project p1 pubsub subscriptions delete "+sub+" --quiet") {
			t.Errorf("missing delete of %s:\n  %s", sub, strings.Join(calls, "\n  "))
		}
	}
	for _, l := range calls {
		if strings.Contains(l, "topics delete") || strings.Contains(l, AccountHash("second@example.com")) {
			t.Errorf("touched the topic or another mailbox: gcloud %s", l)
		}
	}
	for _, k := range []string{refreshKey("me@example.com"), secretKey("me@example.com")} {
		if _, ok := deleted.Load(k); !ok {
			t.Errorf("Keychain item %s was not deleted", k)
		}
	}
	for _, f := range kvFields {
		if v := r.kv.Get("gmail.me@example.com." + f); v != "" {
			t.Errorf("gmail.me@example.com.%s is still set", f)
		}
	}
	if got := r.kv.Get("gmail.accounts"); got != `["second@example.com"]` {
		t.Errorf("accounts = %s", got)
	}
	if r.kv.Get("gmail.second@example.com.config") == "" {
		t.Error("the other mailbox lost its settings")
	}
}

func TestANewSourceReplacesTheRunningOne(t *testing.T) {
	r := newRig(t, "me@example.com")
	stop := make(chan struct{})
	defer close(stop)
	ended := make(chan struct{})
	go func() { r.src.Run(stop); close(ended) }()
	waitFor(t, "the first source runs", func() bool { return Running("ME@example.com") == r.src })
	if RunningPush(AccountHash("me@example.com")) != nil {
		t.Error("a pull-mode source was found as a push mailbox")
	}
	// Setup ran again in push mode: the new source takes over and the old loop ends.
	push := *r.src
	push.Cfg.PushEndpoint, push.Cfg.PushSA = "https://home.example.ts.net/webhooks/gmail/"+AccountHash("me@example.com"), "sa@p1.iam.gserviceaccount.com"
	second := &Source{Cfg: push.Cfg, Sec: r.sec, Publish: r.pub.Publish, SetKV: r.kv.Set, GetKV: r.kv.Get}
	go second.Run(stop)
	waitFor(t, "the second source runs", func() bool { return RunningPush(AccountHash("me@example.com")) == second })
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the first source did not end")
	}
	if Running("me@example.com") != second {
		t.Error("the end of the first source removed the second one")
	}
	if !StopMailbox("me@example.com") || Running("me@example.com") != nil || StopMailbox("me@example.com") {
		t.Error("StopMailbox did not stop the running source exactly once")
	}
}

func TestThreadHasSentAndAttachmentAndHTMLParsing(t *testing.T) {
	r := newRig(t, "me@example.com")
	m1 := textMsg("m1", inbox, "a@example.org", "Hello", "hi")
	m1["threadId"] = "thr-1"
	m2 := textMsg("m2", []string{"SENT"}, "me@example.com", "Re: Hello", "reply")
	m2["threadId"] = "thr-1"
	m3 := textMsg("m3", inbox, "b@example.org", "Only inbound", "hi")
	m3["threadId"] = "thr-2"
	r.g.deliver(m1, false)
	r.g.deliver(m2, false)
	r.g.deliver(m3, false)

	got, err := ThreadHasSent(ctx10(t), r.cfg, r.sec, "thr-1", "m1")
	if err != nil || !got {
		t.Fatalf("ThreadHasSent(thr-1, exclude m1) = %v, %v; want true", got, err)
	}
	got, err = ThreadHasSent(ctx10(t), r.cfg, r.sec, "thr-1", "m2")
	if err != nil || got {
		t.Fatalf("ThreadHasSent(thr-1, exclude m2) = %v, %v; want false", got, err)
	}
	got, err = r.src.ThreadHasSent(ctx10(t), "thr-2", "m3")
	if err != nil || got {
		t.Fatalf("ThreadHasSent(thr-2) = %v, %v; want false", got, err)
	}

	// Attachment counting ignores inline images and calendar invites; HTML entities are unescaped.
	htmlData := base64.RawURLEncoding.EncodeToString([]byte("<p>AT&amp;T &lt;hello&gt; &#39;world&#39; &quot;ok&quot;</p>"))
	msg := &message{
		ID:       "m-html",
		ThreadID: "thr-html",
		LabelIDs: []string{"INBOX"},
		Payload: part{
			MimeType: "multipart/mixed",
			Headers:  []header{{Name: "Subject", Value: "Receipt"}, {Name: "Message-ID", Value: "<same@example.com>"}},
			Parts: []part{
				{MimeType: "text/html", Body: struct {
					Data         string
					AttachmentID string `json:"attachmentId"`
					Size         int
				}{Data: htmlData}},
				{MimeType: "image/png", Filename: "logo.png", Headers: []header{{Name: "Content-Disposition", Value: "inline; filename=logo.png"}}},
				{MimeType: "image/jpeg", Filename: "sig.jpg", Headers: []header{{Name: "Content-ID", Value: "<sig1>"}}},
				{MimeType: "text/calendar", Filename: "invite.ics"},
				{MimeType: "application/pdf", Filename: "invoice.pdf"},
			},
		},
	}
	ev1 := toEvent("a@example.com", msg)
	ev2 := toEvent("b@example.com", msg)
	if ev1.Idem == ev2.Idem || ev1.Idem != "a@example.com/m-html" || ev1.Meta["rfc_message_id"] != "<same@example.com>" {
		t.Errorf("cross-account idem: ev1=%q ev2=%q rfc=%q", ev1.Idem, ev2.Idem, ev1.Meta["rfc_message_id"])
	}
	if ev1.Conversation != "thr-html" {
		t.Errorf("conversation = %q, want thr-html", ev1.Conversation)
	}
	if ev1.Text != `AT&T <hello> 'world' "ok"` {
		t.Errorf("html unescape: %q", ev1.Text)
	}
	if ev1.Meta["attachments"] != "1" || ev1.Meta["inline_attachments"] != "2" || ev1.Meta["calendar"] != "1" {
		t.Errorf("attachments meta: %+v", ev1.Meta)
	}
}

func TestConcurrentTokenRefreshSerializedAndPoisonMessageIsolated(t *testing.T) {
	r := newRig(t, "me@example.com")
	// Clear cached token and race 8 goroutines calling AccessToken concurrently.
	tokMu.Lock()
	delete(tokens, r.cfg.ckey())
	tokMu.Unlock()
	r.g.mu.Lock()
	before := r.g.refreshes
	r.g.mu.Unlock()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := AccessToken(ctx10(t), r.cfg, r.sec)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("AccessToken: %v", err)
		}
	}
	r.g.mu.Lock()
	refreshes := r.g.refreshes - before
	r.g.mu.Unlock()
	if refreshes != 1 {
		t.Errorf("concurrent AccessToken caused %d refreshes, want 1", refreshes)
	}

	// Push mode health preserves "waiting for mail (push)" after Sync recovers from an error.
	r.src.Cfg.PushEndpoint = "https://home.example.ts.net/webhooks/gmail/" + AccountHash("me@example.com")
	r.kv.Set(kvKey(r.cfg.Email, "history_id"), "100")
	r.kv.Set(kvKey(r.cfg.Email, "health"), healthJSON("error", "boom", "", "push", ""))
	if err := r.src.Sync(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if d := r.health()["detail"]; d != "waiting for mail (push)" {
		t.Errorf("push sync health detail = %q, want waiting for mail (push)", d)
	}

	// Poison-pill single-message fetch failure is isolated after maxMsgFetchFailures retries.
	oldMax := maxMsgFetchFailures
	maxMsgFetchFailures = 2
	defer func() { maxMsgFetchFailures = oldMax }()
	r.g.deliver(textMsg("poison", inbox, "a@example.org", "bad", "x"), false)
	r.g.deliver(textMsg("good", inbox, "a@example.org", "good", "x"), false)
	r.g.failNext("msg:poison", backendError)
	r.g.failNext("msg:poison", backendError)
	if err := r.src.Sync(ctx10(t)); err == nil {
		t.Fatal("first failure on poison should return error for retry")
	}
	if err := r.src.Sync(ctx10(t)); err != nil {
		t.Fatalf("second failure on poison should skip poison and publish good: %v", err)
	}
	if r.pub.ids() != "good" {
		t.Errorf("published = %q, want good", r.pub.ids())
	}
}

// Found live: a Workspace Organization Administrator who is Owner of the Landline project still cannot set an
// organization policy. The failed step must give the one command that fixes it, and never run it.
func TestProvisionOrgPolicyDeniedGivesTheGrantCommand(t *testing.T) {
	old := provisionWait
	provisionWait = time.Millisecond
	t.Cleanup(func() { provisionWait = old })
	common := `  *"topics add-iam-policy-binding"*) echo "ERROR: (gcloud.pubsub.topics.add-iam-policy-binding) FAILED_PRECONDITION: One or more users named in the policy do not belong to a permitted customer,  perhaps due to an organization policy." >&2; exit 1;;
  "projects describe"*"parent.type"*) echo "organization	123456789012"; exit 0;;
  "org-policies describe"*) echo "ERROR: (gcloud.org-policies.describe) NOT_FOUND: A Policy of constraint constraints/iam.managed.allowedPolicyMembers does not exist." >&2; exit 1;;
  "org-policies set-policy"*) echo "ERROR: (gcloud.org-policies.set-policy) [owner@example.com] does not have permission to access projects instance [p1] (or it may not exist): Permission 'orgpolicy.policies.create' denied on resource '//cloudresourcemanager.googleapis.com/projects/p1' (or it may not exist)." >&2; exit 1;;
`
	grant := "gcloud organizations add-iam-policy-binding 123456789012 --member=user:owner@example.com --role=roles/orgpolicy.policyAdmin"
	for _, c := range []struct {
		name, roles, want string
	}{
		{"org admin", "roles/resourcemanager.organizationAdmin\nroles/billing.admin", "Give it to yourself: " + grant},
		{"no admin role", "", "Ask an organization administrator to run: " + grant},
	} {
		t.Run(c.name, func(t *testing.T) {
			logFile := fakeGcloud(t, common+`  "organizations get-iam-policy"*) printf '`+strings.ReplaceAll(c.roles, "\n", `\n`)+`\n'; exit 0;;
`)
			cfg, steps := Provision(ProvisionOptions{Email: "me@example.com", Project: "p1", OwnProject: true})
			st := stepNamed(steps, "organization policy, this project only")
			if st == nil || st.OK || !strings.Contains(st.Fix, c.want) || !strings.Contains(st.Fix, "continues with project p1") || !strings.Contains(st.Fix, "personal Google account") {
				t.Fatalf("steps:\n%s", stepsText(steps))
			}
			calls := gcloudCalls(t, logFile)
			if has(calls, "organizations add-iam-policy-binding") {
				t.Error("Landline granted an organization role by itself")
			}
			if has(calls, "org-policies reset") || has(calls, "subscriptions create") || cfg.Subscription != "" {
				t.Errorf("setup went on after the denied policy:\n  %s", strings.Join(calls, "\n  "))
			}
		})
	}

	// Another org-policies failure (the API is still off) keeps the general fix.
	fakeGcloud(t, `  "org-policies set-policy"*) echo "ERROR: (gcloud.org-policies.set-policy) PERMISSION_DENIED: Organization Policy API has not been used in project p1 before or it is disabled." >&2; exit 1;;
`+common)
	_, steps := Provision(ProvisionOptions{Email: "me@example.com", Project: "p1", OwnProject: true})
	if st := stepNamed(steps, "organization policy, this project only"); st == nil || st.OK || strings.Contains(st.Fix, "add-iam-policy-binding") {
		t.Fatalf("steps:\n%s", stepsText(steps))
	}
}
