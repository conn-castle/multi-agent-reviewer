package stage

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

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

var _ artifacts.Store = failUploadStore{}
