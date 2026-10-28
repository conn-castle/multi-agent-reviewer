package githubonboarding

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

// Readiness failures reach management, which classifies a failed GitHub call
// as upstream (502), logs its identity and each state at its own level, and
// shows the administrator the state's action.
var (
	_ management.GitHubCall       = (*Error)(nil)
	_ management.ReadinessFailure = (*Error)(nil)
)

// InstallationCheck reports current GitHub readiness for every management
// caller and records each failure once as github_readiness_failed, at the
// level of its state (Error.ReadinessLevel).
func (c Client) InstallationCheck(p Parameters, appID, installationID int64) func(context.Context) (management.InstallationStatus, error) {
	return func(ctx context.Context) (management.InstallationStatus, error) {
		status, err := installationCheck(ctx, c, p, appID, installationID)
		if err != nil {
			attrs := []any{"app_id", appID, "installation_id", installationID}
			slog.Log(ctx, readinessLevel(err), "github_readiness_failed", append(attrs, errorAttrs(err)...)...)
		}
		return status, err
	}
}

// readinessLevel is the level of err's readiness state; a failure the
// readiness check did not author is ERROR.
func readinessLevel(err error) slog.Level {
	var typed *Error
	if !errors.As(err, &typed) {
		return slog.LevelError
	}
	return typed.ReadinessLevel()
}

// ReadinessReason is the readiness failure's stable category.
func (e *Error) ReadinessReason() string { return e.Reason }

// ReadinessLevel grades a readiness failure by who must act. An unconnected
// installation is the expected state before mar github connect (INFO).
// Installation choices the GitHub owner makes in GitHub (suspension, scope,
// unapproved permissions), a list that changed mid-read, and waits on an
// external service (GitHub unavailable or rate-limiting, Parameter Store
// throttled or unavailable) are WARN. Every other failure (denied, missing or
// invalid credentials, and rejected or invalid GitHub calls) blocks reviews
// until an operator acts (ERROR).
func (e *Error) ReadinessLevel() slog.Level {
	switch e.Reason {
	case "setup_incomplete":
		return slog.LevelInfo
	case "installation_unavailable", "installation_scope_invalid", "installation_permissions", "installation_permissions_extra", "repository_list_changed", "github_unavailable", "github_rate_limited":
		return slog.LevelWarn
	case "credentials_unreadable":
		if awsOutage(e) {
			return slog.LevelWarn
		}
	}
	return slog.LevelError
}

// awsOutage reports an AWS call that failed because the service was
// throttling, unavailable or unreachable, not because of access or
// configuration: waiting on it is the remedy.
func awsOutage(err error) bool {
	d, ok := artifacts.ServiceDetails(err)
	if !ok {
		return false
	}
	switch d.Code {
	case "ThrottlingException", "Throttling", "TooManyRequestsException", "RequestLimitExceeded", "InternalServerError", "InternalError", "ServiceUnavailable":
		return true
	}
	return d.HTTPStatus >= 500 || d.Transport == "timeout" || d.Transport == "dns"
}

// recoveryStep points the operator at the documented GitHub connection
// recovery; mar github connect names the exact step for its state.
const recoveryStep = "Ask your AWS operator to run mar github connect, which names the exact recovery step (see GitHub connection recovery in docs/installation.md)."

