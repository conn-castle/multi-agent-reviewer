// Test bridge: decode synthesized workflow payloads with the real reporting
// API types so TypeScript mocks cannot conceal a Go wire mismatch.
//
// With no argument it decodes an extraction report Payload and prints the
// branch result reporting would return with the decoded stage start.
// "provider OUTCOME" decodes a provider Check-update Payload and prints a
// result carrying that verified native outcome. With "join" it decodes a join report Payload
// and each branch result, then prints the decoded decision and results.
// "outputs" decodes the HostedOutputs parameter value through
// hosted.LoadOutputs, and "deployment" decodes the deployment snapshot through
// deployment.Decode; each prints the decoded value. "keys" prints the S3 keys
// the Go code reads and probes, built with the production path builders, so
// jest can bind each role's IAM key patterns to the real layout.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
	"github.com/conn-castle/multi-agent-reviewer/internal/trustedworkflow"
)

func main() {
	var err error
	switch {
	case len(os.Args) == 1:
		err = normalization(os.Stdin, os.Stdout)
	case len(os.Args) == 3 && os.Args[1] == "provider":
		err = provider(os.Stdin, os.Stdout, os.Args[2])
	case len(os.Args) == 2 && (os.Args[1] == "normalization" || os.Args[1] == "finalization"):
		err = consolidation(os.Stdin, os.Stdout)
	case len(os.Args) == 2 && os.Args[1] == "join":
		err = join(os.Stdin, os.Stdout)
	case len(os.Args) == 2 && os.Args[1] == "outputs":
		err = outputs(os.Stdin, os.Stdout)
	case len(os.Args) == 2 && os.Args[1] == "deployment":
		err = snapshot(os.Stdin, os.Stdout)
	case len(os.Args) == 2 && os.Args[1] == "trusted":
		var input trustedworkflow.StageInput
		err = strict(os.Stdin, &input)
		if err == nil {
			err = json.NewEncoder(os.Stdout).Encode(input)
		}
	case len(os.Args) == 2 && os.Args[1] == "keys":
		err = keys(os.Stdout)
	default:
		err = fmt.Errorf("usage: reportcontract [provider OUTCOME|join|outputs|deployment|keys]")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func strict(r io.Reader, v any) error {
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if decoder.More() {
		return fmt.Errorf("trailing JSON value")
	}
	return nil
}

func normalization(in io.Reader, out io.Writer) error {
	var event reviewstatus.Event
	if err := strict(in, &event); err != nil {
		return err
	}
	if event.Normalization == nil {
		return fmt.Errorf("extraction report has no extraction request")
	}
	request := *event.Normalization
	status := manifests.NormalizationRecorded
	if request.TaskFailure != nil {
		status = manifests.NormalizationFailed
	}
	branch := reviewstatus.BranchResult{
		ReviewerID: request.ReviewerID, Provider: request.Provider,
		ProviderAttemptID: request.ProviderAttemptID,
		Reconciliation:    reviewstatus.ReconciliationRecorded, Normalization: status,
	}
	return json.NewEncoder(out).Encode(struct {
		ExecutionARN   string                    `json:"execution_arn"`
		StageStartedAt string                    `json:"stage_started_at"`
		Branch         reviewstatus.BranchResult `json:"branch"`
	}{event.ExecutionARN, event.StageStartedAt, branch})
}

// normalization runs the production aggregate guard against trusted execution
// input, so the synthesized flow test cannot replace no-start proof with a mock.
func consolidation(in io.Reader, out io.Writer) error {
	var input struct {
		Event     reviewstatus.Event        `json:"event"`
		Execution cloudstage.PrepareRequest `json:"execution"`
	}
	if err := strict(in, &input); err != nil {
		return err
	}
	raw, err := json.Marshal(input.Execution)
	if err != nil {
		return err
	}
	reporter, err := reviewstatus.NewReporter(reviewstatus.Reporter{
		SFN: consolidationExecution{input: string(raw)}, Bucket: input.Execution.Bucket,
		ExecutionPrefix: input.Event.ExecutionARN[:strings.LastIndex(input.Event.ExecutionARN, ":")+1],
		ReadProviderManifest: func(context.Context, string, stage.ProviderAttemptIdentity) (stage.LoadedProviderAttempt, error) {
			return stage.LoadedProviderAttempt{}, failure.New("provider manifest reader is not configured for this contract")
		},
	})
	if err != nil {
		return err
	}
	result, err := reporter.ReportResult(context.Background(), input.Event)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		Event  reviewstatus.Event  `json:"event"`
		Result reviewstatus.Result `json:"result"`
	}{input.Event, result})
}

