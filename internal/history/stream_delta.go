package history

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"ttc/internal/cas"
	"ttc/internal/history/capture"
	"ttc/internal/llm"
	"ttc/internal/messagestream"
	"ttc/internal/render"
)

type preparedItem struct {
	ref                        capture.Item
	readable, expanded, native capture.Manifest
}

type boundaryBase struct {
	Header  int64 `json:"header"`
	Request int64 `json:"request"`
	Attempt int   `json:"attempt"`
}

func prepareItem(w cas.Writer, item llm.InspectionItem) (preparedItem, error) {
	var pi preparedItem
	if !json.Valid(item.JSON) {
		return pi, errors.New("inspection item requires valid native JSON")
	}
	pi.ref = capture.Item{Section: item.Section, Name: item.Name, Hash: item.Hash}
	doc := llm.InspectionDocument{Sections: []llm.InspectionSection{{Title: item.Section, Fields: []llm.InspectionField{{Name: item.Name, Value: item.Value}}}}}
	save := func(data []byte, m *capture.Manifest, id *string) error {
		var err error
		*m, err = boundaryChunks(w, data)
		if err != nil {
			return err
		}
		*id, err = capture.SaveManifest(w, *m)
		return err
	}
	if err := save([]byte(render.Inspection(doc)+"\n\n"), &pi.readable, &pi.ref.Readable); err != nil {
		return pi, err
	}
	if err := save([]byte(render.InspectionExpanded(doc)+"\n\n"), &pi.expanded, &pi.ref.Expanded); err != nil {
		return pi, err
	}
	err := save(prettyBoundaryJSON(item.JSON, boundaryArtifactBytes), &pi.native, &pi.ref.JSON)
	return pi, err
}

// A composed view shares the item's immutable chunks. Its own manifest
// authenticates their order; it has no separate whole-body hash.
func appendProjection(dst *capture.Manifest, part capture.Manifest) {
	dst.Bytes += part.Bytes
	dst.Chars += part.Chars
	dst.Chunks = append(dst.Chunks, part.Chunks...)
}

func (s *Store) prepareRequestItems(tip int64, payload []byte, items []llm.InspectionItem, p *PreparedBoundary) error {
	header, unchanged, err := s.requestDelta(tip, items, p)
	if err != nil {
		return err
	}
	cache := &s.boundaryItems
	return cache.batch(s.cas, func(w cas.Writer) error {
		var err error
		if p.raw == "" {
			p.raw, err = boundaryArtifact(w, payload)
			if err != nil {
				return err
			}
		}
		prefix, err := boundaryChunks(w, []byte(header))
		if err != nil {
			return err
		}
		var compact, expanded, native, separator capture.Manifest
		appendProjection(&compact, prefix)
		appendProjection(&expanded, prefix)
		refs := make([]capture.Item, len(items))
		for i, item := range items {
			key := boundaryItemKey{hash: item.Hash, section: item.Section, name: item.Name, version: render.InspectionVersion}
			pi, ok := cache.entries[key]
			if !ok {
				pi, err = prepareItem(w, item)
				if err != nil {
					return err
				}
				// Do not evict the entire prefix on each oversized list.
				if i < boundaryItemCacheEntries {
					cache.put(key, pi)
				}
			}
			refs[i] = pi.ref
			if unchanged[i] {
				continue
			}
			appendProjection(&compact, pi.readable)
			appendProjection(&expanded, pi.expanded)
			if int64(max(compact.Bytes, expanded.Bytes)) > boundaryArtifactBytes {
				return errors.New("composed boundary exceeds display limit")
			}
			// Item documents are separate JSON values, never a synthetic request.
			if int64(native.Bytes) > boundaryArtifactBytes {
				continue
			}
			if native.Bytes != 0 {
				if separator.Bytes == 0 {
					separator, err = boundaryChunks(w, []byte("\n\n"))
					if err != nil {
						return err
					}
				}
				appendProjection(&native, separator)
			}
			appendProjection(&native, pi.native)
		}
		p.itemRefs, err = capture.SaveItems(itemTreeWriter{w, cache}, refs)
		if err != nil {
			return err
		}
		p.readable, err = capture.SaveManifest(w, compact)
		if err != nil {
			return err
		}
		p.expanded, err = capture.SaveManifest(w, expanded)
		if err != nil {
			return err
		}
		switch {
		case native.Bytes == 0:
			p.deltaEmpty = true
		case int64(native.Bytes) > boundaryArtifactBytes:
			p.prettyJSON, err = boundaryArtifact(w, []byte("Delta-item JSON omitted: formatted items exceed the display limit. Press R for exact raw captures."))
		default:
			p.prettyJSON, err = capture.SaveManifest(w, native)
		}
		return err
	})
}

