package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"time"
	"unicode/utf8"

	"ttc/internal/history"
	"ttc/internal/prompts"
	"ttc/internal/workspace"
)

const (
	childDiffPathLimit     = 128
	childDiffPathBytes     = 16 << 10
	childDiffSegmentLimit  = 64
	childDiffStatSegments  = 256
	childDiffTotalBytes    = 24 << 10
	childDiffSegmentBytes  = 8 << 10
	childDiffSnapshotBytes = 512 << 10 // Per endpoint, before invoking diff.
	childDiffJSONBytes     = 56 << 10  // Includes JSON escaping, leaves headroom for the registry envelope.
)

type childDiffResult struct {
	ChildID          string          `json:"child_id"`
	TurnID           string          `json:"child_turn_id"`
	Scope            string          `json:"scope"`
	TrackedFileCount int             `json:"tracked_file_count"`
	SummaryOnly      bool            `json:"summary_only"`
	Paths            []childDiffPath `json:"paths"`
	PathsTruncated   bool            `json:"paths_truncated,omitempty"`
}

type childDiffPath struct {
	Path              string             `json:"path"`
	ChangeTypes       []string           `json:"change_types"`
	Insertions        *int               `json:"insertions,omitempty"`
	Deletions         *int               `json:"deletions,omitempty"`
	Segments          []childDiffSegment `json:"segments,omitempty"`
	SegmentsTruncated bool               `json:"segments_truncated,omitempty"`
}

type childDiffSegment struct {
	ChangeTypes []string `json:"change_types"`
	Diff        string   `json:"diff,omitempty"`
	Status      string   `json:"diff_status"`
}

// AddChildDiff registers read-only inspection of the main actor's finished
// coding-child assignments. Access never depends on a live job or child handle.
func AddChildDiff(r *Registry, store *history.Store) {
	type args struct {
		ChildID     string `json:"child_id"`
		TurnID      string `json:"child_turn_id,omitempty"`
		SummaryOnly *bool  `json:"summary_only,omitempty"`
	}
	Register(r, "child_diff", prompts.ToolDescription("child_diff"), map[string]any{
		"child_id": Property("string"), "child_turn_id": Property("string"),
		"summary_only": map[string]any{"type": "boolean", "default": true},
	}, []string{"child_id"}, func(a args) error { return Required("child_id", a.ChildID) }, func(ctx context.Context, x Execution, a args) (any, error) {
		summary := a.SummaryOnly == nil || *a.SummaryOnly
		value, err := describeChildChanges(ctx, store, x.SessionID, a.ChildID, a.TurnID, summary)
		if errors.Is(err, history.ErrChildAssignmentNotFound) {
			return nil, Fail("not_found", prompts.ChildDiffNotFound)
		}
		return value, err
	})
	r.SetProjector("child_diff", projectChildDiff)
}

type fileChangeTypes uint8

const (
	fileAdded fileChangeTypes = 1 << iota
	fileModified
	fileDeleted
	fileModeChanged
	fileUnchanged
)

func (types fileChangeTypes) labels() []string {
	labels := []string{}
	for i, label := range []string{"added", "modified", "deleted", "mode_changed", "unchanged"} {
		if types&(1<<i) != 0 {
			labels = append(labels, label)
		}
	}
	return labels
}

func changeTypes(change workspace.PathChange) fileChangeTypes {
	before, after := change.Before, change.After
	switch {
	case !before.Exists && after.Exists:
		return fileAdded
	case before.Exists && !after.Exists:
		return fileDeleted
	case before.Exists && after.Exists:
		var types fileChangeTypes
		if before.Hash != after.Hash {
			types |= fileModified
		}
		if before.Mode != after.Mode {
			types |= fileModeChanged
		}
		if types != 0 {
			return types
		}
	}
	return fileUnchanged
}

type attributedSegment struct {
	before, after workspace.State
	types         fileChangeTypes
}

type attributedPath struct {
	types    fileChangeTypes
	segments []attributedSegment
	// A foreign same-path write always ends a segment, even if its result
	// happens to restore exactly the bytes left by this assignment.
	boundary  bool
	truncated bool
}

// childDiffPaths counts every owned path, but only retains review state for
// the sorted prefix that could fit in the result. Once a path falls outside
// that prefix, the cutoff can only move earlier.
type childDiffPaths struct {
	owned map[string]*attributedPath // A nil value denotes a path outside the prefix.
	keys  []string
}

func (p *childDiffPaths) own(key string) *attributedPath {
	if entry, seen := p.owned[key]; seen {
		return entry
	}
	if len(p.keys) == childDiffPathLimit {
		last := p.keys[len(p.keys)-1]
		if key > last {
			p.owned[key] = nil
			return nil
		}
		p.owned[last] = nil
		p.keys = p.keys[:len(p.keys)-1]
	}
	i, _ := slices.BinarySearch(p.keys, key)
	p.keys = slices.Insert(p.keys, i, key)
	entry := &attributedPath{}
	p.owned[key] = entry
	return entry
}

