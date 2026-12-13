package capture

import (
	"errors"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"

	"ttc/internal/prompts"
)

const cleanCheckpointBytes = 4096

// MaxCleanReplayBytes bounds source inspected before a selected range. An
// unterminated escape exceeding this budget requires an explicit raw read.
const MaxCleanReplayBytes = 65536

var errCleanReplay = errors.New(prompts.CaptureCleanReplayLimit)

type cleanIndex struct {
	parser, baseParser *prefixLexer
	checkpoints        []int64 // Ground-state restart offsets, spaced at least 4096 bytes.
	prefix             []byte  // Source preceding the ring base, since its last ground state.
	prefixLost         bool
	lines              []lineCheckpoint
}

type lineCheckpoint struct{ offset, count int64 }

type cleanCell struct {
	r          rune
	generation uint64
}

// prefixLexer restores ANSI state without rendering text. Buffer a possible
// UTF-8 sequence across writes: the ANSI parser alone consumes the bytes after
// a malformed lead (even ESC), while renderClean skips just the invalid byte.
type prefixLexer struct {
	p       *ansi.Parser
	pending [utf8.UTFMax]byte
	n       int
}

func newCleanParser() *prefixLexer {
	p := &ansi.Parser{}
	p.SetParamsSize(32)
	// String payloads are ignored, so do not retain OSC/DCS data.
	p.SetDataSize(1)
	return &prefixLexer{p: p}
}

func (l *prefixLexer) ground() bool { return l.n == 0 && l.p.State() == parser.GroundState }

func (l *prefixLexer) advance(v byte) {
	if l.n == 0 && (v < 0xa0 || !l.ground()) {
		l.p.Advance(v)
		return
	}
	l.pending[l.n] = v
	l.n++
	if !utf8.FullRune(l.pending[:l.n]) {
		return
	}
	_, width := utf8.DecodeRune(l.pending[:l.n])
	// Valid printable runes leave the parser in ground state. On malformed
	// input consume only the leading byte; the rest may be terminal syntax.
	l.consume(width)
}

func (l *prefixLexer) consume(width int) {
	rest, n := l.pending, l.n
	l.n = 0
	l.parse(rest[width:n])
}

func (l *prefixLexer) parse(data []byte) {
	for _, v := range data {
		l.advance(v)
	}
}

func (l *prefixLexer) beforePage(at func(int) byte, start, size int) *ansi.Parser {
	// Eviction can cut through a valid rune. Preserve its lexical state but
	// don't claim the displayed rune came solely from the retained bytes.
	if l.n > 0 {
		word := l.pending
		n := min(utf8.UTFMax-l.n, size-start)
		for i := range n {
			word[l.n+i] = at(start + i)
		}
		if _, width := utf8.DecodeRune(word[:l.n+n]); width > 1 {
			l.p.Parse(l.pending[:l.n])
			return l.p
		}
	}
	for l.n > 0 {
		l.consume(1)
	}
	return l.p
}

func (b *Buffer) indexClean(input []byte) {
	if b.clean == nil {
		b.clean = &cleanIndex{parser: newCleanParser(), baseParser: newCleanParser(), checkpoints: []int64{0}}
	}
	c := b.clean
	futureBase := max(int64(0), b.total+int64(len(input))-int64(b.limit))
	last := int64(0)
	lineCount := b.totalLines
	if len(c.checkpoints) > 0 {
		last = c.checkpoints[len(c.checkpoints)-1]
	}
	for i, v := range input {
		c.parser.advance(v)
		pos := b.total + int64(i+1)
		if v == '\n' {
			lineCount++
		}
		if pos%cleanCheckpointBytes == 0 && pos >= futureBase {
			c.lines = append(c.lines, lineCheckpoint{offset: pos, count: lineCount})
		}
		if pos-last >= cleanCheckpointBytes && c.parser.ground() {
			if pos >= futureBase {
				c.checkpoints = append(c.checkpoints, pos)
			}
			last = pos
		}
	}
}

func (b *Buffer) cleanDropByte(v byte) {
	c := b.clean
	if c == nil {
		return
	}
	c.baseParser.advance(v)
	if c.baseParser.ground() {
		c.prefix = c.prefix[:0]
		c.prefixLost = false
		return
	}
	if len(c.prefix) < MaxCleanReplayBytes {
		c.prefix = append(c.prefix, v)
	} else {
		c.prefixLost = true
	}
}

