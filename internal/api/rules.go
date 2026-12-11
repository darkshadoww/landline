package api

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/delty/landline/internal/store"
)

// The user's rules (INSTRUCTIONS.md) say what the user wants. The skill says how an agent works. Nothing in
// the skill chooses how far an agent goes: that choice is the mode, and the mode is a part of the rules.

// Modes are the three ways an inbox agent can work. Each is a short list of rules under the heading
// "## Mode: <name>", which the user can change like every other line of the file.
var Modes = []struct{ ID, Label, Summary, Block string }{
	{"none", "Notify only", "Summarizes important messages. Never drafts or sends externally.",
		`## Mode: Notify only
- Summarize what arrived and why it matters. Keep it short.
- Never draft, send, pay, book, or delete external messages or actions.
- Applies to external inbox actions only; internal cross-agent messaging (agent_send), thread routing (thread_send/thread_create), and triage labels (email_label) remain allowed.
- Overrides proactive external-action rules in other instruction files.`},
	{"assist", "Assist", "Drafts replies and plans for you.",
		`## Mode: Assist
- Prepare a draft or next-step plan where I do that work.
- Never send, pay, book, or delete external messages or actions. I do the last step.
- Applies to external inbox actions only; internal cross-agent messaging (agent_send), thread routing (thread_send/thread_create), and triage labels (email_label) remain allowed.
- Overrides proactive external-action rules in other instruction files.`},
	{"act", "Act automatically", "Handles next steps within the permissions you grant on the Agents tab.",
		`## Mode: Act automatically
- Complete the next step within the permissions granted on the Agents tab.
- Follow my other instruction files for accounts, tools, style, and limits.
- Ask first only when a fact is missing or an irreversible step is unclear.
- Report what you did and what stays open.`},
}

// RuleSections and RuleCatalog are empty: which messages reach an agent is a matter of the decision model's
// lists, so the rules file holds the mode and the user's exceptions only.
var (
	RuleSections = []map[string]string{}
	RuleCatalog  = []map[string]string{}
)

func modeBlock(id string) string {
	for _, m := range Modes {
		if m.ID == id {
			return m.Block
		}
	}
	return ""
}

// DefaultInstructions is the rules file of a new install: the Assist mode, which changes nothing for the user.
// The file is the user's. Landline's part is one note for the reader and the headings.
var DefaultInstructions = func() string {
	var sb strings.Builder
	sb.WriteString("<!-- My rules for my inbox agents. One rule for each line that starts with \"- \". A specific exception wins over a general rule. -->\n\n")
	sb.WriteString(modeBlock("assist") + "\n")
	sb.WriteString("\n## Exceptions\n<!-- One line for each: the sender or the topic, then what to do. -->\n")
	return sb.String()
}()

var (
	reModeHead = regexp.MustCompile(`(?mi)^#{1,6}[ \t]*Mode:[ \t]*(do nothing|notify only|assist|act automatically|act)\b.*$`)
	reAnyHead  = regexp.MustCompile(`(?m)^#{1,6}[ \t]+\S`)
	reOldMark  = regexp.MustCompile(`(?m)^<!-- /?landline:mode[^>]*-->\n?`)
)

// ModeOf names the mode of a rules text from its "Mode:" heading: "none", "assist", "act", or "" when there is no heading.
func ModeOf(text string) string {
	if m := reModeHead.FindStringSubmatch(text); m != nil {
		switch strings.ToLower(m[1]) {
		case "do nothing", "notify only":
			return "none"
		case "assist":
			return "assist"
		case "act", "act automatically":
			return "act"
		}
	}
	return ""
}

