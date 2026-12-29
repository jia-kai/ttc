package tool

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"sort"
	"strings"
	"syscall"
	"ttc/internal/prompts"
	"unicode/utf8"

	"ttc/internal/binaryinput"
	"ttc/internal/llm"
	"ttc/internal/workspace"
)

type readArgs struct {
	Path   string     `json:"path"`
	Offset *int       `json:"offset,omitempty"`
	Limit  *int       `json:"limit,omitempty"`
	Lines  []lineSpec `json:"lines,omitempty"`
}
type writeArgs struct {
	Path    string  `json:"path"`
	Content *string `json:"content"`
}
type editArgs struct {
	Path string  `json:"path"`
	Old  string  `json:"old_text"`
	New  *string `json:"new_text"`
	All  bool    `json:"replace_all,omitempty"`
}

// unchangedEdit aborts a verified no-op before the workspace records a mutation.
// It is consumed locally and never exposed as a tool failure.
type unchangedEdit struct{}

func (unchangedEdit) Error() string { return "" }

type globArgs struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path,omitempty"`
	Hidden  bool   `json:"hidden,omitempty"`
	Limit   *int   `json:"limit,omitempty"`
}
type grepArgs struct {
	Pattern       string `json:"pattern"`
	Path          string `json:"path,omitempty"`
	Include       string `json:"include,omitempty"`
	Literal       bool   `json:"literal,omitempty"`
	CaseSensitive *bool  `json:"case_sensitive,omitempty"`
	Limit         *int   `json:"limit,omitempty"`
}

func intDefault(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}
func validText(s string) error {
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return Fail("unsupported_content", prompts.ToolExpectedUTF8)
	}
	return nil
}

