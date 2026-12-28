// Package push delivers native Apple Push Notification service (APNs) alerts to paired Landline iOS devices,
// either directly over HTTP/2 (when a local APNs .p8 key is configured) or via Landline's stateless push relay.
package push

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const DefaultRelayURL = "https://landline-telemetry.vercel.app/api/v1/push"

// ErrInvalidToken indicates Apple rejected the device token as expired, mismatched, or unregistered.
var ErrInvalidToken = errors.New("apns device token is invalid or unregistered")

// DirectConfig enables direct Mac -> Apple APNs HTTP/2 delivery without a relay.
type DirectConfig struct {
	KeyP8    string
	KeyID    string
	TeamID   string
	BundleID string
}

// Message is one push notification destined for a paired Landline iOS device.
type Message struct {
	Token       string `json:"token"`
	Environment string `json:"environment"` // "production" or "sandbox"
	Title       string `json:"title"`
	Body        string `json:"body"`
	Priority    string `json:"priority,omitempty"`
	DeepLink    string `json:"deep_link,omitempty"`
	GateID      string `json:"gate_id,omitempty"`
	ThreadID    string `json:"thread_id,omitempty"`
}

// Client sends APNs pushes via direct APNs HTTP/2 (when configured) or via the stateless relay.
type Client struct {
	RelayURL   string
	Direct     *DirectConfig
	HTTPClient *http.Client

	mu       sync.Mutex
	jwtToken string
	jwtAt    time.Time
	privKey  *ecdsa.PrivateKey
}

// NewClient constructs a push client using LANDLINE_PUSH_RELAY_URL or DefaultRelayURL.
func NewClient(direct *DirectConfig) *Client {
	relay := strings.TrimSpace(os.Getenv("LANDLINE_PUSH_RELAY_URL"))
	if relay == "" {
		relay = DefaultRelayURL
	}
	return &Client{
		RelayURL:   relay,
		Direct:     direct,
		HTTPClient: &http.Client{Timeout: 12 * time.Second},
	}
}

// Send delivers one iOS push notification. Returns ErrInvalidToken when Apple reports BadDeviceToken or Unregistered.
func (c *Client) Send(ctx context.Context, msg Message) (string, error) {
	msg.Token = strings.TrimSpace(msg.Token)
	if !IsValidDeviceToken(msg.Token) {
		return "", ErrInvalidToken
	}
	msg.Environment = NormalizeEnv(msg.Environment)
	if c.Direct != nil && strings.TrimSpace(c.Direct.KeyP8) != "" && strings.TrimSpace(c.Direct.KeyID) != "" && strings.TrimSpace(c.Direct.TeamID) != "" {
		return c.sendDirect(ctx, msg)
	}
	return c.sendRelay(ctx, msg)
}

// IsValidDeviceToken checks that a raw APNs hex token looks syntactically valid.
func IsValidDeviceToken(tok string) bool {
	if len(tok) < 32 || len(tok) > 256 || len(tok)%2 != 0 {
		return false
	}
	for i := 0; i < len(tok); i++ {
		ch := tok[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
			return false
		}
	}
	return true
}

// NormalizeEnv returns "sandbox" or "production".
func NormalizeEnv(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "sandbox", "development", "dev":
		return "sandbox"
	default:
		return "production"
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 12 * time.Second}
}

