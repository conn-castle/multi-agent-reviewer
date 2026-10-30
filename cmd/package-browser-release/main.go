// package-browser-release prepares small interface5 metadata and a worker.
// Image bytes travel directly from ECR Public to customer ECR.
package main

import (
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
	compatibility := flag.String("compatibility", "", "qualified compatibility JSON (omitted produces an unavailable sidecar)")
	flag.Parse()
	if *input == "" || *out == "" || flag.NArg() != 0 {
		return fmt.Errorf("use --release <release.json> --out <new-directory>")
	}
	raw, err := os.ReadFile(*input)
	if err != nil {
		return err
	}
	if len(raw) > 2<<20 {
		return fmt.Errorf("release.json exceeds 2 MiB")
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
	if err = os.WriteFile(filepath.Join(*out, "release.json"), raw, 0600); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	worker := filepath.Join(*out, "worker")
	command := exec.CommandContext(ctx, "go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w -buildid=", "-o", worker, "./cmd/browser-install")
	command.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err = command.Run(); err != nil {
		return fmt.Errorf("build installation worker: %w", err)
	}
	manifest := map[string]any{"version": bundle.Version, "release_id": bundle.ID(), "installer_interface": 5, "artifacts": map[string]any{}}
	for _, kind := range []string{"worker", "release"} {
		fileName := kind
		if kind == "release" {
			fileName = "release.json"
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
	if err = writeCompatibility(*out, *compatibility, bundle, manifest); err != nil {
		return err
	}
	result, _ := json.MarshalIndent(manifest, "", "  ")
	return os.WriteFile(filepath.Join(*out, "manifest.json"), append(result, '\n'), 0600)
}
