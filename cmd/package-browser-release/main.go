// package-browser-release prepares small interface5 metadata and a worker.
// Image bytes travel directly from ECR Public to customer ECR.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "browser release packaging failed:", err)
		os.Exit(1)
	}
}
func run() error {
	existingWorker := flag.String("worker", "", "exact worker used to compute native pins")
	input := flag.String("release", "", "packaged release.json")
	out := flag.String("out", "", "new output directory")
	compatibility := flag.String("compatibility", "", "qualified compatibility JSON (omitted produces an unavailable sidecar)")
	flag.Parse()
	if *input == "" || *out == "" || *existingWorker == "" || flag.NArg() != 0 {
		return fmt.Errorf("use --worker <exact-native-preparation-binary> --release <release.json> --out <new-directory>")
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
	workerRaw, err := os.ReadFile(*existingWorker)
	if err != nil {
		return err
	}
	workerHash := sha256.Sum256(workerRaw)
	if hex.EncodeToString(workerHash[:]) != bundle.NativeWorkerSHA {
		return fmt.Errorf("worker differs from the exact native-pin computation binary")
	}
	if err = os.WriteFile(filepath.Join(*out, "worker"), workerRaw, 0500); err != nil {
		return err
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
