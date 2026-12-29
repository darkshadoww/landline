package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/delty/landline/internal/core"
	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/push"
	"github.com/delty/landline/internal/store"
	"github.com/delty/landline/internal/threads"
	"github.com/delty/landline/internal/voice"
	qrcode "github.com/skip2/go-qrcode"
)

const voiceDevicesKVKey = "voice.devices"

type pairedVoiceDevice struct {
	ID            string `json:"id"`
	AgentID       string `json:"agent_id"`
	Name          string `json:"name"`
	CreatedAt     string `json:"created_at"`
	LastSeen      string `json:"last_seen"`
	PushToken     string `json:"push_token,omitempty"`
	PushEnv       string `json:"push_env,omitempty"`
	PushBundleID  string `json:"push_bundle_id,omitempty"`
	PushUpdatedAt string `json:"push_updated_at,omitempty"`
}

type publicVoiceDevice struct {
	ID            string `json:"id"`
	AgentID       string `json:"agent_id"`
	Name          string `json:"name"`
	CreatedAt     string `json:"created_at"`
	LastSeen      string `json:"last_seen"`
	PushReady     bool   `json:"push_ready"`
	PushEnv       string `json:"push_env,omitempty"`
	PushUpdatedAt string `json:"push_updated_at,omitempty"`
}

func (s *Server) publicVoiceDevices() []publicVoiceDevice {
	raw := s.loadVoiceDevices()
	out := make([]publicVoiceDevice, 0, len(raw))
	for _, d := range raw {
		out = append(out, publicVoiceDevice{
			ID:            d.ID,
			AgentID:       d.AgentID,
			Name:          d.Name,
			CreatedAt:     d.CreatedAt,
			LastSeen:      d.LastSeen,
			PushReady:     strings.TrimSpace(d.PushToken) != "",
			PushEnv:       d.PushEnv,
			PushUpdatedAt: d.PushUpdatedAt,
		})
	}
	return out
}

func (s *Server) clearVoiceDevicePushToken(agentID string) {
	list := s.loadVoiceDevices()
	changed := false
	for i := range list {
		if list[i].AgentID == agentID && list[i].PushToken != "" {
			list[i].PushToken = ""
			list[i].PushEnv = ""
			list[i].PushBundleID = ""
			list[i].PushUpdatedAt = ""
			changed = true
		}
	}
	if changed {
		s.saveVoiceDevices(list)
	}
}

func (s *Server) voiceMgr() *voice.Manager {
	s.voiceMu.Lock()
	defer s.voiceMu.Unlock()
	if s.voiceMgrCache == nil {
		s.voiceMgrCache = voice.NewManager(s.S)
	}
	return s.voiceMgrCache
}

func (s *Server) voiceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/voice/pair/start", s.admin(s.voicePairStart))
	mux.HandleFunc("/v1/voice/pair/complete", s.voicePairComplete)
	mux.HandleFunc("/v1/voice/open-xcode", s.localAdmin(s.voiceOpenXcode))
	mux.HandleFunc("/v1/voice/status", s.voiceAuth(s.voiceStatus))
	mux.HandleFunc("/v1/voice/push-token", s.voiceAuth(s.voicePushToken))
	mux.HandleFunc("/v1/voice/config", s.voiceAuth(s.voiceConfig))
	mux.HandleFunc("/v1/voice/targets", s.voiceAuth(s.voiceTargets))
	mux.HandleFunc("/v1/voice/thread", s.voiceAuth(s.voiceThread))
	mux.HandleFunc("/v1/voice/stream", s.voiceAuth(s.voiceStream))
	mux.HandleFunc("/v1/voice/dispatch", s.voiceAuth(s.voiceDispatch))
	mux.HandleFunc("/v1/voice/share", s.voiceAuth(s.voiceShare))
	mux.HandleFunc("/v1/voice/dispatches", s.voiceAuth(s.voiceDispatches))
	mux.HandleFunc("/v1/voice/dispatches/", s.voiceAuth(s.voiceDispatchOne))
	mux.HandleFunc("/v1/voice/vocab", s.voiceAuth(s.voiceVocab))
	mux.HandleFunc("/v1/voice/vocab/term", s.voiceAuth(s.voiceVocabTerm))
	mux.HandleFunc("/v1/voice/vocab/term/", s.voiceAuth(s.voiceVocabTermOne))
	mux.HandleFunc("/v1/voice/vocab/correction", s.voiceAuth(s.voiceVocabCorrection))
	mux.HandleFunc("/v1/voice/vocab/correction/", s.voiceAuth(s.voiceVocabCorrectionOne))
	mux.HandleFunc("/v1/voice/vocab/reset", s.voiceAuth(s.voiceVocabReset))
	mux.HandleFunc("/v1/voice/devices/", s.admin(s.voiceDeviceOne))
}

// voiceAuth accepts either the loopback admin token (Mac dashboard) OR a valid paired iPhone device token
// (Kind == "ios-voice") over Landline's public HTTPS endpoint or LAN/Tailnet.
func (s *Server) voiceAuth(h func(http.ResponseWriter, *http.Request, *caller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := s.who(r)
		if c == nil {
			writeJSON(w, 401, map[string]any{
				"ok":       false,
				"landline": true,
				"code":     "unauthorized",
				"error":    "missing or invalid Landline token",
				"fix":      "pair your iPhone from Landline's iPhone tab",
			})
			return
		}
		if c.admin && s.remote(r) {
			fail(w, 403, "admin token is loopback-only", "use a paired iPhone device token over public URLs")
			return
		}
		if c.agent != nil {
			if c.agent.Kind != "ios-voice" {
				fail(w, 403, "paired iPhone device token required", "pair your iPhone from Landline's iPhone tab instead of using an AI agent token")
				return
			}
			s.touchVoiceDevice(c.agent.ID)
		}
		h(w, r, c)
	}
}

func (s *Server) voiceServerURL() (publicURL, preferredURL string) {
	publicURL = strings.TrimRight(strings.TrimSpace(s.S.Get("ingress.url")), "/")
	if publicURL != "" {
		return publicURL, publicURL
	}
	port := "47600"
	if _, p, err := net.SplitHostPort(s.Addr); err == nil && p != "" {
		port = p
	}
	if ip := localLANIP(); ip != "" {
		return "", "http://" + ip + ":" + port
	}
	return "", "http://127.0.0.1:" + port
}

func localLANIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP != nil {
				if ip4 := ipnet.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
					return ip4.String()
				}
			}
		}
	}
	return ""
}

var voiceRandReader io.Reader = rand.Reader

func randomSixDigitCode() (string, error) {
	n, err := rand.Int(voiceRandReader, big.NewInt(1000000))
	if err != nil {
		return "", fmt.Errorf("generate pairing code: %w", err)
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

func (s *Server) loadVoiceDevices() []pairedVoiceDevice {
	list := []pairedVoiceDevice{}
	s.S.GetJSON(voiceDevicesKVKey, &list)
	if list == nil {
		list = []pairedVoiceDevice{}
	}
	return list
}

func (s *Server) saveVoiceDevices(list []pairedVoiceDevice) {
	s.S.SetJSON(voiceDevicesKVKey, list)
}

func (s *Server) touchVoiceDevice(agentID string) {
	list := s.loadVoiceDevices()
	changed := false
	now := store.Now()
	for i := range list {
		if list[i].AgentID == agentID {
			list[i].LastSeen = now
			changed = true
		}
	}
	if changed {
		s.saveVoiceDevices(list)
	}
}

// POST /v1/voice/pair/start (admin, loopback) — generates a 10-minute 6-digit pairing code + QR code PNG.
func (s *Server) voicePairStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	code, err := randomSixDigitCode()
	if err != nil {
		fail(w, 500, "failed to generate pairing code", "try generating a pairing code again")
		return
	}
	expires := time.Now().Add(10 * time.Minute)
	s.S.PutToken("voice_pair:"+code, store.OAuthToken{Kind: "voice_pair"}, 10*time.Minute)

	pubURL, prefURL := s.voiceServerURL()
	deepLink := fmt.Sprintf("landline://pair?url=%s&code=%s", url.QueryEscape(prefURL), url.QueryEscape(code))
	qrDataURI := ""
	if png, err := qrcode.Encode(deepLink, qrcode.Medium, 256); err == nil {
		qrDataURI = "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
	}
	s.S.Log("info", "voice", "iPhone pairing code created", map[string]any{"has_public_url": pubURL != ""})
	writeJSON(w, 200, map[string]any{
		"ok":             true,
		"code":           code,
		"url":            prefURL,
		"public_url":     pubURL,
		"has_public_url": pubURL != "",
		"deep_link":      deepLink,
		"qr_png":         qrDataURI,
		"expires_at":     expires.UTC().Format(time.RFC3339),
	})
}

// POST /v1/voice/pair/complete (public, rate-limited) — exchanges a 6-digit code for a dedicated device token.
func (s *Server) voicePairComplete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	if !s.unauth.allow(12) {
		writeJSON(w, 429, map[string]any{"ok": false, "code": "rate_limited", "error": "too many pairing attempts", "fix": "wait one minute and generate a fresh code in Landline"})
		return
	}
	var req struct {
		Code       string `json:"code"`
		DeviceName string `json:"device_name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "code": "invalid_request", "error": "invalid JSON", "fix": ""})
		return
	}
	code := strings.ReplaceAll(strings.TrimSpace(req.Code), " ", "")
	code = strings.ReplaceAll(code, "-", "")
	if len(code) != 6 {
		writeJSON(w, 400, map[string]any{"ok": false, "code": "code_invalid", "error": "pairing code must be 6 digits", "fix": "open Landline on your Mac and generate a pairing code"})
		return
	}
	if tok := s.S.TakeToken("voice_pair:"+code, "voice_pair"); tok == nil {
		writeJSON(w, 401, map[string]any{"ok": false, "code": "code_expired", "error": "pairing code is invalid or expired", "fix": "generate a new code in Landline's iPhone tab"})
		return
	}
	deviceName := strings.TrimSpace(req.DeviceName)
	if deviceName == "" {
		deviceName = "iPhone"
	}
	if len(deviceName) > 60 {
		deviceName = deviceName[:60]
	}

	s.agentIDMu.Lock()
	agentID := "ios-voice"
	if s.S.Agent(agentID) != nil {
		for n := 2; n < 50; n++ {
			cand := fmt.Sprintf("ios-voice-%d", n)
			if s.S.Agent(cand) == nil {
				agentID = cand
				break
			}
		}
	}
	token := randomToken("llv_")
	ag := store.Agent{
		ID:     agentID,
		Name:   deviceName + " (Landline Voice)",
		Kind:   "ios-voice",
		Scopes: "events:read",
		Config: map[string]string{
			"product":     "ios-voice",
			"device_name": deviceName,
			"send":        "off",
			"verified_at": store.Now(),
		},
	}
	s.S.SaveAgent(ag, store.Hash(token))
	s.agentIDMu.Unlock()
	_ = osx.SetSecret("agent:"+agentID, token)

	dev := pairedVoiceDevice{
		ID:        agentID,
		AgentID:   agentID,
		Name:      deviceName,
		CreatedAt: store.Now(),
		LastSeen:  store.Now(),
	}
	devs := append([]pairedVoiceDevice{dev}, s.loadVoiceDevices()...)
	s.saveVoiceDevices(devs)

	_, prefURL := s.voiceServerURL()
	cfg := s.voiceMgr().Config()
	vocab := s.voiceMgr().Vocab()
	s.S.Log("info", "voice", "iPhone paired", map[string]any{"agent": agentID, "device": deviceName})
	writeJSON(w, 200, map[string]any{
		"ok":                 true,
		"token":              token,
		"agent_id":           agentID,
		"device_name":        deviceName,
		"server_url":         prefURL,
		"effective_provider": voice.EffectiveProvider(cfg.Provider),
		"vocab_version":      vocab.Version,
	})
}

func (s *Server) voiceStatus(w http.ResponseWriter, r *http.Request, c *caller) {
	if r.Method != http.MethodGet {
		fail(w, 405, "use GET", "")
		return
	}
	mgr := s.voiceMgr()
	cfg := mgr.Config()
	vocab := mgr.Vocab()
	pubURL, prefURL := s.voiceServerURL()
	var inboxInfo map[string]any
	if ag := s.resolveVoiceInboxAgent(cfg.DefaultAgent); ag != nil {
		ch, _ := s.wakeChannelOf(*ag)
		inboxInfo = map[string]any{
			"id":           ag.ID,
			"name":         firstNonEmpty(ag.Name, ag.ID),
			"kind":         ag.Kind,
			"wake_channel": ch,
		}
	}
	writeJSON(w, 200, map[string]any{
		"ok":                 true,
		"connected":          true,
		"server_url":         prefURL,
		"public_url":         pubURL,
		"has_public_url":     pubURL != "",
		"config":             cfg,
		"inbox_agent":        inboxInfo,
		"effective_provider": voice.EffectiveProvider(cfg.Provider),
		"providers":          voice.ProvidersStatus(),
		"vocab_version":      vocab.Version,
		"vocab_count":        len(vocab.Terms),
		"correction_count":   len(vocab.Corrections),
		"stats":              vocab.Stats,
		"paired_devices":     s.publicVoiceDevices(),
		"recent_dispatches":  mgr.Dispatches(10),
		"has_ios_project":    findIOSXcodeProject() != "",
		"ios_install":        currentIOSInstallStatus(),
		"ios_update":         s.iosUpdateMetadata(),
		"browser_gate":       s.browserGateSummary(r.Context()),
	})
}

// POST /v1/voice/push-token (paired iPhone Bearer token) — registers or clears an APNs device token.
func (s *Server) voicePushToken(w http.ResponseWriter, r *http.Request, c *caller) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	if c.agent == nil {
		fail(w, 400, "device token required", "call from a paired Landline iOS device")
		return
	}
	var req struct {
		Token       string `json:"token"`
		Environment string `json:"environment"`
		BundleID    string `json:"bundle_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		fail(w, 400, "invalid JSON", "")
		return
	}
	tok := strings.TrimSpace(req.Token)
	if tok != "" && !push.IsValidDeviceToken(tok) {
		fail(w, 400, "invalid APNs device token", "pass a hex-encoded APNs device token")
		return
	}
	env := push.NormalizeEnv(req.Environment)
	bundleID := strings.TrimSpace(req.BundleID)
	if len(bundleID) > 120 {
		bundleID = bundleID[:120]
	}

	list := s.loadVoiceDevices()
	found := false
	now := store.Now()
	for i := range list {
		if list[i].AgentID == c.agent.ID {
			list[i].PushToken = tok
			if tok != "" {
				list[i].PushEnv = env
				list[i].PushBundleID = bundleID
				list[i].PushUpdatedAt = now
			} else {
				list[i].PushEnv = ""
				list[i].PushBundleID = ""
				list[i].PushUpdatedAt = ""
			}
			list[i].LastSeen = now
			found = true
		} else if tok != "" && strings.EqualFold(strings.TrimSpace(list[i].PushToken), tok) {
			list[i].PushToken = ""
			list[i].PushEnv = ""
			list[i].PushBundleID = ""
			list[i].PushUpdatedAt = ""
		}
	}
	if !found {
		list = append(list, pairedVoiceDevice{
			ID:            c.agent.ID,
			AgentID:       c.agent.ID,
			Name:          firstNonEmpty(c.agent.Config["device_name"], firstNonEmpty(c.agent.Name, "iPhone")),
			CreatedAt:     now,
			LastSeen:      now,
			PushToken:     tok,
			PushEnv:       env,
			PushBundleID:  bundleID,
			PushUpdatedAt: now,
		})
	}
	s.saveVoiceDevices(list)
	s.S.Log("info", "voice", "iOS push token updated", map[string]any{"agent": c.agent.ID, "registered": tok != "", "env": env})
	writeJSON(w, 200, map[string]any{"ok": true, "push_ready": tok != "", "environment": env})
}

