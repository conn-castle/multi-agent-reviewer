package githubonboarding

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
)

// Installation is one AWS installation's browser setup: its approved identity,
// GitHub connection and installer workflow.
type Installation struct {
	Parameters managementconfig.Parameters
	Workflow   BrowserBuilds
	Builds     BuildStore
}

func (i Installation) identity(ctx context.Context) (BrowserIdentity, error) {
	var identity BrowserIdentity
	err := ReadSetup(ctx, i.Parameters, "identity", &identity)
	return identity, err
}

// Identity is the approved identity shown to a signed-in administrator.
func (i Installation) Identity(ctx context.Context) (branding.Installation, error) {
	identity, err := i.identity(ctx)
	return identity.installation(), requiredSetup(err, ErrInstallationIdentityMissing)
}

// SetupIdentity is the approved identity for a browser that holds the setup
// cookie, and empty for any other.
func (i Installation) SetupIdentity(r *http.Request) (branding.Installation, error) {
	return SetupInstallation(r, i.Parameters, time.Now())
}

// Status is the installer workflow's state.
func (i Installation) Status(ctx context.Context) (BuildStatus, error) {
	identity, err := i.identity(ctx)
	if err != nil {
		return BuildStatus{}, requiredSetup(err, ErrInstallationIdentityMissing)
	}
	return BrowserBuildStatus(ctx, i.Workflow, i.Parameters, i.Builds, identity.Release)
}

// GitHubConnected reports whether GitHub is connected for the approved release.
func (i Installation) GitHubConnected(ctx context.Context) (bool, error) {
	identity, err := i.identity(ctx)
	if err != nil {
		return false, err
	}
	return i.connected(ctx, identity.Release)
}

func (i Installation) connected(ctx context.Context, release string) (bool, error) {
	var connected string
	err := ReadSetup(ctx, i.Parameters, "github-connected", &connected)
	if errors.Is(err, managementconfig.ErrMissing) {
		return false, nil
	}
	return err == nil && connected == release, err
}

// ConnectGitHub starts or resumes the installer's GitHub phase unless GitHub is
// already connected for the approved release.
func (i Installation) ConnectGitHub(ctx context.Context) error {
	identity, err := i.identity(ctx)
	if err != nil {
		return err
	}
	if connected, err := i.connected(ctx, identity.Release); err != nil || connected {
		return err
	}
	return StartBrowserBuild(ctx, i.Workflow, i.Parameters, i.Builds, identity.Release, "github")
}

// Finish records the administrator's confirmation and starts the final AWS work.
func (i Installation) Finish(ctx context.Context) error {
	identity, err := i.identity(ctx)
	if err != nil {
		return err
	}
	config, err := managementconfig.LoadConfig(ctx, i.Parameters)
	if err != nil {
		return err
	}
	if config.Owner.ID != identity.Admin.ID {
		return errors.New("the installation administrator does not match the one approved in AWS")
	}
	var connected string
	if err := ReadSetup(ctx, i.Parameters, "github-connected", &connected); err != nil {
		return err
	}
	if connected != identity.Release {
		return errors.New("GitHub connection is not complete for this release")
	}
	// Repeating the same confirmation is harmless; it grants no access
	// outside this immutable release/administrator association.
	if err := WriteSetup(ctx, i.Parameters, "complete", identity.Release, true); err != nil {
		return err
	}
	return StartBrowserBuild(ctx, i.Workflow, i.Parameters, i.Builds, identity.Release, "complete")
}

// Complete treats the durable completed progress record as canonical. Step
// Functions deletes closed execution history after its retention period, so
// absent history or a removed installer workflow cannot undo a recorded
// completion. Newer installer work that is running, unconfirmed or failed still
// means the installation is not complete.
func (i Installation) Complete(ctx context.Context) (bool, string, error) {
	progress, err := i.progress(ctx)
	if err != nil {
		return false, "Installation status could not be read.", err
	}
	current, err := i.Status(ctx)
	if err != nil {
		return false, "Installation workflow status could not be read.", err
	}
	switch current.State {
	case "SUCCEEDED":
		// The final worker records completion before its execution succeeds.
		if progress, err = i.progress(ctx); err != nil {
			return false, "Installation status could not be read.", err
		}
	case "", "WORKFLOW_MISSING":
		// No retained installer execution remains; the durable record decides.
	default:
		return false, progress.Message, nil
	}
	return progress.Phase == "complete", progress.Message, nil
}

func (i Installation) progress(ctx context.Context) (BrowserProgress, error) {
	var progress BrowserProgress
	err := ReadSetup(ctx, i.Parameters, "progress", &progress)
	return progress, requiredSetup(err, ErrInstallationProgressMissing)
}

// requiredSetup names the setup record a finished installation must have.
func requiredSetup(err, missing error) error {
	if errors.Is(err, managementconfig.ErrMissing) {
		return missing
	}
	return err
}
