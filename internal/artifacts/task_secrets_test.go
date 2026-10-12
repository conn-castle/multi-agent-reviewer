package artifacts

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestScreenTaskCausePreservesIdentityAndRemovesSecrets(t *testing.T) {
	raw := `{"TaskArn":"canonical-task","StoppedReason":"echo SECRET_TOKEN and PRIVATE_CAPABILITY","Overrides":{"ContainerOverrides":[{"Name":"host","Environment":[{"Name":"MAR_CLOUD_REQUEST","Value":"canonical-request"},{"Name":"MAR_ECS_COMPLETION_TOKEN","Value":"SECRET_TOKEN"}]}]},"capability":"PRIVATE_CAPABILITY"}`
	got := ScreenTaskCause(raw)
	if strings.Contains(got, "SECRET_TOKEN") || strings.Contains(got, "PRIVATE_CAPABILITY") || strings.Contains(got, "MAR_ECS_COMPLETION_TOKEN") || !strings.Contains(got, "canonical-request") || !strings.Contains(got, "canonical-task") || !json.Valid([]byte(got)) {
		t.Fatalf("bad screened projection: %s", got)
	}
	if ScreenTaskCause(`invalid MAR_ECS_COMPLETION_TOKEN=SECRET_TOKEN`) != "" {
		t.Fatal("malformed token cause retained")
	}
	if got := ScreenTaskCause("stage timeout"); got != "stage timeout" {
		t.Fatal("old cause changed")
	}
}

func TestScreenTaskCauseHandlesCaseAndEscapedCredentialKeys(t *testing.T) {
	for _, key := range []string{`Capability`, `CAPABILITY`, `\u0063apability`} {
		raw := `{"` + key + `":"PRIVATE_CAPABILITY","StoppedReason":"copied PRIVATE_CAPABILITY","TaskArn":"canonical-task"}`
		got := ScreenTaskCause(raw)
		if !json.Valid([]byte(got)) || strings.Contains(got, "PRIVATE_CAPABILITY") || !strings.Contains(got, "canonical-task") {
			t.Fatalf("credential projection was not screened: %s", got)
		}
	}
	if ScreenTaskCause(`invalid CAPABILITY=PRIVATE_CAPABILITY`) != "" {
		t.Fatal("malformed mixed-case credential cause retained")
	}
	got := ScreenTaskCause(`{"Overrides":{"Environment":[{"Name":"MAR_ECS_COMPLETION_\u0054OKEN","Value":"PRIVATE_TOKEN"}]},"StoppedReason":"copied PRIVATE_TOKEN"}`)
	if !json.Valid([]byte(got)) || strings.Contains(got, "PRIVATE_TOKEN") || strings.Contains(got, "MAR_ECS_COMPLETION_TOKEN") {
		t.Fatal("escaped token key bypassed screening")
	}
}
