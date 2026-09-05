package cloudstage

import (
	"errors"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestFailureDetailKeepsSafeDiagnosisOnly(t *testing.T) {
	out := withFailureDetail(Outcome{Status: StatusRecorded}, &reviewer.Error{Phase: "extract", Message: "native output is empty", Classification: reviewer.InvalidOutput})
	if out.Phase != "extract" || out.Message != "native output is empty" || out.Status != StatusRecorded {
		t.Fatalf("lost diagnosis: %+v", out)
	}
	out = withFailureDetail(Outcome{Status: StatusRecorded}, errors.New("secret credential value"))
	if strings.Contains(string(EncodeOutcome(out)), "secret credential") {
		t.Fatal("unclassified error was exposed")
	}
}

func TestDecodePrepareRejectsUnknownFieldsAndInvalidIDs(t *testing.T) {
	if _, err := DecodePrepare([]byte(`{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}],"extra":true}`)); err == nil {
		t.Fatal("unknown field was accepted")
	}
	if _, err := DecodePrepare([]byte(`{"run_id":"not-valid","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)); err == nil {
		t.Fatal("invalid run id was accepted")
	}
	req, err := DecodePrepare([]byte(`{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.RunID != "abcdefghijklmnop" || req.Providers[0].Provider != "codex" {
		t.Fatalf("%+v", req)
	}
}

func TestDecodeReviewAndFinalizeValidateAttemptIdentity(t *testing.T) {
	if _, err := DecodeReview([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"bad"}`)); err == nil {
		t.Fatal("invalid attempt id was accepted")
	}
	req, err := DecodeFinalize([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"grok","provider_attempt_id":"grokattempt00001"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.Providers[0].Provider != "grok" {
		t.Fatalf("%+v", req)
	}
}

func TestDeferredFixtureAndAuthFieldsAreRejected(t *testing.T) {
	if _, err := DecodeReview([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"codexattempt0001","product_outcome":"success"}`)); err == nil {
		t.Fatal("product_outcome was accepted")
	}
	if _, err := DecodeNormalize([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}],"fixture":true}`)); err == nil {
		t.Fatal("fixture was accepted")
	}
	if _, err := DecodeFinalize([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}],"skip_github":true}`)); err == nil {
		t.Fatal("skip_github was accepted")
	}
}

func TestSecretSafeRequestErrors(t *testing.T) {
	_, err := DecodePrepare([]byte(`{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}],"token":"ghs_this-must-not-appear"}`))
	if err == nil {
		t.Fatal("unknown token field was accepted")
	}
	if strings.Contains(err.Error(), "ghs_") {
		t.Fatalf("secret leaked: %v", err)
	}
}
