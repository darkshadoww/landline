package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/delty/landline/internal/core"
	"github.com/delty/landline/internal/store"
)

// ---- default scopes ----

// ScopeEmailNotify lets an agent get notices of new email (sender, subject, time, bucket, meta) without the
// text and without the email tools. It is for agents that read mail with their own Gmail connector.
const ScopeEmailNotify = "email:notify"

// nativeGmail lists the products that have their own Gmail connector. Landline's email tools are off for
// them until the user turns them on.
// The two inbox threads that Landline runs itself (codex, claude-code) are not in the list: Landline starts
// them with its own tools only, so they have no other mail tool and read mail through Landline.
var nativeGmail = map[string]bool{"chatgpt": true, "claude": true, "gemini": true, "gemini-cli": true,
	"antigravity": true, "claude-desktop": true}

// defaultScopes is the one place that says what a newly connected agent may do. A product with its own
// Gmail connector gets the read scopes with email:notify in place of email:read. Every other product
// (muse, openclaw, hermes, webhook, local, unknown) can read mail only through Landline and gets email:read.
func defaultScopes(product string) string {
	if !nativeGmail[strings.ToLower(strings.TrimSpace(product))] {
		return core.ReadScopes
	}
	out := []string{}
	for _, sc := range strings.Fields(core.ReadScopes) {
		if sc == "email:read" {
			sc = ScopeEmailNotify
		}
		out = append(out, sc)
	}
	return strings.Join(out, " ")
}

// productOf names the product behind a local agent: the product in its config, else its kind, else its id
// without a number suffix ("gemini-cli-2" is gemini-cli).
func productOf(kind, id string, cfg map[string]string) string {
	if p := cfg["product"]; p != "" {
		return p
	}
	if kind != "" && kind != "local" {
		return kind
	}
	if i := strings.LastIndex(id, "-"); i > 0 && strings.Trim(id[i+1:], "0123456789") == "" {
		id = id[:i]
	}
	return id
}

// notifyOnly reports whether an agent gets email notices and may not read the text.
func notifyOnly(scopes string) bool {
	return core.HasScope(scopes, ScopeEmailNotify) && !core.HasScope(scopes, "email:read")
}

// canReadText reports whether an agent may read the content of a source. For email this is email:read
// only, whatever core.CanRead accepts for a wake.
func canReadText(scopes, source string) bool {
	if source == "email" {
		return core.HasScope(scopes, "email:read")
	}
	return core.CanRead(scopes, source)
}

// grantFor is what the "Allow" button of the consent dialog gives: the defaults of the product when the
// client asked for nothing, else what it asked for and Landline supports.
func grantFor(product, requested string) string {
	if strings.TrimSpace(requested) == "" {
		return defaultScopes(product)
	}
	return grantable(requested)
}

// readOnlyGrant is what the "Read only" button gives: the defaults of the product, and never more than the
// client asked for. A request for email:read is enough to get email:notify.
func readOnlyGrant(product, requested string) string {
	def := defaultScopes(product)
	if strings.TrimSpace(requested) == "" {
		return def
	}
	out := []string{}
	for _, sc := range strings.Fields(def) {
		if core.HasScope(requested, sc) || (sc == ScopeEmailNotify && core.HasScope(requested, "email:read")) {
			out = append(out, sc)
		}
	}
	if len(out) == 0 {
		return def
	}
	return strings.Join(out, " ")
}

func sameScopes(a, b string) bool {
	x, y := strings.Fields(a), strings.Fields(b)
	sort.Strings(x)
	sort.Strings(y)
	return strings.Join(x, " ") == strings.Join(y, " ")
}

// ---- permission toggles ----
//
//	GET  /v1/agents/<id>/permissions
//	POST /v1/agents/<id>/permissions   any subset of the same shape
//
// The dashboard and the CLI share this endpoint. It speaks in toggles, never in scope strings:
//
//	{"sources": {"messages": {"read","send"}, "whatsapp": {"read","send"}, "email": {"notify","read","send"},
//	             "contacts": {"read","write"}, "calls": {"read"}},
//	 "sensitive": {"confirm_before_send": bool}}

// permToggles maps each toggle to its scope.
var permToggles = map[string]map[string]string{
	"messages": {"read": "messages:read", "send": "messages:send"},
	"whatsapp": {"read": "whatsapp:read", "send": "whatsapp:send"},
	"email":    {"notify": ScopeEmailNotify, "read": "email:read", "send": "email:send"},
	"contacts": {"read": "contacts:read", "write": "contacts:write"},
	"calls":    {"read": "calls:read"},
}

var sendChannels = []string{"messages", "whatsapp", "email"}

// permState is the toggles of one agent as the user sees them. A send toggle is on only when the agent
// holds the scope and its send policy is not off: a scope with the policy off sends nothing.
func (s *Server) permState(a *store.Agent) (sources map[string]map[string]bool, sensitive map[string]any) {
	policy := firstNonEmpty(a.Config["send"], "off")
	sources = map[string]map[string]bool{}
	for src, toggles := range permToggles {
		sources[src] = map[string]bool{}
		for name, scope := range toggles {
			on := core.HasScope(a.Scopes, scope)
			switch {
			case name == "send":
				on = on && policy != "off"
			case scope == ScopeEmailNotify: // an agent that reads mail also gets the notices
				on = on || core.HasScope(a.Scopes, "email:read")
			}
			sources[src][name] = on
		}
	}
	sensitive = map[string]any{"confirm_before_send": policy != "allow"}
	return
}

