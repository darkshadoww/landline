package api

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/delty/landline/internal/core"
	"github.com/delty/landline/internal/ingress"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

// Landline is its own OAuth 2.1 authorization server. There is no account with anyone else.
// What the agent clients need was measured with the probe: dynamic registration and
// client ID metadata documents, PKCE S256 with public clients, the `resource` parameter, both metadata paths,
// and a consent step that works in a popup and in a full-page redirect.
// Consent is a native dialog on the Mac, so a person who only has the URL cannot approve anything.

const (
	accessTTL  = time.Hour
	refreshTTL = 90 * 24 * time.Hour
)

func isLoopback(host string) bool {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	h = strings.ToLower(h)
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func normalizePort(host, scheme string) string {
	_, p, err := net.SplitHostPort(host)
	if err == nil && p != "" {
		return p
	}
	switch strings.ToLower(scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

// allowedOrigin enforces same-origin for browser requests.
// When an Origin header is present, it must match r.Host (host and port).
// On local loopback requests, localhost:<port>, 127.0.0.1:<port>, and [::1]:<port>
// are interchangeable ONLY when they share the exact same port as r.Host.
func allowedOrigin(origin, reqHost string, remote bool) bool {
	ou, err := url.Parse(origin)
	if err != nil || ou == nil || ou.Host == "" {
		return false
	}
	scheme := strings.ToLower(ou.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	if strings.EqualFold(ou.Host, reqHost) {
		return true
	}
	if !remote && isLoopback(ou.Host) && isLoopback(reqHost) {
		op := normalizePort(ou.Host, scheme)
		rp := normalizePort(reqHost, "http")
		return op != "" && op == rp
	}
	return false
}

// validRedirectURI requires https, or http on loopback, with a non-empty host and no fragment.
func validRedirectURI(raw string) bool {
	pu, err := url.Parse(raw)
	if err != nil || pu.Host == "" || pu.Fragment != "" {
		return false
	}
	return pu.Scheme == "https" || (pu.Scheme == "http" && isLoopback(pu.Host))
}

// publicHost is the host name of the configured tunnel, "" when Landline is local-only.
func (s *Server) publicHost() string {
	u, err := url.Parse(s.S.Get("ingress.url"))
	if err != nil {
		return ""
	}
	return u.Host
}

func (s *Server) hasForwardingHeaders(r *http.Request) bool {
	for _, h := range []string{"X-Forwarded-For", "Cf-Connecting-Ip", "Cf-Ray", "Ngrok-Trace-Id", "Tailscale-Funnel-Request", "X-Forwarded-Host"} {
		if r.Header.Get(h) != "" {
			return true
		}
	}
	return false
}

// proxySecretState checks Landline-Proxy-Secret against ingress.proxy_secret in constant time.
// present is true when both a proxy secret is configured and the request supplied the header;
// matched is true iff the header carried the exact configured secret.
func (s *Server) proxySecretState(r *http.Request) (present, matched bool) {
	ps := s.S.Get("ingress.proxy_secret")
	if ps == "" {
		return false, false
	}
	vals := r.Header.Values(proxyHeader)
	if len(vals) == 0 {
		return false, false
	}
	ok := len(vals) == 1 && subtle.ConstantTimeCompare([]byte(vals[0]), []byte(ps)) == 1
	return true, ok
}

func (s *Server) base(r *http.Request) string {
	if isLoopback(r.Host) {
		if pub := s.S.Get("ingress.url"); pub != "" && s.remote(r) {
			present, matched := s.proxySecretState(r)
			if !present || matched || s.hasForwardingHeaders(r) || !isLoopback(r.RemoteAddr) {
				return pub // a proxy rewrote Host: metadata must still name the public address
			}
		}
		return "http://" + r.Host
	}
	return "https://" + r.Host
}

// proxyHeader is the header a hand-made reverse proxy adds, so Landline can tell its requests from local ones.
const proxyHeader = "Landline-Proxy-Secret"

// remote reports whether a request came from outside this Mac: through a tunnel, a proxy or another machine.
// A proxy that rewrites Host to loopback and adds no forwarding header looks local. For that case the user
// sets ingress.proxy_secret and makes the proxy send it in the Landline-Proxy-Secret header.
func (s *Server) remote(r *http.Request) bool {
	if !isLoopback(r.Host) || !isLoopback(r.RemoteAddr) {
		return true
	}
	if s.hasForwardingHeaders(r) {
		return true
	}
	// Compare in constant time. Even with a wrong value it is never trusted as a local program.
	if present, matched := s.proxySecretState(r); present {
		_ = matched
		return true
	}
	return false
}

// rateWindow is a small fixed-window counter for requests that carry no valid token.
type rateWindow struct {
	mu    sync.Mutex
	start time.Time
	n     int
}

func (w *rateWindow) allow(max int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if time.Since(w.start) > time.Minute {
		w.start, w.n = time.Now(), 0
	}
	w.n++
	return w.n <= max
}

// retryAfter is the number of seconds until the window starts again, 1 at least.
func (w *rateWindow) retryAfter() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return max(int((time.Minute-time.Since(w.start)).Seconds())+1, 1)
}

// gmailHookPerMinute is the limit of the Gmail webhook's own bucket.
const gmailHookPerMinute = 600

// guard is the outer layer for every request. From outside, only the agent paths exist.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rem := s.remote(r)
		if !isLoopback(r.Host) && !strings.EqualFold(r.Host, s.publicHost()) {
			fail(w, 421, "unknown host name", "use the address shown by: landline ingress")
			return
		}
		if o := r.Header.Get("Origin"); o != "" {
			if !allowedOrigin(o, r.Host, rem) {
				fail(w, 403, "cross-origin requests are not allowed", "")
				return
			}
		}
		if rem {
			p := r.URL.Path
			voiceRemote := strings.HasPrefix(p, "/v1/voice/") && p != "/v1/voice/pair/start" && p != "/v1/voice/open-xcode" && !strings.HasPrefix(p, "/v1/voice/devices/")
			open := p == "/mcp" || p == "/healthz" || p == "/skill.md" || p == "/v1/events" || p == "/v1/batches/wait" || p == "/v1/signal-token" || strings.HasPrefix(p, "/v1/tools/") ||
				strings.HasPrefix(p, "/oauth/") || strings.HasPrefix(p, "/.well-known/") || strings.HasPrefix(p, "/webhooks/gmail/") || voiceRemote
			if !open {
				http.NotFound(w, r)
				return
			}
			if s.S.Get("paused") == "1" {
				fail(w, 503, "Landline is paused by its owner", "")
				return
			}
			if present, matched := s.proxySecretState(r); present && !matched {
				s.S.Log("warn", "http", "proxy secret mismatch", map[string]any{"path": p})
			}
			if strings.HasPrefix(p, "/webhooks/gmail/") {
				// Pub/Sub sends one request for each mailbox change, with Google's token and never a Landline token.
				// These requests have their own bucket: a burst of mail must not use up the shared one, and a flood
				// of other tokenless requests must not make Pub/Sub wait. The handler checks Google's token.
				if hook := &s.gmailExt().hook; !hook.allow(gmailHookPerMinute) {
					w.Header().Set("Retry-After", fmt.Sprint(hook.retryAfter()))
					fail(w, 429, "too many Gmail notifications", "Pub/Sub sends them again by itself")
					return
				}
			} else {
				c := s.resolveCaller(r)
				r = withCaller(r, c)
				if c == nil && !s.unauth.allow(120) {
					fail(w, 429, "too many requests without a token", "wait a minute")
					return
				}
				if c != nil && c.admin { // the admin token never works from outside
					fail(w, 403, "the admin token is for this Mac only", "")
					return
				}
			}
		}
		if !rem {
			c := s.resolveCaller(r)
			r = withCaller(r, c)
			next.ServeHTTP(w, r)
			return
		}
		// Access log for requests from outside: metadata only, never a body, a token or a query string.
		sw := &statusWriter{ResponseWriter: w, code: 200}
		next.ServeHTTP(sw, r)
		who := "-"
		if c := s.who(r); c != nil && c.agent != nil {
			who = c.agent.ID
		} else if a := s.signalAgent(r); a != nil {
			who = a.ID + " (signal)"
		}
		s.S.Log(map[bool]string{true: "warn", false: "info"}[sw.code >= 400], "http", r.Method+" "+r.URL.Path, map[string]any{"status": sw.code, "agent": who, "ua": r.UserAgent()})
	})
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(c int) { w.code = c; w.ResponseWriter.WriteHeader(c) }

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("response writer does not support hijacking")
	}
	return h.Hijack()
}