func (b *Buffer) trimCleanIndex() {
	if b.clean == nil {
		return
	}
	base := b.total - int64(b.size)
	c := b.clean
	if b.size == 0 {
		c.checkpoints = nil
		c.lines = nil
		if len(c.prefix) == 0 {
			c.prefix = nil
		}
		return
	}
	n := sort.Search(len(c.checkpoints), func(i int) bool { return c.checkpoints[i] >= base })
	c.checkpoints = c.checkpoints[n:]
	n = sort.Search(len(c.lines), func(i int) bool { return c.lines[i].offset >= base })
	c.lines = c.lines[n:]
}

// lineAt uses an independent physical-line index, including inside ignored ANSI
// strings. Repeated pagination never rescans an increasing history prefix.
func (b *Buffer) lineAt(start int) int64 {
	base := b.total - int64(b.size)
	from, count := 0, b.droppedLines
	if b.clean != nil {
		index := b.clean.lines
		n := sort.Search(len(index), func(i int) bool { return index[i].offset > base+int64(start) })
		if n > 0 {
			from = int(index[n-1].offset - base)
			count = index[n-1].count
		}
	}
	for i := from; i < start; i++ {
		if b.at(i) == '\n' {
			count++
		}
	}
	return count + 1
}

// cleanRange renders only [start,end) source bytes. Preceding source restores
// lexical parser state, but contributes no presented text. Thus pages need not
// concatenate into a terminal screenshot: overwrites affect only their page.
// Work is bounded by the selected bytes plus MaxCleanReplayBytes, independent
// of capture history length. The current line cannot exceed selected bytes.
func (b *Buffer) cleanRange(start, end int, physicalLine int64) (presentation, error) {
	if start == end {
		return presentation{}, nil
	}
	base := b.total - int64(b.size)
	c := b.clean
	p := newCleanParser()
	from := 0
	if c != nil {
		n := sort.Search(len(c.checkpoints), func(i int) bool { return c.checkpoints[i] > base+int64(start) })
		if n > 0 {
			from = int(c.checkpoints[n-1] - base)
		} else {
			if c.prefixLost || len(c.prefix)+start > MaxCleanReplayBytes {
				return presentation{}, errCleanReplay
			}
			p.parse(c.prefix)
		}
	}
	if start-from > MaxCleanReplayBytes {
		return presentation{}, errCleanReplay
	}
	for i := from; i < start; i++ {
		p.advance(b.at(i))
	}
	return renderClean(p, b.at, b.size, base, start, end, physicalLine), nil
}

type presentation struct {
	text  string
	parts []Part
	lines []PresentedLine
}

