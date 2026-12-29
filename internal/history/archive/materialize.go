// Package archive publishes private, readable copies of child failure transcripts.
package archive

import (
	"errors"
	"path/filepath"

	"ttc/internal/cas"
	"ttc/internal/privatefile"
)

// Name identifies a Markdown export by both content IDs. Different exact records
// can produce the same presentation, and each needs its own .jsonl companion.
func Name(mdID, jsonlID string) (string, error) {
	if !cas.ValidID(mdID) || !cas.ValidID(jsonlID) {
		return "", errors.New("invalid child transcript IDs")
	}
	return mdID + "-" + jsonlID + ".md", nil
}

// Materialize publishes the pair just saved to CAS and returns the Markdown
// path. Replacing stale copies is safe; only CAS holds authoritative bytes.
func Materialize(root, mdID, jsonlID string, md, jsonl []byte) (string, error) {
	name, err := Name(mdID, jsonlID)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, "transcripts")
	if err := privatefile.PrivateDir(dir); err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if err := privatefile.AtomicFile(path, md, 0600); err != nil {
		return "", err
	}
	if err := privatefile.AtomicFile(path+".jsonl", jsonl, 0600); err != nil {
		return "", err
	}
	return path, nil
}
