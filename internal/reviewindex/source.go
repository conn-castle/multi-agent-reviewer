package reviewindex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"golang.org/x/sys/unix"
)

// directory reads bucket-relative keys under a single, pinned filesystem root.
// Three outcomes are facts about the stored data: an entry that does not exist
// at any lookup (fs.ErrNotExist), an entry that file system metadata shows is
// of the wrong type (fs.ErrInvalid; it is never read), and content that fails
// its size limit or changes length while read. Every other operating system
// error is a failure of the sweep: it is returned and recorded in failure,
// naming the operation and the key of the failing component.
type directory struct {
	root    *os.File
	unsafe  map[string]bool
	failure *error
	// file reports a listed key where the layout places a file. A directory
	// there is the wrong type and is not descended into.
	file func(key string) bool
}

func openDirectory(path string) (directory, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return directory{}, err
	}
	if absolute == "/" {
		return directory{}, errors.New("source must be a mirror directory")
	}
	// Resolve each component without following symlinks, including in DIR.
	root, err := os.Open("/")
	if err != nil {
		return directory{}, err
	}
	defer root.Close()
	f, err := directory{root: root}.open(strings.TrimPrefix(absolute, "/"), true)
	return directory{root: f, unsafe: map[string]bool{}, failure: new(error)}, err
}

// fail records the sweep's first failure and returns it.
func (d directory) fail(op, key string, err error) error {
	err = fmt.Errorf("%s %q: %w", op, key, err)
	if d.failure != nil && *d.failure == nil {
		*d.failure = err
	}
	return err
}

// open opens a regular file, or a directory when dir is set, checking each
// component's metadata before opening it.
func (d directory) open(key string, dir bool) (*os.File, error) {
	parts := strings.Split(key, "/")
	fd := int(d.root.Fd())
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, fs.ErrInvalid
		}
		next, err := d.openAt(fd, strings.Join(parts[:i+1], "/"), part, dir || i < len(parts)-1)
		if i > 0 {
			_ = unix.Close(fd)
		}
		if err != nil {
			return nil, err
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), key), nil
}

func (d directory) openAt(fd int, key, name string, dir bool) (int, error) {
	want, flags := uint32(unix.S_IFREG), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK
	if dir {
		want, flags, key = unix.S_IFDIR, flags|unix.O_DIRECTORY, key+"/"
	}
	var st unix.Stat_t
	if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		return -1, fs.ErrNotExist
	} else if err != nil {
		return -1, d.fail("stat", key, err)
	}
	if uint32(st.Mode)&unix.S_IFMT != want {
		return -1, fs.ErrInvalid
	}
	next, err := unix.Openat(fd, name, flags, 0)
	if errors.Is(err, unix.ENOENT) {
		return -1, fs.ErrNotExist
	}
	if err != nil {
		return -1, d.fail("open", key, err)
	}
	// The opened object must itself have the expected type.
	if err = unix.Fstat(next, &st); err != nil || uint32(st.Mode)&unix.S_IFMT != want {
		_ = unix.Close(next)
		if err != nil {
			return -1, d.fail("stat", key, err)
		}
		return -1, fs.ErrInvalid
	}
	return next, nil
}

func (d directory) GetExact(ctx context.Context, _ string, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	if err := ctx.Err(); err != nil {
		return 0, "", err
	}
	if artifacts.ValidRelativePath(key) != nil {
		return 0, "", fs.ErrInvalid
	}
	f, err := d.open(key, false)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, "", d.fail("stat", key, err)
	}
	if info.Size() > maxBytes {
		return info.Size(), "", artifacts.ErrSizeLimit
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dest, h), io.LimitReader(f, maxBytes+1))
	if err != nil {
		return n, "", d.fail("read", key, err)
	}
	if n > maxBytes {
		return n, "", artifacts.ErrSizeLimit
	}
	if n != info.Size() {
		return n, "", fs.ErrInvalid
	}
	return n, hex.EncodeToString(h.Sum(nil)), ctx.Err()
}

func (d directory) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sum string) error {
	n, got, err := d.GetExact(ctx, bucket, key, dest, size)
	if errors.Is(err, artifacts.ErrSizeLimit) || err == nil && (n != size || got != sum) {
		return artifacts.ErrIntegrity
	}
	return err
}

// ListKeys lists names under a directory prefix, which must exist. An entry
// of the wrong type, neither a regular file nor a directory or a directory
// where the layout places a file, is returned as its key, marked unsafe,
// without being opened, so the caller can report it. Any other error fails the
// listing with no partial result. The directory must not change while it is
// read.
func (d directory) ListKeys(ctx context.Context, _ string, prefix string) ([]string, error) {
	prefix = strings.TrimSuffix(prefix, "/")
	if artifacts.ValidRelativePath(prefix) != nil {
		return nil, fs.ErrInvalid
	}
	root, err := d.open(prefix, true)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) {
		return nil, fmt.Errorf("source directory has no %s/ directory", prefix)
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var keys []string
	var walk func(*os.File, string) error
	walk = func(dir *os.File, folder string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := dir.ReadDir(-1)
		if err != nil {
			return d.fail("list", folder+"/", err)
		}
		for _, entry := range entries {
			key := folder + "/" + entry.Name()
			if artifacts.ValidRelativePath(key) != nil || (!entry.IsDir() && !entry.Type().IsRegular()) || entry.IsDir() && d.file != nil && d.file(key) {
				d.unsafe[key] = true
				keys = append(keys, key)
				continue
			}
			if !entry.IsDir() {
				keys = append(keys, key)
				continue
			}
			// Empty and malformed run prefixes must be visible too.
			if folder == "runs" {
				keys = append(keys, key+"/")
				if !artifacts.ValidID(entry.Name()) {
					continue
				}
			}
			child, err := d.openAt(int(dir.Fd()), key, entry.Name(), true)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if errors.Is(err, fs.ErrInvalid) {
				d.unsafe[key] = true
				keys = append(keys, key)
				continue
			}
			if err != nil {
				return err
			}
			f := os.NewFile(uintptr(child), key)
			err = walk(f, key)
			_ = f.Close()
			if err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(root, prefix); err != nil {
		return nil, err
	}
	slices.Sort(keys)
	return slices.Compact(keys), nil
}
