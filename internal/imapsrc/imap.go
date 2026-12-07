// Package imapsrc is the email source. It holds one IMAP IDLE connection on the inbox and publishes
// each new message as an event. Nothing is polled: the server pushes, and a UID cursor covers reconnects.
package imapsrc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	_ "github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"

	"github.com/delty/landline/internal/gmailapi"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

type Config struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	User string `json:"user"`
	// OAuthClientID, when set, means: sign in with a Google OAuth token (XOAUTH2), not with a password.
	OAuthClientID string `json:"oauth_client_id,omitempty"`
	// From is the sender address, for servers where the sign-in name is not the address. Empty means User.
	From string `json:"from,omitempty"`
	// Submission server. Empty means: guessed from the IMAP host, port 587.
	SMTPHost string `json:"smtp_host,omitempty"`
	SMTPPort int    `json:"smtp_port,omitempty"`
}

// tlsConfig returns the TLS settings for a mail server. LANDLINE_TEST_CA names an extra root certificate; it is
// honored only in a test instance (LANDLINE_HOME set), so a real install always uses the system roots alone.
func tlsConfig(host string) *tls.Config {
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if ca := os.Getenv("LANDLINE_TEST_CA"); ca != "" && os.Getenv("LANDLINE_HOME") != "" {
		if pem, err := os.ReadFile(ca); err == nil {
			pool, _ := x509.SystemCertPool()
			if pool == nil {
				pool = x509.NewCertPool()
			}
			pool.AppendCertsFromPEM(pem)
			cfg.RootCAs = pool
		}
	}
	return cfg
}

// Guess fills in the server for common providers.
func Guess(email string) Config {
	d := strings.ToLower(email[strings.LastIndex(email, "@")+1:])
	host := "imap." + d
	switch d {
	case "gmail.com", "googlemail.com":
		host = "imap.gmail.com"
	case "icloud.com", "me.com", "mac.com":
		host = "imap.mail.me.com"
	case "outlook.com", "hotmail.com", "live.com":
		host = "outlook.office365.com"
	case "yahoo.com":
		host = "imap.mail.yahoo.com"
	case "fastmail.com":
		host = "imap.fastmail.com"
	}
	return Config{Host: host, Port: 993, User: email}
}

func dial(cfg Config, password string) (*client.Client, error) {
	c, err := client.DialWithDialerTLS(&net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}, fmt.Sprintf("%s:%d", cfg.Host, cfg.Port), tlsConfig(cfg.Host))
	if err != nil {
		return nil, fmt.Errorf("cannot reach %s:%d (%v)", cfg.Host, cfg.Port, err)
	}
	c.Timeout = 60 * time.Second
	if cfg.OAuthClientID != "" {
		token, terr := oauthToken(cfg)
		if terr != nil {
			c.Logout()
			return nil, terr
		}
		if err := c.Authenticate(&xoauth2{cfg.User, token}); err != nil {
			c.Logout()
			return nil, fmt.Errorf("%s refused the Google sign-in for %s: %v. Run: landline setup --email %s --oauth", cfg.Host, cfg.User, err, cfg.User)
		}
		return c, nil
	}
	if err := c.Login(cfg.User, password); err != nil {
		c.Logout()
		return nil, fmt.Errorf("sign-in refused by %s: %v", cfg.Host, err)
	}
	return c, nil
}

// Check signs in and reads the inbox size. Setup uses it to verify the account with a real call.
func Check(cfg Config, password string) (int, error) {
	c, err := dial(cfg, password)
	if err != nil {
		return 0, err
	}
	defer c.Logout()
	mb, err := c.Select("INBOX", true)
	if err != nil {
		return 0, fmt.Errorf("signed in, but the inbox did not open: %v", err)
	}
	return int(mb.Messages), nil
}

type Source struct {
	Cfg        Config
	S          *store.Store
	Publish    func(*store.Event) (bool, error)
	wasHealthy bool
}

func (s *Source) key(k string) string { return "imap." + s.Cfg.User + "." + k }

