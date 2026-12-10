package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
)

func TestAppendNativeSequencePreservesWireItems(t *testing.T) {
	ctx := context.Background()
	item := json.RawMessage(`{ "data" : "frozen []{}" }`)
	prior, err := AppendNativeSequence(ctx, map[string]bool{"tools": true}, "items", NativeSequence{}, func(appendItem func(json.RawMessage) error) error {
		return appendItem(item)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !prior.Extends(NativeSequence{}) {
		t.Fatal("fresh body did not report fresh construction")
	}
	item[0] = 'X'
	const first = `{"tools":true,"items":[{ "data" : "frozen []{}" }]}`
	if got := prior.CloneBytes(); string(got) != first {
		t.Fatalf("native prefix changed: %s", got)
	}
	branch, err := AppendNativeSequence(ctx, map[string]bool{"tools": false}, "items", prior, func(appendItem func(json.RawMessage) error) error {
		return appendItem(json.RawMessage(`{"tail":true}`))
	})
	if err != nil {
		t.Fatal(err)
	}
	if !branch.Extends(prior) || branch.Extends(NativeSequence{}) || branch.Extends(branch) {
		t.Fatal("wrong direct lineage")
	}
	unrelated, err := AppendNativeSequence(ctx, map[string]bool{"tools": true}, "items", NativeSequence{}, func(appendItem func(json.RawMessage) error) error {
		return appendItem(json.RawMessage(`{ "data" : "frozen []{}" }`))
	})
	if err != nil || branch.Extends(unrelated) {
		t.Fatalf("equal bytes falsely proved lineage: %v", err)
	}
	descendant, err := AppendNativeSequence(ctx, struct{}{}, "items", branch, nil)
	if err != nil || !descendant.Extends(branch) || descendant.Extends(prior) {
		t.Fatalf("lineage was not limited to a direct append: %v", err)
	}
	consumed, err := io.ReadAll(branch.Reader())
	if want := `{"tools":false,"items":[{ "data" : "frozen []{}" },{"tail":true}]}`; err != nil || string(consumed) != want {
		t.Fatalf("unexpected extended sequence: %s (%v)", consumed, err)
	}
	branch.CloneBytes()[0] = 'X'
	if freshReader, err := io.ReadAll(branch.Reader()); err != nil || !bytes.Equal(freshReader, consumed) {
		t.Fatalf("branch reader changed: %s (%v)", freshReader, err)
	}
	if got := prior.CloneBytes(); string(got) != first {
		t.Fatalf("extension changed its prefix: %s", got)
	}
}

func TestAppendNativeSequenceValidatesInputs(t *testing.T) {
	ctx := context.Background()
	empty, err := AppendNativeSequence(ctx, struct{}{}, `"escaped`, NativeSequence{}, nil)
	if err != nil || string(empty.CloneBytes()) != `{"\"escaped":[]}` {
		t.Fatalf("expected empty array with escaped key: %v", err)
	}
	for _, header := range []any{[]string{}, nil, map[string][]string{"items": nil}} {
		if _, err := AppendNativeSequence(ctx, header, "items", NativeSequence{}, nil); err == nil {
			t.Fatalf("accepted invalid header %v", header)
		}
	}
	if _, err := AppendNativeSequence(ctx, struct{}{}, "items", NativeSequence{}, func(appendItem func(json.RawMessage) error) error {
		return appendItem(json.RawMessage(`true,false`))
	}); err == nil {
		t.Fatal("accepted two values as one item")
	}
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	if _, err := AppendNativeSequence(canceled, struct{}{}, "items", NativeSequence{}, func(appendItem func(json.RawMessage) error) error {
		cancel()
		return appendItem(json.RawMessage(`true`))
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("append did not honor cancellation: %v", err)
	}
}
