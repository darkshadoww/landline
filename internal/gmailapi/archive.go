package gmailapi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Archive is the only change Landline ever makes to a mailbox: it removes the INBOX label from one message.
// Nothing in this package deletes a message or moves one to the bin, and a test reads the source to keep it so.

// ModifyScope is the Google scope that allows a label change. A sign-in asks for it only when Config.Archive is set.
const ModifyScope = "https://www.googleapis.com/auth/gmail.modify"

var (
	// ErrNotArchivable: the message has a label that means the user must keep or handle it. See NotArchivable.
	ErrNotArchivable = errors.New("the message cannot be archived")
	// ErrArchiveOff: archive is not turned on for this mailbox. No request was sent.
	ErrArchiveOff = errors.New("archive is off for this mailbox")
	// ErrArchiveScope: the saved Google sign-in has no permission to change labels.
	ErrArchiveScope = errors.New("the Google sign-in does not allow archive")
	// ErrArchiveNotVerified: Gmail accepted the request, but the message is not in the expected state afterwards.
	ErrArchiveNotVerified = errors.New("the archive could not be verified")
)

// NotArchivable is the refusal for a message that must stay where it is. errors.Is(err, ErrNotArchivable) is true.
type NotArchivable struct {
	Label  string // the label that stops the archive: SENT, DRAFT, TRASH, SPAM or STARRED
	Reason string
}

func (e *NotArchivable) Error() string        { return "the message was not archived: " + e.Reason }
func (e *NotArchivable) Is(target error) bool { return target == ErrNotArchivable }

// keepLabels are the labels that stop an archive, with the reason the user reads.
var keepLabels = []struct{ label, reason string }{
	{"SENT", "you sent it (label SENT)"},
	{"DRAFT", "it is a draft (label DRAFT)"},
	{"TRASH", "it is in the bin already (label TRASH)"},
	{"SPAM", "it is in spam (label SPAM)"},
	{"STARRED", "you starred it (label STARRED)"},
}

// archiveBody is the whole request body. One label is removed; none is added.
type archiveBody struct {
	RemoveLabelIds []string `json:"removeLabelIds"`
}

func messageLabels(ctx context.Context, cfg Config, sec Secrets, id string) ([]string, error) {
	m, err := getMessage(ctx, cfg, sec, id, "format=minimal")
	if err != nil {
		return nil, err
	}
	return m.LabelIDs, nil
}

// scopeError turns Google's "insufficient scopes" answer into an error with the fix.
// removeLabels is the one message-modify helper in archive.go: it only removes labels (never adds TRASH/SPAM).
func removeLabels(ctx context.Context, cfg Config, sec Secrets, gmailID string, labels []string) error {
	u := GmailBase + "/messages/" + url.PathEscape(gmailID) + "/modify"
	return do(ctx, cfg, sec, "POST", u, archiveBody{RemoveLabelIds: labels}, nil, apiTimeout)
}

func removeInbox(ctx context.Context, cfg Config, sec Secrets, gmailID string) error {
	return removeLabels(ctx, cfg, sec, gmailID, []string{"INBOX"})
}

// ArchiveWake removes INBOX and UNREAD from a Landline-generated wake message so it never clutters the inbox.
func ArchiveWake(ctx context.Context, cfg Config, sec Secrets, gmailID string) error {
	if strings.TrimSpace(gmailID) == "" || cfg.Mode == "imap" || !cfg.Archive {
		return nil
	}
	return scopeError(removeLabels(ctx, cfg, sec, gmailID, []string{"INBOX", "UNREAD"}), cfg)
}

// ArchiveTest removes the INBOX label from the test message that Landline sent to the mailbox itself. Archive
// refuses a sent message on purpose; this is only for that one message, by the id that the send returned.
func ArchiveTest(ctx context.Context, cfg Config, sec Secrets, gmailID string) error {
	if err := removeInbox(ctx, cfg, sec, gmailID); err != nil {
		return scopeError(err, cfg)
	}
	after, err := messageLabels(ctx, cfg, sec, gmailID)
	if err != nil {
		return err
	}
	if hasLabel(after, "INBOX") {
		return fmt.Errorf("%w: the test message is still in the inbox", ErrArchiveNotVerified)
	}
	return nil
}

func scopeError(err error, cfg Config) error {
	var a *apiError
	if errors.As(err, &a) && a.Status == 403 && !a.RateLimited && strings.Contains(strings.ToLower(a.Msg), "insufficient") {
		return fmt.Errorf("%w: the sign-in for %s was made without the permission to change labels. Fix: run gmail-setup again with --archive (landline email gmail-setup --email %s --project %s --client-json <file> --archive)",
			ErrArchiveScope, cfg.Email, cfg.Email, firstNonEmpty(cfg.Project, "<project>"))
	}
	return err
}

// Archive removes the INBOX label from one message and changes nothing else. The message stays in All Mail,
// keeps every other label and stays unread when it was unread.
//
// Before the change it reads the labels and refuses (ErrNotArchivable) a message that is sent, a draft, in
// the bin, in spam or starred. After the change it reads the labels again and returns ErrArchiveNotVerified
// unless INBOX is absent, TRASH is absent and UNREAD is as it was. A message that is not in the inbox is
// left alone and is a success.
func Archive(ctx context.Context, cfg Config, sec Secrets, gmailID string) error {
	if strings.TrimSpace(gmailID) == "" {
		return errors.New("a Gmail message id is needed")
	}
	if cfg.Mode == "imap" || !cfg.Archive {
		return fmt.Errorf("%w (%s). Fix: run gmail-setup again with --archive", ErrArchiveOff, cfg.Email)
	}
	before, err := messageLabels(ctx, cfg, sec, gmailID)
	if err != nil {
		return scopeError(err, cfg)
	}
	for _, k := range keepLabels {
		if hasLabel(before, k.label) {
			return &NotArchivable{Label: k.label, Reason: k.reason}
		}
	}
	if !hasLabel(before, "INBOX") {
		return nil // archived already, by the user or by an earlier run
	}
	if err := removeInbox(ctx, cfg, sec, gmailID); err != nil {
		return scopeError(err, cfg)
	}
	after, err := messageLabels(ctx, cfg, sec, gmailID)
	if err != nil {
		return fmt.Errorf("%w: the message did not open after the change (%v). Check it in Gmail", ErrArchiveNotVerified, err)
	}
	switch {
	case hasLabel(after, "TRASH"):
		return fmt.Errorf("%w: the message has the label TRASH after the change. Landline did not ask for that. Open the bin in Gmail and move the message back", ErrArchiveNotVerified)
	case hasLabel(after, "INBOX"):
		return fmt.Errorf("%w: Gmail accepted the request, but the message is still in the inbox (label INBOX)", ErrArchiveNotVerified)
	case !hasLabel(before, "UNREAD") && hasLabel(after, "UNREAD"):
		return fmt.Errorf("%w: the unread state of the message changed (label UNREAD appeared). Landline did not ask for that. Check the message in Gmail", ErrArchiveNotVerified)
	}
	return nil
}
