package prepare

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

// PackCheckout writes a gzip tar of checkout without following links.
func PackCheckout(checkout, dest string) error {
	absCheckout, err := filepath.Abs(checkout)
	if err != nil {
		return failure.New("checkout archive could not be created")
	}
	if err := validatePackedLinks(absCheckout); err != nil {
		return err
	}
	file, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return failure.New("checkout archive could not be created")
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
	err = filepath.Walk(absCheckout, func(full string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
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
			return err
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
				return err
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
			if err := tw.WriteHeader(header); err != nil {
				return err
			}
			f, err := os.OpenFile(full, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(tw, f)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			return closeErr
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
		return failure.New("checkout archive could not be created")
	}
	if err := tw.Close(); err != nil {
		return failure.New("checkout archive could not be created")
	}
	if err := gz.Close(); err != nil {
		return failure.New("checkout archive could not be created")
	}
	if err := file.Close(); err != nil {
		return failure.New("checkout archive could not be created")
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

func validatePackedLinks(root string) error {
	return filepath.Walk(root, func(full string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		lstat, err := os.Lstat(full)
		if err != nil {
			return err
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
			return err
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
