package webhook

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStandardWebhooksSignAndVerify(t *testing.T) {
	rawKey := []byte("landline-standard-webhook-test-key-32b")
	secret := "whsec_" + base64.StdEncoding.EncodeToString(rawKey)
	body := []byte(`{"type":"landline.batch_ready","batch_id":"bat_123"}`)
	ts := int64(1795670000)

	sig, err := SignStandard(secret, "msg_bat_123", ts, body)
	if err != nil {
		t.Fatalf("SignStandard failed: %v", err)
	}
	if !strings.HasPrefix(sig, "v1,") {
		t.Fatalf("expected v1, prefix, got %q", sig)
	}
	if err := VerifyStandard(secret, "msg_bat_123", "1795670000", sig, body, time.Unix(ts+30, 0), 5*time.Minute); err != nil {
		t.Fatalf("VerifyStandard failed on valid signature: %v", err)
	}
	if err := VerifyStandard(secret, "msg_bat_123", "1795670000", "v1,bad "+sig, body, time.Unix(ts, 0), 5*time.Minute); err != nil {
		t.Fatalf("VerifyStandard should accept matching signature in space-separated list: %v", err)
	}
	if err := VerifyStandard(secret, "msg_other", "1795670000", sig, body, time.Unix(ts, 0), 5*time.Minute); err == nil {
		t.Fatal("expected failure on mismatched webhook-id")
	}
	if err := VerifyStandard(secret, "msg_bat_123", "1795670000", sig, []byte(`{"tampered":true}`), time.Unix(ts, 0), 5*time.Minute); err == nil {
		t.Fatal("expected failure on tampered body")
	}
	if err := VerifyStandard(secret, "msg_bat_123", "1795670000", sig, body, time.Unix(ts+600, 0), 5*time.Minute); err == nil {
		t.Fatal("expected failure on expired timestamp skew")
	}
	if _, err := DecodeStandardSecret("whsec_***not-base64***"); err == nil {
		t.Fatal("expected error on invalid whsec_ base64")
	}
}

func TestPostStandardHeadersAndNoRedirect(t *testing.T) {
	secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte("grokbot-and-dots-shared-secret!!"))
	var gotID, gotTS, gotSig, gotSub string
	var gotBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		gotID = r.Header.Get("webhook-id")
		gotTS = r.Header.Get("webhook-timestamp")
		gotSig = r.Header.Get("webhook-signature")
		gotSub = r.Header.Get("X-MCP-Subscription-Id")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	payload := []byte(`{"event":"landline.batch_ready","batch_id":"bat_99"}`)
	if err := PostStandard(context.Background(), srv.URL+"/hook", secret, "msg_bat_99", "sub_dots_1", payload, nil); err != nil {
		t.Fatalf("PostStandard failed: %v", err)
	}
	if gotID != "msg_bat_99" || gotSub != "sub_dots_1" {
		t.Fatalf("unexpected headers: id=%q sub=%q", gotID, gotSub)
	}
	if err := VerifyStandard(secret, gotID, gotTS, gotSig, gotBody, time.Now(), 2*time.Minute); err != nil {
		t.Fatalf("server could not verify posted signature: %v", err)
	}
	if err := PostStandard(context.Background(), srv.URL+"/redirect", secret, "msg_r", "", payload, nil); err == nil {
		t.Fatal("expected error when webhook endpoint redirects (must not follow redirects)")
	}
}