func (s *Server) oauthRoutes(mux *http.ServeMux) {
	meta := func(w http.ResponseWriter, r *http.Request) {
		b := s.base(r)
		writeJSON(w, 200, map[string]any{"issuer": b, "authorization_endpoint": b + "/oauth/authorize", "token_endpoint": b + "/oauth/token",
			"registration_endpoint": b + "/oauth/register", "device_authorization_endpoint": b + "/oauth/device",
			"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token", "urn:ietf:params:oauth:grant-type:device_code"},
			"code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none", "client_secret_post"},
			"scopes_supported": strings.Fields(core.ReadScopes + " " + ScopeEmailNotify + " " + core.SendScopes), "client_id_metadata_document_supported": true,
			"subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"none"}})
	}
	res := func(w http.ResponseWriter, r *http.Request) {
		b := s.base(r)
		writeJSON(w, 200, map[string]any{"resource": b + "/mcp", "authorization_servers": []string{b}, "bearer_methods_supported": []string{"header"},
			"scopes_supported": strings.Fields(core.ReadScopes + " " + ScopeEmailNotify + " " + core.SendScopes), "resource_name": "Landline"})
	}
	for _, p := range []string{"/.well-known/oauth-authorization-server", "/.well-known/oauth-authorization-server/mcp", "/.well-known/openid-configuration", "/.well-known/openid-configuration/mcp"} {
		mux.HandleFunc(p, meta)
	}
	mux.HandleFunc("/.well-known/oauth-protected-resource", res)
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", res)
	mux.HandleFunc("/oauth/register", s.oauthRegister)
	mux.HandleFunc("/oauth/authorize", s.oauthAuthorize)
	mux.HandleFunc("/oauth/pending", s.oauthPending)
	mux.HandleFunc("/oauth/token", s.oauthToken)
	mux.HandleFunc("/oauth/device", s.oauthDevice)
}

