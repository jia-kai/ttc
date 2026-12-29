package sqlitefile

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

// Open opens or creates a private database with one connection and immediate,
// fully synchronous transactions. The caller supplies a private parent directory
// and serializes initialization, including any transition to WAL mode.
func Open(path string) (*sql.DB, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		info, err := os.Lstat(path + suffix)
		if os.IsNotExist(err) {
			if suffix == "" {
				f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR|unix.O_NOFOLLOW, 0600)
				if err != nil {
					return nil, err
				}
				if err = f.Close(); err != nil {
					return nil, err
				}
			}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("stat %s%s: %w", filepath.Base(path), suffix, err)
		}
		stat := info.Sys().(*syscall.Stat_t)
		if !info.Mode().IsRegular() || stat.Nlink != 1 || stat.Uid != uint32(os.Geteuid()) {
			return nil, fmt.Errorf("%s%s must be a private regular file, not a link", filepath.Base(path), suffix)
		}
		// Never open and close the inode of an active database here: POSIX
		// releases all SQLite byte-range locks held by this process on close.
		if info.Mode().Perm() != 0600 {
			if err = unix.Fchmodat(unix.AT_FDCWD, path+suffix, 0600, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return nil, err
			}
		}
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=synchronous(FULL)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}