func (s *Server) permView(a *store.Agent) map[string]any {
	sources, sensitive := s.permState(a)
	return map[string]any{"agent": a.ID, "sources": sources, "sensitive": sensitive}
}

func (s *Server) agentPermissions(w http.ResponseWriter, r *http.Request, a *store.Agent) {
	if r.Method == http.MethodGet {
		writeJSON(w, 200, s.permView(a))
		return
	}
	if r.Method != http.MethodPost {
		fail(w, 405, "use GET or POST", "")
		return
	}
	var in struct {
		Sources   map[string]map[string]*bool `json:"sources"`
		Sensitive struct {
			Confirm *bool `json:"confirm_before_send"`
		} `json:"sensitive"`
		IUnderstand bool `json:"i_understand"`
	}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		fail(w, 400, "the body is not a permissions object", `send for example {"sources":{"email":{"read":true}},"sensitive":{"confirm_before_send":true}}; toggles are true or false, never scope names`)
		return
	}
	state, sensitive := s.permState(a)
	for src, toggles := range in.Sources {
		for name, v := range toggles {
			if _, known := permToggles[src][name]; !known {
				fail(w, 400, "unknown toggle "+src+"."+name, "sources: messages (read, send), whatsapp (read, send), email (notify, read, send), contacts (read, write), calls (read)")
				return
			}
			if v == nil {
				continue
			}
			state[src][name] = *v
		}
	}
	if e := in.Sources["email"]; e != nil && e["read"] != nil && *e["read"] && e["notify"] == nil {
		state["email"]["notify"] = true // reading mail includes the notices
	}
	anySend := false
	for _, ch := range sendChannels {
		if _, touched := in.Sources[ch]; touched && state[ch]["send"] && !state[ch]["read"] {
			fail(w, 400, "sending by "+ch+" needs "+ch+" read", "turn "+ch+".read on in the same request, or turn "+ch+".send off")
			return
		}
		anySend = anySend || state[ch]["send"]
	}
	if in.Sources["email"] != nil && state["email"]["read"] && !state["email"]["notify"] {
		fail(w, 400, "an agent that reads email also gets the email notices", "turn email.read off too, or leave email.notify on")
		return
	}
	policy := firstNonEmpty(a.Config["send"], "off")
	confirm := sensitive["confirm_before_send"].(bool)
	if c := in.Sensitive.Confirm; c != nil && *c != confirm {
		switch {
		case !*c && !anySend:
			fail(w, 400, "no send toggle is on, so there is no send to confirm", "turn a send toggle on in the same request")
			return
		case !*c && !in.IUnderstand:
			fail(w, 400, "without the confirmation this agent sends as you with no prompt on the Mac", `send "i_understand": true in the same request to accept that`)
			return
		}
		confirm = *c
	}
	switch {
	case !anySend:
		policy = "off"
	case confirm:
		policy = "confirm"
	default:
		policy = "allow"
	}
	// Write the toggles back as scopes. Scopes that no toggle stands for (events:read, events:publish) stay.
	set := map[string]bool{}
	for _, sc := range strings.Fields(a.Scopes) {
		set[sc] = true
	}
	for src, toggles := range permToggles {
		for name, scope := range toggles {
			set[scope] = state[src][name]
		}
	}
	if set["email:read"] { // email:read stands for the notices too; keep the stored scopes as they were made
		set[ScopeEmailNotify] = core.HasScope(a.Scopes, ScopeEmailNotify) || !core.HasScope(a.Scopes, "email:read")
	}
	list, added := []string{}, []string{}
	for sc, on := range set {
		if on {
			list = append(list, sc)
			if !core.HasScope(a.Scopes, sc) {
				added = append(added, sc)
			}
		}
	}
	sort.Strings(list)
	sort.Strings(added)
	a.Scopes = strings.Join(list, " ")
	if a.Config == nil {
		a.Config = map[string]string{}
	}
	a.Config["send"] = policy
	s.S.SaveAgent(*a, "")
	s.widenTokens(a.ID, added)
	s.S.Log("info", "setup", "agent permissions changed", map[string]any{"agent": a.ID, "send": policy, "added": added})
	out := s.permView(s.S.Agent(a.ID))
	out["ok"] = true
	writeJSON(w, 200, out)
}

// widenTokens adds scopes the user just turned on to the OAuth tokens of an agent. A token never carries
// more than it was issued with, so without this step a cloud agent would need a new consent for a toggle
// the user set on the Mac. Turning a toggle off needs no step: a token is cut to the agent's scopes on each use.
func (s *Server) widenTokens(agentID string, added []string) {
	if len(added) == 0 {
		return
	}
	rows, err := s.S.DB.Query("SELECT hash, scopes FROM oauth_tokens WHERE agent_id=? AND kind IN ('access','refresh')", agentID)
	if err != nil {
		return
	}
	tokens := map[string]string{}
	for rows.Next() {
		var hash, scopes string
		rows.Scan(&hash, &scopes)
		tokens[hash] = scopes
	}
	rows.Close() // the store has one connection: read all rows, close, then write
	for hash, scopes := range tokens {
		for _, sc := range added {
			if !core.HasScope(scopes, sc) {
				scopes = strings.TrimSpace(scopes + " " + sc)
			}
		}
		s.S.DB.Exec("UPDATE oauth_tokens SET scopes=? WHERE hash=?", scopes, hash)
	}
}
