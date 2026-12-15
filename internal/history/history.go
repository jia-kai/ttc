// Package history stores immutable conversation trees and file-tool snapshots.
package history

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	ctxmgr "ttc/internal/context"
	"ttc/internal/filelock"
	"ttc/internal/history/migrate"
	"ttc/internal/llm"
	"ttc/internal/privatefile"
	"ttc/internal/prompts"
	"ttc/internal/render"
	"ttc/internal/resultdelivery"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

const schemaVersion = migrate.CurrentVersion

// Store serializes commits; callers must close it after stopping runtime workers.
type Store struct {
	db              *sql.DB
	Root            string
	mu              sync.Mutex
	useLock         *os.File            // Shared until Close; startup migration holds it exclusively.
	boundaryLayouts boundaryLayoutCache // Immutable readable indexes, separately synchronized.
	boundaryItems   boundaryItemCache   // Immutable per-item projection metadata.
}

// NewID returns a readable prefix and 16 URL-safe characters encoding 96 random bits.
func NewID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return prefix + "_" + base64.RawURLEncoding.EncodeToString(b[:])
}

// DataRoot uses an explicit TTC_DATA_DIR when present, otherwise an absolute XDG
// root or the user's home. Rail sets TTC_DATA_DIR to its shared data mount.
func DataRoot() (string, error) {
	if p := os.Getenv("TTC_DATA_DIR"); p != "" {
		if !filepath.IsAbs(p) {
			return "", errors.New("TTC_DATA_DIR must be absolute")
		}
		return filepath.Clean(p), nil
	}
	if p := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(p) {
		return filepath.Join(p, "ttc"), nil
	}
	h, e := os.UserHomeDir()
	return filepath.Join(h, ".local/share/ttc"), e
}

// Open initializes empty history or transactionally upgrades supported schemas.
// Current-version stores share a lifetime lock; upgrades require all stores closed.
// Older binaries without lifetime locking must be stopped before upgrading.
func Open(root string) (*Store, error) {
	return OpenWithProgress(root, nil)
}

// OpenWithProgress opens history like Open, reporting supported schema upgrades
// synchronously when report is non-nil. Reports describe work within an uncommitted
// transaction; only a successful return confirms the upgraded store is ready.
// Empty and current-version stores emit no progress. The callback must not use
// the store being opened, and library code does not print progress itself.
func OpenWithProgress(root string, report func(migrate.Progress)) (*Store, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err = privatefile.PrivateDir(root); err != nil {
		return nil, err
	}
	// SQLite's initial transition into WAL can return BUSY without invoking its
	// busy handler. Serialize connection/schema setup and fence exclusive-use
	// maintenance; normal session work does not hold this initialization lock.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lock, err := filelock.Acquire(ctx, filepath.Join(root, "history-init.lock"))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("history initialization or maintenance in progress; retry when finished: %w", err)
		}
		return nil, fmt.Errorf("initialize shared history: %w", err)
	}
	defer lock.Close()
	db, err := openDatabase(root)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, Root: root}
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		db.Close()
		return nil, err
	}
	if version != 0 && (version < migrate.MinimumVersion || version > schemaVersion) {
		db.Close()
		return nil, fmt.Errorf("incompatible history schema %d (support %d–%d)", version, migrate.MinimumVersion, schemaVersion)
	}
	usePath := filepath.Join(root, "history-use.lock")
	if version == schemaVersion {
		s.useLock, err = filelock.AcquireShared(ctx, usePath)
	} else {
		s.useLock, err = filelock.Acquire(ctx, usePath)
	}
	if err != nil {
		db.Close()
		if version == schemaVersion {
			return nil, fmt.Errorf("history maintenance in progress; retry when finished: %w", err)
		}
		return nil, fmt.Errorf("upgrade history: stop all TTC instances sharing this data directory: %w", err)
	}
	if _, err = db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		s.Close()
		return nil, err
	}
	if version == schemaVersion {
		return s, nil
	}
	err = s.transact(func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version == schemaVersion {
			return nil
		}
		if version != 0 {
			return migrate.Apply(tx, report)
		}
		var nonempty bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%')").Scan(&nonempty); err != nil {
			return err
		}
		if nonempty {
			return fmt.Errorf("incompatible history schema %d (require %d); select a new --data-dir", version, schemaVersion)
		}
		_, err := tx.Exec(schema)
		return err
	})
	if err != nil {
		db.Close()
		s.useLock.Close()
		return nil, err
	}
	// Keep the initialization lock held while downgrading, so no cooperating
	// opener can race the schema decision or slip in a different upgrade.
	if err := unix.Flock(int(s.useLock.Fd()), unix.LOCK_SH); err != nil {
		s.Close()
		return nil, fmt.Errorf("hold history lifetime lock: %w", err)
	}
	return s, nil
}

