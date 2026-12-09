package tool

import (
	"fmt"
	"strings"
)

func projectWebFetch(p Projection) string {
	var text resultText
	text.section(p.FieldsText("document_id", "url", "format", "offset", "cursor_unit", "next_offset", "truncated", "untrusted"))
	text.fieldBlock(p, "content")
	if matches, ok := projectionField[[]webMatch](p, "matches"); ok {
		text.section(fmt.Sprintf("matches: %d", len(matches)))
		for _, match := range matches {
			fmt.Fprintf(&text, "\nline: %d", match.Line)
			if match.Truncated {
				text.WriteString("  truncated: true")
			}
			text.block("content", match.Content)
		}
	}
	return text.String()
}

func projectWebSearch(p Projection) string {
	var text resultText
	text.section(p.FieldsText("document_id", "format", "offset", "cursor_unit", "next_offset", "truncated", "untrusted", "backend"))
	text.fieldBlock(p, "content")
	return text.String()
}

func projectLSP(p Projection) string {
	var text resultText
	text.section(p.FieldsText("kind", "next_offset", "truncated", "locations", "symbols"))
	if string(p.Fields["markdown"]) == "null" {
		text.section("markdown: null")
	} else {
		text.fieldBlock(p, "markdown")
	}
	return text.String()
}

func projectChildDiff(p Projection) string {
	var text resultText
	text.section(p.FieldsText("child_id", "child_turn_id", "scope", "tracked_file_count", "summary_only", "paths_truncated"))
	var result childDiffResult
	if typed, ok := p.Value.(childDiffResult); ok {
		result = typed
	} else {
		result.Paths, _ = projectionField[[]childDiffPath](p, "paths")
	}
	if result.Paths != nil {
		text.section(fmt.Sprintf("paths: %d", len(result.Paths)))
	}
	for _, path := range result.Paths {
		text.section("path: ")
		text.quoted(path.Path)
		text.WriteString("  change_types: " + strings.Join(path.ChangeTypes, ","))
		if path.Insertions != nil {
			fmt.Fprintf(&text, "  insertions: %d", *path.Insertions)
		}
		if path.Deletions != nil {
			fmt.Fprintf(&text, "  deletions: %d", *path.Deletions)
		}
		if path.SegmentsTruncated {
			text.WriteString("  segments_truncated: true")
		}
		if len(path.Segments) != 0 {
			fmt.Fprintf(&text, "\nsegments: %d", len(path.Segments))
		}
		for _, segment := range path.Segments {
			fmt.Fprintf(&text, "\nchange_types: %s  diff_status: %s", strings.Join(segment.ChangeTypes, ","), segment.Status)
			if segment.Diff != "" {
				text.block("diff", segment.Diff)
			}
		}
	}
	return text.String()
}
