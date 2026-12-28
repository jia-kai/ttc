package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"ttc/internal/llm"
)

func TestModelsAudioInputModalities(t *testing.T) {
	a := adapterFixture(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"models":[
			{"slug":"audio-output","visibility":"list","context_window":100000,"input_modalities":["text","image"],"output_modalities":["audio"]},
			{"slug":"sound","visibility":"list","context_window":100000,"input_modalities":["text","audio","audio"],"service_tiers":[{"id":"priority","name":"Fast"}]},
			{"slug":"both","visibility":"list","context_window":100000,"input_modalities":["image","audio"]}
		]}`)
	})
	models, err := a.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	withAudio := append(documentFileTypes(),
		llm.BinaryFileType{MIMEType: "audio/wav", Extensions: []string{".wav"}, Kind: llm.BinaryKindAudio, MaxBytes: 32 << 20},
		llm.BinaryFileType{MIMEType: "audio/mpeg", Extensions: []string{".mp3"}, Kind: llm.BinaryKindAudio, MaxBytes: 32 << 20},
		llm.BinaryFileType{MIMEType: "audio/mp4", Extensions: []string{".m4a"}, Kind: llm.BinaryKindAudio, MaxBytes: 32 << 20},
		llm.BinaryFileType{MIMEType: "audio/webm", Extensions: []string{".webm"}, Kind: llm.BinaryKindAudio, MaxBytes: 32 << 20},
		llm.BinaryFileType{MIMEType: "audio/ogg", Extensions: []string{".ogg"}, Kind: llm.BinaryKindAudio, MaxBytes: 32 << 20},
	)
	want := []struct {
		id     string
		images bool
		files  []llm.BinaryFileType
	}{
		{"audio-output", true, documentFileTypes()},
		{"sound", false, withAudio},
		{"sound/fast", false, withAudio},
		{"both", true, withAudio},
	}
	if len(models) != len(want) {
		t.Fatalf("got %d models, want %d", len(models), len(want))
	}
	for i, m := range models {
		if m.ID != want[i].id || m.Images != want[i].images || !reflect.DeepEqual(m.BinaryFiles, want[i].files) {
			t.Errorf("unexpected model %d: %+v", i, m)
		}
	}
}

func TestValidateCatalogChecksAllMetadata(t *testing.T) {
	a := adapterFixture(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"models":[{"slug":"base","visibility":"list","context_window":100000,"service_tiers":[{"id":"priority","name":"Fast"}]}]}`)
	})
	original, err := a.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func([]llm.ModelInfo) []llm.ModelInfo
	}{
		{"empty", func(m []llm.ModelInfo) []llm.ModelInfo { return nil }},
		{"duplicate ID", func(m []llm.ModelInfo) []llm.ModelInfo { m[1].ID = m[0].ID; return m }},
		{"invalid ID", func(m []llm.ModelInfo) []llm.ModelInfo { m[0].ID = "bad\n"; return m }},
		{"capacity", func(m []llm.ModelInfo) []llm.ModelInfo { m[0].Limits.ContextLimit = 0; return m }},
		{"output capacity", func(m []llm.ModelInfo) []llm.ModelInfo { m[0].Limits.MaxOutputTokens = -1; return m }},
		{"output exceeds context", func(m []llm.ModelInfo) []llm.ModelInfo {
			m[0].Limits.MaxOutputTokens = m[0].Limits.ContextLimit + 1
			return m
		}},
		{"unsafe name", func(m []llm.ModelInfo) []llm.ModelInfo { m[0].Name = "name\n"; return m }},
		{"unsafe description", func(m []llm.ModelInfo) []llm.ModelInfo { m[0].Description = "description\u0085"; return m }},
		{"unsafe revision", func(m []llm.ModelInfo) []llm.ModelInfo { m[0].Revision = string([]byte{0xff}); return m }},
		{"unsafe variant description", func(m []llm.ModelInfo) []llm.ModelInfo {
			m[0].VariantDescriptions = map[string]string{"none": "description\n"}
			return m
		}},
		{"duplicate variant", func(m []llm.ModelInfo) []llm.ModelInfo { m[0].Variants = []string{"none", "none"}; return m }},
		{"default variant", func(m []llm.ModelInfo) []llm.ModelInfo { m[0].DefaultVariant = "missing"; return m }},
		{"description variant", func(m []llm.ModelInfo) []llm.ModelInfo {
			m[0].VariantDescriptions = map[string]string{"missing": "desc"}
			return m
		}},
		{"reasoning flag", func(m []llm.ModelInfo) []llm.ModelInfo {
			m[0].Variants = []string{"low"}
			m[0].DefaultVariant = "low"
			return m
		}},
		{"document MIME", func(m []llm.ModelInfo) []llm.ModelInfo {
			m[0].BinaryFiles[0].MIMEType = "text/plain"
			return m
		}},
		{"binary limit", func(m []llm.ModelInfo) []llm.ModelInfo { m[0].BinaryFiles[0].MaxBytes = 0; return m }},
		{"document list", func(m []llm.ModelInfo) []llm.ModelInfo { m[0].BinaryFiles = m[0].BinaryFiles[1:]; return m }},
		{"document positive limit", func(m []llm.ModelInfo) []llm.ModelInfo { m[0].BinaryFiles[0].MaxBytes--; return m }},
		{"partial audio", func(m []llm.ModelInfo) []llm.ModelInfo {
			m[0].BinaryFiles = append(m[0].BinaryFiles, audioFileTypes()[1:]...)
			return m[:1]
		}},
		{"audio positive limit", func(m []llm.ModelInfo) []llm.ModelInfo {
			audio := audioFileTypes()
			audio[0].MaxBytes--
			m[0].BinaryFiles = append(m[0].BinaryFiles, audio...)
			return m[:1]
		}},
		{"fast audio mismatch", func(m []llm.ModelInfo) []llm.ModelInfo {
			m[1].BinaryFiles = append(m[1].BinaryFiles, audioFileTypes()...)
			return m
		}},
		{"tier without base", func(m []llm.ModelInfo) []llm.ModelInfo { m[0].ServiceTier = "fast"; return m }},
		{"missing base", func(m []llm.ModelInfo) []llm.ModelInfo { m[1].BaseID = "missing"; return m }},
		{"invalid tier", func(m []llm.ModelInfo) []llm.ModelInfo { m[1].ServiceTier = "unknown"; return m }},
		{"fast capacity", func(m []llm.ModelInfo) []llm.ModelInfo { m[1].Limits.ContextLimit--; return m }},
		{"fast revision", func(m []llm.ModelInfo) []llm.ModelInfo { m[1].Revision = "other"; return m }},
		{"fast variants", func(m []llm.ModelInfo) []llm.ModelInfo { m[1].SupportsReasoning = true; return m }},
		{"fast images", func(m []llm.ModelInfo) []llm.ModelInfo { m[1].Images = !m[0].Images; return m }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(original)
			if err != nil {
				t.Fatal(err)
			}
			var models []llm.ModelInfo
			if err := json.Unmarshal(raw, &models); err != nil {
				t.Fatal(err)
			}
			if err := ValidateCatalog(tc.change(models)); err == nil {
				t.Fatal("accepted invalid provider metadata")
			}
		})
	}
}

func TestModelsRejectsUnsafeMetadataAtProtocolBoundary(t *testing.T) {
	for _, metadata := range []string{
		`"display_name":"unsafe\nname"`,
		`"default_reasoning_level":"low","supported_reasoning_levels":[{"effort":"low","description":"unsafe\u0085description"}]`,
		`"service_tiers":[{"id":"priority","name":"Fast","description":"unsafe\n"}]`,
	} {
		t.Run(metadata, func(t *testing.T) {
			a := adapterFixture(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"models":[{"slug":"base","visibility":"list","context_window":100000,%s}]}`, metadata)
			})
			if models, err := a.Models(context.Background()); err == nil {
				t.Fatalf("protocol boundary accepted unsafe metadata: %#v", models)
			}
		})
	}
}
