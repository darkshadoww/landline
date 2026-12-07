package imsg

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

// ---- account pinning ----

const accountKey = "imessage.account"

// ErrAccountMismatch means Messages is signed in to another account than the pinned one. The source
// publishes nothing until Repin.
var ErrAccountMismatch = errors.New("the signed-in iMessage account differs from the one Landline was set up with. Fix: confirm the new account in Landline")

// Repin accepts the account that is signed in now and lets the source publish again. It returns that
// account ("" when it cannot be read; the next account seen is then pinned). Call it only after the user confirmed.
func Repin(s *store.Store) string {
	acct := Account()
	s.Set(accountKey, acct)
	s.SetJSON("imessage.health", map[string]string{"state": "ok", "detail": "watching " + firstNonEmpty(acct, "Messages"), "at": store.Now()})
	return acct
}

// PinnedAccount returns the account the source was pinned to, or "".
func PinnedAccount(s *store.Store) string { return s.Get(accountKey) }

// ---- self-message twin ----

// ownAddresses collects the user's own addresses from the chats (the account and the address each chat is sent from).
func ownAddresses(db *sql.DB, pinned string) map[string]bool {
	own := map[string]bool{}
	add := func(a string) {
		a = strings.TrimPrefix(strings.TrimPrefix(a, "E:"), "P:")
		if k := osx.HandleKey(a); len(k) >= 4 {
			own[k] = true
		}
	}
	add(pinned)
	for _, q := range []string{"SELECT DISTINCT COALESCE(account_login,'') FROM chat", "SELECT DISTINCT COALESCE(last_addressed_handle,'') FROM chat"} {
		rows, err := db.Query(q) // the second column is missing on old macOS versions: skip it then
		if err != nil {
			continue
		}
		for rows.Next() {
			var a string
			rows.Scan(&a)
			add(a)
		}
		rows.Close()
	}
	return own
}

// hasOutgoingTwin reports whether the same text went out in the same chat within 5 seconds of this incoming row.
func hasOutgoingTwin(db *sql.DB, r row) bool {
	win := int64(5e9)
	if r.date <= 1e12 { // old rows count seconds
		win = 5
	}
	rows, err := db.Query("SELECT "+cols+from+"WHERE m.is_from_me=1 AND m.ROWID<>? AND m.date BETWEEN ? AND ? AND c.guid=? GROUP BY m.ROWID", r.id, r.date-win, r.date+win, r.chat)
	if err != nil {
		return false
	}
	batch, err := scan(rows)
	if err != nil {
		return false
	}
	for _, o := range batch {
		if o.itemType == 0 && o.ev.Kind == "sent" && o.ev.Text == r.ev.Text {
			return true
		}
	}
	return false
}

// ---- doctor ----

// Doctor reports how far back the local history goes: the time of the oldest message and the number of messages.
// oldestRow is zero when the database has no message.
func Doctor() (oldestRow time.Time, rows int64, err error) {
	db, err := osx.OpenRO(DBPath())
	if err != nil {
		return time.Time{}, 0, err
	}
	defer db.Close()
	var oldest sql.NullInt64
	if err := db.QueryRow("SELECT MIN(CASE WHEN date>0 THEN date END), COUNT(*) FROM message").Scan(&oldest, &rows); err != nil {
		return time.Time{}, 0, err
	}
	if oldest.Valid {
		oldestRow = appleTime(oldest.Int64)
	}
	return oldestRow, rows, nil
}

// ---- send ----

// Each account entry is tried inside its own try block, iMessage accounts first, so one broken or
// signed-out account does not abort the send. Target, text and kind are passed via child environment
// variables (never argv) so message content never appears in process listings.
const sendScript = `set theTarget to system attribute "LANDLINE_IMSG_TARGET"
set theText to system attribute "LANDLINE_IMSG_TEXT"
set theKind to system attribute "LANDLINE_IMSG_KIND"
tell application "Messages"
	if theKind is "chat" then
		send theText to chat id theTarget
	else
		set done to false
		set lastErr to "no account in Messages can send"
		set n to count of accounts
		repeat with pass from 1 to 2
			repeat with i from 1 to n
				if not done then
					try
						set acct to account i
						set isIM to ((service type of acct) is iMessage)
						if (pass is 1 and isIM) or (pass is 2 and not isIM) then
							send theText to participant theTarget of acct
							set done to true
						end if
					on error errMsg number errNum
						set lastErr to errMsg & " (" & errNum & ")"
					end try
				end if
			end repeat
		end repeat
		if not done then error lastErr
	end if
end tell`

const reachScript = `tell application "Messages" to return (count of accounts) as text`

// checkRecipient accepts a chat guid, an email address, or a phone number (short codes included).
func checkRecipient(to string) (target, kind string, err error) {
	to = strings.TrimSpace(to)
	bad := fmt.Errorf("%q is not a recipient Messages can use. Fix: give a phone number (+16505550100), an email address, or a chat id", to)
	if to == "" || strings.ContainsAny(to, "\r\n") {
		return "", "", bad
	}
	if strings.Contains(to, ";") {
		return to, "chat", nil
	}
	if strings.Contains(to, "@") {
		at := strings.LastIndex(to, "@")
		if at == 0 || strings.Count(to, "@") != 1 || strings.ContainsAny(to, " \t") || !strings.Contains(to[at+1:], ".") || strings.HasSuffix(to, ".") {
			return "", "", bad
		}
		return osx.Phone(to), "participant", nil
	}
	if strings.Trim(to, "+0123456789 ()-.") != "" {
		return "", "", bad
	}
	p := osx.Phone(to)
	if d := len(strings.TrimPrefix(p, "+")); d < 3 || d > 15 {
		return "", "", bad
	}
	return p, "participant", nil
}