// boundaryNearestBase stops recursion at the first matching header, without
// sorting or walking the prefix before that request. No admission cutoff applies.
const boundaryNearestBase = `WITH RECURSIVE scope(actor,purpose) AS (VALUES(?,?)), ancestry(id,parent_id,matched) AS (
 SELECT e.id,` + auditParent + `,` + baseHeaderMatch + ` FROM entries e WHERE e.id=?
 UNION ALL SELECT e.id,` + auditParent + `,` + baseHeaderMatch + ` FROM entries e JOIN ancestry a ON e.id=a.parent_id WHERE NOT a.matched) `

const baseHeaderMatch = `CASE WHEN e.kind='status' AND e.actor_id=(SELECT actor FROM scope) THEN coalesce(json_extract(e.content_json,'$.type')='presentation_stream' AND json_extract(e.content_json,'$.direction')='request' AND json_extract(e.content_json,'$.purpose')=(SELECT purpose FROM scope),0) ELSE 0 END`

// Read only the previous ordered hashes before entering the CAS write batch.
// Publication rechecks the selected base against the current session tip.
func (s *Store) requestDelta(tip int64, items []llm.InspectionItem, p *PreparedBoundary) (string, []bool, error) {
	var baseJSON []byte
	err := s.db.QueryRow(boundaryNearestBase+`SELECT e.id,e.content_json FROM ancestry a JOIN entries e ON e.id=a.id WHERE a.matched LIMIT 1`, p.actor, p.purpose, tip).Scan(&p.baseID, &baseJSON)
	if err != nil && err != sql.ErrNoRows {
		return "", nil, err
	}
	reason := "First request baseline"
	var previous []string
	if err == nil {
		var base boundaryRecord
		if err = json.Unmarshal(baseJSON, &base); err != nil {
			return "", nil, err
		}
		p.base = &boundaryBase{Header: p.baseID, Request: base.Request, Attempt: base.Attempt}
		if base.Items == "" {
			reason = "Baseline reset: previous capture has no item references"
		} else {
			previous, err = capture.LoadHashes(s.cas, base.Items)
			if err != nil {
				return "", nil, err
			}
			reason = ""
		}
	}
	newHashes := make([]string, len(items))
	for i, item := range items {
		if !cas.ValidID(item.Hash) || len(item.JSON) == 0 {
			return "", nil, errors.New("inspection item requires a SHA-256 hash and native JSON")
		}
		newHashes[i] = item.Hash
	}
	var matches []messagestream.Match
	if reason == "" {
		var complete bool
		matches, complete = messagestream.DiffHashes(previous, newHashes)
		if !complete {
			reason = "Baseline reset: item diff work/memory budget exceeded"
		}
	}
	unchanged := make([]bool, len(items))
	for _, m := range matches {
		unchanged[m.Current] = true
	}
	var header strings.Builder
	if p.base != nil {
		fmt.Fprintf(&header, "Base: request #%d · attempt %d\n", p.base.Request, p.base.Attempt)
	}
	added := len(items) - len(matches)
	removed := len(previous) - len(matches)
	if reason != "" {
		header.WriteString(reason + "\n")
		removed = 0
	}
	fmt.Fprintf(&header, "Items: %d added, %d removed, %d unchanged\n", added, removed, len(matches))
	if added == 0 && removed == 0 {
		header.WriteString("No item changes.\n")
	}
	if reason == "" && removed > 0 {
		fmt.Fprintf(&header, "Removed: %d items; original content remains in the base request.\n", removed)
	}
	return header.String(), unchanged, nil
}
