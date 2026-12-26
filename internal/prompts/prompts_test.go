package prompts

import (
	"strings"
	"testing"
)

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
