package imapsrc

// A real IMAP server and a real SMTP server run in this test process, on loopback, with TLS and a private
// certificate authority. The production client code talks to them over the network exactly as it talks to
// Gmail: TLS, LOGIN, SELECT, IDLE, UID FETCH, SEARCH, STARTTLS, AUTH, DATA. Nothing in the client is replaced.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend"
	"github.com/emersion/go-imap/backend/memory"
	imapserver "github.com/emersion/go-imap/server"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/delty/landline/internal/store"
)

// ---- test certificate authority ----

func testTLS(t *testing.T) *tls.Config {
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "landline test CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "127.0.0.1"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, caTpl, &key.PublicKey, caKey)
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600)
	t.Setenv("LANDLINE_TEST_CA", caFile)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
}

// ---- IMAP server: the library's in-memory backend, plus the "new mail" push that a real server sends ----

type pushBackend struct {
	*memory.Backend
	updates chan backend.Update
}

func (b *pushBackend) Updates() <-chan backend.Update { return b.updates }

// deliver puts one message in the inbox and tells idling clients, as a real server does.
func (b *pushBackend) deliver(t *testing.T, raw string) {
	u, _ := b.Backend.Login(nil, "username", "password")
	mbox, _ := u.GetMailbox("INBOX")
	if err := mbox.CreateMessage(nil, time.Now(), strings.NewReader(strings.ReplaceAll(raw, "\n", "\r\n"))); err != nil {
		t.Fatal(err)
	}
	st, _ := mbox.Status([]imap.StatusItem{imap.StatusMessages})
	var upd backend.Update = &backend.MailboxUpdate{Update: backend.NewUpdate("username", "INBOX"), MailboxStatus: st}
	b.updates <- upd
}

func startIMAP(t *testing.T, tc *tls.Config) (*pushBackend, int) {
	be := &pushBackend{memory.New(), make(chan backend.Update, 8)}
	srv := imapserver.New(be)
	srv.TLSConfig = tc
	l, err := tls.Listen("tcp", "127.0.0.1:0", tc)
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return be, l.Addr().(*net.TCPAddr).Port
}

// ---- SMTP server ----

type smtpBackend struct {
	mu       sync.Mutex
	got      []string
	rcpts    []string
	dropAt   string // "after-data": close the connection before the final reply, as a broken network does
	refuseTo string
}

func (b *smtpBackend) NewSession(c *smtp.Conn) (smtp.Session, error) {
	return &smtpSession{b: b, c: c}, nil
}

type smtpSession struct {
	b    *smtpBackend
	c    *smtp.Conn
	auth bool
}

func (s *smtpSession) AuthMechanisms() []string { return []string{sasl.Plain} }
func (s *smtpSession) Auth(mech string) (sasl.Server, error) {
	return sasl.NewPlainServer(func(identity, user, pass string) error {
		if user != "username" || pass != "password" {
			return errors.New("bad credentials")
		}
		s.auth = true
		return nil
	}), nil
}
func (s *smtpSession) Mail(from string, _ *smtp.MailOptions) error {
	if !s.auth {
		return smtp.ErrAuthRequired
	}
	return nil
}
func (s *smtpSession) Rcpt(to string, _ *smtp.RcptOptions) error {
	if to == s.b.refuseTo {
		return &smtp.SMTPError{Code: 550, Message: "no such user"}
	}
	s.b.mu.Lock()
	s.b.rcpts = append(s.b.rcpts, to)
	s.b.mu.Unlock()
	return nil
}
func (s *smtpSession) Data(r io.Reader) error {
	raw, _ := io.ReadAll(r)
	s.b.mu.Lock()
	s.b.got = append(s.b.got, string(raw))
	drop := s.b.dropAt == "after-data"
	s.b.mu.Unlock()
	if drop {
		s.c.Conn().Close()
	}
	return nil
}
func (s *smtpSession) Reset()        {}
func (s *smtpSession) Logout() error { return nil }

