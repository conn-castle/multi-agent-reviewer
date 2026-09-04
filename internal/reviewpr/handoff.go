package reviewpr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
)

func uploadRun(ctx context.Context, store artifacts.Store, bucket string, result prepare.Result, workDir string) error {
	for _, art := range result.Manifest.Artifacts {
		key, err := artifacts.RunKey(result.Manifest.RunID, art.Path)
		if err != nil {
			return err
		}
		path := filepath.Join(workDir, filepath.FromSlash(art.Path))
		file, info, err := artifacts.OpenRegular(path)
		if err != nil {
			return fmt.Errorf("prepared input %s could not be read for upload", art.Path)
		}
		if info.Size() != art.SizeBytes {
			_ = file.Close()
			return fmt.Errorf("prepared input %s changed before upload", art.Path)
		}
		err = store.PutImmutable(ctx, bucket, key, file, art.SizeBytes, art.SHA256, contentType(art.Path))
		closeErr := file.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return fmt.Errorf("prepared input %s could not be uploaded", art.Path)
		}
	}
	key, err := artifacts.ManifestKey(result.Manifest.RunID)
	if err != nil {
		return err
	}
	return store.PutImmutable(ctx, bucket, key, bytes.NewReader(result.ManifestBytes), result.ManifestSize, result.ManifestSHA256, "application/json")
}

func consumeRun(ctx context.Context, store artifacts.Store, bucket, dest string, prepared prepare.Result) (prepare.Manifest, []byte, error) {
	key, err := artifacts.ManifestKey(prepared.Manifest.RunID)
	if err != nil {
		return prepare.Manifest{}, nil, err
	}
	var buf bytes.Buffer
	if err := store.GetVerified(ctx, bucket, key, &buf, prepared.ManifestSize, prepared.ManifestSHA256); err != nil {
		return prepare.Manifest{}, nil, err
	}
	raw := buf.Bytes()
	var manifest prepare.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return prepare.Manifest{}, nil, fmt.Errorf("run manifest was not valid JSON")
	}
	if err := prepare.MatchConsumedManifest(manifest, prepared); err != nil {
		return prepare.Manifest{}, nil, err
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return prepare.Manifest{}, nil, fmt.Errorf("provider input directory could not be created")
	}
	success := false
	defer func() {
		if !success {
			_ = os.RemoveAll(dest)
		}
	}()
	if err := os.WriteFile(filepath.Join(dest, "run-manifest.json"), raw, 0o600); err != nil {
		return prepare.Manifest{}, nil, fmt.Errorf("run manifest could not be written")
	}
	for _, art := range manifest.Artifacts {
		artKey, err := artifacts.RunKey(prepared.Manifest.RunID, art.Path)
		if err != nil {
			return prepare.Manifest{}, nil, err
		}
		path := filepath.Join(dest, filepath.FromSlash(art.Path))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return prepare.Manifest{}, nil, fmt.Errorf("provider input directory could not be created")
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return prepare.Manifest{}, nil, fmt.Errorf("provider input %s could not be created", art.Path)
		}
		getErr := store.GetVerified(ctx, bucket, artKey, file, art.SizeBytes, art.SHA256)
		closeErr := file.Close()
		if getErr != nil {
			_ = os.Remove(path)
			return prepare.Manifest{}, nil, getErr
		}
		if closeErr != nil {
			return prepare.Manifest{}, nil, fmt.Errorf("provider input %s could not be written", art.Path)
		}
	}
	success = true
	return manifest, raw, nil
}

func contentType(path string) string {
	switch {
	case filepath.Ext(path) == ".json" || path == "run-manifest.json":
		return "application/json"
	case filepath.Ext(path) == ".md":
		return "text/markdown; charset=utf-8"
	case path == "diff.patch" || filepath.Ext(path) == ".patch":
		return "text/plain; charset=utf-8"
	case filepath.Ext(path) == ".gz":
		return "application/gzip"
	default:
		return "application/octet-stream"
	}
}
