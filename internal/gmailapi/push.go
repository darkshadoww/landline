package gmailapi

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// PushAuthError is a push request that must not be trusted. Status is the HTTP answer: 401 when no valid
// Google token is present, 403 when the token is valid but is not for this endpoint.
type PushAuthError struct {
	Status int
	Msg    string
}

func (e *PushAuthError) Error() string { return e.Msg }

func denied(status int, format string, a ...any) error {
	return &PushAuthError{status, fmt.Sprintf(format, a...)}
}

// Google's signing keys, by key id. They are fetched on first use and again when a token names an unknown
// key, at most once in jwksMinRefetch, so forged tokens cannot make Landline call Google in a loop.
var (
	jwksMu         sync.Mutex
	jwksKeys       map[string]*rsa.PublicKey
	jwksFetched    time.Time
	jwksInFlight   chan struct{}
	jwksMinRefetch = time.Minute
)

const pushSkew = 60 * time.Second

func fetchJWKS(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", JWKSURL, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot load Google's signing keys (%v)", err)
	}
	defer res.Body.Close()
	var set struct {
		Keys []struct{ Kty, Kid, N, E, Alg, Use string }
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&set) != nil {
		return nil, fmt.Errorf("cannot load Google's signing keys (HTTP %d)", res.StatusCode)
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		n, err1 := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.N, "="))
		e, err2 := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.E, "="))
		if k.Kty != "RSA" || k.Kid == "" || err1 != nil || err2 != nil || len(n) < 256 || len(e) == 0 || len(e) > 4 {
			continue // not an RSA key of 2048 bits or more
		}
		exp := 0
		for _, b := range e {
			exp = exp<<8 | int(b)
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exp}
	}
	if len(keys) == 0 {
		return nil, errors.New("Google's signing key list has no usable key")
	}
	return keys, nil
}

// signingKey returns the key for kid. The second result is an error only when the keys could not be loaded at all.
// jwksMu is never held across the HTTP fetch; concurrent misses coalesce onto the single in-flight fetch.
func signingKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	for {
		jwksMu.Lock()
		if k := jwksKeys[kid]; k != nil {
			jwksMu.Unlock()
			return k, nil
		}
		if wait := jwksInFlight; wait != nil {
			jwksMu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if !jwksFetched.IsZero() && time.Since(jwksFetched) < jwksMinRefetch {
			noKeys := jwksKeys == nil
			jwksMu.Unlock()
			if noKeys {
				return nil, errors.New("Google's signing keys are not loaded yet; the next attempt is within a minute")
			}
			return nil, nil
		}
		jwksFetched = time.Now()
		wait := make(chan struct{})
		jwksInFlight = wait
		jwksMu.Unlock()

		keys, err := fetchJWKS(ctx)

		jwksMu.Lock()
		jwksInFlight = nil
		if err != nil {
			noKeys := jwksKeys == nil
			if noKeys {
				jwksFetched = time.Now().Add(5*time.Second - jwksMinRefetch) // no keys at all: try again in 5 seconds, not in a minute
			}
			close(wait)
			jwksMu.Unlock()
			if noKeys {
				return nil, err
			}
			return nil, nil // keep the keys we have; this kid is not one of them
		}
		jwksKeys = keys
		k := keys[kid]
		close(wait)
		jwksMu.Unlock()
		return k, nil
	}
}

