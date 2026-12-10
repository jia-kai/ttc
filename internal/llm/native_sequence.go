package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"ttc/internal/prompts"
)

// NativeSequence owns an immutable JSON object containing a native item array.
// The array refers into the object's bytes, not a separately retained encoding.
// Providers are responsible for validating that prior items are compatible with
// the new request before passing a sequence to AppendNativeSequence.
type NativeSequence struct {
	body             []byte
	start, end       int // Half-open byte range excluding the array brackets.
	identity, parent *nativeSequenceIdentity
}

// Distinct allocations of zero-size values can have the same Go address.
type nativeSequenceIdentity struct{ _ byte }

// Extends reports whether the sequence was assembled directly from prior, or
// built fresh if prior is the zero value. A zero receiver never extends any
// sequence. The proof holds no reference to earlier bodies.
func (s NativeSequence) Extends(prior NativeSequence) bool {
	return s.identity != nil && s.parent == prior.identity
}

// AppendNativeSequence builds a JSON object from header (which must marshal as
// an object without field), then adds field as an array. It copies the exact
// items from prior (if nonzero) and invokes encode, if set, once to append suffix items.
// encode must call appendItem synchronously, return any error from it, and not
// retain it. JSON item bytes need only remain valid until appendItem returns.
// The result owns its bytes and doesn't retain prior or the suffix buffers.
func AppendNativeSequence(ctx context.Context, header any, field string, prior NativeSequence, encode func(appendItem func(json.RawMessage) error) error) (NativeSequence, error) {
	if err := ctx.Err(); err != nil {
		return NativeSequence{}, err
	}
	object, err := json.Marshal(header)
	if err != nil {
		return NativeSequence{}, err
	}
	if object[0] != '{' {
		return NativeSequence{}, errors.New(prompts.LLMNativeSequenceInvalidHeader)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(object, &fields); err != nil {
		return NativeSequence{}, err
	}
	if _, exists := fields[field]; exists {
		return NativeSequence{}, errors.New(prompts.LLMNativeSequenceDuplicateField)
	}
	key, err := json.Marshal(field)
	if err != nil {
		return NativeSequence{}, err
	}
	prefix := prior.body[prior.start:prior.end]
	body := object[:len(object)-1]
	if len(fields) > 0 {
		body = append(body, ',')
	}
	body = append(body, key...)
	body = append(body, ':', '[')
	start := len(body)
	items := body
	itemsStart := start
	if len(prefix) > 0 {
		// Stage the suffix so the final array can copy the (potentially large)
		// previous items exactly once, never through buffer reallocation.
		items, itemsStart = nil, 0
	}
	if encode != nil {
		err := encode(func(item json.RawMessage) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !json.Valid(item) {
				return errors.New(prompts.LLMNativeSequenceInvalidItem)
			}
			if len(items) > itemsStart {
				items = append(items, ',')
			}
			items = append(items, item...)
			return nil
		})
		if err != nil {
			return NativeSequence{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return NativeSequence{}, err
	}
	if len(prefix) > 0 {
		endCapacity := start + len(prefix) + len(items) + 2
		if len(items) > 0 {
			endCapacity++
		}
		joined := make([]byte, 0, endCapacity)
		joined = append(joined, body...)
		joined = append(joined, prefix...)
		if len(items) > 0 {
			joined = append(joined, ',')
			joined = append(joined, items...)
		}
		body = joined
	} else {
		body = items
	}
	end := len(body)
	body = append(body, ']', '}')
	if err := ctx.Err(); err != nil {
		return NativeSequence{}, err
	}
	return NativeSequence{body: body, start: start, end: end, identity: &nativeSequenceIdentity{}, parent: prior.identity}, nil
}

// Len reports the wire body length in bytes.
func (s NativeSequence) Len() int { return len(s.body) }

// Reader returns an independent reader of the exact wire bytes without copying
// the body. Hide bytes.Reader.WriteTo, which passes its backing slice to writers.
func (s NativeSequence) Reader() io.Reader { return &nativeSequenceReader{r: bytes.NewReader(s.body)} }

type nativeSequenceReader struct{ r *bytes.Reader }

func (r *nativeSequenceReader) Read(p []byte) (int, error) { return r.r.Read(p) }

// CloneBytes returns an owned copy of the wire bytes for consumers that need
// mutable access or a lifetime independent of the sequence.
func (s NativeSequence) CloneBytes() []byte { return bytes.Clone(s.body) }
