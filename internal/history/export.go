package history

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"ttc/internal/llm"
	"ttc/internal/privatefile"
	"ttc/internal/prompts"
	"ttc/internal/render"
	"ttc/internal/resultdelivery"
)

// Transcript freezes the selected branch as dense, user-readable Markdown.
// Exact envelopes/provider payloads belong in TranscriptJSONL, not this view.
// Calls are summarized at their original position; tool results are omitted.
func (s *Store) Transcript(session string, tip int64) ([]byte, error) {
	v, err := s.Session(session)
	if err != nil {
		return nil, err
	}
	entries, err := s.Branch(session, tip)
	if err != nil {
		return nil, err
	}
	return s.transcriptEntries(v.Name, entries)
}

func (s *Store) transcriptEntries(name string, entries []Entry) ([]byte, error) {
	return s.transcriptEntriesContext(context.Background(), name, entries)
}

func (s *Store) transcriptEntriesContext(ctx context.Context, name string, entries []Entry) ([]byte, error) {
	var out bytes.Buffer
	if err := s.writeTranscriptEntries(ctx, s.db, &out, name, entries); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (s *Store) writeTranscriptEntries(ctx context.Context, q historyReader, out io.Writer, name string, entries []Entry) error {
	// Only suppress a delivery when its source status is in this selection. A
	// pending status, or a child-only selection, must remain independently visible.
	guidanceSources := make(map[int64]string)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.Kind == "status" {
			var status struct {
				Type    string `json:"type"`
				ChildID string `json:"child_id"`
			}
			if json.Unmarshal(entry.Content, &status) == nil && status.Type == "child_message" && status.ChildID != "" {
				guidanceSources[entry.EventSeq()] = status.ChildID
			}
		}
	}
	if _, err := fmt.Fprintf(out, "# %s\n\n", render.Inline(name)); err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		actor, kind := entry.Actor, entry.Role
		if kind == "" {
			kind = entry.Kind
		}
		if entry.Kind == "message" {
			var message llm.Message
			if err := json.Unmarshal(entry.Content, &message); err != nil {
				return err
			}
			if message.Type == llm.TypeChildGuidance && message.EventSeq != 0 && guidanceSources[message.EventSeq] == entry.Actor {
				continue
			}
			if message.Type == llm.TypeRuntimeNotification {
				var notice struct {
					Type    string `json:"type"`
					ChildID string `json:"child_id"`
				}
				if json.Unmarshal([]byte(message.Content), &notice) == nil && notice.Type == "child_turn_finished" {
					actor, kind = notice.ChildID, "subagent response"
					if actor == "" {
						actor = "subagent"
					}
				}
			}
		}
		text, err := s.exportTextWith(ctx, q, entry)
		if err != nil {
			return err
		}
		if text == "" {
			continue
		}
		if entry.Kind == "tool_result" {
			var result string
			if err := q.QueryRow(`SELECT c.result_json FROM tool_records r JOIN tool_calls c ON c.id=r.call_id WHERE r.entry_id=? AND c.name='subagent'`, entry.ID).Scan(&result); err != nil {
				return err
			}
			var completion exportChildCompletion
			if err := json.Unmarshal([]byte(result), &completion); err != nil {
				return err
			}
			actor, kind = completion.ChildID, "subagent response"
			if actor == "" {
				actor = "subagent"
			}
		}
		if _, err := fmt.Fprintf(out, "### %s · %s · #%d\n\n%s\n\n", render.Inline(actor), render.Inline(kind), entry.ID, text); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// ExportText renders the same inspectable content without metadata duplication.
// System instructions have no export presentation. Tool records may override
// their inspector presentation with a compact export body.
func (s *Store) ExportText(entry Entry) (string, error) {
	return s.exportTextWith(context.Background(), s.db, entry)
}

func (s *Store) exportTextWith(ctx context.Context, q historyReader, entry Entry) (string, error) {
	var subagentResult, subagentCall string
	if entry.ID > 0 && entry.Kind == "tool_result" {
		err := q.QueryRow(`SELECT c.result_json,c.call_json FROM tool_records r JOIN tool_calls c ON c.id=r.call_id WHERE r.entry_id=? AND c.name='subagent'`, entry.ID).Scan(&subagentResult, &subagentCall)
		if err == sql.ErrNoRows {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		var call struct {
			Background bool `json:"background"`
		}
		if json.Unmarshal([]byte(subagentCall), &call) == nil && call.Background {
			return "", nil
		}
	}
	if entry.ID > 0 && (entry.Kind == "tool_result" || entry.Kind == "message" && entry.Role == "user") {
		var completion exportChildCompletion
		notice, err := resolveOmittedChildNotice(q, entry)
		if err != nil {
			return "", err
		}
		if notice != nil {
			source, err := entryWith(q, notice.SourceID)
			if err != nil {
				return "", err
			}
			body, err := childNoticeSourceBody(source)
			if err != nil {
				return "", err
			}
			if err := json.Unmarshal(body, &completion); err != nil {
				return "", err
			}
		}
		if entry.Kind == "tool_result" {
			if err := json.Unmarshal([]byte(subagentResult), &completion); err != nil {
				return "", err
			}
			if completion.AssignmentStatus == "running" || completion.Outcome == "running" {
				return "", nil
			}
		}
		var response int64
		if notice != nil {
			response, err = childResultReference(q, entry, notice.Presentation.ChildID, notice.ResultEntry, notice.SourceID)
		} else {
			response, err = childResponseWith(q, entry.ID)
		}
		if err != nil {
			return "", err
		}
		if response != 0 {
			if entry.Kind == "message" && notice == nil {
				var message llm.Message
				if err := json.Unmarshal(entry.Content, &message); err != nil {
					return "", err
				}
				if err := json.Unmarshal([]byte(message.Content), &completion); err != nil {
					return "", err
				}
			}
			child, err := entryWith(q, response)
			if err != nil {
				return "", err
			}
			data, err := loadExportPresentation(ctx, q, child)
			if err != nil {
				return "", err
			}
			text, err := projectExportText(data)
			return completion.text(text), err
		}
		if entry.Kind == "tool_result" || notice != nil {
			return completion.text(completion.Answer), nil
		}
	}
	data, err := loadExportPresentation(ctx, q, entry)
	if err != nil {
		return "", err
	}
	return projectExportText(data)
}

// loadExportPresentation acquires optional filesystem metadata and related SQL
// through the caller's reader. It must never escape a transcript's frozen q.
func loadExportPresentation(ctx context.Context, q historyReader, entry Entry) (entryPresentation, error) {
	if err := ctx.Err(); err != nil {
		return entryPresentation{}, err
	}
	if entry.InternalEvent() {
		return entryPresentation{Entry: entry}, nil
	}
	if entry.Kind == "tool_result" {
		return entryPresentation{Entry: entry}, nil
	}
	data, err := decodePresentation(entry)
	if err != nil {
		return data, err
	}
	if data.Status.Type == "system_prompt" || data.Status.Type == "request_message" {
		return data, nil
	}
	if entry.Kind == "message" || entry.Kind == "summary" {
		data.Dimensions = make([]imageDimensions, len(data.Message.Files))
		for i, snapshot := range data.Message.Files {
			if err := ctx.Err(); err != nil {
				return data, err
			}
			data.Dimensions[i] = snapshotDimensions(snapshot.Path)
		}
		return data, ctx.Err()
	}
	if entry.Kind == "tool_call" {
		var ref struct {
			CallID string `json:"call_id"`
		}
		if err := json.Unmarshal(entry.Content, &ref); err != nil {
			return data, err
		}
		var call, name string
		if err := q.QueryRow("SELECT name,call_json FROM tool_calls WHERE id=?", ref.CallID).Scan(&name, &call); err != nil {
			return data, err
		}
		data.Call = &callPresentation{Name: name, Arguments: json.RawMessage(call)}
		return data, nil
	}
	if entry.Kind == "status" {
		return decodeInspectionBody(data)
	}
	return data, ctx.Err()
}

// Image dimensions are optional: missing, unsupported or invalid snapshots keep
// their durable link without decoration. Reads are regular-file-only and bounded.
func snapshotDimensions(path string) imageDimensions {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return imageDimensions{}
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return imageDimensions{}
	}
	config, _, err := image.DecodeConfig(io.LimitReader(f, 1<<20))
	if err != nil {
		return imageDimensions{}
	}
	return imageDimensions{config.Width, config.Height}
}

// TranscriptJSONL saves original entry envelopes, execution tool records and
// separately delivered results and exact model text, including instruction text
// and opaque provider state, through the selected cut. Overflow references are
// kept as metadata without embedding disposable scratch contents.
// Linked request captures are included without expanding summarized messages.
// Pending calls never acquire a result committed after that cut.
func (s *Store) TranscriptJSONL(session string, tip int64) ([]byte, error) {
	entries, err := s.Branch(session, tip)
	if err != nil {
		return nil, err
	}
	// Linked captures predate the continuation's root. The physical branch
	// already includes every newer capture, including any after the handoff.
	if len(entries) != 0 && entries[0].Kind == "summary" {
		audit, err := transcriptRows(s.db, transcriptAuditQuery+` AND selected.id<? ORDER BY e.id`, entries[len(entries)-1].ID, entries[0].ID)
		if err != nil {
			return nil, err
		}
		entries = append(audit, entries...)
	}
	return s.transcriptJSONLEntries(entries)
}

func (s *Store) transcriptJSONLEntries(entries []Entry) ([]byte, error) {
	return s.transcriptJSONLEntriesContext(context.Background(), entries)
}

func (s *Store) transcriptJSONLEntriesContext(ctx context.Context, entries []Entry) ([]byte, error) {
	var out bytes.Buffer
	if err := s.writeTranscriptJSONLEntries(ctx, s.db, &out, entries); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (s *Store) writeTranscriptJSONLEntries(ctx context.Context, q historyReader, out io.Writer, entries []Entry) error {
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		record := map[string]any{"entry": entry, "event_seq": entry.EventSeq()}
		var status struct{ Type, Path string }
		if entry.Kind == "status" && json.Unmarshal(entry.Content, &status) == nil && status.Type == "system_prompt" {
			prompt, err := readArtifact(status.Path, instructionSnapshotBytes)
			if err != nil {
				return err
			}
			record["instructions"] = string(prompt)
		}
		if entry.Kind == "tool_call" || entry.Kind == "tool_result" {
			var ref struct {
				CallID string `json:"call_id"`
			}
			if err := json.Unmarshal(entry.Content, &ref); err != nil {
				return err
			}
			var call, providerID, name string
			var request int64
			var version int
			if err := q.QueryRow("SELECT call_json,request_id,call_version,provider_call_id,name FROM tool_calls WHERE id=?", ref.CallID).Scan(&call, &request, &version, &providerID, &name); err != nil {
				return err
			}
			record["call"] = map[string]any{"id": ref.CallID, "request_id": request, "version": version, "provider_call_id": providerID, "name": name, "payload": json.RawMessage(call)}
			if entry.Kind == "tool_result" {
				var raw, md, delivered string
				var encoded sql.NullString
				// Only selected result entries expose delivery. Looking it up for
				// an intent would leak completions committed after the frozen cut.
				if err := q.QueryRow("SELECT r.record_json,r.markdown_json,c.result_json,c.delivery_json FROM tool_records r JOIN tool_calls c ON c.id=r.call_id WHERE r.entry_id=?", entry.ID).Scan(&raw, &md, &delivered, &encoded); err != nil {
					return err
				}
				record["tool_record"], record["presentation"] = json.RawMessage(raw), json.RawMessage(md)
				record["delivered_result"] = json.RawMessage(delivered)
				if entry.Visible || entry.Actor != "main" {
					if encoded.Valid {
						record["delivery"] = json.RawMessage(encoded.String)
					} else {
						record["delivery"] = resultdelivery.Delivery{Text: delivered}
					}
				}
			}
		}
		if err := enc.Encode(record); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// ArchiveActorTranscript freezes an actor's complete selected conversation in a
// private, immutable Markdown/JSONL pair under the session lineage. It includes
// original pre-compaction entries and previous assignments, not just summaries
// or the current model input. Copies are deduplicated by source event identity;
// sibling branches and unrelated actors are excluded. The returned path names
// Markdown; its exact JSONL companion is path + ".jsonl". A nonnil pending
// assistant message captures output that could not be committed to SQLite. It
// is appended as an explicitly uncommitted actor/message record, without a
// fabricated history entry ID or completion.
func (s *Store) ArchiveActorTranscript(session, actor string, pending *llm.Message) (string, error) {
	if strings.TrimSpace(actor) == "" {
		return "", fmt.Errorf(prompts.HistoryTranscriptActor)
	}
	if pending != nil && pending.Type != llm.TypeAssistant {
		return "", fmt.Errorf(prompts.HistoryTranscriptPendingRole)
	}
	v, err := s.Session(session)
	if err != nil {
		return "", err
	}
	entries, err := selectedActorEntries(context.Background(), s.db, session, actor, v.EntryTip, true)
	if err != nil {
		return "", err
	}
	text, err := s.transcriptEntries(fmt.Sprintf("Child conversation · %s", actor), entries)
	if err != nil {
		return "", err
	}
	exact, err := s.transcriptJSONLEntries(entries)
	if err != nil {
		return "", err
	}
	if pending != nil {
		captured, err := archiveMessageJSONL(actor, []llm.Message{*pending}, true)
		if err != nil {
			return "", err
		}
		exact = append(exact, captured...)
		body, err := json.Marshal(pending)
		if err != nil {
			return "", err
		}
		presentation, err := s.ExportText(Entry{Kind: "message", Content: body})
		if err != nil {
			return "", err
		}
		text = append(text, []byte(fmt.Sprintf("### Uncommitted assistant output\n\n%s\n\n", presentation))...)
	}
	return s.writeArchive(session, text, exact)
}

const transcriptOrigins = `SELECT e.id,coalesce(e.parent_id,0),coalesce(e.source_id,0),coalesce(e.file_tip_id,0),e.session_id,coalesce(e.turn_id,''),e.actor_id,e.kind,coalesce(e.role,''),e.model_visible,e.content_json,e.created_ms,coalesce(e.main_turn_id,''),coalesce(e.undo_owner_turn_id,'')
	FROM ancestry a CROSS JOIN entries selected CROSS JOIN entries e
	WHERE selected.id=a.id AND e.id=coalesce(selected.source_id,selected.id) `

// Capture selection belongs to the frozen audit cut, never a summary's
// predecessor cut: the latter can both miss late revisions and cross undo.
const transcriptAuditQuery = boundaryAncestry + transcriptOrigins + `
	AND e.kind='status' AND json_extract(e.content_json,'$.type')='presentation_stream'`

const actorBranchQuery = selectedAncestry + transcriptOrigins + `
	AND (e.actor_id=? OR e.kind='summary')
	AND (?=0 OR e.kind='summary' OR (e.kind='status' AND json_extract(e.content_json,'$.type')='actor_compacted'))
	AND (e.kind<>'status' OR json_extract(e.content_json,'$.type') IS NOT 'presentation_stream')`

func actorBranchWith(q historyReader, session string, tip int64, actor string, boundariesOnly bool) ([]Entry, error) {
	if err := validateHistoryTip(q, session, tip); err != nil {
		return nil, err
	}
	// Actor filtering must follow, not constrain, recursion: another actor's row
	// can connect two selected actor entries. Keep payloads out of the recursive
	// work table so unrelated messages and opaque state are never materialized.
	// CROSS JOIN pins ancestry -> selected -> canonical origin PK acquisition;
	// statistics must not make SQLite scan the shared entry_source index first.
	return transcriptRows(q, actorBranchQuery, tip, actor, boundariesOnly)
}

func transcriptRows(q historyReader, query string, args ...any) ([]Entry, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var entry Entry
		var content string
		if err := rows.Scan(&entry.ID, &entry.Parent, &entry.Source, &entry.FileTip, &entry.SessionID, &entry.TurnID, &entry.Actor, &entry.Kind, &entry.Role, &entry.Visible, &content, &entry.CreatedMS, &entry.MainTurnID, &entry.UndoOwnerTurnID); err != nil {
			return nil, err
		}
		entry.Content = json.RawMessage(content)
		out = append(out, entry)
	}
	return out, rows.Err()
}

// Export rejects existing targets and copies referenced snapshots into a sibling assets directory.
func (s *Store) Export(session, path string) error {
	path, e := filepath.Abs(path)
	if e != nil {
		return e
	}
	if _, e = os.Lstat(path); e == nil {
		return fmt.Errorf("export target exists")
	} else if !os.IsNotExist(e) {
		return e
	}
	sidecar := path + ".jsonl"
	if _, e = os.Lstat(sidecar); e == nil {
		return fmt.Errorf("export JSONL target exists")
	} else if !os.IsNotExist(e) {
		return e
	}
	assets := path + ".assets"
	if _, e = os.Lstat(assets); e == nil {
		return fmt.Errorf("export assets target exists")
	} else if !os.IsNotExist(e) {
		return e
	}
	v, e := s.Session(session)
	if e != nil {
		return e
	}
	data, e := s.Transcript(session, v.EntryTip)
	if e != nil {
		return e
	}
	exact, e := s.TranscriptJSONL(session, v.EntryTip)
	if e != nil {
		return e
	}
	if e = os.Mkdir(assets, 0700); e != nil {
		return e
	}
	ok := false
	sidecarCreated := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(assets)
			if sidecarCreated {
				_ = os.Remove(sidecar)
			}
		}
	}()
	lineage := filepath.Join(s.Root, "lineages", v.LineageID)
	e = filepath.WalkDir(lineage, func(source string, d fs.DirEntry, err error) error {
		if os.IsNotExist(err) && source == lineage {
			return nil
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(lineage, source)
		if err != nil {
			return err
		}
		target := filepath.Join(assets, rel)
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink in managed export assets: %s", source)
		}
		if d.IsDir() {
			return privatefile.PrivateDir(target)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("unsupported managed export asset: %s", source)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		raw, err := readArtifact(source, info.Size())
		if err != nil {
			return err
		}
		// Rewrite portable archive Markdown only. Exact JSONL, instructions and
		// source snapshots retain their original bytes.
		if strings.HasPrefix(filepath.ToSlash(rel), "compactions/") && !strings.HasSuffix(rel, ".jsonl") {
			relativeRoot, err := filepath.Rel(filepath.Dir(target), assets)
			if err != nil {
				return err
			}
			raw = []byte(strings.ReplaceAll(string(raw), lineage+string(filepath.Separator), relativeRoot+"/"))
		}
		return privatefile.AtomicFile(target, raw, 0600)
	})
	if e != nil {
		return e
	}
	data = []byte(strings.ReplaceAll(string(data), lineage+string(filepath.Separator), filepath.Base(assets)+"/"))
	sf, e := os.OpenFile(sidecar, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	sidecarCreated = true
	_, e = sf.Write(exact)
	if e == nil {
		e = sf.Sync()
	}
	if closeErr := sf.Close(); e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(data)
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		os.Remove(path)
		return e
	}
	ok = true
	return nil
}
