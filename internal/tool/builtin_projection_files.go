package tool

import "fmt"

func projectRead(p Projection) string {
	var text resultText
	text.section(p.FieldsText("path", "kind", "start_line", "next_offset", "truncated", "mime_type", "bytes", "width", "height", "entries"))
	text.fieldBlock(p, "content")
	if excerpts, ok := projectionField[[]lineExcerpt](p, "excerpts"); ok {
		text.section(fmt.Sprintf("excerpts: %d", len(excerpts)))
		for _, excerpt := range excerpts {
			fmt.Fprintf(&text, "\nstart_line: %d", excerpt.StartLine)
			if excerpt.NextOffset == nil {
				text.WriteString("\nnext_offset: null")
			} else {
				fmt.Fprintf(&text, "\nnext_offset: %d", *excerpt.NextOffset)
			}
			text.block("content", excerpt.Content)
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
		// Search results are sorted by path and line, so each file is contiguous.
		for i, match := range matches {
			if i == 0 || matches[i-1].Path != match.Path {
				text.section("path: ")
				text.quoted(match.Path)
			}
			// Byte framing keeps the payload literal, including leading and trailing whitespace.
			value := validProjectionUTF8(match.Text)
			fmt.Fprintf(&text, "\n%d:%d: ", match.Line, len(value))
			text.WriteString(value)
		}
	}
	return text.String()
}

func projectSkill(p Projection) string {
	var text resultText
	text.fieldBlock(p, "content")
	text.section(p.FieldsText("name", "source", "path"))
	return text.String()
}
