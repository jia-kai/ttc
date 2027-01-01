// Package references enumerates history's authoritative artifact roots. Never
// interpret arbitrary strings in model, tool or provider evidence as references.
package references

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"ttc/internal/history/archive"
)

// Kind identifies how to traverse an object after visiting its ID.
type Kind int

const (
	Blob     Kind = iota // A leaf such as a prompt, workspace snapshot or transcript.
	Manifest             // A chunked capture.
	Items                // An ordered index of capture items.
)

// Walk visits all roots, including detached entries and both copies of file
// changes. It records the names of reachable materialized transcript pairs.
func Walk(ctx context.Context, tx *sql.Tx, transcripts map[string]bool, visit func(Kind, string) error) error {
	blob := func(s string) (string, error) { return s, visit(Blob, s) }
	return Rewrite(ctx, tx, Mapper{
		Prompt: func(fields map[string]json.RawMessage) (bool, error) {
			changed := false
			err := replace(fields, "object_id", false, blob, &changed)
			return changed, err
		},
		Snapshot: snapshotVisitor(func(id string) error { return visit(Blob, id) }),
		Manifest: func(s string) (string, error) { return s, visit(Manifest, s) },
		Items:    func(s string) (string, error) { return s, visit(Items, s) },
		Transcript: func(fields map[string]json.RawMessage) (bool, error) {
			if fields["transcript_path"] == nil && fields["transcript_jsonl_path"] == nil && fields["transcript_id"] == nil && fields["transcript_jsonl_id"] == nil {
				return false, nil
			}
			var md, exact string
			if err := json.Unmarshal(fields["transcript_id"], &md); err != nil {
				return false, fmt.Errorf("missing or invalid transcript ID: %w", err)
			}
			if err := json.Unmarshal(fields["transcript_jsonl_id"], &exact); err != nil {
				return false, fmt.Errorf("missing or invalid JSONL transcript ID: %w", err)
			}
			name, err := archive.Name(md, exact)
			if err != nil {
				return false, err
			}
			transcripts[name] = true
			if err := visit(Blob, md); err != nil {
				return false, err
			}
			return false, visit(Blob, exact)
		},
	})
}

// Mapper rewrites only managed fields. Prompt and Transcript handle the record
// metadata and report whether they changed it. Batch, if set, wraps each
// bounded group of rows; Advance receives one notification per processed row.
type Mapper struct {
	Manifest, Items              func(string) (string, error)
	Prompt, Transcript, Snapshot func(map[string]json.RawMessage) (bool, error)
	Batch                        func(func() error) error
	Advance                      func()
}

const entryFilter = `kind='status' AND (json_extract(content_json,'$.type') IN ('system_prompt','presentation_stream','file_changed','child_turn_finished','request_admitted')
 OR (json_extract(content_json,'$.type')='runtime_event' AND json_extract(content_json,'$.body.type')='child_turn_finished'))`

// Count reports the number of candidate rows, not the number of distinct roots.
func Count(tx *sql.Tx) (int64, error) {
	var count int64
	err := tx.QueryRow(`SELECT (SELECT count(*) FROM entries WHERE ` + entryFilter + `)+(SELECT count(*) FROM file_changes)`).Scan(&count)
	return count, err
}

