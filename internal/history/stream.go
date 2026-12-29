package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"ttc/internal/llm"
	"ttc/internal/messagestream"
)

const boundaryArtifactBytes int64 = 256 << 20

// ErrBoundaryBaseChanged means routing, a new base or artifact collection made
// the preparation stale. Prepare again outside publication locks.
var ErrBoundaryBaseChanged = errors.New("prepared boundary base changed")

// boundaryRecord retains capture artifacts separately from model context.
// Header identifies the request attempt; response/outcome entries are private
// revisions of its single presentation row.
type boundaryRecord struct {
	Type            string             `json:"type"`
	Item            messagestream.Item `json:"item"`
	Direction       string             `json:"direction"`
	Request         int64              `json:"request"`
	Attempt         int                `json:"attempt"`
	Purpose         string             `json:"purpose"`
	Conversation    string             `json:"conversation"`
	Raw             string             `json:"raw"`
	Readable        string             `json:"readable"`
	Expanded        string             `json:"expanded,omitempty"`
	JSON            string             `json:"json,omitempty"`
	ReadableVersion int                `json:"readable_version,omitempty"`
	Items           string             `json:"items,omitempty"` // Complete ordered immutable item references.
	Base            *boundaryBase      `json:"base,omitempty"`
	DeltaEmpty      bool               `json:"delta_empty,omitempty"`
}

// RecordBoundary prepares artifacts outside publication locks and publishes one
// new request row, or a revision updating the existing request attempt row.
func (s *Store) RecordBoundary(session, turn, actor string, request int64, conversation string, event llm.BoundaryEvent) ([]messagestream.Item, error) {
	for attempt := 0; attempt < 3; attempt++ {
		p, err := s.PrepareBoundary(session, request, event)
		if err != nil {
			return nil, err
		}
		items, err := s.RecordPreparedBoundary(session, turn, actor, request, conversation, p)
		if !errors.Is(err, ErrBoundaryBaseChanged) {
			return items, err
		}
	}
	return nil, ErrBoundaryBaseChanged
}

// Only audit readers follow these shortcuts. Ordinary history, undo, model
// input and transcript replay always follow the physical parent.
const auditParent = `coalesce((SELECT audit_tip_id FROM request_audit_links WHERE entry_id=e.id),e.parent_id)`

const boundaryAncestry = `WITH RECURSIVE ancestry(id,parent_id) AS (
 SELECT e.id,` + auditParent + ` FROM entries e WHERE e.id=?
 UNION ALL SELECT e.id,` + auditParent + ` FROM entries e JOIN ancestry a ON e.id=a.parent_id) `

const boundaryHeaderMatch = `e.kind='status' AND json_extract(e.content_json,'$.type')='presentation_stream'
 AND json_extract(e.content_json,'$.direction')='request'
 AND json_extract(e.content_json,'$.request')=(SELECT request FROM target)
 AND json_extract(e.content_json,'$.attempt')=(SELECT attempt FROM target)`

// Stop as soon as the attempt's header is reached. A response immediately after
// its header must not walk or sort the complete conversation prefix.
const boundaryAttemptAncestry = `WITH RECURSIVE target(request,attempt,floor) AS (VALUES(?,?,?)), ancestry(id,parent_id,header) AS (
 SELECT e.id,` + auditParent + `,coalesce(` + boundaryHeaderMatch + `,0) FROM entries e WHERE e.id=? AND e.id>(SELECT floor FROM target)
 UNION ALL SELECT e.id,` + auditParent + `,coalesce(` + boundaryHeaderMatch + `,0)
 FROM entries e JOIN ancestry a ON e.id=a.parent_id WHERE NOT a.header AND e.id>(SELECT floor FROM target)) `

