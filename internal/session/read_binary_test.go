package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"ttc/internal/blobcache"
	contextbuild "ttc/internal/context"
	"ttc/internal/llm"
	"ttc/internal/testaudio"
)

func pdfCapability() []llm.BinaryFileType {
	return []llm.BinaryFileType{{MIMEType: "application/pdf", Extensions: []string{".pdf"}, Kind: llm.BinaryKindDocument, MaxBytes: 32 << 20}}
}

func TestBinaryReadFrozenCapabilitiesAndHistory(t *testing.T) {
	pdf := []byte("%PDF-1.4\n1 0 obj\n<< /Type /Catalog >>\nendobj\n%%EOF\n")
	wav := []llm.BinaryFileType{{MIMEType: "audio/wav", Extensions: []string{".wav"}, Kind: llm.BinaryKindAudio, MaxBytes: 32 << 20}}
	t.Run("pdf", func(t *testing.T) { checkBinaryRead(t, pdfCapability(), pdf, 0) })
	t.Run("wav", func(t *testing.T) { checkBinaryRead(t, wav, testaudio.WAV(), 1000) })
}

func checkBinaryRead(t *testing.T, types []llm.BinaryFileType, data []byte, durationMS int64) {
	name := "source" + types[0].Extensions[0]
	for _, supported := range []bool{false, true} {
		t.Run(map[bool]string{false: "unsupported", true: "supported"}[supported], func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			path := filepath.Join(r.Workspace.Root, name)
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if supported {
				r.selection.Model.BinaryFiles = types
			}
			calls := []llm.ToolCall{{ID: "binary-call", Name: "read", Arguments: json.RawMessage(`{"path":"` + name + `"}`)}}
			turn, ids := batchIntents(t, r, "main", calls)
			// Tool execution must use admission, not the current model picker.
			next := r.CurrentSelection()
			next.Model.ID = "switched"
			if supported {
				next.Model.BinaryFiles = nil
			} else {
				next.Model.BinaryFiles = types
			}
			if err := r.RequestModel(next); err != nil {
				t.Fatal(err)
			}
			if _, err := r.ApplyModel(turn); err != nil {
				t.Fatal(err)
			}
			records, err := r.runToolBatch(context.Background(), turn, "main", r.Tools, calls, ids, nil)
			if err != nil || len(records) != 1 {
				t.Fatal(records, err)
			}
			if !supported {
				if len(records[0].Files) != 0 || !strings.Contains(string(records[0].Result), "unsupported_binary_input") {
					t.Fatalf("unsupported producing request accepted file: %+v", records[0])
				}
				return
			}
			sum := sha256.Sum256(data)
			want := llm.BinaryFile{Path: path, SHA256: hex.EncodeToString(sum[:]), MIMEType: types[0].MIMEType, Bytes: len(data), DurationMS: durationMS}
			if !reflect.DeepEqual(records[0].Files, []llm.BinaryFile{want}) {
				t.Fatalf("lost original file identity: %+v", records[0])
			}
			cache, err := blobcache.Default()
			if err != nil {
				t.Fatal(err)
			}
			cached, err := cache.Get(context.Background(), "original", want.SHA256)
			if err != nil || string(cached) != string(data) {
				t.Fatal("read did not use shared original cache", err)
			}
			check := func(session string) {
				t.Helper()
				messages, err := r.Store.Messages(session)
				if err != nil {
					t.Fatal(err)
				}
				for _, message := range messages {
					if message.Type != llm.TypeToolResult || message.CallID != calls[0].ID {
						continue
					}
					if !reflect.DeepEqual(message.Files, []llm.BinaryFile{want}) || strings.Contains(message.Content, "base64") {
						t.Fatal("history changed binary reference", message)
					}
					without := message
					without.Files = nil
					if delta := contextbuild.Tokens([]llm.Message{message}) - contextbuild.Tokens([]llm.Message{without}); delta != want.EstimatedTokens() || delta <= 0 {
						t.Fatal("binary reserve missing", delta)
					}
					return
				}
				t.Fatal("history lost binary tool result")
			}
			original := r.Current()
			check(original)
			loaded, err := r.Store.Load(original)
			if err != nil {
				t.Fatal(err)
			}
			check(loaded.ID)
			saved, err := r.Store.Session(original)
			if err != nil {
				t.Fatal(err)
			}
			body, err := r.Store.ActorTranscriptJSONL(original, "main", saved.EntryTip)
			if err != nil || !strings.Contains(string(body), want.SHA256) || strings.Contains(string(body), "base64") {
				t.Fatal("history export lost binary reference or copied bytes", err)
			}
		})
	}
}
