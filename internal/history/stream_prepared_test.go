package history

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"ttc/internal/history/capture"
	"ttc/internal/llm"
	"ttc/internal/messagestream"
)

func TestPreparedBoundaryConcurrentCacheAndNearestStop(t *testing.T) {
	s, session, turn, request := historyFixture(t)
	first := saveDelta(t, s, session, turn, "main", "", nativeItems("stable"))
	var walked int
	if err := s.db.QueryRow(boundaryNearestBase+`SELECT count(*) FROM ancestry`, "main", "coding", first.ID).Scan(&walked); err != nil {
		t.Fatal(err)
	}
	if walked != 1 {
		t.Fatalf("nearest base traversed %d rows beyond matching tip", walked)
	}
	event := llm.BoundaryEvent{Direction: "request", Attempt: 1, Payload: json.RawMessage(`{}`), Inspection: nativeItems("stable", "new")}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := s.PrepareBoundary(session.ID, request, event)
			if err == nil && p.baseID != first.ID {
				err = fmt.Errorf("wrong prepared base %d", p.baseID)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestPreparedBoundaryRejectsChangedBaseAndRouting(t *testing.T) {
	s, session, turn, _ := historyFixture(t)
	first := saveDelta(t, s, session, turn, "main", "key", nativeItems("A"))
	request, err := s.StartRequest(session.ID, turn, "main", "coding", session.Model)
	if err != nil {
		t.Fatal(err)
	}
	event := llm.BoundaryEvent{Direction: "request", Attempt: 1, Payload: json.RawMessage(`{}`), Inspection: nativeItems("next")}
	prepared, err := s.PrepareBoundary(session.ID, request, event)
	if err != nil {
		t.Fatal(err)
	}
	concurrent := saveDelta(t, s, session, turn, "main", "key", nativeItems("concurrent"))
	if _, err = s.RecordPreparedBoundary(session.ID, turn, "main", request, "key", prepared); !errors.Is(err, ErrBoundaryBaseChanged) {
		t.Fatal("accepted concurrent base", err)
	}
	if _, err = s.db.Exec("UPDATE sessions SET active_entry_id=? WHERE id=?", first.ID, session.ID); err != nil {
		t.Fatal(err)
	}
	// Returning to the same immutable selected base is safe despite unrelated work.
	if _, err = s.RecordPreparedBoundary(session.ID, turn, "main", request, "key", prepared); err != nil {
		t.Fatal(err)
	}
	prepared, err = s.PrepareBoundary(session.ID, request, event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE sessions SET active_entry_id=? WHERE id=?", concurrent.ID, session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.RecordPreparedBoundary(session.ID, turn, "main", request, "key", prepared); !errors.Is(err, ErrBoundaryBaseChanged) {
		t.Fatal("accepted selected-branch change", err)
	}
	if _, err = s.RecordPreparedBoundary(session.ID, turn, "main", request+1, "key", prepared); !errors.Is(err, ErrBoundaryBaseChanged) {
		t.Fatal("accepted request routing change", err)
	}
}

func TestPreparedBoundaryCommitDoesNotReadArtifacts(t *testing.T) {
	s, session, turn, _ := historyFixture(t)
	saveDelta(t, s, session, turn, "main", "", nativeItems("same"))
	request, err := s.StartRequest(session.ID, turn, "main", "coding", session.Model)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.PrepareBoundary(session.ID, request, llm.BoundaryEvent{Direction: "request", Attempt: 1, Payload: json.RawMessage(`{}`), Inspection: nativeItems("same", "new")})
	if err != nil {
		t.Fatal(err)
	}
	// All artifact and reference reads must already be complete. Commit should
	// only validate SQL ancestry and publish the ready immutable descriptor.
	if err := s.cas.Sweep(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = s.RecordPreparedBoundary(session.ID, turn, "main", request, "", p); err != nil {
		t.Fatal("commit performed artifact IO", err)
	}
}

func TestBoundaryFailedBatchDoesNotPublishProjections(t *testing.T) {
	s, session, turn, request := historyFixture(t)
	doc := nativeItems("earlier item", "later item")
	doc.Items[1].JSON = json.RawMessage(`{`)
	event := llm.BoundaryEvent{Direction: "request", Attempt: 1, Payload: json.RawMessage(`{}`), Inspection: doc}
	p, err := s.PrepareBoundary(session.ID, request, event)
	if err == nil || len(s.boundaryItems.entries) != 0 {
		t.Fatal("failed batch left cached projections", err)
	}
	if _, err := s.RecordPreparedBoundary(session.ID, turn, "main", request, "", p); err == nil {
		t.Fatal("published aborted batch")
	}
	event.Inspection = nativeItems("earlier item", "later item")
	p, err = s.PrepareBoundary(session.ID, request, event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.readBoundaryAll(t.Context(), p.expanded); err != nil {
		t.Fatal(err)
	}
	other, otherSession, otherTurn, _ := historyFixture(t)
	if _, err := other.RecordPreparedBoundary(otherSession.ID, otherTurn, "main", request, "", p); err == nil {
		t.Fatal("published another store's batch")
	}
}

func TestPreparedBoundaryRejectsWrongSessionAndSweep(t *testing.T) {
	s, session, turn, request := historyFixture(t)
	other, _ := startHistorySession(t, s, t.TempDir(), session.Model, "other")
	event := llm.BoundaryEvent{Direction: "request", Attempt: 1, Payload: json.RawMessage(`{}`), Inspection: nativeItems("unpublished")}
	if _, err := s.PrepareBoundary(other.ID, request, event); err == nil {
		t.Fatal("prepared a request owned by an unrelated session")
	}
	p, err := s.PrepareBoundary(session.ID, request, event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Maintain(t.Context(), time.Now().Add(8*24*time.Hour), session.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordPreparedBoundary(session.ID, turn, "main", request, "", p); !errors.Is(err, ErrBoundaryBaseChanged) {
		t.Fatal("accepted preparation across sweep", err)
	}
	if _, err := s.RecordBoundary(session.ID, turn, "main", request, "", event); err != nil {
		t.Fatal(err)
	}
	if _, err := capture.LoadItems(s.cas, p.itemRefs); err != nil {
		t.Fatal("fresh capture referenced swept items", err)
	}
}

type countItemNodes int

func (n *countItemNodes) Put(b []byte) (string, error) {
	*n++
	return messagestream.Hash(b), nil
}

func TestBoundaryItemTreeCacheReusesRepeatedNodes(t *testing.T) {
	var c boundaryItemCache
	var writes countItemNodes
	w := itemTreeWriter{&writes, &c}
	items := make([]capture.Item, 10_000)
	for i := range items {
		h := messagestream.Hash([]byte(fmt.Sprint(i)))
		items[i] = capture.Item{Hash: h, Readable: h, Expanded: h, JSON: h}
	}
	id, err := capture.SaveItems(w, items)
	if err != nil {
		t.Fatal(err)
	}
	writes = 0
	if again, err := capture.SaveItems(w, items); err != nil || again != id || writes != 0 {
		t.Fatal("unchanged tree was rewritten", writes, err)
	}
	items[150].Name = "changed"
	if changed, err := capture.SaveItems(w, items); err != nil || changed == id || writes == 0 || writes > 100 {
		t.Fatal("local change did not reuse neighboring blocks", writes, err)
	}
}

func TestBoundaryItemCacheBoundsAndProjectionReuse(t *testing.T) {
	var c boundaryItemCache
	p := preparedItem{native: capture.Manifest{Chunks: make([]capture.Chunk, 40)}}
	for i := 0; i < boundaryItemCacheEntries*2; i++ {
		c.put(boundaryItemKey{hash: fmt.Sprint(i)}, p)
	}
	if len(c.entries) > boundaryItemCacheEntries || c.chunks > boundaryItemCacheChunks {
		t.Fatal(len(c.entries), c.chunks)
	}
	if _, ok := c.entries[boundaryItemKey{hash: "0"}]; ok {
		t.Fatal("old entry not evicted")
	}
	c.put(boundaryItemKey{hash: "oversized"}, preparedItem{native: capture.Manifest{Chunks: make([]capture.Chunk, boundaryItemCacheChunks+1)}})
	if _, ok := c.entries[boundaryItemKey{hash: "oversized"}]; ok {
		t.Fatal("oversized entry admitted")
	}
	s, session, _, request := historyFixture(t)
	doc := nativeItems("cached")
	event := llm.BoundaryEvent{Direction: "request", Attempt: 1, Payload: json.RawMessage(`{}`), Inspection: doc}
	first, err := s.PrepareBoundary(session.ID, request, event)
	if err != nil {
		t.Fatal(err)
	}
	// A stable provider hash and display identity reuse the cached projection
	// without rendering the supplied value again.
	doc.Items[0].Value.Text = "would differ if rerendered"
	second, err := s.PrepareBoundary(session.ID, request, event)
	if err != nil {
		t.Fatal(err)
	}
	if second.expanded != first.expanded || second.itemRefs != first.itemRefs {
		t.Fatal("stable projection not reused")
	}
	if len(s.boundaryItems.entries) != 1 {
		t.Fatal(len(s.boundaryItems.entries))
	}
	doc.Items[0].Name = "item 2"
	if _, err = s.PrepareBoundary(session.ID, request, event); err != nil {
		t.Fatal(err)
	}
	if len(s.boundaryItems.entries) != 2 {
		t.Fatal("display name missing from key")
	}
	s.boundaryItems.reset()
	if len(s.boundaryItems.entries) != 0 || s.boundaryItems.chunks != 0 || len(s.boundaryItems.order) != 0 || len(s.boundaryItems.nodes) != 0 {
		t.Fatal("cache retained unpublished projections across reset")
	}
}
