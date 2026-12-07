package gate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

// Decision models answer typed questions about one input and return a probability for each answer, not text.
// They are made for this job: one call is some hundredths of a cent, and an output costs nothing.
// Landline asks one question for each batch: send it to the agent, or skip it. The prompts are the same
// presets that the text models get.
//
// The three providers share one request form (TypeSafe's "System One" API). Only the address, the key header
// and the name of the input field are different.
type decisionProvider struct {
	Label   string
	Model   string  // the default model
	Price   float64 // US dollars for one million input tokens; output is free
	KeyURL  string  // where the user makes an API key
	KeyHint string
	Account bool // needs an account id next to the key
}

// DecisionProviders are the decision models a user can choose, by provider id.
var DecisionProviders = map[string]decisionProvider{
	"jev":        {Label: "Jev (TypeSafe)", Model: "jev-1.14.0", Price: 0.042, KeyURL: "https://typesafe.ai", KeyHint: "TypeSafe API key"},
	"gemini":     {Label: "Gemini Decisions (Google)", Model: "gemini-decision-1", Price: 0.10, KeyURL: "https://aistudio.google.com/apikey", KeyHint: "Gemini API key"},
	"cloudflare": {Label: "Clef (Cloudflare Workers AI)", Model: "clef", Price: 0.24, KeyURL: "https://dash.cloudflare.com/profile/api-tokens", KeyHint: "Cloudflare API token with Workers AI access", Account: true},
}

// DecisionOrder is the order in which a user reads the providers.
var DecisionOrder = []string{"jev", "gemini", "cloudflare"}

// IsDecision reports whether the provider is a decision model.
func IsDecision(provider string) bool { _, ok := DecisionProviders[provider]; return ok }

// A batch goes to the agent when the model gives "send" this probability or more.
// Both messages and email default to 0.30 so borderline or ambiguous items err on the side of routing
// instead of being missed. Auto-archive in 3-state mode requires high confidence (0.70) so uncertain mail
// stays visible in the inbox.
const (
	DefaultWakeAt      = 0.30
	DefaultEmailWakeAt = 0.30
	DefaultArchiveAt   = 0.70
	maxDecisionBytes   = 120000 // a larger request is not sent: the agent looks at the batch itself
)

// Endpoints of the providers. Variables so that a test points them at a local server.
var (
	JevURL        = "https://api.typesafe.ai/v1/systemone"
	GeminiURL     = "https://generativelanguage.googleapis.com/v1beta/decisions"
	CloudflareURL = "https://api.cloudflare.com/client/v4/accounts/%s/ai/run/@cf/cloudflare/%s"
)

