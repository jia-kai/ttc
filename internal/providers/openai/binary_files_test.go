package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"ttc/internal/binaryinput"
	"ttc/internal/llm"
	"ttc/internal/testaudio"
)

func TestAdapterBinaryInputWithInMemoryResolver(t *testing.T) {
	data := []byte("in-memory original document bytes")
	file := llm.BinaryFile{Path: "memory.pdf", MIMEType: "application/pdf", Bytes: len(data)}
	selection := llm.Selection{Provider: "openai", Model: llm.ScriptModel()}
	selection.Model.BinaryFiles = documentFileTypes()
	req := llm.Request{ConversationID: "memory-binary", Selection: selection, NoTools: true, Messages: []llm.Message{{Type: llm.TypeUserInput, Files: []llm.BinaryFile{file}}}}
	// A nonexistent source and unusable cache root ensure no filesystem fallback.
	t.Setenv("XDG_CACHE_HOME", "/dev/null/no-cache")
	if _, err := wire(context.Background(), req, nil); err == nil || !strings.Contains(err.Error(), "configured resolver") {
		t.Fatal("missing resolver silently accepted binary input", err)
	}
	resolved := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		var decoded struct {
			Input      []map[string]any
			ToolChoice string `json:"tool_choice"`
		}
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Error(err)
		}
		want := []any{map[string]any{"type": "input_file", "filename": "memory.pdf", "file_data": "data:application/pdf;base64," + base64.StdEncoding.EncodeToString(data)}}
		if len(decoded.Input) != 1 || !reflect.DeepEqual(decoded.Input[0]["content"], want) || decoded.ToolChoice != "none" {
			t.Errorf("incorrect in-memory transport: %s", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"memory-response\"}}\n\n")
	}))
	defer server.Close()
	a := NewAdapter(Config{Client: server.Client(), BaseURL: server.URL,
		TokenSource: func(context.Context) (AccessTokens, error) {
			return AccessTokens{Access: "memory", AccountID: "memory-account"}, nil
		},
		ResolveBinary: func(ctx context.Context, got llm.BinaryFile) (llm.BinaryPayload, error) {
			if err := ctx.Err(); err != nil {
				return llm.BinaryPayload{}, err
			}
			if got != file {
				t.Fatalf("reference changed: %+v", got)
			}
			resolved = true
			return llm.BinaryPayload{Data: data, MIMEType: "application/pdf"}, nil
		},
	})
	if err := a.Stream(context.Background(), req, func(llm.StreamEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if !resolved {
		t.Fatal("adapter did not invoke injected resolver")
	}
}

func TestBinaryPartInjectedResolverFailuresAndLimits(t *testing.T) {
	model := llm.ScriptModel()
	model.BinaryFiles = []llm.BinaryFileType{{MIMEType: "application/pdf", Kind: "document", MaxBytes: 3}}
	file := llm.BinaryFile{Path: "memory.pdf", MIMEType: "application/pdf", Bytes: 3}
	resolve := func(context.Context, llm.BinaryFile) (llm.BinaryPayload, error) {
		return llm.BinaryPayload{Data: []byte("four"), MIMEType: "application/pdf"}, nil
	}
	if _, err := binaryPart(context.Background(), file, model, "input_text", resolve); err == nil || !strings.Contains(err.Error(), "exceeds model limit") {
		t.Fatal("resolved byte count bypassed model limit", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resolve = func(context.Context, llm.BinaryFile) (llm.BinaryPayload, error) {
		cancel()
		return llm.BinaryPayload{}, &llm.UnavailableBinaryFileError{File: file, Err: os.ErrNotExist}
	}
	if _, err := binaryPart(ctx, file, model, "input_text", resolve); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation degraded to an unavailable notice", err)
	}
}

func TestDocumentFormatCatalog(t *testing.T) {
	want := map[string][]string{
		"application/pdf":    {".pdf"},
		"application/msword": {".doc", ".dot"},
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document": {".docx"},
		"application/vnd.ms-excel": {".xla", ".xlb", ".xlc", ".xlm", ".xls", ".xlt", ".xlw"},
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         {".xlsx"},
		"application/vnd.ms-powerpoint":                                             {".pot", ".ppa", ".pps", ".ppt", ".pwz", ".wiz"},
		"application/vnd.openxmlformats-officedocument.presentationml.presentation": {".pptx"},
		"application/rtf": {".rtf"}, "text/rtf": {".rtf"},
		"application/vnd.oasis.opendocument.text": {".odt"},
		"application/vnd.apple.pages":             {".pages"}, "application/vnd.apple.keynote": {".key"},
		"application/vnd.apple.iwork": {".pages", ".key"},
	}
	formats := documentFileTypes()
	if len(formats) != len(want) {
		t.Fatal(formats)
	}
	for _, f := range formats {
		if !reflect.DeepEqual(want[f.MIMEType], f.Extensions) || f.Kind != "document" || f.MaxBytes != 32<<20 {
			t.Fatalf("incorrect document format: %+v", f)
		}
		delete(want, f.MIMEType)
	}
	if len(want) != 0 {
		t.Fatal("missing formats", want)
	}
}

func TestNativeFilesInHumanAndToolContent(t *testing.T) {
	formats := append(documentFileTypes(), audioFileTypes()...)
	for _, format := range formats {
		for _, role := range []string{"user", "tool"} {
			t.Run(format.MIMEType+"/"+role, func(t *testing.T) {
				// The resolver verifies original bytes; admission validates content.
				data := []byte("original native bytes")
				file := originalBinaryFile(t, "fixture"+format.Extensions[0], data)
				file.MIMEType, file.Bytes = format.MIMEType, len(data)
				selection := llm.Selection{Provider: "openai", Model: llm.ScriptModel()}
				selection.Model.BinaryFiles = formats
				if format.Kind == llm.BinaryKindAudio {
					file.DurationMS = 1001
				}
				m := llm.Message{Type: llm.TypeUserInput, Content: "metadata", Files: []llm.BinaryFile{file}}
				if role == "tool" {
					m.Type, m.CallID = llm.TypeToolResult, "read-file"
				}
				req := llm.Request{ConversationID: "files", Selection: selection, Messages: []llm.Message{m}}
				body, err := wire(context.Background(), req, binaryinput.Resolve)
				if err != nil {
					t.Fatal(err)
				}
				var decoded struct{ Input []map[string]any }
				if err := json.Unmarshal(body, &decoded); err != nil {
					t.Fatal(err)
				}
				field := "content"
				if role == "tool" {
					field = "output"
				}
				url := "data:" + format.MIMEType + ";base64," + base64.StdEncoding.EncodeToString(data)
				part := map[string]any{"type": "input_file", "filename": "fixture" + format.Extensions[0], "file_data": url}
				if format.Kind == llm.BinaryKindAudio {
					part = map[string]any{"type": "input_audio", "audio_url": url}
				}
				want := []any{map[string]any{"type": "input_text", "text": "metadata"}, part}
				if len(decoded.Input) != 1 || !reflect.DeepEqual(decoded.Input[0][field], want) {
					t.Fatalf("wrong file transport: %s", body)
				}
				if role == "tool" && decoded.Input[0]["call_id"] != m.CallID {
					t.Fatal("tool association lost")
				}
				if !reflect.DeepEqual(req.Messages[0], m) {
					t.Fatal("canonical reference mutated")
				}
			})
		}
	}
}

func TestAudioReplayAndOccupancy(t *testing.T) {
	data := testaudio.WAV()
	file := originalBinaryFile(t, "clip.wav", data)
	file.MIMEType, file.Bytes, file.DurationMS = "audio/wav", len(data), 1000
	req := tokenRequest("listen")
	req.Selection.Model.BinaryFiles = audioFileTypes()
	req.Messages = append(req.Messages, llm.Message{Type: llm.TypeToolResult, CallID: "read", Content: "audio"})
	a := NewAdapter(Config{ResolveBinary: binaryinput.Resolve})
	base := estimated(t, a, req)
	for i := range req.Messages {
		req.Messages[i].Files = []llm.BinaryFile{file}
	}
	if delta := estimated(t, a, req).Input - base.Input; delta != 20 {
		t.Fatalf("two seconds of audio cost %d tokens", delta)
	}
	if err := os.Remove(file.Path); err != nil {
		t.Fatal(err)
	}
	body, err := wire(t.Context(), req, binaryinput.Resolve)
	if err != nil || strings.Count(string(body), "data:audio/wav;base64,"+base64.StdEncoding.EncodeToString(data)) != 2 {
		t.Fatal("cached audio not replayed exactly", err)
	}
	req.Selection.Model.BinaryFiles = documentFileTypes()
	if _, err := wire(t.Context(), req, binaryinput.Resolve); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatal("audio accepted by unsupported model", err)
	}
}

func TestDetectedDocumentTransportFilename(t *testing.T) {
	for _, name := range []string{"download", "download.txt", "download.PDF"} {
		t.Run(name, func(t *testing.T) {
			file := originalBinaryFile(t, name, []byte("%PDF-1.4\n%%EOF\n"))
			file.MIMEType = "application/pdf"
			file.Bytes = len("%PDF-1.4\n%%EOF\n")
			model := llm.ScriptModel()
			model.BinaryFiles = documentFileTypes()
			part, err := binaryPart(context.Background(), file, model, "input_text", binaryinput.Resolve)
			want := name
			if !strings.HasSuffix(strings.ToLower(name), ".pdf") {
				want += ".pdf"
			}
			if err != nil || part.Filename != want || !strings.HasSuffix(file.Path, name) {
				t.Fatal("detected document has inconsistent filename", part, err)
			}
		})
	}
}

func TestDocumentCapabilitiesLimitsAndUnavailable(t *testing.T) {
	data := []byte("%PDF-1.4\n%%EOF")
	file := originalBinaryFile(t, "document.pdf", data)
	file.MIMEType, file.Bytes = "application/pdf", len(data)
	selection := llm.Selection{Provider: "openai", Model: llm.ScriptModel()}
	m := llm.Message{Type: llm.TypeToolResult, CallID: "read", Files: []llm.BinaryFile{file}}
	req := llm.Request{ConversationID: "documents", Selection: selection, Messages: []llm.Message{m}}
	if _, err := wire(context.Background(), req, binaryinput.Resolve); err == nil || !strings.Contains(err.Error(), "does not support") {
		t.Fatal("unsupported document accepted", err)
	}
	req.Selection.Model.BinaryFiles = []llm.BinaryFileType{{MIMEType: "application/pdf", Kind: "document", MaxBytes: len(data) - 1}}
	if _, err := wire(context.Background(), req, binaryinput.Resolve); err == nil || !strings.Contains(err.Error(), "exceeds model limit") {
		t.Fatal("model limit bypassed", err)
	}
	req.Selection.Model.BinaryFiles = documentFileTypes()
	if err := os.Remove(file.Path); err != nil {
		t.Fatal(err)
	}
	body, err := wire(context.Background(), req, binaryinput.Resolve)
	if err != nil || !strings.Contains(string(body), "binary file unavailable") || strings.Contains(string(body), "file_data") {
		t.Fatalf("missing original not explicit: %s, %v", body, err)
	}
	req.Messages[0].State = &llm.ReplayState{Provider: "openai", Model: selection.Model.RequestID(), Version: replayVersion, Items: []json.RawMessage{json.RawMessage(`{"type":"reasoning"}`)}}
	if _, err := wire(context.Background(), req, binaryinput.Resolve); err == nil || !strings.Contains(err.Error(), "canonical binary files") {
		t.Fatal("replay discarded document", err)
	}
}
