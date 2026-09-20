package stage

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

// UploadRun writes prepared objects then the run manifest last.
func UploadRun(ctx context.Context, store artifacts.Store, bucket string, result prepare.Result, workDir string) error {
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
		err = artifacts.PutVerified(ctx, store, bucket, key, file, art.SizeBytes, art.SHA256, ContentType(art.Path))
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
	return artifacts.PutVerified(ctx, store, bucket, key, bytes.NewReader(result.ManifestBytes), result.ManifestSize, result.ManifestSHA256, "application/json")
}

// LoadedRun is a verified run manifest plus its derived object identity.
type LoadedRun struct {
	Manifest ManifestView
	Raw      []byte
	Size     int64
	SHA256   string
}

// ManifestView is prepare.Manifest without importing callers into prepare details.
type ManifestView = prepare.Manifest

// LoadRunManifest downloads the completion marker and derives its size and digest.
func LoadRunManifest(ctx context.Context, store artifacts.Store, bucket, runID string) (LoadedRun, error) {
	key, err := artifacts.ManifestKey(runID)
	if err != nil {
		return LoadedRun{}, err
	}
	var buf bytes.Buffer
	size, sum, err := store.GetExact(ctx, bucket, key, &buf, artifacts.MaxManifestBytes)
	if err != nil {
		return LoadedRun{}, err
	}
	raw := buf.Bytes()
	var manifest prepare.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return LoadedRun{}, fmt.Errorf("run manifest was not valid JSON")
	}
	if err := prepare.ValidateStandaloneManifest(manifest); err != nil {
		return LoadedRun{}, err
	}
	if manifest.RunID != runID {
		return LoadedRun{}, fmt.Errorf("run manifest identity is invalid")
	}
	return LoadedRun{Manifest: manifest, Raw: raw, Size: size, SHA256: sum}, nil
}

// ConsumePrepared downloads and verifies run input against a trusted local prepare result.
func ConsumePrepared(ctx context.Context, store artifacts.Store, bucket, dest string, prepared prepare.Result) (prepare.Manifest, []byte, error) {
	loaded, err := LoadRunManifest(ctx, store, bucket, prepared.Manifest.RunID)
	if err != nil {
		return prepare.Manifest{}, nil, err
	}
	if loaded.Size != prepared.ManifestSize || loaded.SHA256 != prepared.ManifestSHA256 {
		return prepare.Manifest{}, nil, fmt.Errorf("run manifest failed checksum or size verification")
	}
	if err := prepare.MatchConsumedManifest(loaded.Manifest, prepared); err != nil {
		return prepare.Manifest{}, nil, err
	}
	if err := materializeRun(ctx, store, bucket, dest, loaded); err != nil {
		return prepare.Manifest{}, nil, err
	}
	return loaded.Manifest, loaded.Raw, nil
}

// ConsumeRun downloads and verifies run input using only the immutable manifest.
func ConsumeRun(ctx context.Context, store artifacts.Store, bucket, dest, runID string) (LoadedRun, error) {
	loaded, err := LoadRunManifest(ctx, store, bucket, runID)
	if err != nil {
		return LoadedRun{}, err
	}
	if err := materializeRun(ctx, store, bucket, dest, loaded); err != nil {
		return LoadedRun{}, err
	}
	return loaded, nil
}

func materializeRun(ctx context.Context, store artifacts.Store, bucket, dest string, loaded LoadedRun) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return fmt.Errorf("provider input directory could not be created")
	}
	success := false
	defer func() {
		if !success {
			_ = os.RemoveAll(dest)
		}
	}()
	if err := os.WriteFile(filepath.Join(dest, "run-manifest.json"), loaded.Raw, 0o600); err != nil {
		return fmt.Errorf("run manifest could not be written")
	}
	for _, art := range loaded.Manifest.Artifacts {
		artKey, err := artifacts.RunKey(loaded.Manifest.RunID, art.Path)
		if err != nil {
			return err
		}
		path := filepath.Join(dest, filepath.FromSlash(art.Path))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("provider input directory could not be created")
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return fmt.Errorf("provider input %s could not be created", art.Path)
		}
		getErr := artifacts.ReadVerified(ctx, store, bucket, artKey, file, art.SizeBytes, art.SHA256)
		closeErr := file.Close()
		if getErr != nil {
			_ = os.Remove(path)
			return getErr
		}
		if closeErr != nil {
			return fmt.Errorf("provider input %s could not be written", art.Path)
		}
	}
	success = true
	return nil
}
