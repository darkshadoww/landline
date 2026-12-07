// Package wa is the WhatsApp source. It runs one whatsmeow linked device with its own session store,
// publishes each live message as an event, and sends texts. History backfill is ignored: a new
// link starts from now. Only one process may use the session: New takes an exclusive lock on
// <home>/whatsapp.lock, and a second New on the same home is refused.
package wa

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	qrcode "github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	_ "modernc.org/sqlite"

	"github.com/delty/landline/internal/store"
)

type Client struct {
	path    string
	db      *sql.DB
	box     *sqlstore.Container
	publish func(*store.Event) (bool, error)
	// History stores one old message from the import after a link. Nil: the import is not saved.
	History func(*store.Event) (bool, error)
	log     func(level, msg string, data any)

	mu            sync.Mutex
	cli           *whatsmeow.Client
	state, detail string
	groups        map[types.JID]string // group subject cache
	sizes         map[types.JID]int    // people in the group, read with the subject
	pairMu        sync.Mutex           // one Pair at a time

	lock       *os.File          // exclusive flock on <home>/whatsapp.lock, held until Close
	unlinked   bool              // the phone removed this device: no reconnect until a new Pair
	fatal      bool              // fatal session state (StreamReplaced, TemporaryBan, ClientOutdated): no auto-reconnect
	resetMu    sync.Mutex        // serializes reset()
	resetDone  chan struct{}     // closed when an async LoggedOut reset finishes; guarded by mu
	receipts   map[string]string // message id -> "sent", "delivered", "read" or "revoked", for messages Landline sent
	receiptIDs []string          // insertion order, to bound the map
	ownSeen    map[string]bool   // message id -> one of the user's own devices confirmed it
	modesPath  string
	modes      map[string]string // group JID -> "mention_or_reply" or "none" ("all" is not stored)
	bg         sync.WaitGroup    // background work that Close waits for
}

// New opens (or creates) the session store at filepath.Join(home, "whatsapp.db"), mode 600.
// publish is the pipeline entry; log writes one debug line (never message text).
func New(home string, publish func(*store.Event) (bool, error), log func(level, msg string, data any)) (*Client, error) {
	if log == nil {
		log = func(string, string, any) {}
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, err
	}
	lock, err := lockHome(home)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			lock.Close() // closing the file releases the lock
		}
	}()
	path := filepath.Join(home, "whatsapp.db")
	// Create the file with mode 600 before SQLite does, so the session keys are never world-readable.
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		f.Close()
	}
	os.Chmod(path, 0o600)
	// whatsmeow refuses to run without foreign keys. The dialect name is "sqlite3"; the driver is modernc.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	c := &Client{path: path, db: db, publish: publish, log: log, groups: map[types.JID]string{}, sizes: map[types.JID]int{}, lock: lock,
		receipts: map[string]string{}, modesPath: filepath.Join(home, "whatsapp-groups.json")}
	c.modes = loadModes(c.modesPath)
	c.box = sqlstore.NewWithDB(db, "sqlite3", wlog{c})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.box.Upgrade(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("WhatsApp session store did not open: %v", err)
	}
	dev, err := c.box.GetFirstDevice(ctx) // a new, unsaved device when the store is empty
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("WhatsApp session did not load: %v", err)
	}
	for _, s := range []string{"-wal", "-shm"} {
		os.Chmod(path+s, 0o600)
	}
	// The name the phone shows under Linked devices.
	wastore.DeviceProps.Os = new("Landline")
	wastore.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()
	c.attach(dev)
	ok = true
	return c, nil
}

// attach builds the whatsmeow client for one device. The caller holds no lock.
func (c *Client) attach(dev *wastore.Device) {
	cli := whatsmeow.NewClient(dev, wlog{c})
	// WhatsApp sends a new linked device the recent chats. They are downloaded and saved as history (handle).
	cli.SynchronousAck = true // ack a message only after it is saved, so a crash loses nothing
	cli.AddEventHandlerWithSuccessStatus(c.handle)
	c.mu.Lock()
	c.cli = cli
	c.state, c.detail = "connecting", ""
	c.mu.Unlock()
}