// openDatabase uses immediate transactions to serialize short commits across processes.
func openDatabase(root string) (*sql.DB, error) {
	path := filepath.Join(root, "history.sqlite")
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		info, err := os.Lstat(path + suffix)
		if err == nil && !info.Mode().IsRegular() {
			return nil, fmt.Errorf("history.sqlite%s must be a regular file, not a symlink", suffix)
		}
		if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat history.sqlite%s: %w", suffix, err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	err = f.Chmod(0600)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "_txlock=immediate"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, q := range []string{"PRAGMA busy_timeout=5000", "PRAGMA foreign_keys=ON", "PRAGMA synchronous=FULL"} {
		if _, err = db.Exec(q); err != nil {
			db.Close()
			return nil, err
		}
	}
	return db, nil
}

// Close closes history after runtime workers and maintenance have stopped.
// It must not run concurrently with any Store operation, including reclamation
// that temporarily converts the lifetime lock to exclusive use.
func (s *Store) Close() error {
	err := s.db.Close()
	if s.useLock != nil {
		err = errors.Join(err, s.useLock.Close())
		s.useLock = nil
	}
	return err
}
func n(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}
func textOrNil(v string) any {
	if v == "" {
		return nil
	}
	return v
}
func (s *Store) transact(fn func(*sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, e := s.db.Begin()
	if e != nil {
		return e
	}
	if e = fn(tx); e != nil {
		tx.Rollback()
		return e
	}
	return tx.Commit()
}

// StartSession atomically saves a new writable lineage, its first user turn and
// user message. The caller owns id before saving; errors leave no partial rows.
// It returns the turn and message entry IDs, without restoring workspace files.
func (s *Store) StartSession(id, path string, model llm.Selection, message llm.Message) (turn string, entry int64, err error) {
	if id == "" || !filepath.IsAbs(path) || message.Type != llm.TypeUserInput {
		return "", 0, errors.New("first session save requires an ID, absolute workspace path and user message")
	}
	wid := NewID("workspace")
	m, e := json.Marshal(model)
	if e != nil {
		return "", 0, e
	}
	content, e := json.Marshal(message)
	if e != nil {
		return "", 0, e
	}
	turn = NewID("turn")
	e = s.transact(func(tx *sql.Tx) error {
		if _, e := tx.Exec("INSERT INTO workspaces(id,path) VALUES(?,?) ON CONFLICT(path) DO NOTHING", wid, path); e != nil {
			return e
		}
		if e := tx.QueryRow("SELECT id FROM workspaces WHERE path=?", path).Scan(&wid); e != nil {
			return e
		}
		_, e := tx.Exec(`INSERT INTO sessions(id,workspace_id,lineage_id,name,name_source,model_json,last_activity_ms,metadata_json) VALUES(?,?,?,'New session','default',?,?,'{}')`, id, wid, id, string(m), time.Now().UnixMilli())
		if e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO turns(id,session_id,trigger,status,model_json,started_ms) VALUES(?,?,'user','running',?,?)`, turn, id, string(m), time.Now().UnixMilli()); e != nil {
			return e
		}
		if _, e := tx.Exec("UPDATE sessions SET metadata_json=json_set(metadata_json,'$.main_turn_id',?,'$.undo_owner_turn_id',?) WHERE id=?", turn, turn, id); e != nil {
			return e
		}
		entry, e = appendTx(tx, id, turn, "main", "message", "user", true, content, 0)
		return e
	})
	if e != nil {
		return "", 0, e
	}
	return turn, entry, nil
}

// RenameSession sets a human title of 1–60 characters. A manual name cannot be
// overwritten by a pending automatic naming request. Missing sessions fail.
func (s *Store) RenameSession(id, name string) error {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 60 || strings.IndexFunc(name, unicode.IsControl) >= 0 || !utf8.ValidString(name) {
		return errors.New("session name must be 1–60 characters without control characters")
	}
	return s.transact(func(tx *sql.Tx) error {
		result, err := tx.Exec("UPDATE sessions SET name=?,name_source='manual' WHERE id=?", name, id)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err == nil && count == 0 {
			return sql.ErrNoRows
		}
		return err
	})
}

// Session loads metadata without reviving transient handles.
func (s *Store) Session(id string) (Session, error) {
	var v Session
	var model string
	e := s.db.QueryRow(`SELECT id,workspace_id,lineage_id,name,read_only,coalesce(active_entry_id,0),coalesce(file_tip_id,0),coalesce(redo_entry_id,0),coalesce(undo_floor_id,0),model_json,last_activity_ms,coalesce(json_extract(metadata_json,'$.compaction_error'),'') FROM sessions WHERE id=?`, id).Scan(&v.ID, &v.WorkspaceID, &v.LineageID, &v.Name, &v.ReadOnly, &v.EntryTip, &v.FileTip, &v.RedoTip, &v.UndoFloor, &model, &v.LastActivityMS, &v.CompactionError)
	if e != nil {
		return v, e
	}
	e = json.Unmarshal([]byte(model), &v.Model)
	return v, e
}

const sessionListQuery = "SELECT s.id,s.workspace_id,s.lineage_id,s.name,s.read_only,coalesce(s.active_entry_id,0),coalesce(s.file_tip_id,0),coalesce(s.redo_entry_id,0),coalesce(s.undo_floor_id,0),s.model_json,s.last_activity_ms,coalesce(json_extract(s.metadata_json,'$.compaction_error'),'') FROM sessions s JOIN workspaces w ON w.id=s.workspace_id WHERE w.path=? ORDER BY s.last_activity_ms DESC,s.id LIMIT 100"

// Sessions returns up to 100 sessions belonging to the absolute workspace path, newest activity
// first, without scanning transcripts. Filtering before the limit keeps other
// workspaces from hiding sessions.
func (s *Store) Sessions(path string) ([]Session, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("session listing requires an absolute workspace path")
	}
	rows, err := s.db.Query(sessionListQuery, path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Session{}
	for rows.Next() {
		var v Session
		var model string
		if err := rows.Scan(&v.ID, &v.WorkspaceID, &v.LineageID, &v.Name, &v.ReadOnly, &v.EntryTip, &v.FileTip, &v.RedoTip, &v.UndoFloor, &model, &v.LastActivityMS, &v.CompactionError); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(model), &v.Model); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// BeginTurn records the start checkpoint and frozen selection before model work.
func (s *Store) BeginTurn(session, trigger string, model llm.Selection) (string, error) {
	id, _, err := s.AdmitTurn(session, trigger, model, nil)
	return id, err
}

// AdmitTurn commits a main checkpoint and optional human instruction atomically.
// Call while owning the workspace admission gate so file mutations cannot cross it.
func (s *Store) AdmitTurn(session, trigger string, model llm.Selection, message *llm.Message) (string, int64, error) {
	if message != nil && (trigger != "user" || message.Type != llm.TypeUserInput) {
		return "", 0, errors.New("only user turns accept a human instruction")
	}
	id := NewID("turn")
	var entry int64
	m, _ := json.Marshal(model)
	e := s.transact(func(tx *sql.Tx) error {
		var ro bool
		if e := tx.QueryRow("SELECT read_only FROM sessions WHERE id=?", session).Scan(&ro); e != nil {
			return e
		}
		if ro {
			return errors.New(prompts.HistorySessionReadOnly)
		}
		_, e := tx.Exec(`INSERT INTO turns(id,session_id,trigger,start_entry_id,start_file_tip_id,status,model_json,started_ms) SELECT ?,id,?,active_entry_id,file_tip_id,'running',?,? FROM sessions WHERE id=?`, id, trigger, string(m), time.Now().UnixMilli(), session)
		if e != nil {
			return e
		}
		if _, e = tx.Exec("UPDATE sessions SET metadata_json=json_set(metadata_json,'$.main_turn_id',?) WHERE id=?", id, session); e != nil {
			return e
		}
		if trigger == "user" {
			if _, e = tx.Exec("UPDATE sessions SET metadata_json=json_set(metadata_json,'$.undo_owner_turn_id',?) WHERE id=?", id, session); e != nil {
				return e
			}
		}
		if message != nil {
			b, err := json.Marshal(message)
			if err != nil {
				return err
			}
			entry, e = appendTx(tx, session, id, "main", "message", "user", true, b, 0)
		}
		return e
	})
	return id, entry, e
}

// FinishTurn records a terminal status; it never resends a failed request.
func (s *Store) FinishTurn(id, status string) error {
	return s.transact(func(tx *sql.Tx) error {
		var session, actor string
		if err := tx.QueryRow("SELECT session_id,actor_id FROM turns WHERE id=?", id).Scan(&session, &actor); err != nil {
			return err
		}
		result, err := tx.Exec("UPDATE turns SET status=?,finished_ms=? WHERE id=? AND status='running'", status, time.Now().UnixMilli(), id)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil || count == 0 {
			return err
		}
		b, _ := json.Marshal(map[string]any{"type": "turn_finished", "status": status})
		if _, err = appendTx(tx, session, id, actor, "status", "", false, b, 0); err != nil {
			return err
		}
		if actor == "main" {
			_, err = tx.Exec("UPDATE sessions SET metadata_json=json_remove(metadata_json,'$.main_turn_id') WHERE id=? AND json_extract(metadata_json,'$.main_turn_id')=?", session, id)
		}
		return err
	})
}
func appendTx(tx *sql.Tx, session, turn, actor, kind, role string, visible bool, data json.RawMessage, source int64) (int64, error) {
	if !json.Valid(data) {
		return 0, errors.New(prompts.HistoryInvalidJSON)
	}
	if kind == "message" || kind == "summary" {
		var message llm.Message
		if err := json.Unmarshal(data, &message); err != nil {
			return 0, fmt.Errorf(prompts.HistoryDecodeCanonicalMessage, kind, err)
		}
		if message.Role() != role {
			return 0, fmt.Errorf(prompts.HistoryMessageIndexedRole, message.Type, message.Role(), role)
		}
	}
	var parent, tip sql.NullInt64
	var ro bool
	if e := tx.QueryRow(`SELECT active_entry_id,file_tip_id,read_only FROM sessions WHERE id=?`, session).Scan(&parent, &tip, &ro); e != nil {
		return 0, e
	}
	if ro {
		return 0, errors.New(prompts.HistorySessionReadOnly)
	}
	var mainTurn, undoOwner sql.NullString
	if e := tx.QueryRow("SELECT json_extract(metadata_json,'$.main_turn_id'),json_extract(metadata_json,'$.undo_owner_turn_id') FROM sessions WHERE id=?", session).Scan(&mainTurn, &undoOwner); e != nil {
		return 0, e
	}
	if source != 0 {
		if e := tx.QueryRow("SELECT main_turn_id,undo_owner_turn_id FROM entries WHERE id=?", source).Scan(&mainTurn, &undoOwner); e != nil {
			return 0, e
		}
	}
	r, e := tx.Exec(`INSERT INTO entries(session_id,parent_id,source_id,turn_id,main_turn_id,undo_owner_turn_id,actor_id,kind,role,model_visible,content_json,file_tip_id,created_ms) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, session, parent, n(source), textOrNil(turn), mainTurn, undoOwner, actor, kind, textOrNil(role), visible, string(data), tip, time.Now().UnixMilli())
	if e != nil {
		return 0, e
	}
	id, e := r.LastInsertId()
	if e != nil {
		return 0, e
	}
	_, e = tx.Exec("UPDATE sessions SET active_entry_id=?,redo_entry_id=NULL,last_activity_ms=? WHERE id=?", id, time.Now().UnixMilli(), session)
	return id, e
}

// Append adds one node to the selected branch in a short transaction.
func (s *Store) Append(session, turn, actor, kind, role string, visible bool, data any) (int64, error) {
	b, e := json.Marshal(data)
	if e != nil {
		return 0, e
	}
	var id int64
	e = s.transact(func(tx *sql.Tx) error {
		var e error
		id, e = appendTx(tx, session, turn, actor, kind, role, visible, b, 0)
		return e
	})
	return id, e
}

// Branch returns selected ancestry through tip (zero means the session's tip).
// Physical identity/content are unchanged; inherited entries have fork-local
// model visibility and a zero restoration file baseline.
func (s *Store) Branch(session string, tip int64) ([]Entry, error) {
	return branchWith(s.db, session, tip, false)
}

// selectedAncestry follows only physical parents, including a fork's frozen
// base. Always filter actors or presentation rows after selecting the branch.
const selectedAncestry = `WITH RECURSIVE ancestry(id,parent_id) AS (
	SELECT id,parent_id FROM entries WHERE id=?
	UNION ALL SELECT e.id,e.parent_id FROM ancestry a CROSS JOIN entries e WHERE e.id=a.parent_id AND e.id<a.id
) `

// branchWith traverses lightweight ancestry links before acquiring entry bodies.
// visibleOnly filters the final acquisition, never the ancestry traversal. The
// CROSS JOIN keeps acquisition driven by ancestry IDs, not a scan of all entries.
func branchWith(q historyReader, session string, tip int64, visibleOnly bool) ([]Entry, error) {
	if tip == 0 {
		if e := q.QueryRow("SELECT coalesce(active_entry_id,0) FROM sessions WHERE id=?", session).Scan(&tip); e != nil {
			return nil, e
		}
	} else if err := validateHistoryTip(q, session, tip); err != nil {
		return nil, err
	}
	rows, e := q.Query(selectedAncestry+`SELECT e.id,coalesce(e.parent_id,0),coalesce(e.source_id,0),coalesce(e.file_tip_id,0),
		e.session_id,coalesce(e.turn_id,''),e.actor_id,e.kind,coalesce(e.role,''),e.model_visible,
		CASE WHEN ?=1 AND e.session_id<>? AND e.kind='message' THEN `+forkCanonicalJSON+` ELSE e.content_json END,
		e.created_ms,coalesce(e.main_turn_id,''),coalesce(e.undo_owner_turn_id,'')
		FROM ancestry a CROSS JOIN entries e WHERE e.id=a.id AND (?=0 OR e.model_visible=1) ORDER BY e.id`, tip, visibleOnly, session, visibleOnly)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []Entry
	var bodies []int64
	indices := map[int64]int{}
	for rows.Next() {
		var v Entry
		var content string
		if e = rows.Scan(&v.ID, &v.Parent, &v.Source, &v.FileTip, &v.SessionID, &v.TurnID, &v.Actor, &v.Kind, &v.Role, &v.Visible, &content, &v.CreatedMS, &v.MainTurnID, &v.UndoOwnerTurnID); e != nil {
			return nil, e
		}
		v.Content = json.RawMessage(content)
		if v.Parent >= v.ID {
			return nil, fmt.Errorf("invalid history parent #%d for #%d", v.Parent, v.ID)
		}
		if err := projectForkEntry(session, &v); err != nil {
			return nil, err
		}
		if visibleOnly && !v.Visible {
			continue
		}
		if visibleOnly && v.SessionID != session && v.Kind == "message" {
			// Classification never transfers inherited runtime bodies. Only rows
			// surviving the canonical decoder acquire their exact original bytes.
			bodies = append(bodies, v.ID)
			indices[v.ID] = len(out)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(bodies) != 0 {
		encoded, err := json.Marshal(bodies)
		if err != nil {
			return nil, err
		}
		rows, err := q.Query(`SELECT e.id,e.content_json FROM json_each(?) selected CROSS JOIN entries e ON e.id=selected.value`, string(encoded))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		count := 0
		for rows.Next() {
			var id int64
			var content string
			if err := rows.Scan(&id, &content); err != nil {
				return nil, err
			}
			out[indices[id]].Content = json.RawMessage(content)
			count++
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if count != len(bodies) {
			return nil, errors.New(prompts.HistoryTranscriptTip)
		}
	}
	return out, nil
}

// Messages projects only model-visible canonical messages, including original
// tool text regardless of scratch availability.
// Main human inputs carry their original admission timestamp and source, including
// across continuations; runtime notices and immutable stored entries are unchanged.
func (s *Store) Messages(session string) ([]llm.Message, error) {
	return messagesWith(s.db, session, 0)
}

// MessagesAt projects the immutable ancestry ending at tip, excluding later
// arrivals even if the session advances before projection. Zero selects the
// current tip, as in Messages; negative tips are rejected.
func (s *Store) MessagesAt(session string, tip int64) ([]llm.Message, error) {
	if tip < 0 {
		return nil, errors.New(prompts.HistoryTranscriptNegativeTip)
	}
	return messagesWith(s.db, session, tip)
}

func messagesWith(q historyReader, session string, tip int64) ([]llm.Message, error) {
	entries, e := branchWith(q, session, tip, true)
	if e != nil {
		return nil, e
	}
	metadata, e := inputMetadataWith(q, entries)
	if e != nil {
		return nil, e
	}
	out := make([]llm.Message, 0, len(entries))
	for _, v := range entries {
		if !v.Visible {
			continue
		}
		if v.Kind == "tool_result" {
			var ref struct {
				CallID string           `json:"call_id"`
				Files  []llm.BinaryFile `json:"files,omitempty"`
			}
			if e = json.Unmarshal(v.Content, &ref); e != nil {
				return nil, e
			}
			var pcid, name string
			var encoded, result sql.NullString
			if e = q.QueryRow(`SELECT provider_call_id,name,delivery_json,
 CASE WHEN delivery_json IS NULL OR name='subagent' THEN result_json END
 FROM tool_calls WHERE id=? AND result_json IS NOT NULL`, ref.CallID).Scan(&pcid, &name, &encoded, &result); e != nil {
				return nil, e
			}
			delivery, err := decodeToolDelivery(encoded, result.String)
			if err != nil {
				return nil, fmt.Errorf(prompts.HistoryToolDeliveryEntry, v.ID, err)
			}
			out = append(out, llm.Message{Type: llm.TypeToolResult, CallID: pcid, Content: delivery.Text, Files: ref.Files,
				ToolFinishEventSeq: ToolFinishEventSeq(name, json.RawMessage(result.String))})
		} else {
			var m llm.Message
			if e = json.Unmarshal(v.Content, &m); e != nil {
				return nil, e
			}
			m, e = enrichInput(metadata, v, m)
			if e != nil {
				return nil, e
			}
			out = append(out, m)
		}
	}
	out = orderedToolResults(out)
	if err := ctxmgr.ValidateRetainedInputs(out); err != nil {
		return nil, err
	}
	return out, nil
}

// orderedToolResults keeps canonical call order while entry rows retain actual
// completion chronology. Missing results stay missing until callers settle them.
func orderedToolResults(messages []llm.Message) []llm.Message {
	for i, m := range messages {
		if m.Type != llm.TypeAssistant || len(m.Calls) < 2 {
			continue
		}
		end := i + 1
		for end < len(messages) && messages[end].Type == llm.TypeToolResult {
			end++
		}
		if end-i-1 < 2 {
			continue
		}
		results := map[string]llm.Message{}
		for _, r := range messages[i+1 : end] {
			results[r.CallID] = r
		}
		position := i + 1
		for _, call := range m.Calls {
			if r, ok := results[call.ID]; ok {
				messages[position] = r
				position++
			}
		}
	}
	return messages
}

// StartRequest persists uncertain request state before network I/O.
func (s *Store) StartRequest(session, turn, actor, purpose string, model llm.Selection) (id int64, err error) {
	m, err := json.Marshal(model)
	if err != nil {
		return 0, err
	}
	err = s.transact(func(tx *sql.Tx) error {
		var cutoff int64
		if err := tx.QueryRow("SELECT coalesce(max(id),0) FROM entries").Scan(&cutoff); err != nil {
			return err
		}
		result, err := tx.Exec(`INSERT INTO model_requests(session_id,turn_id,actor_id,purpose,model_json,status,event_cutoff,created_ms) VALUES(?,?,?,?,?,'running',?,?)`, session, textOrNil(turn), actor, purpose, string(m), cutoff, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		id, err = result.LastInsertId()
		if err != nil {
			return err
		}
		b, _ := json.Marshal(map[string]any{"type": "request_admitted", "request_id": id, "event_cutoff": cutoff, "purpose": purpose})
		entry, err := appendTx(tx, session, turn, actor, "status", "", false, b, 0)
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE model_requests SET admission_entry_id=? WHERE id=?", entry, id)
		return err
	})
	return id, err
}

// FinishRequest commits terminal request metadata and its chronological event.
// Attempt diagnostics live only in the immutable event so exact transcript
// exports preserve failures without needing the live model_requests table.
func (s *Store) FinishRequest(id int64, completion RequestCompletion) error {
	if err := completion.validate(); err != nil {
		return err
	}
	event, err := json.Marshal(struct {
		Type      string `json:"type"`
		RequestID int64  `json:"request_id"`
		RequestCompletion
	}{"request_finished", id, completion})
	if err != nil {
		return err
	}
	var usageJSON any
	if usage := completion.usage(); usage != nil {
		encoded, err := json.Marshal(usage)
		if err != nil {
			return err
		}
		usageJSON = string(encoded)
	}
	return s.transact(func(tx *sql.Tx) error {
		var session, turn, actor string
		if err := tx.QueryRow("SELECT session_id,coalesce(turn_id,''),actor_id FROM model_requests WHERE id=?", id).Scan(&session, &turn, &actor); err != nil {
			return err
		}
		if err := tx.QueryRow(`WITH RECURSIVE successors AS (
            SELECT id,read_only FROM sessions WHERE id=?
            UNION ALL SELECT s.id,s.read_only FROM sessions s JOIN successors p ON s.predecessor_id=p.id
        ) SELECT id FROM successors WHERE read_only=0`, session).Scan(&session); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE model_requests SET status=? WHERE id=?", completion.Status, id); err != nil {
			return err
		}
		entry, err := appendTx(tx, session, turn, actor, "status", "", false, event, 0)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO request_observations(completion_entry_id,request_id,admission_entry_id,system_prompt_entry_id,status,usage_json,checkpoint_json)
			SELECT ?,id,admission_entry_id,system_prompt_entry_id,?,?,json_extract(input_json,'$.input_estimate') FROM model_requests WHERE id=?`, entry, completion.Status, usageJSON, id)
		return err
	})
}

// CallIntent commits validated or invalid input before execution begins.
func (s *Store) CallIntent(session, turn, actor string, request int64, c llm.ToolCall) (string, error) {
	id := NewID("call")
	if !json.Valid(c.Arguments) {
		return "", errors.New(prompts.HistoryToolArguments)
	}
	e := s.transact(func(tx *sql.Tx) error {
		_, e := tx.Exec(`INSERT INTO tool_calls(id,session_id,request_id,provider_call_id,actor_id,name,call_version,call_json) VALUES(?,?,?,?,?,?,1,?)`, id, session, request, c.ID, actor, c.Name, string(c.Arguments))
		if e != nil {
			return e
		}
		b, _ := json.Marshal(map[string]string{"call_id": id})
		_, e = appendTx(tx, session, turn, actor, "tool_call", "", false, b, 0)
		return e
	})
	return id, e
}

// CallResult atomically commits the exact model delivery and its corresponding
// structured result/files separately from immutable execution evidence and
// presentation. Omit delivery to use the structured JSON verbatim as legacy
// model text. visible governs main replay, not delivery to isolated actors.
// Original attachment bytes remain in a disposable cache, not in history.
func (s *Store) CallResult(session, turn, actor, call string, result json.RawMessage, files []llm.BinaryFile, record any, md render.Markdown, visible bool, delivery ...resultdelivery.Delivery) (int64, error) {
	var encoded any
	switch len(delivery) {
	case 0:
	case 1:
		if !utf8.ValidString(delivery[0].Text) {
			return 0, errors.New(prompts.HistoryToolDeliveryUTF8)
		}
		data, err := json.Marshal(delivery[0])
		if err != nil {
			return 0, err
		}
		encoded = string(data)
	default:
		return 0, errors.New(prompts.HistoryToolDeliveryCount)
	}
	b, e := json.Marshal(record)
	if e != nil {
		return 0, e
	}
	m, e := json.Marshal(md)
	if e != nil {
		return 0, e
	}
	var entry int64
	err := s.transact(func(tx *sql.Tx) error {
		_, e := tx.Exec("UPDATE tool_calls SET result_json=?,delivery_json=? WHERE id=?", string(result), encoded, call)
		if e != nil {
			return e
		}
		ref, err := json.Marshal(struct {
			CallID string           `json:"call_id"`
			Files  []llm.BinaryFile `json:"files,omitempty"`
		}{call, files})
		if err != nil {
			return err
		}
		id, e := appendTx(tx, session, turn, actor, "tool_result", "tool", visible, ref, 0)
		if e != nil {
			return e
		}
		entry = id
		_, e = tx.Exec("INSERT INTO tool_records(entry_id,call_id,version,record_json,markdown_json) VALUES(?,?,1,?,?)", id, call, string(b), string(m))
		return e
	})
	return entry, err
}

// Artifact durably saves immutable private bytes under the session's lineage.
func (s *Store) Artifact(session, category string, data []byte) (string, error) {
	v, e := s.Session(session)
	if e != nil {
		return "", e
	}
	return s.artifactInLineage(v.LineageID, category, data)
}

// artifactInLineage avoids a database lookup while publishing prepared metadata
// inside a transaction. Callers must have validated the session lineage.
func (s *Store) artifactInLineage(lineage, category string, data []byte) (string, error) {
	if strings.ContainsAny(category, "/\\.") {
		return "", errors.New(prompts.HistoryArtifactCategory)
	}
	dir := filepath.Join(s.Root, "lineages", lineage, category)
	if e := privatefile.PrivateDir(dir); e != nil {
		return "", e
	}
	h := sha256.Sum256(data)
	p := filepath.Join(dir, hex.EncodeToString(h[:]))
	if old, e := readArtifact(p, int64(len(data))); e == nil {
		if sha256.Sum256(old) != h {
			return "", errors.New(prompts.HistoryArtifactConflict)
		}
		return p, nil
	} else if !os.IsNotExist(e) {
		return "", fmt.Errorf(prompts.HistoryArtifactRead, e)
	}
	if e := privatefile.AtomicFile(p, data, 0600); e != nil {
		return "", e
	}
	return p, nil
}

// Ping validates storage availability with cancellation.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// RecordSystemPrompt stores the exact instruction snapshot as an inspectable UI
// entry without clearing redo: an instruction refresh is not a user action.
// Authentication never belongs in this prompt or its artifact.
func (s *Store) RecordSystemPrompt(session, turn, actor string, request int64, prompt string) (int64, error) {
	if len(prompt) > instructionSnapshotBytes {
		return 0, errors.New(prompts.HistorySystemPromptTooLarge)
	}
	path, e := s.Artifact(session, "prompts", []byte(prompt))
	if e != nil {
		return 0, e
	}
	content, e := json.Marshal(map[string]any{"type": "system_prompt", "request_id": request, "path": path, "label": "System prompt · inspect"})
	if e != nil {
		return 0, e
	}
	var id int64
	e = s.transact(func(tx *sql.Tx) error {
		var redo sql.NullInt64
		if e := tx.QueryRow("SELECT redo_entry_id FROM sessions WHERE id=?", session).Scan(&redo); e != nil {
			return e
		}
		var e error
		id, e = appendTx(tx, session, turn, actor, "status", "", false, content, 0)
		if e != nil {
			return e
		}
		if request > 0 {
			if _, e = tx.Exec("UPDATE model_requests SET system_prompt_entry_id=? WHERE id=?", id, request); e != nil {
				return e
			}
		}
		_, e = tx.Exec("UPDATE sessions SET redo_entry_id=? WHERE id=?", redo, session)
		return e
	})
	return id, e
}

// Assistant commits a response and all call intents in the same transaction.
// A crash can never leave emitted assistant calls without recoverable intent rows.
func (s *Store) Assistant(session, turn, actor string, request int64, message llm.Message) (int64, []string, error) {
	message.RequestID = request
	data, e := json.Marshal(message)
	if e != nil {
		return 0, nil, e
	}
	var entry int64
	ids := make([]string, 0, len(message.Calls))
	e = s.transact(func(tx *sql.Tx) error {
		var e error
		entry, e = appendTx(tx, session, turn, actor, "message", "assistant", actor == "main", data, 0)
		if e != nil {
			return e
		}
		for _, c := range message.Calls {
			if !json.Valid(c.Arguments) {
				return errors.New(prompts.HistoryAssistantArguments)
			}
			id := NewID("call")
			if _, e = tx.Exec(`INSERT INTO tool_calls(id,session_id,request_id,provider_call_id,actor_id,name,call_version,call_json) VALUES(?,?,?,?,?,?,1,?)`, id, session, request, c.ID, actor, c.Name, string(c.Arguments)); e != nil {
				return e
			}
			ref, _ := json.Marshal(map[string]string{"call_id": id})
			if _, e = appendTx(tx, session, turn, actor, "tool_call", "", false, ref, 0); e != nil {
				return e
			}
			ids = append(ids, id)
		}
		return nil
	})
	return entry, ids, e
}
