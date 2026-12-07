package wa

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// ---- single instance ----

// lockHome takes an exclusive, non-blocking lock on <home>/whatsapp.lock. Two clients on one session
// replace each other in a loop, so the second one is refused. The lock ends with the process or with Close.
func lockHome(home string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(home, "whatsapp.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another Landline process already uses the WhatsApp session in %s. Only one may run. Fix: stop the other process (landline stop), then start again", home)
	}
	return f, nil
}

// Close disconnects, closes the session store and releases the single-instance lock.
func (c *Client) Close() {
	c.client().Disconnect()
	c.bg.Wait()
	c.client().Disconnect() // a reset during the wait made a new client
	c.db.Close()
	c.lock.Close()
}

func (c *Client) isUnlinked() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.unlinked }
func (c *Client) setUnlinked(v bool) {
	c.mu.Lock()
	c.unlinked = v
	c.mu.Unlock()
}

// ---- receipts ----

const maxReceipts = 5000

var receiptRank = map[string]int{"sent": 1, "delivered": 2, "read": 3, "revoked": 4}

// track starts receipt tracking for a message Landline sent.
func (c *Client) track(id string) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.receipts[id]; !ok {
		c.receiptIDs = append(c.receiptIDs, id)
		if len(c.receiptIDs) > maxReceipts { // forget the oldest
			oldest := c.receiptIDs[0]
			delete(c.receipts, oldest)
			delete(c.ownSeen, oldest)
			c.receiptIDs = c.receiptIDs[1:]
		}
		c.receipts[id] = "sent"
	}
}

