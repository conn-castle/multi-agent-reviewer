package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	st "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"sort"
)

type fixtureLaunch struct {
	Input   hosted.ExecutionInput
	Started hosted.Started
}

// fixture exercises the shipped fixture workflow and verifies its committed
// manifests with the same verifier used by hosted-fixture. It never calls models.
func (a *AWS) fixture(ctx context.Context, o *Operation) (bool, string, error) {
	receipt := fmt.Sprintf("operations/%s/fixture-%d.json", o.ID, o.Attempt)
	if o.Native["verified-fixture"] != "" {
		return true, o.Native["verified-fixture"], nil
	}
	var outputs struct {
		FixtureStateMachineArn      string   `json:"fixtureStateMachineArn"`
		Bucket                      string   `json:"bucket"`
		LifecycleFixtureDefinitions []string `json:"lifecycleFixtureDefinitions"`
	}
	if e := a.parameter(ctx, hosted.OutputsParameter, &outputs); e != nil {
		return false, "", e
	}
	if outputs.FixtureStateMachineArn == "" || outputs.Bucket == "" || len(outputs.LifecycleFixtureDefinitions) == 0 {
		return false, "", errors.New("credential-free workflow binding is missing")
	}
	source, e := a.inventory(ctx, o)
	if e != nil {
		return false, "", e
	}
	if outputs.Bucket != source.Bucket {
		return false, "", errors.New("fixture bucket differs from original source")
	}
	// The conditional controller record is immutable and is written before any
	// launch. Cache input objects and caller-supplied run IDs are not authority.
	evidenceKey := fmt.Sprintf("fixture/%s/%d", o.ID, o.Attempt)
	var evidence fixtureEvidence
	if e := a.Store.get(ctx, evidenceKey, &evidence); errors.Is(e, ErrMissing) {
		input, e := hosted.NewExecutionInput(hosted.StartOptions{Fixture: true, Bucket: outputs.Bucket, Repository: "acme/widget", PullNumber: 1})
		if e != nil {
			return false, "", e
		}
		arn := replaceMachine(outputs.FixtureStateMachineArn) + ":" + input.RunID
		evidence = fixtureEvidence{Operation: o.ID, Attempt: o.Attempt, Source: fingerprint(o.Source), Machine: outputs.FixtureStateMachineArn,
			Launch: fixtureLaunch{Input: input, Started: hosted.Started{ARN: arn, RunID: input.RunID, Bucket: input.Bucket, NormalizationAttemptID: input.NormalizationAttemptID, Providers: input.Providers, Fixture: true}}}
		if e = a.Store.Record(ctx, evidenceKey, evidence, nil); e != nil {
			return false, "", e
		}
	} else if e != nil {
		return false, "", e
	}
	if e := evidence.validate(o); e != nil {
		return false, "", e
	}
	if evidence.Machine != outputs.FixtureStateMachineArn || evidence.Launch.Input.Bucket != outputs.Bucket {
		return false, "", errors.New("fixture workflow binding differs from immutable launch")
	}
	launch := evidence.Launch
	key := fmt.Sprintf("operations/%s/fixture-input-%d.json", o.ID, o.Attempt)
	if o.Native["fixture-execution"] == "" {
		if _, e := a.Cache.Write(ctx, key, launch); e != nil {
			return false, "", e
		}
		found := false
		for _, saved := range o.FixtureKeys {
			found = found || saved == evidenceKey
		}
		if !found {
			o.FixtureKeys = append(append([]string(nil), o.FixtureKeys...), evidenceKey)
		}
		o.Native["fixture-input"] = key
		o.Native["fixture-definitions"] = string(mustJSON(outputs.LifecycleFixtureDefinitions))
		o.Native["fixture-execution"] = launch.Started.ARN
		o.Native["fixture-run"] = launch.Input.RunID
		if e := a.saveEffect(ctx, o); e != nil {
			return false, "", e
		}
	} else if o.Native["fixture-execution"] != launch.Started.ARN || o.Native["fixture-run"] != launch.Input.RunID {
		return false, "", errors.New("saved fixture launch identity differs")
	}
	// A deterministic execution name and retained input reconcile lost responses.
	out, e := a.SFN.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(launch.Started.ARN)})
	if isExecutionMissing(e) {
		_, e = a.SFN.StartExecution(ctx, &sfn.StartExecutionInput{StateMachineArn: aws.String(outputs.FixtureStateMachineArn), Name: aws.String(launch.Input.RunID), Input: aws.String(string(mustJSON(launch.Input)))})
		return false, "", e
	}
	if e != nil {
		return false, "", e
	}
	if out == nil {
		return false, "", errors.New("fixture execution response is empty")
	}
	if string(out.Status) == "RUNNING" || string(out.Status) == "PENDING_REDRIVE" {
		return false, "", nil
	}
	if e = hosted.VerifyFixture(ctx, &artifacts.S3{Client: a.S3}, launch.Started, hosted.WaitResult{Status: string(out.Status)}, hosted.StartOptions{Fixture: true}); e != nil {
		return false, "", e
	}
	if _, e = a.Cache.Write(ctx, receipt, map[string]string{"operation": o.ID, "execution": launch.Started.ARN, "run_id": launch.Started.RunID, "verified": "committed fixture provider and normalization manifests"}); e != nil {
		return false, "", e
	}
	return true, receipt, nil
}

