package cloudstage

import (
	"context"
	"errors"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestWrongStageImageFailsBeforeCredentialOrNativeSetup(t *testing.T) {
	t.Setenv("MAR_STAGE_AGENT", reviewer.Codex)
	n := &hostedNormalizer{}
	// Neither credentials nor model input exists: the frozen-agent mismatch
	// must be diagnosed before those can start or fail native work.
	err := n.Normalize(context.Background(), normalize.Request{Agent: reviewer.Claude, Model: "haiku", Reasoning: "medium"})
	var failure *reviewer.Error
	if !errors.As(err, &failure) || failure.Classification != reviewer.InvalidRequest || failure.Message != "stage runtime agent differs from frozen run settings" {
		t.Fatalf("wrong image was not rejected at selection: %v", err)
	}
}
