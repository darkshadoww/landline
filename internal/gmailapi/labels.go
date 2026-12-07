package gmailapi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// Gmail official palette colors for agent triage labels.
const (
	LabelHandledPrefix  = "✅ "
	LabelActionRequired = "⚠️ Action"
	ColorHandledBG      = "#16a765"
	ColorHandledFG      = "#ffffff"
	ColorActionBG       = "#fb4c2f"
	ColorActionFG       = "#ffffff"
)

// HandledLabelName returns the short handled label for one agent (for example "✅ Codex").
func HandledLabelName(agentShort string) string {
	s := strings.TrimSpace(agentShort)
	if s == "" {
		s = "Agent"
	}
	return LabelHandledPrefix + s
}

type labelColor struct {
	TextColor       string `json:"textColor"`
	BackgroundColor string `json:"backgroundColor"`
}

type gmailLabel struct {
	ID                    string      `json:"id,omitempty"`
	Name                  string      `json:"name"`
	Type                  string      `json:"type,omitempty"`
	LabelListVisibility   string      `json:"labelListVisibility,omitempty"`
	MessageListVisibility string      `json:"messageListVisibility,omitempty"`
	Color                 *labelColor `json:"color,omitempty"`
}

type labelListResp struct {
	Labels []gmailLabel `json:"labels"`
}

type threadModifyBody struct {
	AddLabelIds    []string `json:"addLabelIds,omitempty"`
	RemoveLabelIds []string `json:"removeLabelIds,omitempty"`
}

type threadResp struct {
	ID       string `json:"id"`
	Messages []struct {
		ID       string   `json:"id"`
		LabelIDs []string `json:"labelIds"`
	} `json:"messages"`
}

// TriageResult reports the verified state of a Gmail thread after TriageThread.
type TriageResult struct {
	Account      string   `json:"account"`
	ThreadID     string   `json:"thread_id"`
	Status       string   `json:"status"`
	Label        string   `json:"label,omitempty"`
	LabelCreated bool     `json:"label_created,omitempty"`
	MarkedRead   bool     `json:"marked_read"`
	Unread       bool     `json:"unread"`
	Labels       []string `json:"labels"`
}

func listLabels(ctx context.Context, cfg Config, sec Secrets) ([]gmailLabel, error) {
	var resp labelListResp
	if err := do(ctx, cfg, sec, "GET", GmailBase+"/labels", nil, &resp, apiTimeout); err != nil {
		return nil, scopeError(err, cfg)
	}
	return resp.Labels, nil
}

func findLabel(labels []gmailLabel, name string) (gmailLabel, bool) {
	want := strings.TrimSpace(name)
	for _, l := range labels {
		if strings.EqualFold(strings.TrimSpace(l.Name), want) {
			return l, true
		}
	}
	return gmailLabel{}, false
}

func allHandledLabelIDs(labels []gmailLabel) []string {
	out := []string{}
	for _, l := range labels {
		if strings.HasPrefix(strings.TrimSpace(l.Name), LabelHandledPrefix) && l.ID != "" {
			out = append(out, l.ID)
		}
	}
	return out
}

// modifyThread is the single helper in labels.go that modifies labels on a Gmail thread (never TRASH/SPAM/INBOX).
func modifyThread(ctx context.Context, cfg Config, sec Secrets, tid string, addIDs, removeIDs []string) error {
	if len(addIDs) == 0 && len(removeIDs) == 0 {
		return nil
	}
	u := GmailBase + "/threads/" + url.PathEscape(tid) + "/modify"
	return do(ctx, cfg, sec, "POST", u, threadModifyBody{AddLabelIds: addIDs, RemoveLabelIds: removeIDs}, nil, apiTimeout)
}

// EnsureLabel finds a Gmail label by name or creates it with the requested palette color.
func EnsureLabel(ctx context.Context, cfg Config, sec Secrets, existing []gmailLabel, name, bgColor, textColor string) (gmailLabel, bool, error) {
	if l, ok := findLabel(existing, name); ok {
		return l, false, nil
	}
	req := gmailLabel{
		Name:                  name,
		LabelListVisibility:   "labelShow",
		MessageListVisibility: "show",
	}
	if bgColor != "" && textColor != "" {
		req.Color = &labelColor{BackgroundColor: bgColor, TextColor: textColor}
	}
	var created gmailLabel
	err := do(ctx, cfg, sec, "POST", GmailBase+"/labels", req, &created, apiTimeout)
	if err != nil {
		// Handle concurrent label creation cleanly by re-listing once.
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == 409 {
			if fresh, lerr := listLabels(ctx, cfg, sec); lerr == nil {
				if l, ok := findLabel(fresh, name); ok {
					return l, false, nil
				}
			}
		}
		return gmailLabel{}, false, scopeError(err, cfg)
	}
	return created, true, nil
}

// resolveThreadID accepts either a Gmail threadId or a Gmail messageId and returns the canonical threadId.
func resolveThreadID(ctx context.Context, cfg Config, sec Secrets, id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", errors.New("thread_id is required")
	}
	var th threadResp
	err := do(ctx, cfg, sec, "GET", GmailBase+"/threads/"+url.PathEscape(id)+"?format=minimal", nil, &th, apiTimeout)
	if err == nil && th.ID != "" {
		return th.ID, nil
	}
	var ae *apiError
	if errors.As(err, &ae) && (ae.Status == 404 || ae.Status == 400) {
		m, merr := getMessage(ctx, cfg, sec, id, "format=minimal")
		if merr == nil && m != nil && m.ThreadID != "" {
			return m.ThreadID, nil
		}
	}
	if err != nil {
		return "", scopeError(err, cfg)
	}
	return id, nil
}