func randomToken(prefix string) string {
	b := make([]byte, 32)
	rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

func oauthErr(w http.ResponseWriter, code int, e, desc string) {
	writeJSON(w, code, map[string]any{"error": e, "error_description": desc})
}

func (s *Server) oauthRegister(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name         string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if r.Method != http.MethodPost || json.Unmarshal(b, &in) != nil || len(in.RedirectURIs) == 0 {
		oauthErr(w, 400, "invalid_client_metadata", "send client_name and redirect_uris")
		return
	}
	for _, u := range in.RedirectURIs {
		if !validRedirectURI(u) {
			oauthErr(w, 400, "invalid_redirect_uri", "redirect URIs must be https, or http on loopback, with no fragment")
			return
		}
	}
	c := store.OAuthClient{ID: randomToken("client_")[:31], Name: cleanName(firstNonEmpty(in.Name, "Unnamed agent")), RedirectURIs: in.RedirectURIs}
	s.S.SaveClient(c)
	s.S.Log("info", "oauth", "client registered", map[string]any{"client": c.ID, "name": c.Name})
	writeJSON(w, 201, map[string]any{"client_id": c.ID, "client_name": c.Name, "redirect_uris": c.RedirectURIs, "token_endpoint_auth_method": "none",
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}})
}

// client resolves a registered client or fetches a client ID metadata document (an https URL as the client id).
func (s *Server) client(id string) (*store.OAuthClient, error) {
	if c := s.S.Client(id); c != nil && !strings.HasPrefix(id, "https://") {
		return c, nil
	}
	u, err := url.Parse(id)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("unknown client")
	}
	req, _ := http.NewRequest("GET", id, nil)
	resp, err := metadataClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot fetch the client metadata document")
	}
	defer resp.Body.Close()
	var doc struct {
		ID           string   `json:"client_id"`
		Name         string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != 200 || json.Unmarshal(b, &doc) != nil || doc.ID != id || len(doc.RedirectURIs) == 0 {
		return nil, fmt.Errorf("the client metadata document is not valid")
	}
	for _, ru := range doc.RedirectURIs {
		if !validRedirectURI(ru) {
			return nil, fmt.Errorf("the client metadata document has an invalid redirect_uri")
		}
	}
	c := store.OAuthClient{ID: id, Name: cleanName(firstNonEmpty(doc.Name, u.Host)), RedirectURIs: doc.RedirectURIs}
	s.S.SaveClient(c)
	return &c, nil
}