func sameSnapshot(a, b workspace.State) bool {
	return a.Exists == b.Exists && (!a.Exists || a.Hash != "" && a.Hash == b.Hash && a.Mode == b.Mode)
}

func (path *attributedPath) add(change workspace.PathChange) {
	types := changeTypes(change)
	path.types |= types
	if path.truncated {
		return
	}
	if last := len(path.segments) - 1; last >= 0 && !path.boundary && sameSnapshot(path.segments[last].after, change.Before) {
		path.segments[last].after = change.After
		path.segments[last].types |= types
		return
	}
	if len(path.segments) == childDiffSegmentLimit {
		path.truncated = true
		return
	}
	path.boundary = false
	path.segments = append(path.segments, attributedSegment{before: change.Before, after: change.After, types: types})
}

func describeChildChanges(ctx context.Context, store *history.Store, session, child, turn string, summaryOnly bool) (childDiffResult, error) {
	value := childDiffResult{ChildID: child, Scope: "ttc_tracked", SummaryOnly: summaryOnly, Paths: []childDiffPath{}}
	paths := childDiffPaths{owned: make(map[string]*attributedPath)}
	resolved, err := store.ReadChildChanges(ctx, session, child, turn, func(owned bool, raw json.RawMessage) error {
		var changes []workspace.PathChange
		if err := json.Unmarshal(raw, &changes); err != nil {
			return err
		}
		for _, change := range changes {
			if !change.Applied {
				continue
			}
			if !owned {
				if path := paths.owned[change.Path]; path != nil {
					path.boundary = true
				}
				continue
			}
			if path := paths.own(change.Path); path != nil {
				path.add(change)
			}
		}
		return nil
	})
	value.TurnID = resolved
	if err != nil {
		return value, err
	}
	value.TrackedFileCount = len(paths.owned)
	// Reserve space for summary metadata and omission markers before spending
	// any budget on previews. A raw-byte limit is insufficient: JSON can
	// expand a character to a six-byte sequence (e.g. NUL or '<').
	value.PathsTruncated = true
	jsonLeft, pathBytes := childDiffJSONBytes-childDiffJSONSize(value), childDiffPathBytes
	for _, key := range paths.keys {
		if len(key) > pathBytes {
			break
		}
		entry := paths.owned[key]
		path := childDiffPath{Path: key, ChangeTypes: entry.types.labels(), SegmentsTruncated: !summaryOnly && len(entry.segments) > 0}
		encoded := childDiffJSONSize(path) + 1 // Array separator (reserve even for the first).
		if encoded > jsonLeft {
			break
		}
		jsonLeft -= encoded
		pathBytes -= len(key)
		value.Paths = append(value.Paths, path)
	}
	value.PathsTruncated = len(value.Paths) < value.TrackedFileCount
	previewCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if summaryOnly {
		segmentsLeft := childDiffStatSegments
		for i, path := range value.Paths {
			if previewCtx.Err() != nil || segmentsLeft == 0 {
				break
			}
			counts, ok := paths.owned[path.Path].countLines(previewCtx, &segmentsLeft)
			if !ok {
				continue
			}
			originalSize := childDiffJSONSize(path)
			path.Insertions, path.Deletions = &counts.insertions, &counts.deletions
			if extra := childDiffJSONSize(path) - originalSize; extra <= jsonLeft {
				jsonLeft -= extra
				value.Paths[i] = path
			}
		}
		return value, ctx.Err()
	}

	bytesLeft, segmentsLeft := childDiffTotalBytes, childDiffSegmentLimit
	for i := range value.Paths {
		path := &value.Paths[i]
		entry := paths.owned[path.Path]
		for _, segment := range entry.segments[:min(len(entry.segments), segmentsLeft)] {
			preview := childDiffSegment{ChangeTypes: segment.types.labels()}
			preview.Diff, preview.Status = renderChildDiff(previewCtx, path.Path, segment, &bytesLeft)
			separator := 1
			if len(path.Segments) == 0 {
				separator = len(`,"segments":[]`)
			}
			encoded := preview.fitJSON(jsonLeft - separator)
			if encoded == 0 {
				break
			}
			jsonLeft -= encoded + separator
			path.Segments = append(path.Segments, preview)
			segmentsLeft--
		}
		path.SegmentsTruncated = entry.truncated || len(path.Segments) < len(entry.segments)
	}
	return value, ctx.Err()
}

type lineCounts struct {
	insertions, deletions int
}

