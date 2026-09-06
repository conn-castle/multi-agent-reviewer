package stage

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestMaterializeNormalizerInputReportsWhichDirectoryFailed(t *testing.T) {
	t.Run("input", func(t *testing.T) {
		root := t.TempDir()
		input := filepath.Join(root, "input")
		if err := os.WriteFile(input, []byte("blocked"), 0o600); err != nil {
			t.Fatal(err)
		}
		schema := filepath.Join(root, "schema")
		err := MaterializeNormalizerInput(input, schema, []byte("model-input\n"), []byte("{}"))
		if err == nil || !strings.HasPrefix(err.Error(), "normalizer input directory could not be created") {
			t.Fatalf("err=%v", err)
		}
		if !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("missing filesystem cause: %v", err)
		}
		if strings.Contains(err.Error(), input) {
			t.Fatalf("directory error leaked a path: %v", err)
		}
	})
	t.Run("schema", func(t *testing.T) {
		root := t.TempDir()
		input := filepath.Join(root, "input")
		schema := filepath.Join(root, "schema")
		if err := os.WriteFile(schema, []byte("blocked"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := MaterializeNormalizerInput(input, schema, []byte("model-input\n"), []byte("{}"))
		if err == nil || !strings.HasPrefix(err.Error(), "normalizer schema directory could not be created") {
			t.Fatalf("err=%v", err)
		}
		if !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("missing filesystem cause: %v", err)
		}
		if strings.Contains(err.Error(), schema) {
			t.Fatalf("directory error leaked a path: %v", err)
		}
	})
}

func TestMaterializeNormalizerInputWritesModelInputAndSchema(t *testing.T) {
	root := t.TempDir()
	input := filepath.Join(root, "input")
	schema := filepath.Join(root, "schema")
	modelInput := []byte("composed model input\n")
	schemaBytes := []byte(`{"type":"object"}`)
	if err := MaterializeNormalizerInput(input, schema, modelInput, schemaBytes); err != nil {
		t.Fatal(err)
	}
	gotInput, err := os.ReadFile(filepath.Join(input, normalize.ModelInputFileName))
	if err != nil {
		t.Fatal(err)
	}
	gotSchema, err := os.ReadFile(filepath.Join(schema, normalize.SchemaFileName))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotInput) != string(modelInput) || string(gotSchema) != string(schemaBytes) {
		t.Fatalf("input=%q schema=%q", gotInput, gotSchema)
	}
}

type failUploadStore struct {
	failContains string
}

func (f failUploadStore) HeadBucket(context.Context, string) error { return nil }

func (f failUploadStore) PutImmutable(_ context.Context, _, key string, _ io.Reader, _ int64, _, _ string) error {
	if f.failContains != "" && strings.Contains(key, f.failContains) {
		return errors.New("denied")
	}
	return nil
}

func (failUploadStore) GetVerified(context.Context, string, string, io.Writer, int64, string) error {
	return errors.New("unused")
}

func (failUploadStore) GetExact(context.Context, string, string, io.Writer, int64) (int64, string, error) {
	return 0, "", errors.New("unused")
}

func TestCommitNormalizationUploadErrorsNameTheArtifact(t *testing.T) {
	work := NormalizationWork{
		RunID:                  "abcdefghijklmnop",
		Bucket:                 "mar-dev-bucket",
		NormalizationAttemptID: "aggregatenorm000",
	}
	for _, tc := range []struct {
		name string
		fail string
		req  NormalizationCommit
		want string
	}{
		{
			name: "draft",
			fail: normalize.DraftOutputFileName,
			req: NormalizationCommit{
				Draft: &normalize.CanonicalResult{Canonical: []byte(`{"ok":true}`)},
			},
			want: "draft output could not be uploaded",
		},
		{
			name: "call-log",
			fail: normalize.CallLogFileName,
			req: NormalizationCommit{
				LogBytes: []byte(`[]`),
			},
			want: "call log could not be uploaded",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req
			req.Store = failUploadStore{failContains: tc.fail}
			req.Work = work
			got := CommitNormalization(context.Background(), req)
			if reviewer.Classify(got.Err) != ClassificationArtifactTransfer {
				t.Fatalf("class=%s err=%v", reviewer.Classify(got.Err), got.Err)
			}
			if got.Err == nil || !strings.Contains(got.Err.Error(), tc.want) {
				t.Fatalf("err=%v want %q", got.Err, tc.want)
			}
			if strings.Contains(got.Err.Error(), "normalized output could not be uploaded") {
				t.Fatalf("reused final-output diagnostic: %v", got.Err)
			}
		})
	}
}

var _ artifacts.Store = failUploadStore{}
