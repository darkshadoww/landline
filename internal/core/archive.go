package core

import (
	"errors"

	"github.com/delty/landline/internal/store"
)

// ---- archive ----
//
// "Archive" removes a mail from the inbox and nothing else: no mail is ever deleted or put in the trash, and
// unread mail stays unread. It happens only for a batch of mail that the decision model skipped, and only
// when the user's switch for that kind of mailbox is on.

// ErrArchiveOff is what the Archive hook returns when the mailbox of an event cannot archive (archive is not
// turned on for it, or it is not a Gmail API mailbox). The pipeline then records nothing and may try the
// message again later.
var ErrArchiveOff = errors.New("archive is off for this mailbox")

// Verdict is the decision model's answer for one batch.
type Verdict struct {
	Wake    bool
	Archive bool // the batch was skipped and the user's archive switch for this kind of mailbox is on
	Reason  string
}

// Archivable reports whether the pipeline may ever archive an event, whatever the switch and the decision
// model say. Never: anything that is not received mail of a mailbox with a message id, urgent mail, a security
// incident, mail with attachments, and mail in a conversation in which the user wrote.
func (p *Pipeline) Archivable(e store.Event) bool {
	switch {
	case e.Source != "email" || e.Kind == "sent" || e.Bucket == "echo":
		return false
	case e.Meta["account"] == "" || e.Meta["gmail_id"] == "":
		return false
	case e.Meta["urgent"] == "1" || IsIncident(&e):
		return false
	case e.Meta["attachments"] != "" && e.Meta["attachments"] != "0":
		return false
	}
	if p.ThreadHasSent != nil && e.Meta["thread_id"] != "" {
		hasSent, err := p.ThreadHasSent(e.Meta["account"], e.Meta["thread_id"], e.Meta["gmail_id"])
		if err != nil || hasSent {
			return false
		}
	}
	return !p.S.ConversationHasSentForAccount("email", e.Meta["account"], e.Conversation)
}

// archive calls the hook for one event, at most once for each message, and records the result.
// It returns false only when an archivable email was claimed and the archive call returned a real error
// (not ErrArchiveOff), so the caller can fail open and wake the agent instead of dropping the batch.
func (p *Pipeline) archive(a store.Agent, e store.Event, reason string) bool {
	if p.Archive == nil || !p.Archivable(e) {
		return true
	}
	account, id := e.Meta["account"], e.Meta["gmail_id"]
	if !p.S.ClaimArchive(a.ID, e.Seq, account, id) {
		return true // archived before, or another agent's batch is doing it now
	}
	p.S.SetArchiveReason(account, id, reason)
	err := p.Archive(a, e)
	switch {
	case errors.Is(err, ErrArchiveOff):
		p.S.ReleaseArchive(account, id)
		return true
	case err != nil:
		p.S.SetArchiveResult(account, id, "failed: "+err.Error())
		p.S.Log("warn", "archive", "mail was not archived", map[string]any{"seq": e.Seq, "agent": a.ID, "bucket": e.Bucket, "error": store.Clip(err.Error(), 300)})
		return false
	default:
		p.S.SetArchiveResult(account, id, "archived")
		p.S.Log("info", "archive", "mail archived (Inbox label removed)", map[string]any{"seq": e.Seq, "agent": a.ID, "bucket": e.Bucket})
		return true
	}
}

// archiveBatch runs after the decision model skipped a batch of mail and the user's switch for that kind of
// mailbox is on: each mail of the batch leaves the inbox. It returns true when every archivable mail either
// succeeded or was not eligible (including ErrArchiveOff).
func (p *Pipeline) archiveBatch(a store.Agent, events []store.Event, reason string) bool {
	if p.Archive == nil {
		return true
	}
	allOK := true
	for _, e := range events {
		if !p.archive(a, e, reason) {
			allOK = false
		}
	}
	return allOK
}
