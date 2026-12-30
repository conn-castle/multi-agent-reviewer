package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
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
	out = withFailureDetail(Outcome{Status: StatusStageFailed}, &publish.Error{Phase: "github", Message: "GitHub review rejected"})
	if out.Phase != "github" || out.Message != "publish github: GitHub review rejected" {
		t.Fatalf("lost Publish task phase: %+v", out)
	}
	service := artifacts.ServiceFailure(context.Background(), "S3", "PutObject", "runs/abcdefghijklmnop/prepare/result.json.gz", context.DeadlineExceeded)
	out = withFailureDetail(Outcome{Status: StatusRecorded}, service)
	if message, ok := artifacts.ServiceMessage(service); !ok || out.Message != message {
		t.Fatalf("lost service diagnosis: %+v", out)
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

func TestDecodePrepareRejectsDisabledAndUnknownReviewers(t *testing.T) {
	snapshot := func() reviewsettings.Snapshot {
		t.Helper()
		s, err := reviewsettings.Empty().Resolve(1)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	encode := func(providers []ProviderWork, settings *reviewsettings.Snapshot) []byte {
		t.Helper()
		raw, err := json.Marshal(PrepareRequest{RunID: "abcdefghijklmnop", Repository: "acme/widget", PullNumber: 3, Bucket: "mar-dev-bucket", ConsolidationAttemptID: "aggregatenorm000", Providers: providers, Settings: settings})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	s := snapshot()
	if _, err := DecodePrepare(encode([]ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}, &s)); err != nil {
		t.Fatal(err)
	}
	disabled := snapshot()
	disabled.Settings.Instances[slices.Index(reviewsettings.Providers, "codex")].Reviewer.Enabled = false
	_, err := DecodePrepare(encode([]ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}, &disabled))
	if err == nil || err.Error() != "selected reviewer codex is disabled" {
		t.Fatalf("disabled reviewer: %v", err)
	}
	_, err = DecodePrepare(encode([]ProviderWork{{Provider: "raw-provider-text", ProviderAttemptID: "codexattempt0001"}}, &s))
	if err == nil || reviewer.FailureMessage(err) != "provider work names an unknown provider; use codex, claude, antigravity, grok, muse" || strings.Contains(err.Error(), "raw-provider-text") {
		t.Fatalf("unknown provider: %v", err)
	}
}

func TestDecodeReviewAndPublishValidateAttemptIdentity(t *testing.T) {
	if _, err := DecodeReview([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"bad"}`)); err == nil {
		t.Fatal("invalid attempt id was accepted")
	}
	req, err := DecodePublish([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"grok","provider_attempt_id":"grokattempt00001"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.Providers[0].Provider != "grok" {
		t.Fatalf("%+v", req)
	}
}

func TestReviewRequestProjectionDropsWorkflowReconciliationState(t *testing.T) {
	enriched := []byte(`{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"codexattempt0001","fixture":false,"product_outcome":"","launch_attempt":1,"launch_failure":{"Error":"States.TaskFailed","Cause":"nested"},"reconciliation":{"status":"retry"}}`)
	if _, err := DecodeReview(enriched); err == nil {
		t.Fatal("strict review decoder unexpectedly accepted enriched workflow state")
	}
	projected := []byte(`{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"codexattempt0001","fixture":false,"product_outcome":""}`)
	req, err := DecodeReview(projected)
	if err != nil {
		t.Fatalf("exact projected ReviewRequest was rejected: %v", err)
	}
	if req.RunID != "abcdefghijklmnop" || req.Provider != "codex" || req.ProviderAttemptID != "codexattempt0001" {
		t.Fatalf("projection lost identity: %+v", req)
	}
}

func TestFixtureAndAuthFieldsAreAccepted(t *testing.T) {
	review, err := DecodeReview([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"codexattempt0001","fixture":true,"product_outcome":"success"}`))
	if err != nil || review.ProductOutcome != "success" || !review.Fixture {
		t.Fatalf("product_outcome rejected: %+v %v", review, err)
	}
	norm, err := DecodeConsolidate([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001","product_outcome":"success"}],"fixture":true}`))
	if err != nil || !norm.Fixture || norm.Providers[0].ProductOutcome != "success" {
		t.Fatalf("fixture rejected: %+v %v", norm, err)
	}
	final, err := DecodePublish([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}],"fixture":true,"skip_github":true}`))
	if err != nil || !final.SkipGitHub || !final.Fixture {
		t.Fatalf("skip_github rejected: %+v %v", final, err)
	}
}

func TestProductOutcomeRequiresFixtureMode(t *testing.T) {
	if _, err := DecodeReview([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"codexattempt0001","product_outcome":"success"}`)); err == nil {
		t.Fatal("product_outcome was accepted without fixture mode")
	}
	if _, err := DecodeConsolidate([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001","product_outcome":"success"}]}`)); err == nil {
		t.Fatal("normalize provider product_outcome was accepted without fixture mode")
	}
	if _, err := DecodePublish([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001","product_outcome":"success"}]}`)); err == nil {
		t.Fatal("publish provider product_outcome was accepted without fixture mode")
	}
}

func TestSkipGitHubRequiresFixtureMode(t *testing.T) {
	if _, err := DecodePublish([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}],"skip_github":true}`)); err == nil {
		t.Fatal("skip_github was accepted without fixture mode")
	}
	if _, err := DecodeConsolidate([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}],"skip_github":true}`)); err == nil {
		t.Fatal("normalize skip_github was accepted without fixture mode")
	}
}

