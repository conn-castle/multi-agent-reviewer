package stage

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
)

// LoadedRun holds the manifest and its original byte identity, plus the
// verified embedded diff when the caller loads the whole Prepare result.
type LoadedRun struct {
	Manifest ManifestView
	Size     int64
	SHA256   string
	Raw      []byte
	bundled  bool
	diff     []byte
}

type ManifestView = prepare.Manifest

// SnapshotUnavailableFailure is the safe Lambda error name in execution history.
const SnapshotUnavailableFailure = "SnapshotUnavailable"

var ErrSnapshotUnavailable = failure.New("The saved code snapshot is no longer available. Start a new review to review the current pull request.")

func (run LoadedRun) artifactKey(artifact prepare.Artifact) (string, error) {
	if run.bundled && artifact.Path == "checkout.tar.gz" {
		return artifacts.SnapshotKey(run.Manifest.RunID, artifact.SHA256)
	}
	return artifacts.RunKey(run.Manifest.RunID, artifact.Path)
}

// VerifyArtifacts checks the linked snapshot and, for legacy runs, the diff.
func (run LoadedRun) VerifyArtifacts(ctx context.Context, store artifacts.Store, bucket string) error {
	for _, artifact := range run.Manifest.Artifacts {
		if run.bundled && artifact.Path == "diff.patch" {
			if run.diff == nil {
				return failure.New("Prepare result diff was not loaded for verification")
			}
			continue
		}
		key, err := run.artifactKey(artifact)
		if err != nil {
			return err
		}
		if err := store.GetVerified(ctx, bucket, key, io.Discard, artifact.SizeBytes, artifact.SHA256); err != nil {
			return run.snapshotReadError(ctx, store, bucket, key, artifact, err)
		}
	}
	return nil
}

// CheckSnapshotAvailable probes the current bundled checkout without reading its
// body. The Prepare replay and reviewer tasks still verify the pinned bytes.
func (run LoadedRun) CheckSnapshotAvailable(ctx context.Context, store artifacts.Store, bucket string) error {
	if !run.bundled {
		return nil
	}
	checkout, _ := artifactByPath(run.Manifest.Artifacts, "checkout.tar.gz")
	key, err := run.artifactKey(checkout)
	if err != nil {
		return err
	}
	found, probed, err := artifacts.ProbeExists(ctx, store, bucket, key)
	if err != nil {
		return err
	}
	if !probed {
		return failure.New("bundled snapshot existence could not be checked")
	}
	if !found {
		return ErrSnapshotUnavailable
	}
	return nil
}

func (run LoadedRun) snapshotReadError(ctx context.Context, store artifacts.Store, bucket, key string, artifact prepare.Artifact, readErr error) error {
	if !run.bundled || artifact.Path != "checkout.tar.gz" || ctx.Err() != nil {
		return readErr
	}
	var api smithy.APIError
	if errors.As(readErr, &api) && api.ErrorCode() == "NoSuchBucket" {
		return readErr
	}
	// A not-found GET, including a current delete marker, is authoritative.
	// A conditioned ListBucket can make an absent GET return a 403 instead.
	if absent, _ := artifacts.Absent(ctx, store, bucket, key, readErr); absent {
		return ErrSnapshotUnavailable
	}
	return readErr
}

func (run LoadedRun) loadDiff(ctx context.Context, store artifacts.Store, bucket string, pin LinkedObject) ([]byte, error) {
	if run.bundled {
		if run.diff == nil {
			return nil, failure.New("Prepare result diff was not loaded")
		}
		return run.diff, nil
	}
	return getVerifiedRunBytes(ctx, store, bucket, run.Manifest.RunID, pin, findings.DiffLimitBytes)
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
		artKey, err := loaded.artifactKey(art)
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
			return loaded.snapshotReadError(ctx, store, bucket, artKey, art, getErr)
		}
		if closeErr != nil {
			return failure.New("provider input " + art.Path + " could not be written")
		}
	}
	success = true
	return nil
}
