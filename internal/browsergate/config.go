// Package browsergate provides focused, authenticated remote human verification
// for browser CAPTCHAs, 2FA/PIN prompts, and macOS Passkey sheets through Landline.
package browsergate

import (
	"strings"

	"github.com/delty/landline/internal/store"
)

const (
	ConfigKVKey = "browser_gate.config"

	DefaultTTLSeconds          = 300 // 5 minutes
	MinTTLSeconds              = 60  // 1 minute
	MaxTTLSeconds              = 900 // 15 minutes
	DefaultIdleCloseSeconds    = 60  // close 60s after disconnect if unsolved
	DefaultSolvedCloseSeconds  = 3   // close 3s after solved/navigated
	DefaultCDPMuxURL           = "http://127.0.0.1:9225/mcp"
	DefaultFPS                 = 20
	DefaultQuality             = 0.78
)

// Config stores user-controlled Browser Gate settings in SQLite KV.
// Disabled by default (explicit opt-in).
type Config struct {
	Enabled             bool   `json:"enabled"`
	DefaultTTLSeconds   int    `json:"default_ttl_seconds"`
	IdleCloseSeconds    int    `json:"idle_close_seconds"`
	SolvedCloseSeconds  int    `json:"solved_close_seconds"`
	WatchSheets         bool   `json:"watch_sheets"`
	NotifyPhone         bool   `json:"notify_phone"`
	CDPMuxURL           string `json:"cdp_mux_url"`
}

func DefaultConfig() Config {
	return Config{
		Enabled:            false,
		DefaultTTLSeconds:  DefaultTTLSeconds,
		IdleCloseSeconds:   DefaultIdleCloseSeconds,
		SolvedCloseSeconds: DefaultSolvedCloseSeconds,
		WatchSheets:        true,
		NotifyPhone:        true,
		CDPMuxURL:          DefaultCDPMuxURL,
	}
}

func (c Config) Normalize() Config {
	if c.DefaultTTLSeconds < MinTTLSeconds {
		c.DefaultTTLSeconds = DefaultTTLSeconds
	}
	if c.DefaultTTLSeconds > MaxTTLSeconds {
		c.DefaultTTLSeconds = MaxTTLSeconds
	}
	if c.IdleCloseSeconds <= 0 {
		c.IdleCloseSeconds = DefaultIdleCloseSeconds
	}
	if c.IdleCloseSeconds > MaxTTLSeconds {
		c.IdleCloseSeconds = MaxTTLSeconds
	}
	if c.SolvedCloseSeconds <= 0 {
		c.SolvedCloseSeconds = DefaultSolvedCloseSeconds
	}
	if c.SolvedCloseSeconds > 30 {
		c.SolvedCloseSeconds = 30
	}
	c.CDPMuxURL = strings.TrimSpace(c.CDPMuxURL)
	if c.CDPMuxURL == "" {
		c.CDPMuxURL = DefaultCDPMuxURL
	}
	return c
}

func LoadConfig(s *store.Store) Config {
	cfg := DefaultConfig()
	if s != nil {
		_ = s.GetJSON(ConfigKVKey, &cfg)
	}
	return cfg.Normalize()
}

func SaveConfig(s *store.Store, cfg Config) Config {
	norm := cfg.Normalize()
	if s != nil {
		s.SetJSON(ConfigKVKey, norm)
	}
	return norm
}