func startSMTP(t *testing.T, tc *tls.Config) (*smtpBackend, int) {
	be := &smtpBackend{}
	srv := smtp.NewServer(be)
	srv.Domain, srv.TLSConfig, srv.AllowInsecureAuth = "127.0.0.1", tc, false
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return be, l.Addr().(*net.TCPAddr).Port
}

// ---- the tests ----

type captured struct {
	mu  sync.Mutex
	evs []store.Event
	err error // when set, Publish fails: a full disk
}

func (c *captured) publish(e *store.Event) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return false, c.err
	}
	c.evs = append(c.evs, *e)
	return true, nil
}
func (c *captured) wait(t *testing.T, n int) []store.Event {
	for i := 0; i < 200; i++ {
		c.mu.Lock()
		if len(c.evs) >= n {
			out := append([]store.Event{}, c.evs...)
			c.mu.Unlock()
			return out
		}
		c.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("waited 10 s for %d events, have %d", n, len(c.evs))
	return nil
}

const plain = `From: Maya Rao <maya@example.com>
To: username@example.com
Subject: =?utf-8?q?Dinner_Friday=3F_=F0=9F=8D=9D?=
Message-ID: <m1@example.com>
Date: Wed, 25 Nov 2026 10:00:00 +0000
Content-Type: text/plain; charset=utf-8

Still on for 7? LIVE-MARKER-1
`

const newsletter = `From: Deals <news@shop.example>
To: username@example.com
Subject: 40% off everything
Message-ID: <n1@shop.example>
List-Unsubscribe: <mailto:u@shop.example>
Precedence: bulk
MIME-Version: 1.0
Content-Type: multipart/alternative; boundary=b1

--b1
Content-Type: text/html; charset=iso-8859-1
Content-Transfer-Encoding: quoted-printable

<html><style>p{color:red}</style><body><p>Caf=E9 sale <b>today</b></p><script>alert(1)</script></body></html>
--b1--
`

const invite = `From: Dana <dana@example.com>
To: username@example.com
Subject: Invitation: Lease review
Message-ID: <i1@example.com>
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary=b2

--b2
Content-Type: text/plain

See the invite.
--b2
Content-Type: text/calendar; method=REQUEST

BEGIN:VCALENDAR
END:VCALENDAR
--b2
Content-Type: application/pdf
Content-Disposition: attachment; filename="lease.pdf"
Content-Transfer-Encoding: base64

JVBERi0=
--b2--
`

func setup(t *testing.T) (*pushBackend, *smtpBackend, Config, *store.Store) {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-mail")
	tc := testTLS(t)
	ib, iport := startIMAP(t, tc)
	sb, sport := startSMTP(t, tc)
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })
	return ib, sb, Config{Host: "127.0.0.1", Port: iport, User: "username", From: "username@example.com", SMTPHost: "127.0.0.1", SMTPPort: sport}, st
}

func TestSignInAndWrongPassword(t *testing.T) {
	_, _, cfg, _ := setup(t)
	n, err := Check(cfg, "password")
	if err != nil || n != 1 { // the library's backend starts with one message
		t.Fatalf("sign-in: %d %v", n, err)
	}
	if _, err := Check(cfg, "wrong"); err == nil || !strings.Contains(err.Error(), "sign-in refused") {
		t.Fatalf("wrong password: %v", err)
	}
	t.Setenv("LANDLINE_TEST_CA", "") // without the test root the certificate must be refused
	if _, err := Check(cfg, "password"); err == nil {
		t.Fatal("an untrusted certificate was accepted")
	}
}

