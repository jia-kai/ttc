package history

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"ttc/internal/llm"
	"ttc/internal/prompts"
)

type actorBoundary struct {
	Type    string `json:"type"`
	Session string `json:"source_session"`
	Tip     int64  `json:"source_tip"`
}

type actorHandoff struct {
	actorBoundary
	Replacement []llm.Message `json:"replacement,omitempty"`
}

// RecordActorPrefix records an aside's frozen admitted main-history prefix.
// It does not change model input. The source cut must exist when recorded.
func (s *Store) RecordActorPrefix(session, turn, actor, sourceSession string, sourceTip int64) error {
	return s.recordActorBoundary(session, turn, actor, sourceSession, sourceTip, "actor_context_prefix", nil)
}

// RecordActorCompaction atomically records a frozen cut and its replacement.
// It leaves main history and undo ownership unchanged.
func (s *Store) RecordActorCompaction(session, turn, actor, sourceSession string, sourceTip int64, replacement []llm.Message) error {
	return s.recordActorBoundary(session, turn, actor, sourceSession, sourceTip, "actor_compacted", replacement)
}

func (s *Store) recordActorBoundary(session, turn, actor, sourceSession string, sourceTip int64, kind string, replacement []llm.Message) error {
	if strings.TrimSpace(actor) == "" || actor == "main" {
		return errors.New(prompts.HistoryActorBoundary)
	}
	return s.transact(func(tx *sql.Tx) error {
		if err := validateHistoryTip(tx, sourceSession, sourceTip); err != nil {
			return err
		}
		var valid bool
		if err := tx.QueryRow(`WITH RECURSIVE selected(id,parent_id,actor_id,kind) AS (
			SELECT e.id,e.parent_id,e.actor_id,e.kind FROM entries e JOIN sessions s ON s.active_entry_id=e.id WHERE s.id=?
			UNION ALL SELECT e.id,e.parent_id,e.actor_id,e.kind FROM entries e JOIN selected p ON e.id=p.parent_id
		) SELECT EXISTS(SELECT 1 FROM sessions a JOIN sessions b ON a.lineage_id=b.lineage_id AND a.workspace_id=b.workspace_id WHERE a.id=? AND b.id=?)
			AND (?=0 OR EXISTS(SELECT 1 FROM selected WHERE id=?))`, sourceSession, session, sourceSession, sourceTip, sourceTip).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return errors.New(prompts.HistoryTranscriptTip)
		}
		if kind == "actor_compacted" {
			// Check ownership without materializing the whole transcript (or
			// previous handoffs) inside the write transaction.
			var found bool
			if err := tx.QueryRow(conversationAncestry+`SELECT EXISTS(
				SELECT 1 FROM ancestry a CROSS JOIN entries e WHERE e.id=a.id
				AND e.actor_id=? AND e.kind IN ('message','tool_call','tool_result'))`, sourceTip, actor).Scan(&found); err != nil {
				return err
			}
			if !found {
				return errors.New(prompts.HistoryTranscriptTip)
			}
		}
		data, err := json.Marshal(actorHandoff{actorBoundary{kind, sourceSession, sourceTip}, replacement})
		if err != nil {
			return err
		}
		_, err = appendTx(tx, session, turn, actor, "status", "", false, data, 0)
		return err
	})
}

// selectedActorEntries follows selected parent chains and summary cuts. Exact
// exports also follow audit ancestry once per actor or frozen aside prefix.
func selectedActorEntries(ctx context.Context, q historyReader, session, actor string, tip int64, exact bool) ([]Entry, error) {
	if strings.TrimSpace(actor) == "" {
		return nil, errors.New(prompts.HistoryTranscriptActor)
	}
	type cut struct {
		session, actor string
		tip            int64
		audit          bool
	}
	queue := []cut{{session, actor, tip, exact}}
	seen := map[cut]bool{}
	unique := map[int64]Entry{}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c := queue[0]
		queue = queue[1:]
		if seen[c] {
			continue
		}
		seen[c] = true
		branch, err := actorBranchWith(q, c.session, c.tip, c.actor, false)
		if err != nil {
			return nil, err
		}
		if c.audit {
			captures, err := transcriptRows(q, transcriptAuditQuery+` AND e.actor_id=?`, c.tip, c.actor)
			if err != nil {
				return nil, err
			}
			for _, e := range captures {
				unique[e.EventSeq()] = e
			}
		}
		for _, e := range branch {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if e.Kind == "summary" {
				var previous string
				var sourceTip int64
				err := q.QueryRow("SELECT predecessor_id,source_tip_id FROM compactions WHERE summary_entry_id=?", e.ID).Scan(&previous, &sourceTip)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, err
				}
				if err == nil {
					queue = append(queue, cut{previous, c.actor, sourceTip, false})
				}
			}
			if e.Actor != c.actor {
				continue
			}
			if e.Kind == "status" {
				var boundary actorBoundary
				if err := json.Unmarshal(e.Content, &boundary); err != nil {
					return nil, err
				}
				if boundary.Type == "actor_context_prefix" {
					queue = append(queue, cut{boundary.Session, "main", boundary.Tip, exact})
				}
			}
			unique[e.EventSeq()] = e
			notice, err := resolveOmittedChildNotice(q, e)
			if err != nil {
				return nil, err
			}
			if notice != nil {
				source, err := entryWith(q, notice.SourceID)
				if err != nil {
					return nil, err
				}
				unique[source.EventSeq()] = source
			}
		}
	}
	out := make([]Entry, 0, len(unique))
	for _, e := range unique {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EventSeq() < out[j].EventSeq() })
	return out, nil
}