func isExecutionMissing(e error) bool {
	var missing *st.ExecutionDoesNotExist
	return errors.As(e, &missing)
}

// Fixture evidence lives in the controller-only partition, outside application
// writer permissions. Operation references survive all checks-only retries.
type fixtureEvidence struct {
	Operation string
	Attempt   int
	Source    string
	Machine   string
	Launch    fixtureLaunch
}

func (f fixtureEvidence) validate(o *Operation) error {
	in, started := f.Launch.Input, f.Launch.Started
	if f.Operation != o.ID || f.Source != fingerprint(o.Source) || f.Attempt < 1 || f.Attempt > o.Attempt ||
		in.Settings != nil || in.Automatic || !started.Fixture || f.Machine == "" || !artifacts.ValidID(in.NormalizationAttemptID) || started.RunID != in.RunID ||
		in.Repository != "acme/widget" || in.PullNumber != 1 || len(in.Providers) == 0 || fingerprint(in.Providers) != fingerprint(started.Providers) ||
		started.Bucket != in.Bucket || started.NormalizationAttemptID != in.NormalizationAttemptID ||
		started.ARN != replaceMachine(f.Machine)+":"+in.RunID {
		return errors.New("immutable operation fixture evidence is invalid")
	}
	if _, e := artifacts.RunKey(in.RunID, "run-manifest.json"); e != nil {
		return errors.New("immutable fixture run identity is invalid")
	}
	return nil
}
func (a *AWS) fixtureRuns(ctx context.Context, o *Operation) ([]string, error) {
	source, e := a.inventory(ctx, o)
	if e != nil {
		return nil, e
	}
	rows, e := a.Store.query(ctx, "fixture/"+o.ID+"/")
	if e != nil {
		return nil, e
	}
	var runs []string
	seen, keys := map[string]bool{}, map[string]bool{}
	for _, row := range rows {
		raw, ok := row["data"].(*dt.AttributeValueMemberS)
		key, keyOK := row["sk"].(*dt.AttributeValueMemberS)
		var f fixtureEvidence
		if !ok || !keyOK || json.Unmarshal([]byte(raw.Value), &f) != nil {
			return nil, errors.New("immutable operation fixture record is invalid")
		}
		if e := f.validate(o); e != nil {
			return nil, e
		}
		if f.Launch.Input.Bucket != source.Bucket {
			return nil, errors.New("immutable fixture bucket differs from original source")
		}
		if key.Value != fmt.Sprintf("fixture/%s/%d", o.ID, f.Attempt) || seen[f.Launch.Input.RunID] {
			return nil, errors.New("operation fixture evidence identity collides")
		}
		seen[f.Launch.Input.RunID], keys[key.Value] = true, true
		runs = append(runs, f.Launch.Input.RunID)
	}
	for _, key := range o.FixtureKeys {
		if !keys[key] {
			return nil, errors.New("operation fixture launch lacks immutable evidence")
		}
	}
	if run := o.Native["fixture-run"]; run != "" && !seen[run] {
		return nil, errors.New("operation fixture launch lacks immutable evidence")
	}
	sort.Strings(runs)
	return runs, nil
}
