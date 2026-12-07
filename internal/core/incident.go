package core

import "github.com/delty/landline/internal/store"

// IsIncident reports whether an event must always reach the agent, with no gate in between, and must never
// be archived: its publisher set the flag "incident" or "urgent". Landline has no keyword rules for this.
func IsIncident(e *store.Event) bool {
	return e != nil && (e.Meta["incident"] == "1" || e.Meta["urgent"] == "1")
}