type consolidationExecution struct{ input string }

func (e consolidationExecution) DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	return &sfn.DescribeExecutionOutput{Input: aws.String(e.input), Status: types.ExecutionStatusRunning}, nil
}
func (consolidationExecution) GetExecutionHistory(context.Context, *sfn.GetExecutionHistoryInput, ...func(*sfn.Options)) (*sfn.GetExecutionHistoryOutput, error) {
	return nil, fmt.Errorf("normalization probe must not read execution history")
}

// provider decodes a provider Check-update Payload and prints the result
// reporting returns when it verifies the named branch's native outcome.
func provider(in io.Reader, out io.Writer, outcome string) error {
	var event reviewstatus.Event
	if err := strict(in, &event); err != nil {
		return err
	}
	if event.ProviderBranch == nil {
		return fmt.Errorf("provider report has no branch identity")
	}
	return json.NewEncoder(out).Encode(reviewstatus.Result{Status: "in_progress", Native: &reviewstatus.NativeOutcome{BranchIdentity: *event.ProviderBranch, Outcome: outcome}})
}

func join(in io.Reader, out io.Writer) error {
	var event reviewstatus.Event
	if err := strict(in, &event); err != nil {
		return err
	}
	if event.Join == nil {
		return fmt.Errorf("join report has no join observation")
	}
	results := make([]reviewstatus.BranchResult, 0, len(event.Join.Results))
	for i, raw := range event.Join.Results {
		var branch reviewstatus.BranchResult
		if err := strict(bytes.NewReader(raw), &branch); err != nil {
			return fmt.Errorf("join result %d: %w", i, err)
		}
		results = append(results, branch)
	}
	return json.NewEncoder(out).Encode(struct {
		ExecutionARN string                      `json:"execution_arn"`
		Failed       bool                        `json:"failed"`
		Decision     string                      `json:"decision"`
		Results      []reviewstatus.BranchResult `json:"results"`
	}{event.ExecutionARN, event.Failed, event.Join.Decision, results})
}

// parameterValue serves one SSM parameter value, as the deployed stack would.
type parameterValue struct {
	hosted.SSMAPI
	name, value string
}

func (p parameterValue) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if aws.ToString(in.Name) != p.name {
		return nil, fmt.Errorf("unexpected parameter %q", aws.ToString(in.Name))
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Value: aws.String(p.value)}}, nil
}

func outputs(in io.Reader, out io.Writer) error {
	value, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	decoded, err := hosted.LoadOutputs(context.Background(), parameterValue{name: hosted.OutputsParameter, value: string(value)})
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(decoded)
}

func snapshot(in io.Reader, out io.Writer) error {
	value, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	decoded, err := deployment.Decode(value)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(decoded)
}

