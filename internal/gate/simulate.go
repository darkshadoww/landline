package gate

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/delty/landline/internal/core"
	"github.com/delty/landline/internal/store"
)

// ModelName returns the resolved model name for cfg.
func ModelName(cfg Config) string { return model(cfg) }

// promptWithDraft resolves the prompt for events, optionally overriding the matched preset body with an
// unsaved draft from the dashboard so users can simulate edits before saving.
func promptWithDraft(cfg Config, events []store.Event, drafts map[string]string) (system, preset string, threeState bool) {
	preset = PresetFor(cfg, events)
	allowArchive := archiveAllowed(cfg, preset, events)
	if drafts != nil {
		if body, ok := drafts[preset]; ok && strings.TrimSpace(body) != "" {
			system = ComposeFor(preset, body, allowArchive)
			threeState = isEmail(events) && hasArchiveSection(system) && allowArchive
			return system, preset, threeState
		}
	}
	system, preset = PromptFor(cfg, events)
	threeState = isEmail(events) && hasArchiveSection(system) && archiveAllowed(cfg, preset, events)
	return system, preset, threeState
}

// EstimateEvent estimates the input tokens and USD cost of classifying one event batch under cfg without
// making any network call.
func EstimateEvent(cfg Config, events, previous []store.Event, drafts map[string]string) (tokens int, costUSD float64) {
	if cfg.Provider == "" || cfg.Provider == "command" {
		return 0, 0
	}
	for i := range events {
		if events[i].Source == "landline" || core.IsIncident(&events[i]) {
			return 0, 0
		}
	}
	if hasSubstantiveAttachment(events) {
		return 0, 0
	}
	system, _, _ := promptWithDraft(cfg, events, drafts)
	if p, ok := DecisionProviders[cfg.Provider]; ok {
		b, _ := json.Marshal(decisionState(events, previous))
		// Decision APIs count the question instructions + criteria + state payload; output is free.
		inChars := len(instructions(system)) + len(b) + 240
		tokens = (inChars + 3) / 4
		costUSD = float64(tokens) * p.Price / 1e6
		return tokens, costUSD
	}
	input := render(events, previous)
	inChars := len(system) + len(input)
	tokens = (inChars + 3) / 4
	costUSD = Estimate(cfg.Provider, model(cfg), inChars, 40)
	return tokens, costUSD
}

// SimulateEvent runs the exact classifier logic for one batch in dry-run mode: it never wakes an agent,
// never archives mail, never writes to gate-audit.jsonl, and bypasses the in-memory decision cache so edited
// rules are always evaluated fresh.
func SimulateEvent(ctx context.Context, cfg Config, events, previous []store.Event, drafts map[string]string) Result {
	system, preset, threeState := promptWithDraft(cfg, events, drafts)
	for i := range events {
		if events[i].Source == "landline" || core.IsIncident(&events[i]) {
			return Result{Wake: true, Preset: preset, Reason: "security incident or self-test bypass"}
		}
	}
	if cfg.Provider != "command" && hasSubstantiveAttachment(events) {
		return Result{Wake: true, Preset: preset, Reason: "email attachment requires agent review"}
	}
	input := render(events, previous)
	if cfg.Provider == "command" {
		in := map[string]any{"prompt": system, "preset": preset, "events": events}
		if len(previous) > 0 {
			in["previous_context"] = previous
		}
		b, _ := json.Marshal(in)
		input = string(b)
	}
	auditInput := input
	if IsDecision(cfg.Provider) {
		b, _ := json.Marshal(decisionState(events, previous))
		auditInput = string(b)
	}
	callCtx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	var (
		out    string
		sent   bool
		tokens int
		err    error
	)
	if IsDecision(cfg.Provider) {
		out, sent, tokens, err = askDecision(callCtx, cfg, system, events, previous, threeState)
	} else {
		out, sent, err = askText(callCtx, cfg, system, input)
	}
	var r Result
	r.Preset = preset
	if sent && cfg.Provider != "command" {
		r.CostUSD = Estimate(cfg.Provider, model(cfg), len(system)+len(input), len(out))
		if p, ok := DecisionProviders[cfg.Provider]; ok {
			r.CostUSD = float64(tokens) * p.Price / 1e6
			if tokens == 0 {
				r.CostUSD = float64((2*len(system)+len(auditInput)+3)/4) * p.Price / 1e6
			}
		}
		addSpend(r.CostUSD)
	}
	var wantArchive bool
	r.Wake, wantArchive, r.Reason, r.Err = parseChoice(out, err, threeState)
	r.Archive = !r.Wake && r.Err == nil && wantArchive && archiveAllowed(cfg, preset, events)
	return r
}
