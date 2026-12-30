package main

import (
	"io"
	"strings"
	"testing"
)

func TestConsolidationContractReportsUnexpectedManifestRead(t *testing.T) {
	input := strings.NewReader(`{
		"event": {
			"execution_arn": "arn:aws:states:us-east-1:123456789012:execution:Review:abcdefghijklmnop",
			"fixture_join": true,
			"join": {"decision":"blocked","results":[]}
		},
		"execution": {
			"run_id":"abcdefghijklmnop","repository":"owner/repo","pull_number":1,"bucket":"test-bucket",
			"normalization_attempt_id":"normattempt00001",
			"providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001","product_outcome":"success"}]
		}
	}`)
	err := consolidation(input, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "provider manifest reader is not configured for this contract") {
		t.Fatalf("unexpected read was not reported as a contract wiring error: %v", err)
	}
}
