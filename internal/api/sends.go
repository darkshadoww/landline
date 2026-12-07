package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/delty/landline/internal/core"
	"github.com/delty/landline/internal/gmailapi"
	"github.com/delty/landline/internal/imapsrc"
	"github.com/delty/landline/internal/imsg"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

// isUncertainNetErr reports whether a channel error happened in flight (EOF, connection reset, timeout),
// where the remote server may already have accepted the message.
func isUncertainNetErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	m := strings.ToLower(err.Error())
	for _, needle := range []string{"timeout", "timed out", "connection reset", "broken pipe", "unexpected eof", "eof"} {
		if strings.Contains(m, needle) {
			return true
		}
	}
	return false
}

// Sends are the one place an agent changes the outside world, so the server holds every control:
// a scope per channel, a policy per agent (off, confirm, allow), a rate limit, an idempotency key and a ledger.
// The agent's own confirmation prompt is not a control: in our tests one agent sent with no prompt at all.

var sendScope = map[string]string{"imessage": "messages:send", "whatsapp": "whatsapp:send", "email": "email:send"}

// deliveredNote is the detail of a send whose delivery the recipient's device confirmed.
const deliveredNote = "delivered: the recipient's device confirmed it"

// sendView is a send as its agent sees it. state says what Landline did. delivered says what the source
// reports about the other end: true when the recipient's device confirmed the message (iMessage and RCS),
// false when nothing went out, "unknown" otherwise (SMS, WhatsApp and email give no receipt here).
func sendView(x store.Send) map[string]any {
	var delivered any = "unknown"
	switch {
	case x.State == "accepted" && x.Detail == deliveredNote:
		delivered = true
	case x.State == "failed" || x.State == "refused":
		delivered = false
	}
	return map[string]any{"id": x.ID, "channel": x.Channel, "to": x.Recipient, "state": x.State, "delivered": delivered, "detail": x.Detail, "created_at": x.CreatedAt}
}