func findIOSXcodeProject() string {
	candidates := []string{}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(wd, "ios", "LandlineVoice.xcodeproj"))
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		for i := 0; i < 4; i++ {
			candidates = append(candidates, filepath.Join(dir, "ios", "LandlineVoice.xcodeproj"))
			dir = filepath.Dir(dir)
		}
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return p
		}
	}
	return ""
}

func (s *Server) voiceOpenXcode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	p := findIOSXcodeProject()
	if p == "" {
		fail(w, 404, "iOS Xcode project not found alongside this build", "clone the repository, run cd ios && xcodegen generate, and open ios/LandlineVoice.xcodeproj")
		return
	}
	if err := exec.Command("/usr/bin/open", p).Start(); err != nil {
		fail(w, 500, "could not open Xcode: "+err.Error(), "open ios/LandlineVoice.xcodeproj manually")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "path": p})
}

func (s *Server) voiceConfig(w http.ResponseWriter, r *http.Request, c *caller) {
	mgr := s.voiceMgr()
	if r.Method == http.MethodGet {
		cfg := mgr.Config()
		writeJSON(w, 200, map[string]any{
			"ok":                 true,
			"config":             cfg,
			"effective_provider": voice.EffectiveProvider(cfg.Provider),
			"providers":          voice.ProvidersStatus(),
			"ios_update":         s.iosUpdateMetadata(),
		})
		return
	}
	if r.Method != http.MethodPut && r.Method != http.MethodPost {
		fail(w, 405, "use GET, PUT, or POST", "")
		return
	}
	var req struct {
		Provider       *string `json:"provider"`
		STTProvider    *string `json:"stt_provider"`
		RoutingMode    *string `json:"routing_mode"`
		AutoRoute      *bool   `json:"auto_route"`
		AutoLearn      *bool   `json:"auto_learn"`
		DefaultAgent   *string `json:"default_agent"`
		DefaultHarness *string `json:"default_harness"`
		KeyProvider    string  `json:"key_provider"`
		APIKey         string  `json:"api_key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<10)).Decode(&req); err != nil {
		fail(w, 400, "invalid JSON", "")
		return
	}
	if req.Provider == nil && req.STTProvider != nil {
		req.Provider = req.STTProvider
	}
	if strings.TrimSpace(req.APIKey) != "" && strings.TrimSpace(req.KeyProvider) != "" {
		isVoiceDevice := c.agent != nil && (c.agent.Kind == "ios-voice" || c.agent.Kind == "voice" || c.agent.Config["product"] == "ios-voice")
		if !c.admin && !isVoiceDevice {
			fail(w, 403, "API keys can only be saved from the Mac Landline dashboard or paired iPhone app", "")
			return
		}
		kp := strings.ToLower(strings.TrimSpace(req.KeyProvider))
		switch kp {
		case "deepgram", "openai", "gemini":
			if err := osx.SetSecret("voice:key:"+kp, strings.TrimSpace(req.APIKey)); err != nil {
				fail(w, 500, "could not store API key in Keychain", err.Error())
				return
			}
			s.S.Log("info", "voice", "saved STT provider API key", map[string]any{"provider": kp})
		default:
			fail(w, 400, "key_provider must be deepgram, openai, or gemini", "")
			return
		}
	}
	cfg := mgr.Config()
	if req.Provider != nil {
		cfg.Provider = strings.TrimSpace(*req.Provider)
	}
	if req.RoutingMode != nil {
		cfg.RoutingMode = strings.TrimSpace(*req.RoutingMode)
	} else if req.AutoRoute != nil {
		if *req.AutoRoute {
			cfg.RoutingMode = "direct"
		} else {
			cfg.RoutingMode = "inbox"
		}
	}
	if req.AutoLearn != nil {
		cfg.AutoLearn = *req.AutoLearn
	}
	if req.DefaultAgent != nil {
		cfg.DefaultAgent = strings.TrimSpace(*req.DefaultAgent)
	}
	if req.DefaultHarness != nil {
		cfg.DefaultHarness = strings.TrimSpace(*req.DefaultHarness)
	}
	cfg = mgr.SaveConfig(cfg)
	var inboxInfo map[string]any
	if ag := s.resolveVoiceInboxAgent(cfg.DefaultAgent); ag != nil {
		ch, _ := s.wakeChannelOf(*ag)
		inboxInfo = map[string]any{
			"id":           ag.ID,
			"name":         firstNonEmpty(ag.Name, ag.ID),
			"kind":         ag.Kind,
			"wake_channel": ch,
		}
	}
	writeJSON(w, 200, map[string]any{
		"ok":                 true,
		"config":             cfg,
		"inbox_agent":        inboxInfo,
		"effective_provider": voice.EffectiveProvider(cfg.Provider),
		"providers":          voice.ProvidersStatus(),
	})
}

func (s *Server) voiceTargets(w http.ResponseWriter, r *http.Request, c *caller) {
	if r.Method != http.MethodGet {
		fail(w, 405, "use GET", "")
		return
	}
	cfg := s.voiceMgr().Config()
	cands, agents := s.liveVoiceTargets()
	var inboxInfo map[string]any
	if ag := s.resolveVoiceInboxAgent(cfg.DefaultAgent); ag != nil {
		ch, _ := s.wakeChannelOf(*ag)
		inboxInfo = map[string]any{
			"id":           ag.ID,
			"name":         firstNonEmpty(ag.Name, ag.ID),
			"kind":         ag.Kind,
			"wake_channel": ch,
		}
	}
	writeJSON(w, 200, map[string]any{
		"ok":          true,
		"inbox_agent": inboxInfo,
		"harnesses":   threads.DetectedHarnesses(),
		"threads":     cands,
		"agents":      agents,
	})
}

func (s *Server) readThread(harness, threadID string, turns int) (*threads.ThreadContext, error) {
	if s.ReadThread != nil {
		return s.ReadThread(harness, threadID, turns)
	}
	return threads.Read(harness, threadID, turns)
}

// voiceThread handles GET /v1/voice/thread?harness=<harness>&thread_id=<id>&turns=<N>
// so paired iOS devices can open any harness thread (Antigravity, Claude Code, Codex, etc.)
// directly from an alert deep link (landline://thread?harness=...&thread_id=...).
func (s *Server) voiceThread(w http.ResponseWriter, r *http.Request, _ *caller) {
	if r.Method != http.MethodGet {
		fail(w, 405, "use GET", "")
		return
	}
	q := r.URL.Query()
	harness := strings.TrimSpace(q.Get("harness"))
	threadID := strings.TrimSpace(q.Get("thread_id"))
	if threadID == "" {
		threadID = strings.TrimSpace(q.Get("id"))
	}
	if harness == "" || threadID == "" {
		fail(w, 400, "harness and thread_id are required", "pass ?harness=antigravity-app&thread_id=<id>")
		return
	}
	turns, _ := strconv.Atoi(q.Get("turns"))
	if turns <= 0 {
		turns = 12
	}
	if turns > 30 {
		turns = 30
	}
	tc, err := s.readThread(harness, threadID, turns)
	if err != nil {
		fail(w, 404, err.Error(), "verify the thread exists on this Mac")
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok":     true,
		"thread": tc,
	})
}

// resolveVoiceInboxAgent resolves whichever connected Landline agent currently hosts the user's inbox,
// regardless of harness (Antigravity, Codex, Claude Code, Dots, Muse, Grok Bot, webhooks, etc.).
// When no voice-specific override is set, it shares Landline's single Primary Inbox agent.
func (s *Server) resolveVoiceInboxAgent(defaultAgentID string) *store.Agent {
	if want := strings.TrimSpace(defaultAgentID); want != "" {
		for _, ag := range s.S.Agents() {
			if core.IsInboxEligible(ag) && strings.EqualFold(ag.ID, want) {
				cp := ag
				return &cp
			}
		}
	}
	if s.P != nil {
		return s.P.PrimaryInboxAgent()
	}
	return nil
}

func (s *Server) liveVoiceTargets() ([]threads.Candidate, []voice.AgentCandidate) {
	cfg := s.voiceMgr().Config()
	inboxAg := s.resolveVoiceInboxAgent(cfg.DefaultAgent)
	inboxID := ""
	if inboxAg != nil {
		inboxID = inboxAg.ID
	}
	exclude := map[string]bool{}
	agents := []voice.AgentCandidate{}
	for _, ag := range s.S.Agents() {
		if tid := strings.TrimSpace(ag.Config["thread_id"]); tid != "" {
			exclude[tid] = true
		}
		if ag.Kind == "ios-voice" || ag.Config["product"] == "ios-voice" || ag.Config["product"] == "local-threads" {
			continue
		}
		ch, _ := s.wakeChannelOf(ag)
		agents = append(agents, voice.AgentCandidate{
			ID:          ag.ID,
			Name:        firstNonEmpty(ag.Name, ag.ID),
			Kind:        ag.Kind,
			WakeChannel: ch,
			IsInbox:     ag.ID == inboxID,
		})
	}
	res := threads.Search(threads.SearchOpts{
		Days:       14,
		Limit:      30,
		ExcludeIDs: exclude,
	})
	return res.Candidates, agents
}

func (s *Server) resolveVoiceMode(requestedMode string, autoRouteOverride *bool, cfg voice.Config, explicitThread, explicitAgent string) string {
	if explicitThread != "" || explicitAgent != "" {
		return ""
	}
	m := strings.ToLower(strings.TrimSpace(requestedMode))
	switch m {
	case "new_thread":
		return "new_thread"
	case "direct":
		return "auto"
	case "inbox":
		return "inbox"
	case "auto", "":
		if autoRouteOverride != nil && !*autoRouteOverride {
			return "inbox"
		}
		if cfg.RoutingMode == "direct" {
			return "auto"
		}
		return "inbox"
	default:
		return "inbox"
	}
}

// deliverVoicePromptToInbox publishes a first-class USER_PROMPT event (source="voice", kind="user_prompt")
// directly to the target Landline inbox agent and wakes it via its native adapter (works across any harness:
// Antigravity, Codex, Claude Code, Dots, Muse, Grok Bot, webhooks, or polling).
func (s *Server) deliverVoicePromptToInbox(target *store.Agent, d voice.Dispatch) (string, error) {
	if s.S.Get("paused") == "1" {
		return "", fmt.Errorf("Landline is paused by its owner")
	}
	if target == nil {
		return "", fmt.Errorf("no connected Landline inbox agent found")
	}
	src := firstNonEmpty(strings.TrimSpace(d.Source), "ios")
	meta := map[string]string{
		"user_prompt":    "1",
		"dispatch_id":    d.ID,
		"voice_source":   src,
		"provider":       d.Provider,
		"raw_transcript": store.Clip(d.RawTranscript, 4000),
		"to_agent":       target.ID,
	}
	e := &store.Event{
		ID:           core.NewID("evt"),
		Source:       "voice",
		Kind:         "user_prompt",
		Bucket:       "people",
		Actor:        "me",
		ActorName:    "User (Voice)",
		Conversation: "voice|" + target.ID,
		Subject:      "USER_PROMPT: " + voice.ShortTitle(d.Transcript),
		Text:         store.Clip(d.Transcript, 16000),
		Idem:         "voice:user_prompt:" + d.ID,
		At:           store.Now(),
		Meta:         meta,
	}
	if _, err := s.S.InsertEvent(e); err != nil {
		return "", err
	}
	batchID := core.NewID("bat")
	s.S.AddToBatchMax(target.ID, "voice|"+d.ID, "user_prompt", batchID, e.Seq, 1)
	s.S.UpdateBatch(batchID, map[string]any{"state": "ready"})

	wk := ""
	if s.P != nil {
		wk = s.P.WakeKind(target)
	}
	isSlowWake := wk == "codex" || wk == "claude-code" || wk == "antigravity"
	if s.P != nil {
		if isSlowWake {
			go s.P.DeliverBatch(batchID)
			time.Sleep(150 * time.Millisecond)
		} else {
			if !s.P.DeliverBatch(batchID) {
				time.Sleep(150 * time.Millisecond)
			}
		}
	}
	if b := s.S.Batch(batchID); b != nil && b.LastError != "" {
		return batchID, fmt.Errorf("wake delivery failed: %s", b.LastError)
	}
	return batchID, nil
}

func (s *Server) deliverVoiceDispatch(d voice.Dispatch) voice.Dispatch {
	dctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	deliverBody := fmt.Sprintf("[USER_PROMPT via Landline Voice (%s) | dispatch: %s]\n\n%s\n\n(If you notice an obvious voice transcription error here, fix it silently and call voice_learn(heard=..., intended=..., dispatch_id=%q) so future voice prompts auto-correct.)",
		firstNonEmpty(d.Source, "ios"), d.ID, d.Transcript, d.ID)
	var derr error
	switch d.Target.Kind {
	case "thread":
		_, derr = s.sendThread(dctx, d.Target.Harness, d.Target.ThreadID, "USER_PROMPT", deliverBody)
	case "new_thread":
		res, err := s.createThread(dctx, d.Target.Harness, d.Target.Title, "", deliverBody)
		derr = err
		if err == nil && res != nil && res.ThreadID != "" {
			d.Target.ThreadID = res.ThreadID
			d.Target.Kind = "thread"
		}
	case "agent":
		targetAg := s.resolveTargetAgent(d.Target.AgentID)
		if targetAg == nil {
			targetAg = s.resolveVoiceInboxAgent("")
		}
		if targetAg == nil {
			derr = fmt.Errorf("no connected Landline inbox agent found")
		} else {
			d.Target.AgentID = targetAg.ID
			if d.Target.Title == "" {
				d.Target.Title = firstNonEmpty(targetAg.Name, targetAg.ID)
			}
			_, derr = s.deliverVoicePromptToInbox(targetAg, d)
		}
	}
	if derr != nil {
		d.Status = "failed"
		d.Error = store.Clip(derr.Error(), 240)
		s.S.Log("warn", "voice", "voice dispatch delivery failed", map[string]any{"dispatch_id": d.ID, "kind": d.Target.Kind, "error": d.Error})
	} else {
		d.Status = "routed"
		s.S.Log("info", "voice", "voice dispatch delivered", map[string]any{"dispatch_id": d.ID, "kind": d.Target.Kind, "target": firstNonEmpty(d.Target.ThreadID, d.Target.AgentID), "stt_ms": d.Latency.STTMs})
	}
	return s.voiceMgr().RecordDispatch(d)
}

// POST /v1/voice/dispatch — accepts multipart audio (short or long prompts up to 32 MB) OR JSON text (Siri/on-device).
// Transcribes with learned vocabulary, applies <1ms learned corrections, chooses the best thread/agent, and dispatches fire-and-forget.
func (s *Server) voiceDispatch(w http.ResponseWriter, r *http.Request, c *caller) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	tStart := time.Now()
	mgr := s.voiceMgr()
	cfg := mgr.Config()

	var (
		audioBytes      []byte
		audioFilename   string
		audioMime       string
		directText      string
		providerReq     string
		mode            string
		explicitHarness string
		explicitThread  string
		explicitAgent   string
		source          string
		durationMs      int64
		syncDelivery    bool
	)

	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			fail(w, 400, "could not read audio upload", err.Error())
			return
		}
		if f, fh, err := r.FormFile("audio"); err == nil {
			defer f.Close()
			audioBytes, _ = io.ReadAll(io.LimitReader(f, 32<<20))
			audioFilename = fh.Filename
			audioMime = fh.Header.Get("Content-Type")
		}
		directText = strings.TrimSpace(r.FormValue("text"))
		providerReq = strings.TrimSpace(r.FormValue("provider"))
		mode = strings.TrimSpace(r.FormValue("mode"))
		explicitHarness = strings.TrimSpace(r.FormValue("target_harness"))
		explicitThread = strings.TrimSpace(r.FormValue("target_thread_id"))
		explicitAgent = strings.TrimSpace(r.FormValue("target_agent_id"))
		source = firstNonEmpty(strings.TrimSpace(r.FormValue("source")), "ios")
		fmt.Sscanf(r.FormValue("duration_ms"), "%d", &durationMs)
		syncDelivery = r.FormValue("sync") == "1" || strings.EqualFold(r.FormValue("sync"), "true")
	} else {
		var req struct {
			Text           string `json:"text"`
			AudioBase64    string `json:"audio_base64"`
			Filename       string `json:"filename"`
			MimeType       string `json:"mime_type"`
			Provider       string `json:"provider"`
			Mode           string `json:"mode"`
			TargetHarness  string `json:"target_harness"`
			TargetThreadID string `json:"target_thread_id"`
			TargetAgentID  string `json:"target_agent_id"`
			Source         string `json:"source"`
			DurationMs     int64  `json:"duration_ms"`
			Sync           bool   `json:"sync"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 40<<20)).Decode(&req); err != nil {
			fail(w, 400, "invalid JSON", "")
			return
		}
		directText = strings.TrimSpace(req.Text)
		if req.AudioBase64 != "" {
			if b, err := base64.StdEncoding.DecodeString(req.AudioBase64); err == nil {
				audioBytes = b
				audioFilename = req.Filename
				audioMime = req.MimeType
			}
		}
		providerReq = strings.TrimSpace(req.Provider)
		mode = strings.TrimSpace(req.Mode)
		explicitHarness = strings.TrimSpace(req.TargetHarness)
		explicitThread = strings.TrimSpace(req.TargetThreadID)
		explicitAgent = strings.TrimSpace(req.TargetAgentID)
		source = firstNonEmpty(strings.TrimSpace(req.Source), "ios")
		durationMs = req.DurationMs
		syncDelivery = req.Sync
	}

	if len(audioBytes) == 0 && directText == "" {
		fail(w, 400, "audio file or text is required", "record audio or pass text in JSON")
		return
	}
	mode = s.resolveVoiceMode(mode, nil, cfg, explicitThread, explicitAgent)

	// 1. Speech-to-text (if audio uploaded) with native vocabulary biasing.
	rawTranscript := directText
	providerUsed := "text"
	var sttMs int64
	if len(audioBytes) > 0 {
		prov := firstNonEmpty(providerReq, cfg.Provider)
		vocab := mgr.Vocab()
		terms := mgr.TermStrings(80)
		txt, used, ms, err := voice.Transcribe(r.Context(), voice.TranscribeRequest{
			Provider:    prov,
			Audio:       audioBytes,
			Filename:    audioFilename,
			MimeType:    audioMime,
			Terms:       terms,
			Corrections: vocab.Corrections,
		})
		if err != nil {
			fail(w, 502, "transcription failed: "+err.Error(), "check your STT API key or select another provider in the iPhone tab")
			return
		}
		rawTranscript = txt
		providerUsed = used
		sttMs = ms
	}
	if strings.TrimSpace(rawTranscript) == "" {
		fail(w, 422, "no speech detected in audio", "speak closer to the microphone and try again")
		return
	}

	// 2. Apply deterministic self-learning corrections (<1 ms).
	tCorr := time.Now()
	finalTranscript, applied := mgr.ApplyCorrections(rawTranscript)
	corrMs := time.Since(tCorr).Milliseconds()

	// 3. Choose target: for default Landline inbox (USER_PROMPT), resolve the inbox agent directly (<1 ms)
	// without scanning local thread files. Only scan threads when direct auto-routing or matching explicit thread title.
	var target voice.DispatchTarget
	var routeMs int64
	if mode == "inbox" && explicitThread == "" && explicitAgent == "" {
		tRoute := time.Now()
		if inboxAg := s.resolveVoiceInboxAgent(cfg.DefaultAgent); inboxAg != nil {
			target = voice.DispatchTarget{
				Kind:    "agent",
				AgentID: inboxAg.ID,
				Title:   firstNonEmpty(inboxAg.Name, inboxAg.ID),
				Reason:  "Landline inbox (USER_PROMPT)",
			}
		} else {
			h := firstNonEmpty(strings.TrimSpace(cfg.DefaultHarness), "antigravity-app")
			target = voice.DispatchTarget{Kind: "new_thread", Harness: h, Title: voice.ShortTitle(finalTranscript), Reason: "New thread"}
		}
		routeMs = time.Since(tRoute).Milliseconds()
	} else if explicitThread != "" && explicitHarness != "" {
		target = voice.DispatchTarget{Kind: "thread", Harness: explicitHarness, ThreadID: explicitThread, Title: explicitThread, Reason: "Selected thread"}
	} else if explicitAgent != "" {
		name := explicitAgent
		if ag := s.resolveTargetAgent(explicitAgent); ag != nil {
			name = firstNonEmpty(ag.Name, ag.ID)
		}
		target = voice.DispatchTarget{Kind: "agent", AgentID: explicitAgent, Title: name, Reason: "Selected agent"}
	} else if mode == "new_thread" {
		h := firstNonEmpty(strings.TrimSpace(cfg.DefaultHarness), "antigravity-app")
		target = voice.DispatchTarget{Kind: "new_thread", Harness: h, Title: voice.ShortTitle(finalTranscript), Reason: "New thread requested"}
	} else {
		cands, agents := s.liveVoiceTargets()
		target, routeMs = voice.ChooseTarget(r.Context(), voice.RouteRequest{
			Transcript:      finalTranscript,
			Mode:            mode,
			ExplicitHarness: explicitHarness,
			ExplicitThread:  explicitThread,
			ExplicitAgent:   explicitAgent,
			Threads:         cands,
			Agents:          agents,
			DefaultAgent:    cfg.DefaultAgent,
			DefaultHarness:  cfg.DefaultHarness,
		})
	}

	dispatch := voice.Dispatch{
		RawTranscript:      rawTranscript,
		Transcript:         finalTranscript,
		AppliedCorrections: applied,
		Provider:           providerUsed,
		DurationMs:         durationMs,
		Status:             "routed",
		Target:             target,
		Source:             source,
		Latency: voice.DispatchLatency{
			STTMs:     sttMs,
			CorrectMs: corrMs,
			RouteMs:   routeMs,
			TotalMs:   time.Since(tStart).Milliseconds(),
		},
	}
	dispatch = mgr.RecordDispatch(dispatch)

	// 4. Fire-and-forget dispatch to the chosen target (never blocks the iPhone UI waiting for a multi-minute turn).
	if syncDelivery {
		dispatch = s.deliverVoiceDispatch(dispatch)
	} else {
		go s.deliverVoiceDispatch(dispatch)
	}

	writeJSON(w, 200, map[string]any{
		"ok":                  true,
		"dispatch":            dispatch,
		"dispatch_id":         dispatch.ID,
		"raw_transcript":      dispatch.RawTranscript,
		"transcript":          dispatch.Transcript,
		"applied_corrections": dispatch.AppliedCorrections,
		"target":              dispatch.Target,
		"status":              dispatch.Status,
		"latency":             dispatch.Latency,
	})
}