func (c *Client) sendRelay(ctx context.Context, msg Message) (string, error) {
	if strings.TrimSpace(c.RelayURL) == "" {
		return "", errors.New("push relay URL is empty")
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.RelayURL, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	var out struct {
		OK     bool   `json:"ok"`
		APNsID string `json:"apns_id"`
		Reason string `json:"reason"`
		Error  string `json:"error"`
	}
	_ = json.Unmarshal(body, &out)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && out.OK {
		return out.APNsID, nil
	}
	reason := strings.TrimSpace(out.Reason)
	if reason == "" {
		reason = strings.TrimSpace(out.Error)
	}
	if isInvalidTokenReason(resp.StatusCode, reason) {
		return "", fmt.Errorf("%w: %s", ErrInvalidToken, reason)
	}
	if reason == "" {
		reason = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return "", fmt.Errorf("apns relay: %s", reason)
}

func (c *Client) sendDirect(ctx context.Context, msg Message) (string, error) {
	jwt, err := c.directJWT()
	if err != nil {
		return "", err
	}
	host := "api.push.apple.com"
	if msg.Environment == "sandbox" {
		host = "api.sandbox.push.apple.com"
	}
	topic := strings.TrimSpace(c.Direct.BundleID)
	if topic == "" {
		topic = "app.landline.voice"
	}
	apnsPriority := "10"
	if strings.EqualFold(msg.Priority, "low") {
		apnsPriority = "5"
	}
	interruption := "active"
	if strings.EqualFold(msg.Priority, "urgent") || strings.EqualFold(msg.Priority, "max") || msg.GateID != "" {
		interruption = "time-sensitive"
	}
	aps := map[string]any{
		"alert":              map[string]string{"title": msg.Title, "body": msg.Body},
		"sound":              "default",
		"interruption-level": interruption,
	}
	if msg.ThreadID != "" {
		aps["thread-id"] = msg.ThreadID
	}
	payload := map[string]any{"aps": aps}
	if msg.GateID != "" {
		aps["category"] = "BROWSER_GATE"
		payload["gate_id"] = msg.GateID
	}
	if msg.DeepLink != "" {
		payload["deep_link"] = msg.DeepLink
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("https://%s/3/device/%s", host, msg.Token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "bearer "+jwt)
	req.Header.Set("apns-topic", topic)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("apns-priority", apnsPriority)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode == http.StatusOK {
		return resp.Header.Get("apns-id"), nil
	}
	var errBody struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(body, &errBody)
	if isInvalidTokenReason(resp.StatusCode, errBody.Reason) {
		return "", fmt.Errorf("%w: %s", ErrInvalidToken, errBody.Reason)
	}
	reason := strings.TrimSpace(errBody.Reason)
	if reason == "" {
		reason = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return "", fmt.Errorf("apns: %s", reason)
}

func isInvalidTokenReason(status int, reason string) bool {
	if status == http.StatusGone {
		return true
	}
	switch reason {
	case "BadDeviceToken", "Unregistered", "DeviceTokenNotForTopic":
		return true
	default:
		return false
	}
}

func (c *Client) directJWT() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jwtToken != "" && time.Since(c.jwtAt) < 45*time.Minute {
		return c.jwtToken, nil
	}
	if c.privKey == nil {
		key, err := parseP8PrivateKey(c.Direct.KeyP8)
		if err != nil {
			return "", err
		}
		c.privKey = key
	}
	now := time.Now()
	hdrBytes, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": strings.TrimSpace(c.Direct.KeyID)})
	clmBytes, _ := json.Marshal(map[string]any{"iss": strings.TrimSpace(c.Direct.TeamID), "iat": now.Unix()})
	enc := base64.RawURLEncoding
	unsigned := enc.EncodeToString(hdrBytes) + "." + enc.EncodeToString(clmBytes)
	digest := sha256.Sum256([]byte(unsigned))
	r, s, err := ecdsa.Sign(rand.Reader, c.privKey, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	rBytes, sBytes := r.Bytes(), s.Bytes()
	copy(sig[32-len(rBytes):32], rBytes)
	copy(sig[64-len(sBytes):64], sBytes)
	c.jwtToken = unsigned + "." + enc.EncodeToString(sig)
	c.jwtAt = now
	return c.jwtToken, nil
}

func parseP8PrivateKey(raw string) (*ecdsa.PrivateKey, error) {
	text := strings.TrimSpace(raw)
	if !strings.Contains(text, "BEGIN PRIVATE KEY") {
		if dec, err := base64.StdEncoding.DecodeString(text); err == nil && strings.Contains(string(dec), "BEGIN PRIVATE KEY") {
			text = string(dec)
		}
	}
	text = strings.ReplaceAll(text, "\\n", "\n")
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		return nil, errors.New("invalid APNs .p8 PEM")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	ec, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("APNs key must be an ECDSA P-256 private key")
	}
	return ec, nil
}
