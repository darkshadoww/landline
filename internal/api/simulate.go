package api

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/delty/landline/internal/core"
	"github.com/delty/landline/internal/gate"
	"github.com/delty/landline/internal/store"
)

type simItem struct {
	Seq       int64   `json:"seq"`
	At        string  `json:"at"`
	Source    string  `json:"source"`
	SourceKey string  `json:"source_key"`
	Preset    string  `json:"preset"`
	Account   string  `json:"account,omitempty"`
	From      string  `json:"from"`
	Subject   string  `json:"subject,omitempty"`
	Snippet   string  `json:"snippet,omitempty"`
	What      string  `json:"what"`
	Decision  string  `json:"decision"` // wake | skip | error
	Archive   bool    `json:"archive"`
	Reason    string  `json:"reason"`
	CostUSD   float64 `json:"cost_usd"`
	LatencyMS int64   `json:"latency_ms"`
}

type simState struct {
	JobID            string         `json:"job_id,omitempty"`
	Status           string         `json:"status"` // idle | running | done | cancelled | error
	Provider         string         `json:"provider,omitempty"`
	Model            string         `json:"model,omitempty"`
	PerSource        int            `json:"per_source"`
	Total            int            `json:"total"`
	Done             int            `json:"done"`
	EstimatedTokens  int            `json:"estimated_tokens"`
	EstimatedCostUSD float64        `json:"estimated_cost_usd"`
	ActualCostUSD    float64        `json:"actual_cost_usd"`
	Counts           map[string]int `json:"counts"`
	StartedAt        string         `json:"started_at,omitempty"`
	FinishedAt       string         `json:"finished_at,omitempty"`
	Error            string         `json:"error,omitempty"`
	Results          []simItem      `json:"results"`
}

type simSample struct {
	ev        store.Event
	prev      []store.Event
	sourceKey string
}

func sourceKeyForEvent(cfg gate.Config, ev store.Event) string {
	if ev.Source == "email" {
		return gate.PresetFor(cfg, []store.Event{ev})
	}
	return ev.Source
}

// collectSimulationSamples reads up to perSource newest incoming events from each source bucket
// (email-work, email-personal, imessage, whatsapp, calls) plus conversation context for non-email events.
// All SQLite reads happen sequentially here so workers never contend on the single DB connection.
func (s *Server) collectSimulationSamples(cfg gate.Config, perSource int) ([]simSample, map[string]int) {
	if perSource <= 0 {
		perSource = 50
	}
	if perSource > 100 {
		perSource = 100
	}
	counts := map[string]int{}
	samples := make([]simSample, 0, perSource*5)

	// Non-email sources: last perSource unmuted incoming events each (matching live pipeline routing).
	msgScan := perSource * 6
	if msgScan < 300 {
		msgScan = 300
	}
	if msgScan > 1000 {
		msgScan = 1000
	}
	chatModes := s.S.ChatModes()
	bigLimit := core.BigGroupLimit(s.S)
	for _, src := range []string{"imessage", "whatsapp", "calls"} {
		evs := s.S.RecentIncomingBySource(src, msgScan)
		for _, ev := range evs {
			if counts[src] >= perSource {
				break
			}
			members, _ := strconv.Atoi(ev.Meta["members"])
			mode := chatModes[ev.Source+"|"+ev.Conversation]
			if mode == "" && members > bigLimit {
				mode = "muted"
			}
			if mode == "muted" || (mode == "mention_or_reply" && ev.Meta["group"] == "1" && ev.Meta["mentions_me"] != "1" && ev.Meta["reply_to_me"] != "1") {
				continue
			}
			var prev []store.Event
			if ev.Seq > 0 {
				prev = s.S.ConversationEventsBefore(ev.Source, ev.Conversation, ev.Seq, gate.ContextEvents)
			}
			samples = append(samples, simSample{ev: ev, prev: prev, sourceKey: src})
			counts[src]++
		}
	}

	// Email: sample enough recent incoming emails to fill up to perSource per preset (email-work & email-personal).
	emailScan := perSource * 6
	if emailScan < 300 {
		emailScan = 300
	}
	if emailScan > 1000 {
		emailScan = 1000
	}
	emails := s.S.RecentIncomingBySource("email", emailScan)
	for _, ev := range emails {
		sk := sourceKeyForEvent(cfg, ev)
		if counts[sk] >= perSource {
			continue
		}
		samples = append(samples, simSample{ev: ev, sourceKey: sk})
		counts[sk]++
	}

	// Sort newest first by timestamp/seq so the audit view reads chronologically.
	sort.Slice(samples, func(i, j int) bool {
		if samples[i].ev.At != samples[j].ev.At {
			return samples[i].ev.At > samples[j].ev.At
		}
		return samples[i].ev.Seq > samples[j].ev.Seq
	})
	return samples, counts
}

