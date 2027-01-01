package browsergate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMCPInspectorSendsBearerToken(t *testing.T) {
	const wantTok = "test-mux-bearer-token-0123456789abcdef"
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if gotAuth != "Bearer "+wantTok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result":  map[string]any{"ok": true},
		})
	}))
	defer srv.Close()

	ins := &MCPInspector{
		URL:         srv.URL,
		BearerToken: wantTok,
		Client:      srv.Client(),
	}
	raw, err := ins.rpc(context.Background(), "ping", nil)
	if err != nil {
		t.Fatalf("rpc with valid token failed: %v", err)
	}
	if gotAuth != "Bearer "+wantTok {
		t.Fatalf("Authorization header = %q, want %q", gotAuth, "Bearer "+wantTok)
	}
	if string(raw) != `{"ok":true}` {
		t.Fatalf("unexpected result: %s", string(raw))
	}

	// Missing token returns error rather than silently succeeding.
	insBad := &MCPInspector{
		URL:    srv.URL,
		Client: srv.Client(),
	}
	if _, err := insBad.rpc(context.Background(), "ping", nil); err == nil {
		t.Fatal("expected error when server rejects missing bearer token, got nil")
	}
}
