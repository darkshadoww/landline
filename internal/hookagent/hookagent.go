// Package hookagent wakes an agent runtime that takes a POST on /hooks/agent (OpenClaw, Hermes).
// The POST carries the wake notice (a batch id and counts), never message text. The agent then reads the batch
// from Landline with its own token.
package hookagent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/delty/landline/internal/codex"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
	"github.com/delty/landline/internal/webhook"
)

// Kind is the agent kind this adapter serves.
const Kind = "hook-agent"

// Adapter is safe for use from several goroutines. The zero value is ready.
type Adapter struct {
	Client *http.Client // nil means a client with a 30 s timeout that follows no redirect
}

func (a Adapter) client() *http.Client {
	if a.Client != nil {
		return a.Client
	}
	return &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Deliver asks the agent to start a turn now, in the session named landline-inbox.
func (a Adapter) Deliver(agent store.Agent, batch store.Batch, events []store.Event) error {
	product := agent.Config["product"]
	if product == "" {
		product = "openclaw"
	}
	again := "landline agents add " + product + " --id " + agent.ID + " --url <hooks url>"
	if agent.Config["url"] == "" {
		return fmt.Errorf("agent %s has no hook address. Run: %s", agent.ID, again)
	}
	target, err := webhook.CheckURL(agent.Config["url"])
	if err != nil {
		return fmt.Errorf("agent %s: %v. Run: %s", agent.ID, err, again)
	}
	body, _ := json.Marshal(map[string]any{"message": codex.Notice(batch, events), "name": "landline", "wakeMode": "now", "deliver": false, "sessionKey": "landline-inbox"})
	req, err := http.NewRequest("POST", target.String(), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("agent %s: the hook address is not valid. Run: %s", agent.ID, again)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "landline-hook/1")
	token, _ := osx.GetSecret("hookagent:" + agent.ID) // optional: a loopback agent may need none
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := a.client().Do(req)
	if err != nil {
		msg := "the agent's hook is not reachable: " + webhook.NetError(err) + ". Start the agent; Landline will retry"
		if token != "" {
			msg = strings.ReplaceAll(msg, token, "[token]")
		}
		return errors.New(msg)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("the agent's hook refused the token (%d). Run with the current hook token: %s --token-file <file>", resp.StatusCode, again)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return fmt.Errorf("the agent's hook answered %d. Check that hooks are turned on in the agent's config; Landline will retry", resp.StatusCode)
	}
	return nil
}