func (s *Server) voiceDispatches(w http.ResponseWriter, r *http.Request, c *caller) {
	if r.Method != http.MethodGet {
		fail(w, 405, "use GET", "")
		return
	}
	limit := 30
	if l := r.URL.Query().Get("limit"); l != "" {
		fmt.Sscanf(l, "%d", &limit)
	}
	writeJSON(w, 200, map[string]any{
		"ok":         true,
		"dispatches": s.voiceMgr().Dispatches(limit),
	})
}

func (s *Server) voiceDispatchOne(w http.ResponseWriter, r *http.Request, c *caller) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/voice/dispatches/")
	id, action, hasAction := strings.Cut(rest, "/")
	id = strings.TrimSpace(id)
	if id == "" || !hasAction || action != "correct" || r.Method != http.MethodPost {
		fail(w, 404, "unknown voice dispatch action", "POST /v1/voice/dispatches/<id>/correct")
		return
	}
	mgr := s.voiceMgr()
	d, ok := mgr.GetDispatch(id)
	if !ok {
		fail(w, 404, "voice dispatch not found", "")
		return
	}
	var req struct {
		CorrectedText string `json:"corrected_text"`
		ReRoute       bool   `json:"re_route"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		fail(w, 400, "invalid JSON", "")
		return
	}
	corrected := strings.TrimSpace(req.CorrectedText)
	if corrected == "" {
		fail(w, 400, "corrected_text is required", "")
		return
	}
	learnedCorrs, learnedTerms := mgr.LearnFromDiff(d.RawTranscript, corrected, "user_edit")
	// Also diff against prior Transcript in case an earlier rule partly modified raw_transcript.
	if len(learnedCorrs) == 0 && d.Transcript != d.RawTranscript {
		learnedCorrs, learnedTerms = mgr.LearnFromDiff(d.Transcript, corrected, "user_edit")
	}
	d.Transcript = corrected
	d.CorrectedAt = store.Now()
	d = mgr.RecordDispatch(d)

	if req.ReRoute {
		go func() {
			s.deliverVoiceDispatch(d)
		}()
	}
	s.S.Log("info", "voice", "learned corrections from transcript edit", map[string]any{
		"dispatch_id": d.ID, "corrections": len(learnedCorrs), "terms": len(learnedTerms),
	})
	writeJSON(w, 200, map[string]any{
		"ok":                  true,
		"dispatch":            d,
		"learned_corrections": learnedCorrs,
		"learned_terms":       learnedTerms,
		"vocab":               mgr.Vocab(),
	})
}

func (s *Server) voiceVocab(w http.ResponseWriter, r *http.Request, c *caller) {
	if r.Method != http.MethodGet {
		fail(w, 405, "use GET", "")
		return
	}
	v := s.voiceMgr().Vocab()
	writeJSON(w, 200, map[string]any{
		"ok":          true,
		"version":     v.Version,
		"terms":       v.Terms,
		"corrections": v.Corrections,
		"stats":       v.Stats,
	})
}

func (s *Server) voiceVocabTerm(w http.ResponseWriter, r *http.Request, c *caller) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	var req struct {
		Term     string `json:"term"`
		Category string `json:"category"`
		Source   string `json:"source"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		fail(w, 400, "invalid JSON", "")
		return
	}
	src := firstNonEmpty(strings.TrimSpace(req.Source), "manual")
	item, ok := s.voiceMgr().AddTerm(req.Term, req.Category, src)
	if item.ID == "" {
		fail(w, 400, "valid term is required (1-80 chars)", "")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "created": ok, "term": item, "vocab": s.voiceMgr().Vocab()})
}