type stateAttachment struct {
	Filename string `json:"filename,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
}

type stateMessage struct {
	Direction         string            `json:"direction"` // incoming | outgoing
	Kind              string            `json:"kind,omitempty"`
	At                string            `json:"at"`
	Account           string            `json:"account,omitempty"`
	From              string            `json:"from,omitempty"`
	FromAddress       string            `json:"from_address,omitempty"`
	To                string            `json:"to,omitempty"`
	Cc                string            `json:"cc,omitempty"`
	ReplyTo           string            `json:"reply_to,omitempty"`
	Subject           string            `json:"subject,omitempty"`
	Text              string            `json:"text"`
	Bucket            string            `json:"category,omitempty"`
	InContacts        *bool             `json:"in_contacts,omitempty"`
	Service           string            `json:"service,omitempty"`
	Group             bool              `json:"group,omitempty"`
	GroupName         string            `json:"group_name,omitempty"`
	GroupSize         int               `json:"group_size,omitempty"`
	MentionsMe        bool              `json:"mentions_me,omitempty"`
	ReplyToMe         bool              `json:"reply_to_me,omitempty"`
	HasMedia          bool              `json:"has_media,omitempty"`
	Junk              bool              `json:"junk,omitempty"`
	Location          string            `json:"location,omitempty"`
	ListUnsubscribe   bool              `json:"list_unsubscribe,omitempty"`
	Precedence        string            `json:"precedence,omitempty"`
	AutoSubmitted     bool              `json:"auto_submitted,omitempty"`
	Labels            string            `json:"labels,omitempty"`
	Attachments       []stateAttachment `json:"attachments,omitempty"`
	AttachmentCount   int               `json:"attachment_count,omitempty"`
	InlineAttachments int               `json:"inline_attachments,omitempty"`
	Calendar          bool              `json:"calendar,omitempty"`
	ICSMethod         string            `json:"ics_method,omitempty"`
	ICSSummary        string            `json:"ics_summary,omitempty"`
	ICSStart          string            `json:"ics_start,omitempty"`
	ICSOrganizer      string            `json:"ics_organizer,omitempty"`
}

func formatSender(e store.Event) string {
	if e.Source == "email" && e.ActorName != "" && e.Actor != "" && !strings.EqualFold(e.ActorName, e.Actor) {
		return e.ActorName + " <" + e.Actor + ">"
	}
	return firstNonEmpty(e.ActorName, e.Actor)
}

func parseAttachmentsMeta(e store.Event) []stateAttachment {
	if raw := e.Meta["attachment_list"]; raw != "" {
		var list []stateAttachment
		if json.Unmarshal([]byte(raw), &list) == nil && len(list) > 0 {
			return list
		}
	}
	if fn := e.Meta["attachment_name"]; fn != "" {
		return []stateAttachment{{Filename: fn, MimeType: e.Meta["attachment_mime"]}}
	}
	return nil
}

func stateOf(events []store.Event, clip int) []stateMessage {
	out := []stateMessage{}
	for _, e := range events {
		dir := "incoming"
		if e.Kind == "sent" || e.Bucket == "echo" {
			dir = "outgoing"
		}
		m := stateMessage{
			Direction:       dir,
			Kind:            e.Kind,
			At:              e.At,
			Account:         e.Meta["account"],
			From:            formatSender(e),
			FromAddress:     e.Actor,
			To:              e.Meta["to"],
			Cc:              e.Meta["cc"],
			ReplyTo:         e.Meta["reply_to"],
			Subject:         e.Subject,
			Text:            store.Clip(e.Text, clip),
			Bucket:          e.Bucket,
			Service:         e.Meta["service"],
			Group:           e.Meta["group"] == "1" || e.Bucket == "groups",
			GroupName:       e.Meta["chat_name"],
			MentionsMe:      e.Meta["mentions_me"] == "1",
			ReplyToMe:       e.Meta["reply_to_me"] == "1",
			HasMedia:        e.Meta["has_media"] == "1",
			Junk:            e.Meta["junk"] == "1",
			Location:        e.Meta["location"],
			ListUnsubscribe: e.Meta["list_unsubscribe"] == "1",
			Precedence:      e.Meta["precedence"],
			AutoSubmitted:   e.Meta["auto_submitted"] == "1",
			Labels:          e.Meta["labels"],
			Attachments:     parseAttachmentsMeta(e),
			Calendar:        e.Meta["calendar"] == "1",
			ICSMethod:       e.Meta["ics_method"],
			ICSSummary:      e.Meta["ics_summary"],
			ICSStart:        e.Meta["ics_start"],
			ICSOrganizer:    e.Meta["ics_organizer"],
		}
		if n, _ := strconv.Atoi(e.Meta["members"]); n > 0 {
			m.GroupSize = n
		}
		if e.Source != "email" && dir == "incoming" && e.Bucket != "" {
			inContacts := e.Bucket != "strangers"
			m.InContacts = &inContacts
		}
		if n, _ := strconv.Atoi(e.Meta["attachments"]); n > 0 {
			m.AttachmentCount = n
		}
		if n, _ := strconv.Atoi(e.Meta["inline_attachments"]); n > 0 {
			m.InlineAttachments = n
		}
		out = append(out, m)
	}
	return out
}

func decisionState(events, previous []store.Event) map[string]any {
	source, account := "", ""
	isGroup := false
	groupName := ""
	groupSize := 0
	if len(events) > 0 {
		source = events[0].Source
		account = events[0].Meta["account"]
		for _, e := range events {
			if e.Meta["group"] == "1" || e.Bucket == "groups" {
				isGroup = true
			}
			if groupName == "" && e.Meta["chat_name"] != "" {
				groupName = e.Meta["chat_name"]
			}
			if groupSize == 0 {
				if n, _ := strconv.Atoi(e.Meta["members"]); n > 0 {
					groupSize = n
				}
			}
		}
	}
	bodyClip, prevClip := 2000, 1000
	if isEmail(events) {
		bodyClip, prevClip = 20000, 2000
	}
	state := map[string]any{"source": source, "new_messages": stateOf(events, bodyClip)}
	if account != "" {
		state["account"] = account
	}
	if !isEmail(events) {
		state["group"] = isGroup
		if groupName != "" {
			state["group_name"] = groupName
		}
		if groupSize > 0 {
			state["group_size"] = groupSize
		}
	}
	if len(previous) > 0 {
		state["previous_context"] = stateOf(previous, prevClip)
		if !isEmail(events) {
			for _, p := range previous {
				if p.Kind == "sent" || p.Bucket == "echo" {
					state["recent_outgoing_in_chat"] = true
					break
				}
			}
		}
	}
	return state
}

// instructions is a preset without its last line, which tells a text model how to write its answer.
func instructions(prompt string) string {
	lines := strings.Split(strings.TrimSpace(prompt), "\n")
	for len(lines) > 0 && strings.HasPrefix(strings.TrimSpace(lines[len(lines)-1]), "Reply on one line") {
		lines = lines[:len(lines)-1]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// askDecision makes one request to a decision model and turns its probability into the line that parse
// reads: SEND, SKIP, or (in 3-state mail mode) ARCHIVE, then the probability as the reason.
func askDecision(ctx context.Context, cfg Config, system string, events, previous []store.Event, threeState bool) (out string, sent bool, tokens int, err error) {
	key, kerr := osx.GetSecret("gate:key")
	if kerr != nil || key == "" {
		return "", false, 0, fmt.Errorf("the API key of the decision model is missing from the Keychain")
	}
	state := decisionState(events, previous)
	criteria := map[string]string{
		"send": "The prompt rules lead to SEND, or it is not clear.",
		"skip": "The prompt rules lead to SKIP.",
	}
	if threeState {
		criteria = map[string]string{
			"send":    "The prompt rules lead to SEND, or it is not clear.",
			"skip":    "The prompt rules lead to SKIP (do not wake the agent, keep in inbox).",
			"archive": "The prompt rules lead to ARCHIVE (do not wake the agent, safe to archive).",
		}
	}
	questions := map[string]any{"send": map[string]any{"type": "choice", "instructions": instructions(system), "criteria": criteria}}
	body := map[string]any{"model": model(cfg), "questions": questions}
	url, headers := JevURL, map[string]string{"Authorization": "Bearer " + key}
	switch cfg.Provider {
	case "gemini":
		js, _ := json.Marshal(state)
		body["input"] = []any{map[string]any{"type": "text", "text": string(js)}}
		url, headers = GeminiURL, map[string]string{"x-goog-api-key": key}
	case "cloudflare":
		if strings.TrimSpace(cfg.Account) == "" {
			return "", false, 0, fmt.Errorf("the Cloudflare account id is missing")
		}
		body["state"] = state
		url = fmt.Sprintf(CloudflareURL, strings.TrimSpace(cfg.Account), model(cfg))
	default:
		body["state"] = state
	}
	if raw, _ := json.Marshal(body); len(raw) > maxDecisionBytes {
		return "SEND the batch is too large for the decision model", false, 0, nil
	}
	type answers map[string]struct {
		Probabilities map[string]float64 `json:"probabilities"`
	}
	var res struct {
		Answers answers `json:"answers"`
		Usage   struct {
			InputTokens      int `json:"input_tokens"`
			TotalInputTokens int `json:"total_input_tokens"`
		} `json:"usage"`
		Result *struct { // Cloudflare puts the same answer inside "result"
			Answers answers `json:"answers"`
			Usage   struct {
				InputTokens      int `json:"input_tokens"`
				TotalInputTokens int `json:"total_input_tokens"`
			} `json:"usage"`
		} `json:"result"`
	}
	if err = post(ctx, url, headers, body, &res); err != nil {
		return "", true, 0, scrub(err, key)
	}
	ans := res.Answers
	tokens = res.Usage.InputTokens
	if tokens == 0 {
		tokens = res.Usage.TotalInputTokens
	}
	if res.Result != nil && len(ans) == 0 {
		ans = res.Result.Answers
		tokens = res.Result.Usage.InputTokens
		if tokens == 0 {
			tokens = res.Result.Usage.TotalInputTokens
		}
	}
	sendP, ok := ans["send"].Probabilities["send"]
	if !ok || sendP < 0 || sendP > 1 {
		return "", true, tokens, fmt.Errorf("the decision model gave no probability for send")
	}
	sendAt := cfg.WakeAt
	if sendAt <= 0 || sendAt >= 1 {
		if isEmail(events) {
			sendAt = DefaultEmailWakeAt
		} else {
			sendAt = DefaultWakeAt
		}
	}
	if threeState {
		archiveP := ans["send"].Probabilities["archive"]
		skipP := ans["send"].Probabilities["skip"]
		reason := fmt.Sprintf("%s: send %.2f, archive %.2f", model(cfg), sendP, archiveP)
		if sendP >= sendAt {
			return "SEND " + reason, true, tokens, nil
		}
		if archiveP >= DefaultArchiveAt && archiveP > skipP {
			return "ARCHIVE " + reason, true, tokens, nil
		}
		return "SKIP " + reason, true, tokens, nil
	}
	reason := fmt.Sprintf("%s: send %.2f", model(cfg), sendP)
	if sendP >= sendAt {
		return "SEND " + reason, true, tokens, nil
	}
	return "SKIP " + reason, true, tokens, nil
}

// ---- the user's own prompts ----

// PresetPath is the file that holds the user's own text for one preset. An empty or missing file means the
// built-in preset applies.
func PresetPath(name string) string { return filepath.Join(store.Home(), "GATE-"+name+".md") }

func ownPreset(name string) (string, bool) {
	b, err := os.ReadFile(PresetPath(name))
	if err != nil || strings.TrimSpace(string(b)) == "" || strings.TrimSpace(string(b)) == strings.TrimSpace(DefaultBody(name)) {
		return "", false
	}
	return string(b), true
}

// SetPreset saves the user's rules for a prompt. An empty text, or Landline's own text, removes the file.
func SetPreset(name, text string) error {
	if _, ok := presets[name]; !ok {
		return fmt.Errorf("unknown prompt %q", name)
	}
	if strings.TrimSpace(text) == "" || strings.TrimSpace(text) == strings.TrimSpace(DefaultBody(name)) {
		err := os.Remove(PresetPath(name))
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return os.WriteFile(PresetPath(name), []byte(strings.TrimRight(text, "\n")+"\n"), 0o600)
}

// PromptView is one prompt as the dashboard shows it.
type PromptView struct {
	Name     string    `json:"name"`
	Label    string    `json:"label"`
	Text     string    `json:"text"`     // the user's part: the rules
	Custom   bool      `json:"custom"`   // the user changed it
	Sections []Section `json:"sections"` // the lists a rule can be in
	Rules    []Rule    `json:"rules"`    // Landline's catalog of rules, each with its default list
	Intro    string    `json:"intro"`    // what Landline puts before the rules
	Outro    string    `json:"outro"`    // and after them
	Path     string    `json:"path"`
}

var presetLabels = map[string]string{PresetMessages: "Texts and calls", PresetEmailPersonal: "Personal mail", PresetEmailWork: "Work mail"}

// Prompts lists the prompts with the user's changes (using 3-state mail intro/outro).
func Prompts() []PromptView {
	return PromptsFor(Config{Archive: map[string]bool{PresetEmailPersonal: true, PresetEmailWork: true}})
}

// PromptsFor lists the prompts with the intro/outro that actually apply for cfg (2-state mail when auto-archive is off).
func PromptsFor(cfg Config) []PromptView {
	out := []PromptView{}
	for _, name := range PresetNames {
		p := presets[name]
		intro, outro := p.intro, p.outro
		if (name == PresetEmailPersonal || name == PresetEmailWork) && !cfg.Archive[name] {
			kind := "personal"
			if name == PresetEmailWork {
				kind = "work"
			}
			intro, outro = fmt.Sprintf(mailIntro2, kind), mailOutro2
		}
		v := PromptView{Name: name, Label: presetLabels[name], Text: DefaultBody(name), Sections: p.sections, Rules: p.rules, Intro: intro, Outro: outro, Path: PresetPath(name)}
		if own, ok := ownPreset(name); ok {
			v.Text, v.Custom = own, true
		}
		out = append(out, v)
	}
	return out
}
