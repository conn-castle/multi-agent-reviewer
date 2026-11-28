package lifecycle

import (
	"strings"
	"testing"
)

func TestSchemaWindowAllowsApplyCheckSetupAndIdleStates(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   State
		allowed bool
	}{
		{name: "setup", state: State{Binding: Binding{Setup: true}}, allowed: true},
		{name: "no operation", state: State{}, allowed: true},
		{name: "terminal operation", state: State{Operation: &Operation{Phase: "failed", Step: "prepare"}}, allowed: true},
		{name: "running apply", state: State{Operation: &Operation{Phase: "running", Step: "apply"}}, allowed: true},
		{name: "running check", state: State{Operation: &Operation{Phase: "running", Step: "check"}}, allowed: true},
		{name: "running prepare", state: State{Operation: &Operation{Phase: "running", Step: "prepare"}}, allowed: false},
		{name: "running pause", state: State{Operation: &Operation{Phase: "running", Step: "pause"}}, allowed: false},
		{name: "running backup", state: State{Operation: &Operation{Phase: "running", Step: "backup"}}, allowed: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := schemaWindow(tc.state)
			if tc.allowed && err != nil {
				t.Fatalf("expected allowed, got %v", err)
			}
			if !tc.allowed && (err == nil || !strings.Contains(err.Error(), "schema initialization is not allowed")) {
				t.Fatalf("expected refusal, got %v", err)
			}
		})
	}
}
