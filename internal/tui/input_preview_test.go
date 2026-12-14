package tui

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/gdamore/tcell/v3"
	"ttc/internal/llm"
	"ttc/internal/render"
)

func TestPendingInputPreviewNormalizationAndCellClipping(t *testing.T) {
	for _, tc := range []struct {
		name, source, want string
		width              int
	}{
		{"normalization", " \n\talpha\u2003 beta  \n", "Steer · alpha beta", 80},
		{"controls", "a\x1b\x00\r\v\u202e\u2066b\n\tc", "Steer · ab c", 80},
		{"invalid UTF-8", "a\xff\xfeb", "Steer · a�b", 80},
		{"combining fits", "e\u0301tail", "Steer · e\u0301", 9},
		{"ZWJ fits", "👩‍💻tail", "Steer · 👩‍💻", 10},
		{"ZWJ does not fit", "👩‍💻tail", "Steer · ", 9},
		{"wide fits", "界tail", "Steer · 界", 10},
		{"label clipped", "ignored", "Steer", 5},
		{"no cells", "ignored", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := pendingInputPreview(tc.source, tc.width)
			if got != tc.want || !utf8.ValidString(got) || ansi.StringWidth(got) > tc.width {
				t.Fatalf("got %q (%d cells), want %q", got, ansi.StringWidth(got), tc.want)
			}
		})
	}
	// Complete short inputs use render.Clean's control safety and Fields'
	// whitespace semantics without changing authored bytes.
	source := "\x1b[31mλ\u202d\u2069\t \nword\x7f\x85tail"
	want := "Steer · " + strings.Join(strings.Fields(render.Clean(source)), " ")
	if got := pendingInputPreview(source, 80); got != want {
		t.Fatalf("sanitization mismatch: %q, want %q", got, want)
	}
}

func TestPendingInputPreviewOmitsSourceCutGrapheme(t *testing.T) {
	for _, source := range []string{
		strings.Repeat(" ", pendingPreviewBytes-1) + "e\u0301suffix",
		strings.Repeat(" ", pendingPreviewBytes-2) + "e\u0301suffix", // Cut inside the combining rune.
		strings.Repeat(" ", pendingPreviewBytes-len("👩‍")) + "👩‍💻suffix",
		"e" + strings.Repeat("\u0301", pendingPreviewBytes), // One oversized cluster.
		strings.Repeat(" ", pendingPreviewBytes) + "unseen suffix",
	} {
		if got := pendingInputPreview(source, 80); got != "Steer · " || !utf8.ValidString(got) {
			t.Fatalf("retained a partial/unseen cluster: %q", got)
		}
	}
}

func TestPendingInputPreviewBoundedWorkAndAllocation(t *testing.T) {
	short := strings.Repeat("word \t", pendingPreviewBytes/6+1)
	large := short + strings.Repeat("more words \t", 1<<17)
	want := pendingInputPreview(short, 80)
	if got := pendingInputPreview(large, 80); got != want {
		t.Fatalf("unseen suffix affected preview: %q, want %q", got, want)
	}
	measure := func(source string) testing.BenchmarkResult {
		return testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = pendingInputPreview(source, 80)
			}
		})
	}
	shortResult, largeResult := measure(short), measure(large)
	if largeResult.AllocsPerOp() != shortResult.AllocsPerOp() || largeResult.AllocedBytesPerOp() != shortResult.AllocedBytesPerOp() {
		t.Fatalf("source-size-dependent allocations: short %s %s; large %s %s", shortResult, shortResult.MemString(), largeResult, largeResult.MemString())
	}
	if largeResult.AllocedBytesPerOp() > 64<<10 {
		t.Fatalf("preview allocations exceed fixed bound: %s", largeResult.MemString())
	}
	t.Logf("short: %s %s; megabyte: %s %s", shortResult, shortResult.MemString(), largeResult, largeResult.MemString())
}

func TestPendingInputDrawPreservesOriginalsAndGraphemes(t *testing.T) {
	s := newTestScreen(t)
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	defer s.Fini()
	s.SetSize(12, 10)
	original := "e\u0301界" + strings.Repeat(" word\n\t", 1<<17) + " original suffix  "
	steers := []string{"👩‍💻e\u0301suffix", original}
	view, sidebar := newTranscript(), newSidebar()
	for range 3 {
		if err := draw(s, drawState{
			view: view, sidebar: sidebar, focused: -1, draft: newComposer(""), steers: steers,
			indicator: busyIndicator("Working · 1s", len(steers), 12, false),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.TrimRight(sidebarScreenText(s, 0, 6, 12), " "); got != "Steer · 👩‍💻e\u0301s" {
		t.Fatalf("steer grapheme draw: %q", got)
	}
	if got := strings.TrimRight(sidebarScreenText(s, 0, 7, 12), " "); got != "Steer · e\u0301界" {
		t.Fatalf("long steer grapheme draw: %q", got)
	}
	if steers[1] != original || steers[0] != "👩‍💻e\u0301suffix" {
		t.Fatal("preview changed a pending steer")
	}
	if got := sidebarScreenText(s, 0, 5, 12); !strings.Contains(got, "Ctrl+Up") {
		t.Fatalf("narrow pane lost recall key: %q", got)
	}
}

func TestBusyIndicatorPendingSteerRecall(t *testing.T) {
	for _, width := range []int{14, 26, 40, 80} {
		visible := ansi.Truncate(busyIndicator("Working · 1s", 3, width, false), width, "")
		if !strings.Contains(visible, "Ctrl+Up recall") || width >= 26 && !strings.Contains(visible, "3 pending") {
			t.Errorf("width %d: missing recall or count in %q", width, visible)
		}
	}
	for _, text := range []string{busyIndicator("Working", 0, 80, false), busyIndicator("Waiting for answer", 1, 80, true)} {
		if strings.Contains(text, "Ctrl+Up") {
			t.Errorf("offered unavailable recall: %q", text)
		}
	}
}

func BenchmarkPendingInputPreview(b *testing.B) {
	for _, size := range []struct {
		name string
		n    int
	}{{"short", 16}, {"bounded-prefix", pendingPreviewBytes / 5}, {"megabyte", 1 << 18}} {
		b.Run(size.name, func(b *testing.B) {
			source := strings.Repeat("word ", size.n)
			b.ReportAllocs()
			for b.Loop() {
				_ = pendingInputPreview(source, 80)
			}
		})
	}
}

func TestPendingInputBoundedPreviewRecallAndAdmission(t *testing.T) {
	u, p := newCancelInputUI(t, []llm.ScriptResponse{{Text: "Initial settled."}, {Text: "Original admitted."}})
	original := "  original " + strings.Repeat("word \t", pendingPreviewBytes/6+1) + "\n e\u0301👩‍💻 final suffix  "
	pasteCancelInput(u, original)
	u.key(tcell.KeyEnter)
	if frame := u.wait(t, "Steer · original"); !strings.Contains(frame, "Ctrl+Up recall") {
		t.Fatal("missing recall hint", frame)
	}
	recallSteerKey(u)
	if frame := u.wait(t, "final suffix"); strings.Contains(frame, "Ctrl+Up recall") {
		t.Fatal("recall hint remained after last steer was recalled", frame)
	}
	u.key(tcell.KeyEnter)
	u.wait(t, "Steer · original")
	close(p.release)
	u.wait(t, "Original admitted.")
	if got := latestHumanInput(cancelTestRequest(t, p)); got.Content != original {
		t.Fatalf("admission changed authored bytes: got %d bytes, want %d", len(got.Content), len(original))
	}
}
