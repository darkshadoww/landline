package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/delty/landline/internal/voice"
)

// GET /v1/voice/stream — live bidirectional WebSocket for streaming 16kHz mono PCM16 audio frames
// directly through Deepgram Nova-3 with keyterm biasing, returning real-time partial/final captions
// and firing the routed dispatch immediately on {"type":"commit", ...}.
func (s *Server) voiceStream(w http.ResponseWriter, r *http.Request, c *caller) {
	key := voice.ResolveAPIKey("deepgram")
	if key == "" {
		writeJSON(w, 503, map[string]any{
			"ok":    false,
			"code":  "stream_unavailable",
			"error": "Deepgram API key required for live WebSocket streaming",
			"fix":   "use POST /v1/voice/dispatch fallback or add a Deepgram API key in Settings",
		})
		return
	}
	clientConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // mobile client connects via Bearer auth, not browser cookies
	})
	if err != nil {
		return
	}
	defer clientConn.CloseNow()
	clientConn.SetReadLimit(1 << 20)

	mgr := s.voiceMgr()
	cfg := mgr.Config()
	terms := mgr.TermStrings(80)

	dgURL, _ := url.Parse("wss://api.deepgram.com/v1/listen")
	q := dgURL.Query()
	q.Set("model", "nova-3")
	q.Set("encoding", "linear16")
	q.Set("sample_rate", "16000")
	q.Set("channels", "1")
	q.Set("interim_results", "true")
	q.Set("smart_format", "true")
	q.Set("punctuate", "true")
	q.Set("endpointing", "300")
	q.Set("language", "en")
	for _, t := range terms {
		if strings.TrimSpace(t) != "" {
			q.Add("keyterm", strings.TrimSpace(t))
		}
	}
	dgURL.RawQuery = q.Encode()

	ctx, cancel := context.WithTimeout(r.Context(), 11*time.Minute)
	defer cancel()

	dgConn, _, err := websocket.Dial(ctx, dgURL.String(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Token " + key}},
	})
	if err != nil {
		_ = writeWSJSON(ctx, clientConn, map[string]any{"type": "error", "code": "stt_connect_failed", "error": err.Error()})
		return
	}
	defer dgConn.CloseNow()

	var (
		mu          sync.Mutex
		finalParts  []string
		lastPartial string
		dgDone      = make(chan struct{})
	)
	tStart := time.Now()

	// Pump Deepgram transcript events -> iPhone client.
	go func() {
		defer close(dgDone)
		for {
			_, data, err := dgConn.Read(ctx)
			if err != nil {
				return
			}
			var msg struct {
				Type    string `json:"type"`
				IsFinal bool   `json:"is_final"`
				Channel struct {
					Alternatives []struct {
						Transcript string `json:"transcript"`
					} `json:"alternatives"`
				} `json:"channel"`
			}
			if json.Unmarshal(data, &msg) != nil || msg.Type != "Results" || len(msg.Channel.Alternatives) == 0 {
				continue
			}
			t := strings.TrimSpace(msg.Channel.Alternatives[0].Transcript)
			if t == "" {
				continue
			}
			mu.Lock()
			if msg.IsFinal {
				finalParts = append(finalParts, t)
				lastPartial = ""
			} else {
				lastPartial = t
			}
			fullFinal := strings.Join(finalParts, " ")
			partial := lastPartial
			mu.Unlock()

			evType := "partial"
			if msg.IsFinal {
				evType = "final"
			}
			_ = writeWSJSON(ctx, clientConn, map[string]any{
				"type":       evType,
				"text":       t,
				"full_final": fullFinal,
				"partial":    partial,
			})
		}
	}()

	// Pump iPhone audio frames & JSON control commands -> Deepgram.
	for {
		mt, data, err := clientConn.Read(ctx)
		if err != nil {
			return
		}
		if mt == websocket.MessageBinary {
			if err := dgConn.Write(ctx, websocket.MessageBinary, data); err != nil {
				_ = writeWSJSON(ctx, clientConn, map[string]any{"type": "error", "code": "stt_write_failed", "error": err.Error()})
				return
			}
			continue
		}
		var ctrl struct {
			Type           string `json:"type"` // "commit" | "transcribe" | "cancel"
			Mode           string `json:"mode"`
			AutoRoute      *bool  `json:"auto_route"`
			TargetHarness  string `json:"target_harness"`
			TargetThreadID string `json:"target_thread_id"`
			TargetAgentID  string `json:"target_agent_id"`
			DurationMs     int64  `json:"duration_ms"`
		}
		if json.Unmarshal(data, &ctrl) != nil {
			continue
		}
		if ctrl.Type == "cancel" {
			_ = dgConn.Write(ctx, websocket.MessageText, []byte(`{"type":"CloseStream"}`))
			clientConn.Close(websocket.StatusNormalClosure, "cancelled")
			return
		}
		if ctrl.Type != "commit" && ctrl.Type != "transcribe" {
			continue
		}
		tCommit := time.Now()
		_ = dgConn.Write(ctx, websocket.MessageText, []byte(`{"type":"Finalize"}`))
		_ = dgConn.Write(ctx, websocket.MessageText, []byte(`{"type":"CloseStream"}`))
		// Wait briefly (up to 1.2s) for Deepgram to flush the final segment after CloseStream.
		select {
		case <-dgDone:
		case <-time.After(1200 * time.Millisecond):
		}

		mu.Lock()
		raw := strings.TrimSpace(strings.Join(finalParts, " "))
		if lastPartial != "" {
			if raw != "" {
				raw += " " + lastPartial
			} else {
				raw = lastPartial
			}
		}
		mu.Unlock()
		sttFlushMs := time.Since(tCommit).Milliseconds()

		if ctrl.Type == "transcribe" {
			finalTxt := ""
			if raw != "" {
				finalTxt, _ = mgr.ApplyCorrections(raw)
				finalTxt = strings.TrimSpace(finalTxt)
			}
			_ = writeWSJSON(ctx, clientConn, map[string]any{
				"type":         "transcribed",
				"text":         finalTxt,
				"raw":          raw,
				"stt_flush_ms": sttFlushMs,
			})
			clientConn.Close(websocket.StatusNormalClosure, "transcribed")
			return
		}

		if raw == "" {
			_ = writeWSJSON(ctx, clientConn, map[string]any{"type": "error", "code": "empty_transcript", "error": "no speech detected"})
			clientConn.Close(websocket.StatusNormalClosure, "empty")
			return
		}
		tCorr := time.Now()
		finalTxt, applied := mgr.ApplyCorrections(raw)
		corrMs := time.Since(tCorr).Milliseconds()

		mode := s.resolveVoiceMode(ctrl.Mode, ctrl.AutoRoute, cfg, ctrl.TargetThreadID, ctrl.TargetAgentID)
		var target voice.DispatchTarget
		var routeMs int64
		if mode == "inbox" && ctrl.TargetThreadID == "" && ctrl.TargetAgentID == "" {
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
				target = voice.DispatchTarget{Kind: "new_thread", Harness: h, Title: voice.ShortTitle(finalTxt), Reason: "New thread"}
			}
			routeMs = time.Since(tRoute).Milliseconds()
		} else if ctrl.TargetThreadID != "" && ctrl.TargetHarness != "" {
			target = voice.DispatchTarget{Kind: "thread", Harness: ctrl.TargetHarness, ThreadID: ctrl.TargetThreadID, Title: ctrl.TargetThreadID, Reason: "Selected thread"}
		} else if ctrl.TargetAgentID != "" {
			name := ctrl.TargetAgentID
			if ag := s.resolveTargetAgent(ctrl.TargetAgentID); ag != nil {
				name = firstNonEmpty(ag.Name, ag.ID)
			}
			target = voice.DispatchTarget{Kind: "agent", AgentID: ctrl.TargetAgentID, Title: name, Reason: "Selected agent"}
		} else if mode == "new_thread" {
			h := firstNonEmpty(strings.TrimSpace(cfg.DefaultHarness), "antigravity-app")
			target = voice.DispatchTarget{Kind: "new_thread", Harness: h, Title: voice.ShortTitle(finalTxt), Reason: "New thread requested"}
		} else {
			cands, agents := s.liveVoiceTargets()
			target, routeMs = voice.ChooseTarget(ctx, voice.RouteRequest{
				Transcript:      finalTxt,
				Mode:            mode,
				ExplicitHarness: ctrl.TargetHarness,
				ExplicitThread:  ctrl.TargetThreadID,
				ExplicitAgent:   ctrl.TargetAgentID,
				Threads:         cands,
				Agents:          agents,
				DefaultAgent:    cfg.DefaultAgent,
				DefaultHarness:  cfg.DefaultHarness,
			})
		}
		durMs := ctrl.DurationMs
		if durMs == 0 {
			durMs = time.Since(tStart).Milliseconds()
		}
		dispatch := mgr.RecordDispatch(voice.Dispatch{
			RawTranscript:      raw,
			Transcript:         finalTxt,
			AppliedCorrections: applied,
			Provider:           "deepgram-nova3-ws",
			DurationMs:         durMs,
			Status:             "routed",
			Target:             target,
			Source:             "ios",
			Latency: voice.DispatchLatency{
				STTMs:     sttFlushMs,
				CorrectMs: corrMs,
				RouteMs:   routeMs,
				TotalMs:   time.Since(tCommit).Milliseconds(),
			},
		})
		go s.deliverVoiceDispatch(dispatch)

		_ = writeWSJSON(ctx, clientConn, map[string]any{
			"type":     "routed",
			"dispatch": dispatch,
		})
		clientConn.Close(websocket.StatusNormalClosure, "done")
		return
	}
}

func writeWSJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, b)
}
