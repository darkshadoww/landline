// Package fire wakes a Claude.ai cloud routine: one POST to the routine's /fire endpoint for each batch.
// The POST carries the wake notice (a batch id and counts), never message text. The routine then reads the
// batch from Landline with its own token.
//
// A routine may be fired a limited number of times. Landline allows 30 fires in any rolling hour for each agent
// and keeps the fire times in a file, so a restart does not reset the count. When no slot is free, Deliver
// returns ErrBudget with the time the next slot frees up; the batch stays ready and is tried again then.
package fire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/delty/landline/internal/codex"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
	"github.com/delty/landline/internal/webhook"
)

// Kind is the agent kind this adapter serves.
const Kind = "claude-routine"

const (
	Limit  = 30        // fires allowed for one agent ...
	Window = time.Hour // ... in any period of this length
)

// ErrBudget means no fire is allowed now. Until is when the next one is.
type ErrBudget struct {
	Until  time.Time
	Server bool // the routine endpoint said so (HTTP 429), not Landline's own count
}

func (e ErrBudget) Error() string {
	who := fmt.Sprintf("this routine has used its %d wakes for the hour", Limit)
	if e.Server {
		who = "the routine endpoint answered 429 (too many wakes)"
	}
	return fmt.Sprintf("%s; the next slot frees up at %s. Landline keeps the batch and retries then", who, e.Until.Local().Format("15:04:05"))
}

// RetryAt lets a caller read the time without importing this package.
func (e ErrBudget) RetryAt() time.Time { return e.Until }

// Adapter is safe for use from several goroutines. The zero value is ready.
type Adapter struct {
	Now    func() time.Time // the clock; nil means time.Now
	Client *http.Client     // nil means a client with a 30 s timeout that follows no redirect
	Dir    string           // where the fire-<agent>.json files live; "" means Landline's data folder
}

type state struct {
	Fires        []time.Time `json:"fires"`
	BlockedUntil time.Time   `json:"blocked_until,omitzero"`
}

var (
	mu       sync.Mutex // guards every state file
	unsafeID = regexp.MustCompile(`[^A-Za-z0-9._-]`)
)

func (a Adapter) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a Adapter) client() *http.Client {
	if a.Client != nil {
		return a.Client
	}
	return &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// StatePath is the file that holds one agent's fire times.
func (a Adapter) StatePath(agentID string) string {
	dir := a.Dir
	if dir == "" {
		dir = store.Home()
	}
	return filepath.Join(dir, "fire-"+unsafeID.ReplaceAllString(agentID, "_")+".json")
}

func load(path string, now time.Time) state {
	var st state
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &st) // a damaged file counts as empty: better one fire too many than a routine that never wakes
	}
	kept := st.Fires[:0]
	for _, t := range st.Fires {
		if now.Sub(t) < Window && !t.After(now.Add(time.Minute)) { // drop old entries, and entries from a clock that ran ahead
			kept = append(kept, t)
		}
	}
	st.Fires = kept
	return st
}

