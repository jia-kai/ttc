package capture

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sort"
	"strconv"
	"sync"
	"unicode/utf8"

	"ttc/internal/prompts"
	"ttc/internal/runlog"
)

// FileIndexCharge budgets retained checkpoint storage in bytes per FileLog:
// two dense windows with bounded parsers and one sparse table. It excludes
// the FileLog itself and temporary read buffers.
const FileIndexCharge = 4 << 10

const (
	fileReadChunk         = 32 << 10
	fileCheckpoints       = 64
	fileSparseCheckpoints = 224
	fileSparseStride      = 16 * cleanCheckpointBytes
)

// FileLog tracks one append-only stream and lazily indexes trusted ANSI restart
// positions. Its zero value is ready to use and must not be copied after first use.
type FileLog struct {
	source        runlog.Source
	indexMu       sync.Mutex
	latest, older *fileIndex
}

type fileIndex struct {
	indexed int64
	lexer   *prefixLexer
	ground  []int64 // Consecutive trusted checkpoints in the current window.
	sparse  []int64 // Only the append frontier samples the full stream.
	stride  int64   // Minimum bytes between sparse checkpoints.
}

func newFileIndex(start int64) *fileIndex {
	ground := make([]int64, 1, fileCheckpoints)
	ground[0] = start
	return &fileIndex{indexed: start, lexer: newCleanParser(), ground: ground}
}

func (idx *fileIndex) sample() {
	if idx.indexed-idx.sparse[len(idx.sparse)-1] < idx.stride {
		return
	}
	if len(idx.sparse) == cap(idx.sparse) {
		// Keep zero and every other trusted restart. The new point is
		// already two strides past the last survivor.
		kept := len(idx.sparse) / 2
		for i := range kept {
			idx.sparse[i] = idx.sparse[2*i]
		}
		idx.sparse = idx.sparse[:kept]
		idx.stride *= 2
	}
	idx.sparse = append(idx.sparse, idx.indexed)
}

func checkpointBefore(points []int64, target int64) int64 {
	n := sort.Search(len(points), func(i int) bool { return points[i] > target })
	return points[n-1]
}

func (idx *fileIndex) advance(data []byte) {
	last := idx.ground[len(idx.ground)-1]
	for _, b := range data {
		idx.lexer.advance(b)
		idx.indexed++
		if idx.indexed-last >= cleanCheckpointBytes && idx.lexer.ground() {
			if len(idx.ground) == fileCheckpoints {
				// Evict in batches to amortize the copy.
				kept := copy(idx.ground, idx.ground[fileCheckpoints/2:])
				idx.ground = idx.ground[:kept]
			}
			idx.ground = append(idx.ground, idx.indexed)
			if idx.sparse != nil {
				idx.sample()
			}
			last = idx.indexed
		}
	}
}

// Source returns the stream identity shared by snapshots and external
// observers. Its validation is independent of ANSI checkpoint indexing.
func (log *FileLog) Source() *runlog.Source { return &log.source }

// Open opens the stream as a regular file, pinning its initial identity and
// rejecting replacement or shrinkage since the previous successful open. The
// caller owns the snapshot; appends after open are outside its EOF.
func (log *FileLog) Open(path string) (*FileSnapshot, error) {
	file, size, err := log.source.Open(path)
	if err != nil {
		return nil, err
	}
	return &FileSnapshot{file: file, size: size, log: log}, nil
}

// OpenFile opens a one-off snapshot without retaining identity or checkpoints
// between opens. Use FileLog.Open for repeated reads of the same stream.
func OpenFile(path string) (*FileSnapshot, error) { return new(FileLog).Open(path) }

// FileSnapshot is a descriptor and EOF for one append-only stream. It excludes
// future appends, even if the pathname is later replaced. Call Close after use.
type FileSnapshot struct {
	file *os.File
	size int64
	log  *FileLog
}

// Size is the observed EOF in raw bytes.
func (f *FileSnapshot) Size() int64 { return f.size }

