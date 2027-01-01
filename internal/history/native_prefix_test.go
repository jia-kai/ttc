package history

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"ttc/internal/llm"
)

type nativeFixture struct{ body llm.NativeSequence }

func (nativeFixture) Provider() string                     { return "script" }
func (p nativeFixture) NativeSequence() llm.NativeSequence { return p.body }

func TestNativeAdmissionSurvivesInterruptedChildHandoffAndCollection(t *testing.T) {
	s, session, _, _ := historyFixture(t)
	const child = "sub:storage"
	turn, err := s.BeginChildTurn(session.ID, child, session.Model)
	if err != nil {
		t.Fatal(err)
	}
	request := llm.Request{ConversationID: "child-generation", Selection: session.Model,
		Messages: []llm.Message{{Type: llm.TypeUserInput, Content: "before"}}}
	var prefix llm.LivePrefix
	_, _, prefix, err = prefix.Prepare(t.Context(), request, func(ctx context.Context, req llm.Request) (llm.InputEstimate, error) {
		body, err := llm.AppendNativeSequence(ctx, struct{}{}, "items", llm.NativeSequence{}, func(add func(json.RawMessage) error) error {
			return add(json.RawMessage(`{ "opaque": "abc" }`))
		})
		return llm.InputEstimate{Prepared: nativeFixture{body}}, err
	})
	if err != nil {
		t.Fatal(err)
	}
	admitted, err := s.AdmitRequest(RequestAdmission{SessionID: session.ID, Actor: child, TurnID: turn, Selection: session.Model, ChildInput: request.Messages, NativePrefix: prefix})
	if err != nil {
		t.Fatal(err)
	}
	// No stream capture or completed request exists to hold the CAS reference.
	cut := admitted.EntryTip
	continued, err := s.continueFixture(session.ID, llm.NewCompactionContext("summary"), cut, cut+1, nil, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := s.Load(continued.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.collectArtifacts(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	request.Messages = append(request.Messages, llm.Message{Type: llm.TypeUserInput, Content: "resume"})
	got, err := s.RestorePrefix(t.Context(), loaded.ID, child, request)
	if err != nil {
		t.Fatal(err)
	}
	_, original := prefix.Snapshot()
	_, restored := got.Snapshot()
	if !bytes.Equal(restored.CloneBytes(), original.CloneBytes()) {
		t.Fatal("lost or changed the native prefix")
	}
	for _, change := range []func(*llm.Request){
		func(r *llm.Request) { r.ConversationID = "new-generation" },
		func(r *llm.Request) { r.System = "different" },
		func(r *llm.Request) { r.Messages = r.Messages[1:] },
	} {
		changed := request
		change(&changed)
		if p, err := s.RestorePrefix(t.Context(), loaded.ID, child, changed); err != nil || !p.Empty() {
			t.Fatal("restored an incompatible prefix", err)
		}
	}
}
