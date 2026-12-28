package push

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRelaySendAndInvalidToken(t *testing.T) {
	var got Message
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("want POST, got %s", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.Token == strings.Repeat("aa", 32) {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "reason": "BadDeviceToken"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "apns_id": "apns-123"})
	}))
	defer srv.Close()

	c := &Client{RelayURL: srv.URL, HTTPClient: srv.Client()}
	validTok := strings.Repeat("ab", 32)
	id, err := c.Send(context.Background(), Message{
		Token:       validTok,
		Environment: "production",
		Title:       "Verification needed",
		Body:        "Solve CAPTCHA on your Mac",
		DeepLink:    "landline://gate?id=bg_test",
		GateID:      "bg_test",
	})
	if err != nil || id != "apns-123" {
		t.Fatalf("expected ok apns-123, got id=%q err=%v", id, err)
	}
	if got.GateID != "bg_test" || got.DeepLink != "landline://gate?id=bg_test" {
		t.Fatalf("unexpected relay payload: %+v", got)
	}

	_, err = c.Send(context.Background(), Message{
		Token: strings.Repeat("aa", 32),
		Title: "Test",
		Body:  "Test",
	})
	if !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}
}

func TestDirectJWTGeneration(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	c := &Client{
		Direct: &DirectConfig{
			KeyP8:    string(pemBytes),
			KeyID:    "TESTKEY123",
			TeamID:   "TEAM123456",
			BundleID: "app.landline.voice",
		},
	}
	tok, err := c.directJWT()
	if err != nil {
		t.Fatalf("directJWT failed: %v", err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT segments, got %d", len(parts))
	}
}
