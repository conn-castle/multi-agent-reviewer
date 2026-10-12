package prepare

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

// errCheckoutChanged reports a file created, deleted or resized under a pack
// in progress (for example a git maintenance lock file). The pack is retried
// from scratch; a checkout that keeps changing fails explicitly.
var errCheckoutChanged = errors.New("checkout changed during archival")

// packAttempts bounds retries of a pack racing concurrent writers.
const packAttempts = 3

// packUnstable reports a pack failure caused by concurrent modification.
// archive/tar does not replay ErrWriteTooLong from later calls (a short body
// instead fails the next header with "missed writing %d bytes"), so the copy
// path maps overlong bodies to errCheckoutChanged first and checks sizes
// explicitly; matching the raw tar error here is only a backstop.
func packUnstable(err error) bool {
	return errors.Is(err, errCheckoutChanged) ||
		errors.Is(err, tar.ErrWriteTooLong)
}

// PackCheckout writes a gzip tar of checkout without following links.
func PackCheckout(checkout, dest string) error {
	return PackCheckoutContext(context.Background(), checkout, dest)
}

// PackCheckoutContext stops local archival when trusted orchestration cancels.
func PackCheckoutContext(ctx context.Context, checkout, dest string) error {
	absCheckout, err := filepath.Abs(checkout)
	if err != nil {
		return failure.Wrap("checkout archive could not be created", err)
	}
	err = packOnce(ctx, absCheckout, dest)
	for attempt := 1; packUnstable(err) && attempt < packAttempts; attempt++ {
		err = packOnce(ctx, absCheckout, dest)
	}
	if err != nil {
		var authored *failure.Error
		if errors.As(err, &authored) {
			return err
		}
		return failure.Wrap("checkout archive could not be created", err)
	}
	return nil
}

func packOnce(ctx context.Context, absCheckout, dest string) error {
	if err := validatePackedLinks(ctx, absCheckout); err != nil {
		return err
	}
	file, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return failure.Wrap("checkout archive could not be created", err)
	}
	success := false
	defer func() {
		_ = file.Close()
		if !success {
			_ = os.Remove(dest)
		}
	}()
	gz := gzip.NewWriter(file)
	tw := tar.NewWriter(gz)
	// A concurrent writer (for example background git maintenance creating
	// and removing lock files) may change an entry mid-walk. Vanished or
	// replaced entries report errCheckoutChanged so the whole pack retries
	// from scratch; a checkout that keeps changing fails explicitly after
	// bounded attempts. The checkout root itself is never skipped: packing
	// a missing root must fail, not publish an empty archive.
	vanished := func(full string, err error) error {
		if err == nil {
			return nil
		}
		if full == absCheckout {
			return err
		}
		if os.IsNotExist(err) {
			return errCheckoutChanged
		}
		return err
	}
	err = filepath.Walk(absCheckout, func(full string, info os.FileInfo, walkErr error) error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if walkErr != nil {
			return vanished(full, walkErr)
		}
		rel, err := filepath.Rel(absCheckout, full)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		name := filepath.ToSlash(rel)
		if err := validArchiveName(name); err != nil {
			return err
		}
		lstat, err := os.Lstat(full)
		if err != nil {
			return vanished(full, err)
		}
		header, err := tar.FileInfoHeader(lstat, "")
		if err != nil {
			return err
		}
		header.Name = name
		header.Format = tar.FormatPAX
		switch lstat.Mode() & os.ModeType {
		case os.ModeSymlink:
			target, err := os.Readlink(full)
			if err != nil {
				return vanished(full, err)
			}
			if err := validLinkTarget(name, target); err != nil {
				return err
			}
			header.Typeflag = tar.TypeSymlink
			header.Linkname = target
			header.Size = 0
			return tw.WriteHeader(header)
		case 0:
			if !lstat.Mode().IsRegular() {
				return failure.New("checkout contains an unsupported file type")
			}
			// Open before announcing: the descriptor pins the content,
			// so a file deleted after listing still packs exactly.
			// Opening a path that became a directory succeeds on
			// Linux, so the opened descriptor is rechecked below.
			f, err := os.OpenFile(full, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
			if err != nil {
				return vanished(full, err)
			}
			stat, err := f.Stat()
			if err != nil {
				_ = f.Close()
				return err
			}
			if !stat.Mode().IsRegular() {
				_ = f.Close()
				return errCheckoutChanged
			}
			header, err := tar.FileInfoHeader(stat, "")
			if err != nil {
				_ = f.Close()
				return err
			}
			header.Name = name
			header.Format = tar.FormatPAX
			if err := tw.WriteHeader(header); err != nil {
				_ = f.Close()
				return err
			}
			written, copyErr := io.Copy(tw, archiveReader{ctx, f})
			closeErr := f.Close()
			if copyErr != nil {
				if errors.Is(copyErr, tar.ErrWriteTooLong) {
					return errCheckoutChanged
				}
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			if written != stat.Size() {
				return errCheckoutChanged
			}
			return nil
		case os.ModeDir:
			header.Name = name + "/"
			header.Typeflag = tar.TypeDir
			return tw.WriteHeader(header)
		default:
			return failure.New("checkout contains an unsupported file type")
		}
	})
	if err != nil {
		_ = tw.Close()
		_ = gz.Close()
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	success = true
	return nil
}

// ExtractCheckout extracts archive into dest with path and link-target checks.
func ExtractCheckout(archive, dest string) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return failure.New("checkout archive could not be extracted")
	}
	file, err := os.Open(archive)
	if err != nil {
		return failure.New("checkout archive could not be extracted")
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return failure.New("checkout archive could not be extracted")
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return failure.New("checkout archive could not be extracted")
		}
		name := path.Clean(header.Name)
		if err := validArchiveName(name); err != nil {
			return err
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		if !withinRoot(dest, target) {
			return failure.New("checkout archive contained an unsafe path")
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return failure.New("checkout archive could not be extracted")
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return failure.New("checkout archive could not be extracted")
			}
			perm := (os.FileMode(header.Mode) & 0o777) | 0o600
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, perm)
			if err != nil {
				return failure.New("checkout archive could not be extracted")
			}
			_, copyErr := io.Copy(out, tr)
			closeErr := out.Close()
			if copyErr != nil || closeErr != nil {
				return failure.New("checkout archive could not be extracted")
			}
		case tar.TypeSymlink:
			if err := validLinkTarget(name, header.Linkname); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return failure.New("checkout archive could not be extracted")
			}
			if err := os.Symlink(header.Linkname, target); err != nil {
				return failure.New("checkout archive could not be extracted")
			}
		default:
			return failure.New("checkout archive contained an unsupported file type")
		}
	}
}