// ClearHandledLabels removes every "✅ <Agent>" handled label from a thread (called automatically when a new
// incoming reply arrives on a previously handled thread, keeping UNREAD and INBOX untouched).
func ClearHandledLabels(ctx context.Context, cfg Config, sec Secrets, threadID string) (int, error) {
	labels, err := listLabels(ctx, cfg, sec)
	if err != nil {
		return 0, err
	}
	ids := allHandledLabelIDs(labels)
	if len(ids) == 0 {
		return 0, nil
	}
	if err := modifyThread(ctx, cfg, sec, threadID, nil, ids); err != nil {
		return 0, scopeError(err, cfg)
	}
	return len(ids), nil
}

// ClearActionLabel removes "⚠️ Action" from a thread (called automatically when the user replies on that thread).
func ClearActionLabel(ctx context.Context, cfg Config, sec Secrets, threadID string) (bool, error) {
	labels, err := listLabels(ctx, cfg, sec)
	if err != nil {
		return false, err
	}
	act, ok := findLabel(labels, LabelActionRequired)
	if !ok {
		return false, nil
	}
	if err := modifyThread(ctx, cfg, sec, threadID, nil, []string{act.ID}); err != nil {
		return false, scopeError(err, cfg)
	}
	return true, nil
}

// TriageThread applies an agent triage label (auto-creating colored labels on first use) and updates unread
// state cleanly. status is one of "handled", "action_required", "unhandled", or "clear".
func TriageThread(ctx context.Context, cfg Config, sec Secrets, threadID, status, agentShort string, markRead *bool) (TriageResult, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	if status != "handled" && status != "action_required" && status != "unhandled" && status != "clear" {
		return TriageResult{}, fmt.Errorf("status must be handled, action_required, unhandled, or clear")
	}
	tid, err := resolveThreadID(ctx, cfg, sec, threadID)
	if err != nil {
		return TriageResult{}, err
	}
	labels, err := listLabels(ctx, cfg, sec)
	if err != nil {
		return TriageResult{}, err
	}
	handledName := HandledLabelName(agentShort)
	addIDs := []string{}
	removeIDs := []string{}
	appliedName := ""
	created := false
	shouldRead := false

	switch status {
	case "handled":
		lbl, wasCreated, err := EnsureLabel(ctx, cfg, sec, labels, handledName, ColorHandledBG, ColorHandledFG)
		if err != nil {
			return TriageResult{}, err
		}
		if wasCreated {
			labels = append(labels, lbl)
		}
		appliedName = lbl.Name
		created = wasCreated
		addIDs = append(addIDs, lbl.ID)
		if act, ok := findLabel(labels, LabelActionRequired); ok {
			removeIDs = append(removeIDs, act.ID)
		}
		shouldRead = markRead == nil || *markRead
	case "action_required":
		lbl, wasCreated, err := EnsureLabel(ctx, cfg, sec, labels, LabelActionRequired, ColorActionBG, ColorActionFG)
		if err != nil {
			return TriageResult{}, err
		}
		if wasCreated {
			labels = append(labels, lbl)
		}
		appliedName = lbl.Name
		created = wasCreated
		addIDs = append(addIDs, lbl.ID)
		// Strip any stale "✅ <Agent>" handled labels from all agents so states never contradict.
		removeIDs = append(removeIDs, allHandledLabelIDs(labels)...)
		if markRead != nil && *markRead {
			shouldRead = true
		} else {
			// Keep/ensure UNREAD so the thread stays prominent for the user.
			addIDs = append(addIDs, "UNREAD")
		}
	case "unhandled":
		removeIDs = append(removeIDs, allHandledLabelIDs(labels)...)
		if act, ok := findLabel(labels, LabelActionRequired); ok {
			removeIDs = append(removeIDs, act.ID)
		}
		if markRead != nil && *markRead {
			shouldRead = true
		} else {
			addIDs = append(addIDs, "UNREAD")
		}
	case "clear":
		removeIDs = append(removeIDs, allHandledLabelIDs(labels)...)
		if act, ok := findLabel(labels, LabelActionRequired); ok {
			removeIDs = append(removeIDs, act.ID)
		}
		shouldRead = markRead != nil && *markRead
	}

	if shouldRead {
		removeIDs = append(removeIDs, "UNREAD")
	}
	if err := modifyThread(ctx, cfg, sec, tid, addIDs, removeIDs); err != nil {
		return TriageResult{}, scopeError(err, cfg)
	}

	// Verify final state of the thread from Gmail.
	var th threadResp
	if err := do(ctx, cfg, sec, "GET", GmailBase+"/threads/"+url.PathEscape(tid)+"?format=minimal", nil, &th, apiTimeout); err != nil {
		return TriageResult{}, scopeError(err, cfg)
	}
	idToName := map[string]string{}
	for _, l := range labels {
		idToName[l.ID] = l.Name
	}
	seen := map[string]bool{}
	unread := false
	for _, m := range th.Messages {
		for _, lid := range m.LabelIDs {
			if lid == "UNREAD" {
				unread = true
			}
			if name, ok := idToName[lid]; ok && !strings.HasPrefix(lid, "CATEGORY_") {
				seen[name] = true
			}
		}
	}
	finalLabels := make([]string, 0, len(seen))
	for name := range seen {
		finalLabels = append(finalLabels, name)
	}
	sort.Strings(finalLabels)

	return TriageResult{
		Account:      cfg.Email,
		ThreadID:     tid,
		Status:       status,
		Label:        appliedName,
		LabelCreated: created,
		MarkedRead:   shouldRead && !unread,
		Unread:       unread,
		Labels:       finalLabels,
	}, nil
}
