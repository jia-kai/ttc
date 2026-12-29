package cas

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"

	"ttc/internal/privatefile"
	"ttc/internal/sqlitefile"
)

const schemaVersion = 1
const databaseName = "cas.sqlite"

// NeedsUpgrade reports whether Open requires exclusive use of the history
// directory. The caller must serialize this check with other initializers.
func NeedsUpgrade(root string) (bool, error) {
	if _, err := os.Lstat(root); os.IsNotExist(err) {
		return true, nil
	}
	if err := privatefile.PrivateDir(root); err != nil {
		return false, err
	}
	path := filepath.Join(root, databaseName)
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		return true, nil
	}
	db, err := sqlitefile.Open(path)
	if err != nil {
		return false, err
	}
	defer db.Close()
	return needsUpgrade(db)
}

func needsUpgrade(db *sql.DB) (bool, error) {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return false, err
	}
	switch version {
	case schemaVersion:
		return false, nil
	case 0:
		var nonempty bool
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%')`).Scan(&nonempty); err != nil {
			return false, err
		}
		if !nonempty {
			return true, nil
		}
	}
	return false, fmt.Errorf("incompatible CAS schema %d (require %d)", version, schemaVersion)
}

// Open opens the private store at root, initializing an empty database. The
// caller must exclude all other users during schema upgrades and sweeps.
func Open(root string) (*Store, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err = privatefile.PrivateDir(root); err != nil {
		return nil, err
	}
	// SQLite may report BUSY despite busy_timeout when first enabling WAL.
	dir, err := os.OpenFile(root, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if err = unix.Flock(int(dir.Fd()), unix.LOCK_EX); err != nil {
		return nil, err
	}
	s := &Store{root: root, objects: filepath.Join(root, "objects")}
	if err = privatefile.PrivateDir(s.objects); err != nil {
		return nil, err
	}
	s.db, err = sqlitefile.Open(filepath.Join(root, databaseName))
	if err != nil {
		return nil, err
	}
	if err = s.initialize(); err != nil {
		s.db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) initialize() error {
	upgrade, err := needsUpgrade(s.db)
	if err != nil {
		return err
	}
	if _, err = s.db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		return err
	}
	if upgrade {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		_, err = tx.Exec(fmt.Sprintf(`CREATE TABLE objects (
			id BLOB PRIMARY KEY CHECK(length(id)=32),
			raw_size INTEGER NOT NULL CHECK(raw_size>=0),
			stored_size INTEGER NOT NULL CHECK(stored_size BETWEEN 0 AND raw_size),
			data BLOB,
			CHECK(CASE WHEN stored_size<=%d THEN data IS NOT NULL AND length(data)=stored_size ELSE data IS NULL END)
		) STRICT, WITHOUT ROWID;
		PRAGMA user_version=%d`, inlineLimit, schemaVersion))
		if err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
	}
	if err = privatefile.SyncDir(s.root); err != nil {
		return err
	}
	if err = privatefile.SyncDir(filepath.Dir(s.root)); err != nil {
		return err
	}
	s.encoder, err = zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return err
	}
	s.decoder, err = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecodeAllCapLimit(true))
	return err
}
