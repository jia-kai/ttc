// Package resultdelivery describes the model-facing delivery of a tool result.
package resultdelivery

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"ttc/internal/scratch"
)

// Delivery preserves the original literal text offered to the model. Overflow
// is set when the inline text is a notice rather than the projected payload.
type Delivery struct {
	Text     string `json:"text"`
	Overflow *Ref   `json:"overflow,omitempty"`
}

// Ref describes an ephemeral copy of the withheld, UTF-8 model projection.
// An empty Path records that a scratch file could not be saved at delivery.
type Ref struct {
	Path   string `json:"path,omitempty"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256,omitempty"`
}

// Save atomically publishes a private scratch copy named by the SHA-256 of
// the exact text, replacing any previous file at that name without reading it.
func Save(text string) (Ref, error) {
	root, err := scratch.Verify()
	if err != nil {
		return Ref{}, err
	}
	return saveAt(root, text)
}

func saveAt(root, text string) (Ref, error) {
	dir, err := openTools(root, true)
	if err != nil {
		return Ref{}, err
	}
	defer unix.Close(dir)
	temp := ".res-" + rand.Text()
	fd, err := unix.Openat(dir, temp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return Ref{}, err
	}
	defer unix.Unlinkat(dir, temp, 0)
	file := os.NewFile(uintptr(fd), temp)
	if err = file.Chmod(0600); err == nil {
		_, err = file.WriteString(text)
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return Ref{}, err
	}
	sum := sha256.Sum256([]byte(text))
	digest := hex.EncodeToString(sum[:])
	name := "res-" + digest
	if err := unix.Renameat(dir, temp, dir, name); err != nil {
		return Ref{}, err
	}
	return Ref{Path: filepath.Join(root, "tools", name), Bytes: int64(len(text)), SHA256: digest}, nil
}

// Open each private directory relative to the already-open parent, so a
// concurrent rename can't redirect reads or writes through a symlink.
func openTools(root string, create bool) (int, error) {
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	parent, err := unix.Open(filepath.Dir(root), flags, 0)
	if err != nil {
		return -1, err
	}
	defer unix.Close(parent)
	uidDir, err := unix.Openat(parent, filepath.Base(root), flags, 0)
	if err != nil {
		return -1, err
	}
	defer unix.Close(uidDir)
	if err := verifyPrivateDir(uidDir); err != nil {
		return -1, err
	}
	dir, err := unix.Openat(uidDir, "tools", flags, 0)
	if create && errors.Is(err, unix.ENOENT) {
		if err := createTools(uidDir); err != nil {
			return -1, err
		}
		dir, err = unix.Openat(uidDir, "tools", flags, 0)
	}
	if err != nil {
		return -1, err
	}
	if err := verifyPrivateDir(dir); err != nil {
		unix.Close(dir)
		return -1, err
	}
	return dir, nil
}

// Normalize the new directory before publishing it, so concurrent saves never
// see an umask-restricted directory and existing entries are never chmodded.
func createTools(uidDir int) error {
	temp := ".tools-" + rand.Text()
	if err := unix.Mkdirat(uidDir, temp, 0700); err != nil {
		return err
	}
	defer unix.Unlinkat(uidDir, temp, unix.AT_REMOVEDIR)
	// O_PATH can pin even a mode-000 directory without following symlinks.
	fd, err := unix.Openat(uidDir, temp, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	err = unix.Fchmodat(fd, "", 0700, unix.AT_EMPTY_PATH)
	if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) {
		// Older kernels may lack fchmodat2 or its AT_EMPTY_PATH support.
		err = unix.Chmod("/proc/self/fd/"+strconv.Itoa(fd), 0700)
	}
	if err != nil {
		return err
	}
	if err := verifyPrivateDir(fd); err != nil {
		return err
	}
	err = unix.Renameat2(uidDir, temp, uidDir, "tools", unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EEXIST) {
		return nil // The caller will validate the winning directory before use.
	}
	return err
}

func verifyPrivateDir(fd int) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	if stat.Mode&07777 != 0700 || stat.Uid != uint32(os.Geteuid()) {
		return errors.New("unsafe tool scratch directory")
	}
	return nil
}

func validResultSuffix(suffix string) bool {
	return suffix != "" && strings.IndexFunc(suffix, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	}) == -1
}

// Available verifies an overflow file without following symlinks, reading at
// most the recorded byte count plus one. Inline delivery has no scratch dependency.
func (d Delivery) Available() bool {
	if d.Overflow == nil {
		return true
	}
	if d.Overflow.Path == "" {
		return false
	}
	root, err := scratch.Check()
	return err == nil && d.Overflow.availableAt(root)
}

func (r Ref) availableAt(root string) bool {
	dir := filepath.Join(root, "tools")
	name := filepath.Base(r.Path)
	// Digest names and historical call-ID names share the same safe alphabet.
	suffix, ok := strings.CutPrefix(name, "res-")
	if !ok || !validResultSuffix(suffix) || r.Path != filepath.Join(dir, name) || r.Bytes < 0 || r.Bytes == math.MaxInt64 || len(r.SHA256) != 2*sha256.Size {
		return false
	}
	dfd, err := openTools(root, false)
	if err != nil {
		return false
	}
	defer unix.Close(dfd)
	fd, err := unix.Openat(dfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	var stat unix.Stat_t
	if unix.Fstat(fd, &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&07777 != 0600 || stat.Uid != uint32(os.Geteuid()) || stat.Size != r.Bytes {
		return false
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, r.Bytes+1))
	return err == nil && n == r.Bytes && hex.EncodeToString(h.Sum(nil)) == r.SHA256
}
