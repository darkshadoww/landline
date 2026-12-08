// Package webhook is the base delivery layer: a signed HTTP POST to any URL the user sets.
// The payload holds a batch id and counts, never message text. The receiver reads the content with its token.
package webhook

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/delty/landline/internal/codex"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

type Adapter struct{ PublicURL func() string }

// CheckURL accepts https to any host, and plain http only to this Mac. A bearer token or a signed notice
// must not cross a network in the clear. The other POST adapters (fire, hookagent) use it too.
func CheckURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("the URL is not valid. It must look like https://host/path")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return nil, fmt.Errorf("the URL is not valid. It must look like https://host/path")
	}
	ip := net.ParseIP(host)
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && (host == "localhost" || (ip != nil && ip.IsLoopback())):
	default:
		return nil, fmt.Errorf("the URL must be https, or http on this Mac (127.0.0.1 or localhost)")
	}
	return u, nil
}

// NetError describes a failed request without the URL: a URL can hold a path or query that is a secret.
func NetError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Timeout() {
			return "no answer in time"
		}
		return ue.Err.Error()
	}
	return err.Error()
}

// Sign returns the Landline-Signature value for a body: t=<unix>,v1=<HMAC-SHA256 of "t.body">.
func Sign(secret string, t int64, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(m, "%d.", t)
	m.Write(body)
	return fmt.Sprintf("t=%d,v1=%s", t, hex.EncodeToString(m.Sum(nil)))
}

func (a Adapter) Deliver(agent store.Agent, batch store.Batch, events []store.Event) error {
	if agent.Config["url"] == "" {
		return fmt.Errorf("webhook agent %s has no URL. Add it again: landline agents add webhook --id %s --url https://...", agent.ID, agent.ID)
	}
	target, err := CheckURL(agent.Config["url"])
	if err != nil {
		return fmt.Errorf("webhook agent %s: %v. Add it again: landline agents add webhook --id %s --url https://...", agent.ID, err, agent.ID)
	}
	counts := map[string]int{}
	for _, e := range events {
		counts[e.Source+"/"+e.Bucket]++
	}
	notice := codex.Notice(batch, events)
	var body []byte
	if tpl := agent.Config["body"]; tpl != "" { // a custom body for triggers with their own format, e.g. {"text":"{{notice}}"}
		esc, _ := json.Marshal(notice)
		// "{{notice}}" in quotes becomes a JSON string; a bare {{notice}} inside a longer string is inserted escaped.
		inner := string(esc[1 : len(esc)-1])
		bid, _ := json.Marshal(batch.ID)
		body = []byte(strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(tpl, `"{{notice}}"`, string(esc)), "{{notice}}", inner), "{{batch_id}}", string(bid[1:len(bid)-1])))
	} else {
		apiURL := strings.TrimRight(a.PublicURL(), "/")
		payload := map[string]any{"type": "landline.batch", "batch_id": batch.ID, "agent": agent.ID, "mode": batch.Mode, "events": len(events),
			"counts": counts, "text": notice, "message": notice, "api": apiURL, "attempt": batch.Attempts + 1}
		if apiURL != "" {
			payload["skill_url"] = apiURL + "/skill.md"
		}
		body, _ = json.Marshal(payload)
	}
	req, err := http.NewRequest("POST", target.String(), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("the webhook URL is not valid. Add the agent again with a correct --url")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "landline-webhook/1")
	req.Header.Set("Landline-Batch", batch.ID) // receivers use it to drop a repeated delivery
	if agent.Config["unsigned"] != "1" {
		secret, err := osx.GetSecret("hook:" + agent.ID)
		if err != nil || strings.TrimSpace(secret) == "" {
			return fmt.Errorf("webhook agent %s: signing secret missing or unreadable in Keychain. Run landline doctor or add the agent again: landline agents add webhook --id %s --url https://...", agent.ID, agent.ID)
		}
		now := time.Now().Unix()
		req.Header.Set("Landline-Signature", Sign(secret, now, body))
		if agent.Config["standard_webhooks"] == "1" || strings.HasPrefix(strings.TrimSpace(secret), "whsec_") {
			msgID := "msg_" + batch.ID
			sig, err := SignStandard(secret, msgID, now, body)
			if err != nil {
				if agent.Config["standard_webhooks"] == "1" {
					return fmt.Errorf("webhook agent %s: signing secret is not valid for Standard Webhooks (%v). Add the agent again with a valid whsec_ secret", agent.ID, err)
				}
			} else {
				req.Header.Set("webhook-id", msgID)
				req.Header.Set("webhook-timestamp", fmt.Sprint(now))
				req.Header.Set("webhook-signature", sig)
			}
		}
	}
	if extra, err := osx.GetSecret("hookheaders:" + agent.ID); err == nil { // e.g. the bearer for a vendor trigger API
		var hs map[string]string
		json.Unmarshal([]byte(extra), &hs)
		for k, v := range hs {
			req.Header.Set(k, v)
		}
	}
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("webhook not reachable: %s. Landline will retry", NetError(err))
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook answered %s", resp.Status)
	}
	return nil
}
