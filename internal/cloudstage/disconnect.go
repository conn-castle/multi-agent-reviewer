package cloudstage

import (
	"context"
	"errors"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// The connection workflow owns removal. Its durable attempt prevents a new
// browser login until this task finishes. Existing reviews are not drained.
func disconnectProvider(ctx context.Context, req AuthRequest) (Outcome, error) {
	logctx.Phase(ctx, "retire_credentials")
	var err error
	if req.Provider == reviewer.Claude {
		var cfg aws.Config
		cfg, err = awsbody.LoadConfig(ctx)
		if err == nil {
			_, err = ssm.NewFromConfig(maintenance.Configure(cfg, os.Getenv("MAR_LIFECYCLE_TABLE"))).DeleteParameter(ctx, &ssm.DeleteParameterInput{Name: aws.String(claudeSetupParameter)})
			var missing *types.ParameterNotFound
			if errors.As(err, &missing) {
				err = nil
			}
		}
	} else {
		if err = requireDurableAuthIsolated(durableAuthMount); err == nil {
			err = reviewer.DisconnectCredentials(ctx, req.Provider, durableAuthMount)
		}
	}
	if err != nil {
		return Outcome{Status: StatusStageFailed, Provider: req.Provider}, authClass(req.Provider, reviewer.ArtifactTransfer, "credential-store", "MAR could not confirm that the saved sign-in was removed; disconnect again before reconnecting", artifacts.ServiceFailure(ctx, "CredentialStore", "Disconnect", req.Provider, err))
	}
	cfg, err := awsbody.LoadConfig(ctx)
	if err != nil {
		return Outcome{Status: StatusStageFailed, Provider: req.Provider}, err
	}
	handoff, err := authhandoff.New(ssm.NewFromConfig(maintenance.Configure(cfg, os.Getenv("MAR_LIFECYCLE_TABLE"))), authhandoff.Binding{Provider: req.Provider, AttemptID: req.AttemptID, HandoffID: req.HandoffID, CheckpointParameter: req.CheckpointParameter, ResultParameter: req.ResultParameter})
	if err == nil {
		logctx.Phase(ctx, "commit_disconnect")
		err = handoff.PublishDisconnected(ctx)
	}
	if err != nil {
		return Outcome{Status: StatusStageFailed, Provider: req.Provider}, err
	}
	return Outcome{Status: StatusRecorded, Provider: req.Provider, Classification: "success"}, nil
}