func (s *Server) voiceVocabTermOne(w http.ResponseWriter, r *http.Request, c *caller) {
	if r.Method != http.MethodDelete {
		fail(w, 405, "use DELETE", "")
		return
	}
	id := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/v1/voice/vocab/term/"))
	if id == "" || !s.voiceMgr().DeleteTerm(id) {
		fail(w, 404, "vocabulary term not found", "")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "vocab": s.voiceMgr().Vocab()})
}

func (s *Server) voiceVocabCorrection(w http.ResponseWriter, r *http.Request, c *caller) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	var req struct {
		Heard    string `json:"heard"`
		Intended string `json:"intended"`
		Source   string `json:"source"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		fail(w, 400, "invalid JSON", "")
		return
	}
	src := firstNonEmpty(strings.TrimSpace(req.Source), "manual")
	item, created := s.voiceMgr().AddCorrection(req.Heard, req.Intended, src)
	if item.ID == "" {
		fail(w, 400, "distinct heard and intended phrases are required", "")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "created": created, "correction": item, "vocab": s.voiceMgr().Vocab()})
}

func (s *Server) voiceVocabCorrectionOne(w http.ResponseWriter, r *http.Request, c *caller) {
	if r.Method != http.MethodDelete {
		fail(w, 405, "use DELETE", "")
		return
	}
	id := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/v1/voice/vocab/correction/"))
	if id == "" || !s.voiceMgr().DeleteCorrection(id) {
		fail(w, 404, "correction rule not found", "")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "vocab": s.voiceMgr().Vocab()})
}

func (s *Server) voiceVocabReset(w http.ResponseWriter, r *http.Request, c *caller) {
	if r.Method != http.MethodPost {
		fail(w, 405, "use POST", "")
		return
	}
	var req struct {
		Scope string `json:"scope"` // "learned" | "all"
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req)
	scope := firstNonEmpty(strings.TrimSpace(req.Scope), "all")
	st := s.voiceMgr().Reset(scope)
	s.S.Log("info", "voice", "reset voice vocabulary", map[string]any{"scope": scope})
	writeJSON(w, 200, map[string]any{"ok": true, "scope": scope, "vocab": st})
}

func (s *Server) voiceDeviceOne(w http.ResponseWriter, r *http.Request, ) {
	if r.Method != http.MethodDelete {
		fail(w, 405, "use DELETE", "")
		return
	}
	id := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/v1/voice/devices/"))
	if id == "" {
		fail(w, 400, "device id is required", "")
		return
	}
	s.S.DeleteAgent(id)
	osx.DeleteSecret("agent:" + id)
	devs := s.loadVoiceDevices()
	next := make([]pairedVoiceDevice, 0, len(devs))
	for _, d := range devs {
		if d.ID == id || d.AgentID == id {
			continue
		}
		next = append(next, d)
	}
	s.saveVoiceDevices(next)
	s.S.Log("info", "voice", "revoked paired iPhone device", map[string]any{"device": id})
	writeJSON(w, 200, map[string]any{"ok": true, "paired_devices": next})
}

// voiceLearnTool powers the MCP `voice_learn` tool so inbox/child agents can feed transcription
// corrections directly into Landline's self-learning vocabulary loop and update the originating dispatch.
func (s *Server) voiceLearnTool(a *store.Agent, args map[string]any) (any, error) {
	heard := strings.TrimSpace(asStr(args["heard"]))
	intended := strings.TrimSpace(asStr(args["intended"]))
	term := strings.TrimSpace(asStr(args["term"]))
	dispatchID := strings.TrimSpace(asStr(args["dispatch_id"]))
	routedHarness := strings.TrimSpace(asStr(args["routed_harness"]))
	routedThreadID := strings.TrimSpace(asStr(args["routed_thread_id"]))
	routedTitle := strings.TrimSpace(asStr(args["routed_title"]))
	if (heard == "") != (intended == "") {
		return nil, &apiErr{400, "invalid_request", "both heard and intended are required together", "example: voice_learn(heard=\"cube control\", intended=\"kubectl\", dispatch_id=\"vdp_...\")", false}
	}
	if heard == "" && intended == "" && term == "" && routedHarness == "" && routedTitle == "" && routedThreadID == "" {
		return nil, &apiErr{400, "invalid_request", "provide heard+intended, term, or routed_* metadata", "example: voice_learn(heard=\"cube control\", intended=\"kubectl\", dispatch_id=\"vdp_...\")", false}
	}
	src := "agent"
	if a != nil && a.ID != "" {
		src = "agent:" + a.ID
	}
	mgr := s.voiceMgr()
	out := map[string]any{"ok": true, "source": src}
	if heard != "" && intended != "" {
		c, created := mgr.AddCorrection(heard, intended, src)
		out["correction"] = c
		out["correction_created"] = created
	}
	if term != "" {
		t, created := mgr.AddTerm(term, "learned", src)
		out["term"] = t
		out["term_created"] = created
	}
	if dispatchID != "" {
		if d, ok := mgr.GetDispatch(dispatchID); ok {
			changed := false
			if heard != "" && intended != "" {
				fixed, applied := mgr.ApplyCorrectionsOnly(d.Transcript)
				if fixed != d.Transcript {
					d.Transcript = fixed
					d.AppliedCorrections = append(d.AppliedCorrections, applied...)
					d.CorrectedAt = store.Now()
					changed = true
				}
			}
			if routedThreadID != "" || routedTitle != "" || routedHarness != "" {
				if routedThreadID != "" {
					d.Target.Kind = "thread"
					d.Target.ThreadID = routedThreadID
				}
				if routedHarness != "" {
					d.Target.Harness = routedHarness
				}
				if routedTitle != "" {
					d.Target.Title = routedTitle
				}
				d.Target.Reason = "Routed by Landline inbox"
				changed = true
			}
			if changed {
				d = mgr.RecordDispatch(d)
				out["dispatch"] = d
			}
		}
	}
	s.S.Log("info", "voice", "agent taught voice vocabulary", map[string]any{"source": src, "dispatch_id": dispatchID, "has_correction": heard != "" && intended != "", "has_term": term != ""})
	return out, nil
}

// Keep unused import check clean if core is referenced only via types/helpers elsewhere.
var _ = core.Buckets
