package githubcli

import (
	"bytes"
	"context"
	"testing"
)

func TestRunUsesClosedEnvironmentWhenEnvIsNil(t *testing.T) {
	t.Setenv("GH_TOKEN", "should-not-leak")
	out, err := Run(context.Background(), "env", nil, RunOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("GH_TOKEN")) || bytes.Contains(out, []byte("should-not-leak")) {
		t.Fatalf("inherited parent environment:\n%s", out)
	}
}

func TestRunPreservesExplicitEnv(t *testing.T) {
	out, err := Run(context.Background(), "env", nil, RunOpts{Env: []string{"CUSTOM_VAR=ok"}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte("CUSTOM_VAR=ok")) {
		t.Fatalf("explicit env lost:\n%s", out)
	}
}
