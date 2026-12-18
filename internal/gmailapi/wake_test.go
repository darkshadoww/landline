package gmailapi

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestTrashWakeVerifiesHeaderAndRefusesRealMail(t *testing.T) {
	var mu sync.Mutex
	trashed := []string{}
	msgs := map[string]map[string]any{
		"real-1": {
			"id":       "real-1",
			"labelIds": []string{"INBOX"},
			"payload": map[string]any{
				"headers": []map[string]string{
					{"name": "Subject", "value": "Landline wake [dots]: spoofed without header"},
				},
			},
		},
		"wake-starred": {
			"id":       "wake-starred",
			"labelIds": []string{"STARRED"},
			"payload": map[string]any{
				"headers": []map[string]string{
					{"name": "X-Landline-Wake", "value": "1"},
					{"name": "Subject", "value": "Landline wake [dots]: batch bat_1"},
				},
			},
		},
		"wake-ok": {
			"id":       "wake-ok",
			"labelIds": []string{},
			"payload": map[string]any{
				"headers": []map[string]string{
					{"name": "X-Landline-Wake", "value": "1"},
					{"name": "Subject", "value": "Landline wake [dots]: batch bat_2"},
				},
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-1", "expires_in": 3600})
			return
		}
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/trash") {
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"), "/trash")
			mu.Lock()
			trashed = append(trashed, id)
			mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"id": id, "labelIds": []string{"TRASH"}})
			return
		}
		if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/") {
			id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
			if m, ok := msgs[id]; ok {
				json.NewEncoder(w).Encode(m)
				return
			}
			w.WriteHeader(404)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 404, "message": "not found"}})
			return
		}
		w.WriteHeader(404)
	}))
	defer srv.Close()

	origGmail, origTok := GmailBase, TokenURL
	GmailBase = srv.URL + "/gmail/v1/users/me"
	TokenURL = srv.URL + "/token"
	t.Cleanup(func() {
		GmailBase = origGmail
		TokenURL = origTok
	})

	cfg := Config{Email: "me@example.com", ClientID: "cid", Archive: true}
	sec := Secrets{
		Get: func(k string) (string, error) { return "sec-" + k, nil },
		Set: func(string, string) error { return nil },
	}

	// 1. Real mail (even with matching subject!) must be refused without X-Landline-Wake: 1.
	if err := TrashWake(ctx10(t), cfg, sec, "real-1"); !errors.Is(err, ErrNotWakeMessage) {
		t.Fatalf("real-1: got err=%v, want ErrNotWakeMessage", err)
	}
	// 2. Starred wake message must be refused.
	if err := TrashWake(ctx10(t), cfg, sec, "wake-starred"); !errors.Is(err, ErrNotWakeMessage) {
		t.Fatalf("wake-starred: got err=%v, want ErrNotWakeMessage", err)
	}
	// 3. Verified synthetic wake message is trashed cleanly.
	if err := TrashWake(ctx10(t), cfg, sec, "wake-ok"); err != nil {
		t.Fatalf("wake-ok: unexpected err=%v", err)
	}
	// 4. Already-gone 404 is treated as success.
	if err := TrashWake(ctx10(t), cfg, sec, "missing-404"); err != nil {
		t.Fatalf("missing-404: unexpected err=%v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(trashed) != 1 || trashed[0] != "wake-ok" {
		t.Fatalf("trashed=%v, want [wake-ok]", trashed)
	}
}

func TestInsertWakePutsTheNoticeInTheInboxOnlyWhenAsked(t *testing.T) {
	var mu sync.Mutex
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-1", "expires_in": 3600})
			return
		}
		if r.Method == "POST" && r.URL.Path == "/gmail/v1/users/me/messages" {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			got = append(got, body)
			mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"id": "ins-1"})
			return
		}
		w.WriteHeader(404)
	}))
	defer srv.Close()
	origGmail, origTok := GmailBase, TokenURL
	GmailBase, TokenURL = srv.URL+"/gmail/v1/users/me", srv.URL+"/token"
	t.Cleanup(func() { GmailBase, TokenURL = origGmail, origTok })
	cfg := Config{Email: "me@example.com", ClientID: "cid", Archive: true}
	sec := Secrets{Get: func(k string) (string, error) { return "sec-" + k, nil }, Set: func(string, string) error { return nil }}

	for _, inbox := range []bool{false, true} {
		if _, err := InsertWake(ctx10(t), cfg, sec, "Landline <landline-wake@example.com>", "me@example.com", "Landline wake [dots]: batch bat_1", "body", map[string]string{"X-Landline-Wake": "1"}, inbox); err != nil {
			t.Fatalf("inbox=%v: %v", inbox, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("inserts=%d, want 2", len(got))
	}
	for i, want := range [][]string{{}, {"INBOX", "UNREAD"}} {
		labels, _ := json.Marshal(got[i]["labelIds"])
		wantJSON, _ := json.Marshal(want)
		if string(labels) != string(wantJSON) {
			t.Fatalf("insert %d labels=%s, want %s", i, labels, wantJSON)
		}
		raw, _ := base64URLDecode(got[i]["raw"].(string))
		hasMark := strings.Contains(raw, WakeInboxHeader+": 1\r\n")
		if hasMark != (i == 1) {
			t.Fatalf("insert %d: %s header present=%v", i, WakeInboxHeader, hasMark)
		}
	}
}

func TestTheGmailSourceLeavesAnInboxWakeWhereLandlinePutIt(t *testing.T) {
	wake := func(labels []string, inboxMark bool) *message {
		m := &message{LabelIDs: labels}
		m.Payload.Headers = []header{{Name: "X-Landline-Wake", Value: "1"}}
		if inboxMark {
			m.Payload.Headers = append(m.Payload.Headers, header{Name: WakeInboxHeader, Value: "1"})
		}
		return m
	}
	on, off := Config{Archive: true}, Config{Archive: false}
	cases := []struct {
		name string
		m    *message
		cfg  Config
		want bool
	}{
		{"sent wake in the Inbox is archived", wake([]string{"INBOX", "UNREAD"}, false), on, true},
		{"Inbox wake on purpose stays", wake([]string{"INBOX", "UNREAD"}, true), on, false},
		{"archived wake needs nothing", wake([]string{}, false), on, false},
		{"no archive permission", wake([]string{"INBOX"}, false), off, false},
	}
	for _, c := range cases {
		if got := shouldArchiveWake(c.m, c.cfg); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func base64URLDecode(s string) (string, error) {
	b, err := base64.URLEncoding.DecodeString(s)
	return string(b), err
}
