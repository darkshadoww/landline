package gmailapi

import (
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