// The selected session must own the request or continue its owner. Check at
// preparation and again at publication because a handoff can change routing.
const boundaryOwner = `WITH RECURSIVE chain(id,predecessor_id) AS (
 SELECT id,predecessor_id FROM sessions WHERE id=?
 UNION ALL SELECT s.id,s.predecessor_id FROM sessions s JOIN chain c ON s.id=c.predecessor_id)
 SELECT r.actor_id,r.purpose,coalesce(r.turn_id,''),r.event_cutoff,coalesce(s.active_entry_id,0)
 FROM model_requests r CROSS JOIN sessions s WHERE r.id=? AND s.id=?
 AND EXISTS(SELECT 1 FROM chain WHERE id=r.session_id)`

// RecordPreparedBoundary publishes on the selected writable continuation. Only
// headers on its ancestry may own a response, never a sibling branch's header.
func (s *Store) RecordPreparedBoundary(session, turn, actor string, request int64, conversation string, p PreparedBoundary) ([]messagestream.Item, error) {
	if p.store != s {
		return nil, errors.New("boundary was not prepared by this store")
	}
	if request != p.request || actor != p.actor {
		return nil, ErrBoundaryBaseChanged
	}
	var item messagestream.Item
	err := s.transact(func(tx *sql.Tx) error {
		if p.generation != s.gcGeneration.Load() {
			return ErrBoundaryBaseChanged
		}
		var ownerTurn, ownerActor, purpose string
		var cutoff, tip int64
		if err := tx.QueryRow(boundaryOwner, session, request, session).Scan(&ownerActor, &purpose, &ownerTurn, &cutoff, &tip); err != nil {
			return fmt.Errorf("check boundary request ownership: %w", err)
		}
		if actor != ownerActor || turn != ownerTurn {
			return errors.New("boundary request actor/turn mismatch")
		}
		var header int64
		err := tx.QueryRow(boundaryAttemptAncestry+`SELECT id FROM ancestry WHERE header LIMIT 1`, request, p.attempt, cutoff, tip).Scan(&header)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if p.direction == "request" && header != 0 {
			return errors.New("duplicate boundary request attempt")
		}
		if p.direction != "request" && header == 0 {
			return errors.New("boundary detail has no request header on selected ancestry")
		}
		state := "running"
		if p.direction == "outcome" {
			state = p.state
			if state == "" {
				state = "finished"
			}
		}
		item = messagestream.Item{ID: header, Actor: actor, Title: fmt.Sprintf("Request #%d · %s · attempt %d · %s", request, purpose, p.attempt, state)}
		r := boundaryRecord{Type: "presentation_stream", Item: item, Direction: p.direction, Request: request, Attempt: p.attempt, Purpose: purpose, Conversation: conversation, Raw: p.raw, Readable: p.readable, Expanded: p.expanded, JSON: p.prettyJSON, ReadableVersion: p.readableVersion}
		if p.direction == "request" && p.itemRefs != "" {
			var nearest int64
			err := tx.QueryRow(boundaryNearestBase+`SELECT id FROM ancestry WHERE matched LIMIT 1`, actor, purpose, tip).Scan(&nearest)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if nearest != p.baseID || purpose != p.purpose {
				return ErrBoundaryBaseChanged
			}
			r.Items, r.Base, r.DeltaEmpty = p.itemRefs, p.base, p.deltaEmpty
		}
		data, err := json.Marshal(r)
		if err != nil {
			return err
		}
		id, err := appendTx(tx, session, turn, actor, "status", "", false, data, 0)
		if err != nil {
			return err
		}
		if header == 0 {
			header = id
		}
		item.ID = header
		item.Revision = id
		item.Actions = boundaryActions(id)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return []messagestream.Item{item}, nil
}
func boundaryActions(revision int64) []messagestream.Action {
	return []messagestream.Action{{Kind: messagestream.Inspect, Target: revision}, {Kind: messagestream.Raw, Target: revision}}
}

// Force ancestry-driven primary-key acquisition: an ordinary JOIN lets SQLite
// scan the entire entries table to satisfy ORDER BY, including other sessions.
const streamItemsSQL = boundaryAncestry + `SELECT e.id,e.actor_id,e.content_json FROM ancestry a CROSS JOIN entries e WHERE e.id=a.id AND e.kind='status' AND json_extract(e.content_json,'$.type')='presentation_stream' ORDER BY e.id`

// StreamItems includes the full request audit, including attempts linked across
// compaction. It selects the latest revision per request attempt on the immutable
// ancestry ending at tip, preserving header order. Revisions after tip are never
// included, even for earlier headers. Zero selects an empty history; negative
// tips are invalid.
func (s *Store) StreamItems(ctx context.Context, tip int64) ([]messagestream.Item, error) {
	if tip < 0 {
		return nil, errors.New("stream replay tip must not be negative")
	}
	rows, err := s.db.QueryContext(ctx, streamItemsSQL, tip)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ordered []*messagestream.Item
	groups := streamGroups{}
	for rows.Next() {
		var id int64
		var actor string
		var raw []byte
		if err := rows.Scan(&id, &actor, &raw); err != nil {
			return nil, err
		}
		item, fresh, err := groups.add(id, actor, raw)
		if err != nil {
			return nil, err
		}
		if fresh {
			ordered = append(ordered, item)
		}
	}
	items := make([]messagestream.Item, len(ordered))
	for i, item := range ordered {
		items[i] = *item
	}
	return items, rows.Err()
}

type attemptKey struct {
	request int64
	attempt int
}

func boundaryDirection(direction string) bool {
	return direction == "request" || direction == "response" || direction == "outcome"
}

// streamGroups folds revisions in selected entry order. The first visible
// event owns the row position; later revisions update its inspection targets.
type streamGroups map[attemptKey]*messagestream.Item

func (g streamGroups) add(id int64, actor string, raw []byte) (*messagestream.Item, bool, error) {
	var r boundaryRecord
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, false, err
	}
	key := attemptKey{r.Request, r.Attempt}
	item, exists := g[key]
	if !boundaryDirection(r.Direction) || exists && r.Direction == "request" {
		return nil, false, nil
	}
	if !exists {
		// A child request can cross a main handoff. Its first fresh revision
		// references the original header, now outside scrollback.
		header := r.Item.ID
		if r.Direction == "request" {
			header = id
		}
		if header <= 0 {
			return nil, false, nil
		}
		item = &messagestream.Item{ID: header, Actor: actor}
		g[key] = item
	}
	item.Title, item.Revision, item.Actions = r.Item.Title, id, boundaryActions(id)
	return item, !exists, nil
}

// BoundaryRaw returns exact saved provider bytes for one boundary event.
func (s *Store) BoundaryRaw(ctx context.Context, id int64) ([]byte, error) {
	var raw string
	if err := s.db.QueryRowContext(ctx, `SELECT json_extract(content_json,'$.raw') FROM entries WHERE id=? AND kind='status' AND json_extract(content_json,'$.type')='presentation_stream'`, id).Scan(&raw); err != nil {
		return nil, err
	}
	return s.readBoundaryAll(ctx, raw)
}

// BoundaryRawPage pages exact provider bytes without decoding the capture.
func (s *Store) BoundaryRawPage(ctx context.Context, id int64, offset, limit int) (InspectionPage, error) {
	page := InspectionPage{ID: id, Offset: offset, Limit: limit, JSON: true, Supported: true}
	if id <= 0 || offset < 0 || limit < 1 || limit > InspectionPageChars {
		return page, errors.New("invalid boundary raw page")
	}
	var raw string
	if err := s.db.QueryRowContext(ctx, `SELECT actor_id,json_extract(content_json,'$.item.title'),json_extract(content_json,'$.raw') FROM entries WHERE id=? AND kind='status' AND json_extract(content_json,'$.type')='presentation_stream'`, id).Scan(&page.Actor, &page.Title, &raw); err != nil {
		return page, err
	}
	text, total, err := s.boundaryTextPage(ctx, raw, offset, limit)
	page.Text, page.Total = text, total
	return page, err
}
