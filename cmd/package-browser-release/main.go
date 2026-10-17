// package-browser-release prepares private customer distribution files. It
// reads pinned release images using the operator's local registry credentials;
// it never uploads artifacts or copies those credentials into the package.
package main

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "browser release packaging failed:", err)
		os.Exit(1)
	}
}
func run() error {
	input := flag.String("release", "", "packaged release.json")
	out := flag.String("out", "", "new output directory")
	flag.Parse()
	if *input == "" || *out == "" || flag.NArg() != 0 {
		return fmt.Errorf("use --release <release.json> --out <new-directory>")
	}
	raw, err := os.ReadFile(*input)
	if err != nil {
		return err
	}
	bundle, err := install.DecodeBundle(raw)
	if err != nil {
		return err
	}
	if len(bundle.BootstrapTemplate) == 0 {
		return fmt.Errorf("release lacks the endpoint bootstrap template")
	}
	if err = os.Mkdir(*out, 0700); err != nil {
		return err
	}
	contents := filepath.Join(*out, "contents")
	if err = os.Mkdir(contents, 0700); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(contents, "release.json"), raw, 0600); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	for _, target := range install.Targets {
		fmt.Println("Packaging verified image", target)
		ref, err := name.NewDigest(bundle.Images[target], name.StrictValidation)
		if err != nil {
			return err
		}
		image, err := remote.Image(ref, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
		if err != nil {
			return fmt.Errorf("read %s image (%T)", target, err)
		}
		digest, err := image.Digest()
		if err != nil || digest.String() != ref.DigestStr() {
			return fmt.Errorf("%s image digest mismatch", target)
		}
		config, err := image.ConfigFile()
		if err != nil || config.OS != "linux" || config.Architecture != "amd64" {
			return fmt.Errorf("%s must be linux/amd64", target)
		}
		path, err := layout.Write(filepath.Join(contents, "images", target), empty.Index)
		if err != nil {
			return err
		}
		if err = path.AppendImage(image); err != nil {
			return fmt.Errorf("cache %s image (%T)", target, err)
		}
	}
	worker := filepath.Join(*out, "worker")
	command := exec.CommandContext(ctx, "go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w -buildid=", "-o", worker, "./cmd/browser-install")
	command.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err = command.Run(); err != nil {
		return fmt.Errorf("build installation worker: %w", err)
	}
	archive, err := os.Create(filepath.Join(*out, "bundle.tar"))
	if err != nil {
		return err
	}
	tw := tar.NewWriter(archive)
	err = filepath.WalkDir(contents, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == contents {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("release contains nonregular files")
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name, err = filepath.Rel(contents, path)
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(header.Name)
		if err = tw.WriteHeader(header); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		_, err = io.Copy(tw, file)
		return err
	})
	if err != nil {
		return err
	}
	if err = tw.Close(); err != nil {
		return err
	}
	if err = archive.Close(); err != nil {
		return err
	}
	manifest := map[string]any{"version": bundle.Version, "release_id": bundle.ID(), "installer_interface": 2, "artifacts": map[string]any{}}
	for _, kind := range []string{"worker", "bundle"} {
		fileName := kind
		if kind == "bundle" {
			fileName = "bundle.tar"
		}
		f, err := os.Open(filepath.Join(*out, fileName))
		if err != nil {
			return err
		}
		hash := sha256.New()
		size, err := io.Copy(hash, f)
		f.Close()
		if err != nil {
			return err
		}
		manifest["artifacts"].(map[string]any)[kind] = map[string]any{"sha256": hex.EncodeToString(hash.Sum(nil)), "bytes": size, "file": fileName}
	}
	result, _ := json.MarshalIndent(manifest, "", "  ")
	return os.WriteFile(filepath.Join(*out, "manifest.json"), append(result, '\n'), 0600)
}