// AddFiles registers read/search tools and serialized file mutations.
func AddFiles(r *Registry, w *workspace.Manager) {
	Register(r, "read", prompts.ToolDescription("read"), map[string]any{"path": Property("string"), "offset": IntegerRange(1, math.MaxInt), "limit": IntegerRange(1, maxReadLines), "lines": lineSpecsSchema()}, []string{"path"}, func(a readArgs) error {
		if err := Required("path", a.Path); err != nil {
			return err
		}
		_, err := a.lineSpans()
		return err
	}, func(ctx context.Context, x Execution, a readArgs) (any, error) {
		path := w.Path(a.Path)
		spans, err := a.lineSpans()
		if err != nil {
			return nil, err
		}
		offset, limit := intDefault(a.Offset, 1), intDefault(a.Limit, defaultReadLines)
		var value any
		err = w.ObserveRead(ctx, x.Actor, path, func() (string, error) {
			page, checksum, err := readPageSnapshot(ctx, path, offset, limit, spans, x.BinaryFiles)
			if err != nil {
				return "", err
			}
			binary, ok := page.(*binaryinput.Result)
			if !ok {
				value = page
				return checksum, nil
			}
			if offset != 1 || limit != defaultReadLines {
				return "", Fail("invalid_input", prompts.ToolBinaryPagination)
			}
			file, err := binary.Store(ctx, path)
			if err != nil {
				return "", err
			}
			metadata := map[string]any{"kind": binary.Kind, "path": path, "sha256": file.SHA256, "mime_type": file.MIMEType, "bytes": file.Bytes, "truncated": false}
			switch binary.Kind {
			case llm.BinaryKindImage:
				metadata["width"], metadata["height"] = binary.Width, binary.Height
			case llm.BinaryKindAudio:
				metadata["duration_ms"] = file.DurationMS
			}
			value = Output{
				Value: metadata,
				Files: []llm.BinaryFile{file},
			}
			return file.SHA256, nil
		})
		return value, err
	})
	r.SetProjector("read", projectRead)
	Register(r, "write", prompts.ToolDescription("write"), map[string]any{"path": Property("string"), "content": Property("string")}, []string{"path", "content"}, func(a writeArgs) error {
		if e := Required("path", a.Path); e != nil {
			return e
		}
		if a.Content == nil {
			return errors.New(prompts.ToolContentRequired)
		}
		return validText(*a.Content)
	}, func(ctx context.Context, x Execution, a writeArgs) (any, error) {
		res, e := w.Apply(ctx, x.SessionID, x.CallID, []workspace.Mutation{{Actor: x.Actor, FullWrite: true, Path: a.Path, Data: []byte(*a.Content)}})
		value := map[string]any{"path": w.Path(a.Path), "bytes": len(*a.Content)}
		if len(res.Changes) != 0 {
			value["created"] = !res.Changes[0].Before.Exists
		}
		return mutationResult(ctx, w.Store.CAS(), value, res, e, false)
	})
	r.SetProjector("write", func(p Projection) string { return p.FieldsText("path", "bytes", "created") })
	Register(r, "edit", prompts.ToolDescription("edit"), map[string]any{"path": Property("string"), "old_text": Property("string"), "new_text": Property("string"), "replace_all": Property("boolean")}, []string{"path", "old_text", "new_text"}, func(a editArgs) error {
		if e := Required("path", a.Path); e != nil {
			return e
		}
		if a.Old == "" || a.New == nil {
			return errors.New(prompts.ToolEditTextRequired)
		}
		if e := validText(a.Old); e != nil {
			return e
		}
		return validText(*a.New)
	}, func(ctx context.Context, x Execution, a editArgs) (any, error) {
		count := 0
		unchanged := unchangedEdit{}
		res, e := w.Apply(ctx, x.SessionID, x.CallID, []workspace.Mutation{{Actor: x.Actor, Path: a.Path, MustExist: true, Transform: func(b []byte) ([]byte, error) {
			if e := validText(string(b)); e != nil {
				return nil, e
			}
			count = strings.Count(string(b), a.Old)
			if count == 0 {
				return nil, Fail("ambiguous_match", prompts.ToolEditNoMatch)
			}
			if !a.All && count != 1 {
				return nil, Fail("ambiguous_match", fmt.Sprintf(prompts.ToolEditMultipleMatches, count))
			}
			if a.Old == *a.New {
				// Abort the queued mutation after match validation, before Apply
				// snapshots or rewrites the unchanged file.
				return nil, unchanged
			}
			// Matched old text cannot exceed the original file. Divide the
			// remaining allowance so repeated replacements cannot overflow an
			// integer or allocate an oversized result before Apply rejects it.
			remaining := len(b) - count*len(a.Old)
			if remaining > workspace.MaxFileBytes || len(*a.New) > (workspace.MaxFileBytes-remaining)/count {
				return nil, Fail("file_too_large", prompts.ToolReplacementTooLarge)
			}
			return []byte(strings.ReplaceAll(string(b), a.Old, *a.New)), nil
		}}})
		if errors.Is(e, unchanged) {
			e = nil
		}
		value := map[string]any{"path": w.Path(a.Path), "replacements": count}
		if e == nil && a.Old == *a.New {
			value["replacements"], value["unchanged"] = 0, true
		}
		return mutationResult(ctx, w.Store.CAS(), value, res, e, false)
	})
	r.SetProjector("edit", func(p Projection) string { return p.FieldsText("path", "replacements", "unchanged") })
	addSearch(r, w)
	addPatch(r, w)
}
func readPage(ctx context.Context, path string, offset, limit int, types []llm.BinaryFileType) (any, error) {
	page, _, err := readPageSnapshot(ctx, path, offset, limit, nil, types)
	return page, err
}

func readPageSnapshot(ctx context.Context, path string, offset, limit int, spans []lineSpan, types []llm.BinaryFileType) (any, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	// Decide the file kind from the opened descriptor: a build or shell can
	// replace the path between stat and open, including with a blocking FIFO.
	f, e := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if e != nil {
		return nil, "", e
	}
	defer f.Close()
	stop := context.AfterFunc(ctx, func() { _ = f.Close() })
	defer stop()
	h := sha256.New()
	page, err := readOpenedPageStream(ctx, f, path, offset, limit, spans, types, h)
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if err != nil {
		return nil, "", err
	}
	if directory, ok := page.(map[string]any); ok && directory["kind"] == "directory" {
		return page, "", nil
	}
	return page, hex.EncodeToString(h.Sum(nil)), nil
}

// readOpenedPage consumes the caller-owned descriptor, never reopening path.
func readOpenedPage(ctx context.Context, f *os.File, path string, offset, limit int, types []llm.BinaryFileType) (any, error) {
	return readOpenedPageStream(ctx, f, path, offset, limit, nil, types, nil)
}

