package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"ttc/internal/cas"
	"ttc/internal/llm"
)

type requestAdmissionMarker struct {
	Type     string           `json:"type"`
	Request  int64            `json:"request_id"`
	Cutoff   int64            `json:"event_cutoff"`
	Prefix   *llm.SavedPrefix `json:"native_prefix,omitempty"`
	Manifest string           `json:"native_manifest,omitempty"`
}

// Reference the same raw manifest as boundary capture. Publishing it at
// admission also covers cancellation or process death before the first attempt.
func (s *Store) prepareAdmissionMarker(prefix llm.LivePrefix) (requestAdmissionMarker, error) {
	marker := requestAdmissionMarker{Type: "request_admitted"}
	if snapshot, body := prefix.Snapshot(); snapshot != nil {
		marker.Prefix = snapshot
		if err := s.cas.Batch(func(w cas.Writer) error {
			var err error
			marker.Manifest, err = boundaryArtifact(w, body.CloneBytes())
			return err
		}); err != nil {
			return requestAdmissionMarker{}, err
		}
	}
	return marker, nil
}

// MainCacheKey follows writable forks but not compaction handoffs. Neither a
// fork's own session ID nor later activity in its source changes its affinity.
func (s *Store) MainCacheKey(ctx context.Context, session string) (string, error) {
	var key string
	err := s.db.QueryRowContext(ctx, `WITH RECURSIVE base(id,source) AS (
 SELECT id,base_session_id FROM sessions WHERE id=?
 UNION ALL SELECT s.id,s.base_session_id FROM sessions s JOIN base b ON s.id=b.source)
 SELECT id FROM base WHERE source IS NULL`, session).Scan(&key)
	return key, err
}

// RestorePrefix reads the actor's latest admission on the selected conversation
// path, including child requests predating parent compaction. Detached
// branches and activity after a fork's frozen tip never participate.
func (s *Store) RestorePrefix(ctx context.Context, session, actor string, req llm.Request) (llm.LivePrefix, error) {
	var tip int64
	if err := s.db.QueryRowContext(ctx, `SELECT coalesce(active_entry_id,0) FROM sessions WHERE id=?`, session).Scan(&tip); err != nil {
		return llm.LivePrefix{}, err
	}
	var data []byte
	err := s.db.QueryRowContext(ctx, conversationAncestry+`SELECT e.content_json FROM ancestry a CROSS JOIN entries e
 WHERE e.id=a.id AND e.actor_id=? AND e.kind='status'
 AND json_extract(e.content_json,'$.type')='request_admitted' AND json_extract(e.content_json,'$.purpose') IS NULL
 ORDER BY e.id DESC LIMIT 1`, tip, actor).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return llm.LivePrefix{}, nil
	}
	if err != nil {
		return llm.LivePrefix{}, err
	}
	var marker requestAdmissionMarker
	if err := json.Unmarshal(data, &marker); err != nil || marker.Prefix == nil {
		return llm.LivePrefix{}, err
	}
	return marker.Prefix.Restore(req, func() ([]byte, error) {
		return s.readBoundaryAll(ctx, marker.Manifest)
	})
}