func (s *Server) send(a *store.Agent, channel, to, subject, text, idem, account, inReplyTo string) (any, error) {
	scope, known := sendScope[channel]
	if !known {
		return nil, &apiErr{400, "invalid_channel", "channel must be imessage, whatsapp or email", "", false}
	}
	if !core.HasScope(a.Scopes, scope) {
		return nil, &apiErr{403, "scope_missing", "this agent does not hold the " + scope + " scope", "the user can turn sending on with: landline agents send " + a.ID + " confirm", false}
	}
	allowed := func() (*store.Agent, *apiErr) { // checked before the prompt and again after it: the user may pause or change the policy while it is open
		cur := s.S.Agent(a.ID)
		switch {
		case cur == nil:
			return nil, &apiErr{403, "agent_removed", "this agent was removed", "", false}
		case firstNonEmpty(cur.Config["send"], "off") == "off":
			return nil, &apiErr{403, "send_off", "sending is off for this agent", "the user can turn it on with: landline agents send " + a.ID + " confirm", false}
		case !core.HasScope(cur.Scopes, scope):
			return nil, &apiErr{403, "scope_missing", "this agent no longer holds the " + scope + " scope", "", false}
		case s.S.Get("paused") == "1":
			return nil, &apiErr{503, "paused", "Landline is paused by its owner", "the user can resume it with: landline resume", true}
		}
		return cur, nil
	}
	cur, e := allowed()
	if e != nil {
		return nil, e
	}
	if to == "" || strings.TrimSpace(text) == "" || idem == "" {
		return nil, &apiErr{400, "invalid_request", "to, text and idempotency_key are required", "", false}
	}
	policy := firstNonEmpty(cur.Config["send"], "off")
	const confirmMaxRunes = 1000
	if policy == "confirm" && len([]rune(text)) > confirmMaxRunes {
		return nil, &apiErr{400, "too_long", fmt.Sprintf("in confirm mode, messages are limited to %d characters so the full text is shown for approval", confirmMaxRunes), "shorten the message or split it into smaller messages", false}
	}
	if len(text) > 4000 || len(idem) > 200 || len(to) > 320 || len(subject) > 500 {
		return nil, &apiErr{400, "too_long", "a field is too long (text 4000, subject 500, to 320, key 200 characters)", "", false}
	}
	if strings.ContainsAny(to+subject+inReplyTo+account, "\r\n") {
		return nil, &apiErr{400, "invalid_request", "line breaks are not allowed in to, subject, account or in_reply_to", "", false}
	}
	limit, lerr := strconv.Atoi(firstNonEmpty(cur.Config["send_limit"], "20"))
	if lerr != nil || limit < 1 {
		limit = 20
	}
	preview := text
	if len(preview) > 120 {
		preview = store.Clip(preview, 120) + "…"
	}
	bodyHash := store.Hash(channel + "\x00" + to + "\x00" + subject + "\x00" + account + "\x00" + text)
	x, outcome := s.S.NewSend(store.Send{ID: core.NewID("snd"), AgentID: a.ID, Idem: idem, Channel: channel, Recipient: to, Preview: preview}, bodyHash)
	switch outcome {
	case store.SendConflict:
		return nil, &apiErr{409, "idempotency_conflict", "this idempotency_key was already used for a different message", "use a new key for a new message; reuse a key only to retry the same message", false}
	case store.SendDuplicate: // a retry: report the first attempt, never send twice
		s.reconcile(&x)
		if fresh := s.S.SendByID(x.ID); fresh != nil {
			x = *fresh
		}
		v := sendView(x)
		v["duplicate"] = true
		if x.State == "uncertain" || x.State == "pending" || x.State == "handing_over" {
			v["advice"] = "do not send again; tell the user this message may or may not have gone out"
		}
		return v, nil
	}
	revoked := &apiErr{409, "revoked", "this send was revoked by the agent before it went out", "nothing was sent; the same idempotency_key may send it again", false}
	refuse := func(e *apiErr) (any, error) {
		if !s.S.SetSendIf(x.ID, "pending", "refused", e.Msg) { // send_revoke came first: its record stays
			return nil, revoked
		}
		s.S.Log("warn", "send", "refused", map[string]any{"agent": a.ID, "channel": channel, "why": e.Code})
		return nil, e
	}
	if s.S.SendsSince(a.ID, time.Hour) > limit {
		return refuse(&apiErr{429, "rate_limited", fmt.Sprintf("send limit reached (%d an hour for this agent)", limit), "wait, or the user can raise it: landline agents send " + a.ID + " " + policy + " --limit N", true})
	}
	who := to
	if s.Book != nil {
		if n := s.Book.Name(to); n != "" {
			who = n + " (" + to + ")"
		}
	}
	if policy == "confirm" {
		body := fmt.Sprintf("%s wants to send this %s as you.\n\nTo: %s\n", cleanName(cur.Name), map[string]string{"imessage": "text", "whatsapp": "WhatsApp message", "email": "email"}[channel], who)
		if subject != "" {
			body += "Subject: " + subject + "\n"
		}
		// Full message text is shown (already bounded to confirmMaxRunes); never hide trailing text.
		if osx.Dialog("Landline: approve a send", body+"\n"+text, []string{"Do not send", "Send"}, 2*time.Minute) != "Send" {
			return refuse(&apiErr{403, "not_approved", "the user did not approve this send on the Mac", "", false})
		}
	}
	// Re-check paused, policy, and scope right before durable handover.
	if _, e := allowed(); e != nil {
		return refuse(e)
	}
	// From here the message leaves this Mac. Transition pending -> handing_over durably in SQLite first so a
	// crash mid-send recovers as "uncertain" on boot and a concurrent revoke cannot race with handover.
	if !s.claimSend(x.ID) {
		return nil, revoked
	}
	defer s.releaseSend(x.ID)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var ext string
	var err error
	handedOver := false // true once the message may have left this Mac; an error after that is "uncertain", never "failed"
	delivered := false  // the source confirmed that the message reached the recipient's device
	switch channel {
	case "imessage":
		var res imsg.SendResult
		res, err = imsg.SendDetailed(ctx, to, text)
		ext, delivered = res.GUID, res.Delivered
		handedOver = errors.Is(err, imsg.ErrUncertain)
	case "whatsapp":
		if s.WA == nil || !s.WA.Paired() {
			err = fmt.Errorf("WhatsApp is not linked. The user can link it with: landline whatsapp link")
		} else {
			ext, err = s.WA.Send(ctx, to, text)
			handedOver = err != nil && (ctx.Err() != nil || isUncertainNetErr(err))
		}
	case "email":
		var m *mailAcct
		if m, err = s.mailAccount(account); err == nil {
			if m.Kind == "gmail" {
				ext, err = gmailapi.Send(ctx, m.Gmail, keychain, to, subject, text, inReplyTo)
				handedOver = err != nil && (ctx.Err() != nil || isUncertainNetErr(err))
			} else {
				var pw string
				if m.IMAP.OAuthClientID == "" {
					pw, err = osx.GetSecret("imap:" + m.Email)
				}
				if err == nil {
					ext, err = imapsrc.Send(ctx, m.IMAP, pw, to, subject, text, inReplyTo)
					handedOver = errors.Is(err, imapsrc.ErrUncertain) || (err != nil && (ctx.Err() != nil || isUncertainNetErr(err)))
				}
			}
		}
	}
	state, detail := "accepted", ""
	if delivered {
		detail = deliveredNote
	}
	switch {
	case err != nil && handedOver:
		state, detail = "uncertain", err.Error()
	case err != nil:
		state, detail = "failed", err.Error()
	}
	s.S.SetSend(x.ID, state, detail, ext)
	s.S.Log(map[bool]string{true: "info", false: "error"}[err == nil], "send", state, map[string]any{"agent": a.ID, "channel": channel, "send": x.ID, "policy": policy})
	if fresh := s.S.SendByID(x.ID); fresh != nil {
		x = *fresh
	} else {
		x.State, x.Detail, x.ExternalID = state, detail, ext
	}
	switch state {
	case "failed":
		return nil, &apiErr{502, "send_failed", "the send failed: " + detail, "nothing was sent; you may retry with the same idempotency_key after the cause is fixed", false}
	case "uncertain":
		v := sendView(x)
		v["advice"] = "do not send again; tell the user this message may or may not have gone out. send_status checks later"
		return v, nil
	}
	return sendView(x), nil
}