// DryRun checks a send without sending: the recipient form, that the Messages database can be read, and that
// the Messages app answers and has an account. A test instance on a fixture database stops before the app.
func DryRun(to string) error {
	if _, _, err := checkRecipient(to); err != nil {
		return err
	}
	if _, err := Check(); err != nil {
		return fmt.Errorf("cannot read the Messages database: %v. Fix: give Landline Full Disk Access in System Settings → Privacy & Security", err)
	}
	if fixture() {
		return nil
	}
	out, err := osx.Quick(20*time.Second, reachScript, "/usr/bin/osascript", "-")
	msg := strings.TrimSpace(string(out))
	if err != nil {
		return scriptError(msg)
	}
	if msg == "0" {
		return errors.New("Messages has no signed-in account. Fix: open Messages and sign in")
	}
	return nil
}

func scriptError(msg string) error {
	if strings.Contains(msg, "-1743") || strings.Contains(strings.ToLower(msg), "not authorized") {
		return fmt.Errorf("macOS blocked the send: allow Landline to control Messages in System Settings → Privacy & Security → Automation")
	}
	return fmt.Errorf("Messages refused the send: %s", msg)
}

// SendResult is what the Messages database shows for a send.
type SendResult struct {
	GUID      string `json:"guid"`      // message guid, "" when no row confirmed the send
	Service   string `json:"service"`   // the service Messages used: "iMessage", "SMS" or "RCS"
	Delivered bool   `json:"delivered"` // the recipient's device confirmed delivery (iMessage and RCS only)
	Error     int    `json:"error"`     // Messages' error code for the row, 0 when none
}

// Send hands a text to the Messages app, then looks for the new row to confirm. `to` is a phone number,
// an email address, or a chat guid. It returns the message guid when the row was found.
func Send(ctx context.Context, to, text string) (guid string, err error) {
	r, err := SendDetailed(ctx, to, text)
	return r.GUID, err
}

// SendDetailed is Send with what the database shows afterwards: the service used, delivery and the error code.
// After the row appears it waits up to 3 more seconds for a delivery receipt or an error, which arrive late.
func SendDetailed(ctx context.Context, to, text string) (SendResult, error) {
	var res SendResult
	to, kind, err := checkRecipient(to)
	if err != nil {
		return res, err
	}
	if fixture() {
		return res, errors.New("this test instance reads a fixture Messages database; it does not send. Fix: unset LANDLINE_CHAT_DB")
	}
	before, err := Check()
	if err != nil { // without a starting row the confirmation below could match an old message
		return res, fmt.Errorf("cannot read the Messages database before the send: %v", err)
	}
	cmd := osx.Command(ctx, "/usr/bin/osascript", "-")
	cmd.Env = append(os.Environ(),
		"LANDLINE_IMSG_TARGET="+to,
		"LANDLINE_IMSG_TEXT="+text,
		"LANDLINE_IMSG_KIND="+kind,
	)
	cmd.Stdin = strings.NewReader(sendScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		return res, scriptError(strings.TrimSpace(string(out)))
	}
	return confirm(ctx, before, to, kind, text, 12*time.Second, 3*time.Second)
}

func normConfirmText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\uFFFC", "")
	return strings.TrimSpace(s)
}

// confirm finds the row of a send that Messages accepted and reads its state.
func confirm(ctx context.Context, before int64, to, kind, text string, find, settle time.Duration) (SendResult, error) {
	var res SendResult
	var rowID int64
	wantText := normConfirmText(text)
	sleep := func() bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(400 * time.Millisecond):
			return true
		}
	}
	deadline := time.Now().Add(find)
	for rowID == 0 {
		if db, err := osx.OpenRO(DBPath()); err == nil {
			rows, qerr := db.Query("SELECT "+cols+from+"WHERE m.ROWID>? AND m.is_from_me=1 GROUP BY m.ROWID ORDER BY m.ROWID", before)
			if qerr == nil {
				if batch, serr := scan(rows); serr == nil {
					for _, r := range batch {
						sameTarget := kind == "chat" && r.ev.Conversation == to || kind != "chat" && osx.HandleKey(r.ev.Meta["to"]) == osx.HandleKey(to)
						if normConfirmText(r.ev.Text) == wantText && sameTarget {
							rowID, res.GUID = r.id, r.ev.Idem
							break
						}
					}
				}
			}
			db.Close()
		}
		if rowID == 0 && (!time.Now().Before(deadline) || !sleep()) {
			return res, ErrUncertain
		}
	}
	deadline = time.Now().Add(settle)
	for {
		if db, err := osx.OpenRO(DBPath()); err == nil {
			var delivered int
			db.QueryRow("SELECT COALESCE(service,''), COALESCE(is_delivered,0), COALESCE(error,0) FROM message WHERE ROWID=?", rowID).Scan(&res.Service, &delivered, &res.Error)
			db.Close()
			res.Delivered = delivered != 0
		}
		if res.Error != 0 {
			return res, fmt.Errorf("Messages reports error %d for this send", res.Error)
		}
		if res.Delivered || strings.EqualFold(res.Service, "SMS") || !time.Now().Before(deadline) || !sleep() {
			return res, nil // SMS has no delivery receipt
		}
	}
}