func formatSimSender(ev store.Event) string {
	if ev.Source == "email" && ev.ActorName != "" && ev.Actor != "" && !strings.EqualFold(ev.ActorName, ev.Actor) {
		return ev.ActorName + " <" + ev.Actor + ">"
	}
	who := firstNonEmpty(ev.ActorName, ev.Actor)
	if ev.Meta["group"] == "1" && ev.Meta["chat_name"] != "" {
		if m := ev.Meta["members"]; m != "" {
			return who + " (" + ev.Meta["chat_name"] + ", " + m + ")"
		}
		return who + " (" + ev.Meta["chat_name"] + ")"
	}
	return who
}

func parseDrafts(raw any) map[string]string {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	out := map[string]string{}
	for k, v := range m {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out[k] = s
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// gateSimulateEstimate is GET /v1/gate/simulate/estimate?per_source=50:
// returns the sample counts and estimated USD cost before running a dry-run simulation.
func (s *Server) gateSimulateEstimate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		fail(w, 405, "use GET or POST", "")
		return
	}
	var cfg gate.Config
	s.S.GetJSON("gate.config", &cfg)
	perSource, _ := strconv.Atoi(r.URL.Query().Get("per_source"))
	var drafts map[string]string
	if r.Method == http.MethodPost {
		in := anyBody(r)
		if n, ok := in["per_source"].(float64); ok && int(n) > 0 {
			perSource = int(n)
		}
		drafts = parseDrafts(in["drafts"])
	}
	if perSource <= 0 {
		perSource = 50
	}
	if perSource > 100 {
		perSource = 100
	}
	samples, counts := s.collectSimulationSamples(cfg, perSource)
	totalTok := 0
	totalCost := 0.0
	for _, sm := range samples {
		tok, cost := gate.EstimateEvent(cfg, []store.Event{sm.ev}, sm.prev, drafts)
		totalTok += tok
		totalCost += cost
	}
	writeJSON(w, 200, map[string]any{
		"per_source":         perSource,
		"provider":           cfg.Provider,
		"model":              gate.ModelName(cfg),
		"configured":         cfg.Provider != "",
		"total_events":       len(samples),
		"counts":             counts,
		"estimated_tokens":   totalTok,
		"estimated_cost_usd": math.Round(totalCost*1e6) / 1e6,
	})
}

// gateSimulate handles GET (status/results), POST (start dry-run simulation), and DELETE (cancel).
func (s *Server) gateSimulate(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.simMu.Lock()
		st := s.snapshotSimLocked()
		s.simMu.Unlock()
		writeJSON(w, 200, st)
		return
	case http.MethodDelete:
		s.simMu.Lock()
		if s.simCancel != nil {
			s.simCancel()
			s.simCancel = nil
		}
		if s.sim != nil && s.sim.Status == "running" {
			s.sim.Status = "cancelled"
			s.sim.FinishedAt = store.Now()
		}
		st := s.snapshotSimLocked()
		s.simMu.Unlock()
		writeJSON(w, 200, st)
		return
	case http.MethodPost:
	default:
		fail(w, 405, "use GET, POST or DELETE", "")
		return
	}

	var cfg gate.Config
	s.S.GetJSON("gate.config", &cfg)
	if cfg.Provider == "" {
		fail(w, 400, "no decision model is configured", "choose a Noise filter provider and save your API key first")
		return
	}
	in := anyBody(r)
	perSource := 50
	if n, ok := in["per_source"].(float64); ok && int(n) > 0 {
		perSource = int(n)
	} else if q, _ := strconv.Atoi(r.URL.Query().Get("per_source")); q > 0 {
		perSource = q
	}
	if perSource > 100 {
		perSource = 100
	}
	drafts := parseDrafts(in["drafts"])

	samples, counts := s.collectSimulationSamples(cfg, perSource)
	estTok := 0
	estCost := 0.0
	for _, sm := range samples {
		tok, cost := gate.EstimateEvent(cfg, []store.Event{sm.ev}, sm.prev, drafts)
		estTok += tok
		estCost += cost
	}

	ctx, cancel := context.WithCancel(context.Background())
	jobID := strconv.FormatInt(time.Now().UnixNano(), 36)
	st := &simState{
		JobID:            jobID,
		Status:           "running",
		Provider:         cfg.Provider,
		Model:            gate.ModelName(cfg),
		PerSource:        perSource,
		Total:            len(samples),
		Done:             0,
		EstimatedTokens:  estTok,
		EstimatedCostUSD: math.Round(estCost*1e6) / 1e6,
		Counts:           counts,
		StartedAt:        store.Now(),
		Results:          make([]simItem, 0, len(samples)),
	}
	if len(samples) == 0 {
		st.Status = "done"
		st.FinishedAt = store.Now()
		cancel()
	}

	s.simMu.Lock()
	if s.simCancel != nil {
		s.simCancel()
	}
	s.sim = st
	if len(samples) > 0 {
		s.simCancel = cancel
	} else {
		s.simCancel = nil
	}
	snap := s.snapshotSimLocked()
	s.simMu.Unlock()

	if len(samples) == 0 {
		writeJSON(w, 200, snap)
		return
	}

	go s.runSimulation(ctx, jobID, cfg, samples, drafts)
	writeJSON(w, 200, snap)
}