func (s *Server) claimSend(id string) bool {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if !s.S.SetSendIf(id, "pending", "handing_over", "") {
		return false
	}
	if s.handover == nil {
		s.handover = map[string]bool{}
	}
	s.handover[id] = true
	return true
}

func (s *Server) releaseSend(id string) {
	s.sendMu.Lock()
	delete(s.handover, id)
	s.sendMu.Unlock()
}

// revoke takes back a send. A send that waits for approval is marked refused, so the answer to the approval
// dialog no longer matters. An accepted WhatsApp message is deleted for everyone when the WARevoke hook exists.
func (s *Server) revoke(a *store.Agent, id string) (any, error) {
	if s.S.Get("paused") == "1" {
		return nil, &apiErr{503, "paused", "Landline is paused by its owner", "the user can resume it with: landline resume", true}
	}
	cur := s.S.Agent(a.ID)
	if cur == nil {
		return nil, &apiErr{403, "agent_removed", "this agent was removed", "", false}
	}
	x := s.S.SendByID(id)
	if x == nil || x.AgentID != a.ID {
		return nil, &apiErr{404, "unknown_send", "unknown send id", "copy the id from the answer of message_send or email_send", false}
	}
	if scope, ok := sendScope[x.Channel]; ok && !core.HasScope(cur.Scopes, scope) {
		return nil, errScope(scope, cur.ID)
	}
	if firstNonEmpty(cur.Config["send"], "off") == "off" {
		return nil, &apiErr{403, "send_off", "sending is off for this agent", "the user can turn it on with: landline agents send " + cur.ID + " confirm", false}
	}
	s.sendMu.Lock()
	busy := s.handover[x.ID]
	stopped := !busy && s.S.SetSendIf(x.ID, "pending", "refused", "revoked by the agent")
	s.sendMu.Unlock()
	if stopped {
		s.S.Log("info", "send", "revoked before it went out", map[string]any{"agent": a.ID, "send": x.ID, "channel": x.Channel})
		fresh := s.S.SendByID(x.ID)
		if fresh == nil {
			fresh = x
			fresh.State, fresh.Detail = "refused", "revoked by the agent"
		}
		v := sendView(*fresh)
		v["revoked"] = true
		return v, nil
	}
	no := func(why, fix string) (any, error) {
		return nil, &apiErr{409, "not_revocable", "this send cannot be revoked: " + why, fix, false}
	}
	if busy {
		return no("it is being handed to its channel right now", "call send_status in a moment")
	}
	x = s.S.SendByID(id)
	if x == nil {
		return nil, &apiErr{404, "unknown_send", "unknown send id", "copy the id from the answer of message_send or email_send", false}
	}
	switch {
	case x.State == "handing_over":
		return no("it is being handed to its channel right now", "call send_status in a moment")
	case x.State == "revoking":
		return no("it is already being revoked right now", "call send_status in a moment")
	case x.State == "accepted" && x.Channel == "whatsapp" && s.WARevoke != nil && x.ExternalID != "":
		if !s.S.SetSendIf(x.ID, "accepted", "revoking", "") {
			return no("it is already being revoked or changed state", "call send_status in a moment")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.WARevoke(ctx, x.Recipient, x.ExternalID); err != nil {
			s.S.SetSendIf(x.ID, "revoking", "accepted", x.Detail)
			s.S.Log("error", "send", "revoke failed", map[string]any{"agent": a.ID, "send": x.ID})
			return nil, &apiErr{502, "revoke_failed", "WhatsApp did not accept the revoke: " + err.Error(), "the message is still there; you may try again", true}
		}
		s.S.SetSend(x.ID, "revoked", "revoked by the agent", x.ExternalID)
		s.S.Log("info", "send", "revoked on WhatsApp", map[string]any{"agent": a.ID, "send": x.ID})
		fresh := s.S.SendByID(x.ID)
		if fresh == nil {
			fresh = x
			fresh.State, fresh.Detail = "revoked", "revoked by the agent"
		}
		v := sendView(*fresh)
		v["revoked"] = true
		return v, nil
	case x.State == "accepted" && x.Channel == "whatsapp":
		return no("this Landline cannot delete a WhatsApp message yet", "tell the user; they can delete it in WhatsApp")
	case x.State == "accepted":
		return no("a text or an email cannot be taken back after it left this Mac", "tell the user")
	case x.State == "uncertain":
		return no("the message may have left this Mac", "tell the user; send_status checks later")
	case x.State == "revoked":
		return no("it was revoked before", "tell the user if it matters")
	}
	return no("nothing was sent (state "+x.State+")", "nothing to do")
}

// reconcile looks in the source's own history for an uncertain send. Only then may its state change.
func (s *Server) reconcile(x *store.Send) {
	if x.State != "uncertain" || x.Channel != "imessage" {
		return
	}
	created, _ := time.Parse(time.RFC3339Nano, x.CreatedAt)
	person := x.Recipient
	if strings.Contains(person, ";") { // a chat guid: search without a person filter, then match the chat
		person = ""
	}
	evs, err := imsg.Search(strings.TrimSuffix(x.Preview, "…"), person, created.Add(-time.Minute), 5)
	if err != nil {
		return
	}
	for _, e := range evs {
		if e.Kind == "sent" && (person != "" || e.Conversation == x.Recipient) {
			s.S.SetSend(x.ID, "accepted", "confirmed later in the Messages history", e.Idem)
			return
		}
	}
}