func TestProductOutcomeClosedSet(t *testing.T) {
	if _, err := DecodeReview([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"codexattempt0001","product_outcome":"retry"}`)); err == nil {
		t.Fatal("unknown product outcome was accepted")
	}
}

func TestDeferredAuthFieldsAreRejected(t *testing.T) {
	if _, err := DecodeReview([]byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"codexattempt0001","handoff_id":"0123456789abcdef0123456789abcdef"}`)); err == nil {
		t.Fatal("handoff_id was accepted")
	}
	if _, err := DecodePrepare([]byte(`{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}],"checkpoint_parameter":"/multi-agent-reviewer/auth-handoff/x/checkpoint"}`)); err == nil {
		t.Fatal("checkpoint_parameter was accepted")
	}
}

func TestDecodeAuthRequiresHandoffPrefix(t *testing.T) {
	valid := `{"provider":"codex","attempt_id":"codexattempt0001","handoff_id":"0123456789abcdef0123456789abcdef","checkpoint_parameter":"/multi-agent-reviewer/auth-handoff/x/checkpoint"}`
	if _, err := DecodeAuth([]byte(valid)); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/multi-agent-reviewer/auth-handoff/x/result", "/multi-agent-reviewer/auth-handoff/other/result", "/other/result", "/multi-agent-reviewer/auth-handoff/x/checkpoint"} {
		_, err := DecodeAuth([]byte(strings.TrimSuffix(valid, "}") + `,"result_parameter":"` + path + `"}`))
		if (err == nil) != (path == "/multi-agent-reviewer/auth-handoff/x/result") {
			t.Fatalf("wrong result path acceptance: %s", path)
		}
	}
	if _, err := DecodeAuth([]byte(strings.Replace(valid, `"codex"`, `"antigravity"`, 1))); err == nil {
		t.Fatal("Antigravity auth without a response parameter was accepted")
	}
	claude := `{"provider":"claude","attempt_id":"claudeattempt001","handoff_id":"0123456789abcdef0123456789abcdef","checkpoint_parameter":"/multi-agent-reviewer/auth-handoff/x/checkpoint"}`
	if _, err := DecodeAuth([]byte(claude)); err == nil {
		t.Fatal("Claude cloud-stage auth without a response was accepted")
	}
	if _, err := DecodeAuth([]byte(strings.TrimSuffix(claude, "}") + `,"response_parameter":"/multi-agent-reviewer/auth-handoff/x/response"}`)); err != nil {
		t.Fatalf("Claude native setup-token request rejected: %v", err)
	}
	outside := `{"provider":"codex","attempt_id":"codexattempt0001","handoff_id":"0123456789abcdef0123456789abcdef","checkpoint_parameter":"/other/checkpoint"}`
	if _, err := DecodeAuth([]byte(outside)); err == nil {
		t.Fatal("parameter outside the auth-handoff prefix was accepted")
	}
	responseOutside := `{"provider":"antigravity","attempt_id":"antigravity00001","handoff_id":"0123456789abcdef0123456789abcdef","checkpoint_parameter":"/multi-agent-reviewer/auth-handoff/x/checkpoint","response_parameter":"/other/response"}`
	if _, err := DecodeAuth([]byte(responseOutside)); err == nil {
		t.Fatal("response parameter outside the auth-handoff prefix was accepted")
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

// A Publish task failure keeps its authored cause: the database SQLSTATE or the
// GitHub request identity survives next to the Publish task's reason, in both
// the stage outcome and the stage_failure record.
func TestStageFailureKeepsPublishStageCauseDetail(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		phase string
		want  []string
	}{
		{name: "database", phase: "database", err: &publish.Error{Phase: "database", Message: "history write failed", Cause: failure.New("insert review history (SQLSTATE 23505, constraint review_history_pkey)")},
			want: []string{"history write failed", "SQLSTATE 23505", "review_history_pkey"}},
		{name: "github", phase: "github", err: fmt.Errorf("finalize: %w", &publish.Error{Phase: "github", Message: "GitHub review rejected", Cause: githubcli.HTTPFailure("POST", "repos/acme/widget/pulls/3/reviews", 422, http.Header{"X-Github-Request-Id": []string{"trace-123"}}, nil, errors.New("PRIVATE response"))}),
			want: []string{"GitHub review rejected", "http_status=422", "request_id=trace-123"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := logctxtest.Capture(t, "cloudstage")
			runErr := tc.err
			out := Outcome{Status: StatusStageFailed, Classification: StatusStageFailed}
			describeStage(context.Background(), "finalize", []byte(`{"run_id":"abcdefghijklmnop"}`), &out, &runErr)
			record := logctxtest.OnlyRecord(t, records.Bytes(), "stage_failure")
			for _, want := range tc.want {
				if !strings.Contains(out.Message, want) || !strings.Contains(fmt.Sprint(record["message"]), want) {
					t.Fatalf("missing %q: outcome=%+v record=%v", want, out, record)
				}
			}
			if out.Phase != tc.phase || strings.Contains(out.Message, "PRIVATE") {
				t.Fatalf("outcome=%+v", out)
			}
		})
	}
}