// Close releases the snapshot's descriptor.
func (f *FileSnapshot) Close() error { return f.file.Close() }

// ReadAt reads raw bytes within the observed EOF. EOF before that boundary is
// unexpected, not a successful shorter snapshot.
func (f *FileSnapshot) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New(prompts.CaptureAbsoluteCursor)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= f.size {
		return 0, io.EOF
	}
	clipped := int64(len(p)) > f.size-off
	if clipped {
		p = p[:f.size-off]
	}
	n, err := f.file.ReadAt(p, off)
	if err == io.EOF && n < len(p) {
		return n, &os.PathError{Op: "read", Path: f.file.Name(), Err: io.ErrUnexpectedEOF}
	}
	if err == nil && clipped {
		err = io.EOF
	}
	return n, err
}

func (f *FileSnapshot) rangeBytes(ctx context.Context, start, end int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data := make([]byte, end-start)
	_, err := f.ReadAt(data, start)
	return data, err
}

// scanBack visits chunks newest first, stopping when visit reports a match.
func (f *FileSnapshot) scanBack(ctx context.Context, start, end int64, visit func(int64, []byte) bool) error {
	buf := make([]byte, min(fileReadChunk, end-start))
	for end > start {
		if err := ctx.Err(); err != nil {
			return err
		}
		off := max(start, end-int64(len(buf)))
		data := buf[:end-off]
		if _, err := f.ReadAt(data, off); err != nil {
			return err
		}
		if visit(off, data) {
			break
		}
		end = off
	}
	return nil
}

func (f *FileSnapshot) lineTailStart(ctx context.Context, lines int64) (int64, error) {
	if lines == 0 || f.size == 0 {
		return f.size, nil
	}
	var start int64
	err := f.scanBack(ctx, 0, f.size, func(off int64, data []byte) bool {
		if off+int64(len(data)) == f.size && data[len(data)-1] == '\n' {
			data = data[:len(data)-1]
		}
		for at := bytes.LastIndexByte(data, '\n'); at >= 0; at = bytes.LastIndexByte(data, '\n') {
			lines--
			if lines == 0 {
				start = off + int64(at) + 1
				return true
			}
			data = data[:at]
		}
		return false
	})
	return start, err
}

func (f *FileSnapshot) cursorStart(ctx context.Context, cursor string) (int64, error) {
	c, err := parseCursor(cursor)
	if err != nil {
		return 0, err
	}
	switch c.unit {
	case cursorTailBytes:
		return max(0, f.size-c.offset), nil
	case cursorTailLines:
		return f.lineTailStart(ctx, c.offset)
	default:
		if c.offset > f.size {
			return 0, errors.New(prompts.CaptureCursorBeyondOutput)
		}
		return c.offset, nil
	}
}

// ReadView pages bounded source bytes from an absolute or EOF-relative cursor.
// Raw pages seek directly (line tails search backward). Cleaned random seeks
// may first scan the unindexed prefix to find a trusted ANSI restart position;
// this scan uses constant scratch space and caches sparse checkpoints. Because
// callers address file pages by byte, Page.Line and Page.Lines are not set.
func (f *FileSnapshot) ReadView(ctx context.Context, cursor string, limit int, stripANSI bool) (Page, error) {
	if limit < 1 {
		return Page{}, errors.New(prompts.CapturePositiveReadLimit)
	}
	if err := ctx.Err(); err != nil {
		return Page{}, err
	}
	pos, err := f.cursorStart(ctx, cursor)
	if err != nil {
		return Page{}, err
	}
	// A UTF-8 boundary can move the starting offset forward by up to three
	// bytes, and recognizing characters at either edge needs context.
	const overlap = utf8.UTFMax - 1
	base := max(0, pos-overlap)
	hi := pos + min(f.size-pos, int64(limit))
	hi += min(f.size-hi, 2*overlap)
	data, err := f.rangeBytes(ctx, base, hi)
	if err != nil {
		return Page{}, err
	}
	at := func(i int) byte { return data[i] }
	start := byteBoundary(at, len(data), int(pos-base), true)
	end := byteBoundary(at, len(data), start+min(limit, len(data)-start), false)
	if start < len(data) && start == end {
		return Page{}, errors.New(prompts.CaptureUTF8ReadLimit)
	}
	page := Page{Start: base + int64(start), NextCursor: strconv.FormatInt(base+int64(end), 10), End: f.size}
	if !stripANSI || start == end {
		page.Output = string(data[start:end])
		page.mapRaw()
		return page, nil
	}
	return f.cleanPage(ctx, page, data, start, end)
}