// ReadinessAction is the step that unblocks a readiness failure, written for
// the administrator reading the management page.
func (e *Error) ReadinessAction() string {
	switch e.Reason {
	case "setup_incomplete":
		return "Ask your AWS operator to run mar github connect to finish connecting the GitHub App, then reload this page."
	case "credentials_missing", "credentials_invalid":
		return recoveryStep
	case "credentials_unreadable":
		return "Retry shortly; if it persists, ask your AWS operator to check the management function's access to the GitHub App parameters in Parameter Store."
	case "installation_unavailable":
		return "Unsuspend or reinstall the App in its GitHub installation settings, then reload this page."
	case "installation_scope_invalid":
		return "In the App's GitHub installation settings, choose All repositories or Only select repositories, then reload this page."
	case "installation_permissions":
		return "In the App's GitHub installation settings, approve any pending permission request; the App must have exactly " + requiredPermissions() + " (plus metadata:read). Then reload this page."
	case "installation_permissions_extra":
		return "In the GitHub App registration's Permissions & events, set the unexpected permissions to No access and save changes; the App must have exactly " + requiredPermissions() + " (plus metadata:read). Then reload this page."
	case "repository_list_changed":
		return "Reload this page."
	case "github_rejected":
		if e.HTTPStatus == 401 || e.HTTPStatus == 404 {
			return "GitHub no longer accepts this App or its installation. If it was deleted or uninstalled, ask your AWS operator to reconnect GitHub (see GitHub connection recovery in docs/installation.md); otherwise retry shortly."
		}
	case "github_unavailable":
		return "GitHub is not responding. Reload this page in a few minutes; if it persists, check githubstatus.com."
	case "github_rate_limited":
		return "GitHub is rate-limiting this App. Reload this page in a few minutes."
	case "github_request_invalid":
		return "The management function could not prepare its GitHub request. Ask your AWS operator to inspect the management logs (github_readiness_failed)."
	}
	return "GitHub did not answer correctly. Retry shortly; if it persists, ask your AWS operator to inspect the management logs (github_readiness_failed)."
}

// requiredPermissions lists the App's required permissions (permissions())
// in a stable order, as GitHub names them.
func requiredPermissions() string {
	required := permissions()
	names := make([]string, 0, len(required))
	for name, access := range required {
		names = append(names, name+":"+access)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func installationCheck(ctx context.Context, c Client, p Parameters, appID, installationID int64) (management.InstallationStatus, error) {
	if appID <= 0 || installationID <= 0 {
		return management.InstallationStatus{}, fail("setup_incomplete", "GitHub App setup is incomplete", nil)
	}
	out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(PrivateKeyParameter), WithDecryption: aws.Bool(true)})
	if err != nil {
		// Only an absent key means the App must be reconnected; a throttled or
		// denied read is retryable and reconnecting could not repair it.
		if parameterNotFound(err) {
			return management.InstallationStatus{}, fail("credentials_missing", "the GitHub App private key is missing from Parameter Store", err)
		}
		// A throttled or unavailable Parameter Store is a wait, not a broken
		// installation, so its service_failure record is WARN like the
		// readiness record (ReadinessLevel).
		ctx = artifacts.WithExpectedFailure(ctx, slog.LevelWarn, awsOutage)
		return management.InstallationStatus{}, awsFailure(ctx, "credentials_unreadable", "SSM", "GetParameter", PrivateKeyParameter, err, "GitHub App credentials could not be read (%s)")
	}
	if out == nil || out.Parameter == nil {
		return management.InstallationStatus{}, fail("credentials_missing", "the GitHub App private key is missing from Parameter Store", nil)
	}
	return c.CheckInstallation(ctx, appID, installationID, aws.ToString(out.Parameter.Value))
}

