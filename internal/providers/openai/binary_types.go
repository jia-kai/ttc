package openai

import (
	"ttc/internal/llm"
)

// binaryMaxBytes caps original bytes per document or audio file.
const binaryMaxBytes = 32 << 20

func audioFileTypes() []llm.BinaryFileType {
	formats := []llm.BinaryFileType{
		{MIMEType: "audio/wav", Extensions: []string{".wav"}},
		{MIMEType: "audio/mpeg", Extensions: []string{".mp3"}},
		{MIMEType: "audio/mp4", Extensions: []string{".m4a"}},
		{MIMEType: "audio/webm", Extensions: []string{".webm"}},
		{MIMEType: "audio/ogg", Extensions: []string{".ogg"}},
	}
	for i := range formats {
		formats[i].Kind = llm.BinaryKindAudio
		formats[i].MaxBytes = binaryMaxBytes
	}
	return formats
}

// documentFileTypes follows the binary document MIME/extension catalog at
// https://developers.openai.com/api/docs/guides/file-inputs (2026-10-04).
// Text/code remain paginated text reads. These are public Responses formats;
// announcement does not imply that every subscription endpoint accepts them.
func documentFileTypes() []llm.BinaryFileType {
	formats := []llm.BinaryFileType{
		{MIMEType: "application/pdf", Extensions: []string{".pdf"}},
		{MIMEType: "application/msword", Extensions: []string{".doc", ".dot"}},
		{MIMEType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", Extensions: []string{".docx"}},
		{MIMEType: "application/vnd.ms-excel", Extensions: []string{".xla", ".xlb", ".xlc", ".xlm", ".xls", ".xlt", ".xlw"}},
		{MIMEType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", Extensions: []string{".xlsx"}},
		{MIMEType: "application/vnd.ms-powerpoint", Extensions: []string{".pot", ".ppa", ".pps", ".ppt", ".pwz", ".wiz"}},
		{MIMEType: "application/vnd.openxmlformats-officedocument.presentationml.presentation", Extensions: []string{".pptx"}},
		{MIMEType: "application/rtf", Extensions: []string{".rtf"}},
		{MIMEType: "text/rtf", Extensions: []string{".rtf"}},
		{MIMEType: "application/vnd.oasis.opendocument.text", Extensions: []string{".odt"}},
		{MIMEType: "application/vnd.apple.pages", Extensions: []string{".pages"}},
		{MIMEType: "application/vnd.apple.keynote", Extensions: []string{".key"}},
		{MIMEType: "application/vnd.apple.iwork", Extensions: []string{".pages", ".key"}},
	}
	for i := range formats {
		formats[i].Kind = llm.BinaryKindDocument
		formats[i].MaxBytes = binaryMaxBytes
	}
	return formats
}
