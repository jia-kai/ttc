package tool

import (
	"fmt"
	"unicode"
)

func projectRead(p Projection) string {
	var text resultText
	text.section(p.FieldsText("path", "kind", "start_line", "mime_type", "bytes", "width", "height", "duration_ms"))
	// Binary reads also carry truncated: false, but are not paginated.
	if p.Fields["next_offset"] != nil || p.Fields["excerpts"] != nil {
		text.pageMetadata(p)
	}
	if entries, ok := projectionField[[]map[string]string](p, "entries"); ok {
		text.section(fmt.Sprintf("entries: %d", len(entries)))
		for _, entry := range entries {
			fmt.Fprintf(&text, "\n%s ", entry["type"])
			text.quoted(entry["name"])
		}
	}
	text.fieldBlock(p, "content")
	if excerpts, ok := projectionField[[]lineExcerpt](p, "excerpts"); ok {
		text.section(fmt.Sprintf("excerpts: %d", len(excerpts)))
		for _, excerpt := range excerpts {
			fmt.Fprintf(&text, "\nstart_line: %d", excerpt.StartLine)
			if excerpt.NextOffset != nil {
				fmt.Fprintf(&text, "\nnext_offset: %d", *excerpt.NextOffset)
			}
			fmt.Fprintf(&text, "\nhas_more: %t", excerpt.NextOffset != nil)
			text.block("content", excerpt.Content)
		}
	}
	return text.String()
}

func projectGlob(p Projection) string {
	var text resultText
	text.section(p.FieldsText("root", "truncated"))
	if paths, ok := projectionField[[]string](p, "paths"); ok {
		text.section(fmt.Sprintf("paths: %d", len(paths)))
		for _, path := range paths {
			text.WriteByte('\n')
			text.quoted(path)
		}
	}
	return text.String()
}

func projectGrep(p Projection) string {
	var text resultText
	text.section(p.FieldsText("truncated"))
	if matches, ok := projectionField[[]searchMatch](p, "matches"); ok {
		text.section("path_base: workspace")
		fmt.Fprintf(&text, "\nmatches: %d", len(matches))
		for _, match := range matches {
			text.WriteByte('\n')
			if quoteGrepPath(match.Path) {
				text.quoted(match.Path)
			} else {
				text.WriteString(match.Path)
			}
			fmt.Fprintf(&text, ":%d:", match.Line)
			text.WriteString(validProjectionUTF8(match.Text))
		}
	}
	return text.String()
}

func quoteGrepPath(path string) bool {
	for _, r := range path {
		if r == ':' || r == '"' || r == '\\' || r == ' ' || !unicode.IsPrint(r) {
			return true
		}
	}
	return false
}

func projectSkill(p Projection) string {
	var text resultText
	text.fieldBlock(p, "content")
	text.section(p.FieldsText("name", "source", "path"))
	return text.String()
}