func save(path string, st state) error {
	b, _ := json.Marshal(st)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// reserve takes one slot, or says when one frees up.
func (a Adapter) reserve(agentID string) (time.Time, error) {
	mu.Lock()
	defer mu.Unlock()
	now, path := a.now(), a.StatePath(agentID)
	st := load(path, now)
	if st.BlockedUntil.After(now) {
		return now, ErrBudget{Until: st.BlockedUntil, Server: true}
	}
	if len(st.Fires) >= Limit {
		return now, ErrBudget{Until: st.Fires[len(st.Fires)-Limit].Add(Window)}
	}
	st.Fires, st.BlockedUntil = append(st.Fires, now), time.Time{}
	if err := save(path, st); err != nil {
		return now, fmt.Errorf("cannot record the wake in %s: %v. Check that Landline's data folder is writable", path, err)
	}
	return now, nil
}

// release gives a slot back when the request never counted (no answer, or a 429), and records a server block.
func (a Adapter) release(agentID string, at, blockedUntil time.Time) {
	mu.Lock()
	defer mu.Unlock()
	path := a.StatePath(agentID)
	st := load(path, a.now())
	for i, t := range st.Fires {
		if t.Equal(at) {
			st.Fires = append(st.Fires[:i], st.Fires[i+1:]...)
			break
		}
	}
	if blockedUntil.After(st.BlockedUntil) {
		st.BlockedUntil = blockedUntil
	}
	save(path, st)
}

// retryAfter reads a Retry-After header: seconds or an HTTP date. Without one, the wait is five minutes.
func retryAfter(h string, now time.Time) time.Time {
	h = strings.TrimSpace(h)
	if n, err := strconv.Atoi(h); err == nil && n >= 0 {
		return now.Add(min(time.Duration(n)*time.Second, 24*time.Hour))
	}
	if t, err := http.ParseTime(h); err == nil && t.After(now) {
		if t.Sub(now) > 24*time.Hour {
			return now.Add(24 * time.Hour)
		}
		return t
	}
	return now.Add(5 * time.Minute)
}

// Deliver fires the routine once with the wake notice.
func (a Adapter) Deliver(agent store.Agent, batch store.Batch, events []store.Event) error {
	again := "landline agents add claude-routine --id " + agent.ID + " --url <fire url> --token-file <file>"
	if agent.Config["fire_url"] == "" {
		return fmt.Errorf("agent %s has no routine address. Run: %s", agent.ID, again)
	}
	target, err := webhook.CheckURL(agent.Config["fire_url"])
	if err != nil {
		return fmt.Errorf("agent %s: %v. Run: %s", agent.ID, err, again)
	}
	token, err := osx.GetSecret("fire:" + agent.ID)
	if err != nil || token == "" {
		return fmt.Errorf("the routine token of agent %s is missing from the Keychain. Run: %s", agent.ID, again)
	}
	body, _ := json.Marshal(map[string]string{"text": codex.Notice(batch, events)})
	req, err := http.NewRequest("POST", target.String(), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("agent %s: the routine address is not valid. Run: %s", agent.ID, again)
	}
	beta := strings.TrimSpace(agent.Config["anthropic_beta"])
	if beta == "" {
		beta = strings.TrimSpace(os.Getenv("LANDLINE_FIRE_ANTHROPIC_BETA"))
	}
	if beta == "" {
		beta = "experimental-cc-routine-2026-04-01"
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", beta)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "landline-fire/1")

	at, err := a.reserve(agent.ID)
	if err != nil {
		return err
	}
	resp, err := a.client().Do(req)
	if err != nil {
		a.release(agent.ID, at, time.Time{})
		return errors.New(strings.ReplaceAll("the routine endpoint is not reachable: "+webhook.NetError(err)+". Landline will retry", token, "[token]"))
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		until := retryAfter(resp.Header.Get("Retry-After"), a.now())
		a.release(agent.ID, at, until)
		return ErrBudget{Until: until, Server: true}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		a.release(agent.ID, at, time.Time{})
		return fmt.Errorf("the routine endpoint refused the token (%d). Make a new token for the routine, then run: %s", resp.StatusCode, again)
	case resp.StatusCode == http.StatusNotFound:
		a.release(agent.ID, at, time.Time{})
		return fmt.Errorf("the routine endpoint answered 404: the address is wrong or the routine was deleted. Run: %s", again)
	case resp.StatusCode >= 500:
		a.release(agent.ID, at, time.Time{})
		return fmt.Errorf("the routine endpoint answered %d. Landline will retry; if it continues, check the routine at https://claude.ai/code/routines", resp.StatusCode)
	case resp.StatusCode >= 300:
		return fmt.Errorf("the routine endpoint answered %d. Landline will retry; if it continues, check the routine at https://claude.ai/code/routines", resp.StatusCode)
	}
	return nil
}
