package stage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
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