// publicIP reports whether an address is safe to fetch from: not this Mac, not the home network, not the
// tailnet (100.64.0.0/10), not link-local, not a metadata service.
func publicIP(ip net.IP) bool {
	_, cgnat, _ := net.ParseCIDR("100.64.0.0/10")
	_, nat64, _ := net.ParseCIDR("64:ff9b::/96")
	return !(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() ||
		ip.IsUnspecified() || cgnat.Contains(ip) || nat64.Contains(ip))
}

// metadataClient fetches client ID metadata documents. The address is checked when the connection is made,
// so a DNS answer that changes between check and use cannot redirect it. Redirects are refused.
var metadataClient = &http.Client{
	Timeout:       5 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return fmt.Errorf("redirects are not followed") },
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{Timeout: 4 * time.Second, Control: func(network, address string, _ syscall.RawConn) error {
			host, port, _ := net.SplitHostPort(address)
			ip := net.ParseIP(host)
			if ip == nil || !publicIP(ip) || port != "443" {
				return fmt.Errorf("address %s is not allowed", address)
			}
			return nil
		}}).DialContext,
		TLSHandshakeTimeout: 4 * time.Second, ResponseHeaderTimeout: 4 * time.Second, DisableKeepAlives: true,
	},
}

// cleanName makes a client-supplied name safe to show in a dialog: one line, printable, short.
func cleanName(n string) string {
	n = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 || r == '\u2028' || r == '\u2029' ||
			(r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069') {
			return ' '
		}
		return r
	}, n)
	n = strings.Join(strings.Fields(n), " ")
	if len([]rune(n)) > 60 {
		n = string([]rune(n)[:60])
	}
	if n == "" {
		n = "Unnamed agent"
	}
	return n
}

// Pending requests. At most maxPending wait for the user at one time, each address may start a few a minute,
// and old ones are evicted, so nobody outside can stack dialogs on the Mac or block real requests.
const (
	maxPending          = 3
	maxConsentPerIP     = 4
	maxConsentGlobalMin = 12
)

func (s *Server) sweepPending() (waiting int) {
	s.pending.Range(func(k, v any) bool {
		p := v.(*pendingAuth)
		p.mu.Lock()
		old := time.Since(p.created) > 6*time.Minute
		if p.status == "pending" && !old {
			waiting++
		}
		p.mu.Unlock()
		if old {
			s.pending.Delete(k)
		}
		return true
	})
	return
}