// keys prints one example of every S3 key a hosted role reads or probes, by
// name. Keys come from the production builders and validators wherever the Go
// code has one; the remaining run-relative names are literals in the Go code
// and are joined through artifacts.RunKey so the run layout is still bound.
func keys(out io.Writer) error {
	const (
		run, attempt, norm = "r000000000000001", "a000000000000001", "n000000000000001"
		provider           = "codex"
	)
	reviewerKey := manifests.ReviewerKey(provider, "")
	launchEvidence := strings.TrimSuffix(manifests.ProviderAttemptPath(provider, attempt), "manifest.json") + "evidence/launch/0.json"
	if _, err := manifests.ProviderLaunchAttempt(launchEvidence, provider, attempt); err != nil {
		return err
	}
	relative := map[string]string{
		"preparation_timing":          "preparation/timing/" + attempt + "/0001.json",
		"status_timing":               "status/timing/" + attempt + "/0001.json",
		"finalization_timing":         "finalization/timing/" + attempt + "/0001.json",
		"review_result":               manifests.ReviewResultPath(provider, reviewerKey, attempt),
		"review_launch_evidence":      manifests.ReviewPrefix(provider, reviewerKey, attempt) + "/evidence/launch/0.json",
		"provider_timing":             strings.TrimSuffix(manifests.ProviderAttemptPath(provider, attempt), "manifest.json") + "timing/" + attempt + "/0001.json",
		"extraction_timing":           manifests.NormalizationPath(reviewerKey, norm, "timing/"+attempt+"/0001.json"),
		"normalization_timing":        strings.TrimSuffix(manifests.ConsolidationAttemptPath(norm), "manifest.json") + "timing/" + attempt + "/0001.json",
		"run_manifest":                "run-manifest.json",
		"prepare_result":              artifacts.PrepareResultPath,
		"stored_input":                cloudstage.StoredInputPath,
		"recovery_input":              cloudstage.RecoveryInputPath(1),
		"admission":                   "admission.json",
		"head":                        "head.json",
		"preparation":                 "preparation.json",
		"checkout":                    "checkout.tar.gz",
		"diff":                        "diff.patch",
		"provider_manifest":           manifests.ProviderAttemptPath(provider, attempt),
		"native_output":               manifests.ProviderOutputPath(provider, attempt),
		"provider_launch_evidence":    launchEvidence,
		"normalize_result":            manifests.NormalizeResultPath(reviewerKey, norm),
		"normalize_launch_evidence":   manifests.NormalizePrefix(reviewerKey, norm) + "/" + manifests.NormalizationLaunchEvidenceName,
		"consolidate_result":          manifests.ConsolidateResultPath(norm),
		"normalization_instruction":   manifests.ConsolidationInstructionPath(norm),
		"normalization_output_schema": manifests.ConsolidationSchemaPath(norm),
		"extraction_manifest":         manifests.NormalizationAttemptPath(reviewerKey, norm),
		"extraction_instruction":      manifests.NormalizationPath(reviewerKey, norm, manifests.NormalizationInstructionName),
		"extraction_output":           manifests.NormalizationPath(reviewerKey, norm, manifests.NormalizationOutputName),
		"extraction_call_log":         manifests.NormalizationPath(reviewerKey, norm, manifests.NormalizationCallLogName),
		"extraction_launch_evidence":  manifests.NormalizationPath(reviewerKey, norm, manifests.NormalizationLaunchEvidenceName),
		"extraction_evidence_index":   manifests.NormalizationPath(reviewerKey, norm, "evidence/"+attempt+"/index.json"),
		"normalization_output":        manifests.ConsolidationOutputPath(norm),
		"normalization_call_log":      manifests.ConsolidationCallLogPath(norm),
		"normalization_manifest":      manifests.ConsolidationAttemptPath(norm),
		"normalization_warnings":      manifests.ConsolidationWarningsPath(norm),
	}
	result := map[string]string{}
	for name, path := range relative {
		key, err := artifacts.RunKey(run, path)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		result[name] = key
	}
	manifestKey, err := artifacts.ManifestKey(run)
	if err != nil || manifestKey != result["run_manifest"] {
		return fmt.Errorf("run manifest key differs from artifacts.ManifestKey")
	}
	result["snapshot"], err = artifacts.SnapshotKey(run, strings.Repeat("a", 64))
	if err != nil {
		return err
	}
	result["publish_result"] = publish.TaskResultKey(run, 3, 2)
	task := "arn:aws:ecs:us-east-1:333344445555:task/review/0123456789abcdef0123456789abcdef"
	result["stopped_evidence"] = taskproof.Key(task)
	result["stop_report"] = taskproof.ReportKey(task)
	result["deployment"], err = deployment.Key(manifests.FixedObjectIdentity{SizeBytes: 1, SHA256: strings.Repeat("a", 64)})
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(result)
}
