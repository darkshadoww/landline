package gate

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/delty/landline/internal/store"
)

// EventMeta is all the audit log keeps of an event. Never the text, the subject or the sender.
type EventMeta struct {
	Source string `json:"source"`
	Bucket string `json:"bucket"`
	Kind   string `json:"kind"`
}

// AuditEntry is one line of <home>/gate-audit.jsonl.
type AuditEntry struct {
	At          string      `json:"at"`
	Agent       string      `json:"agent"`
	Events      int         `json:"events"`
	Meta        []EventMeta `json:"meta"`
	InputSHA256 string      `json:"input_sha256"` // of the exact input text sent to the classifier
	Decision    string      `json:"decision"`     // wake | skip | error | capped
	Reason      string      `json:"reason"`
	LatencyMS   int64       `json:"latency_ms"`
	CostUSD     float64     `json:"cost_usd"`
	Preset      string      `json:"preset,omitempty"`  // the prompt that was used
	Archive     bool        `json:"archive,omitempty"` // mail only: skipped, and the archive switch is on
	Seqs        []int64     `json:"seqs,omitempty"`    // the events of the batch, so the dashboard can name them from the local store
}

func AuditPath() string { return filepath.Join(store.Home(), "gate-audit.jsonl") }

// MaxAuditBytes caps the audit file. When the file passes it, the newest half stays.
var MaxAuditBytes int64 = 5 << 20

var auditMu sync.Mutex
var reDigits = regexp.MustCompile(`[0-9]{4,}`)

// cleanReason makes a reason safe to keep: one line, no digit run that could be a code, 200 characters.
func cleanReason(s string) string {
	s = reDigits.ReplaceAllString(strings.Join(strings.Fields(s), " "), "#")
	return store.Clip(s, 200)
}

func appendAudit(e AuditEntry) {
	line, err := json.Marshal(e)
	if err != nil {
		return
	}
	auditMu.Lock()
	defer auditMu.Unlock()
	p := AuditPath()
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	f.Chmod(0o600)
	f.Write(append(line, '\n'))
	st, _ := f.Stat()
	f.Close()
	if st == nil || st.Size() <= MaxAuditBytes {
		return
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	b = b[len(b)/2:]
	if i := bytes.IndexByte(b, '\n'); i >= 0 { // start at a whole line
		b = b[i+1:]
	}
	tmp := p + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, p)
	}
}

// Audit returns the newest entries, newest first.
func Audit(limit int) []AuditEntry {
	auditMu.Lock()
	b, _ := os.ReadFile(AuditPath())
	auditMu.Unlock()
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	out := []AuditEntry{}
	for i := len(lines) - 1; i >= 0 && (limit <= 0 || len(out) < limit); i-- {
		var e AuditEntry
		if json.Unmarshal(lines[i], &e) == nil && e.At != "" {
			out = append(out, e)
		}
	}
	return out
}
