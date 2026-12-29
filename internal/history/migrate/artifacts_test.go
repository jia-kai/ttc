package migrate

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ttc/internal/cas"
	"ttc/internal/history/capture"
	"ttc/internal/history/references"
)

func artifactFixture(t *testing.T) (*sql.DB, string, *cas.Store) {
	t.Helper()
	db := fixture(t)
	tx := transaction(t, db)
	for _, step := range upgrades("", nil) {
		if step.from == 17 {
			break
		}
		if err := step.run(tx, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", step.from+1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "data")
	objects, err := cas.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { objects.Close() })
	return db, dir, objects
}

func TestSchema17ArtifactRoots(t *testing.T) {
	db, root, objects := artifactFixture(t)
	prompt := writeCaptureFile(t, root, "prompts", "instructions")
	before := writeCaptureFile(t, root, "snapshots", "before")
	after := writeCaptureFile(t, root, "snapshots", "after")
	chunk := filepath.Base(writeCaptureFile(t, root, "boundarychunks", "π"))
	manifest := writeCaptureFile(t, root, "boundaryraw", fmt.Sprintf(`{"bytes":2,"chars":1,"sha256":%q,"chunks":[{"hash":%q,"bytes":2,"chars":1}]}`, chunk, chunk))
	items := writeCaptureFile(t, root, "boundaryitems", fmt.Sprintf(`[{"section":"Input","name":"message","hash":%q,"readable":%q,"expanded":%q,"json":%q}]`, chunk, manifest, manifest, manifest))
	paths := fmt.Sprintf(`[{"path":"/project/source","before":{"exists":true,"hash":%q,"blob":%q},"after":{"exists":true,"hash":%q,"blob":%q},"applied":true}]`, filepath.Base(before), before, filepath.Base(after), after)
	exec(t, db, `UPDATE file_changes SET paths_json=?`, paths)
	observationEvent(t, db, 101, "old", "main", fmt.Sprintf(`{"type":"system_prompt","path":%q,"request_id":1}`, prompt), 0)
	observationEvent(t, db, 102, "old", "main", fmt.Sprintf(`{"type":"file_changed","paths":%s}`, paths), 0)
	observationEvent(t, db, 103, "old", "main", fmt.Sprintf(`{"type":"presentation_stream","raw":%q,"readable":%q,"expanded":%q,"json":%q,"items":%q}`, manifest, manifest, manifest, manifest, items), 0)
	const md, exact = "### Child\n", "{\"message\":\"exact\"}\n"
	path := filepath.Join(root, "lineages", "sample", "compactions", captureID(md+exact)+".md")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	for suffix, data := range map[string]string{"": md, ".jsonl": exact} {
		if err := os.WriteFile(path+suffix, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	body := fmt.Sprintf(`{"type":"child_turn_finished","transcript_path":%q,"transcript_jsonl_path":%q,"warning":%q}`, path, path+".jsonl", path+" and "+path+".jsonl")
	observationEvent(t, db, 104, "old", "main", body, 0)
	observationEvent(t, db, 105, "old", "main", `{"type":"runtime_event","body":`+body+`,"unknown":9007199254740993}`, 0)
	evidence := fmt.Sprintf(` { "type":"other", "raw":%q, "path":%q } `, manifest, prompt)
	observationEvent(t, db, 106, "old", "main", evidence, 0)
	exec(t, db, `UPDATE model_requests SET input_json=?`, evidence)
	tx := transaction(t, db)
	var events []Progress
	if err := Apply(tx, func(p Progress) { events = append(events, p) }, root, objects); err != nil {
		t.Fatal(err)
	}
	checkProgress(t, events, 17)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(before); err != nil {
		t.Fatal("source removed before cleanup", err)
	}
	if pending, err := PendingCleanup(db); err != nil || !pending {
		t.Fatal("missing cleanup intent", err)
	}
	if err := Cleanup(db, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "lineages")); !os.IsNotExist(err) {
		t.Fatal("legacy tree retained", err)
	}
	if got := scalar(t, db, `SELECT json_extract(content_json,'$.object_id') FROM entries WHERE id=101 AND json_type(content_json,'$.path') IS NULL`); got != filepath.Base(prompt) {
		t.Fatal(got)
	}
	if got := scalar(t, db, `SELECT json_extract(content_json,'$.body.transcript_path') FROM entries WHERE id=105`); got == path {
		t.Fatal("old transcript path")
	} else {
		if gotWarning := scalar(t, db, `SELECT json_extract(content_json,'$.body.warning') FROM entries WHERE id=105`); gotWarning != got+" and "+got+".jsonl" {
			t.Fatal(gotWarning)
		}
		for suffix, want := range map[string]string{"": md, ".jsonl": exact} {
			if data, err := os.ReadFile(got + suffix); err != nil || string(data) != want {
				t.Fatal(err, string(data))
			}
		}
	}
	if got := scalar(t, db, `SELECT json_extract(content_json,'$.unknown') FROM entries WHERE id=105`); got != "9007199254740993" {
		t.Fatal(got)
	}
	for _, q := range []string{`SELECT content_json FROM entries WHERE id=106`, `SELECT input_json FROM model_requests`} {
		if scalar(t, db, q) != evidence {
			t.Fatal("changed audit bytes", q)
		}
	}
	tx = transaction(t, db)
	seen := map[string]int{}
	err := references.Walk(t.Context(), tx, make(map[string]bool), func(kind references.Kind, id string) error {
		switch kind {
		case references.Blob:
			data, err := objects.Get(id, 1024)
			if err != nil {
				return err
			}
			seen[string(data)]++
		case references.Manifest:
			m, err := capture.LoadManifest(objects, id)
			if err != nil {
				return err
			}
			if len(m.Chunks) != 1 || m.Chunks[0].Hash != chunk {
				t.Fatal(m)
			}
			seen["manifest"]++
		case references.Items:
			list, err := capture.LoadItems(objects, id)
			if err != nil {
				return err
			}
			if len(list) != 1 || list[0].Hash != chunk {
				t.Fatal(list)
			}
			seen["items"]++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]int{"instructions": 1, "before": 2, "after": 2, md: 2, exact: 2, "manifest": 4, "items": 1} {
		if seen[key] != want {
			t.Fatal("missing root", key, seen)
		}
	}
}

func TestSchema17RetryAndCleanup(t *testing.T) {
	db, root, objects := artifactFixture(t)
	path := writeCaptureFile(t, root, "prompts", "original")
	raw := fmt.Sprintf(`{"type":"system_prompt","path":%q}`, path)
	for i := 0; i < 65; i++ {
		observationEvent(t, db, 100+i, "old", "main", raw, 0)
	}
	exec(t, db, `CREATE TRIGGER reject_last BEFORE UPDATE ON entries WHEN OLD.id=164 BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
	tx := transaction(t, db)
	if err := Apply(tx, nil, root, objects); err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if pending, err := PendingCleanup(db); err != nil || pending {
		t.Fatal(pending, err)
	}
	if scalar(t, db, `PRAGMA user_version`) != "17" || scalar(t, db, `SELECT content_json FROM entries WHERE id=100`) != raw {
		t.Fatal("partial upgrade")
	}
	if data, err := objects.Get(filepath.Base(path), 100); err != nil || string(data) != "original" {
		t.Fatal("first batch not published", err)
	}
	exec(t, db, `DROP TRIGGER reject_last`)
	tx = transaction(t, db)
	if err := Apply(tx, nil, root, objects); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// A failed deletion is resumable, including the crash window after unlink.
	link := filepath.Join(root, "lineages", "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if err := Cleanup(db, root); err == nil {
		t.Fatal("unsafe deletion")
	}
	if pending, err := PendingCleanup(db); err != nil || !pending {
		t.Fatal("lost cleanup intent", err)
	}
	if err := os.RemoveAll(filepath.Join(root, "lineages")); err != nil {
		t.Fatal(err)
	}
	if err := Cleanup(db, root); err != nil {
		t.Fatal(err)
	}
	if pending, err := PendingCleanup(db); err != nil || pending {
		t.Fatal(pending, err)
	}
	if err := Cleanup(db, root); err != nil {
		t.Fatal(err)
	}
}

func TestSchema17RejectsDamagedSource(t *testing.T) {
	db, root, objects := artifactFixture(t)
	prompt := writeCaptureFile(t, root, "prompts", "expected")
	if err := os.WriteFile(prompt, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	observationEvent(t, db, 100, "old", "main", fmt.Sprintf(`{"type":"system_prompt","path":%q}`, prompt), 0)
	tx := transaction(t, db)
	if err := Apply(tx, nil, root, objects); err == nil || !strings.Contains(err.Error(), "hash mismatch") {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := checkSpace(root, ^uint64(0)); err == nil {
		t.Fatal("accepted impossible space estimate")
	}
}