// CheckInstallation verifies current access using a metadata-only installation
// token. It never starts a review or returns credentials.
func (c Client) CheckInstallation(ctx context.Context, appID, installationID int64, key string) (management.InstallationStatus, error) {
	var status management.InstallationStatus
	if appID <= 0 || installationID <= 0 {
		return status, fail("setup_incomplete", "GitHub App setup is incomplete", nil)
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	a := appAPI{HTTP: c.HTTP, BaseURL: c.APIURL, AppID: appID, Key: key}
	jwt, err := a.jwt()
	if err != nil {
		return status, fail("credentials_invalid", "the stored GitHub App private key is unusable", err)
	}
	var current struct {
		installation
		AppID       int64   `json:"app_id"`
		AppSlug     string  `json:"app_slug"`
		SuspendedAt *string `json:"suspended_at"`
	}
	if err = a.request(ctx, "read_installation", "GET", fmt.Sprintf("/app/installations/%d", installationID), jwt, nil, &current, http.StatusOK); err != nil {
		return status, err
	}
	// The owner fixes a suspended, unscoped or unapproved installation in its
	// GitHub settings, so those failures still report where they are.
	settingsURL := fmt.Sprintf("https://github.com/settings/installations/%d", installationID)
	if current.Account.Type == "Organization" && validOwner(current.Account.Login) {
		settingsURL = fmt.Sprintf("https://github.com/organizations/%s/settings/installations/%d", current.Account.Login, installationID)
	}
	if current.ID != installationID || current.AppID != appID || current.SuspendedAt != nil {
		return management.InstallationStatus{SettingsURL: settingsURL}, fail("installation_unavailable", "GitHub App installation is unavailable or suspended", nil)
	}
	if err = validateInstallation(current.installation); err != nil {
		var state *Error
		if errors.As(err, &state) && state.Reason == "installation_permissions_extra" {
			settingsURL = ""
			var app struct {
				ID    int64  `json:"id"`
				Slug  string `json:"slug"`
				Owner Owner  `json:"owner"`
			}
			if appErr := a.request(ctx, "read_app", "GET", "/app", jwt, nil, &app, http.StatusOK); appErr != nil {
				slog.WarnContext(ctx, "github_registration_link_unavailable", append([]any{"reason", "read_app_failed"}, errorAttrs(appErr)...)...)
			} else if app.ID == appID && app.Slug == current.AppSlug && slugPattern.MatchString(app.Slug) && validOwner(app.Owner.Login) {
				switch app.Owner.Type {
				case "User":
					settingsURL = "https://github.com/settings/apps/" + app.Slug + "/permissions"
				case "Organization":
					settingsURL = "https://github.com/organizations/" + app.Owner.Login + "/settings/apps/" + app.Slug + "/permissions"
				}
			} else {
				slog.WarnContext(ctx, "github_registration_link_unavailable", "reason", "app_identity_invalid")
			}
		}
		return management.InstallationStatus{SettingsURL: settingsURL}, err
	}
	var token struct {
		Token string `json:"token"`
	}
	if err = a.request(ctx, "create_installation_token", "POST", fmt.Sprintf("/app/installations/%d/access_tokens", installationID), jwt, strings.NewReader(`{"permissions":{"metadata":"read"}}`), &token, http.StatusCreated); err != nil {
		return status, err
	}
	if token.Token == "" {
		return status, fail("token_empty", "GitHub returned no repository access", nil)
	}
	const maxRepositoryPages = management.MaxListedRepositories / 100
	for pageNumber := 1; ; pageNumber++ {
		var repos struct {
			Total        int                     `json:"total_count"`
			Repositories []management.Repository `json:"repositories"`
		}
		if err = a.request(ctx, "list_repositories", "GET", fmt.Sprintf("/installation/repositories?per_page=100&page=%d", pageNumber), token.Token, nil, &repos, http.StatusOK); err != nil {
			if len(status.Repositories) > 0 && ctx.Err() != nil {
				status.Incomplete = true
				break
			}
			return status, err
		}
		for _, repo := range repos.Repositories {
			parts := strings.Split(repo.Name, "/")
			if repo.ID <= 0 || len(parts) != 2 || !validOwner(parts[0]) || parts[1] == "" || strings.ContainsAny(parts[1], "?#\\ ") {
				return status, fail("repository_metadata_invalid", "GitHub returned invalid repository metadata", nil)
			}
		}
		status.Repositories = append(status.Repositories, repos.Repositories...)
		status.Total = repos.Total
		if len(status.Repositories) >= repos.Total {
			break
		}
		if len(repos.Repositories) == 0 {
			return status, fail("repository_list_changed", "the GitHub repository list changed while it was being read", nil)
		}
		if pageNumber >= maxRepositoryPages {
			status.Incomplete, status.Truncated = true, true
			break
		}
	}
	if current.Account.ID <= 0 || !validOwner(current.Account.Login) || (current.Account.Type != "User" && current.Account.Type != "Organization") {
		// Display metadata must not undo verified repository access.
		slog.WarnContext(ctx, "installation_account_metadata_unavailable", "reason", "invalid_account_metadata", "app_id", appID, "installation_id", installationID)
	} else {
		status.Account = licensing.InstalledAccount{ID: current.Account.ID, Login: current.Account.Login, Type: current.Account.Type}
	}
	status.SettingsURL = settingsURL
	return status, nil
}