// Rewrite processes the same roots as Walk with separate field codecs. Keyset
// batches close the cursor before changes to its underlying table.
func Rewrite(ctx context.Context, tx *sql.Tx, m Mapper) error {
	for _, source := range []struct {
		table, query, update string
		transform            func([]byte) ([]byte, error)
	}{
		{"entries", `SELECT id,content_json FROM entries WHERE id>? AND ` + entryFilter + ` ORDER BY id LIMIT 64`, `UPDATE entries SET content_json=? WHERE id=?`, m.entry},
		{"file_changes", `SELECT id,paths_json FROM file_changes WHERE id>? ORDER BY id LIMIT 64`, `UPDATE file_changes SET paths_json=? WHERE id=?`, m.paths},
	} {
		var last int64
		for {
			rows, err := tx.QueryContext(ctx, source.query, last)
			if err != nil {
				return err
			}
			type row struct {
				id  int64
				raw []byte
			}
			var batch []row
			size := 0
			for rows.Next() {
				var r row
				if err := rows.Scan(&r.id, &r.raw); err != nil {
					rows.Close()
					return err
				}
				batch = append(batch, r)
				last = r.id
				size += len(r.raw)
				if size >= 4<<20 {
					break
				}
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
			if len(batch) == 0 {
				break
			}
			run := func() error {
				for _, r := range batch {
					if err := ctx.Err(); err != nil {
						return err
					}
					data, err := source.transform(r.raw)
					if err == nil && data != nil {
						_, err = tx.ExecContext(ctx, source.update, string(data), r.id)
					}
					if err != nil {
						return fmt.Errorf("%s row %d: %w", source.table, r.id, err)
					}
					if m.Advance != nil {
						m.Advance()
					}
				}
				return nil
			}
			if m.Batch != nil {
				err = m.Batch(run)
			} else {
				err = run()
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func replace(fields map[string]json.RawMessage, key string, optional bool, visit func(string) (string, error), changed *bool) error {
	raw, ok := fields[key]
	if !ok && optional {
		return nil
	}
	var ref string
	if err := json.Unmarshal(raw, &ref); err != nil || ref == "" {
		return fmt.Errorf("invalid %s reference", key)
	}
	id, err := visit(ref)
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	if id != ref {
		fields[key], _ = json.Marshal(id)
		*changed = true
	}
	return nil
}

func (m Mapper) entry(raw []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	var typ string
	if err := json.Unmarshal(fields["type"], &typ); err != nil {
		return nil, err
	}
	var changed bool
	var err error
	switch typ {
	case "system_prompt":
		changed, err = m.Prompt(fields)
	case "request_admitted":
		err = replace(fields, "native_manifest", true, m.Manifest, &changed)
	case "presentation_stream":
		for _, key := range []string{"raw", "readable", "expanded", "json"} {
			if err = replace(fields, key, key == "expanded" || key == "json", m.Manifest, &changed); err != nil {
				return nil, err
			}
		}
		err = replace(fields, "items", true, m.Items, &changed)
	case "child_turn_finished":
		changed, err = m.Transcript(fields)
	case "runtime_event", "file_changed":
		key, transform := "paths", m.paths
		if typ == "runtime_event" {
			key, transform = "body", m.entry
		}
		var result []byte
		result, err = transform(fields[key])
		if result != nil {
			fields[key] = result
			changed = true
		}
	default:
		return nil, fmt.Errorf("unexpected reference owner %q", typ)
	}
	if err != nil || !changed {
		return nil, err
	}
	return json.Marshal(fields)
}

func (m Mapper) paths(raw []byte) ([]byte, error) {
	var paths []json.RawMessage
	if err := json.Unmarshal(raw, &paths); err != nil {
		return nil, err
	}
	changed := false
	for i, path := range paths {
		// Plain path labels have no snapshot state.
		if len(path) > 0 && path[0] == '"' {
			continue
		}
		var change map[string]json.RawMessage
		if err := json.Unmarshal(path, &change); err != nil {
			return nil, err
		}
		for _, side := range []string{"before", "after"} {
			if _, ok := change[side]; !ok {
				continue
			}
			var state map[string]json.RawMessage
			if err := json.Unmarshal(change[side], &state); err != nil {
				return nil, err
			}
			var exists bool
			if v, ok := state["exists"]; ok {
				if err := json.Unmarshal(v, &exists); err != nil {
					return nil, err
				}
			}
			if !exists {
				continue
			}
			updated, err := m.Snapshot(state)
			if err != nil {
				return nil, fmt.Errorf("path %d %s snapshot: %w", i, side, err)
			}
			if updated {
				change[side], _ = json.Marshal(state)
				paths[i], _ = json.Marshal(change)
				changed = true
			}
		}
	}
	if !changed {
		return nil, nil
	}
	return json.Marshal(paths)
}