func (s *Source) health(state, detail string) {
	s.S.SetJSON(s.key("health"), map[string]string{"state": state, "detail": detail, "at": store.Now()})
}

// Run keeps the connection alive until stop closes. Errors back off from 5 seconds to 5 minutes.
func (s *Source) Run(stop <-chan struct{}) {
	wait := 5 * time.Second
	for {
		err := s.session(stop)
		select {
		case <-stop:
			return
		default:
		}
		if s.wasHealthy { // the last session worked: the next problem starts from a short wait again
			wait, s.wasHealthy = 5*time.Second, false
		}
		if err != nil {
			s.health("error", err.Error())
			s.S.Log("error", "email", "connection lost", map[string]any{"account": s.Cfg.User, "error": err.Error(), "retry_in_s": int(wait.Seconds())})
		}
		select {
		case <-stop:
			return
		case <-time.After(wait):
		}
		if wait < 5*time.Minute {
			wait *= 2
		}
	}
}

func (s *Source) session(stop <-chan struct{}) error {
	var password string
	if s.Cfg.OAuthClientID == "" {
		var err error
		password, err = osx.GetSecret("imap:" + s.Cfg.User)
		if err != nil {
			return fmt.Errorf("email password is missing from the Keychain. Run: landline setup")
		}
	}
	c, err := dial(s.Cfg, password)
	if err != nil {
		return err
	}
	defer c.Logout()
	mb, err := c.Select("INBOX", true) // read-only: Landline never changes flags
	if err != nil {
		return err
	}
	// A new UIDVALIDITY means old UIDs are meaningless. Start again from now, and say so.
	valid := strconv.FormatUint(uint64(mb.UidValidity), 10)
	if old := s.S.Get(s.key("uidvalidity")); old != valid {
		if old != "" {
			s.S.Log("warn", "email", "mailbox was rebuilt by the server; starting from now", map[string]any{"account": s.Cfg.User})
		}
		last := uint32(0)
		if mb.UidNext > 0 { // a server that sends no UIDNEXT must not wrap this to the largest number
			last = mb.UidNext - 1
		} else if mb.Messages > 0 {
			// Server omitted UIDNEXT: fetch the current max UID so we don't import the whole inbox on a fresh cursor.
			maxUID, merr := maxInboxUID(c, mb.Messages)
			if merr != nil {
				return merr
			}
			last = maxUID
		}
		s.S.Set(s.key("uidvalidity"), valid)
		s.S.Set(s.key("last_uid"), strconv.FormatUint(uint64(last), 10))
	}
	s.S.Log("info", "email", "connected", map[string]any{"account": s.Cfg.User, "inbox": mb.Messages})
	for {
		if err := s.fetchNew(c); err != nil {
			return err
		}
		s.health("ok", "waiting for mail")
		s.wasHealthy = true
		refresh := time.NewTimer(9 * time.Minute) // a new IDLE well before servers end one (about 29 minutes); it also proves the connection is alive
		updates := make(chan client.Update, 32)
		c.Updates = updates
		idleStop, done := make(chan struct{}), make(chan error, 1)
		// The command timeout must not apply while idling: IDLE is silent by design, and a 60-second timeout
		// closed the connection every minute (seen on Gmail). A dead connection is caught by TCP keepalive and by
		// the refresh below, which must get an answer within 30 seconds.
		c.Timeout = 0
		go func() { done <- c.Idle(idleStop, nil) }()
		endIdle := func() error {
			close(idleStop)
			select {
			case err := <-done:
				c.Timeout = 60 * time.Second
				return err
			case <-time.After(30 * time.Second):
				return fmt.Errorf("the mail server did not answer; reconnecting")
			}
		}
		woke := false
		for !woke {
			select {
			case <-stop:
				endIdle()
				return nil
			case err := <-done:
				c.Timeout = 60 * time.Second
				c.Updates = nil
				if err != nil {
					return err
				}
				woke = true
				idleStop = nil
			case <-refresh.C:
				if err := endIdle(); err != nil {
					return err
				}
				woke = true
			case u := <-updates:
				if _, ok := u.(*client.MailboxUpdate); ok {
					if err := endIdle(); err != nil {
						return err
					}
					woke = true
				}
			}
		}
		refresh.Stop()
		c.Updates = nil
	}
}

