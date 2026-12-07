package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"github.com/delty/landline/internal/calls"
	"github.com/delty/landline/internal/core"
	"github.com/delty/landline/internal/emailwake"
	"github.com/delty/landline/internal/gmailapi"
	"github.com/delty/landline/internal/imapsrc"
	"github.com/delty/landline/internal/imsg"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

// Independent connection testers:
//   - POST /v1/sources/test      tests one event generator (imessage, calls, contacts, whatsapp, email, gmail)
//   - POST /v1/agents/<id>/test  tests one event consumer without waking any other agent

func (s *Server) sourceEventCount(src string) int {
	var n int
	s.S.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE source=?`, src).Scan(&n)
	return n
}

func (s *Server) testSource(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", `POST /v1/sources/test {"type":"imessage"}`)
		return
	}
	in := body(r)
	typ := strings.TrimSpace(in["type"])
	acct := strings.TrimSpace(in["account"])
	start := time.Now()
	const fda = "Grant Full Disk Access to Landline in System Settings -> Privacy & Security -> Full Disk Access."

	reply := func(ok bool, account, detail, fix string, stored int) {
		writeJSON(w, 200, map[string]any{
			"ok":            ok,
			"source":        typ,
			"account":       account,
			"detail":        detail,
			"events_stored": stored,
			"latency_ms":    time.Since(start).Milliseconds(),
			"fix":           fix,
		})
	}

	switch typ {
	case "imessage":
		n, err := imsg.Check()
		if err != nil {
			reply(false, imsg.Account(), "cannot read Messages database: "+err.Error(), fda, s.sourceEventCount("imessage"))
			return
		}
		if in["write"] == "true" { // a real send to the user's own address, confirmed by the new row in the database
			self := imsg.Account()
			if self == "" {
				reply(false, "", "Messages has no signed-in account to send to", "Open Messages and sign in.", s.sourceEventCount("imessage"))
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
			defer cancel()
			res, err := imsg.SendDetailed(ctx, self, "Landline send test "+time.Now().Format("15:04:05")+". No action needed.")
			s.S.Log("info", "imessage", "send test", map[string]any{"ok": err == nil, "row": res.GUID != "", "service": res.Service, "delivered": res.Delivered})
			switch {
			case errors.Is(err, imsg.ErrUncertain):
				reply(false, self, "Messages took the text, but no new row appeared in the Messages database", "Open Messages and look for the test text to yourself.", s.sourceEventCount("imessage"))
			case err != nil:
				reply(false, self, "send failed: "+err.Error(), "Allow Landline in System Settings -> Privacy & Security -> Automation -> Messages.", s.sourceEventCount("imessage"))
			default:
				d := "sent a text to yourself and found its row in the Messages database (" + firstNonEmpty(res.Service, "unknown service")
				if res.Delivered {
					d += ", delivered"
				}
				reply(true, self, d+")", "", s.sourceEventCount("imessage"))
			}
			return
		}
		acctName := firstNonEmpty(imsg.Account(), "Messages")
		if h := map[string]string{}; !s.S.GetJSON("imessage.health", &h) || h["state"] == "error" {
			s.S.SetJSON("imessage.health", map[string]string{"state": "ok", "detail": "watching " + acctName, "at": store.Now()})
		}
		reply(true, firstNonEmpty(imsg.Account(), "local"), fmt.Sprintf("read works (%d messages on this Mac)", n), "", s.sourceEventCount("imessage"))
	case "calls":
		n, err := calls.Check()
		if err != nil {
			reply(false, "local", "cannot read Call History: "+err.Error(), fda, s.sourceEventCount("calls"))
			return
		}
		if h := map[string]string{}; !s.S.GetJSON("calls.health", &h) || h["state"] == "error" {
			s.S.SetJSON("calls.health", map[string]string{"state": "ok", "detail": "watching the call history", "at": store.Now()})
		}
		reply(true, "local", fmt.Sprintf("read works (%d calls on this Mac)", n), "", s.sourceEventCount("calls"))
	case "contacts":
		if s.Book == nil {
			reply(false, "local", "contacts book is not initialized", "Restart Landline and grant Contacts access.", 0)
			return
		}
		if s.Book.Err() != nil || s.Book.Count() == 0 {
			s.Book.Reload()
		}
		if err := s.Book.Err(); err != nil || s.Book.Count() == 0 {
			reply(false, "local", "cannot read Contacts: "+fmt.Sprint(err), fda, 0)
			return
		}
		reply(true, "local", fmt.Sprintf("read works (%d contacts)", s.Book.Count()), "", s.Book.Count())
	case "whatsapp":
		if s.WA == nil {
			reply(false, "", "WhatsApp support did not start", "Check landline logs --level error", s.sourceEventCount("whatsapp"))
			return
		}
		if !s.WA.Paired() {
			reply(false, "", "WhatsApp is not linked", "Open Agents -> WhatsApp and scan the QR code.", s.sourceEventCount("whatsapp"))
			return
		}
		if in["write"] == "true" { // a real message to the user's own number, confirmed by the user's phone
			self := s.WA.Account()
			ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
			defer cancel()
			id, err := s.WA.Send(ctx, self, "Landline send test "+time.Now().Format("15:04:05")+". No action needed.")
			if err != nil {
				reply(false, self, "send failed: "+err.Error(), "Check the WhatsApp row for the connection state. Link again when the session ended.", s.sourceEventCount("whatsapp"))
				return
			}
			got := ""
			for wait := 0; wait < 60 && got == ""; wait++ { // up to 15 seconds for the phone to confirm
				switch st := s.WA.Receipt(id); {
				case st == "delivered" || st == "read":
					got = st + " on your phone"
				case s.WA.OwnDevice(id):
					got = "your phone confirmed it"
				default:
					select {
					case <-ctx.Done():
						wait = 60
					case <-time.After(250 * time.Millisecond):
					}
				}
			}
			s.S.Log("info", "whatsapp", "send test", map[string]any{"accepted": true, "confirmed": got != ""})
			if got == "" {
				reply(false, self, "WhatsApp accepted the message to yourself, but your phone did not confirm it in 15 seconds", "Open WhatsApp on your phone (it must be online), then test again.", s.sourceEventCount("whatsapp"))
				return
			}
			var saved int
			// The pipeline puts the source in front of the id ("whatsapp:<id>").
			s.S.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE source='whatsapp' AND idem LIKE '%' || ?`, id).Scan(&saved)
			if saved == 0 {
				reply(false, self, "sent a message to yourself and "+got+", but Landline did not save it as an event", "Look at the Debug tab for a store error.", s.sourceEventCount("whatsapp"))
				return
			}
			reply(true, self, "sent a message to yourself; "+got+"; saved as an event", "", s.sourceEventCount("whatsapp"))
			return
		}
		st, d := s.WA.Health()
		if st == "ok" { // real reads: the session store, one question to WhatsApp, and what Landline saved
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			defer cancel()
			contacts, groups := s.WA.Stats(ctx)
			count := func(n int, one, many string) string {
				switch {
				case n < 0:
					return many + " not readable"
				case n == 1:
					return "1 " + one
				}
				return fmt.Sprintf("%d %s", n, many)
			}
			var chats int
			var last sql.NullString
			s.S.DB.QueryRow(`SELECT COUNT(DISTINCT conversation), MAX(at) FROM events WHERE source='whatsapp'`).Scan(&chats, &last)
			saved := s.sourceEventCount("whatsapp")
			d = "read works: " + count(contacts, "contact", "contacts") + ", " + count(groups, "group", "groups") + ". Since the link: " +
				count(saved, "message", "messages") + " in " + count(chats, "chat", "chats")
			if last.Valid && len(last.String) >= 16 {
				d += ", last at " + strings.Replace(last.String[:16], "T", " ", 1) + " UTC"
			}
			var old int
			s.S.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE source='whatsapp' AND json_extract(meta,'$.history')='1'`).Scan(&old)
			if old > 0 {
				d += fmt.Sprintf(". %d of them came from the history that WhatsApp sent at the link", old)
			} else {
				d += ". No history was imported: WhatsApp sends it only at a new link"
			}
		}
		reply(st == "ok", s.WA.Account(), firstNonEmpty(d, st), "", s.sourceEventCount("whatsapp"))
	case "email":
		var accounts []string
		s.S.GetJSON("email.accounts", &accounts)
		if acct == "" && len(accounts) > 0 {
			acct = accounts[0]
		}
		if acct == "" {
			reply(false, "", "no IMAP email account connected", "Connect an email account in Setup.", s.sourceEventCount("email"))
			return
		}
		var cfg imapsrc.Config
		s.S.GetJSON("imap."+acct+".config", &cfg)
		if cfg.Host == "" {
			cfg = imapsrc.Guess(acct)
		}
		if cfg.OAuthClientID != "" {
			_, err := osx.GetSecret("gmail:refresh:" + acct)
			if err != nil {
				reply(false, acct, "Google OAuth token missing from Keychain", "Re-sign in with Google for "+acct, s.sourceEventCount("email"))
				return
			}
			h := map[string]string{}
			s.S.GetJSON("imap."+acct+".health", &h)
			st, det := h["state"], h["detail"]
			ok := st == "" || st == "ok"
			reply(ok, acct, firstNonEmpty(det, "IMAP OAuth token present for "+cfg.Host), "", s.sourceEventCount("email"))
			return
		}
		pw, err := osx.GetSecret("imap:" + acct)
		if err != nil {
			reply(false, acct, "app password missing from Keychain", "Re-enter the app password in Setup.", s.sourceEventCount("email"))
			return
		}
		n, err := imapsrc.Check(cfg, pw)
		if err != nil {
			reply(false, acct, "IMAP sign-in failed: "+err.Error(), "Check the app password and IMAP settings for "+acct, s.sourceEventCount("email"))
			return
		}
		reply(true, acct, fmt.Sprintf("IMAP connected to %s (%d messages in inbox)", cfg.Host, n), "", s.sourceEventCount("email"))
	case "gmail":
		var accounts []string
		s.S.GetJSON("gmail.accounts", &accounts)
		if acct == "" && len(accounts) > 0 {
			acct = accounts[0]
		}
		if acct == "" {
			reply(false, "", "no Gmail API account connected", "Add a Gmail API account in Sources -> Email.", s.sourceEventCount("email"))
			return
		}
		if in["write"] == "true" { // the full path with a real mail: send to itself, receive, archive
			ctx, cancel := context.WithTimeout(r.Context(), 100*time.Second)
			defer cancel()
			detail, fix, err := s.gmailSelfTest(ctx, acct)
			if err != nil {
				reply(false, acct, err.Error(), fix, s.sourceEventCount("email"))
				return
			}
			reply(true, acct, detail, "", s.sourceEventCount("email"))
			return
		}
		var cfg gmailapi.Config
		s.S.GetJSON("gmail."+acct+".config", &cfg)
		h := map[string]string{}
		s.S.GetJSON("gmail."+acct+".health", &h)
		st, det := h["state"], h["detail"]
		ok := st == "ok"
		fix := h["fix"]
		if !ok && fix == "" {
			fix = "Check Sources -> Email for " + acct + " or run landline doctor."
		}
		reply(ok, acct, firstNonEmpty(det, firstNonEmpty(st, "Gmail API "+cfg.Mode)), fix, s.sourceEventCount("email"))
	default:
		fail(w, 400, "unknown source "+typ, "use imessage, calls, contacts, whatsapp, email, or gmail")
	}
}

// pickAgentTestSource chooses which connected source to send a real self-test notification through for agent a.
// Priority: Gmail API -> WhatsApp -> iMessage -> synthetic "landline" fallback (when no sendable source is connected).
func (s *Server) pickAgentTestSource(a *store.Agent, wanted string) (source, account string, err error) {
	wanted = strings.ToLower(strings.TrimSpace(wanted))
	if wanted == "email" {
		wanted = "gmail"
	}

	pickGmail := func() string {
		var accounts []string
		s.S.GetJSON("gmail.accounts", &accounts)
		if len(accounts) == 0 {
			return ""
		}
		if pref := strings.TrimSpace(a.Config["from_account"]); pref != "" {
			for _, ac := range accounts {
				if ac == pref {
					return ac
				}
			}
		}
		for _, ac := range accounts {
			h := map[string]string{}
			s.S.GetJSON("gmail."+ac+".health", &h)
			if h["state"] == "ok" {
				return ac
			}
		}
		return accounts[0]
	}
	waReady := func() string {
		if s.WA != nil && s.WA.Paired() && s.WA.Account() != "" {
			return s.WA.Account()
		}
		return ""
	}
	imsgReady := func() string {
		if acct := imsg.Account(); acct != "" {
			if _, err := imsg.Check(); err == nil {
				return acct
			}
		}
		return ""
	}

	switch wanted {
	case "landline", "synthetic":
		return "landline", "", nil
	case "gmail":
		if !core.CanRead(a.Scopes, "email") {
			return "", "", fmt.Errorf("%s does not have Email read permission", a.Name)
		}
		if ac := pickGmail(); ac != "" {
			return "gmail", ac, nil
		}
		return "", "", errors.New("no Gmail API account connected")
	case "whatsapp":
		if !core.CanRead(a.Scopes, "whatsapp") {
			return "", "", fmt.Errorf("%s does not have WhatsApp read permission", a.Name)
		}
		if ac := waReady(); ac != "" {
			return "whatsapp", ac, nil
		}
		return "", "", errors.New("WhatsApp is not linked")
	case "imessage":
		if !core.CanRead(a.Scopes, "imessage") {
			return "", "", fmt.Errorf("%s does not have Messages read permission", a.Name)
		}
		if ac := imsgReady(); ac != "" {
			return "imessage", ac, nil
		}
		return "", "", errors.New("Messages is not signed in or readable")
	case "":
		if core.CanRead(a.Scopes, "email") {
			if ac := pickGmail(); ac != "" {
				return "gmail", ac, nil
			}
		}
		if core.CanRead(a.Scopes, "whatsapp") {
			if ac := waReady(); ac != "" {
				return "whatsapp", ac, nil
			}
		}
		if core.CanRead(a.Scopes, "imessage") {
			if ac := imsgReady(); ac != "" {
				return "imessage", ac, nil
			}
		}
		return "landline", "", nil
	default:
		return "", "", fmt.Errorf("unknown test source %q (use gmail, whatsapp, imessage, or landline)", wanted)
	}
}

// testAgent sends one test notification targeted ONLY to agent a (without waking any other agent).
// When a connected messaging source (Gmail API, WhatsApp, or iMessage) is available and readable by the agent,
// Landline sends a real tagged self-message through that source and waits for its real watcher to ingest it
// before waking the agent. When no sendable source is connected, it falls back to a synthetic Landline event.
func (s *Server) testAgent(w http.ResponseWriter, r *http.Request, a *store.Agent) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "POST /v1/agents/"+a.ID+"/test")
		return
	}
	if s.S.Get("paused") == "1" {
		fail(w, 409, "Landline is paused", "Resume Landline first, then test "+a.Name)
		return
	}
	in := body(r)
	viaSource, viaAcct, err := s.pickAgentTestSource(a, in["source"])
	if err != nil {
		fail(w, 400, err.Error(), "Connect a source on the Sources tab or omit source to auto-select.")
		return
	}

	start := time.Now()
	rnd := make([]byte, 4)
	rand.Read(rnd)
	marker := "LLTEST-" + hex.EncodeToString(rnd)

	var batchID string
	viaLabel := map[string]string{
		"gmail":    "Gmail",
		"whatsapp": "WhatsApp",
		"imessage": "iMessage",
		"landline": "Landline test",
	}[viaSource]

	switch viaSource {
	case "gmail":
		var cfg gmailapi.Config
		if !s.S.GetJSON("gmail."+viaAcct+".config", &cfg) || cfg.Email == "" {
			fail(w, 500, "Gmail API account "+viaAcct+" is not configured", "Reconnect "+viaAcct+" on Sources -> Email.")
			return
		}
		sec := gmailSecrets()
		ctx, cancel := context.WithTimeout(r.Context(), 75*time.Second)
		defer cancel()
		batchCh, cancelReg := s.P.RegisterSourceTest(marker, a.ID, "email", 90*time.Second)
		defer cancelReg()

		subj := "Landline test (" + marker + ")"
		msgBody := fmt.Sprintf("Landline connection test (%s) for %s. No action needed.", marker, a.Name)
		msgID, sendErr := gmailapi.Send(ctx, cfg, sec, viaAcct, subj, msgBody, "")
		if sendErr != nil {
			writeJSON(w, 200, map[string]any{
				"ok": false, "agent": a.ID, "kind": a.Kind, "via": viaSource, "via_account": viaAcct,
				"latency_ms": time.Since(start).Milliseconds(),
				"detail":     fmt.Sprintf("Could not send Gmail test through %s: %v", viaAcct, sendErr),
				"fix":        "Reconnect " + viaAcct + " on the Sources tab.",
			})
			return
		}
		select {
		case batchID = <-batchCh:
		case <-time.After(60 * time.Second):
			_ = gmailapi.ArchiveTest(ctx, cfg, sec, msgID)
			writeJSON(w, 200, map[string]any{
				"ok": false, "agent": a.ID, "kind": a.Kind, "via": viaSource, "via_account": viaAcct,
				"latency_ms": time.Since(start).Milliseconds(),
				"detail":     fmt.Sprintf("Sent Gmail test through %s, but Landline did not receive it within 60 seconds.", viaAcct),
				"fix":        "Check the Gmail watch state on the Sources tab.",
			})
			return
		case <-ctx.Done():
			_ = gmailapi.ArchiveTest(context.Background(), cfg, sec, msgID)
			return
		}
		if archErr := gmailapi.ArchiveTest(ctx, cfg, sec, msgID); archErr != nil {
			s.S.Log("warn", "gmail", "agent source-test archive failed", map[string]any{"account": viaAcct, "error": archErr.Error()})
		}

	case "whatsapp":
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		batchCh, cancelReg := s.P.RegisterSourceTest(marker, a.ID, "whatsapp", 60*time.Second)
		defer cancelReg()

		msgBody := fmt.Sprintf("Landline test (%s) for %s. No action needed.", marker, a.Name)
		id, sendErr := s.WA.Send(ctx, viaAcct, msgBody)
		if sendErr != nil {
			writeJSON(w, 200, map[string]any{
				"ok": false, "agent": a.ID, "kind": a.Kind, "via": viaSource, "via_account": viaAcct,
				"latency_ms": time.Since(start).Milliseconds(),
				"detail":     fmt.Sprintf("Could not send WhatsApp test to %s: %v", viaAcct, sendErr),
				"fix":        "Check WhatsApp on the Sources tab and link again if the session ended.",
			})
			return
		}
		// Wait briefly for phone confirmation so we verify real WhatsApp delivery.
		confirmed := false
		for wait := 0; wait < 40 && !confirmed; wait++ {
			st := s.WA.Receipt(id)
			if st == "delivered" || st == "read" || s.WA.OwnDevice(id) {
				confirmed = true
				break
			}
			select {
			case <-ctx.Done():
				wait = 40
			case <-time.After(250 * time.Millisecond):
			}
		}
		select {
		case batchID = <-batchCh:
		case <-time.After(20 * time.Second):
			writeJSON(w, 200, map[string]any{
				"ok": false, "agent": a.ID, "kind": a.Kind, "via": viaSource, "via_account": viaAcct,
				"latency_ms": time.Since(start).Milliseconds(),
				"detail":     "Sent WhatsApp test to yourself, but Landline did not ingest it in 20 seconds.",
				"fix":        "Check the WhatsApp connection on the Sources tab.",
			})
			return
		case <-ctx.Done():
			return
		}

	case "imessage":
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		batchCh, cancelReg := s.P.RegisterSourceTest(marker, a.ID, "imessage", 60*time.Second)
		defer cancelReg()

		msgBody := fmt.Sprintf("Landline test (%s) for %s. No action needed.", marker, a.Name)
		if _, sendErr := imsg.SendDetailed(ctx, viaAcct, msgBody); sendErr != nil {
			writeJSON(w, 200, map[string]any{
				"ok": false, "agent": a.ID, "kind": a.Kind, "via": viaSource, "via_account": viaAcct,
				"latency_ms": time.Since(start).Milliseconds(),
				"detail":     fmt.Sprintf("Could not send iMessage test to %s: %v", viaAcct, sendErr),
				"fix":        "Allow Landline in System Settings -> Privacy & Security -> Automation -> Messages.",
			})
			return
		}
		select {
		case batchID = <-batchCh:
		case <-time.After(25 * time.Second):
			writeJSON(w, 200, map[string]any{
				"ok": false, "agent": a.ID, "kind": a.Kind, "via": viaSource, "via_account": viaAcct,
				"latency_ms": time.Since(start).Milliseconds(),
				"detail":     "Sent iMessage test to yourself, but Landline's Messages watcher did not ingest it in 25 seconds.",
				"fix":        "Check Full Disk Access and Messages status on the Sources tab.",
			})
			return
		case <-ctx.Done():
			return
		}

	default: // "landline" synthetic fallback when no sendable source is connected
		e := &store.Event{
			ID:           core.NewID("evt"),
			Source:       "landline",
			Kind:         "self_test",
			Bucket:       "people",
			Actor:        "landline",
			ActorName:    "Landline",
			Conversation: "connection-test " + a.ID,
			Subject:      "Landline connection test",
			Text:         fmt.Sprintf("Landline connectivity self-test (%s) for %s. No action needed.", marker, a.Name),
			Idem:         "landline:" + marker,
			At:           store.Now(),
		}
		if _, err := s.S.InsertEvent(e); err != nil {
			fail(w, 500, err.Error(), "")
			return
		}
		batchID = core.NewID("bat")
		s.S.AddToBatchMax(a.ID, "test|"+marker, "test", batchID, e.Seq, 1)
		s.S.UpdateBatch(batchID, map[string]any{"state": "ready"})
	}

	wakeKind := s.P.WakeKind(a)
	hasAdapter := wakeKind != ""
	// Slow local LLM turns (codex, claude-code, antigravity) run asynchronously; email-wake, webhooks, and pull/long-poll finish delivery quickly.
	isSlowWake := wakeKind == "codex" || wakeKind == "claude-code" || wakeKind == "antigravity"

	if isSlowWake && hasAdapter {
		go s.P.DeliverBatch(batchID)
		time.Sleep(150 * time.Millisecond)
		b := s.S.Batch(batchID)
		state := "ready"
		if b != nil {
			state = b.State
		}
		writeJSON(w, 200, map[string]any{
			"ok":            state != "failed",
			"agent":         a.ID,
			"kind":          a.Kind,
			"delivery_mode": "wake",
			"via":           viaSource,
			"via_account":   viaAcct,
			"batch_id":      batchID,
			"state":         state,
			"latency_ms":    time.Since(start).Milliseconds(),
			"detail":        fmt.Sprintf("%s notification received -> waking %s (%s). Waiting for acknowledgement…", viaLabel, a.Name, batchID),
		})
		return
	}

	// Deliver immediately if Tick() has not already started delivery; if Tick() already started it, wait briefly for delivery to settle.
	if !s.P.DeliverBatch(batchID) {
		for i := 0; i < 40; i++ {
			b := s.S.Batch(batchID)
			if b == nil || (b.State != "ready" && b.State != "delivering") {
				break
			}
			time.Sleep(125 * time.Millisecond)
		}
	}
	b := s.S.Batch(batchID)
	state, lastErr := "unknown", ""
	if b != nil {
		state = b.State
		lastErr = b.LastError
	}

	mode := "pull"
	switch {
	case wakeKind == emailwake.Kind:
		mode = "email"
	case hasAdapter:
		mode = "push"
	case s.hasSubscriptions(a.ID):
		mode = "mcp_push"
	}

	ok := state == "acked" || state == "delivered" || state == "waiting" || state == "delivering"
	detail, fix := "", ""
	switch {
	case lastErr != "":
		ok = false
		detail = "Delivery failed: " + lastErr
		if wakeKind == emailwake.Kind {
			fix = "Check the connected Gmail API account and destination address for " + a.Name + "."
		} else {
			fix = "Check the agent endpoint URL, signing secret, or run landline logs --level error."
		}
	case state == "acked":
		detail = fmt.Sprintf("%s notification received -> delivered and acknowledged by %s.", viaLabel, a.Name)
	case state == "delivered" && wakeKind == emailwake.Kind:
		detail = fmt.Sprintf("%s notification received -> wake email sent to %s (%s). Waiting for acknowledgement…", viaLabel, a.Name, a.Config["to_email"])
	case state == "delivered" && wakeKind == "webhook":
		detail = fmt.Sprintf("%s notification received -> webhook delivered to %s (HTTP 2xx). Waiting for acknowledgement…", viaLabel, a.Name)
	case state == "delivered":
		detail = fmt.Sprintf("%s notification received -> wake delivered to %s. Waiting for acknowledgement…", viaLabel, a.Name)
	case mode == "mcp_push":
		detail = fmt.Sprintf("%s notification received -> batch %s queued and MCP event push sent to %s. Waiting for acknowledgement…", viaLabel, batchID, a.Name)
	default:
		detail = fmt.Sprintf("%s notification received -> batch %s queued for %s. Waiting for acknowledgement…", viaLabel, batchID, a.Name)
	}

	writeJSON(w, 200, map[string]any{
		"ok":            ok,
		"agent":         a.ID,
		"kind":          a.Kind,
		"delivery_mode": mode,
		"via":           viaSource,
		"via_account":   viaAcct,
		"batch_id":      batchID,
		"state":         state,
		"latency_ms":    time.Since(start).Milliseconds(),
		"detail":        detail,
		"fix":           fix,
	})
}

func (s *Server) hasSubscriptions(agentID string) bool {
	return len(s.Subscriptions(agentID)) > 0
}

// gmailSelfTest checks a Gmail API mailbox with a real mail: Landline sends one mail from the mailbox to
// itself, waits until the watch delivers it as an event, then archives it. Each part names itself on failure.
func (s *Server) gmailSelfTest(ctx context.Context, email string) (detail, fix string, err error) {
	var cfg gmailapi.Config
	if !s.S.GetJSON("gmail."+email+".config", &cfg) || cfg.Email == "" {
		return "", "Connect the mailbox first (Sources, Email).", errors.New("no Gmail API mailbox " + email)
	}
	sec := gmailSecrets()
	rnd := make([]byte, 4)
	rand.Read(rnd)
	subject := "Landline test " + hex.EncodeToString(rnd)
	began := time.Now()
	id, err := gmailapi.Send(ctx, cfg, sec, email, subject, "Landline sent this mail to itself to check the connection. Landline archives it. No action is needed.", "")
	if err != nil {
		return "", "Connect the mailbox again to renew the sign-in.", fmt.Errorf("the test mail was not sent: %v", err)
	}
	arrived := time.Duration(0)
	for arrived == 0 {
		var n int
		s.S.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE source='email' AND subject=?`, subject).Scan(&n)
		if n > 0 {
			arrived = time.Since(began)
			break
		}
		select {
		case <-ctx.Done():
			return "", "Look at the Debug tab for a Gmail error, then try again. The mailbox row shows the watch state.", errors.New("the test mail was sent, but Landline did not receive it in " + fmt.Sprint(int(time.Since(began).Seconds())) + " seconds")
		case <-time.After(500 * time.Millisecond):
		}
	}
	detail = fmt.Sprintf("sent a test mail to itself, received it after %.0f seconds", arrived.Seconds())
	if err := gmailapi.ArchiveTest(ctx, cfg, sec, id); err != nil {
		s.S.Log("warn", "gmail", "self-test: archive failed", map[string]any{"account": email, "error": err.Error()})
		return "", "Connect the mailbox again: the sign-in needs the permission to change labels.", fmt.Errorf("%s, but could not archive it: %v", detail, err)
	}
	s.S.Log("info", "gmail", "self-test passed", map[string]any{"account": email, "received_ms": arrived.Milliseconds()})
	return detail + ", and archived it", "", nil
}

