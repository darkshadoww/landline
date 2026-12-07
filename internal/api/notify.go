package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

type notifyConfig struct {
	NtfyURL string `json:"ntfy_url"`
	MacOS   bool   `json:"macos"`
}

func (s *Server) loadNotifyConfig() notifyConfig {
	cfg := notifyConfig{MacOS: true}
	if !s.S.GetJSON("notify.config", &cfg) {
		cfg.MacOS = true
	}
	return cfg
}

func validNtfyURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.Trim(u.Path, "/") == "" {
		return fmt.Errorf("ntfy URL must include scheme, host, and topic (for example https://ntfy.sh/my-topic)")
	}
	return nil
}

// notifyUser sends a native macOS Notification Center alert and, when configured, an ntfy push notification.
func (s *Server) notifyUser(agentID, title, message, priority, clickURL string) (map[string]any, error) {
	title = strings.Join(strings.Fields(title), " ")
	message = strings.Join(strings.Fields(message), " ")
	if title == "" || message == "" {
		return nil, &apiErr{400, "invalid_request", "title and message are required", "", false}
	}
	if len(title) > 120 {
		title = store.Clip(title, 120)
	}
	if len(message) > 500 {
		message = store.Clip(message, 500)
	}
	priority = strings.ToLower(strings.TrimSpace(priority))
	switch priority {
	case "", "default", "normal":
		priority = "default"
	case "low", "high", "urgent", "max":
	default:
		priority = "default"
	}
	clickURL = strings.TrimSpace(clickURL)
	if clickURL != "" {
		if u, err := url.Parse(clickURL); err != nil || u.Scheme == "" {
			clickURL = ""
		}
	}

	cfg := s.loadNotifyConfig()
	channels := []string{}
	errs := []string{}

	if cfg.MacOS {
		// Pass title and message as argv to AppleScript so quotes/backslashes never inject code.
		script := `on run argv
display notification (item 2 of argv) with title (item 1 of argv)
end run`
		if _, err := osx.Quick(5*time.Second, "", "/usr/bin/osascript", "-e", script, title, message); err != nil {
			errs = append(errs, "macos: "+err.Error())
		} else {
			channels = append(channels, "macos")
		}
	}

	if cfg.NtfyURL != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.NtfyURL, strings.NewReader(message))
		if err != nil {
			errs = append(errs, "ntfy: "+err.Error())
		} else {
			req.Header.Set("Title", title)
			if priority != "default" {
				req.Header.Set("Priority", priority)
			}
			if clickURL != "" {
				req.Header.Set("Click", clickURL)
				req.Header.Set("Actions", "view, Open, "+clickURL)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errs = append(errs, "ntfy: "+err.Error())
			} else {
				io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				if resp.StatusCode >= 300 {
					errs = append(errs, fmt.Sprintf("ntfy: HTTP %d", resp.StatusCode))
				} else {
					channels = append(channels, "ntfy")
				}
			}
		}
	}

	s.S.Log(map[bool]string{true: "info", false: "warn"}[len(channels) > 0], "notify", "user notified",
		map[string]any{"agent": agentID, "channels": channels, "priority": priority, "errors": len(errs)})
	if len(channels) == 0 && len(errs) > 0 {
		return nil, &apiErr{502, "notify_failed", strings.Join(errs, "; "), "check macOS notification permissions or the ntfy URL in Settings", true}
	}
	res := map[string]any{"ok": true, "channels": channels}
	if len(errs) > 0 {
		res["warnings"] = errs
	}
	return res, nil
}

// notifyAPI is GET/POST /v1/notify: read or update macOS / ntfy alert settings.
func (s *Server) notifyAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, 200, s.loadNotifyConfig())
		return
	}
	if r.Method != http.MethodPost {
		fail(w, 405, "use GET or POST", "")
		return
	}
	in := body(r)
	cfg := s.loadNotifyConfig()
	if v, ok := in["ntfy_url"]; ok {
		v = strings.TrimSpace(v)
		if err := validNtfyURL(v); err != nil {
			fail(w, 400, err.Error(), "example: https://ntfy.sh/your-private-topic")
			return
		}
		cfg.NtfyURL = v
	}
	if v, ok := in["macos"]; ok {
		cfg.MacOS = v != "false" && v != "0"
	}
	s.S.SetJSON("notify.config", cfg)
	s.S.Log("info", "notify", "notification settings saved", map[string]any{"macos": cfg.MacOS, "ntfy_configured": cfg.NtfyURL != ""})
	writeJSON(w, 200, cfg)
}

// notifyTest is POST /v1/notify/test: sends one local test alert through configured channels.
func (s *Server) notifyTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	res, err := s.notifyUser("admin", "Landline test", "Notifications from Landline are working.", "default", "")
	if err != nil {
		fail(w, 502, err.Error(), "check macOS Notifications or the ntfy URL")
		return
	}
	writeJSON(w, 200, res)
}