func maxInboxUID(c *client.Client, messages uint32) (uint32, error) {
	if messages > 0 {
		set := new(imap.SeqSet)
		set.AddNum(messages)
		msgs, done := make(chan *imap.Message, 2), make(chan error, 1)
		go func() {
			done <- c.Fetch(set, []imap.FetchItem{imap.FetchUid}, msgs)
		}()
		var maxUID uint32
		for m := range msgs {
			if m.Uid > maxUID {
				maxUID = m.Uid
			}
		}
		if err := <-done; err == nil && maxUID > 0 {
			return maxUID, nil
		}
	}
	uids, err := c.UidSearch(imap.NewSearchCriteria())
	if err != nil {
		return 0, err
	}
	var maxUID uint32
	for _, u := range uids {
		if u > maxUID {
			maxUID = u
		}
	}
	return maxUID, nil
}

var reTags = regexp.MustCompile(`(?s)<(script|style)[^>]*>.*?</(script|style)>|<[^>]+>`)
var reSpace = regexp.MustCompile(`[ \t]+|\n{3,}`)
var reSubj = regexp.MustCompile(`(?i)^((re|fwd?|aw):\s*)+`)

func (s *Source) fetchNew(c *client.Client) error {
	last64, _ := strconv.ParseUint(s.S.Get(s.key("last_uid")), 10, 32)
	last := uint32(last64)
	set := new(imap.SeqSet)
	set.AddRange(last+1, 0)
	section := &imap.BodySectionName{Peek: true}
	msgs, done := make(chan *imap.Message, 16), make(chan error, 1)
	go func() {
		done <- c.UidFetch(set, []imap.FetchItem{imap.FetchUid, imap.FetchEnvelope, imap.FetchInternalDate, section.FetchItem()}, msgs)
	}()
	maxUID := last
	var saveErr error
	for m := range msgs {
		if m.Uid <= last { // "n:*" always returns the newest message, even when it is older than n
			continue
		}
		if saveErr != nil {
			continue // keep reading so the fetch can end; the cursor stays before the unsaved message
		}
		if m.Uid > maxUID {
			maxUID = m.Uid
		}
		e := s.toEvent(m, section)
		if _, err := s.Publish(e); err != nil {
			s.S.Log("error", "email", "event not saved", map[string]any{"uid": m.Uid, "error": err.Error()})
			saveErr, maxUID = err, m.Uid-1 // do not move the cursor past an unsaved message
		}
	}
	if err := <-done; err != nil {
		return err
	}
	if saveErr != nil {
		if maxUID > last {
			s.S.Set(s.key("last_uid"), strconv.FormatUint(uint64(maxUID), 10))
		}
		return saveErr
	}
	if maxUID > last {
		s.S.Set(s.key("last_uid"), strconv.FormatUint(uint64(maxUID), 10))
	}
	return nil
}

func formatIMAPAddrs(addrs []*imap.Address) string {
	parts := make([]string, 0, len(addrs))
	for _, a := range addrs {
		addr := a.Address()
		if addr == "" {
			continue
		}
		if a.PersonalName != "" {
			parts = append(parts, a.PersonalName+" <"+addr+">")
		} else {
			parts = append(parts, addr)
		}
	}
	return strings.Join(parts, ", ")
}

