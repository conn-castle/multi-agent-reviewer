package browserinstall

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

func TestInstallStoppedLogPreservesRegistryCauseWithoutResponseText(t *testing.T) {
	for _, tc := range []struct {
		reason string
		status int
	}{
		{"ecr_tag_conflict", 0}, {"image_copy_failed", 403}, {"image_copy_failed", 429},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.reason, tc.status), func(t *testing.T) {
			output := logctxtest.Capture(t, "browserinstall")
			cause := &install.Error{Reason: tc.reason, Message: "authored installer text", Cause: fmt.Errorf("secret registry response signed_url=credential")}
			failure := &install.Error{Reason: "native_tool_preparation_failed", Message: "Couldn’t prepare review tools. Your setup progress is saved.", ImageTarget: "management", Registry: "destination", RegistryOperation: "inspect_destination", HTTPStatus: tc.status, Cause: cause}
			logInstallFailure(context.Background(), []any{"reason", "native_tool_preparation_failed"}, failure)
			record := logctxtest.OnlyRecord(t, output.Bytes(), "browser_install_stopped")
			if record["level"] != "ERROR" || record["preparation_code"] != tc.reason || record["image_target"] != "management" || record["registry_operation"] != "inspect_destination" || record["registry"] != "destination" {
				t.Fatalf("missing diagnostic: %s", output.String())
			}
			status, present := record["service_http_status"]
			if tc.status == 0 && present || tc.status != 0 && status != float64(tc.status) {
				t.Fatalf("misleading registry status: %s", output.String())
			}
			if strings.Contains(output.String(), "signed_url") || strings.Contains(output.String(), "credential") || strings.Contains(output.String(), "secret registry") {
				t.Fatalf("raw registry text leaked: %s", output.String())
			}
		})
	}
}

func TestInstallStoppedLogOmitsAbsentRegistryContext(t *testing.T) {
	for _, reason := range []string{"lambda_quota_insufficient", "invalid_arguments"} {
		t.Run(reason, func(t *testing.T) {
			output := logctxtest.Capture(t, "browserinstall")
			logInstallFailure(context.Background(), []any{"reason", reason}, &install.Error{Reason: reason, Message: "authored failure"})
			record := logctxtest.OnlyRecord(t, output.Bytes(), "browser_install_stopped")
			for _, key := range []string{"image_target", "registry", "registry_operation", "service_http_status"} {
				if _, present := record[key]; present {
					t.Fatalf("nonregistry failure included %s: %s", key, output.String())
				}
			}
			if record["level"] != "ERROR" || record["preparation_code"] != reason {
				t.Fatalf("failure diagnosis/severity lost: %s", output.String())
			}
		})
	}
}
