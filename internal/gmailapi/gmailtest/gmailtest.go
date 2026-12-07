// Package gmailtest gives tests outside package gmailapi a Google on loopback and a recording gcloud, so the
// unchanged client code runs with no request to Google and no change in Google Cloud.
package gmailtest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/delty/landline/internal/gmailapi"
)

// ClientJSON is the content of a "Desktop app" OAuth client file that the local Google accepts.
const ClientJSON = `{"installed":{"client_id":"client-id","client_secret":"client-secret","redirect_uris":["http://localhost"]}}`

// Google is the local stand-in for Google's sign-in, Gmail and Pub/Sub endpoints.
type Google struct {
	URL string

	mu     sync.Mutex
	email  string
	tokenN int
	hits   map[string]int
}

// Start starts the servers and points gmailapi at them. When the test ends, the sources of the given mailboxes
// are stopped first, then the servers stop and Google's real addresses are restored.
func Start(t testing.TB, email string, alsoStop ...string) *Google {
	g := &Google{email: email, hits: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/token", g.token)
	mux.HandleFunc("/auth", g.auth)
	mux.HandleFunc("/gmail/v1/users/me/", g.gmail)
	mux.HandleFunc("/v1/", g.pubsub)
	srv := httptest.NewServer(mux)
	g.URL = srv.URL
	old := []string{gmailapi.GmailBase, gmailapi.PubSubBase, gmailapi.TokenURL, gmailapi.AuthURL}
	gmailapi.GmailBase, gmailapi.PubSubBase = srv.URL+"/gmail/v1/users/me", srv.URL+"/v1/"
	gmailapi.TokenURL, gmailapi.AuthURL = srv.URL+"/token", srv.URL+"/auth"
	t.Cleanup(func() {
		for _, m := range append([]string{email}, alsoStop...) {
			gmailapi.StopMailbox(m)
		}
		srv.Close()
		gmailapi.GmailBase, gmailapi.PubSubBase, gmailapi.TokenURL, gmailapi.AuthURL = old[0], old[1], old[2], old[3]
	})
	return g
}

// Count is the number of requests to one route: auth, token, profile, watch, stop, history, pull.
func (g *Google) Count(route string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hits[route]
}

func sendJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (g *Google) token(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hits["token"]++
	r.ParseForm()
	out := map[string]any{"expires_in": 3599, "token_type": "Bearer"}
	switch r.Form.Get("grant_type") {
	case "refresh_token":
		if r.Form.Get("refresh_token") != "refresh-new" || r.Form.Get("client_secret") != "client-secret" || r.Form.Get("client_id") != "client-id" {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
			return
		}
	case "authorization_code":
		if r.Form.Get("code") != "code-1" || r.Form.Get("client_secret") != "client-secret" || r.Form.Get("code_verifier") == "" {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":"invalid_grant","error_description":"Bad Request"}`)
			return
		}
		out["refresh_token"] = "refresh-new"
	default:
		w.WriteHeader(400)
		io.WriteString(w, `{"error":"unsupported_grant_type"}`)
		return
	}
	g.tokenN++
	out["access_token"] = fmt.Sprintf("access-%d", g.tokenN)
	sendJSON(w, out)
}

// auth is Google's sign-in page after the user clicked Allow: it sends the browser back with a code.
func (g *Google) auth(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.hits["auth"]++
	g.mu.Unlock()
	q := r.URL.Query()
	http.Redirect(w, r, q.Get("redirect_uri")+"/?code=code-1&state="+q.Get("state"), http.StatusFound)
}

func (g *Google) authed(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer access-") {
		w.WriteHeader(401)
		io.WriteString(w, `{"error":{"code":401,"message":"Invalid Credentials","status":"UNAUTHENTICATED"}}`)
		return false
	}
	return true
}

func (g *Google) gmail(w http.ResponseWriter, r *http.Request) {
	if !g.authed(w, r) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/")
	g.hits[path]++
	switch path {
	case "profile":
		sendJSON(w, map[string]any{"emailAddress": g.email, "historyId": "100"})
	case "watch":
		sendJSON(w, map[string]any{"historyId": "100", "expiration": fmt.Sprint(time.Now().Add(7 * 24 * time.Hour).UnixMilli())})
	case "stop":
		w.WriteHeader(204)
	case "history":
		sendJSON(w, map[string]any{"historyId": "100"})
	default:
		w.WriteHeader(404)
		io.WriteString(w, `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`)
	}
}

func (g *Google) pubsub(w http.ResponseWriter, r *http.Request) {
	if !g.authed(w, r) {
		return
	}
	if strings.HasSuffix(r.URL.Path, ":pull") {
		g.mu.Lock()
		g.hits["pull"]++
		g.mu.Unlock()
		select { // Pub/Sub holds the request while the subscription is empty
		case <-r.Context().Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
	sendJSON(w, map[string]any{})
}

// Browse plays the user in the browser: it opens the sign-in address, and the local Google sends it back to
// Landline's loopback port with a code.
func Browse(authorizeURL string) error {
	res, err := (&http.Client{Timeout: 10 * time.Second}).Get(authorizeURL)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	io.Copy(io.Discard, res.Body)
	if res.StatusCode != 200 {
		return fmt.Errorf("the sign-in reply was HTTP %d", res.StatusCode)
	}
	return nil
}

// Gcloud writes a program that records every command line and answers as gcloud does, and makes gmailapi use
// it for this test (LANDLINE_GCLOUD). cases is shell "case" text for the commands that must fail or print
// something. It returns the file with the recorded command lines.
func Gcloud(t testing.TB, cases string) (logFile string) {
	dir := t.TempDir()
	logFile = filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\necho \"$*\" >> '" + logFile + "'\ncase \"$*\" in\n" + cases + `
  "auth list"*) echo "owner@example.com"; exit 0;;
  "config list"*) echo '{"core":{"account":"owner@example.com","project":"p-active"}}'; exit 0;;
  "projects describe"*"projectNumber"*) echo "424242"; exit 0;;
esac
exit 0
`
	bin := filepath.Join(dir, "gcloud")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LANDLINE_GCLOUD", bin)
	return logFile
}

// Calls returns the recorded gcloud command lines.
func Calls(logFile string) []string {
	b, _ := os.ReadFile(logFile)
	if strings.TrimSpace(string(b)) == "" {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// Has reports whether one recorded command line contains want.
func Has(lines []string, want string) bool {
	for _, l := range lines {
		if strings.Contains(l, want) {
			return true
		}
	}
	return false
}