// ActorTranscript renders one actor's selected history, including original
// precompaction ancestry and an aside's recorded main prefix. Tip is an explicit
// frozen entry ID available to session; zero means empty, never the current tip.
func (s *Store) ActorTranscript(session, actor string, tip int64) ([]byte, error) {
	var out bytes.Buffer
	if err := s.WriteActorTranscript(context.Background(), &out, session, actor, tip, "markdown"); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// ActorTranscriptJSONL exports exact original envelopes for ActorTranscript's cut.
func (s *Store) ActorTranscriptJSONL(session, actor string, tip int64) ([]byte, error) {
	var out bytes.Buffer
	if err := s.WriteActorTranscript(context.Background(), &out, session, actor, tip, "jsonl"); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// WriteActorTranscript writes Markdown or exact JSONL for an explicit frozen cut.
// Selection and rendering use a cancellable read snapshot. Selected actor
// envelopes are held in memory; rendering streams one entry at a time to w.
// The caller owns w, including exclusive creation and cleanup of its output.
func (s *Store) WriteActorTranscript(ctx context.Context, w io.Writer, session, actor string, tip int64, format string) error {
	if format != "markdown" && format != "jsonl" {
		return fmt.Errorf(prompts.HistoryTranscriptFormat, format)
	}
	q, closeSnapshot, err := s.readSnapshot(ctx)
	if err != nil {
		return err
	}
	defer closeSnapshot()
	entries, err := selectedActorEntries(ctx, q, session, actor, tip, format == "jsonl")
	if err != nil {
		return err
	}
	if format == "jsonl" {
		err = s.writeTranscriptJSONLEntries(ctx, q, w, entries)
	} else {
		err = s.writeTranscriptEntries(ctx, q, w, "Conversation · "+actor, entries, nil)
	}
	if err != nil {
		return err
	}
	return ctx.Err()
}

// ActorCompactionTip returns the latest selected compaction's frozen source cut.
// It returns an error when the selected actor history has not been compacted.
func (s *Store) ActorCompactionTip(ctx context.Context, session, actor string, tip int64) (string, int64, error) {
	q, closeSnapshot, err := s.readSnapshot(ctx)
	if err != nil {
		return "", 0, err
	}
	defer closeSnapshot()
	if strings.TrimSpace(actor) == "" {
		return "", 0, errors.New(prompts.HistoryTranscriptActor)
	}
	seen := map[int64]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		// Load only boundary records, not actor conversation payloads, and stop
		// at the nearest selected actor boundary rather than walking all history.
		entries, err := actorBranchWith(q, session, tip, actor, true)
		if err != nil {
			return "", 0, err
		}
		var summary, boundary Entry
		for _, e := range entries {
			if e.Kind == "summary" && e.EventSeq() > summary.EventSeq() {
				summary = e
			}
			if e.Actor == actor && e.Kind == "status" && e.EventSeq() > boundary.EventSeq() {
				boundary = e
			}
		}
		if actor != "main" && boundary.ID != 0 {
			var b actorBoundary
			if err := json.Unmarshal(boundary.Content, &b); err != nil {
				return "", 0, err
			}
			return b.Session, b.Tip, nil
		}
		if summary.ID == 0 {
			return "", 0, errors.New(prompts.HistoryTranscriptNoCompaction)
		}
		if seen[summary.ID] {
			return "", 0, errors.New(prompts.HistoryCompactionAncestry)
		}
		seen[summary.ID] = true
		if err := q.QueryRow("SELECT predecessor_id,source_tip_id FROM compactions WHERE summary_entry_id=?", summary.ID).Scan(&session, &tip); err != nil {
			return "", 0, err
		}
		if actor == "main" {
			return session, tip, nil
		}
	}
}
