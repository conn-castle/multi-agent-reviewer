package stage

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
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
			return failure.New("prepared input " + art.Path + " could not be read for upload")
		}
		if info.Size() != art.SizeBytes {
			_ = file.Close()
			return failure.New("prepared input " + art.Path + " changed before upload")
		}
		err = artifacts.PutVerified(ctx, store, bucket, key, file, art.SizeBytes, art.SHA256, ContentType(art.Path))
		closeErr := file.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return failure.New("prepared input " + art.Path + " could not be uploaded")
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
	Size     int64
	SHA256   string
}

// ManifestView is prepare.Manifest without importing callers into prepare details.
type ManifestView = prepare.Manifest

// LoadRunManifest downloads the completion marker and derives its size and digest.
func LoadRunManifest(ctx context.Context, store interface {
	GetExact(context.Context, string, string, io.Writer, int64) (int64, string, error)
}, bucket, runID string) (LoadedRun, error) {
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
		return LoadedRun{}, failure.New("run manifest was not valid JSON")
	}
	if err := prepare.ValidateStandaloneManifest(manifest); err != nil {
		return LoadedRun{}, err
	}
	if manifest.RunID != runID {
		return LoadedRun{}, failure.New("run manifest identity is invalid")
	}
	return LoadedRun{Manifest: manifest, Size: size, SHA256: sum}, nil
}

// ConsumePrepared verifies the manifest and downloads only the reviewer checkout archive.
func ConsumePrepared(ctx context.Context, store artifacts.Store, bucket, dest string, prepared prepare.Result) error {
	loaded, err := LoadRunManifest(ctx, store, bucket, prepared.Manifest.RunID)
	if err != nil {
		return err
	}
	if loaded.Size != prepared.ManifestSize || loaded.SHA256 != prepared.ManifestSHA256 {
		return failure.New("run manifest failed checksum or size verification")
	}
	if err := prepare.MatchConsumedManifest(loaded.Manifest, prepared); err != nil {
		return err
	}
	return materializeRun(ctx, store, bucket, dest, loaded)
}

// ConsumeRun verifies the manifest and downloads only the reviewer checkout archive.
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
		return failure.New("provider input directory could not be created")
	}
	success := false
	defer func() {
		if !success {
			_ = os.RemoveAll(dest)
		}
	}()
	for _, art := range loaded.Manifest.Artifacts {
		if art.Path != "checkout.tar.gz" {
			continue
		}
		artKey, err := artifacts.RunKey(loaded.Manifest.RunID, art.Path)
		if err != nil {
			return err
		}
		path := filepath.Join(dest, filepath.FromSlash(art.Path))
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return failure.New("provider input " + art.Path + " could not be created")
		}
		getErr := artifacts.ReadVerified(ctx, store, bucket, artKey, file, art.SizeBytes, art.SHA256)
		closeErr := file.Close()
		if getErr != nil {
			_ = os.Remove(path)
			return getErr
		}
		if closeErr != nil {
			return failure.New("provider input " + art.Path + " could not be written")
		}
	}
	success = true
	return nil
}
