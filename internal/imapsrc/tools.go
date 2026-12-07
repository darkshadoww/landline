package imapsrc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap"

	"github.com/delty/landline/internal/store"
)

func fetch(cfg Config, password string, uids []uint32) ([]store.Event, error) {
	c, err := dial(cfg, password)
	if err != nil {
		return nil, err
	}
	defer c.Logout()
	if _, err := c.Select("INBOX", true); err != nil {
		return nil, err
	}
	return fetchOn(cfg, c, uids)
}

func fetchOn(cfg Config, c interface {
	UidFetch(*imap.SeqSet, []imap.FetchItem, chan *imap.Message) error
}, uids []uint32) ([]store.Event, error) {
	out := []store.Event{}
	if len(uids) == 0 {
		return out, nil
	}
	set := new(imap.SeqSet)
	set.AddNum(uids...)
	section := &imap.BodySectionName{Peek: true}
	msgs, done := make(chan *imap.Message, 16), make(chan error, 1)
	go func() {
		done <- c.UidFetch(set, []imap.FetchItem{imap.FetchUid, imap.FetchEnvelope, imap.FetchInternalDate, section.FetchItem()}, msgs)
	}()
	src := &Source{Cfg: cfg}
	for m := range msgs {
		e := src.toEvent(m, section)
		e.ID = fmt.Sprintf("uid:%d", m.Uid)
		out = append(out, *e)
	}
	if err := <-done; err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 { // newest first
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// Search finds inbox mail by words (server-side TEXT search). Newest first. Text is cut to keep results small.
func Search(cfg Config, password, query string, limit int) ([]store.Event, error) {
	c, err := dial(cfg, password)
	if err != nil {
		return nil, err
	}
	defer c.Logout()
	if _, err := c.Select("INBOX", true); err != nil {
		return nil, err
	}
	crit := imap.NewSearchCriteria()
	if strings.TrimSpace(query) != "" {
		crit.Text = []string{query}
	}
	uids, err := c.UidSearch(crit)
	if err != nil {
		return nil, err
	}
	if len(uids) > limit {
		uids = uids[len(uids)-limit:]
	}
	evs, err := fetchOn(cfg, c, uids)
	for i := range evs {
		if len(evs[i].Text) > 500 {
			evs[i].Text = store.Clip(evs[i].Text, 500) + "…"
		}
	}
	return evs, err
}

// Read returns one message in full. id is the "uid:N" value from a search result or an event's meta uid.
func Read(cfg Config, password, id string) (*store.Event, error) {
	n, err := strconv.ParseUint(strings.TrimPrefix(id, "uid:"), 10, 32)
	if err != nil {
		return nil, fmt.Errorf("id must look like uid:123")
	}
	evs, err := fetch(cfg, password, []uint32{uint32(n)})
	if err != nil {
		return nil, err
	}
	if len(evs) == 0 {
		return nil, fmt.Errorf("no message with that id in the inbox")
	}
	return &evs[0], nil
}

// SMTPHost guesses the submission server from the IMAP host.
func SMTPHost(cfg Config) string {
	switch {
	case cfg.SMTPHost != "":
		return cfg.SMTPHost
	case strings.Contains(cfg.Host, "gmail"):
		return "smtp.gmail.com"
	case strings.Contains(cfg.Host, "mail.me.com"):
		return "smtp.mail.me.com"
	case strings.Contains(cfg.Host, "office365"):
		return "smtp.office365.com"
	}
	return strings.Replace(cfg.Host, "imap.", "smtp.", 1)
}

// ErrUncertain means the server may have taken the message. The caller must not send it again blindly.
var ErrUncertain = errors.New("the mail server may have accepted the message, but the connection ended before it confirmed")

// Send submits a plain-text mail over SMTP with STARTTLS. It returns the Message-ID it used.
// Every step honors ctx. An error before the body is sent means nothing left; an error after it is ErrUncertain.
func Send(ctx context.Context, cfg Config, password, to, subject, text, inReplyTo string) (string, error) {
	if strings.ContainsAny(to+subject+inReplyTo, "\r\n") {
		return "", fmt.Errorf("line breaks are not allowed in the recipient or subject")
	}
	rcpts, err := mail.ParseAddressList(to) // accepts "Alice <a@b.com>, c@d.com"
	if err != nil || len(rcpts) == 0 {
		return "", fmt.Errorf("the recipient is not a valid address: %s", to)
	}
	toHeader := []string{}
	for _, r := range rcpts {
		toHeader = append(toHeader, r.String())
	}
	host := SMTPHost(cfg)
	from := cfg.From
	if from == "" {
		from = cfg.User
	}
	if !strings.Contains(from, "@") {
		return "", fmt.Errorf("the sender address %q is not an email address; set it with --from", from)
	}
	msgID := fmt.Sprintf("<%d.landline@%s>", time.Now().UnixNano(), from[strings.LastIndex(from, "@")+1:])
	h := "From: " + from + "\r\nTo: " + strings.Join(toHeader, ", ") + "\r\nSubject: " + mime.QEncoding.Encode("utf-8", subject) + "\r\nMessage-ID: " + msgID +
		"\r\nDate: " + time.Now().Format(time.RFC1123Z) + "\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n"
	if inReplyTo != "" {
		h += "In-Reply-To: " + inReplyTo + "\r\nReferences: " + inReplyTo + "\r\n"
	}
	body := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
	port := cfg.SMTPPort
	if port == 0 {
		port = 587
	}
	addr := fmt.Sprintf("%s:%d", host, port)
	var conn net.Conn
	if port == 465 {
		conn, err = (&tls.Dialer{NetDialer: &net.Dialer{Timeout: 15 * time.Second}, Config: tlsConfig(host)}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return "", fmt.Errorf("cannot reach %s:%d (%v)", host, port, err)
	}
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	} else {
		conn.SetDeadline(time.Now().Add(45 * time.Second))
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return "", err
	}
	defer c.Close()
	if port != 465 {
		if err := c.StartTLS(tlsConfig(host)); err != nil {
			return "", err
		}
	}
	var auth smtp.Auth = smtp.PlainAuth("", cfg.User, password, host)
	if cfg.OAuthClientID != "" {
		token, terr := oauthToken(cfg)
		if terr != nil {
			return "", terr
		}
		auth = &smtpXOAuth2{cfg.User, token}
	}
	if err := c.Auth(auth); err != nil {
		return "", fmt.Errorf("sign-in refused by %s: %v", host, err)
	}
	if err := c.Mail(from); err != nil {
		return "", err
	}
	for _, r := range rcpts {
		if err := c.Rcpt(r.Address); err != nil {
			return "", err
		}
	}
	w, err := c.Data()
	if err != nil {
		return "", err
	}
	if _, err := w.Write([]byte(h + "\r\n" + body + "\r\n")); err != nil {
		return msgID, fmt.Errorf("%w: %v", ErrUncertain, err)
	}
	if err := w.Close(); err != nil { // the final reply to DATA: without it nobody knows whether the server took the mail
		var perr *textproto.Error
		if errors.As(err, &perr) && perr.Code >= 500 {
			return "", fmt.Errorf("the mail server refused the message: %v", err)
		}
		return msgID, fmt.Errorf("%w: %v", ErrUncertain, err)
	}
	c.Quit() // the message is accepted; an error while saying goodbye changes nothing
	return msgID, nil
}

// smtpXOAuth2 is XOAUTH2 for net/smtp. It is only ever used after STARTTLS.
type smtpXOAuth2 struct{ user, token string }

func (a *smtpXOAuth2) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("refusing to send an OAuth token over a connection without TLS")
	}
	return "XOAUTH2", []byte("user=" + a.user + "\x01auth=Bearer " + a.token + "\x01\x01"), nil
}
func (a *smtpXOAuth2) Next(fromServer []byte, more bool) ([]byte, error) {
	if more {
		return []byte{}, nil
	}
	return nil, nil
}