func (s *Server) clientIP(r *http.Request) string {
	var ing ingress.Config
	s.S.GetJSON("ingress.config", &ing)
	if ing.Provider == "cloudflare" || ing.Provider == "cloudflare-quick" {
		if v := strings.TrimSpace(r.Header.Get("Cf-Connecting-Ip")); v != "" {
			return v
		}
	}
	present, matched := s.proxySecretState(r)
	if !present || matched {
		if v := r.Header.Get("X-Forwarded-For"); v != "" {
			parts := strings.Split(v, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				if hop := strings.TrimSpace(parts[i]); hop != "" {
					return hop
				}
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// mayAsk reports whether this caller may open one more consent dialog now.
func (s *Server) mayAsk(r *http.Request) (bool, string) {
	if s.S.Get("paused") == "1" {
		return false, "Landline is paused by its owner"
	}
	ip := s.clientIP(r)
	s.consentMu.Lock()
	defer s.consentMu.Unlock()
	if s.consentHits == nil {
		s.consentHits = map[string][]time.Time{}
	}
	now := time.Now()
	globalRecent := s.consentAll[:0]
	for _, t := range s.consentAll {
		if now.Sub(t) < time.Minute {
			globalRecent = append(globalRecent, t)
		}
	}
	s.consentAll = globalRecent
	if len(s.consentAll) >= maxConsentGlobalMin {
		return false, "too many connection requests; wait a minute"
	}
	recent := []time.Time{}
	for _, t := range s.consentHits[ip] {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	if len(recent) >= maxConsentPerIP {
		s.consentHits[ip] = recent
		return false, "too many connection requests from this address; wait a minute"
	}
	if s.sweepPending() >= maxPending {
		return false, "other connection requests are waiting on the Mac; try again in a few minutes"
	}
	s.consentHits[ip] = append(recent, now)
	s.consentAll = append(s.consentAll, now)
	if len(s.consentHits) > 5000 {
		s.consentHits = map[string][]time.Time{ip: s.consentHits[ip]}
	}
	return true, ""
}

type pendingAuth struct {
	mu                                   sync.Mutex
	client                               *store.OAuthClient
	redirect, state, challenge, resource string
	scopes, userCode, deviceCode         string
	requested                            string // the scope parameter as the client sent it
	status                               string // pending | approved | denied
	consumed                             bool   // device_code already exchanged for tokens
	code, agentID, family                string
	created                              time.Time
}

// grantable is what a client asked for and Landline supports. grantFor picks the defaults when it asked for nothing.
func grantable(requested string) string {
	all := core.ReadScopes + " " + ScopeEmailNotify + " " + core.SendScopes
	if strings.TrimSpace(requested) == "" {
		return core.ReadScopes
	}
	out := []string{}
	for _, sc := range strings.Fields(requested) {
		if core.HasScope(all, sc) {
			out = append(out, sc)
		}
	}
	if len(out) == 0 {
		return core.ReadScopes
	}
	return strings.Join(out, " ")
}

func readOnly(scopes string) string {
	out := []string{}
	for _, sc := range strings.Fields(scopes) {
		if !strings.HasSuffix(sc, ":send") {
			out = append(out, sc)
		}
	}
	return strings.Join(out, " ")
}

func describeScopes(scopes string) string {
	names := map[string]string{"messages": "texts (iMessage, SMS)", "whatsapp": "WhatsApp", "contacts": "contacts", "calls": "call history", "email": "email", "events": "new-event notices"}
	read, send := []string{}, []string{}
	for _, sc := range strings.Fields(scopes) {
		parts := strings.SplitN(sc, ":", 2)
		if len(parts) != 2 {
			continue
		}
		if parts[1] == "send" {
			send = append(send, names[parts[0]])
		} else if parts[1] == "notify" {
			read = append(read, "notices of new email (no text)")
		} else {
			read = append(read, names[parts[0]])
		}
	}
	out := "Read: " + strings.Join(read, ", ") + "."
	if len(send) > 0 {
		out += "\nSend as you: " + strings.Join(send, ", ") + "."
	}
	return out
}

func agentKind(c *store.OAuthClient) string {
	n := strings.ToLower(c.Name + " " + c.ID)
	for _, k := range [][2]string{{"chatgpt", "chatgpt"}, {"openai", "chatgpt"}, {"claude", "claude"}, {"anthropic", "claude"}, {"gemini", "gemini"}, {"google", "gemini"}, {"grok", "grok"}, {"x.ai", "grok"}, {"muse", "muse"}, {"meta", "muse"}} {
		if strings.Contains(n, k[0]) {
			return k[1]
		}
	}
	return "agent"
}

// decide shows the native consent dialog and records the result. On approval it creates or updates the agent.
func (s *Server) decide(p *pendingAuth) {
	kind := agentKind(p.client)
	// "Allow" gives what the agent asked for. "Read only" gives the defaults for this kind of agent: no sends,
	// and no email text for an agent that has its own Gmail connector. The user widens it later with the toggles.
	text := fmt.Sprintf("%s wants to connect to your Landline.\n\n%s\n\nApprove only if you started this just now.", p.client.Name, describeScopes(p.scopes))
	buttons, ro := []string{"Deny", "Allow"}, readOnlyGrant(kind, p.requested)
	if !sameScopes(ro, p.scopes) {
		buttons = []string{"Deny", "Read only", "Allow"}
		text += "\n\n\"Read only\" gives less. " + describeScopes(ro)
	}
	if p.userCode != "" {
		text += "\n\nCode shown by the agent: " + p.userCode
	}
	choice := osx.Dialog("Landline: connect an agent", text, buttons, 3*time.Minute)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.status != "pending" {
		// Cancelled or revoked while the dialog was open: never re-create a deleted agent.
		return
	}
	switch choice {
	case "Allow":
	case "Read only":
		p.scopes = ro
	default:
		p.status = "denied"
		s.S.Log("warn", "oauth", "consent denied or timed out", map[string]any{"client": p.client.Name})
		return
	}
	p.family = randomToken("fam_") // every token from this approval shares it, so a leak revokes them together
	s.agentIDMu.Lock()
	id := kind
	for i := 2; ; i++ { // one agent per client; a second ChatGPT workspace becomes chatgpt-2
		a := s.S.Agent(id)
		if a == nil || a.Config["client_id"] == p.client.ID {
			break
		}
		id = fmt.Sprintf("%s-%d", kind, i)
	}
	ag := store.Agent{ID: id, Kind: "cloud", Name: p.client.Name, Scopes: p.scopes, Config: map[string]string{"client_id": p.client.ID, "product": kind}}
	if old := s.S.Agent(id); old != nil {
		ag.Config = old.Config
		s.S.SaveAgent(ag, "")
	} else {
		s.S.SaveAgent(ag, store.Hash(randomToken("unused_"))) // OAuth agents have no static token
	}
	s.agentIDMu.Unlock()
	p.agentID, p.status = id, "approved"
	if p.deviceCode == "" {
		p.code = randomToken("code_")
		s.S.PutTokenIfFamilyActive(p.code, "code", id, p.client.ID, p.family, p.scopes, p.redirect, p.resource, p.challenge, time.Now().Add(5*time.Minute))
	}
	s.S.Log("info", "oauth", "agent approved on the Mac", map[string]any{"agent": id, "client": p.client.Name, "scopes": p.scopes})
}

func (s *Server) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page := func(code int, title, msg string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(code)
		fmt.Fprintf(w, consentPage, html.EscapeString(title), html.EscapeString(title), html.EscapeString(msg), "")
	}
	c, err := s.client(q.Get("client_id"))
	if err != nil {
		page(400, "Cannot connect", "Landline does not know this agent: "+err.Error())
		return
	}
	redirect, ok := q.Get("redirect_uri"), false
	for _, u := range c.RedirectURIs {
		ok = ok || u == redirect
	}
	if !ok || !validRedirectURI(redirect) {
		page(400, "Cannot connect", "The return address does not match what this agent registered.")
		return
	}
	back := func(params url.Values) {
		u, err := url.Parse(redirect)
		if err != nil || !validRedirectURI(redirect) {
			page(400, "Cannot connect", "The return address is not valid.")
			return
		}
		qq := u.Query()
		for k, v := range params {
			qq.Set(k, v[0])
		}
		if st := q.Get("state"); st != "" {
			qq.Set("state", st)
		}
		u.RawQuery = qq.Encode()
		http.Redirect(w, r, u.String(), http.StatusFound)
	}
	if q.Get("response_type") != "code" || q.Get("code_challenge") == "" || !strings.EqualFold(firstNonEmpty(q.Get("code_challenge_method"), "S256"), "S256") {
		back(url.Values{"error": {"invalid_request"}, "error_description": {"response_type=code and PKCE S256 are required"}})
		return
	}
	if ok, why := s.mayAsk(r); !ok {
		page(429, "Try again later", why)
		return
	}
	id := randomToken("req_")
	p := &pendingAuth{client: c, redirect: redirect, state: q.Get("state"), challenge: q.Get("code_challenge"), resource: q.Get("resource"),
		scopes: grantFor(agentKind(c), q.Get("scope")), requested: q.Get("scope"), status: "pending", created: time.Now()}
	s.pending.Store(id, p)
	go s.decide(p)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY") // the consent page is never shown inside another site
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	fmt.Fprintf(w, consentPage, "Approve on your Mac", "Approve on your Mac",
		html.EscapeString(c.Name)+" asked to connect. A Landline prompt is open on your Mac. This page continues by itself.", `<script>
const id=`+fmt.Sprintf("%q", id)+`;
async function poll(){try{const r=await fetch('/oauth/pending?id='+id,{cache:'no-store'});const j=await r.json();
if(j.redirect&&/^https?:\/\//i.test(j.redirect)){location.replace(j.redirect);return}
if(j.status==='denied'||j.status==='gone'){document.querySelector('h1').textContent='Not approved';document.querySelector('p').textContent='The request was denied or it timed out. Close this window and try again.';return}}catch(e){}
setTimeout(poll,1000)}poll();</script>`)
}

func (s *Server) oauthPending(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	v, ok := s.pending.Load(id)
	if !ok {
		writeJSON(w, 200, map[string]any{"status": "gone"})
		return
	}
	p := v.(*pendingAuth)
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]any{"status": p.status}
	if p.status != "pending" || time.Since(p.created) > 5*time.Minute {
		s.pending.Delete(id)
		if u, err := url.Parse(p.redirect); err == nil && validRedirectURI(p.redirect) {
			qq := u.Query()
			if p.status == "approved" {
				qq.Set("code", p.code)
			} else {
				qq.Set("error", "access_denied")
			}
			if p.state != "" {
				qq.Set("state", p.state)
			}
			u.RawQuery = qq.Encode()
			out["redirect"] = u.String()
		}
	}
	writeJSON(w, 200, out)
}

func (s *Server) issue(w http.ResponseWriter, agentID, clientID, scopes, family string) {
	access, refresh := randomToken("lla_"), randomToken("llr_")
	okAccess := s.S.PutTokenIfFamilyActive(access, "access", agentID, clientID, family, scopes, "", "", "", time.Now().Add(accessTTL))
	okRefresh := okAccess && s.S.PutTokenIfFamilyActive(refresh, "refresh", agentID, clientID, family, scopes, "", "", "", time.Now().Add(refreshTTL))
	if !okRefresh { // the grant was revoked while this request was in flight
		if family != "" {
			s.S.RevokeFamily(family)
		}
		oauthErr(w, 400, "invalid_grant", "this grant was revoked")
		return
	}
	writeJSON(w, 200, map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": int(accessTTL.Seconds()), "refresh_token": refresh, "scope": scopes})
}

func (s *Server) oauthToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		oauthErr(w, 405, "invalid_request", "use POST")
		return
	}
	r.Form = params(w, r)
	if s.S.Get("paused") == "1" { // the kill switch also stops new and refreshed tokens
		oauthErr(w, 503, "temporarily_unavailable", "Landline is paused by its owner")
		return
	}
	switch r.Form.Get("grant_type") {
	case "authorization_code":
		t := s.S.TakeToken(r.Form.Get("code"), "code")
		if t == nil {
			oauthErr(w, 400, "invalid_grant", "the code is unknown, used or expired")
			return
		}
		var d map[string]string
		json.Unmarshal([]byte(t.Data), &d)
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(d["challenge"])) != 1 {
			oauthErr(w, 400, "invalid_grant", "PKCE verification failed")
			return
		}
		if cid := r.Form.Get("client_id"); cid != "" && cid != t.ClientID {
			oauthErr(w, 400, "invalid_grant", "the code belongs to another client")
			return
		}
		if ru := r.Form.Get("redirect_uri"); ru != "" && ru != d["redirect"] {
			oauthErr(w, 400, "invalid_grant", "redirect_uri does not match")
			return
		}
		if res := r.Form.Get("resource"); res != "" && d["resource"] != "" && strings.TrimSuffix(res, "/") != strings.TrimSuffix(d["resource"], "/") {
			oauthErr(w, 400, "invalid_target", "resource does not match the authorization request")
			return
		}
		if s.S.Agent(t.AgentID) == nil {
			oauthErr(w, 400, "invalid_grant", "this agent was removed")
			return
		}
		s.issue(w, t.AgentID, t.ClientID, t.Scopes, t.Family)
	case "refresh_token":
		rt := r.Form.Get("refresh_token")
		t := s.S.TakeToken(rt, "refresh") // rotation: each refresh token works once
		if t == nil {
			if family, reused := s.S.ReusedRefresh(rt); reused { // a second use means the token leaked: end the whole grant
				s.S.RevokeFamily(family)
				s.S.Log("error", "oauth", "a used refresh token was presented again; the grant was revoked", nil)
			}
			oauthErr(w, 400, "invalid_grant", "the refresh token is unknown, used, expired or revoked")
			return
		}
		a := s.S.Agent(t.AgentID)
		if a == nil {
			oauthErr(w, 400, "invalid_grant", "this agent was removed")
			return
		}
		if cid := r.Form.Get("client_id"); cid != "" && cid != t.ClientID {
			s.S.RevokeFamily(t.Family)
			oauthErr(w, 400, "invalid_grant", "the refresh token belongs to another client")
			return
		}
		// Never wider than this token was, and never wider than the agent is now.
		s.issue(w, t.AgentID, t.ClientID, store.Intersect(t.Scopes, a.Scopes), t.Family)
	case "urn:ietf:params:oauth:grant-type:device_code":
		dc := r.Form.Get("device_code")
		key := "dev:" + store.Hash(dc)
		v, ok := s.pending.Load(key)
		if !ok {
			oauthErr(w, 400, "expired_token", "start again")
			return
		}
		p := v.(*pendingAuth)
		p.mu.Lock()
		status, agent, scopes, family, consumed, expired := p.status, p.agentID, p.scopes, p.family, p.consumed, time.Since(p.created) > 5*time.Minute
		var clientID string
		if p.client != nil {
			clientID = p.client.ID
		}
		if status == "approved" && !consumed {
			p.consumed = true
		}
		p.mu.Unlock()
		switch {
		case status == "approved" && !consumed:
			s.pending.Delete(key)
			if s.S.Agent(agent) == nil {
				oauthErr(w, 400, "invalid_grant", "this agent was removed")
				return
			}
			s.issue(w, agent, clientID, scopes, family)
		case consumed:
			s.pending.Delete(key)
			oauthErr(w, 400, "expired_token", "this device code was already used")
		case status == "denied":
			s.pending.Delete(key)
			oauthErr(w, 400, "access_denied", "the user did not approve on the Mac")
		case expired:
			s.pending.Delete(key)
			oauthErr(w, 400, "expired_token", "start again")
		default:
			oauthErr(w, 400, "authorization_pending", "waiting for the user to approve on the Mac")
		}
	default:
		oauthErr(w, 400, "unsupported_grant_type", "")
	}
}

// oauthDevice is the pairing flow for agents that can call HTTP but cannot open a browser for the user
// (Muse in its VM, a script, a CLI). The agent shows a short code; the same code appears in the Mac dialog.
func (s *Server) oauthDevice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		oauthErr(w, 405, "invalid_request", "use POST")
		return
	}
	form := params(w, r)
	in := map[string]string{"client_name": form.Get("client_name"), "scope": form.Get("scope")}
	if strings.TrimSpace(in["client_name"]) == "" || len(in["client_name"]) > 200 {
		oauthErr(w, 400, "invalid_request", "send client_name (your product name, 60 characters at most)")
		return
	}
	name := cleanName(in["client_name"])
	if ok, why := s.mayAsk(r); !ok {
		oauthErr(w, 429, "slow_down", why)
		return
	}
	dc := randomToken("dev_")
	raw := make([]byte, 4)
	rand.Read(raw)
	code := strings.ToUpper(hex.EncodeToString(raw))
	code = code[:4] + "-" + code[4:]
	// Each pairing is its own client. Two devices that both say "Muse" never share an agent or its send policy.
	c := store.OAuthClient{ID: randomToken("device_")[:30], Name: name}
	p := &pendingAuth{client: &c, scopes: grantFor(agentKind(&c), in["scope"]), requested: in["scope"], status: "pending", created: time.Now(), userCode: code, deviceCode: dc}
	s.pending.Store("dev:"+store.Hash(dc), p)
	go s.decide(p)
	writeJSON(w, 200, map[string]any{"device_code": dc, "user_code": code, "verification_uri": s.base(r) + "/skill.md", "interval": 3, "expires_in": 300,
		"message": "Tell the user: approve the Landline prompt on your Mac. It shows the code " + code + "."})
}

