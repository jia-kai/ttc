package cas

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"ttc/internal/privatefile"
)

// Open each directory relative to its parent with no symlink resolution. The
// shard descriptor also anchors stat and unlink if the directory is renamed.
func openDirAt(parent int, name string) (*os.File, error) {
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(parent, name, flags, 0)
	if err != nil {
		return nil, fmt.Errorf("open directory %s: %w", name, err)
	}
	dir := os.NewFile(uintptr(fd), name)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		dir.Close()
		return nil, err
	}
	if stat.Mode&0777 != 0700 || stat.Uid != uint32(os.Geteuid()) {
		dir.Close()
		return nil, fmt.Errorf("unsafe CAS directory %s", name)
	}
	return dir, nil
}

func (s *Store) openObjects() (*os.File, error) {
	root, err := openDirAt(unix.AT_FDCWD, s.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return openDirAt(int(root.Fd()), filepath.Base(s.objects))
}

func withShard(parent *os.File, shard string, run func(*os.File) error) error {
	dir, err := openDirAt(int(parent.Fd()), shard)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := run(dir); err != nil {
		return fmt.Errorf("object shard %s: %w", shard, err)
	}
	return nil
}

func (s *Store) publish(id string, data []byte) error {
	objects, err := s.openObjects()
	if err != nil {
		return err
	}
	defer objects.Close()
	if err := unix.Mkdirat(int(objects.Fd()), id[:2], 0700); err != nil && err != unix.EEXIST {
		return err
	}
	// Persist the shard itself before writing a file inside it.
	if err := objects.Sync(); err != nil {
		return err
	}
	return withShard(objects, id[:2], func(dir *os.File) error {
		// Anchor create, rename and directory sync to this open descriptor.
		path := fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), id[2:])
		return privatefile.AtomicFile(path, data, 0600)
	})
}

func privateObject(stat *unix.Stat_t) bool {
	return stat.Mode == unix.S_IFREG|0600 && stat.Uid == uint32(os.Geteuid()) && stat.Nlink == 1
}

func (s *Store) external(id string, size int64) ([]byte, error) {
	objects, err := s.openObjects()
	if err != nil {
		return nil, err
	}
	defer objects.Close()
	var data []byte
	err = withShard(objects, id[:2], func(dir *os.File) error {
		fd, err := unix.Openat(int(dir.Fd()), id[2:], unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		f := os.NewFile(uintptr(fd), id)
		defer f.Close()
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err != nil {
			return err
		}
		if !privateObject(&stat) || stat.Size != size {
			return fmt.Errorf("unsafe or damaged CAS object %s", id)
		}
		data = make([]byte, size)
		_, err = io.ReadFull(f, data)
		return err
	})
	return data, err
}
