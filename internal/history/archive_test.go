package history

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ttc/internal/llm"
)

func TestContinuationAndReloadNeedNoArchives(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		t.Run(map[bool]string{false: "never_created", true: "deleted"}[deleted], func(t *testing.T) {
			s, v, turn, _ := historyFixture(t)
			retained, err := s.Append(v.ID, turn, "main", "message", "user", true, llm.Message{Type: llm.TypeUserInput, Content: "Retained task"})
			if err != nil {
				t.Fatal(err)
			}
			if deleted {
				a, err := s.ArchiveActorTranscript(v.ID, "main", nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range []string{a.Path, a.Path + ".jsonl"} {
					if err := os.Remove(p); err != nil {
						t.Fatal(err)
					}
				}
			}
			next, err := s.continueFixture(v.ID, llm.NewCompactionContext("Summary"), retained, retained, nil, time.Now(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Load(next.ID); err != nil {
				t.Fatal("reload required generated archives", err)
			}
		})
	}
}

func TestArchiveExportsUseSelectedCASBytesAndSweepCopies(t *testing.T) {
	s, v, turn, _ := historyFixture(t)
	md, exact := []byte("frozen Markdown"), []byte("{\"n\": 1}\n")
	a, err := s.writeArchive(md, exact)
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := s.writeArchive(md, []byte("other assignment"))
	if err != nil || orphan.Path == a.Path {
		t.Fatal("pair collision", err)
	}
	finish := ChildFinish{Type: "child_turn_finished", ChildID: "main/child", TurnID: turn, Outcome: "failed", ContextState: "closed", TranscriptID: a.MarkdownID, TranscriptJSONLID: a.JSONLID, TranscriptPath: a.Path, TranscriptJSONLPath: a.Path + ".jsonl"}
	if _, err := s.Append(v.ID, turn, "main", "status", "", false, map[string]any{"type": "runtime_event", "body": finish}); err != nil {
		t.Fatal(err)
	}
	// Exact delivery records retain their publication-time path even when
	// the current archive has been materialized at another location.
	notice := `{"type":"child_turn_finished","child_id":"main/child","child_turn_id":"` + turn + `","assignment_status":"failed","transcript_path":"/prior/path.md","transcript_jsonl_path":"/prior/path.md.jsonl"}`
	if _, err := s.Append(v.ID, turn, "main", "message", "user", true, llm.Message{Type: llm.TypeRuntimeNotification, Content: notice}); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(filepath.Dir(a.Path), "notes.txt")
	if err := os.WriteFile(unrelated, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.collectArtifacts(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatal("sweep removed an unrelated file", err)
	}
	for _, suffix := range []string{"", ".jsonl"} {
		if _, err := os.Stat(orphan.Path + suffix); !os.IsNotExist(err) {
			t.Fatal("orphan copy retained", err)
		}
		if err := os.Remove(a.Path + suffix); err != nil {
			t.Fatal("lost live copy", err)
		}
	}
	path := filepath.Join(t.TempDir(), "history.md")
	if err := s.Export(v.ID, path); err != nil {
		t.Fatal(err)
	}
	markdown, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(markdown, []byte("history.md.assets/transcripts/"+filepath.Base(a.Path)+".jsonl")) || bytes.Contains(markdown, []byte("/prior/path.md")) {
		t.Fatalf("missing portable transcript links: %s, %v", markdown, err)
	}
	sidecar, err := os.ReadFile(path + ".jsonl")
	if err != nil || !bytes.Contains(sidecar, []byte("/prior/path.md")) {
		t.Fatal("exact delivery changed", err)
	}
	for suffix, want := range map[string][]byte{"": md, ".jsonl": exact} {
		got, err := os.ReadFile(filepath.Join(path+".assets", "transcripts", filepath.Base(a.Path)+suffix))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatal("archive export changed", err, string(got))
		}
	}
}

func TestPublishChildTranscriptRequiresMatchingObjects(t *testing.T) {
	s, v, _, _ := historyFixture(t)
	child := "main/child"
	turn, err := s.BeginChildTurn(v.ID, child, v.Model)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.writeArchive([]byte("Markdown"), []byte("{}\n"))
	if err != nil {
		t.Fatal(err)
	}
	finish := ChildFinish{ChildID: child, TurnID: turn, Outcome: "failed", ContextState: "closed", TranscriptPath: a.Path, TranscriptJSONLPath: a.Path + ".jsonl"}
	if _, err := s.FinishChildTurn(v.ID, &finish); err == nil {
		t.Fatal("path-only child completion accepted")
	}
	finish.TranscriptID, finish.TranscriptJSONLID = a.JSONLID, a.MarkdownID
	if _, err := s.FinishChildTurn(v.ID, &finish); err == nil {
		t.Fatal("swapped transcript IDs accepted")
	}
	finish.TranscriptID, finish.TranscriptJSONLID = a.MarkdownID, a.JSONLID
	if _, err := s.FinishChildTurn(v.ID, &finish); err != nil {
		t.Fatal(err)
	}
}