// receipt records delivered and read receipts for tracked messages. A receipt with an empty id, for a
// message Landline did not send, or of another type (retry, sender, server-error) changes nothing.
func (c *Client) receipt(r *events.Receipt) {
	state := ""
	switch r.Type {
	case types.ReceiptTypeSender: // one of the user's own devices (the phone) confirms that it has the message
		c.mu.Lock()
		for _, id := range r.MessageIDs {
			if _, ok := c.receipts[id]; ok && id != "" {
				if c.ownSeen == nil {
					c.ownSeen = map[string]bool{}
				}
				c.ownSeen[id] = true
			}
		}
		c.mu.Unlock()
		return
	case types.ReceiptTypeDelivered:
		state = "delivered"
	case types.ReceiptTypeRead, types.ReceiptTypeReadSelf, types.ReceiptTypePlayed, types.ReceiptTypePlayedSelf:
		state = "read"
	default:
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range r.MessageIDs {
		if cur, ok := c.receipts[id]; id != "" && ok && receiptRank[state] > receiptRank[cur] {
			c.receipts[id] = state
		}
	}
}

// Receipt returns the delivery state of a message Landline sent in this process: "sent", "delivered",
// "read" or "revoked". It returns "" for an unknown id (also after a restart: the states are kept in memory).
func (c *Client) Receipt(id string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.receipts[id]
}

// Stats reads what the linked session knows: the number of contacts in the local session store, and the
// number of groups the account is in (one question to WhatsApp). -1 means that the value could not be read.
func (c *Client) Stats(ctx context.Context) (contacts, groups int) {
	contacts, groups = -1, -1
	cli := c.client()
	if cli == nil || cli.Store == nil || cli.Store.ID == nil {
		return
	}
	if all, err := cli.Store.Contacts.GetAllContacts(ctx); err == nil {
		contacts = len(all)
	}
	if gs, err := cli.GetJoinedGroups(ctx); err == nil {
		groups = len(gs)
	}
	return
}

// Group is one WhatsApp group that the account is in.
type Group struct {
	ID, Name string
	Members  int
}

// Groups lists the groups of the account (one question to WhatsApp).
func (c *Client) Groups(ctx context.Context) []Group {
	cli := c.client()
	if cli == nil || cli.Store == nil || cli.Store.ID == nil {
		return nil
	}
	gs, err := cli.GetJoinedGroups(ctx)
	if err != nil {
		return nil
	}
	out := make([]Group, 0, len(gs))
	for _, g := range gs {
		out = append(out, Group{ID: g.JID.ToNonAD().String(), Name: g.Name, Members: len(g.Participants)})
	}
	return out
}

// OwnDevice reports whether one of the user's own devices confirmed a message that Landline sent in this
// process. For a message to the user's own number that is the proof that the phone received it.
func (c *Client) OwnDevice(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ownSeen[id]
}

// ---- group modes ----

// GroupModes are the per-group publish rules: "all" publishes every message, "mention_or_reply" only the
// messages that mention the user or quote the user's message, "none" nothing.
var GroupModes = []string{"all", "mention_or_reply", "none"}

func loadModes(path string) map[string]string {
	m := map[string]string{}
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

// SetGroupMode stores the mode of one group (a JID that ends in @g.us) in <home>/whatsapp-groups.json.
func (c *Client) SetGroupMode(jid, mode string) error {
	j, err := types.ParseJID(strings.TrimSpace(jid))
	if err != nil || j.User == "" || j.Server != types.GroupServer {
		return fmt.Errorf("%q is not a WhatsApp group id. Fix: use the conversation id of the group, which ends in @g.us", jid)
	}
	if mode != "all" && mode != "mention_or_reply" && mode != "none" {
		return fmt.Errorf("%q is not a group mode. Fix: use all, mention_or_reply or none", mode)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	next := map[string]string{}
	for k, v := range c.modes {
		next[k] = v
	}
	if mode == "all" {
		delete(next, j.ToNonAD().String())
	} else {
		next[j.ToNonAD().String()] = mode
	}
	b, _ := json.MarshalIndent(next, "", "  ")
	tmp := c.modesPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return fmt.Errorf("the group mode was not saved: %v. Fix: check the disk and the Landline folder", err)
	}
	if err := os.Rename(tmp, c.modesPath); err != nil {
		return fmt.Errorf("the group mode was not saved: %v. Fix: check the disk and the Landline folder", err)
	}
	c.modes = next
	return nil
}

// GroupMode returns the mode of a group: "all" unless SetGroupMode stored another one.
func (c *Client) GroupMode(jid string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m := c.modes[jid]; m != "" {
		return m
	}
	return "all"
}

// GroupModeList returns every group that has a mode other than "all".
func (c *Client) GroupModeList() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]string{}
	for k, v := range c.modes {
		out[k] = v
	}
	return out
}

// ---- revoke ----

// Revoke deletes, for everyone, a message that this account sent. chat is the conversation the message is in
// (a phone number or a JID) and id is the message id that Send returned. WhatsApp refuses after about two days.
func (c *Client) Revoke(ctx context.Context, chat, id string) error {
	if id = strings.TrimSpace(id); id == "" {
		return errors.New("no message id. Fix: give the id that the send returned")
	}
	cli := c.client()
	if !c.Paired() {
		return errors.New("WhatsApp is not linked")
	}
	if !cli.IsLoggedIn() && !cli.WaitForConnection(10*time.Second) {
		return errors.New("WhatsApp is not connected")
	}
	dest, err := c.resolve(ctx, cli, chat)
	if err != nil {
		return err
	}
	if _, err := cli.SendMessage(ctx, dest, cli.BuildRevoke(dest, types.EmptyJID, id)); err != nil {
		c.log("error", "revoke failed", map[string]any{"chat": dest.String(), "id": id, "error": err.Error()})
		return fmt.Errorf("WhatsApp did not delete the message: %v", err)
	}
	c.mu.Lock()
	if _, ok := c.receipts[id]; ok {
		c.receipts[id] = "revoked"
	}
	c.mu.Unlock()
	c.log("info", "revoked", map[string]any{"chat": dest.String(), "id": id})
	return nil
}