func validatePackedLinks(ctx context.Context, root string) error {
	vanished := func(full string, err error) error {
		if err == nil {
			return nil
		}
		if full == root {
			return err
		}
		if os.IsNotExist(err) {
			return errCheckoutChanged
		}
		return err
	}
	return filepath.Walk(root, func(full string, info os.FileInfo, err error) error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if err != nil {
			return vanished(full, err)
		}
		lstat, err := os.Lstat(full)
		if err != nil {
			return vanished(full, err)
		}
		if lstat.Mode()&os.ModeSymlink == 0 {
			return nil
		}
		rel, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		target, err := os.Readlink(full)
		if err != nil {
			return vanished(full, err)
		}
		return validLinkTarget(filepath.ToSlash(rel), target)
	})
}

func validArchiveName(name string) error {
	name = strings.TrimSuffix(name, "/")
	if name == "" || name == "." || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return failure.New("checkout archive contained an unsafe path")
	}
	if path.Clean(name) != name && path.Clean(name)+"/" != name {
		cleaned := strings.TrimSuffix(path.Clean(name), "/")
		if cleaned != strings.TrimSuffix(name, "/") {
			return failure.New("checkout archive contained an unsafe path")
		}
	}
	for _, segment := range strings.Split(strings.TrimSuffix(name, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." {
			return failure.New("checkout archive contained an unsafe path")
		}
	}
	return nil
}

func validLinkTarget(entryName, target string) error {
	if target == "" || strings.HasPrefix(target, "/") {
		return failure.New("checkout archive contained an unsafe link")
	}
	dir := path.Dir(entryName)
	resolved := path.Clean(path.Join(dir, target))
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return failure.New("checkout archive contained an unsafe link")
	}
	return nil
}

func withinRoot(root, target string) bool {
	root = filepath.Clean(root)
	target = filepath.Clean(target)
	if root == target {
		return true
	}
	sep := string(os.PathSeparator)
	return strings.HasPrefix(target, root+sep)
}

type archiveReader struct {
	ctx context.Context
	r   io.Reader
}

func (r archiveReader) Read(p []byte) (int, error) {
	if r.ctx.Err() != nil {
		return 0, context.Cause(r.ctx)
	}
	return r.r.Read(p)
}
