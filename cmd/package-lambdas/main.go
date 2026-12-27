// package-lambdas builds MAR's Lambda deployment packages from this checkout
// into internal/lambdacode/archives, where the next worker build embeds them.
// The same source and Go toolchain always produce the same bytes.
package main

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

const (
	archives = "internal/lambdacode/archives"
	notices  = "docs/redistribution"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "Lambda packaging failed:", err)
		os.Exit(1)
	}
}

func run() error {
	if _, err := os.Stat(archives); err != nil {
		return errors.New("run package-lambdas from the repository root")
	}
	work, err := os.MkdirTemp("", "mar-lambdas-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	for _, name := range install.LambdaPackages {
		binary := filepath.Join(work, name)
		build := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-tags", "lambda.norpc", "-ldflags=-s -w -buildid=", "-o", binary, "./cmd/"+name)
		build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64", "GOAMD64=v1")
		build.Stdout, build.Stderr = os.Stdout, os.Stderr
		if err := build.Run(); err != nil {
			return fmt.Errorf("build %s: %w", name, err)
		}
		executable, err := os.ReadFile(binary)
		if err != nil {
			return err
		}
		raw, err := archive(executable, os.DirFS(notices))
		if err != nil {
			return fmt.Errorf("archive %s: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(archives, name+".zip"), raw, 0o644); err != nil {
			return err
		}
		id := install.IdentifyCode(raw)
		fmt.Printf("%s.zip\t%d bytes\tsha256 %s\n", name, id.Bytes, id.SHA256)
	}
	return nil
}

// archive is bootstrap at the root plus the third-party notices the container
// images carry. Fixed times and modes and sorted names keep it reproducible.
func archive(bootstrap []byte, notices fs.FS) ([]byte, error) {
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	add := func(name string, mode fs.FileMode, body []byte) error {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)}
		header.SetMode(mode)
		w, err := z.CreateHeader(header)
		if err == nil {
			_, err = w.Write(body)
		}
		return err
	}
	if err := add("bootstrap", 0o755, bootstrap); err != nil {
		return nil, err
	}
	files := 0
	err := fs.WalkDir(notices, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		body, err := fs.ReadFile(notices, name)
		if err != nil {
			return err
		}
		files++
		return add(path.Join("third-party", name), 0o644, body)
	})
	if err != nil {
		return nil, err
	}
	if files == 0 {
		return nil, errors.New("third-party notices are missing")
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