func (c *Client) client() *whatsmeow.Client { c.mu.Lock(); defer c.mu.Unlock(); return c.cli }

func (c *Client) health(state, detail string) {
	c.mu.Lock()
	c.state, c.detail = state, detail
	c.mu.Unlock()
}

func (c *Client) setFatal(detail string) {
	c.mu.Lock()
	c.fatal = true
	c.state, c.detail = "error", detail
	c.mu.Unlock()
}

func (c *Client) isFatal() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fatal
}

// reset replaces the deleted device with a blank one, so a later Pair works in the same process.
func (c *Client) reset() {
	c.resetMu.Lock()
	defer c.resetMu.Unlock()
	c.client().Disconnect()
	c.attach(c.box.NewDevice())
	c.mu.Lock()
	c.fatal = false
	c.mu.Unlock()
}

func (c *Client) waitReset(ctx context.Context) error {
	c.mu.Lock()
	ch := c.resetDone
	c.mu.Unlock()
	if ch == nil {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Paired reports whether a device session exists in the store and has not been unlinked.
func (c *Client) Paired() bool {
	c.mu.Lock()
	unlinked := c.unlinked
	cli := c.cli
	c.mu.Unlock()
	return !unlinked && cli != nil && cli.Store.ID != nil
}

// Account is the own phone number in E.164, or "" when not paired.
func (c *Client) Account() string {
	if id := c.client().Store.ID; id != nil {
		return "+" + id.User
	}
	return ""
}

// Health returns "ok", "error", "not_paired" or "connecting", with a detail for people.
func (c *Client) Health() (state, detail string) {
	if c.isUnlinked() {
		return "not_paired", "unlinked from the phone"
	}
	if !c.Paired() {
		return "not_paired", "No WhatsApp device is linked"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == "ok" && !c.cli.IsLoggedIn() {
		return "connecting", "reconnecting"
	}
	return c.state, c.detail
}

// Pair connects and yields QR codes until the phone scans one or ctx ends. onQR gets the raw code
// and a 320 px PNG of it. A batch of codes lasts about two minutes; Pair then asks for a new batch.
func (c *Client) Pair(ctx context.Context, onQR func(code string, png []byte)) error {
	c.pairMu.Lock()
	defer c.pairMu.Unlock()
	for {
		if err := c.waitReset(ctx); err != nil {
			return err
		}
		if c.Paired() {
			return nil
		}
		cli := c.client()
		cli.Disconnect()
		// The QR channel must outlive a cancelled ctx by a moment, so it gets its own context.
		qctx, cancel := context.WithCancel(context.Background())
		ch, err := cli.GetQRChannel(qctx)
		if err == nil {
			err = cli.ConnectContext(ctx)
		}
		if err != nil {
			cancel()
			cli.Disconnect()
			return fmt.Errorf("cannot reach WhatsApp: %v", err)
		}
		again := false
		for !again {
			select {
			case <-ctx.Done():
				cancel()
				cli.Disconnect()
				return ctx.Err()
			case item, ok := <-ch:
				switch {
				case !ok || item.Event == whatsmeow.QRChannelTimeout.Event:
					again = true // all codes expired, or the socket dropped: start a new batch
				case item.Event == whatsmeow.QRChannelEventCode:
					png, err := qrcode.Encode(item.Code, qrcode.Medium, 320)
					if err != nil {
						c.log("error", "QR image not made", map[string]any{"error": err.Error()})
					}
					if onQR != nil {
						onQR(item.Code, png)
					}
				case item.Event == whatsmeow.QRChannelSuccess.Event:
					cancel()
					c.mu.Lock()
					c.unlinked = false
					c.fatal = false
					c.state, c.detail = "connecting", "linked; signing in"
					c.mu.Unlock()
					c.log("info", "paired", map[string]any{"account": c.Account()})
					return nil // whatsmeow reconnects by itself with the new session
				default:
					cancel()
					cli.Disconnect()
					if item.Error != nil {
						return fmt.Errorf("WhatsApp pairing failed: %v", item.Error)
					}
					return fmt.Errorf("WhatsApp pairing failed: %s", item.Event)
				}
			}
		}
		cancel()
		select {
		case <-ctx.Done():
			cli.Disconnect()
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// Run connects when paired, emits events, and returns when stop closes. whatsmeow reconnects by
// itself after a network drop; Run covers the rest (first connect, failed dials, a session that
// another client replaced) with a backoff from 5 seconds to 5 minutes. When not paired it waits.
func (c *Client) Run(stop <-chan struct{}) {
	defer func() { c.client().Disconnect() }()
	wait, next := 5*time.Second, time.Time{}
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for {
		cli := c.client()
		switch {
		case c.isUnlinked() || c.isFatal() || !c.Paired(): // no session, unlinked, or fatal session state: wait for user re-link, never redial
			wait, next = 5*time.Second, time.Time{}
		case cli.IsLoggedIn():
			wait, next = 5*time.Second, time.Time{}
		case cli.IsConnected() || time.Now().Before(next):
			// signing in, or waiting for the next try
		default:
			err := cli.Connect()
			if err != nil && !errors.Is(err, whatsmeow.ErrAlreadyConnected) {
				c.health("error", "cannot reach WhatsApp: "+err.Error())
				c.log("error", "connection failed", map[string]any{"error": err.Error(), "retry_in_s": int(wait.Seconds())})
			}
			// Also backs off after a clean dial, so a replaced session is not fought over every 3 seconds.
			next = time.Now().Add(wait)
			if wait < 5*time.Minute {
				wait *= 2
			}
		}
		select {
		case <-stop:
			return
		case <-tick.C:
		}
	}
}

// handle receives every whatsmeow event. It returns false only when a message was not saved,
// which holds back the ack so the server sends the message again.
func (c *Client) handle(evt any) bool {
	switch e := evt.(type) {
	case *events.Message:
		return c.message(e, false)
	case *events.HistorySync:
		c.history(e)
	case *events.Connected:
		acct := c.Account()
		c.mu.Lock()
		c.fatal = false
		c.state, c.detail = "ok", "connected as "+acct
		c.mu.Unlock()
		c.log("info", "connected", map[string]any{"account": acct})
	case *events.Disconnected:
		c.mu.Lock()
		ignore := c.fatal || c.unlinked
		if !ignore {
			c.state, c.detail = "connecting", "connection lost; reconnecting"
		}
		c.mu.Unlock()
		if !ignore {
			c.log("warn", "connection lost", nil)
		}
	case *events.LoggedOut:
		// The phone removed this device (or it expired after about two weeks offline). The library
		// has deleted the session; make a blank device so Pair can run again.
		// No reconnect follows: Run waits for a new Pair, and the process keeps running.
		done := make(chan struct{})
		c.mu.Lock()
		c.unlinked = true
		c.fatal = false
		c.state, c.detail = "not_paired", "unlinked from the phone"
		c.resetDone = done
		c.mu.Unlock()
		c.log("warn", "device was unlinked", map[string]any{"reason": e.Reason.String()})
		c.bg.Add(1)
		go func() {
			defer c.bg.Done()
			defer func() {
				c.mu.Lock()
				if c.resetDone == done {
					c.resetDone = nil
				}
				c.mu.Unlock()
				close(done)
			}()
			c.reset()
		}()
	case *events.Receipt:
		c.receipt(e)
	case *events.StreamReplaced:
		c.setFatal("Another program is using this WhatsApp session. Only one may run.")
		c.log("error", "session replaced by another client", nil)
	case *events.ClientOutdated:
		c.setFatal("WhatsApp rejected this client version. Update Landline.")
		c.log("error", "client outdated", nil)
	case *events.TemporaryBan:
		c.setFatal(e.String())
		c.log("error", "temporary ban", map[string]any{"code": int(e.Code), "expire_s": int(e.Expire.Seconds())})
	case *events.ConnectFailure:
		c.health("error", "WhatsApp refused the connection: "+e.Reason.String())
		c.log("error", "connect failure", map[string]any{"reason": e.Reason.String()})
	case *events.KeepAliveTimeout:
		c.log("warn", "keepalive timeout", map[string]any{"errors": e.ErrorCount})
	case *events.GroupInfo:
		if e.Name != nil {
			c.mu.Lock()
			c.groups[e.JID] = e.Name.Name
			c.mu.Unlock()
		}
	case *events.JoinedGroup:
		c.mu.Lock()
		c.groups[e.JID] = e.Name
		c.mu.Unlock()
	}
	// Everything else (history sync, presence, app state) is not an event for agents.
	return true
}

// history saves the recent chats that WhatsApp sends after a link. Each message goes through the same code as
// a new one, then to History, which stores it and wakes nobody. Messages older than 90 days are left out: the
// store deletes events of that age anyway.
func (c *Client) history(h *events.HistorySync) {
	if c.History == nil || h.Data == nil {
		return
	}
	cli, cutoff := c.client(), time.Now().AddDate(0, 0, -90)
	chats, saved := 0, 0
	for _, conv := range h.Data.GetConversations() {
		chat, err := types.ParseJID(conv.GetID())
		if err != nil {
			continue
		}
		if chat.Server == types.GroupServer {
			nonAD := chat.ToNonAD()
			c.mu.Lock()
			if name := strings.TrimSpace(conv.GetName()); name != "" {
				c.groups[nonAD] = name
			}
			if n := len(conv.GetParticipant()); n > 0 {
				c.sizes[nonAD] = n
			}
			c.mu.Unlock()
		}
		chats++
		for _, hm := range conv.GetMessages() {
			wm := hm.GetMessage()
			if wm == nil {
				continue
			}
			m, err := cli.ParseWebMessage(chat, wm)
			if err != nil || m.Info.Timestamp.Before(cutoff) {
				continue
			}
			if c.message(m, true) {
				saved++
			}
		}
	}
	c.log("info", "history imported", map[string]any{"type": h.Data.GetSyncType().String(), "chats": chats, "messages": saved})
}

func (c *Client) message(m *events.Message, old bool) bool {
	info, cli := m.Info, c.client()
	chat := info.Chat.ToNonAD()
	if chat == types.StatusBroadcastJID || chat.Server == types.NewsletterServer || info.Category == "peer" || m.Message == nil {
		return true
	}
	msg := m.Message // already unwrapped from ephemeral, view-once and similar containers
	var edit *waE2E.ProtocolMessage
	if pm := msg.GetProtocolMessage(); pm != nil {
		if pm.GetType() != waE2E.ProtocolMessage_MESSAGE_EDIT || pm.GetEditedMessage() == nil || pm.GetKey().GetID() == "" {
			return true // deletes, history-sync notices, key shares
		}
		edit = pm
	}
	e := &store.Event{Source: "whatsapp", Kind: "message", Idem: info.ID, ActorName: info.PushName,
		At: info.Timestamp.UTC().Format(time.RFC3339Nano), Meta: map[string]string{}}
	var cinfo *waE2E.ContextInfo
	if edit != nil { // a revision of an earlier message: the new text, and the id of the message it replaces
		e.Kind, e.Meta["edits"] = "edit", edit.GetKey().GetID()
		if e.Text, cinfo = content(edit.GetEditedMessage()); e.Text == "" {
			return true
		}
	} else if r := msg.GetReactionMessage(); r != nil {
		e.Kind, e.Bucket, e.Text = "reaction", "echo", r.GetText()
		e.Meta["target"] = r.GetKey().GetID()
		if e.Text == "" {
			e.Meta["removed"] = "1"
		}
	} else if e.Text, cinfo = content(msg); e.Text == "" {
		return true // nothing a person would see (key distribution, poll votes, unknown types)
	}
	if msg.ImageMessage != nil || msg.VideoMessage != nil || msg.PtvMessage != nil || msg.DocumentMessage != nil ||
		msg.AudioMessage != nil || msg.StickerMessage != nil || msg.LocationMessage != nil || msg.LiveLocationMessage != nil ||
		msg.ContactMessage != nil || msg.ContactsArrayMessage != nil {
		e.Meta["has_media"] = "1"
	}
	if msg.DocumentMessage != nil {
		if fn := strings.TrimSpace(msg.DocumentMessage.GetFileName()); fn != "" {
			e.Meta["attachment_name"] = store.Clip(fn, 200)
		}
		if mt := strings.TrimSpace(msg.DocumentMessage.GetMimetype()); mt != "" {
			e.Meta["attachment_mime"] = mt
		}
	}
	if info.IsFromMe {
		e.Bucket, e.Actor = "echo", c.Account()
		if e.Kind == "message" {
			e.Kind = "sent"
		}
	} else {
		e.Actor = c.phone(info.Sender, info.SenderAlt)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if info.IsGroup || chat.Server == types.GroupServer {
		e.Meta["group"] = "1"
		var name string
		if old {
			// During HistorySync, read only the cache seeded from conv.GetName() — never block on live RPCs.
			c.mu.Lock()
			name = c.groups[chat]
			c.mu.Unlock()
		} else {
			name = c.groupName(ctx, chat)
		}
		if name != "" {
			e.Meta["chat_name"] = name
		}
		c.mu.Lock()
		if n := c.sizes[chat]; n > 0 {
			e.Meta["members"] = strconv.Itoa(n)
		}
		c.mu.Unlock()
	} else if chat.Server == types.HiddenUserServer {
		// One person has two addresses. Use the phone-number JID when it is known, so the
		// conversation id does not change with the addressing mode.
		alt := info.SenderAlt
		if info.IsFromMe {
			alt = info.RecipientAlt
		}
		if alt.Server != types.DefaultUserServer {
			alt, _ = cli.Store.LIDs.GetPNForLID(ctx, chat)
		}
		if alt.Server == types.DefaultUserServer {
			chat = alt.ToNonAD()
		}
	}
	e.Conversation = chat.String()
	if !info.IsFromMe && cinfo != nil && c.aboutMe(cinfo) {
		e.Meta["mentions_me"] = "1"
	}
	if e.Kind == "edit" && (info.IsFromMe || (e.Meta["group"] == "1" && e.Meta["mentions_me"] != "1")) {
		e.Bucket = "echo" // only another person's direct edit or a group edit mentioning me is news
	}
	if old { // imported history: stored, never routed
		isNew, err := c.History(e)
		return err == nil && isNew
	}
	// Never drop messages before storing: preserve outgoing echoes and let History/Pipeline save muted/filtered
	// group traffic quietly so history search remains complete.
	if e.Meta["group"] == "1" && !info.IsFromMe {
		switch mode := c.GroupMode(e.Conversation); mode {
		case "none":
			e.Meta["group_mode"] = mode
			if c.History != nil {
				if _, err := c.History(e); err != nil {
					c.log("error", "event not saved", map[string]any{"id": info.ID, "chat": e.Conversation, "error": err.Error()})
					return false
				}
				return true
			}
			e.Bucket = "echo"
		case "mention_or_reply":
			if e.Meta["mentions_me"] != "1" {
				e.Meta["group_mode"] = mode
				if c.History != nil {
					if _, err := c.History(e); err != nil {
						c.log("error", "event not saved", map[string]any{"id": info.ID, "chat": e.Conversation, "error": err.Error()})
						return false
					}
					return true
				}
				e.Bucket = "echo"
			}
		}
	}
	if _, err := c.publish(e); err != nil {
		c.log("error", "event not saved", map[string]any{"id": info.ID, "chat": e.Conversation, "error": err.Error()})
		return false
	}
	return true
}

// content returns the visible text of a message and its reply context. Media without a caption
// gives a short placeholder.
func content(m *waE2E.Message) (string, *waE2E.ContextInfo) {
	or := func(s, placeholder string) string {
		if strings.TrimSpace(s) != "" {
			return s
		}
		return placeholder
	}
	switch {
	case m.GetConversation() != "":
		return m.GetConversation(), nil
	case m.ExtendedTextMessage != nil:
		return m.ExtendedTextMessage.GetText(), m.ExtendedTextMessage.GetContextInfo()
	case m.ImageMessage != nil:
		return or(m.ImageMessage.GetCaption(), "[image]"), m.ImageMessage.GetContextInfo()
	case m.VideoMessage != nil:
		return or(m.VideoMessage.GetCaption(), "[video]"), m.VideoMessage.GetContextInfo()
	case m.PtvMessage != nil:
		return "[video note]", m.PtvMessage.GetContextInfo()
	case m.DocumentMessage != nil:
		return or(m.DocumentMessage.GetCaption(), "[document]"), m.DocumentMessage.GetContextInfo()
	case m.AudioMessage != nil:
		if m.AudioMessage.GetPTT() {
			return "[voice message]", m.AudioMessage.GetContextInfo()
		}
		return "[audio]", m.AudioMessage.GetContextInfo()
	case m.StickerMessage != nil:
		return "[sticker]", m.StickerMessage.GetContextInfo()
	case m.LocationMessage != nil:
		return or(m.LocationMessage.GetName(), "[location]"), m.LocationMessage.GetContextInfo()
	case m.LiveLocationMessage != nil:
		return or(m.LiveLocationMessage.GetCaption(), "[live location]"), m.LiveLocationMessage.GetContextInfo()
	case m.ContactMessage != nil:
		return "[contact] " + m.ContactMessage.GetDisplayName(), m.ContactMessage.GetContextInfo()
	case m.ContactsArrayMessage != nil:
		return "[contacts]", m.ContactsArrayMessage.GetContextInfo()
	case m.PollCreationMessage != nil, m.PollCreationMessageV2 != nil, m.PollCreationMessageV3 != nil:
		p := m.PollCreationMessage
		if p == nil {
			p = m.PollCreationMessageV2
		}
		if p == nil {
			p = m.PollCreationMessageV3
		}
		return "[poll] " + p.GetName(), p.GetContextInfo()
	}
	return "", nil
}

// aboutMe is true when the user is mentioned, or when the message quotes the user's own message.
func (c *Client) aboutMe(ci *waE2E.ContextInfo) bool {
	st := c.client().Store
	mine := func(s string) bool {
		j, err := types.ParseJID(s)
		return err == nil && j.User != "" && ((st.ID != nil && j.User == st.ID.User) || j.User == st.GetLID().User)
	}
	for _, j := range ci.GetMentionedJID() {
		if mine(j) {
			return true
		}
	}
	return ci.GetStanzaID() != "" && mine(ci.GetParticipant())
}

// phone turns a sender into E.164 when the number is known, else the JID string.
func (c *Client) phone(j, alt types.JID) string {
	if j.Server == types.HiddenUserServer {
		if alt.Server != types.DefaultUserServer {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			alt, _ = c.client().Store.LIDs.GetPNForLID(ctx, j)
		}
		if alt.Server == types.DefaultUserServer {
			j = alt
		}
	}
	if j.Server == types.DefaultUserServer && !j.IsBot() {
		return "+" + j.User
	}
	return j.ToNonAD().String()
}

// groupName returns the group subject. The first message from a group costs one server query.
func (c *Client) groupName(ctx context.Context, g types.JID) string {
	c.mu.Lock()
	name, ok := c.groups[g]
	c.mu.Unlock()
	if ok || g.Server != types.GroupServer {
		return name
	}
	gi, err := c.client().GetGroupInfo(ctx, g)
	if err != nil {
		c.log("warn", "group subject not read", map[string]any{"chat": g.String(), "error": err.Error()})
		return "" // not cached: the next message tries again
	}
	c.mu.Lock()
	c.groups[g], c.sizes[g] = gi.Name, len(gi.Participants)
	c.mu.Unlock()
	return gi.Name
}

// Send sends a text. `to` is a phone number in any format, or a JID. A phone number is checked
// with the server first, which also refreshes the number-to-LID mapping that whatsmeow uses to
// address the message. The returned id means "accepted by the server", not "delivered".
func (c *Client) Send(ctx context.Context, to, text string) (string, error) {
	cli := c.client()
	if !c.Paired() {
		return "", errors.New("WhatsApp is not linked")
	}
	if !cli.IsLoggedIn() && !cli.WaitForConnection(10*time.Second) {
		return "", errors.New("WhatsApp is not connected")
	}
	dest, err := c.resolve(ctx, cli, to)
	if err != nil {
		return "", err
	}
	resp, err := cli.SendMessage(ctx, dest, &waE2E.Message{Conversation: &text})
	if err != nil {
		c.log("error", "send failed", map[string]any{"to": dest.String(), "error": err.Error()})
		return "", fmt.Errorf("WhatsApp send failed: %v", err)
	}
	c.track(resp.ID)
	c.log("info", "sent", map[string]any{"to": dest.String(), "id": resp.ID})
	// WhatsApp does not send a device its own message back. Save it as an echo here, so the agents see what
	// was sent, as they do for a text from Messages and a mail from Gmail. The message id stops a duplicate.
	if c.publish != nil {
		c.publish(&store.Event{Source: "whatsapp", Kind: "sent", Bucket: "echo", Idem: resp.ID, Actor: c.Account(), Text: text,
			Conversation: dest.String(), At: time.Now().UTC().Format(time.RFC3339Nano), Meta: map[string]string{"to": dest.User}})
	}
	return resp.ID, nil
}

func (c *Client) resolve(ctx context.Context, cli *whatsmeow.Client, to string) (types.JID, error) {
	to = strings.TrimSpace(to)
	if strings.Contains(to, "@") {
		j, err := types.ParseJID(to)
		if err != nil || j.User == "" {
			return types.EmptyJID, fmt.Errorf("%q is not a WhatsApp address", to)
		}
		if j = j.ToNonAD(); j.Server != types.DefaultUserServer && j.Server != types.LegacyUserServer {
			return j, nil // group, LID or other: already a current address
		}
		to = j.User
	}
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, to)
	if len(digits) < 7 || len(digits) > 15 {
		return types.EmptyJID, fmt.Errorf("%q is not a phone number. Use the international format, for example +16505550100", to)
	}
	pn := types.NewJID(digits, types.DefaultUserServer)
	res, err := cli.IsOnWhatsApp(ctx, []string{"+" + digits})
	if err != nil {
		// The server did not answer. A saved mapping proves the number was on WhatsApp before.
		if lid, lerr := cli.Store.LIDs.GetLIDForPN(ctx, pn); lerr == nil && !lid.IsEmpty() {
			return pn, nil
		}
		return types.EmptyJID, fmt.Errorf("cannot check +%s on WhatsApp: %v", digits, err)
	}
	for _, r := range res {
		if !r.IsIn {
			continue
		}
		if r.PhoneNumber.Server == types.DefaultUserServer {
			return r.PhoneNumber.ToNonAD(), nil // whatsmeow maps this to the LID it just saved
		}
		return r.JID.ToNonAD(), nil
	}
	return types.EmptyJID, fmt.Errorf("+%s is not on WhatsApp", digits)
}

// Logout unlinks the device and deletes the local session. When the server cannot be told, the
// local session is deleted anyway and the error says to remove the device on the phone.
func (c *Client) Logout(ctx context.Context) error {
	if !c.Paired() {
		return nil
	}
	cli := c.client()
	if !cli.IsLoggedIn() {
		if err := cli.Connect(); err == nil || errors.Is(err, whatsmeow.ErrAlreadyConnected) {
			cli.WaitForConnection(15 * time.Second)
		}
	}
	err := cli.Logout(ctx)
	if err != nil {
		cli.Disconnect()
		if derr := cli.Store.Delete(ctx); derr != nil {
			return fmt.Errorf("WhatsApp logout failed (%v) and the local session was not deleted: %v", err, derr)
		}
		err = fmt.Errorf("local session deleted, but WhatsApp was not told (%v). Remove the device on the phone: Settings, Linked devices", err)
	}
	c.reset()
	c.log("info", "logged out", nil)
	return err
}

// wlog forwards whatsmeow's own warnings and errors to the debug log. Those lines carry
// protocol details and ids, not message text. Info and debug lines are dropped.
type wlog struct{ c *Client }

func (l wlog) Warnf(msg string, args ...any) { l.c.log("warn", "whatsmeow", fmt.Sprintf(msg, args...)) }
func (l wlog) Errorf(msg string, args ...any) {
	l.c.log("error", "whatsmeow", fmt.Sprintf(msg, args...))
}
func (l wlog) Infof(string, ...any)    {}
func (l wlog) Debugf(string, ...any)   {}
func (l wlog) Sub(string) waLog.Logger { return l }
