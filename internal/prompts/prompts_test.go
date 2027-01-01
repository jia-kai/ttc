package prompts

import (
	"fmt"
	"strings"
	"testing"
)

func TestDelegationGuidance(t *testing.T) {
	// Check protocol terms, leaving the surrounding guidance free to change.
	for _, role := range []struct {
		name, instructions string
		terms              []string
	}{
		{"root", Main, []string{"subagent", "send_message", "<child_message>"}},
		{"child", Child, []string{"send_message", "<root_message>", "<sibling_message>", "finish_assignment"}},
	} {
		for _, term := range role.terms {
			if !strings.Contains(role.instructions, term) {
				t.Errorf("%s instructions omit %s", role.name, term)
			}
		}
	}
	if s := fmt.Sprintf(ToolDescription("subagent"), 16); strings.Contains(s, "%!") || !strings.Contains(s, "16") {
		t.Errorf("invalid slot limit in subagent description: %s", s)
	}
}

func TestCompactionMarkdownParagraphBreaks(t *testing.T) {
	// Keep the task, handoff update, evidence guidance and heading introduction separate.
	intro, _, _ := strings.Cut(Compaction, "\n## ")
	if n := strings.Count(strings.TrimSpace(intro), "\n\n") + 1; n < 4 {
		t.Errorf("compaction introduction has %d Markdown paragraphs, want at least 4", n)
	}
	for _, heading := range []string{"Goal and constraints", "Decisions", "Progress and evidence", "Next steps"} {
		if !strings.Contains(Compaction, "\n\n## "+heading+"\n\n") {
			t.Errorf("compaction heading %q must be surrounded by Markdown blank lines", heading)
		}
	}
}
