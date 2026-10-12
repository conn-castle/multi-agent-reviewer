package prepare

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPackCheckoutCancellationRemovesIncompleteArchive(t *testing.T) {
	root := t.TempDir()
	checkout := filepath.Join(root, "checkout")
	if err := os.Mkdir(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "large"), bytes.Repeat([]byte("0123456789abcdef"), 1<<20), 0600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(root, "checkout.tar.gz")
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if err := PackCheckoutContext(ctx, checkout, dest); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("archival ignored cancellation", err)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatal("incomplete archive retained", err)
	}
}
