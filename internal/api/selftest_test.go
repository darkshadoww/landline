package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/webhook"
)

func TestSourceAndAgentIndependentTests(t *testing.T) {
	e := start(t)
	t.Cleanup(func() {
		for _, k := range []string{"agent:gb-test", "hook:gb-test", "hookheaders:gb-test", "agent:bystander"} {
			osx.DeleteSecret(k)
		}
	})

	// 1. Source (generator) test rejects unknown source with 400 + fix.
	code, out, _ := e.do("POST", "/v1/sources/test", "admin-secret", map[string]string{"type": "fax"})
	if code != 400 || out["fix"] == "" {
		t.Fatalf("unknown source: %d %v", code, out)
	}

	// Unconfigured email/gmail/whatsapp sources report ok=false cleanly with fix.
	for _, src := range []string{"email", "gmail", "whatsapp"} {
		code, out, _ = e.do("POST", "/v1/sources/test", "admin-secret", map[string]string{"type": src})
		if code != 200 || out["ok"] != false || out["fix"] == "" {
			t.Fatalf("source %s: want 200 ok=false with fix, got %d %v", src, code, out)
		}
	}

	// 2. Consumer test: create TWO agents (a real signed webhook + a pull agent).
	// Testing the webhook agent MUST deliver a real signed Standard Webhooks POST to the webhook
	// and MUST NOT create any batch for the pull agent!
	var mu sync.Mutex
	var gotBody []byte
	var gotID, gotTS, gotSig string
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotBody, _ = io.ReadAll(r.Body)
		gotID = r.Header.Get("webhook-id")
		gotTS = r.Header.Get("webhook-timestamp")
		gotSig = r.Header.Get("webhook-signature")
		mu.Unlock()
		w.WriteHeader(200)
	}))
	defer recv.Close()

	whSecret := "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
	e.s.P.Adapters["webhook"] = webhook.Adapter{PublicURL: func() string { return "https://landline.example.com" }}
	code, _, _ = e.do("POST", "/v1/agents", "admin-secret", map[string]string{
		"kind": "grokbot", "id": "gb-test", "name": "Grok Test", "url": recv.URL, "secret": whSecret,
	})
	if code != 200 {
		t.Fatalf("create grokbot: %d", code)
	}
	code, _, _ = e.do("POST", "/v1/agents", "admin-secret", map[string]string{
		"kind": "local", "id": "bystander", "name": "Bystander",
	})
	if code != 200 {
		t.Fatalf("create bystander: %d", code)
	}

	// Test gb-test independently.
	code, out, _ = e.do("POST", "/v1/agents/gb-test/test", "admin-secret", map[string]string{})
	if code != 200 || out["ok"] != true || out["delivery_mode"] != "push" {
		t.Fatalf("grokbot test: %d %v", code, out)
	}
	mu.Lock()
	if len(gotBody) == 0 || gotID == "" || gotTS == "" || !strings.HasPrefix(gotSig, "v1,") {
		mu.Unlock()
		t.Fatalf("missing Standard Webhooks headers: id=%q ts=%q sig=%q body=%d", gotID, gotTS, gotSig, len(gotBody))
	}
	rawKey, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(whSecret, "whsec_"))
	mac := hmac.New(sha256.New, rawKey)
	mac.Write([]byte(gotID + "." + gotTS + "."))
	mac.Write(gotBody)
	wantSig := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if gotSig != wantSig {
		mu.Unlock()
		t.Fatalf("HMAC mismatch: got %q want %q", gotSig, wantSig)
	}
	mu.Unlock()

	// Bystander must have 0 batches!
	if n := len(e.s.S.PendingBatches("bystander")); n != 0 {
		t.Fatalf("bystander should have 0 batches, got %d", n)
	}

	// 3. Consumer test on pull/long-poll agent immediately wakes GET /v1/batches/wait!
	btok, err := osx.GetSecret("agent:bystander")
	if err != nil {
		t.Fatalf("bystander token: %v", err)
	}
	_, sigOut, _ := e.do("POST", "/v1/signal-token", btok, nil)
	sigTok, _ := sigOut["signal_token"].(string)
	waitDone := make(chan map[string]any, 1)
	go func() {
		req, _ := http.NewRequest("GET", e.url+"/v1/batches/wait?timeout=10", nil)
		req.Header.Set("Authorization", "Bearer "+sigTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			waitDone <- map[string]any{"err": err.Error()}
			return
		}
		defer resp.Body.Close()
		var m map[string]any
		json.NewDecoder(resp.Body).Decode(&m)
		waitDone <- m
	}()
	time.Sleep(100 * time.Millisecond)

	code, out, _ = e.do("POST", "/v1/agents/bystander/test", "admin-secret", map[string]string{})
	if code != 200 || out["ok"] != true || out["delivery_mode"] != "pull" {
		t.Fatalf("bystander test: %d %v", code, out)
	}
	select {
	case m := <-waitDone:
		if m["pending"] != true {
			t.Fatalf("long-poll wake: %v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("long-poll did not wake on consumer test")
	}

	// 4. Start-at-login endpoint validates input cleanly.
	code, _, _ = e.do("POST", "/v1/permissions/start-at-login", "admin-secret", map[string]string{"enabled": "maybe"})
	if code != 400 {
		t.Fatalf("start-at-login invalid: want 400 got %d", code)
	}

	// 5. IMAP OAuth endpoint validates missing inputs cleanly.
	code, out, _ = e.do("POST", "/v1/setup/email-oauth", "admin-secret", map[string]string{"email": "bad"})
	if code != 400 || out["fix"] == "" {
		t.Fatalf("email-oauth invalid: want 400+fix got %d %v", code, out)
	}
}