func TestNewMailArrivesThroughIdle(t *testing.T) {
	ib, _, cfg, st := setup(t)
	if err := osxSet("imap:"+cfg.User, "password"); err != nil {
		t.Skip("no Keychain in this environment: ", err)
	}
	defer osxDel("imap:" + cfg.User)
	cap := &captured{}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { (&Source{Cfg: cfg, S: st, Publish: cap.publish}).Run(stop); close(done) }()
	defer func() { close(stop); <-done }()
	waitHealth(t, st, cfg.User, "ok")
	if n := len(cap.evs); n != 0 {
		t.Fatalf("old mail was imported: %d events (Landline must start from now)", n)
	}
	ib.deliver(t, plain)
	evs := cap.wait(t, 1)
	e := evs[0]
	if e.Actor != "maya@example.com" || e.ActorName != "Maya Rao" || !strings.Contains(e.Subject, "Dinner Friday? 🍝") || !strings.Contains(e.Text, "LIVE-MARKER-1") || e.Idem != "<m1@example.com>" {
		t.Fatalf("event is wrong: %+v", e)
	}
	ib.deliver(t, newsletter)
	ib.deliver(t, invite)
	evs = cap.wait(t, 3)
	n, i := evs[1], evs[2]
	if n.Meta["list_unsubscribe"] != "1" || !strings.EqualFold(n.Meta["precedence"], "bulk") || !strings.Contains(n.Text, "Café sale today") || strings.Contains(n.Text, "alert(") || strings.Contains(n.Text, "color:red") {
		t.Fatalf("newsletter: meta %v text %q", n.Meta, n.Text)
	}
	if i.Meta["calendar"] != "1" || i.Meta["attachments"] != "1" {
		t.Fatalf("invite: meta %v", i.Meta)
	}
}

func TestSaveFailureDoesNotMoveTheCursorAndRecovers(t *testing.T) {
	ib, _, cfg, st := setup(t)
	if err := osxSet("imap:"+cfg.User, "password"); err != nil {
		t.Skip("no Keychain in this environment: ", err)
	}
	defer osxDel("imap:" + cfg.User)
	cap := &captured{}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { (&Source{Cfg: cfg, S: st, Publish: cap.publish}).Run(stop); close(done) }()
	defer func() { close(stop); <-done }()
	waitHealth(t, st, cfg.User, "ok")
	cap.mu.Lock()
	cap.err = errors.New("disk full")
	cap.mu.Unlock()
	ib.deliver(t, plain)
	ib.deliver(t, invite)
	waitHealth(t, st, cfg.User, "error") // the session ends with the save error; it must not hang
	cap.mu.Lock()
	cap.err = nil
	cap.mu.Unlock()
	evs := cap.wait(t, 2) // after the reconnect both messages arrive: none was skipped
	if evs[0].Idem != "<m1@example.com>" || evs[1].Idem != "<i1@example.com>" {
		t.Fatalf("messages after recovery: %q %q", evs[0].Idem, evs[1].Idem)
	}
}

func TestSearchAndRead(t *testing.T) {
	ib, _, cfg, _ := setup(t)
	ib.deliver(t, plain)
	ib.deliver(t, newsletter)
	hits, err := Search(cfg, "password", "LIVE-MARKER-1", 10)
	if err != nil || len(hits) != 1 || hits[0].Actor != "maya@example.com" {
		t.Fatalf("search: %d %v", len(hits), err)
	}
	full, err := Read(cfg, "password", hits[0].ID)
	if err != nil || !strings.Contains(full.Text, "Still on for 7?") {
		t.Fatalf("read: %v %v", full, err)
	}
	if _, err := Read(cfg, "password", "uid:99999"); err == nil {
		t.Fatal("a missing message must be an error")
	}
	if _, err := Read(cfg, "password", "not-an-id"); err == nil {
		t.Fatal("a bad id must be an error")
	}
}