// cleanPage reuses the selected source bytes and any UTF-8 boundary overlap.
func (f *FileSnapshot) cleanPage(ctx context.Context, page Page, data []byte, start, end int) (Page, error) {
	base := page.Start - int64(start)
	checkpoint, err := f.groundBefore(ctx, page.Start)
	if err != nil {
		return Page{}, err
	}
	p := newCleanParser()
	if checkpoint < base {
		prefix, err := f.rangeBytes(ctx, checkpoint, base)
		if err != nil {
			return Page{}, err
		}
		p.parse(prefix)
		checkpoint = base
	}
	p.parse(data[checkpoint-base : start])
	view := renderClean(p, func(i int) byte { return data[i] }, len(data), base, start, end, 0)
	page.Output, page.Parts = view.text, view.parts
	return page, nil
}

func (f *FileSnapshot) groundBefore(ctx context.Context, target int64) (int64, error) {
	log := f.log
	var idx *fileIndex
	var scratch []byte
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		log.indexMu.Lock()
		if idx == nil {
			if log.latest == nil {
				log.latest = newFileIndex(0)
				log.latest.sparse = make([]int64, 1, fileSparseCheckpoints)
				log.latest.stride = fileSparseStride
			}
			idx = log.latest
		}
		if target < idx.ground[0] {
			// Rebuild dense history from a sampled ground state, without
			// disturbing the append frontier or its stream-wide samples.
			start := checkpointBefore(log.latest.sparse, target)
			if log.older == nil || target < log.older.ground[0] || start > log.older.indexed {
				log.older = newFileIndex(start)
			}
			idx = log.older
		}
		if target <= idx.indexed {
			ground := checkpointBefore(idx.ground, target)
			log.indexMu.Unlock()
			if target-ground > MaxCleanReplayBytes {
				return 0, errCleanReplay
			}
			return ground, nil
		}
		// Release the lock between chunks so another page need not wait for
		// this entire seek, and cancellable calls can recheck their context.
		n := min(target-idx.indexed, fileReadChunk)
		if int64(len(scratch)) < n {
			scratch = make([]byte, n)
		}
		data := scratch[:n]
		if _, err := f.ReadAt(data, idx.indexed); err != nil {
			log.indexMu.Unlock()
			return 0, err
		}
		idx.advance(data)
		log.indexMu.Unlock()
	}
}

// TailView returns a compact preview from a bounded suffix. It trims trailing
// whitespace-only lines within that suffix; if the entire bounded suffix is
// blank it returns an empty preview. Clean presentation starts with a bounded
// lexical warm-up and is best-effort when the warm-up does not reach byte zero;
// use ReadView for exact ANSI context at a random offset. Zero lines selects
// by byte limit alone, without trimming whitespace-only lines.
func (f *FileSnapshot) TailView(ctx context.Context, lines, limit int, stripANSI bool) (string, error) {
	if lines < 0 || limit <= 0 || f.size == 0 {
		return "", nil
	}
	// Read enough to locate the last nonblank line and recover most ANSI
	// lexical state, but never scan the unbounded prefix for a preview.
	warmup := utf8.UTFMax - 1
	if stripANSI || lines > 0 {
		warmup = MaxCleanReplayBytes
	}
	data, err := f.tailWindow(ctx, limit, warmup)
	if err != nil {
		return "", err
	}
	end := len(data)
	if lines > 0 {
		last := len(bytes.TrimRight(data, " \t\r\v\f\n")) - 1
		if last < 0 {
			return "", nil
		}
		if n := bytes.IndexByte(data[last:], '\n'); n >= 0 {
			end = last + n + 1
		}
	}
	start := max(0, end-limit)
	if lines > 0 {
		start += tailLineStart(data[start:end], lines)
	}
	at := func(i int) byte { return data[i] }
	start = byteBoundary(at, len(data), start, true)
	return renderFileWindow(data, f.size-int64(len(data)), start, end, stripANSI).text, nil
}

