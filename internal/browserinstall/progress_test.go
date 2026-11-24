package browserinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

type progressParameters struct {
	written []string
	fail    error
}

func (p *progressParameters) GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	return nil, nil
}

func (p *progressParameters) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	if p.fail != nil {
		return nil, p.fail
	}
	p.written = append(p.written, aws.ToString(in.Value))
	return &ssm.PutParameterOutput{}, nil
}

// The installation timeline in CloudWatch ends with the completion milestone,
// logged only once it is saved; a phase that only waits on the user is saved
// without an Info line.
func TestCompletionProgressIsLoggedAtInfo(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	release := strings.Repeat("a", 64)
	for _, tc := range []struct {
		phase  string
		logged bool
	}{{"complete", true}, {"confirm_installation", false}} {
		logs.Reset()
		p := &progressParameters{}
		if err := writeProgress(context.Background(), p, release, tc.phase, "Message"); err != nil {
			t.Fatal(err)
		}
		var saved struct{ Phase string }
		if len(p.written) != 1 || json.Unmarshal([]byte(p.written[0]), &saved) != nil || saved.Phase != tc.phase {
			t.Fatalf("%s progress not saved: %v", tc.phase, p.written)
		}
		var record map[string]any
		if !tc.logged {
			if logs.Len() != 0 {
				t.Fatalf("%s was logged: %s", tc.phase, &logs)
			}
			continue
		}
		if err := json.Unmarshal(logs.Bytes(), &record); err != nil || record["level"] != "INFO" || record["msg"] != "browser_install_progress" || record["phase"] != tc.phase || record["release_id"] != release {
			t.Fatalf("%s progress record: %s", tc.phase, &logs)
		}
	}
	logs.Reset()
	p := &progressParameters{fail: errors.New("SSM unavailable")}
	if err := writeProgress(context.Background(), p, release, "complete", "Message"); err == nil {
		t.Fatal("failed completion write succeeded")
	}
	if strings.Contains(logs.String(), "browser_install_progress") {
		t.Fatalf("unsaved completion was logged: %s", &logs)
	}
}
