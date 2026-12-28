package llm

import "strings"

// BinaryKind determines how TTC validates and transports an attachment.
type BinaryKind string

const (
	BinaryKindImage    BinaryKind = "image"
	BinaryKindDocument BinaryKind = "document"
	BinaryKindAudio    BinaryKind = "audio"
)

// Valid reports whether k has a native input handler.
func (k BinaryKind) Valid() bool {
	switch k {
	case BinaryKindImage, BinaryKindDocument, BinaryKindAudio:
		return true
	}
	return false
}

// defaultImageMaxBytes is the default original-byte bound for supported native
// image formats, independent of application storage policy.
const defaultImageMaxBytes = 32 << 20

// BinaryFileType announces a native attachment format and its original-byte limit.
// Extensions include the leading dot.
type BinaryFileType struct {
	MIMEType   string     `json:"mime_type"`
	Extensions []string   `json:"extensions"`
	Kind       BinaryKind `json:"kind"`
	MaxBytes   int        `json:"max_bytes"`
}

// BinaryFileTypes returns vision-gated image formats followed by declared
// formats. The returned slice and extension slices are independently owned.
func (m ModelSpec) BinaryFileTypes() []BinaryFileType {
	out := []BinaryFileType{}
	if m.Images {
		out = []BinaryFileType{
			{MIMEType: "image/png", Extensions: []string{".png"}, Kind: BinaryKindImage, MaxBytes: defaultImageMaxBytes},
			{MIMEType: "image/jpeg", Extensions: []string{".jpg", ".jpeg"}, Kind: BinaryKindImage, MaxBytes: defaultImageMaxBytes},
			{MIMEType: "image/gif", Extensions: []string{".gif"}, Kind: BinaryKindImage, MaxBytes: defaultImageMaxBytes},
		}
	}
	for _, format := range m.BinaryFiles {
		format.Extensions = append([]string(nil), format.Extensions...)
		out = append(out, format)
	}
	return out
}

// EstimatedTokens estimates audio at 10 tokens per second, rounding up and
// capping at 20 minutes as in Codex. It reserves 4096 tokens per image and at
// least that much for documents, using one token per byte as an expansion
// heuristic. This is not a bound: compressed text, PDF pages and provider-side
// document augmentation may consume more tokens than the original byte count.
func (f BinaryFile) EstimatedTokens() int {
	if strings.HasPrefix(f.MIMEType, "audio/") && f.DurationMS > 0 {
		return int((min(f.DurationMS, 20*60*1000) + 99) / 100)
	}
	if f.MIMEType == "" || isImageMIME(f.MIMEType) {
		return 4096
	}
	return max(4096, f.Bytes)
}

func isImageMIME(mimeType string) bool {
	return mimeType == "image/png" || mimeType == "image/jpeg" || mimeType == "image/gif"
}
