package gmailapi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ErrNotWakeMessage is returned when TrashWake is asked to trash a message that does not carry
// Landline's synthetic X-Landline-Wake: 1 header (or was starred by the user).
var ErrNotWakeMessage = errors.New("message is not a Landline synthetic wake notice")

// TrashWake moves one Landline-generated synthetic wake message to Gmail Trash so it leaves All Mail
// after the target agent has read its batch. It strictly verifies the X-Landline-Wake: 1 header first
// and refuses to touch any normal user mail or starred message.
func TrashWake(ctx context.Context, cfg Config, sec Secrets, gmailID string) error {
	gmailID = strings.TrimSpace(gmailID)
	if gmailID == "" {
		return errors.New("a Gmail message id is needed")
	}
	if cfg.Mode == "imap" || !cfg.Archive {
		return fmt.Errorf("%w (%s)", ErrArchiveOff, cfg.Email)
	}
	q := url.Values{"format": {"metadata"}, "metadataHeaders": {"X-Landline-Wake", "Subject"}}
	m, err := getMessage(ctx, cfg, sec, gmailID, q.Encode())
	if isStatus(err, 404) {
		return nil // already deleted or gone
	}
	if err != nil {
		return scopeError(err, cfg)
	}
	if strings.TrimSpace(m.Payload.header("X-Landline-Wake")) != "1" {
		return fmt.Errorf("%w: missing X-Landline-Wake: 1 header", ErrNotWakeMessage)
	}
	if hasLabel(m.LabelIDs, "STARRED") {
		return fmt.Errorf("%w: message is starred", ErrNotWakeMessage)
	}
	if hasLabel(m.LabelIDs, "TRASH") {
		return nil // already in Trash
	}
	u := GmailBase + "/messages/" + url.PathEscape(gmailID) + "/trash"
	return scopeError(do(ctx, cfg, sec, "POST", u, nil, nil, apiTimeout), cfg)
}