// macStartAtLogin toggles the launchd LaunchAgent from the dashboard or API.
func (s *Server) macStartAtLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", `POST /v1/permissions/start-at-login {"enabled":true}`)
		return
	}
	m := anyBody(r)
	en := text(m, "enabled")
	if en != "true" && en != "false" {
		fail(w, 400, "enabled must be true or false", `POST /v1/permissions/start-at-login {"enabled":true}`)
		return
	}
	// The service must outlive the switch. A launchd job that boots itself out is stopped before it answers, and
	// a job loaded next to a service started by hand cannot bind the port and fails every 10 seconds.
	handover := false
	logPath := filepath.Join(store.Home(), "daemon.log")
	if en == "true" {
		exe, err := os.Executable()
		if err != nil {
			fail(w, 500, "cannot find Landline binary: "+err.Error(), "")
			return
		}
		if osx.IsJob() { // launchd runs this process already: the file is all that is missing
			err = osx.WriteAgentFile(exe, store.Home(), logPath)
		} else { // started by hand: load the job, then stop so the job gets the port
			err = osx.InstallAgent(exe, store.Home(), logPath)
			handover = err == nil
		}
		if err != nil {
			fail(w, 500, "could not enable Start at login: "+err.Error(), "Run: landline setup --start-at-login")
			return
		}
		s.S.Log("info", "setup", "start at login enabled", map[string]any{"handover": handover})
	} else {
		if osx.IsJob() { // keep running until logout; without the file launchd does not start it at the next login
			if err := osx.RemoveAgentFile(); err != nil {
				fail(w, 500, "could not turn Start at login off: "+err.Error(), "Delete the file: "+osx.AgentFile())
				return
			}
		} else {
			osx.UninstallAgent()
		}
		s.S.Log("info", "setup", "start at login disabled", nil)
	}
	if handover {
		writeJSON(w, 200, map[string]any{"ok": true, "on": true, "restarting": true, "note": "Landline restarts under launchd. It answers again in about 10 seconds."})
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		go func() {
			time.Sleep(300 * time.Millisecond) // let the answer leave
			syscall.Kill(os.Getpid(), syscall.SIGTERM)
		}()
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "on": osx.AgentInstalled()})
}