func TestSendOverSMTP(t *testing.T) {
	_, sb, cfg, _ := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id, err := Send(ctx, cfg, "password", "Alice Example <alice@example.com>, bob@example.com", "Hällo 🙂 from Landline", "Line one\nLine two", "<m1@example.com>")
	if err != nil || id == "" {
		t.Fatalf("send: %q %v", id, err)
	}
	msg := sb.got[0]
	for _, want := range []string{"Subject: =?utf-8?q?H=C3=A4llo", "In-Reply-To: <m1@example.com>", "Message-ID: " + id, "Line one\r\nLine two", `"Alice Example" <alice@example.com>`} {
		if !strings.Contains(msg, want) {
			t.Errorf("the message on the wire lacks %q:\n%s", want, msg)
		}
	}
	if strings.Join(sb.rcpts, ",") != "alice@example.com,bob@example.com" {
		t.Errorf("recipients: %v", sb.rcpts)
	}
	if _, err := Send(ctx, cfg, "wrong", "a@example.com", "s", "t", ""); err == nil || !strings.Contains(err.Error(), "sign-in refused") {
		t.Errorf("wrong password: %v", err)
	}
	if _, err := Send(ctx, cfg, "password", "a@example.com\r\nBcc: evil@example.com", "s", "t", ""); err == nil {
		t.Error("a line break in the recipient was accepted")
	}
	if _, err := Send(ctx, cfg, "password", "a@example.com", "s\r\nBcc: evil@example.com", "t", ""); err == nil {
		t.Error("a line break in the subject was accepted")
	}
	sb.refuseTo = "nobody@example.com"
	if _, err := Send(ctx, cfg, "password", "nobody@example.com", "s", "t", ""); err == nil || errors.Is(err, ErrUncertain) {
		t.Errorf("a refused recipient is a clean failure, not uncertain: %v", err)
	}
}

func TestSendThatLosesTheConnectionIsUncertain(t *testing.T) {
	_, sb, cfg, _ := setup(t)
	sb.dropAt = "after-data"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := Send(ctx, cfg, "password", "a@example.com", "s", "the server has this text", "")
	if !errors.Is(err, ErrUncertain) {
		t.Fatalf("the server took the body and the connection died: this must be uncertain, got %v", err)
	}
	if len(sb.got) != 1 {
		t.Fatalf("server received %d messages", len(sb.got))
	}
}

func TestSendHonorsTheDeadline(t *testing.T) {
	_, _, cfg, _ := setup(t)
	l, _ := net.Listen("tcp", "127.0.0.1:0") // a server that accepts and then says nothing
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	cfg.SMTPPort = l.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Send(ctx, cfg, "password", "a@example.com", "s", "t", ""); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("a silent server must fail at the deadline: %v after %s", err, time.Since(start))
	}
}

func waitHealth(t *testing.T, st *store.Store, user, want string) {
	for i := 0; i < 300; i++ {
		h := map[string]string{}
		if st.GetJSON("imap."+user+".health", &h); h["state"] == want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("health never became %q", want)
}

func TestHTMLUnescapeAndXOAuth2NoPasswordRequired(t *testing.T) {
	ib, _, cfg, st := setup(t)
	htmlMail := "From: Shop <shop@example.com>\nTo: username@example.com\nDate: Mon, 01 Dec 2026 10:00:00 +0000\nSubject: Receipt\nMessage-ID: <html1@example.com>\nMIME-Version: 1.0\nContent-Type: text/html; charset=utf-8\n\n<p>AT&amp;T &lt;paid&gt; &#39;ok&#39;</p>\n"
	ib.deliver(t, htmlMail)
	hits, err := Search(cfg, "password", "paid", 5)
	if err != nil || len(hits) != 1 || hits[0].Text != "AT&T <paid> 'ok'" {
		t.Fatalf("HTML unescape: hits=%+v err=%v", hits, err)
	}
	// XOAUTH2 must not fail with "email password is missing from the Keychain" when OAuthClientID is set.
	oauthCfg := cfg
	oauthCfg.OAuthClientID = "test-client-id"
	osxDel("imap:" + oauthCfg.User)
	src := &Source{Cfg: oauthCfg, S: st, Publish: func(*store.Event) (bool, error) { return true, nil }}
	err = src.session(make(chan struct{}))
	if err == nil {
		t.Fatal("expected OAuth token error without OAuth secret")
	}
	if strings.Contains(err.Error(), "email password is missing") {
		t.Fatalf("XOAUTH2 must not require imap password in Keychain; got: %v", err)
	}
}
