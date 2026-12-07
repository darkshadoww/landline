package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// DecodeStandardSecret parses a Standard Webhooks signing secret ("whsec_<base64>").
// When the whsec_ prefix is absent, the raw secret bytes are used directly.
func DecodeStandardSecret(secret string) ([]byte, error) {
	s := strings.TrimSpace(secret)
	if s == "" {
		return nil, errors.New("webhook signing secret is empty")
	}
	if rest, ok := strings.CutPrefix(s, "whsec_"); ok {
		b, err := base64.StdEncoding.DecodeString(rest)
		if err != nil {
			b, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(rest, "="))
		}
		if err != nil || len(b) == 0 {
			return nil, errors.New("whsec_ signing secret is not valid base64")
		}
		return b, nil
	}
	return []byte(s), nil
}

// SignStandard computes a Standard Webhooks v1 signature header:
// "v1,<base64(HMAC-SHA256(key, msgID + "." + timestamp + "." + body))>".
// Used by OpenAI Dots (MCP 2.0 events/subscribe) and xAI Grok Bot Webhook Triggers.
func SignStandard(secret, msgID string, ts int64, body []byte) (string, error) {
	if strings.TrimSpace(msgID) == "" {
		return "", errors.New("webhook-id is required")
	}
	key, err := DecodeStandardSecret(secret)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s.%d.", msgID, ts)
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

// VerifyStandard checks a Standard Webhooks delivery's timestamp skew and v1 HMAC signature.
func VerifyStandard(secret, msgID, tsHeader, sigHeader string, body []byte, now time.Time, maxSkew time.Duration) error {
	ts, err := strconv.ParseInt(strings.TrimSpace(tsHeader), 10, 64)
	if err != nil || ts <= 0 {
		return errors.New("invalid webhook-timestamp")
	}
	if maxSkew > 0 {
		diff := now.Sub(time.Unix(ts, 0))
		if diff < -maxSkew || diff > maxSkew {
			return errors.New("webhook-timestamp outside allowed skew")
		}
	}
	want, err := SignStandard(secret, msgID, ts, body)
	if err != nil {
		return err
	}
	for _, part := range strings.Fields(sigHeader) {
		if hmac.Equal([]byte(part), []byte(want)) {
			return nil
		}
	}
	return errors.New("webhook-signature mismatch")
}

// PostStandard sends a signed Standard Webhooks POST request. Redirects are disabled so signed payloads
// and headers never follow a redirect to another host.
func PostStandard(ctx context.Context, targetURL, secret, msgID, subscriptionID string, body []byte, client *http.Client) error {
	target, err := CheckURL(targetURL)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	sig, err := SignStandard(secret, msgID, now, body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return errors.New("the webhook URL is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "landline-webhook/1")
	req.Header.Set("webhook-id", msgID)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(now, 10))
	req.Header.Set("webhook-signature", sig)
	if subscriptionID != "" {
		req.Header.Set("X-MCP-Subscription-Id", subscriptionID)
	}
	if client == nil {
		client = &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("webhook not reachable: %s", NetError(err))
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook answered %s", resp.Status)
	}
	return nil
}