func (f *FileSnapshot) tailWindow(ctx context.Context, limit, warmup int) ([]byte, error) {
	start := max(0, f.size-int64(limit))
	return f.rangeBytes(ctx, max(0, start-int64(warmup)), f.size)
}

// renderFileWindow starts the ANSI parser in ground state at the window's
// beginning and presents only the selected bytes. A tail window includes a
// bounded prefix for lexical replay; a head window starts at stream byte zero.
func renderFileWindow(data []byte, base int64, start, end int, stripANSI bool) presentation {
	if !stripANSI {
		return presentation{text: string(data[start:end])}
	}
	p := newCleanParser()
	p.parse(data[:start])
	return renderClean(p, func(i int) byte { return data[i] }, len(data), base, start, end, 0)
}

// SelectFileOutput selects bounded head and/or tail previews with one combined
// source-byte budget. Nil streams count as empty. Tail cleaning uses the same
// bounded lexical warm-up as TailView. A read error is reported in the affected
// Selection's CleaningError, even in raw mode.
func SelectFileOutput(ctx context.Context, stdout, stderr *FileSnapshot, options OutputOptions) (Selection, Selection) {
	options, err := options.Normalize()
	if err != nil {
		panic(err)
	}
	var stdoutSize, stderrSize int64
	if stdout != nil {
		stdoutSize = stdout.size
	}
	if stderr != nil {
		stderrSize = stderr.size
	}
	a, b := outputBudgets(stdoutSize, stderrSize, options.Bytes)
	strip := StripEnabled(options.StripANSI)
	return stdout.selectOutput(ctx, options.Mode, a, strip), stderr.selectOutput(ctx, options.Mode, b, strip)
}

func (f *FileSnapshot) selectOutput(ctx context.Context, mode string, limit int, stripANSI bool) (s Selection) {
	if f == nil {
		return s
	}
	s.TotalBytes = f.size
	defer func() {
		s.OmittedBytes = s.TotalBytes - int64(s.HeadBytes+s.TailBytes)
		if !stripANSI {
			s.finishRaw()
		}
	}()
	head, tail := outputSegments(mode, f.size, limit)
	const overlap = utf8.UTFMax - 1
	if head > 0 {
		data, err := f.rangeBytes(ctx, 0, min(f.size, int64(head+overlap)))
		if err != nil {
			s.CleaningError = err.Error()
			return s
		}
		s.HeadBytes = byteBoundary(func(i int) byte { return data[i] }, len(data), head, false)
		s.appendWindow(renderFileWindow(data, 0, 0, s.HeadBytes, stripANSI))
	}
	if tail > 0 {
		warmup := overlap
		if stripANSI {
			warmup = MaxCleanReplayBytes
		}
		data, err := f.tailWindow(ctx, tail, warmup)
		if err != nil {
			s.CleaningError = err.Error()
			return s
		}
		start := byteBoundary(func(i int) byte { return data[i] }, len(data), len(data)-tail, true)
		s.TailBytes = len(data) - start
		s.appendWindow(renderFileWindow(data, f.size-int64(len(data)), start, len(data), stripANSI))
	}
	return s
}

var _ io.ReaderAt = (*FileSnapshot)(nil)