// renderClean presents a selected byte range without including the lexical
// replay prefix. The byte accessor provides at most three bytes of lookahead.
func renderClean(prefix *prefixLexer, at func(int) byte, size int, base int64, start, end int, physicalLine int64) presentation {
	if start == end {
		return presentation{}
	}
	p := prefix.beforePage(at, start, size)
	var out strings.Builder
	// Cells grow only to the page's high-water cursor position. Erasing a line
	// changes its generation instead of rematerializing an increasing blank
	// prefix on each subsequent print. Stale cells are blanks only at emission.
	cells := make([]cleanCell, 0, min(end-start, 4096))
	generation := uint64(1)
	extent := 0
	column := 0
	blankPrefix := 0 // Avoid repeatedly clearing the same long prefix for CSI 1 K.
	var lines []PresentedLine
	mapLines := physicalLine > 0
	sourcePos, origin, originLine := base+int64(start), base+int64(start), physicalLine
	var parts []Part
	mapping := lineMapping{start: sourcePos, next: sourcePos}
	rawLineStart := sourcePos
	haveOrigin := false
	markOrigin := func() {
		if !haveOrigin {
			origin = rawLineStart
			originLine = physicalLine
			haveOrigin = true
		}
	}
	emit := func(sourceEnd int64, newline bool) {
		lineStart := out.Len()
		for i := 0; i < extent; i++ {
			if cells[i].generation == generation {
				out.WriteRune(cells[i].r)
			} else {
				out.WriteByte(' ')
			}
		}
		if newline {
			out.WriteByte('\n')
		}
		parts = mapping.flush(parts, sourceEnd, lineStart, out.Len())
		if mapLines && out.Len() > lineStart {
			lines = append(lines, PresentedLine{Text: out.String()[lineStart:], Start: origin, Line: originLine})
		}
		extent = 0
		generation++
		column = 0
		blankPrefix = 0
		haveOrigin = false
	}
	printRune := func(r rune) {
		markOrigin()
		blankPrefix = min(blankPrefix, column)
		for len(cells) <= column {
			cells = append(cells, cleanCell{})
		}
		cells[column] = cleanCell{r: r, generation: generation}
		column++
		extent = max(extent, column)
	}
	// Advance reports UTF-8 prints on the final byte. Remember the actual
	// token start and the decoded source rune, independent of display width.
	tokenStart := sourcePos
	var literal rune = -1
	p.SetHandler(ansi.Handler{
		Print: func(r rune) {
			mapping.printed(tokenStart, sourcePos+1, utf8.RuneLen(r), r == literal)
			printRune(r)
		},
		Execute: func(v byte) {
			switch v {
			case '\n':
				markOrigin()
				mapping.printed(sourcePos, sourcePos+1, 1, true)
				emit(sourcePos+1, true)
			case '\r':
				mapping.overwritten = true
				column = 0
			case '\b':
				mapping.overwritten = true
				column = max(0, column-1)
			default:
				mapping.printed(sourcePos, sourcePos+1, utf8.RuneLen(rune(v)), v == '\t')
				printRune(rune(v))
			}
		},
		HandleCsi: func(cmd ansi.Cmd, params ansi.Params) {
			if cmd != ansi.Cmd('K') {
				return
			}
			mapping.overwritten = true
			mode, _, _ := params.Param(0, 0)
			switch mode {
			case 0:
				extent = min(column, extent)
				blankPrefix = min(blankPrefix, extent)
			case 1:
				end := min(column+1, extent)
				if end == extent {
					generation++
				} else {
					for i := blankPrefix; i < end; i++ {
						cells[i] = cleanCell{}
					}
				}
				blankPrefix = max(blankPrefix, end)
			case 2:
				extent = 0
				generation++
				blankPrefix = 0
			}
		},
	})
	invalidRun := false
	for i := start; i < end; i++ {
		sourcePos = base + int64(i)
		v := at(i)
		if p.State() != parser.Utf8State {
			tokenStart, literal = sourcePos, -1
		}
		if p.State() == parser.GroundState {
			literal = rune(v)
			if v >= 0xa0 {
				var encoded [utf8.UTFMax]byte
				n := min(len(encoded), size-i)
				for j := range n {
					encoded[j] = at(i + j)
				}
				r, size := utf8.DecodeRune(encoded[:n])
				if r == utf8.RuneError && size == 1 {
					width := 0
					if !invalidRun {
						printRune('?')
						width = 1
					}
					mapping.printed(sourcePos, sourcePos+1, width, false)
					invalidRun = true
					continue
				}
				literal = r
			}
		}
		invalidRun = false
		p.Advance(v)
		if v == '\n' {
			physicalLine++
			rawLineStart = sourcePos + 1
		}
	}
	emit(base+int64(end), false)
	return presentation{text: out.String(), parts: parts, lines: lines}
}

// ReadView selects the same source range as Read, optionally cleaning its model
// presentation. Read itself remains the lossless/raw capture API.
func (b *Buffer) ReadView(cursor string, limit int, stripANSI bool) (Page, error) {
	b.pool.mu.Lock()
	defer b.pool.mu.Unlock()
	page, err := b.read(cursor, limit)
	if err != nil {
		return page, err
	}
	if !stripANSI {
		page.mapRaw()
		return page, nil
	}
	err = b.cleanPage(&page, page.Line)
	return page, err
}

func (b *Buffer) cleanPage(page *Page, physicalLine int64) error {
	start := int(page.Start - (b.total - int64(b.size)))
	view, err := b.cleanRange(start, start+len(page.Output), physicalLine)
	page.Output, page.Parts, page.Lines = view.text, view.parts, view.lines
	return err
}

// StripEnabled gives nullable tool options a clean-by-default interpretation.
func StripEnabled(value *bool) bool { return value == nil || *value }