// ---- IMAP Google OAuth from the dashboard ----

type imapOAuthJob struct {
	Email        string `json:"email"`
	Host         string `json:"host"`
	State        string `json:"state"` // signing_in | done | failed
	AuthorizeURL string `json:"authorize_url,omitempty"`
	Detail       string `json:"detail,omitempty"`
	Error        string `json:"error,omitempty"`
	Fix          string `json:"fix,omitempty"`
	cancel       context.CancelFunc
}

var imapOAuthJobs struct {
	sync.Mutex
	m map[string]*imapOAuthJob
}

func (s *Server) setupEmailOAuth(w http.ResponseWriter, r *http.Request) {
	imapOAuthJobs.Lock()
	if imapOAuthJobs.m == nil {
		imapOAuthJobs.m = map[string]*imapOAuthJob{}
	}
	imapOAuthJobs.Unlock()

	if r.Method == http.MethodGet {
		email := strings.TrimSpace(r.URL.Query().Get("email"))
		imapOAuthJobs.Lock()
		j := imapOAuthJobs.m[email]
		var cp imapOAuthJob
		if j != nil {
			cp = *j
		}
		imapOAuthJobs.Unlock()
		if j == nil {
			fail(w, 404, "no IMAP OAuth sign-in in progress for "+email, "")
			return
		}
		writeJSON(w, 200, cp)
		return
	}
	if r.Method == http.MethodDelete {
		email := strings.TrimSpace(r.URL.Query().Get("email"))
		imapOAuthJobs.Lock()
		if j := imapOAuthJobs.m[email]; j != nil && j.cancel != nil {
			j.cancel()
		}
		delete(imapOAuthJobs.m, email)
		imapOAuthJobs.Unlock()
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST, GET, or DELETE", "")
		return
	}

	in := body(r)
	email := strings.TrimSpace(in["email"])
	clientJSON := strings.TrimSpace(in["client_json"])
	if !strings.Contains(email, "@") || clientJSON == "" {
		fail(w, 400, "an email address and a Google Desktop OAuth client JSON file are required", "Download the Desktop OAuth JSON from Google Cloud Console -> APIs & Services -> Credentials.")
		return
	}
	clientID, clientSecret, err := gmailapi.ClientJSON([]byte(clientJSON))
	if err != nil {
		fail(w, 400, "invalid OAuth client JSON: "+err.Error(), "Create a Desktop app OAuth client in Google Cloud Console and download its JSON.")
		return
	}

	cfg := imapsrc.Guess(email)
	if !strings.Contains(cfg.Host, "gmail") {
		cfg.Host = "imap.gmail.com"
	}
	if h := strings.TrimSpace(in["host"]); h != "" {
		cfg.Host = h
	}
	cfg.OAuthClientID = clientID

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	job := &imapOAuthJob{Email: email, Host: cfg.Host, State: "signing_in", cancel: cancel}
	imapOAuthJobs.Lock()
	if prev := imapOAuthJobs.m[email]; prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	imapOAuthJobs.m[email] = job
	imapOAuthJobs.Unlock()

	urlReady := make(chan string, 1)
	go func() {
		defer cancel()
		err := gmailapi.AuthorizeWith(ctx, gmailapi.Config{Email: email, ClientID: clientID, Mode: "imap"}, clientSecret, gmailapi.Secrets{Get: osx.GetSecret, Set: osx.SetSecret}, func(u string) {
			imapOAuthJobs.Lock()
			job.AuthorizeURL = u
			imapOAuthJobs.Unlock()
			select {
			case urlReady <- u:
			default:
			}
		})
		imapOAuthJobs.Lock()
		defer imapOAuthJobs.Unlock()
		if err != nil {
			job.State = "failed"
			job.Error = err.Error()
			job.Fix = "Try again and allow mail access for " + email
			return
		}
		if err := osx.SetSecret("imap:"+email, "oauth"); err != nil {
			job.State = "failed"
			job.Error = err.Error()
			job.Fix = "Unlock the macOS Keychain and try again."
			return
		}
		s.S.SetJSON("imap."+email+".config", cfg)
		var accounts []string
		s.S.GetJSON("email.accounts", &accounts)
		isNew := true
		for _, a := range accounts {
			isNew = isNew && a != email
		}
		if isNew {
			s.S.SetJSON("email.accounts", append(accounts, email))
			if s.StartEmail != nil {
				s.StartEmail(cfg)
			}
		}
		job.State = "done"
		job.Detail = fmt.Sprintf("%s signed in with Google (XOAUTH2) on %s", email, cfg.Host)
	}()

	select {
	case <-urlReady:
	case <-time.After(3 * time.Second):
	}
	imapOAuthJobs.Lock()
	cp := *job
	imapOAuthJobs.Unlock()
	writeJSON(w, 200, cp)
}