func b64json(seg string, out any) error {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(seg, "="))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// VerifyPush checks the OIDC token that Pub/Sub attaches to a push request. The token must be signed by Google
// (RS256), be issued by Google, name exactly this endpoint as its audience and exactly the configured service
// account as its verified email, and be inside its lifetime (60 seconds of clock skew allowed).
// The error is a *PushAuthError for a request to refuse, and another error when Google's keys cannot be loaded.
func VerifyPush(ctx context.Context, authorizationHeader, wantAudience, wantEmail string) error {
	if wantAudience == "" || wantEmail == "" {
		return denied(403, "push is not configured for this mailbox")
	}
	scheme, tok, _ := strings.Cut(strings.TrimSpace(authorizationHeader), " ")
	tok = strings.TrimSpace(tok)
	if !strings.EqualFold(scheme, "Bearer") || tok == "" {
		return denied(401, "no bearer token")
	}
	if len(tok) > 8192 {
		return denied(401, "token is too long")
	}
	seg := strings.Split(tok, ".")
	if len(seg) != 3 {
		return denied(401, "token is not a JWT")
	}
	var hdr struct{ Alg, Kid string }
	if b64json(seg[0], &hdr) != nil {
		return denied(401, "token header is not readable")
	}
	if hdr.Alg != "RS256" { // never "none", never a symmetric algorithm
		return denied(401, "token algorithm is not RS256")
	}
	if hdr.Kid == "" {
		return denied(401, "token names no key")
	}
	sig, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(seg[2], "="))
	if err != nil {
		return denied(401, "token signature is not readable")
	}
	key, err := signingKey(ctx, hdr.Kid)
	if err != nil {
		return err
	}
	if key == nil {
		return denied(401, "token is signed with an unknown key")
	}
	sum := sha256.Sum256([]byte(seg[0] + "." + seg[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig) != nil {
		return denied(401, "token signature is wrong")
	}
	// Only now is the payload trusted enough to read.
	var c struct {
		Iss           string
		Aud           json.RawMessage
		Email         string
		EmailVerified json.RawMessage `json:"email_verified"`
		Exp, Iat      float64
	}
	if b64json(seg[1], &c) != nil {
		return denied(401, "token payload is not readable")
	}
	now := time.Now()
	if c.Exp == 0 || now.After(time.Unix(int64(c.Exp), 0).Add(pushSkew)) {
		return denied(401, "token has expired")
	}
	if c.Iat == 0 || now.Add(pushSkew).Before(time.Unix(int64(c.Iat), 0)) {
		return denied(401, "token is not valid yet")
	}
	if c.Iss != "accounts.google.com" && c.Iss != "https://accounts.google.com" {
		return denied(403, "token is not from Google")
	}
	var aud string
	if json.Unmarshal(c.Aud, &aud) != nil || aud != wantAudience {
		return denied(403, "token is for another audience")
	}
	if ev := strings.Trim(string(c.EmailVerified), `"`); ev != "true" {
		return denied(403, "token email is not verified")
	}
	if c.Email == "" || !strings.EqualFold(c.Email, wantEmail) {
		return denied(403, "token is from another service account")
	}
	return nil
}

// PushPath is the public path prefix of the push webhook. The mailbox hash follows it.
const PushPath = "/webhooks/gmail/"

var reHash = regexp.MustCompile(`^[0-9a-f]{8}$`)

// PushHandler serves POST /webhooks/gmail/<hash>, the endpoint of a Pub/Sub push subscription.
// lookup finds the mailbox for a hash; sync saves that mailbox's new mail to the store.
//
// Order: find the mailbox (404), verify Google's token (401 or 403), then run the sync, and only after the
// sync has saved everything answer 204. A failed sync answers 500, so Pub/Sub sends the notification again.
// Answers carry no detail: the caller is on the internet.
func PushHandler(lookup func(hash string) (email, audience, serviceAccount string, ok bool), sync func(email string) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hash := strings.TrimPrefix(r.URL.Path, PushPath)
		if !reHash.MatchString(hash) {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		email, aud, sa, ok := lookup(hash)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if err := VerifyPush(r.Context(), r.Header.Get("Authorization"), aud, sa); err != nil {
			var pe *PushAuthError
			if errors.As(err, &pe) {
				if pe.Status == 401 {
					w.Header().Set("WWW-Authenticate", "Bearer")
				}
				http.Error(w, "not allowed", pe.Status)
				return
			}
			http.Error(w, "cannot verify the request now", http.StatusServiceUnavailable) // Pub/Sub tries again
			return
		}
		var env struct {
			Message struct{ Data string }
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		json.Unmarshal(body, &env)
		// Every mailbox of the project shares one topic, so this subscription also gets other mailboxes' notifications.
		if env.Message.Data != "" && !notificationIsFor(env.Message.Data, email) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		switch err := sync(email); {
		case err == nil, errors.Is(err, ErrNeedsRecovery):
			// needs_recovery: a retry cannot help and the notification holds no mail. The state is in health,
			// and the mailbox stays stopped until the user runs "landline sources recover".
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "not saved; send again", http.StatusInternalServerError)
		}
	})
}
