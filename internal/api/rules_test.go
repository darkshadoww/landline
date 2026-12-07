package api

import (
	"strings"
	"testing"
)

// The rules file is the user's: plain lists under headings. A mode change touches only the lines under the
// "Mode:" heading, whatever else a person or an agent wrote in the file.
func TestModeBlockInARulesFile(t *testing.T) {
	if ModeOf(DefaultInstructions) != "assist" || strings.Contains(DefaultInstructions, "landline:mode") {
		t.Fatalf("default:\n%s", DefaultInstructions)
	}
	for _, want := range []string{"<!-- My rules for my inbox agents.", "## Mode: Assist\n- ", "## Exceptions\n"} {
		if !strings.Contains(DefaultInstructions, want) {
			t.Errorf("the default lacks %q", want)
		}
	}
	// Which messages reach an agent is a matter of the decision model's lists: the rules file has no such lists.
	if strings.Count(DefaultInstructions, "\n## ") != 2 || strings.Contains(DefaultInstructions, "## Tell me") || strings.Contains(DefaultInstructions, "## Stay quiet") ||
		len(RuleSections) != 0 || len(RuleCatalog) != 0 {
		t.Errorf("the default holds more than the mode and the exceptions (%d sections, %d catalog rules):\n%s", len(RuleSections), len(RuleCatalog), DefaultInstructions)
	}
	act := WithMode(DefaultInstructions, "act")
	if ModeOf(act) != "act" || strings.Contains(act, "Mode: Assist") || strings.Contains(act, "I do the last step") ||
		!strings.Contains(act, "\n\n## Exceptions\n<!-- One line for each") || !strings.HasPrefix(act, "<!-- My rules for my inbox agents.") || strings.Count(act, "## Mode:") != 1 {
		t.Fatalf("after act:\n%s", act)
	}
	if back := WithMode(act, "assist"); back != DefaultInstructions {
		t.Fatalf("assist, act, assist is not the same text:\n%s", back)
	}
	// A file that a person wrote by hand: another heading level, free text, their own lines.
	own := "My notes at the top.\n\n### mode: ACT (my version)\n- my own line\n\n## Tell me\n- Mail from my landlord\n\nFree text.\n"
	if ModeOf(own) != "act" {
		t.Fatal("a hand-written mode heading is not found")
	}
	got := WithMode(own, "assist")
	if !strings.HasPrefix(got, "My notes at the top.\n\n## Mode: Assist\n") || strings.Contains(got, "my own line") ||
		!strings.Contains(got, "\n\n## Tell me\n- Mail from my landlord\n\nFree text.\n") {
		t.Fatalf("hand-written file after assist:\n%s", got)
	}
	// No mode heading: the mode goes before the first heading, and nothing is lost.
	none := "Intro line.\n\n## Tell me\n- X\n"
	if got := WithMode(none, "act"); !strings.HasPrefix(got, "Intro line.\n\n## Mode: Act automatically\n") || !strings.HasSuffix(got, "## Tell me\n- X\n") {
		t.Fatalf("no heading:\n%s", got)
	}
	if got := WithMode("just a line", "act"); !strings.HasPrefix(got, "just a line\n\n## Mode: Act automatically") {
		t.Fatalf("no heading at all:\n%s", got)
	}
	// Both legacy and updated headings are recognized seamlessly.
	for _, tc := range []struct {
		heading, want string
	}{
		{"## Mode: Do nothing\n- a", "none"},
		{"## Mode: Notify only\n- a", "none"},
		{"## Mode: Assist\n- a", "assist"},
		{"## Mode: Act\n- a", "act"},
		{"## Mode: Act automatically\n- a", "act"},
	} {
		if got := ModeOf(tc.heading); got != tc.want {
			t.Errorf("ModeOf(%q) = %q, want %q", tc.heading, got, tc.want)
		}
	}
	// The markers of an earlier version go away.
	old := "# T\n\n<!-- landline:mode assist -->\n## Mode: Assist\n- a\n<!-- /landline:mode -->\n\n## Tell me\n- X\n"
	if got := WithMode(old, "act"); strings.Contains(got, "landline:mode") || ModeOf(got) != "act" || !strings.Contains(got, "## Tell me\n- X") {
		t.Fatalf("old markers:\n%s", got)
	}
	if WithMode(own, "nope") != own || ModeOf("no mode here") != "" {
		t.Fatal("an unknown mode changed the text")
	}
}
