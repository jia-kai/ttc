package capture

import "unicode/utf8"

// PartKind describes how source bytes contribute to a displayed range.
type PartKind uint8

const (
	// TextPart is verbatim UTF-8, with a one-to-one byte mapping.
	TextPart PartKind = iota + 1
	// ANSIPart is hidden terminal syntax, including partial escape sequences.
	ANSIPart
	// OpaquePart has no reliable interior mapping (e.g. an overwritten line).
	OpaquePart
)

// Part maps half-open absolute source byte offsets [SourceStart, SourceEnd)
// to byte offsets [Start, End) in Output. ANSIPart always has Start == End.
// Parts are ordered in both spaces; only TextPart supports linear slicing;
// adjacent display ranges can have a source gap between head and tail.
type Part struct {
	Kind                   PartKind
	SourceStart, SourceEnd int64
	Start, End             int
}

// Limit metadata independently for each contiguous source window. Keep a
// fragmented suffix as one opaque range instead of losing its boundaries.
const maxWindowParts = 1024

func appendPart(parts []Part, part Part) []Part {
	if part.SourceStart == part.SourceEnd {
		return parts
	}
	if n := len(parts); n > 0 {
		last := &parts[n-1]
		if n == maxWindowParts || last.Kind == part.Kind {
			if last.Kind != part.Kind {
				last.Kind = OpaquePart
			}
			last.SourceEnd, last.End = part.SourceEnd, part.End
			return parts
		}
	}
	return append(parts, part)
}

// A line stays provisional until emission: a cursor move or erase can
// invalidate earlier runs, without needing source metadata on every cell.
type lineMapping struct {
	parts       []Part
	start, next int64
	display     int
	overwritten bool
}

func (m *lineMapping) printed(start, end int64, width int, literal bool) {
	if m.overwritten {
		return
	}
	// The parser consumed any intervening bytes without printing. Lexical
	// replay is excluded because next starts at the selected source offset.
	if m.next < start {
		m.parts = appendPart(m.parts, Part{ANSIPart, m.next, start, m.display, m.display})
	}
	kind := TextPart
	if !literal || end-start != int64(width) {
		kind = OpaquePart
	}
	m.parts = appendPart(m.parts, Part{kind, start, end, m.display, m.display + width})
	m.display += width
	m.next = end
}

func (m *lineMapping) flush(parts []Part, end int64, startDisplay, endDisplay int) []Part {
	if m.overwritten || m.display != endDisplay {
		parts = appendPart(parts, Part{OpaquePart, m.start, end, startDisplay, endDisplay})
	} else {
		for _, part := range m.parts {
			parts = appendPart(parts, part)
		}
		parts = appendPart(parts, Part{ANSIPart, m.next, end, endDisplay, endDisplay})
	}
	*m = lineMapping{parts: m.parts[:0], start: end, next: end, display: endDisplay}
	return parts
}

func rawKind(s string) PartKind {
	if utf8.ValidString(s) {
		return TextPart
	}
	return OpaquePart
}

func (p *Page) mapRaw() {
	if p.Output == "" {
		p.Parts = nil
		return
	}
	p.Parts = []Part{{rawKind(p.Output), p.Start, p.Start + int64(len(p.Output)), 0, len(p.Output)}}
}