// WithMode puts the rules of a mode into a rules text. It replaces the lines under the "Mode:" heading that
// is there, up to the next heading. With no such heading it puts the mode before the first heading. Every
// other line of the user stays as it is.
func WithMode(text, id string) string {
	block := modeBlock(id)
	if block == "" {
		return text
	}
	text = reOldMark.ReplaceAllString(text, "") // the markers of an earlier version
	if loc := reModeHead.FindStringIndex(text); loc != nil {
		end := len(text)
		if next := reAnyHead.FindStringIndex(text[loc[1]:]); next != nil {
			end = loc[1] + next[0]
		}
		return text[:loc[0]] + block + "\n\n" + strings.TrimLeft(text[end:], "\n")
	}
	if strings.TrimSpace(text) == "" {
		return block + "\n"
	}
	if first := reAnyHead.FindStringIndex(text); first != nil {
		return text[:first[0]] + block + "\n\n" + text[first[0]:]
	}
	return strings.TrimRight(text, "\n") + "\n\n" + block + "\n"
}

func instructionsPath() string { return filepath.Join(store.Home(), "INSTRUCTIONS.md") }

// rulesAPI is the Rules page of the dashboard.
//
//	GET  /v1/rules                 the mode, the rules text, the agent's notes, and the modes
//	POST /v1/rules {"mode":"act"}  put the block of a mode into the rules
//	POST /v1/rules {"text":"…"}    save the rules text
//	POST /v1/rules {"learnings":"…"}  save the agent's notes (the user may shorten or correct them)
func (s *Server) rulesAPI(w http.ResponseWriter, r *http.Request) {
	path := s.ensureInstructions()
	notes := filepath.Join(store.Home(), "LEARNINGS.md")
	if r.Method == http.MethodPost {
		in := anyBody(r)
		cur, _ := os.ReadFile(path)
		switch {
		case text(in, "mode") != "":
			if modeBlock(text(in, "mode")) == "" {
				fail(w, 400, "the mode must be none, assist or act", "")
				return
			}
			if err := os.WriteFile(path, []byte(WithMode(string(cur), text(in, "mode"))), 0o600); err != nil {
				fail(w, 500, err.Error(), "")
				return
			}
			s.S.Log("info", "rules", "mode changed", map[string]any{"mode": text(in, "mode")})
		case in["text"] != nil:
			t, ok := in["text"].(string)
			if !ok {
				fail(w, 400, "text must be a string", `send {"text":"..."}`)
				return
			}
			if len(t) > 100<<10 {
				fail(w, 400, "the rules are too long (100 KB at most)", "make them shorter")
				return
			}
			if strings.TrimSpace(t) == "" { // empty: back to the default, so an agent always has rules
				t = DefaultInstructions
			}
			if err := os.WriteFile(path, []byte(t), 0o600); err != nil {
				fail(w, 500, err.Error(), "")
				return
			}
			s.S.Log("info", "rules", "rules saved", map[string]any{"bytes": len(t)})
		case in["learnings"] != nil:
			t, ok := in["learnings"].(string)
			if !ok {
				fail(w, 400, "learnings must be a string", `send {"learnings":"..."}`)
				return
			}
			if len(t) > 16<<10 {
				fail(w, 400, "the notes are too long (16 KB at most)", "make them shorter")
				return
			}
			if err := os.WriteFile(notes, []byte(t), 0o600); err != nil {
				fail(w, 500, err.Error(), "")
				return
			}
		default:
			fail(w, 400, "send mode, text or learnings", "")
			return
		}
	} else if r.Method != http.MethodGet {
		fail(w, 405, "use GET or POST", "")
		return
	}
	b, _ := os.ReadFile(path)
	if clean := reOldMark.ReplaceAllString(string(b), ""); clean != string(b) { // the markers of an earlier version are not necessary
		os.WriteFile(path, []byte(clean), 0o600)
		b = []byte(clean)
	}
	l, _ := os.ReadFile(notes)
	var mtime int64
	for _, p := range []string{path, notes} {
		if st, err := os.Stat(p); err == nil {
			if ms := st.ModTime().UnixMilli(); ms > mtime {
				mtime = ms
			}
		}
	}
	modes := []map[string]string{}
	for _, m := range Modes {
		modes = append(modes, map[string]string{"id": m.ID, "label": m.Label, "summary": m.Summary})
	}
	writeJSON(w, 200, map[string]any{"mode": ModeOf(string(b)), "text": string(b), "learnings": string(l), "path": path, "learnings_path": notes, "mtime": mtime, "modes": modes,
		"sections": RuleSections, "rules": RuleCatalog})
}
