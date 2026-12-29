package history

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"ttc/internal/cas"
	"ttc/internal/history/capture"
	"ttc/internal/messagestream"
)

const boundaryChunkBytes = (128 << 10) + 4

func boundaryArtifact(w cas.Writer, data []byte) (string, error) {
	m, err := boundaryChunks(w, data)
	if err != nil {
		return "", err
	}
	return capture.SaveManifest(w, m)
}

// Cut content-defined chunks only at UTF-8 boundaries. Return their index so
// callers can compose projections without reading back uncommitted CAS objects.
func boundaryChunks(w cas.Writer, data []byte) (capture.Manifest, error) {
	var m capture.Manifest
	if int64(len(data)) > boundaryArtifactBytes {
		return m, errors.New("boundary artifact exceeds 256 MiB")
	}
	m.Bytes, m.Hash = len(data), messagestream.Hash(data)
	const minChunk = 16 << 10
	const maxChunk = 128 << 10
	const window = 64
	var rolling uint64
	var ring [window]byte
	start := 0
	const base uint64 = 257
	power := uint64(1)
	for i := 0; i < window; i++ {
		power *= base
	}
	for i, c := range data {
		old := ring[i%window]
		ring[i%window] = c
		rolling = rolling*base + uint64(c) - uint64(old)*power
		size := i + 1 - start
		end := i + 1
		cut := size >= maxChunk || (size >= minChunk && (rolling&0xffff) == 0) || end == len(data)
		if cut && (end == len(data) || utf8.RuneStart(data[end])) {
			chunk := data[start:end]
			id, err := w.Put(chunk)
			if err != nil {
				return m, err
			}
			chars := utf8.RuneCount(chunk)
			m.Chunks = append(m.Chunks, capture.Chunk{Hash: id, Bytes: len(chunk), Chars: chars})
			m.Chars += chars
			start = end
		}
	}
	return m, nil
}

func (s *Store) readBoundaryChunk(ctx context.Context, c capture.Chunk) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b, err := s.cas.Get(c.Hash, boundaryChunkBytes)
	if err != nil {
		return nil, err
	}
	if len(b) != c.Bytes || utf8.RuneCount(b) != c.Chars {
		return nil, errors.New("boundary chunk integrity mismatch")
	}
	return b, nil
}

func (s *Store) boundaryTextPage(ctx context.Context, id string, offset, limit int) (string, int, error) {
	var out strings.Builder
	total, err := capture.VisitRange(s.cas, id, offset, limit, func(c capture.Chunk, start, count int) error {
		data, err := s.readBoundaryChunk(ctx, c)
		if err != nil {
			return err
		}
		for _, ch := range string(data) {
			if start > 0 {
				start--
				continue
			}
			out.WriteRune(ch)
			count--
			if count == 0 {
				break
			}
		}
		return nil
	})
	if err != nil {
		return "", 0, err
	}
	return out.String(), total, ctx.Err()
}

func (s *Store) readBoundaryAll(ctx context.Context, id string) ([]byte, error) {
	m, err := capture.LoadManifest(s.cas, id)
	if err != nil {
		return nil, err
	}
	data := make([]byte, 0, m.Bytes)
	for _, c := range m.Chunks {
		chunk, err := s.readBoundaryChunk(ctx, c)
		if err != nil {
			return nil, err
		}
		data = append(data, chunk...)
	}
	if m.Hash != "" && messagestream.Hash(data) != m.Hash {
		return nil, errors.New("boundary raw hash mismatch")
	}
	return data, ctx.Err()
}
