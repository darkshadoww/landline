package gmailapi

import (
	"context"
	"time"
)

// Remove undoes what setup made for one mailbox: it stops the Gmail watch (so Gmail no longer publishes
// changes for this mailbox) and deletes this mailbox's own subscriptions. The shared topic and the push service
// account stay, because other mailboxes in the project may use them. It returns one line per step with the
// real result. A step that cannot run (no saved sign-in, no gcloud) is reported, never skipped silently.
func Remove(ctx context.Context, cfg Config, sec Secrets) []Step {
	steps := []Step{}
	// 1. Stop the watch with the mailbox's own sign-in.
	if _, err := AccessToken(ctx, cfg, sec); err != nil {
		steps = append(steps, Step{Name: "stop the Gmail watch", Detail: "the saved Google sign-in is gone, so Landline cannot stop it",
			Fix: "The watch ends by itself within 7 days. To end it now, remove the app under Google Account → Security → Third-party access"})
	} else if err := do(ctx, cfg, sec, "POST", GmailBase+"/stop", nil, nil, 30*time.Second); err != nil {
		steps = append(steps, Step{Name: "stop the Gmail watch", Detail: err.Error(), Fix: "The watch ends by itself within 7 days"})
	} else {
		steps = append(steps, Step{OK: true, Name: "stop the Gmail watch", Detail: "stopped"})
	}
	// 2. Delete this mailbox's subscriptions.
	if cfg.Project == "" {
		return steps
	}
	for _, sub := range []string{"landline-gmail-pull-" + AccountHash(cfg.Email), "landline-gmail-push-" + AccountHash(cfg.Email)} {
		_, errOut, err := gcloud("--project", cfg.Project, "pubsub", "subscriptions", "delete", sub, "--quiet")
		switch {
		case err == nil:
			steps = append(steps, Step{OK: true, Name: "delete subscription " + sub, Detail: "deleted"})
		case subNotFound(errOut):
			// this mailbox used the other mode: nothing to delete
		default:
			steps = append(steps, Step{Name: "delete subscription " + sub, Detail: lastLine(errOut, err),
				Fix: "Delete it by hand: gcloud pubsub subscriptions delete " + sub + " --project " + cfg.Project})
		}
	}
	return steps
}

// KV is the part of the store that holds the Gmail API settings.
type KV interface {
	Get(k string) string
	Set(k, v string)
	GetJSON(k string, out any) bool
	SetJSON(k string, v any)
}

// kvFields are the per-mailbox keys under "gmail.<email>.".
var kvFields = []string{"config", "health", "history_id", "watch_expiration", "token_created", "token_ends", "needs_recovery"}

// SaveAccount stores a mailbox whose Google Cloud side and sign-in are complete. The next step is to start its Source.
func SaveAccount(kv KV, cfg Config, now string) {
	var list []string
	kv.GetJSON("gmail.accounts", &list)
	found := false
	for _, a := range list {
		found = found || a == cfg.Email
	}
	if !found {
		list = append(list, cfg.Email)
	}
	kv.SetJSON("gmail.accounts", list)
	kv.SetJSON("gmail."+cfg.Email+".config", cfg)
	kv.Set("gmail."+cfg.Email+".token_created", now)
	kv.Set("gmail."+cfg.Email+".health", "")
}

// RemoveAccount undoes a Gmail API account: it stops the running source, runs Remove (the watch and this mailbox's
// subscriptions), then deletes the saved sign-in and the local settings. project lets a caller clean up a mailbox
// whose local settings are already gone. The CLI and the admin API both use it. The last step is always the
// local result.
func RemoveAccount(ctx context.Context, kv KV, sec Secrets, email, project string) []Step {
	var cfg Config
	kv.GetJSON("gmail."+email+".config", &cfg)
	if cfg.Email == "" {
		cfg = Config{Email: email, Project: project}
	}
	StopMailbox(email) // a running source would write its health again after the settings are gone
	steps := Remove(ctx, cfg, sec)
	if sec.Delete != nil {
		for _, k := range []string{refreshKey(email), secretKey(email)} {
			sec.Delete(k)
		}
	}
	tokMu.Lock()
	delete(tokens, cfg.ckey())
	tokMu.Unlock()
	var list []string
	keep := []string{}
	kv.GetJSON("gmail.accounts", &list)
	for _, a := range list {
		if a != email {
			keep = append(keep, a)
		}
	}
	kv.SetJSON("gmail.accounts", keep)
	for _, k := range kvFields {
		kv.Set("gmail."+email+"."+k, "")
	}
	return append(steps, Step{OK: true, Name: email + " removed from Landline", Detail: "the Google grant itself is listed under Google Account → Security → Third-party access"})
}