func (s *Source) toEvent(m *imap.Message, section *imap.BodySectionName) *store.Event {
	e := &store.Event{Source: "email", Kind: "message", Meta: map[string]string{"account": s.Cfg.User, "uid": fmt.Sprint(m.Uid)}}
	e.At = m.InternalDate.UTC().Format(time.RFC3339)
	if env := m.Envelope; env != nil {
		e.Subject = env.Subject
		e.Idem = firstNonEmpty(env.MessageId, fmt.Sprintf("%s/%d", s.Cfg.User, m.Uid))
		if len(env.From) > 0 {
			e.Actor, e.ActorName = env.From[0].Address(), env.From[0].PersonalName
		}
		if to := formatIMAPAddrs(env.To); to != "" {
			e.Meta["to"] = store.Clip(to, 500)
		}
		if cc := formatIMAPAddrs(env.Cc); cc != "" {
			e.Meta["cc"] = store.Clip(cc, 500)
		}
		if rt := formatIMAPAddrs(env.ReplyTo); rt != "" {
			e.Meta["reply_to"] = store.Clip(rt, 300)
		}
		e.Conversation = strings.TrimSpace(reSubj.ReplaceAllString(env.Subject, ""))
	}
	body := m.GetBody(section)
	if body == nil {
		return e
	}
	mr, err := mail.CreateReader(body)
	if err != nil {
		return e
	}
	h := mr.Header
	if h.Get("List-Unsubscribe") != "" {
		e.Meta["list_unsubscribe"] = "1"
	}
	if p := h.Get("Precedence"); p != "" {
		e.Meta["precedence"] = p
	}
	if a := h.Get("Auto-Submitted"); a != "" && !strings.EqualFold(a, "no") {
		e.Meta["auto_submitted"] = "1"
	}
	type attMeta struct {
		Filename string `json:"filename"`
		MimeType string `json:"mime_type"`
	}
	text, htmlBody, attachments := "", "", 0
	var attList []attMeta
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		switch ph := p.Header.(type) {
		case *mail.InlineHeader:
			ct, _, _ := ph.ContentType()
			b, _ := io.ReadAll(io.LimitReader(p.Body, 256<<10))
			switch ct {
			case "text/plain":
				text += string(b)
			case "text/html":
				htmlBody += string(b)
			case "text/calendar":
				e.Meta["calendar"] = "1"
			}
		case *mail.AttachmentHeader:
			attachments++
			name, _ := ph.Filename()
			ct, _, _ := ph.ContentType()
			if strings.HasSuffix(strings.ToLower(name), ".ics") {
				e.Meta["calendar"] = "1"
			} else if len(attList) < 20 {
				attList = append(attList, attMeta{Filename: store.Clip(name, 200), MimeType: strings.ToLower(ct)})
			}
		}
	}
	if strings.TrimSpace(text) == "" && htmlBody != "" {
		text = html.UnescapeString(reTags.ReplaceAllString(htmlBody, " "))
	}
	e.Text = strings.TrimSpace(reSpace.ReplaceAllStringFunc(text, func(m string) string {
		if strings.Contains(m, "\n") {
			return "\n\n"
		}
		return " "
	}))
	if attachments > 0 {
		e.Meta["attachments"] = fmt.Sprint(attachments)
	}
	if len(attList) > 0 {
		if b, err := json.Marshal(attList); err == nil {
			e.Meta["attachment_list"] = string(b)
		}
	}
	return e
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// oauthToken gets a fresh Google access token for the mailbox from the refresh token in the Keychain.
func oauthToken(cfg Config) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tok, err := gmailapi.AccessToken(ctx, gmailapi.Config{Email: cfg.User, ClientID: cfg.OAuthClientID, Mode: "imap"},
		gmailapi.Secrets{Get: osx.GetSecret, Set: osx.SetSecret})
	if err != nil {
		return "", fmt.Errorf("Google sign-in for %s is not usable (%v). Run: landline setup --email %s --oauth", cfg.User, err, cfg.User)
	}
	return tok, nil
}

// xoauth2 is the SASL mechanism Gmail uses for OAuth sign-in on IMAP and SMTP.
type xoauth2 struct{ user, token string }

func (a *xoauth2) Start() (string, []byte, error) {
	return "XOAUTH2", []byte("user=" + a.user + "\x01auth=Bearer " + a.token + "\x01\x01"), nil
}

// Next answers the server's error challenge with an empty reply, as the protocol requires; the server then fails the sign-in.
func (a *xoauth2) Next(challenge []byte) ([]byte, error) { return []byte{}, nil }