const consentPage = `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s · Landline</title>
<style>:root{color-scheme:light dark}body{font:16px/1.5 ui-serif,Georgia,serif;margin:0;min-height:100vh;display:grid;place-items:center;background:#f4efe6;color:#1d1a16}
@media(prefers-color-scheme:dark){body{background:#16130f;color:#ece5d8}}main{max-width:26rem;padding:2rem}h1{font-size:1.6rem;margin:0 0 .6rem}
p{font-family:ui-sans-serif,system-ui,sans-serif;font-size:.95rem;opacity:.85}.lamp{width:.7rem;height:.7rem;border-radius:50%%;background:#d98a1f;display:inline-block;margin-right:.5rem;animation:b 1.4s infinite}
@keyframes b{50%%{opacity:.25}}</style></head><body><main><h1><span class="lamp"></span>%s</h1><p>%s</p></main>%s</body></html>`

// params reads request parameters from a form body or a JSON body, whatever the Content-Type header says.
// Real clients differ: Muse's VM posted JSON with Python's default form header, and its first token polls failed.
func params(w http.ResponseWriter, r *http.Request) url.Values {
	out := url.Values{}
	b, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if t := strings.TrimSpace(string(b)); strings.HasPrefix(t, "{") {
		m := map[string]any{}
		json.Unmarshal([]byte(t), &m)
		for k, v := range m {
			if sv, ok := v.(string); ok {
				out.Set(k, sv)
			}
		}
	} else if q, err := url.ParseQuery(t); err == nil {
		out = q
	}
	return out
}