func (c *lineCounts) Write(p []byte) (int, error) {
	c.insertions += bytes.Count(p, []byte{'+'})
	c.deletions += bytes.Count(p, []byte{'-'})
	return len(p), nil
}

func (path *attributedPath) countLines(ctx context.Context, segmentsLeft *int) (lineCounts, bool) {
	var counts lineCounts
	if path.truncated || len(path.segments) > *segmentsLeft {
		return counts, false
	}
	for _, segment := range path.segments {
		*segmentsLeft -= 1
		// Diff emits one marker per changed line and no original text. This
		// also counts incomplete final lines without parsing patch headers.
		switch runChildDiff(ctx, segment, &counts, "--old-line-format=-", "--new-line-format=+", "--unchanged-line-format=") {
		case "available", "no_text_changes":
		default:
			return lineCounts{}, false // Never report partial counts for a path.
		}
	}
	return counts, true
}

func childDiffJSONSize(value any) int {
	// The supported values contain only strings, booleans, integers and slices.
	encoded, _ := json.Marshal(value)
	return len(encoded)
}

// fitJSON clips a preview to the remaining serialized-byte budget. Zero means
// even its metadata cannot fit and the caller must omit the whole segment.
func (s *childDiffSegment) fitJSON(budget int) int {
	if size := childDiffJSONSize(s); size <= budget {
		return size
	}
	if s.Diff == "" {
		return 0
	}
	text := s.Diff
	s.Diff = ""
	s.Status = "truncated"
	if childDiffJSONSize(s) > budget {
		return 0
	}
	prefix := func(n int) string {
		for n < len(text) && !utf8.RuneStart(text[n]) {
			n--
		}
		return text[:n]
	}
	tooLong := sort.Search(len(text)+1, func(n int) bool {
		s.Diff = prefix(n)
		return childDiffJSONSize(s) > budget
	})
	s.Diff = prefix(tooLong - 1)
	return childDiffJSONSize(s)
}

func renderChildDiff(ctx context.Context, path string, segment attributedSegment, bytesLeft *int) (string, string) {
	if *bytesLeft == 0 && !sameSnapshot(segment.before, segment.after) {
		return "", "budget_exhausted"
	}
	left, right := strconv.Quote(path), strconv.Quote(path)
	if !segment.before.Exists {
		left = "/dev/null"
	}
	if !segment.after.Exists {
		right = "/dev/null"
	}
	remaining := min(*bytesLeft, childDiffSegmentBytes)
	budget := remaining
	output := &diffCapture{remaining: &remaining}
	status := runChildDiff(ctx, segment, output, "-U0", "--label", left, "--label", right)
	if status != "available" {
		return "", status
	}
	*bytesLeft -= budget - remaining
	diff := output.buffer.Bytes()
	if output.truncated {
		// Only the last rune can have been cut by the capture boundary.
		for len(diff) > 0 && !utf8.Valid(diff) {
			diff = diff[:len(diff)-1]
		}
		return string(diff), "truncated"
	}
	return string(diff), status
}

func runChildDiff(ctx context.Context, segment attributedSegment, output io.Writer, options ...string) string {
	if sameSnapshot(segment.before, segment.after) {
		return "no_text_changes"
	}
	if ctx.Err() != nil {
		return "budget_exhausted"
	}
	before, err := workspace.ReadSnapshot(segment.before, childDiffSnapshotBytes)
	if err != nil {
		return childDiffSnapshotStatus(err)
	}
	after, err := workspace.ReadSnapshot(segment.after, childDiffSnapshotBytes)
	if err != nil {
		return childDiffSnapshotStatus(err)
	}
	if bytes.Contains(before, []byte{0}) || bytes.Contains(after, []byte{0}) || !utf8.Valid(before) || !utf8.Valid(after) {
		return "binary"
	}
	if bytes.Equal(before, after) {
		return "no_text_changes"
	}

	// Pass the exact verified bytes to diff, not the mutable workspace path
	// or a reopened snapshot filename. Standard input is the before endpoint.
	file, err := os.CreateTemp("", "ttc-child-diff-*")
	if err != nil {
		return "unavailable"
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(after)
	if closeErr := file.Close(); writeErr != nil || closeErr != nil {
		return "unavailable"
	}
	cmd := exec.CommandContext(ctx, "diff", append(options, "--", "-", file.Name())...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdin, cmd.Stdout = bytes.NewReader(before), output
	cmd.WaitDelay = 100 * time.Millisecond
	var exit *exec.ExitError
	if err := cmd.Run(); err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) {
		if ctx.Err() != nil {
			return "budget_exhausted"
		}
		return "unavailable"
	}
	return "available"
}

func childDiffSnapshotStatus(err error) string {
	if errors.Is(err, workspace.ErrFileTooLarge) {
		return "snapshot_too_large"
	}
	return "unavailable"
}
