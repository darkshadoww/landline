package emailwake

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/delty/landline/internal/gmailapi"
	"github.com/delty/landline/internal/store"
)

func TestWakeFromAddress(t *testing.T) {
	cases := map[string]string{
		"alice@example.com":        "landline-wake@example.com",
		"alice+old@example.com":    "landline-wake@example.com",
		"bob@work.example":         "landline-wake@work.example",
		"landline-wake@work.example": "landline-wake-bot@work.example",
		"invalid":                  "landline-wake@landline.app",
	}
	for in, want := range cases {
		if got := WakeFromAddress(in); got != want {
			t.Errorf("WakeFromAddress(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeliverSingleAccountInsertsAndAutoTrashesAfterRead(t *testing.T) {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })

	var mu sync.Mutex
	var gotPath string
	var gotBody map[string]any
	var trashedIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-1", "expires_in": 3600})
			return
		}
		if r.Method == "POST" && r.URL.Path == "/gmail/v1/users/me/messages" {
			mu.Lock()
			gotPath = r.URL.Path
			json.NewDecoder(r.Body).Decode(&gotBody)
			mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"id": "msg-inserted-1"})
			return
		}
		if r.Method == "GET" && r.URL.Path == "/gmail/v1/users/me/messages/msg-inserted-1" {
			json.NewEncoder(w).Encode(map[string]any{
				"id":       "msg-inserted-1",
				"labelIds": []string{},
				"payload": map[string]any{
					"headers": []map[string]string{
						{"name": "X-Landline-Wake", "value": "1"},
						{"name": "Subject", "value": "Landline wake [dots]: batch bat_123 (1 new event)"},
					},
				},
			})
			return
		}
		if r.Method == "POST" && r.URL.Path == "/gmail/v1/users/me/messages/msg-inserted-1/trash" {
			mu.Lock()
			trashedIDs = append(trashedIDs, "msg-inserted-1")
			mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"id": "msg-inserted-1", "labelIds": []string{"TRASH"}})
			return
		}
		w.WriteHeader(404)
	}))
	defer srv.Close()

	origGmail, origTok := gmailapi.GmailBase, gmailapi.TokenURL
	gmailapi.GmailBase = srv.URL + "/gmail/v1/users/me"
	gmailapi.TokenURL = srv.URL + "/token"
	t.Cleanup(func() {
		gmailapi.GmailBase = origGmail
		gmailapi.TokenURL = origTok
	})

	st.SetJSON("gmail.accounts", []string{"alice@example.com"})
	st.SetJSON("gmail.alice@example.com.config", gmailapi.Config{
		Email: "alice@example.com", ClientID: "cid", Archive: true,
	})
	sec := gmailapi.Secrets{
		Get: func(k string) (string, error) { return "secret-" + k, nil },
		Set: func(string, string) error { return nil },
	}
	ad := &Adapter{S: st, Secrets: sec, PublicURL: func() string { return "https://example.ts.net" }}
	ag := store.Agent{
		ID: "chatgpt", Kind: "cloud",
		Config: map[string]string{
			"product": "dots", "wake_mode": Kind,
			"from_account": "alice@example.com", "to_email": "alice@example.com",
		},
	}
	err = ad.Deliver(ag, store.Batch{ID: "bat_123"}, []store.Event{{Source: "email", Bucket: "people"}})
	if err != nil {
		t.Fatalf("Deliver failed: %v", err)
	}

	mu.Lock()
	if gotPath != "/gmail/v1/users/me/messages" {
		mu.Unlock()
		t.Fatalf("expected messages.insert (/messages), got %q", gotPath)
	}
	labels, ok := gotBody["labelIds"].([]any)
	if !ok || len(labels) != 0 {
		mu.Unlock()
		t.Fatalf("expected empty labelIds (archived+read, no INBOX/UNREAD/SENT), got %#v", gotBody["labelIds"])
	}
	rawStr, _ := gotBody["raw"].(string)
	mu.Unlock()

	decoded, err := base64.URLEncoding.DecodeString(rawStr)
	if err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	raw := string(decoded)
	for _, want := range []string{
		"From: Landline <landline-wake@example.com>",
		"To: alice@example.com",
		"X-Landline-Wake: 1",
		"X-Landline-Event-Kinds: 1 email/people",
		"Landline wake [dots]: batch bat_123",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("raw message missing %q:\n%s", want, raw)
		}
	}
	parts := strings.SplitN(raw, "\r\n\r\n", 2)
	if len(parts) != 2 {
		t.Fatalf("missing MIME body separator:\n%s", raw)
	}
	bodyBytes, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(strings.TrimSpace(parts[1]), "\r\n", ""))
	if err != nil {
		t.Fatalf("decode MIME body: %v", err)
	}
	bodyText := string(bodyBytes)
	for _, want := range []string{"https://example.ts.net/skill.md", "rules_read", "batch_read", "batch_ack"} {
		if !strings.Contains(bodyText, want) {
			t.Errorf("wake email body missing %q:\n%s", want, bodyText)
		}
	}

	// Another agent calling batch_read must NOT trash chatgpt's synthetic wake message.
	if trashed, err := ad.TrashWakeNow(context.Background(), "other-agent", "bat_123"); err != nil || trashed {
		t.Fatalf("other-agent must not trash chatgpt's wake: trashed=%v err=%v", trashed, err)
	}

	// ScheduleTrashWake after chatgpt reads its batch moves msg-inserted-1 to Trash.
	ad.ScheduleTrashWake("chatgpt", "bat_123", 10*time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(trashedIDs)
		mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(trashedIDs) != 1 || trashedIDs[0] != "msg-inserted-1" {
		t.Fatalf("expected msg-inserted-1 trashed after batch_read, got %v", trashedIDs)
	}
}

func TestWakeInboxReadsTheAgentSetting(t *testing.T) {
	for v, want := range map[string]bool{"": false, "false": false, "0": false, "true": true, "1": true, "on": true, " TRUE ": true} {
		if got := WakeInbox(store.Agent{Config: map[string]string{"wake_inbox": v}}); got != want {
			t.Errorf("wake_inbox=%q: got %v, want %v", v, got, want)
		}
	}
}