func (s *Server) snapshotSimLocked() simState {
	if s.sim == nil {
		return simState{Status: "idle", PerSource: 50, Counts: map[string]int{}, Results: []simItem{}}
	}
	cp := *s.sim
	cp.Counts = make(map[string]int, len(s.sim.Counts))
	for k, v := range s.sim.Counts {
		cp.Counts[k] = v
	}
	cp.Results = make([]simItem, len(s.sim.Results))
	copy(cp.Results, s.sim.Results)
	return cp
}

func (s *Server) runSimulation(ctx context.Context, jobID string, cfg gate.Config, samples []simSample, drafts map[string]string) {
	const workers = 8
	type indexed struct {
		idx int
		sm  simSample
	}
	jobs := make(chan indexed, len(samples))
	for i, sm := range samples {
		jobs <- indexed{idx: i, sm: sm}
	}
	close(jobs)

	results := make([]simItem, len(samples))
	filled := make([]bool, len(samples))
	var resMu sync.Mutex
	var wg sync.WaitGroup

	worker := func() {
		defer wg.Done()
		for j := range jobs {
			if ctx.Err() != nil {
				return
			}
			t0 := time.Now()
			r := gate.SimulateEvent(ctx, cfg, []store.Event{j.sm.ev}, j.sm.prev, drafts)
			if ctx.Err() != nil {
				return
			}
			dec := "skip"
			reason := r.Reason
			switch {
			case r.Err != nil:
				dec = "error"
				reason = r.Err.Error()
			case r.Wake:
				dec = "wake"
			}
			from := formatSimSender(j.sm.ev)
			snippet := store.Clip(strings.Join(strings.Fields(j.sm.ev.Text), " "), 120)
			what := strings.TrimSpace(firstNonEmpty(j.sm.ev.ActorName, j.sm.ev.Actor) + " · " + firstNonEmpty(j.sm.ev.Subject, store.Clip(snippet, 70)))
			item := simItem{
				Seq:       j.sm.ev.Seq,
				At:        j.sm.ev.At,
				Source:    j.sm.ev.Source,
				SourceKey: j.sm.sourceKey,
				Preset:    r.Preset,
				Account:   j.sm.ev.Meta["account"],
				From:      from,
				Subject:   j.sm.ev.Subject,
				Snippet:   snippet,
				What:      what,
				Decision:  dec,
				Archive:   r.Archive,
				Reason:    strings.TrimSpace(reason),
				CostUSD:   math.Round(r.CostUSD*1e8) / 1e8,
				LatencyMS: time.Since(t0).Milliseconds(),
			}

			resMu.Lock()
			results[j.idx] = item
			filled[j.idx] = true
			ordered := make([]simItem, 0, len(samples))
			for i := range results {
				if filled[i] {
					ordered = append(ordered, results[i])
				}
			}
			resMu.Unlock()

			s.simMu.Lock()
			if s.sim != nil && s.sim.JobID == jobID {
				s.sim.Done++
				s.sim.ActualCostUSD = math.Round((s.sim.ActualCostUSD+r.CostUSD)*1e8) / 1e8
				s.sim.Results = ordered
			}
			s.simMu.Unlock()
		}
	}

	nWorkers := workers
	if len(samples) < nWorkers {
		nWorkers = len(samples)
	}
	wg.Add(nWorkers)
	for i := 0; i < nWorkers; i++ {
		go worker()
	}
	wg.Wait()

	s.simMu.Lock()
	if s.sim != nil && s.sim.JobID == jobID && s.sim.Status == "running" {
		if ctx.Err() != nil {
			s.sim.Status = "cancelled"
		} else {
			s.sim.Status = "done"
		}
		s.sim.FinishedAt = store.Now()
		s.simCancel = nil
	}
	s.simMu.Unlock()
}

// Helper to ensure encoding/json is used if needed in future extensions.
var _ = json.Marshal
