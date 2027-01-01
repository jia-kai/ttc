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
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"ttc/internal/history/archive"
	"ttc/internal/history/references"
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
	var out bytes.Buffer
	if err := s.writeTranscriptEntries(context.Background(), s.db, &out, name, entries, nil); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (s *Store) writeTranscriptEntries(ctx context.Context, q historyReader, out io.Writer, name string, entries []Entry, links map[string]string) error {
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
		var child struct {
			Type           string
			ChildID        string `json:"child_id"`
			TurnID         string `json:"child_turn_id"`
			TranscriptPath string `json:"transcript_path"`
		}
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
				if json.Unmarshal([]byte(message.Content), &child) == nil && child.Type == "child_turn_finished" {
					kind = "subagent response"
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
			if err := json.Unmarshal([]byte(result), &child); err != nil {
				return err
			}
			kind = "subagent response"
		}
		if kind == "subagent response" {
			actor = child.ChildID
			if actor == "" {
				actor = "subagent"
			}
			// A delivery records the path at publication time. Resolve the
			// portable pair by assignment, without touching exact records.
			if target := links[child.TurnID]; target != "" && child.TranscriptPath != "" {
				text = strings.ReplaceAll(text, child.TranscriptPath, target)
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
		// Only legacy foreground launches carried an answer in the tool result.
		var call struct {
			Background bool   `json:"background"`
			Action     string `json:"action"`
		}
		if json.Unmarshal([]byte(subagentCall), &call) == nil && (call.Action != "" || call.Background) {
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
			var report sql.NullString
			if err := q.QueryRow(`SELECT `+finishAnswerSQL+` FROM entries e WHERE id=?`, response).Scan(&report); err != nil {
				return "", err
			}
			if report.Valid {
				return completion.text(report.String), nil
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
// Each capture_base64 contains the original provider bytes. Linked captures
// are included without expanding summarized messages.
// Pending calls never acquire a result committed after that cut.
func (s *Store) TranscriptJSONL(session string, tip int64) ([]byte, error) {
	entries, err := s.Branch(session, tip)
	if err != nil {
		return nil, err
	}
	entries, err = s.withLinkedCaptures(entries)
	if err != nil {
		return nil, err
	}
	return s.transcriptJSONLEntries(entries)
}

func (s *Store) withLinkedCaptures(entries []Entry) ([]Entry, error) {
	// Linked captures predate the continuation's root. The physical branch
	// already includes every newer capture, including any after the handoff.
	if len(entries) != 0 && entries[0].Kind == "summary" {
		audit, err := transcriptRows(s.db, transcriptAuditQuery+` AND selected.id<? ORDER BY e.id`, entries[len(entries)-1].ID, entries[0].ID)
		if err != nil {
			return nil, err
		}
		entries = append(audit, entries...)
	}
	return entries, nil
}

func (s *Store) transcriptJSONLEntries(entries []Entry) ([]byte, error) {
	var out bytes.Buffer
	if err := s.writeTranscriptJSONLEntries(context.Background(), s.db, &out, entries); err != nil {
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
		if entry.Kind == "status" {
			var status struct{ Type string }
			if err := json.Unmarshal(entry.Content, &status); err != nil {
				return err
			}
			switch status.Type {
			case "system_prompt":
				var prompt promptRecord
				if err := json.Unmarshal(entry.Content, &prompt); err != nil {
					return err
				}
				data, err := s.cas.Get(prompt.ObjectID, instructionSnapshotBytes)
				if err != nil {
					return err
				}
				record["instructions"] = string(data)
			case "presentation_stream":
				var capture boundaryRecord
				if err := json.Unmarshal(entry.Content, &capture); err != nil {
					return err
				}
				// Preserve whitespace, invalid UTF-8 and non-JSON captures verbatim.
				data, err := s.readBoundaryAll(ctx, capture.Raw)
				if err != nil {
					return err
				}
				record["capture_base64"] = data
			}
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
// private, immutable Markdown/JSONL pair and publishes readable copies. It includes
// original pre-compaction entries and previous assignments, not just summaries
// or the current model input. Copies are deduplicated by source event identity;
// sibling branches and unrelated actors are excluded. A nonnil pending
// assistant message captures output that could not be committed to SQLite. It
// is appended as an explicitly uncommitted actor/message record, without a
// fabricated history entry ID or completion.
func (s *Store) ArchiveActorTranscript(session, actor string, pending *llm.Message) (TranscriptArchive, error) {
	if strings.TrimSpace(actor) == "" {
		return TranscriptArchive{}, fmt.Errorf(prompts.HistoryTranscriptActor)
	}
	if pending != nil && pending.Type != llm.TypeAssistant {
		return TranscriptArchive{}, fmt.Errorf(prompts.HistoryTranscriptPendingRole)
	}
	v, err := s.Session(session)
	if err != nil {
		return TranscriptArchive{}, err
	}
	ctx := context.Background()
	entries, err := selectedActorEntries(ctx, s.db, session, actor, v.EntryTip, true)
	if err != nil {
		return TranscriptArchive{}, err
	}
	var text, exact bytes.Buffer
	if err := s.writeTranscriptEntries(ctx, s.db, &text, fmt.Sprintf("Child conversation · %s", actor), entries, nil); err != nil {
		return TranscriptArchive{}, err
	}
	if err := s.writeTranscriptJSONLEntries(ctx, s.db, &exact, entries); err != nil {
		return TranscriptArchive{}, err
	}
	if pending != nil {
		if err := json.NewEncoder(&exact).Encode(struct {
			Actor       string       `json:"actor"`
			Message     *llm.Message `json:"message"`
			Uncommitted bool         `json:"uncommitted"`
		}{actor, pending, true}); err != nil {
			return TranscriptArchive{}, err
		}
		body, err := json.Marshal(pending)
		if err != nil {
			return TranscriptArchive{}, err
		}
		presentation, err := s.ExportText(Entry{Kind: "message", Content: body})
		if err != nil {
			return TranscriptArchive{}, err
		}
		if _, err := fmt.Fprintf(&text, "### Uncommitted assistant output\n\n%s\n\n", presentation); err != nil {
			return TranscriptArchive{}, err
		}
	}
	return s.writeArchive(text.Bytes(), exact.Bytes())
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

// exportAssets copies only immutable inputs named by the cut, never storage
// internals, unrelated branches or caller-modifiable transcript copies.
func (s *Store) exportAssets(assets string, entries []Entry) (map[string]string, error) {
	written := make(map[string]bool)
	copyBlob := func(category, name, id string, limit int64) error {
		dir := filepath.Join(assets, category)
		path := filepath.Join(dir, name)
		if written[path] {
			return nil
		}
		// CAS validates the ID before it can become a filesystem name.
		data, err := s.cas.Get(id, limit)
		if err != nil {
			return err
		}
		if err := privatefile.PrivateDir(dir); err != nil {
			return err
		}
		if err := privatefile.AtomicFile(path, data, 0600); err != nil {
			return err
		}
		written[path] = true
		return nil
	}
	links := make(map[string]string)
	for _, entry := range entries {
		if entry.Kind != "status" {
			continue
		}
		var status struct {
			Type  string
			Paths json.RawMessage
		}
		if err := json.Unmarshal(entry.Content, &status); err != nil {
			return nil, err
		}
		switch status.Type {
		case "system_prompt":
			var prompt promptRecord
			if err := json.Unmarshal(entry.Content, &prompt); err != nil {
				return nil, err
			}
			if err := copyBlob("prompts", prompt.ObjectID, prompt.ObjectID, instructionSnapshotBytes); err != nil {
				return nil, err
			}
		case "file_changed":
			if err := references.Snapshots(status.Paths, func(id string) error {
				return copyBlob("snapshots", id, id, 8<<20) // workspace.MaxFileBytes
			}); err != nil {
				return nil, err
			}
		case "child_turn_finished", "runtime_event":
			body, err := childNoticeSourceBody(entry)
			if err != nil {
				return nil, err
			}
			var finish ChildFinish
			if err := json.Unmarshal(body, &finish); err != nil {
				return nil, err
			}
			if finish.Type != "child_turn_finished" || finish.TranscriptID == "" && finish.TranscriptJSONLID == "" {
				continue
			}
			name, err := archive.Name(finish.TranscriptID, finish.TranscriptJSONLID)
			if err != nil {
				return nil, err
			}
			if err := copyBlob("transcripts", name, finish.TranscriptID, math.MaxInt); err != nil {
				return nil, err
			}
			if err := copyBlob("transcripts", name+".jsonl", finish.TranscriptJSONLID, math.MaxInt); err != nil {
				return nil, err
			}
			if finish.TurnID != "" {
				links[finish.TurnID] = filepath.Join(filepath.Base(assets), "transcripts", name)
			}
		}
	}
	return links, nil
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
	entries, e := s.Branch(session, v.EntryTip)
	if e != nil {
		return e
	}
	exact, e := s.withLinkedCaptures(entries)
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
	links, e := s.exportAssets(assets, entries)
	if e != nil {
		return e
	}
	e = writeExportFile(sidecar, func(w io.Writer) error {
		return s.writeTranscriptJSONLEntries(context.Background(), s.db, w, exact)
	})
	if e != nil {
		return e
	}
	sidecarCreated = true
	e = writeExportFile(path, func(w io.Writer) error {
		return s.writeTranscriptEntries(context.Background(), s.db, w, v.Name, entries, links)
	})
	ok = e == nil
	return e
}

func writeExportFile(path string, write func(io.Writer) error) error {
	f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	e = write(f)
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
	return nil
}
