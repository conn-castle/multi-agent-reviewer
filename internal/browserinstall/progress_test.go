package browserinstall

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

type progressStore struct {
	testevidence.Parameters
	writes int
	fail   bool
}

func (p *progressStore) PutParameter(ctx context.Context, in *ssm.PutParameterInput, opts ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	p.writes++
	if p.fail {
		return nil, errors.New("SSM unavailable")
	}
	return p.Parameters.PutParameter(ctx, in, opts...)
}

// The installation timeline in CloudWatch ends with the completion milestone,
// logged only once it is saved; a phase that only waits on the user is saved
// without an Info line.
func TestCompletionProgressIsLoggedAtInfo(t *testing.T) {
	logs := logctxtest.Capture(t, "browserinstall")
	release := strings.Repeat("a", 64)
	for _, tc := range []struct {
		phase  string
		logged bool
	}{{"complete", true}, {"confirm_installation", false}} {
		logs.Reset()
		var p progressStore
		if err := writeProgress(context.Background(), &p, release, tc.phase, "Message"); err != nil {
			t.Fatal(err)
		}
		if p.writes != 1 || savedProgress(t, p.Parameters).Phase != tc.phase {
			t.Fatalf("%s progress not saved: %v", tc.phase, p)
		}
		if !tc.logged {
			if logs.Len() != 0 {
				t.Fatalf("%s was logged: %s", tc.phase, logs)
			}
			continue
		}
		records := logctxtest.Lines(t, logs.Bytes())
		record := records[0]
		if len(records) != 1 || record["msg"] != "browser_install_progress" || record["level"] != "INFO" || record["phase"] != tc.phase || record["release_id"] != release {
			t.Fatalf("%s progress record: %s", tc.phase, logs)
		}
	}
	logs.Reset()
	p := &progressStore{fail: true}
	if err := writeProgress(context.Background(), p, release, "complete", "Message"); err == nil {
		t.Fatal("failed completion write succeeded")
	}
	if strings.Contains(logs.String(), "browser_install_progress") {
		t.Fatalf("unsaved completion was logged: %s", logs)
	}
}
