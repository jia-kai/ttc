// Package cas stores immutable history artifacts by the SHA-256 of their raw bytes.
package cas

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"

	"github.com/klauspost/compress/zstd"
)

const inlineLimit = 64 << 10

// ErrTooLarge indicates the object exceeds the caller's raw byte limit.
var ErrTooLarge = errors.New("CAS object exceeds read limit")

// Store owns one SQLite connection and reusable concurrency-safe zstd codecs.
type Store struct {
	root, objects string
	db            *sql.DB
	encoder       *zstd.Encoder
	decoder       *zstd.Decoder
}

// Close releases resources after all readers and writers have stopped.
func (s *Store) Close() error {
	s.decoder.Close()
	return errors.Join(s.encoder.Close(), s.db.Close())
}

// ValidID reports whether id is a canonical lowercase SHA-256 digest.
func ValidID(id string) bool {
	if len(id) != sha256.Size*2 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Reader verifies and loads an object subject to a raw byte limit.
type Reader interface {
	Get(string, int64) ([]byte, error)
}

// Objects exposes content access without lifecycle or maintenance operations.
type Objects interface {
	Reader
	Writer
}

// Writer saves raw bytes and returns their canonical digest.
type Writer interface {
	Put([]byte) (string, error)
}

type batch struct {
	s  *Store
	tx *sql.Tx
}

// Batch publishes all objects in one commit if fn succeeds. Use only the
// supplied writer inside fn, never the Store, and do not retain the writer.
// A rollback may leave unreachable external files for the next sweep.
func (s *Store) Batch(fn func(Writer) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(batch{s, tx}); err != nil {
		return err
	}
	return tx.Commit()
}

// Put durably saves data, reusing an existing object with the same digest.
func (s *Store) Put(data []byte) (string, error) {
	var id string
	err := s.Batch(func(w Writer) error {
		var err error
		id, err = w.Put(data)
		return err
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

func (b batch) Put(data []byte) (string, error) {
	hash := sha256.Sum256(data)
	id := hex.EncodeToString(hash[:])
	// Reuse only verified content. A preexisting damaged object must not
	// acquire new references, especially while importing history.
	_, err := b.s.read(b.tx, hash, id, int64(len(data)))
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	// Equal sizes denote raw data. Avoid zstd's framing overhead for tiny
	// objects and keep incompressible bytes in their original form.
	encoded := data
	if len(data) == 0 {
		encoded = []byte{} // A zero-length BLOB, not SQL NULL.
	} else if len(data) > 12 { // A frame with checksum and a block needs at least 12 bytes.
		if compressed := b.s.encoder.EncodeAll(data, nil); len(compressed) < len(data) {
			encoded = compressed
		}
	}
	var inline any = encoded
	if len(encoded) > inlineLimit {
		if err := b.s.publish(id, encoded); err != nil {
			return "", err
		}
		inline = nil
	}
	_, err = b.tx.Exec(`INSERT INTO objects(id,raw_size,stored_size,data) VALUES(?,?,?,?)`, hash[:], len(data), len(encoded), inline)
	if err != nil {
		return "", err
	}
	return id, nil
}

// Get returns the verified raw bytes, rejecting objects larger than maxBytes
// before decompression. The limit must be nonnegative, including for empty data.
func (s *Store) Get(id string, maxBytes int64) ([]byte, error) {
	if !ValidID(id) || maxBytes < 0 {
		return nil, errors.New("invalid CAS object ID or read limit")
	}
	var hash [sha256.Size]byte
	hex.Decode(hash[:], []byte(id)) // ValidID checked above.
	return s.read(s.db, hash, id, maxBytes)
}

type queryer interface {
	QueryRow(string, ...any) *sql.Row
}

func (s *Store) read(q queryer, hash [sha256.Size]byte, id string, maxBytes int64) ([]byte, error) {
	var raw, size int64
	var encoded []byte
	// Never transfer an oversized BLOB from a damaged database to Go.
	err := q.QueryRow(`SELECT raw_size,stored_size,
		CASE WHEN typeof(data)='blob' AND length(data)<=? AND raw_size<=? THEN data END
		FROM objects WHERE id=?`, inlineLimit, maxBytes, hash[:]).Scan(&raw, &size, &encoded)
	if err != nil {
		return nil, fmt.Errorf("read CAS object %s: %w", id, err)
	}
	if raw > maxBytes {
		return nil, fmt.Errorf("%w: %s (%d > %d bytes)", ErrTooLarge, id, raw, maxBytes)
	}
	if raw < 0 || raw > math.MaxInt || size < 0 || size > raw {
		return nil, fmt.Errorf("invalid CAS sizes: %s", id)
	}
	if size > inlineLimit {
		encoded, err = s.external(id, size)
		if err != nil {
			return nil, err
		}
	} else if int64(len(encoded)) != size {
		return nil, fmt.Errorf("invalid inline CAS size: %s", id)
	}
	data := encoded
	if size < raw {
		// EncodeAll includes the content size for inputs of 256 bytes or
		// more. Check it before allocating based on a potentially corrupt row.
		var header zstd.Header
		if err := header.Decode(encoded); err != nil || (raw >= 256 && header.FrameContentSize != uint64(raw)) {
			return nil, fmt.Errorf("invalid CAS frame: %s", id)
		}
		data, err = s.decoder.DecodeAll(encoded, make([]byte, 0, raw))
		if err != nil {
			return nil, fmt.Errorf("decode CAS object %s: %w", id, err)
		}
	}
	if int64(len(data)) != raw || sha256.Sum256(data) != hash {
		return nil, fmt.Errorf("CAS integrity check failed: %s", id)
	}
	return data, nil
}
