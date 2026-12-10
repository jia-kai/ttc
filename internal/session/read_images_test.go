package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"ttc/internal/historytest"

	"ttc/internal/binaryinput"
	"ttc/internal/blobcache"
	contextbuild "ttc/internal/context"
	"ttc/internal/llm"
	"ttc/internal/providers/openai"
)

func readImageFixture(t *testing.T, r *Runtime) (string, string) {
	t.Helper()
	im := image.NewNRGBA(image.Rect(0, 0, 257, 257))
	state := uint32(12345)
	for i := range im.Pix {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
		im.Pix[i] = byte(state)
	}
	var data bytes.Buffer
	if err := png.Encode(&data, im); err != nil {
		t.Fatal(err)
	}
	if data.Len() <= 64<<10 {
		t.Fatal("fixture must exceed the textual tool-result cap")
	}
	path := filepath.Join(r.Workspace.Root, "source.png")
	if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(data.Bytes())
	return path, hex.EncodeToString(hash[:])
}

func TestImageReadReferencesSurviveHistoryLoadAndContinuation(t *testing.T) {
	r, _ := runtimeFixture(t, nil)
	r.selection.Model.Images = true
	path, checksum := readImageFixture(t, r)
	calls := []llm.ToolCall{{ID: "image-call", Name: "read", Arguments: json.RawMessage(`{"path":"source.png"}`)}}
	turn, ids := batchIntents(t, r, "main", calls)
	records, err := r.runToolBatch(context.Background(), turn, "main", r.Tools, calls, ids, nil)
	if err != nil || len(records) != 1 || len(records[0].Files) != 1 {
		t.Fatalf("read image failed: %+v, %v", records, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	want := llm.BinaryFile{Path: path, SHA256: checksum, MIMEType: "image/png", Bytes: int(info.Size())}
	check := func(session string) {
		t.Helper()
		messages, err := r.Store.Messages(session)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, message := range messages {
			if message.Type == llm.TypeToolResult && message.CallID == "image-call" {
				found = true
				if !reflect.DeepEqual(message.Files, []llm.BinaryFile{want}) || strings.Contains(message.Content, "data_url") {
					t.Fatalf("history lost the image reference: %+v", message)
				}
			}
		}
		if !found {
			t.Fatal("history lost image tool result")
		}
		withoutImages := append([]llm.Message(nil), messages...)
		for i := range withoutImages {
			withoutImages[i].Files = nil
		}
		if delta := contextbuild.Tokens(messages) - contextbuild.Tokens(withoutImages); delta != 4096 {
			t.Fatal("image context estimate missing", delta)
		}
	}
	original := r.Current()
	check(original)
	loaded, err := r.Store.Load(original)
	if err != nil {
		t.Fatal(err)
	}
	check(loaded.ID)
	for _, export := range []func(string, int64) ([]byte, error){r.Store.TranscriptJSONL} {
		data, err := export(original, 0)
		if err != nil || !bytes.Contains(data, []byte(checksum)) || bytes.Contains(data, []byte("data_url")) || bytes.Contains(data, []byte("base64")) {
			t.Fatalf("history must retain references, not pixels: %v", err)
		}
	}
	view, err := r.Store.ReadCompaction(context.Background(), original)
	if err != nil {
		t.Fatal(err)
	}
	retained := -1
	for i, message := range view.Messages() {
		if message.Type == llm.TypeAssistant {
			retained = i
			break
		}
	}
	continued, err := commitCompactionFixture(r.Store, view, llm.NewCompactionContext("Image inspected."), retained)
	if err != nil {
		t.Fatal(err)
	}
	check(continued.ID)
	var payloadRecords int
	if err := historytest.DB(t, r.Store).QueryRow(`SELECT count(*) FROM tool_records WHERE record_json LIKE '%"data_url"%' OR record_json LIKE '%base64%'`).Scan(&payloadRecords); err != nil || payloadRecords != 0 {
		t.Fatal("image payload stored in DB", payloadRecords, err)
	}
	if _, err := os.Stat(filepath.Join(r.Store.Root, "lineages", original, "images")); !os.IsNotExist(err) {
		t.Fatal("image read copied source into history assets", err)
	}
}

func TestImageReadUsesProducingRequestVisionCapability(t *testing.T) {
	for _, vision := range []bool{false, true} {
		t.Run(map[bool]string{false: "nonvision", true: "vision"}[vision], func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			r.selection.Model.Images = vision
			readImageFixture(t, r)
			calls := []llm.ToolCall{{ID: "read", Name: "read", Arguments: json.RawMessage(`{"path":"source.png"}`)}}
			turn, ids := batchIntents(t, r, "main", calls)
			// Picker changes cannot change the capability of an admitted call.
			r.selection.Model.Images = !vision
			records, err := r.runToolBatch(context.Background(), turn, "main", r.Tools, calls, ids, nil)
			if err != nil {
				t.Fatal(err)
			}
			if vision {
				if len(records[0].Files) != 1 || !strings.Contains(string(records[0].Result), `"ok":true`) {
					t.Fatalf("vision read used later picker state: %s", records[0].Result)
				}
			} else if len(records[0].Files) != 0 || !strings.Contains(string(records[0].Result), "unsupported_binary_input") {
				t.Fatalf("nonvision read used later picker state: %s", records[0].Result)
			}
		})
	}
}

func TestImageReadChangedOrMissingSourceRecoversThroughCacheAndNotices(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "changed", true: "missing"}[missing], func(t *testing.T) {
			r, _ := runtimeFixture(t, nil)
			path, checksum := readImageFixture(t, r)
			requests := 0
			var cachedPrefix []json.RawMessage
			adapter := openai.NewAdapter(openai.Config{BaseURL: "http://mock.invalid", ResolveBinary: binaryinput.Resolve,
				TokenSource: func(context.Context) (openai.AccessTokens, error) {
					return openai.AccessTokens{Access: "mock-token", AccountID: "mock-account"}, nil
				},
			})
			adapter.Client = mockHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				step := requests
				requests++
				if step == 0 {
					streamMockResponse(w, "image", step, []mockCall{{"read", map[string]string{"path": "source.png"}}}, "")
				} else {
					body, err := io.ReadAll(req.Body)
					if err != nil {
						t.Errorf("read request body: %v", err)
					} else if step >= 4 {
						if !bytes.Contains(body, []byte("binary file unavailable")) || !bytes.Contains(body, []byte(path)) || !bytes.Contains(body, []byte(checksum)) || bytes.Contains(body, []byte("input_image")) {
							t.Error("rebuilt input lost explicit unavailable-image notice")
						}
					} else if !bytes.Contains(body, []byte("input_image")) || bytes.Contains(body, []byte("binary file unavailable")) {
						t.Error("request lost cached image")
					} else if step == 2 || step == 3 {
						var wire struct {
							Input []json.RawMessage `json:"input"`
						}
						if err := json.Unmarshal(body, &wire); err != nil {
							t.Errorf("decode request: %v", err)
						} else if step == 2 {
							cachedPrefix = wire.Input
						} else if len(cachedPrefix) == 0 || len(wire.Input) <= len(cachedPrefix) || !reflect.DeepEqual(wire.Input[:len(cachedPrefix)], cachedPrefix) {
							t.Error("asset eviction changed the admitted native prefix")
						}
					}
					streamMockResponse(w, "image", step, nil, "Image received.")
				}
			}))
			r.Provider = adapter
			r.selection.Provider = "openai"
			r.selection.Model.Images = true
			if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Read the image."}); err != nil || requests != 2 {
				t.Fatal("initial image exchange failed", err, requests)
			}
			var err error
			if missing {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, []byte("changed locally"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			// Loading reconstructs history into a new runtime session, but the
			// disposable cache survives and supplies the captured original.
			if _, err := r.Command("/load " + r.Current()); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Continue using the image."}); err != nil || requests != 3 {
				t.Fatal("missing/changed source blocked cached continuation", err, requests)
			}
			cache, err := blobcache.Default()
			if err != nil {
				t.Fatal(err)
			}
			cache.TTL = time.Nanosecond
			if err := cache.Prune(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Continue after eviction."}); err != nil || requests != 4 {
				t.Fatal("eviction blocked live continuation", err, requests)
			}
			if _, err := r.Command("/load " + r.Current()); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "Rebuild after eviction."}); err != nil || requests != 5 {
				t.Fatal("unavailable image blocked rebuilt input", err, requests)
			}
			messages, err := r.Store.Messages(r.Current())
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, message := range messages {
				for _, im := range message.Files {
					if im.Path == path && im.SHA256 == checksum {
						found = true
					}
				}
				if strings.Contains(message.Content, "binary file unavailable") {
					t.Fatal("transport notice altered canonical history")
				}
			}
			if !found {
				t.Fatal("eviction lost persisted image reference")
			}
			encoded, err := json.Marshal(messages)
			if err != nil || bytes.Contains(encoded, []byte("data_url")) || bytes.Contains(encoded, []byte("base64")) {
				t.Fatal("eviction persisted transport binary payload", err)
			}
		})
	}
}
