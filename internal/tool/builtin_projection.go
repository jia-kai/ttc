package tool

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// projectionField prefers the typed components of legacy map results. It falls
// back to an exact JSON token for results that have crossed a deferred boundary.
func projectionField[T any](p Projection, key string) (value T, present bool) {
	if fields, ok := p.Value.(map[string]any); ok {
		if value, ok := fields[key].(T); ok {
			return value, true
		}
	}
	raw := p.Fields[key]
	if len(raw) == 0 || string(raw) == "null" {
		return value, false
	}
	err := json.Unmarshal(raw, &value)
	return value, err == nil
}

// resultText separates bounded tool metadata from literal payloads. The byte
// count frames the original data, including empty payloads and trailing lines;
// no delimiter needs to be escaped or reserved in the payload itself.
type resultText struct{ strings.Builder }

func (t *resultText) section(text string) {
	if text == "" {
		return
	}
	t.separator()
	t.WriteString(text)
}

func (t *resultText) separator() {
	if t.Len() != 0 {
		t.WriteByte('\n')
	}
}

func (t *resultText) block(label, value string) {
	// Match json.Marshal's replacement of an invalid byte with U+FFFD while
	// leaving valid input alone, including terminal control bytes when requested.
	value = validProjectionUTF8(value)
	t.separator()
	fmt.Fprintf(t, "%s (%d bytes):\n", label, len(value))
	t.WriteString(value)
}

func (t *resultText) fieldBlock(p Projection, key string) {
	if value, ok := projectionField[string](p, key); ok {
		t.block(key, value)
	}
}

func (t *resultText) quoted(value string) {
	t.WriteString(strconv.Quote(validProjectionUTF8(value)))
}

func validProjectionUTF8(s string) string {
	// A rune iteration turns each invalid byte into one replacement rune,
	// unlike strings.ToValidUTF8, which collapses adjacent invalid bytes.
	if utf8.ValidString(s) {
		return s
	}
	return string([]rune(s))
}