func readOpenedPageStream(ctx context.Context, f *os.File, path string, offset, limit int, spans []lineSpan, types []llm.BinaryFileType, fingerprint io.Writer) (result any, err error) {
	st, e := f.Stat()
	if e != nil {
		return nil, e
	}
	if st.IsDir() {
		if spans != nil {
			return nil, Fail("invalid_input", prompts.ToolReadLinesTextOnly)
		}
		entries, e := readDirectoryEntries(ctx, f)
		if e != nil {
			return nil, e
		}
		out := []map[string]string{}
		start := offset - 1
		if start > len(entries) {
			start = len(entries)
		}
		end := start + limit
		if end > len(entries) {
			end = len(entries)
		}
		for _, d := range entries[start:end] {
			kind := "other"
			if d.Type()&fs.ModeSymlink != 0 {
				kind = "symlink"
			} else if d.IsDir() {
				kind = "directory"
			} else if d.Type().IsRegular() {
				kind = "file"
			}
			out = append(out, map[string]string{"name": d.Name(), "type": kind})
		}
		var next any
		if end < len(entries) {
			next = end + 1
		}
		return map[string]any{"kind": "directory", "path": path, "entries": out, "next_offset": next, "truncated": next != nil}, nil
	}
	if !st.Mode().IsRegular() {
		return nil, Fail("unsupported_content", prompts.ToolNotRegularFile)
	}
	var stream io.Reader = f
	if fingerprint != nil {
		stream = io.TeeReader(f, fingerprint)
	}
	reader := bufio.NewReader(stream)
	if fingerprint != nil {
		// Hash the exact stream supplying the page, including the unread suffix.
		// Streaming bounds memory for large paginated files. Managed mutations
		// replace paths atomically, leaving this descriptor on its original bytes.
		defer func() {
			if err == nil {
				_, err = io.Copy(io.Discard, reader)
			}
		}()
	}
	if spans != nil {
		isBinary, err := binaryinput.IsBinary(ctx, reader, path, types)
		if err != nil {
			return nil, err
		}
		if isBinary {
			return nil, Fail("invalid_input", prompts.ToolReadLinesTextOnly)
		}
		return readTextSpans(ctx, reader, path, spans)
	}
	binary, err := binaryinput.Read(ctx, reader, path, st.Size(), types)
	if err != nil {
		var inputError *binaryinput.Error
		if errors.As(err, &inputError) {
			return nil, Fail(inputError.Code, inputError.Message)
		}
		return nil, err
	}
	if binary != nil {
		return binary, nil
	}
	var content strings.Builder
	line := 1
	count := 0
	var next any
	for {
		if e = ctx.Err(); e != nil {
			return nil, e
		}
		if count >= limit {
			if _, e := reader.Peek(1); e == io.EOF {
				break
			} else if e != nil {
				return nil, e
			}
			next = line
			break
		}
		part, e := boundedLine(reader)
		if e != nil && e != io.EOF {
			var failure *Error
			if count > 0 && errors.As(e, &failure) && failure.Code == "line_too_long" {
				next = line
				break
			}
			return nil, e
		}
		if e != nil && len(part) == 0 {
			break
		}
		if line >= offset {
			if content.Len()+len(part) > maxReadBytes {
				next = line
				break
			}
		}
		if err := validText(part); err != nil {
			return nil, Fail("unsupported_content", prompts.ToolUnrecognizedBinary)
		}
		if line >= offset {
			content.WriteString(part)
			count++
		}
		line++
		if e != nil {
			break
		}
	}
	return map[string]any{"kind": "file", "path": path, "content": content.String(), "start_line": offset, "next_offset": next, "truncated": next != nil}, nil
}

const directoryEntryLimit = 10000

// readDirectoryEntries preserves sorted pagination without unbounded directory
// allocation. Larger directories should be narrowed with ripgrep-backed glob.
func readDirectoryEntries(ctx context.Context, f *os.File) ([]fs.DirEntry, error) {
	var entries []fs.DirEntry
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch, err := f.ReadDir(256)
		if len(entries)+len(batch) > directoryEntryLimit {
			return nil, Fail("directory_too_large", prompts.ToolDirectoryTooLarge)
		}
		entries = append(entries, batch...)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, ctx.Err()
}

// DecodeResult is a convenience for callers that inspect common result envelopes.
func DecodeResult(b []byte) (map[string]json.RawMessage, error) {
	var r map[string]json.RawMessage
	e := json.Unmarshal(b, &r)
	return r, e
}

func boundedLine(reader *bufio.Reader) (string, error) {
	var b strings.Builder
	for {
		chunk, e := reader.ReadSlice('\n')
		if b.Len()+len(chunk) > maxReadBytes {
			return "", Fail("line_too_long", prompts.ToolLineTooLong)
		}
		b.Write(chunk)
		if e == bufio.ErrBufferFull {
			continue
		}
		return b.String(), e
	}
}
