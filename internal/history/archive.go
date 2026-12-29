package history

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"ttc/internal/cas"
	"ttc/internal/history/archive"
	"ttc/internal/privatefile"
)

// TranscriptArchive identifies an immutable child failure archive. Path is the
// readable Markdown copy; its exact companion is Path + ".jsonl".
type TranscriptArchive struct {
	Path, MarkdownID, JSONLID string
}

func (s *Store) writeArchive(text, exact []byte) (TranscriptArchive, error) {
	var a TranscriptArchive
	err := s.cas.Batch(func(w cas.Writer) error {
		var err error
		if a.MarkdownID, err = w.Put(text); err != nil {
			return err
		}
		a.JSONLID, err = w.Put(exact)
		return err
	})
	if err != nil {
		return TranscriptArchive{}, err
	}
	a.Path, err = archive.Materialize(s.Root, a.MarkdownID, a.JSONLID, text, exact)
	if err != nil {
		return TranscriptArchive{}, err
	}
	return a, nil
}

// sweepTranscripts removes expired copies and incomplete publications under the
// exclusive maintenance lock. Never derive a deletion target from saved paths.
func (s *Store) sweepTranscripts(ctx context.Context, live map[string]bool) error {
	dir := filepath.Join(s.Root, "transcripts")
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil
	}
	if err := privatefile.PrivateDir(dir); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	files, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := strings.TrimSuffix(file.Name(), ".jsonl")
		if live[name] || !file.Type().IsRegular() {
			continue
		}
		stem, ok := strings.CutSuffix(name, ".md")
		md, exact, _ := strings.Cut(stem, "-")
		if !ok || !cas.ValidID(md) || !cas.ValidID(exact) {
			continue
		}
		if err := root.Remove(file.Name()); err != nil {
			return err
		}
	}
	return nil
}
