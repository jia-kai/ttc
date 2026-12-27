package capture

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"ttc/internal/prompts"
)

// OutputOptions controls a combined stdout/stderr payload byte budget. Zero
// values select head_tail and DefaultOutputBytes.
// StripANSI defaults to true; cleaning does not replenish the source budget.
type OutputOptions struct {
	Mode      string
	Bytes     int
	StripANSI *bool // Nil cleans model presentation; false preserves raw output.
}

const (
	// DefaultOutputBytes is the modest combined stream payload budget.
	DefaultOutputBytes = 8192
	// MaxOutputBytes caps source bytes before cleaning and model projection.
	MaxOutputBytes = 32 << 10
)

// Normalize supplies defaults and rejects invalid selection modes or budgets.
func (o OutputOptions) Normalize() (OutputOptions, error) {
	if o.StripANSI != nil {
		value := *o.StripANSI
		o.StripANSI = &value
	}
	if o.Mode == "" {
		o.Mode = "head_tail"
	}
	if o.Bytes == 0 {
		o.Bytes = DefaultOutputBytes
	}
	if o.Mode != "head" && o.Mode != "tail" && o.Mode != "head_tail" {
		return o, errors.New(prompts.ToolShellOutputMode)
	}
	if o.Bytes < 1 || o.Bytes > MaxOutputBytes {
		return o, fmt.Errorf(prompts.ToolIntegerRange, "output_bytes", 1, MaxOutputBytes)
	}
	return o, nil
}

// Selection describes a stream payload consisting of its head followed by its
// tail. Segment lengths are source bytes; OmittedBytes includes lost retention.
// Cleaned Output may be shorter than HeadBytes+TailBytes. A CleaningError marks
// a segment whose bounded lexical context could not be recovered; raw remains
// available by selecting StripANSI=false.
// OmittedBytes minus LostPrefixBytes is retained data skipped by selection.
// LostPrefixBytes cannot be recovered by paging. Head starts at the oldest
// retained byte, not necessarily byte zero. No separator is inserted in Output.
type Selection struct {
	Output          string `json:"-"`
	TotalBytes      int64  `json:"total_bytes"`
	OmittedBytes    int64  `json:"omitted_bytes"`
	LostPrefixBytes int64  `json:"lost_prefix_bytes"`
	HeadBytes       int    `json:"head_bytes"`
	TailBytes       int    `json:"tail_bytes"`
	Parts           []Part `json:"-"`                        // Source-to-display mapping for Output.
	CleaningError   string `json:"cleaning_error,omitempty"` // Explicit bounded-context failure; raw capture remains readable.
}

// Truncated reports an incomplete preview, not necessarily lost capture data.
// Successful terminal cleanup alone does not count as truncation.
func (s *Selection) Truncated() bool {
	return s != nil && (s.OmittedBytes > 0 || s.CleaningError != "")
}

// SelectOutput snapshots separate streams under their shared pool lock, using
// one combined budget. Each gets half when both are large; unused space goes
// to the other stream. Complete retained output is returned whenever it fits.
// Valid UTF-8 runes are never split; invalid byte runs become question marks.
func SelectOutput(stdout, stderr *Buffer, options OutputOptions) (Selection, Selection) {
	if stdout.pool != stderr.pool {
		panic("output streams must share a capture pool")
	}
	options, err := options.Normalize()
	if err != nil {
		panic(err)
	}
	p := stdout.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	a, b := outputBudgets(int64(stdout.size), int64(stderr.size), options.Bytes)
	strip := StripEnabled(options.StripANSI)
	return stdout.selectOutput(options.Mode, a, strip), stderr.selectOutput(options.Mode, b, strip)
}

func outputBudgets(stdoutSize, stderrSize int64, budget int) (int, int) {
	a, b := min(stdoutSize, int64((budget+1)/2)), min(stderrSize, int64(budget/2))
	spare := int64(budget) - a - b
	extra := min(spare, stdoutSize-a)
	return int(a + extra), int(b + min(spare-extra, stderrSize-b))
}

func outputSegments(mode string, size int64, budget int) (head, tail int) {
	if size <= int64(budget) {
		return int(size), 0
	}
	switch mode {
	case "head":
		return budget, 0
	case "tail":
		return 0, budget
	default: // head_tail
		return (budget + 1) / 2, budget / 2
	}
}

func (s *Selection) appendWindow(view presentation) {
	if len(s.Parts) == 0 && s.Output == "" {
		s.Parts, s.Output = view.parts, view.text
		return
	}
	for i := range view.parts {
		view.parts[i].Start += len(s.Output)
		view.parts[i].End += len(s.Output)
	}
	s.Parts = append(s.Parts, view.parts...)
	s.Output += view.text
}

// Raw previews repair invalid UTF-8 after joining the windows. Track the
// display boundary during repair: an invalid run or even a newly complete
// rune may straddle the source gap. Neither damaged window is linear.
func (s *Selection) finishRaw() {
	headKind, tailKind := rawKind(s.Output[:s.HeadBytes]), rawKind(s.Output[s.HeadBytes:])
	split := s.HeadBytes
	if headKind == OpaquePart || tailKind == OpaquePart {
		var out strings.Builder
		invalid := false
		for i := 0; i < len(s.Output); {
			r, width := utf8.DecodeRuneInString(s.Output[i:])
			if r == utf8.RuneError && width == 1 {
				if !invalid {
					out.WriteByte('?')
				}
				invalid = true
			} else {
				out.WriteString(s.Output[i : i+width])
				invalid = false
			}
			if i < s.HeadBytes {
				split = out.Len()
			}
			i += width
		}
		s.Output = out.String()
	}
	if s.HeadBytes > 0 {
		s.Parts = append(s.Parts, Part{headKind, s.LostPrefixBytes, s.LostPrefixBytes + int64(s.HeadBytes), 0, split})
	}
	if s.TailBytes > 0 {
		s.Parts = append(s.Parts, Part{tailKind, s.TotalBytes - int64(s.TailBytes), s.TotalBytes, split, len(s.Output)})
	}
}

func (b *Buffer) selectOutput(mode string, budget int, stripANSI bool) Selection {
	s := Selection{TotalBytes: b.total, LostPrefixBytes: b.total - int64(b.size)}
	head, tail := outputSegments(mode, int64(b.size), budget)
	s.HeadBytes = b.boundary(head, false)
	s.TailBytes = b.size - b.boundary(b.size-tail, true)
	s.OmittedBytes = b.total - int64(s.HeadBytes+s.TailBytes)
	if stripANSI {
		for _, window := range [][2]int{{0, s.HeadBytes}, {b.size - s.TailBytes, b.size}} {
			view, err := b.cleanRange(window[0], window[1], 0)
			if err != nil {
				s.CleaningError = err.Error()
				break
			}
			s.appendWindow(view)
		}
		return s
	}
	data := make([]byte, s.HeadBytes+s.TailBytes)
	for i := 0; i < s.HeadBytes; i++ {
		data[i] = b.at(i)
	}
	for i := 0; i < s.TailBytes; i++ {
		data[s.HeadBytes+i] = b.at(b.size - s.TailBytes + i)
	}
	s.Output = string(data)
	s.finishRaw()
	return s
}
