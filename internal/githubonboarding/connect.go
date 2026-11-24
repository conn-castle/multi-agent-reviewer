package githubonboarding

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubapp"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"github.com/conn-castle/multi-agent-reviewer/internal/releaseidentity"
)

const (
	// AppParameterPrefix holds the App's credentials and onboarding attempts.
	AppParameterPrefix     = "/multi-agent-reviewer/github-app/"
	PrivateKeyParameter    = AppParameterPrefix + "private-key"
	WebhookSecretParameter = AppParameterPrefix + "webhook-secret"
)

type ConnectOptions struct {
	Owner, OwnerType, Admin, BundleID string
	LifecycleURL                      string
	AdminID                           int64
	OwnerID                           int64
	Now                               func() time.Time
	OnRequest                         func(Request) error
}

// ApprovalPending tells the installer to finish its current run and keep the
// saved attempt available for the next browser action.
type ApprovalPending string

const (
	AwaitingAppApproval        ApprovalPending = "awaiting_github_app"
	AwaitingRepositoryApproval ApprovalPending = "awaiting_github_repositories"
)

func (p ApprovalPending) Error() string { return string(p) }

// RepositoryAccessNotFound is the progress message after GitHub reports no
// installation for the approved account.
const RepositoryAccessNotFound = "GitHub hasn’t granted repository access to the selected account yet. Verify again after approval."

type ConnectClients struct {
	SSM       ConnectParameters
	CFN       CloudFormation
	HTTP      *http.Client
	GitHubAPI string
}

type ConnectParameters interface {
	management.Parameters
	GetParametersByPath(context.Context, *ssm.GetParametersByPathInput, ...func(*ssm.Options)) (*ssm.GetParametersByPathOutput, error)
	DeleteParameter(context.Context, *ssm.DeleteParameterInput, ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error)
}

type CloudFormation interface {
	DescribeStacks(context.Context, *cloudformation.DescribeStacksInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error)
	UpdateStack(context.Context, *cloudformation.UpdateStackInput, ...func(*cloudformation.Options)) (*cloudformation.UpdateStackOutput, error)
}

// stackPollInterval paces CloudFormation observation; tests shorten it.
var stackPollInterval = 5 * time.Second

// Connect creates, resumes or verifies the GitHub App connection. Every
// failure after an onboarding attempt is known carries its state digest
// (Error.StateDigest), which joins it to the attempt's other records.
func Connect(ctx context.Context, opts ConnectOptions, clients ConnectClients) (err error) {
	state := ""
	defer func() {
		if state != "" {
			err = withState(err, state)
		}
	}()
	if opts.OwnerID < 0 || opts.AdminID < 0 || !validOwner(opts.Owner) || !validOwner(opts.Admin) || (opts.OwnerType != "User" && opts.OwnerType != "Organization") || opts.BundleID == "" {
		return fail("invalid_options", "valid GitHub owner, owner type, administrator, and release identity are required", nil)
	}
	if opts.AdminID == 0 {
		return fail("admin_invalid", "the approved numeric GitHub administrator identity is required before connecting GitHub", nil)
	}
	if opts.OwnerID == 0 {
		return fail("owner_invalid", "the approved numeric GitHub owner identity is required before connecting GitHub", nil)
	}
	if clients.SSM == nil || clients.CFN == nil {
		return fail("clients_unavailable", "GitHub onboarding clients are unavailable", nil)
	}
	now := time.Now().UTC()
	if opts.Now != nil {
		now = opts.Now().UTC()
	}
	stack, err := loadOwnedStack(ctx, clients.CFN, opts.BundleID)
	if err != nil {
		return err
	}
	managementURL, webhookURL := stackOutput(stack, "ManagementUrl"), stackOutput(stack, "WebhookUrl")
	if managementURL == "" || webhookURL == "" {
		return fail("release_unsupported", "this installed release does not support automatic GitHub App creation; open the browser installation status and inspect compatibility before resuming setup", nil)
	}
	configuredIDs := connectionIDs(stack)
	if len(configuredIDs) == 1 {
		return fail("connection_partial", fmt.Sprintf("the MultiAgentReviewer stack sets only %s of its GitHub connection; do not create another App. Preserve the connected App and the parameters under %s and %s. Inspect browser setup diagnostics before repairing the connection (see GitHub connection recovery in docs/installation.md)", configuredIDs[0], AppParameterPrefix, management.ConfigParameter), nil)
	}
	if len(configuredIDs) == 2 {
		missing, privateKey, err := missingCanonical(ctx, clients.SSM)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			return fail("connection_inconsistent", "the MultiAgentReviewer stack is connected to a GitHub App but Parameter Store is missing "+strings.Join(missing, ", ")+"; do not create another App. To repair it, "+repairSteps(missing)+", then resume the saved browser setup (see GitHub connection recovery in docs/installation.md)", nil)
		}
		// A stored key that cannot sign the App's JWT blocks every review;
		// reporting the connection as healthy would hide it.
		appID, _ := strconv.ParseInt(stackParameter(stack, "GitHubAppId"), 10, 64)
		if _, keyErr := githubapp.AppJWT(appID, privateKey, now); keyErr != nil {
			return fail("connection_inconsistent", "the MultiAgentReviewer stack is connected to a GitHub App but the private key stored in "+PrivateKeyParameter+" is unusable; do not create another App. To repair it, generate a private key in the App's GitHub settings and store it as SecureString "+PrivateKeyParameter+" (overwriting the unusable value), then resume the saved browser setup (see GitHub connection recovery in docs/installation.md)", keyErr)
		}
		attempt, resumeErr := resumeAttempt(ctx, clients.SSM, opts.Owner, opts.OwnerType, opts.Admin, now)
		if resumeErr != nil {
			return resumeErr
		}
		if attempt.State != "" {
			state = attempt.State
			if err = cleanupAttempt(ctx, clients.SSM, attempt.State, connectedCleanupFailure); err != nil {
				return err
			}
		}
		return nil
	}
	attempt, err := resumeAttempt(ctx, clients.SSM, opts.Owner, opts.OwnerType, opts.Admin, now)
	if err != nil {
		return err
	}
	action := "resumed"
	if attempt.State == "" {
		existing, err := presentCanonical(ctx, clients.SSM)
		if err != nil {
			return err
		}
		if len(existing) > 0 {
			return credentialsWithoutAttempt(existing)
		}
		attempt, err = newRequest(opts, managementURL, webhookURL, now)
		if err != nil {
			return err
		}
		raw, _ := json.Marshal(attempt)
		_, err = clients.SSM.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(path(attempt.State, "request")), Type: ssmtypes.ParameterTypeSecureString, Value: aws.String(string(raw)), Overwrite: aws.Bool(false)})
		if err != nil {
			return awsFailure(ctx, "request_store_failed", "SSM", "PutParameter", "onboarding request", err, "GitHub onboarding request could not be stored (%s)")
		}
		action = "created"
	}
	state = attempt.State
	if attempt.AdminID != opts.AdminID || attempt.OwnerID != opts.OwnerID {
		return fail("admin_conflict", "the onboarding attempt belongs to a different approved administrator", nil)
	}
	if opts.OnRequest != nil {
		if err = opts.OnRequest(attempt); err != nil {
			return err
		}
	}
	// An expired attempt is resumed only because GitHub already returned its
	// credentials; its expired setup link cannot authorize a new conversion.
	expired := !attempt.valid(now)
	slog.InfoContext(ctx, "github_onboarding_attempt", "action", action, "expired", expired, "state_digest", stateDigest(attempt.State), "owner", attempt.Owner, "owner_type", attempt.OwnerType)
	result, err := readConversionResult(ctx, clients.SSM, attempt, now)
	var invalid *Error
	if errors.As(err, &invalid) && invalid.Reason == "result_invalid" {
		// A stored result that cannot be decoded never becomes usable; mark
		// the attempt failed so every rerun names the recovery step.
		markFailed(ctx, clients.SSM, attempt.State, "result-invalid")
		return fail("result_invalid", "stored GitHub conversion result is invalid; "+failedAttemptRecovery(attempt.State, ""), err)
	}
	if err != nil {
		return err
	}
	if err = validateResult(attempt, result); err != nil {
		markFailed(ctx, clients.SSM, attempt.State, "app-settings-mismatch")
		slug := ""
		if slugPattern.MatchString(result.Slug) {
			slug = result.Slug
		}
		return fail("app_settings_mismatch", "stored GitHub App credentials do not match this onboarding request; "+failedAttemptRecovery(attempt.State, slug), err)
	}
	clock := opts.Now
	if clock == nil {
		clock = time.Now
	}
	api := appAPI{HTTP: clients.HTTP, BaseURL: clients.GitHubAPI, AppID: result.ID, Key: result.PEM, Now: clock}
	// Verify the App JWT and live GitHub settings before writing canonical secrets.
	if err = api.verifyApp(ctx, attempt, result); err != nil {
		return err
	}
	if err = putSameOrNew(ctx, clients.SSM, PrivateKeyParameter, PrivateKeyParameter, result.PEM, ssmtypes.ParameterTypeSecureString); err != nil {
		return err
	}
	if err = putSameOrNew(ctx, clients.SSM, WebhookSecretParameter, WebhookSecretParameter, result.WebhookSecret, ssmtypes.ParameterTypeSecureString); err != nil {
		return err
	}
	admin := management.User{ID: attempt.AdminID, Login: attempt.Admin, Type: "User"}
	if admin.ID <= 0 {
		return fail("admin_invalid", "The approved GitHub administrator identity is missing", nil)
	}
	if err = management.ConfigureGeneratedOwner(ctx, clients.SSM, admin, result.ClientID, result.ClientSecret); err != nil {
		return fail("management_config_failed", "configure management sign-in: "+err.Error(), err)
	}
	if err = putSameOrNew(ctx, clients.SSM, path(attempt.State, "ready"), "onboarding ready marker", result.Slug, ssmtypes.ParameterTypeString); err != nil {
		return err
	}
	installationID, err := api.findInstallation(ctx, attempt)
	if err != nil {
		return err
	}
	if installationID == 0 {
		return AwaitingRepositoryApproval
	}
	if err = UpdateConnection(ctx, clients.CFN, stack, result.ID, installationID); err != nil {
		return err
	}
	if err = verifyConnection(ctx, clients.CFN, result.ID, installationID); err != nil {
		return err
	}
	if err = cleanupAttempt(ctx, clients.SSM, attempt.State, connectedCleanupFailure); err != nil {
		return err
	}
	return nil
}

// markFailed records that an attempt's stored result can never complete this
// installation. A marker that cannot be written is logged; the rerun then
// fails the same validation again and retries the marker.
func markFailed(ctx context.Context, p ConnectParameters, state, value string) {
	if err := putSameOrNew(ctx, p, path(state, "failed"), "onboarding failed marker", value, ssmtypes.ParameterTypeString); err != nil {
		slog.WarnContext(ctx, "github_onboarding_marker_failed", append([]any{"state_digest", stateDigest(state)}, errorAttrs(err)...)...)
	}
}

// attemptID is the six-character attempt identifier: the start of the
// attempt's parameter path under Prefix. The full state authorizes the setup
// link and is never printed or logged.
func attemptID(state string) string {
	if len(state) < 6 {
		return state
	}
	return state[:6]
}

// failedAttemptRecovery is the operator step for an attempt whose stored
// result can never complete: its credentials must not be reused, and a new
// request is refused while they remain.
func failedAttemptRecovery(state, slug string) string {
	app := "the GitHub App it created"
	if slug != "" {
		app = "GitHub App " + slug
	}
	return fmt.Sprintf("delete the attempt's parameters under %s%s… in this order: result, complete, ready, failed, conversion, then request last, delete %s in GitHub settings if it is unused, then resume the saved browser setup to start a new attempt", Prefix, attemptID(state), app)
}

// connectedCleanupFailure is the message of a cleanup that fails after the
// connection succeeded; its format receives the AWS error code.
const connectedCleanupFailure = "GitHub is connected, but temporary onboarding data cleanup failed (%s); resume the saved browser setup"

// cleanupAttempt deletes an attempt's parameters; format is the failure
// message, which receives the sanitized AWS error code.
func cleanupAttempt(ctx context.Context, p ConnectParameters, state, format string) error {
	// Delete the request last so any interrupted cleanup remains discoverable.
	return deleteAttemptParameters(ctx, p, state, []string{"result", "complete", "ready", "failed", "conversion", "request"}, format)
}

// deleteAttemptParameters deletes the named parameters of one attempt in
// order; one that is already gone is not a failure.
func deleteAttemptParameters(ctx context.Context, p ConnectParameters, state string, names []string, format string) error {
	for _, name := range names {
		_, err := p.DeleteParameter(ctx, &ssm.DeleteParameterInput{Name: aws.String(path(state, name))})
		if err != nil && !parameterNotFound(err) {
			return awsFailure(ctx, "attempt_cleanup_failed", "SSM", "DeleteParameter", "onboarding "+name, err, format)
		}
	}
	return nil
}

// expiredAttemptGrace is how long past its expiry an attempt without GitHub's
// result is kept. The handler checks expiry only when a callback starts and
// stores the result seconds later, and the worker's clock can run ahead of the
// handler's; the grace keeps removal clear of a callback still in flight.
const expiredAttemptGrace = time.Hour

func (r Request) inExpiryGrace(now time.Time) bool {
	return now.After(r.ExpiresAt) && !now.After(r.ExpiresAt.Add(expiredAttemptGrace))
}

// removeExpiredAttempts deletes expired onboarding attempts that never
// received GitHub's result: their setup links no longer work and the handler
// refuses them, so they can never complete. It deletes only the parameters the
// listing found (complete, then request), never result, ready or failed: a
// result a late callback stores after the listing survives, and the next run
// reports that attempt instead of creating a second App. A failed delete is
// logged and does not block the worker; the next run retries it.
func removeExpiredAttempts(ctx context.Context, p ConnectParameters, expired []*storedAttempt) {
	for _, a := range expired {
		attrs := []any{"state_digest", stateDigest(a.state), "owner", a.request.Owner, "owner_type", a.request.OwnerType}
		names := []string{"request"}
		if a.complete {
			names = []string{"complete", "request"}
		}
		if err := deleteAttemptParameters(ctx, p, a.state, names, "expired GitHub onboarding attempt could not be removed (%s)"); err != nil {
			slog.WarnContext(ctx, "github_onboarding_cleanup_failed", append(attrs, errorAttrs(err)...)...)
			continue
		}
		slog.InfoContext(ctx, "github_onboarding_attempt", append([]any{"action", "expired_removed"}, attrs...)...)
	}
}

func newRequest(opts ConnectOptions, managementURL, webhookURL string, now time.Time) (Request, error) {
	if opts.OwnerID <= 0 || opts.AdminID <= 0 {
		return Request{}, fail("identity_invalid", "approved numeric GitHub owner and administrator identities are required", nil)
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Request{}, fail("identity_unavailable", "secure onboarding identity could not be generated", err)
	}
	state := base64.RawURLEncoding.EncodeToString(raw[:])
	ownerLabel := opts.Owner
	// GitHub limits App names to 34 characters, including the "MAR " prefix.
	// This is only a suggestion; GitHub lets the owner change it at creation.
	if len(ownerLabel) > 30 {
		ownerLabel = ownerLabel[:30]
	}
	name := "MAR " + ownerLabel
	return Request{LifecycleURL: strings.TrimRight(opts.LifecycleURL, "/"), State: state, Owner: opts.Owner, OwnerType: opts.OwnerType, OwnerID: opts.OwnerID, Admin: opts.Admin, AdminID: opts.AdminID, AppName: name, ManagementURL: strings.TrimRight(managementURL, "/"), WebhookURL: webhookURL, ExpiresAt: now.Add(24 * time.Hour)}, nil
}

// storedAttempt is one onboarding state's parameters as found in SSM.
type storedAttempt struct {
	state                 string
	request               *Request
	result, ready, failed bool
	conversion            bool
	complete              bool
	slug                  string
}

// label names an attempt for the operator without its state, which
// authorizes the setup link. Owner, administrator and slug are validated.
func (a storedAttempt) label() string {
	parts := []string{"attempt " + attemptID(a.state)}
	if a.slug != "" {
		parts = append(parts, "GitHub App "+a.slug)
	}
	if a.request != nil {
		parts = append(parts, fmt.Sprintf("owner %s, administrator %s", a.request.Owner, a.request.Admin))
	}
	return strings.Join(parts, ", ")
}

// resumeAttempt returns the one onboarding attempt the worker may continue.
// Besides unexpired requests, the AWS-authorized worker resumes an expired request
// that already holds GitHub's result or ready marker: that App exists, and a
// new request would invite a second one. It never allows a new request while
// any attempt holds credentials. The unauthenticated handler routes still
// enforce expiry.
func resumeAttempt(ctx context.Context, p ConnectParameters, owner, ownerType, admin string, now time.Time) (Request, error) {
	attempts := map[string]*storedAttempt{}
	var token *string
	for {
		out, err := p.GetParametersByPath(ctx, &ssm.GetParametersByPathInput{Path: aws.String(Prefix), Recursive: aws.Bool(true), WithDecryption: aws.Bool(true), NextToken: token})
		if err != nil {
			return Request{}, awsFailure(ctx, "attempts_unreadable", "SSM", "GetParametersByPath", "onboarding attempts", err, "existing GitHub onboarding attempts could not be inspected (%s); resume the saved browser setup")
		}
		for _, parameter := range out.Parameters {
			state, kind, ok := strings.Cut(strings.TrimPrefix(aws.ToString(parameter.Name), Prefix), "/")
			if !ok || !statePattern.MatchString(state) || parameter.Value == nil {
				continue
			}
			a := attempts[state]
			if a == nil {
				a = &storedAttempt{state: state}
				attempts[state] = a
			}
			value := aws.ToString(parameter.Value)
			switch kind {
			case "request":
				var req Request
				if json.Unmarshal([]byte(value), &req) == nil && req.State == state && req.wellFormed() {
					a.request = &req
				}
			case "result":
				a.result = true
				var result Result
				if json.Unmarshal([]byte(value), &result) == nil && slugPattern.MatchString(result.Slug) {
					a.slug = result.Slug
				}
			case "conversion":
				a.conversion = true
			case "ready":
				a.ready = true
				if a.slug == "" && slugPattern.MatchString(value) {
					a.slug = value
				}
			case "failed":
				a.failed = true
			case "complete":
				a.complete = true
			}
		}
		token = out.NextToken
		if token == nil {
			break
		}
	}
	states := make([]string, 0, len(attempts))
	for state := range attempts {
		states = append(states, state)
	}
	sort.Strings(states)
	var matches, expired []*storedAttempt
	var labels, unreadable []string
	var inGrace *storedAttempt
	for _, state := range states {
		a := attempts[state]
		holdsCredentials := a.result || a.ready || a.conversion
		switch {
		case a.request != nil && (a.request.valid(now) || holdsCredentials):
			matches = append(matches, a)
			labels = append(labels, a.label())
		case holdsCredentials:
			unreadable = append(unreadable, a.label())
		case a.request != nil && !a.failed && a.request.inExpiryGrace(now):
			if inGrace == nil || a.request.ExpiresAt.After(inGrace.request.ExpiresAt) {
				inGrace = a
			}
		case a.request != nil && !a.failed && now.After(a.request.ExpiresAt.Add(expiredAttemptGrace)):
			// Expired, past the grace, without GitHub's result, ready or
			// failed marker. A request that is invalid only because its
			// expiry lies too far ahead has not expired and is left alone.
			expired = append(expired, a)
		}
	}
	removeExpiredAttempts(ctx, p, expired)
	if len(unreadable) > 0 {
		return Request{}, fail("attempt_unreadable", "an earlier GitHub onboarding attempt holds App credentials but its request is unreadable ("+strings.Join(unreadable, "; ")+"); inspect its parameters under "+Prefix+" rather than creating another App", nil)
	}
	// An unclaimed expired request only reserves a slot when there is no
	// newer request or evidence that a callback has claimed an App.
	if len(matches) == 0 && inGrace != nil {
		matches = append(matches, inGrace)
	}
	if len(matches) > 1 {
		return Request{}, fail("attempts_multiple", "multiple GitHub onboarding attempts exist ("+strings.Join(labels, "; ")+"); remove stale attempt parameters before continuing", nil)
	}
	if len(matches) == 1 {
		a := matches[0]
		if a.failed {
			// The installer already found that this attempt's stored result
			// cannot complete this installation; resuming would fail the same
			// way on every rerun.
			return Request{}, withState(fail("attempt_failed", "an earlier GitHub onboarding attempt failed validation and cannot be resumed ("+a.label()+"); "+failedAttemptRecovery(a.state, a.slug), nil), a.state)
		}
		r := *a.request
		if !strings.EqualFold(r.Owner, owner) || r.OwnerType != ownerType || !strings.EqualFold(r.Admin, admin) {
			if a.result || a.ready {
				return Request{}, withState(fail("attempt_settings_mismatch", "an earlier GitHub onboarding attempt already holds App credentials ("+a.label()+"); rerun with that owner and administrator to resume it rather than creating another App", nil), a.state)
			}
			return Request{}, withState(fail("attempt_settings_mismatch", "an active GitHub onboarding attempt has different owner settings ("+a.label()+"); rerun with the original settings or remove the stale attempt", nil), a.state)
		}
		return r, nil
	}
	return Request{}, nil
}

func readConversionResult(ctx context.Context, p ConnectParameters, req Request, now time.Time) (Result, error) {
	out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(path(req.State, "result")), WithDecryption: aws.Bool(true)})
	if parameterNotFound(err) {
		if !req.valid(now) && !req.inExpiryGrace(now) {
			return Result{}, fail("attempt_result_missing", "the earlier GitHub onboarding attempt has no stored App result to resume; inspect the existing GitHub App and saved AWS state before abandoning it; "+failedAttemptRecovery(req.State, ""), nil)
		}
		return Result{}, AwaitingAppApproval
	}
	if err != nil {
		return Result{}, awsFailure(ctx, "result_unreadable", "SSM", "GetParameter", "onboarding result", err, "GitHub onboarding result could not be read (%s); resume the saved browser setup")
	}
	if out == nil || out.Parameter == nil || out.Parameter.Value == nil {
		return Result{}, fail("result_unreadable", "AWS returned an incomplete GitHub onboarding result. Resume the saved setup to check it again.", nil)
	}
	var result Result
	if json.Unmarshal([]byte(*out.Parameter.Value), &result) != nil {
		return Result{}, fail("result_invalid", "stored GitHub conversion result is invalid", nil)
	}
	return result, nil
}

// putSameOrNew writes name once; label names it in messages because attempt
// parameter names contain the state.
func putSameOrNew(ctx context.Context, p ConnectParameters, name, label, value string, kind ssmtypes.ParameterType) error {
	out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(name), WithDecryption: aws.Bool(true)})
	if err == nil && out != nil && out.Parameter != nil && out.Parameter.Value != nil {
		if bytes.Equal([]byte(aws.ToString(out.Parameter.Value)), []byte(value)) {
			return nil
		}
		return fail("parameter_conflict", fmt.Sprintf("parameter %s already contains different configuration; refusing to overwrite it", label), nil)
	}
	if err != nil && !parameterNotFound(err) {
		return awsFailure(ctx, "parameter_unreadable", "SSM", "GetParameter", label, err, "inspect "+label+" failed (%s); resume the saved browser setup")
	}
	_, err = p.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(name), Type: kind, Value: aws.String(value), Overwrite: aws.Bool(false)})
	if err != nil {
		return awsFailure(ctx, "parameter_store_failed", "SSM", "PutParameter", label, err, "store "+label+" failed (%s); resume the saved browser setup")
	}
	return nil
}

func parameterNotFound(err error) bool {
	var missing *ssmtypes.ParameterNotFound
	if errors.As(err, &missing) {
		return true
	}
	var api smithy.APIError
	return errors.As(err, &api) && api.ErrorCode() == "ParameterNotFound"
}

// canonicalParameters are the connection's credential parameters.
var canonicalParameters = []string{PrivateKeyParameter, WebhookSecretParameter, management.ConfigParameter}

// missingCanonical names the canonical credentials that are not stored and
// returns the stored private key. Only ParameterNotFound means missing; any
// other read failure is retryable and must not send the operator to recovery.
func missingCanonical(ctx context.Context, p ConnectParameters) (missing []string, privateKey string, err error) {
	for _, name := range canonicalParameters {
		out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(name), WithDecryption: aws.Bool(true)})
		if err != nil && !parameterNotFound(err) {
			return nil, "", awsFailure(ctx, "credentials_unreadable", "SSM", "GetParameter", name, err, "GitHub credential parameters could not be read (%s); resume the saved browser setup")
		}
		if err != nil || out == nil || out.Parameter == nil || aws.ToString(out.Parameter.Value) == "" {
			missing = append(missing, name)
			continue
		}
		if name == PrivateKeyParameter {
			privateKey = aws.ToString(out.Parameter.Value)
		}
	}
	return missing, privateKey, nil
}

// repairSteps is the operator step that restores each missing credential of
// a connected App.
func repairSteps(missing []string) string {
	steps := make([]string, 0, len(missing))
	for _, name := range missing {
		switch name {
		case PrivateKeyParameter:
			steps = append(steps, "generate a private key in the App's GitHub settings and store it as SecureString "+name)
		case WebhookSecretParameter:
			steps = append(steps, "set a new webhook secret in the App's GitHub settings and store the same value as SecureString "+name)
		case management.ConfigParameter:
			steps = append(steps, "have the AWS operator repair the existing App's OAuth configuration in "+name)
		}
	}
	return strings.Join(steps, "; ")
}

// presentCanonical names the canonical credentials that exist. A read failure
// other than ParameterNotFound is returned, not treated as existing.
func presentCanonical(ctx context.Context, p ConnectParameters) ([]string, error) {
	var present []string
	for _, name := range canonicalParameters {
		out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(name)})
		if err != nil && !parameterNotFound(err) {
			return nil, awsFailure(ctx, "credentials_uncheckable", "SSM", "GetParameter", name, err, "GitHub credential parameters could not be checked (%s); resume the saved browser setup")
		}
		if err == nil && out != nil && out.Parameter != nil {
			present = append(present, name)
		}
	}
	return present, nil
}

// credentialsWithoutAttempt refuses to create a second App while credentials
// exist on an unconnected stack, naming them and the exact next step.
func credentialsWithoutAttempt(present []string) error {
	if len(present) == 1 && present[0] == management.ConfigParameter {
		return fail("credentials_without_attempt", "management sign-in parameter "+management.ConfigParameter+" exists but no GitHub App is connected; management OAuth alone does not connect an App. Preserve it and inspect browser setup diagnostics before repairing the connection", nil)
	}
	return fail("credentials_without_attempt", "GitHub credentials ("+strings.Join(present, ", ")+") exist but the MultiAgentReviewer stack is not connected and no onboarding attempt can resume; do not create another App. Preserve the App, stored credentials and stack; inspect browser setup diagnostics before repairing the connection (see GitHub connection recovery in docs/installation.md)", nil)
}

func loadOwnedStack(ctx context.Context, c CloudFormation, bundleID string) (*cfntypes.Stack, error) {
	var stack *cfntypes.Stack
	for {
		out, err := c.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String("MultiAgentReviewer")})
		if err != nil {
			return nil, awsFailure(ctx, "stack_unavailable", "CloudFormation", "DescribeStacks", "MultiAgentReviewer", err, "MultiAgentReviewer stack is unavailable (%s)")
		}
		if len(out.Stacks) != 1 {
			return nil, fail("stack_unavailable", "MultiAgentReviewer stack is unavailable", nil)
		}
		stack = &out.Stacks[0]
		if stack.StackStatus != cfntypes.StackStatusUpdateInProgress && stack.StackStatus != cfntypes.StackStatusUpdateCompleteCleanupInProgress && stack.StackStatus != cfntypes.StackStatusUpdateRollbackInProgress && stack.StackStatus != cfntypes.StackStatusUpdateRollbackCompleteCleanupInProgress {
			break
		}
		select {
		case <-ctx.Done():
			return nil, fail("local_wait_interrupted", "local wait interrupted while the existing stack update continues", ctx.Err())
		case <-time.After(stackPollInterval):
		}
	}
	tags := map[string]string{}
	for _, tag := range stack.Tags {
		tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	// Setup connects GitHub on bootstrap; a retry can observe the completed
	// same-release application. Both require native ownership and stable state.
	marker, markerErr := releaseidentity.Read(stack.Parameters)
	if tags["mar:managed-by"] != "mar" || markerErr != nil || marker != bundleID || (stack.StackStatus != cfntypes.StackStatusCreateComplete && stack.StackStatus != cfntypes.StackStatusUpdateComplete && stack.StackStatus != cfntypes.StackStatusUpdateRollbackComplete) {
		return nil, fail("stack_not_owned", "MultiAgentReviewer is not a ready stack owned by this exact mar release", nil)
	}
	return stack, nil
}

func stackOutput(stack *cfntypes.Stack, name string) string {
	for _, out := range stack.Outputs {
		if aws.ToString(out.OutputKey) == name {
			return aws.ToString(out.OutputValue)
		}
	}
	return ""
}

// stackParameter is the value of the stack parameter name, or "".
func stackParameter(stack *cfntypes.Stack, name string) string {
	for _, p := range stack.Parameters {
		if aws.ToString(p.ParameterKey) == name {
			return aws.ToString(p.ParameterValue)
		}
	}
	return ""
}

// connectionIDs names the stack's GitHub connection parameters that are set.
func connectionIDs(stack *cfntypes.Stack) []string {
	var set []string
	for _, p := range stack.Parameters {
		name := aws.ToString(p.ParameterKey)
		if (name == "GitHubAppId" || name == "GitHubInstallationId") && aws.ToString(p.ParameterValue) != "0" && aws.ToString(p.ParameterValue) != "" {
			set = append(set, name)
		}
	}
	return set
}

type appAPI struct {
	HTTP    *http.Client
	BaseURL string
	AppID   int64
	Key     string
	Now     func() time.Time
}

func (a appAPI) request(ctx context.Context, operation, method, endpoint, token string, body io.Reader, result any, want int) error {
	base := strings.TrimRight(a.BaseURL, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, method, base+endpoint, body)
	if err != nil {
		return &Error{Reason: "github_request_invalid", Message: "GitHub verification request could not be prepared (" + operation + ")", Operation: operation, Cause: err}
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "multi-agent-reviewer")
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := a.HTTP
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return readGitHub(client, req, operation, "GitHub verification", result, want)
}

func (a appAPI) jwt() (string, error) {
	now := time.Now().UTC()
	if a.Now != nil {
		now = a.Now().UTC()
	}
	return githubapp.AppJWT(a.AppID, a.Key, now)
}

func (a appAPI) verifyApp(ctx context.Context, request Request, result Result) error {
	token, err := a.jwt()
	if err != nil {
		return fail("app_key_invalid", "generated GitHub private key is invalid", err)
	}
	var app Result
	if err = a.request(ctx, "read_app", http.MethodGet, "/app", token, nil, &app, http.StatusOK); err != nil {
		return err
	}
	if err = validateResult(request, Result{ID: app.ID, Slug: app.Slug, ClientID: result.ClientID, ClientSecret: result.ClientSecret, WebhookSecret: result.WebhookSecret, PEM: result.PEM, Owner: app.Owner, Permissions: app.Permissions, Events: app.Events}); err != nil {
		return fail("app_settings_changed", "created GitHub App settings were changed and do not match this installation", err)
	}
	if app.ID != result.ID || !strings.EqualFold(app.Slug, result.Slug) {
		return fail("app_identity_changed", "created GitHub App identity changed during setup", nil)
	}
	var hook struct {
		URL         string `json:"url"`
		InsecureSSL any    `json:"insecure_ssl"`
	}
	if err = a.request(ctx, "read_hook_config", http.MethodGet, "/app/hook/config", token, nil, &hook, http.StatusOK); err != nil {
		return err
	}
	insecure, ok := webhookInsecure(hook.InsecureSSL)
	if !ok {
		return &Error{Reason: "github_response_invalid", Message: "GitHub verification response is invalid (read_hook_config)", Operation: "read_hook_config"}
	}
	if hook.URL != request.WebhookURL || insecure {
		return fail("webhook_settings_mismatch", "created GitHub App webhook settings do not match this installation", nil)
	}
	return nil
}

func webhookInsecure(value any) (bool, bool) {
	switch v := value.(type) {
	case nil:
		return false, true
	case string:
		return v != "" && v != "0", true
	case float64:
		return v != 0, true
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return false, false
		}
		return n != 0, true
	case bool:
		return v, true
	default:
		return false, false
	}
}

type installation struct {
	ID                  int64             `json:"id"`
	Account             Owner             `json:"account"`
	Permissions         map[string]string `json:"permissions"`
	RepositorySelection string            `json:"repository_selection"`
}

func (a appAPI) findInstallation(ctx context.Context, request Request) (int64, error) {
	if request.OwnerID <= 0 || request.AdminID <= 0 {
		return 0, fail("identity_invalid", "approved numeric GitHub owner and administrator identities are required", nil)
	}
	token, err := a.jwt()
	if err != nil {
		return 0, fail("app_key_invalid", "generated GitHub private key is invalid", err)
	}
	var match *installation
	for page := 1; ; page++ {
		var installs []installation
		if err = a.request(ctx, "list_installations", http.MethodGet, fmt.Sprintf("/app/installations?per_page=100&page=%d", page), token, nil, &installs, http.StatusOK); err != nil {
			return 0, err
		}
		for i := range installs {
			if installs[i].Account.Type == request.OwnerType && installs[i].Account.ID == request.OwnerID {
				if match != nil {
					return 0, fail("installation_ambiguous", "multiple matching GitHub App installations found", nil)
				}
				match = &installs[i]
			}
		}
		if len(installs) < 100 {
			break
		}
	}
	if match != nil {
		if err = validateInstallation(*match); err != nil {
			return 0, err
		}
		if err = a.verifyRepositories(ctx, token, *match); err != nil {
			return 0, err
		}
		return match.ID, nil
	}
	return 0, nil
}

func validateInstallation(i installation) error {
	if i.ID <= 0 || (i.RepositorySelection != "selected" && i.RepositorySelection != "all") {
		return fail("installation_scope_invalid", "GitHub App installation has no repository access selection", nil)
	}
	expected := permissions()
	for k, v := range expected {
		if i.Permissions[k] != v {
			return fail("installation_permissions", fmt.Sprintf("GitHub App installation is missing %s:%s approval", k, v), nil)
		}
	}
	var extra []string
	for k, v := range i.Permissions {
		if k == "metadata" && v == "read" {
			continue
		}
		if expected[k] != v {
			extra = append(extra, permissionLabel(k))
		}
	}
	if len(extra) != 0 {
		sort.Strings(extra)
		return fail("installation_permissions_extra", "GitHub App installation has unexpected permissions: "+strings.Join(extra, ", "), nil)
	}
	return nil
}

var permissionPattern = regexp.MustCompile(`^[a-z_]{1,64}$`)

// permissionLabel keeps GitHub-supplied permission names out of messages
// unless they have the documented shape.
func permissionLabel(name string) string {
	if permissionPattern.MatchString(name) {
		return name
	}
	return "unrecognized"
}

func (a appAPI) verifyRepositories(ctx context.Context, jwt string, i installation) error {
	var token struct {
		Token string `json:"token"`
	}
	if err := a.request(ctx, "create_installation_token", http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", i.ID), jwt, strings.NewReader("{}"), &token, http.StatusCreated); err != nil {
		return err
	}
	if token.Token == "" {
		return fail("token_empty", "GitHub returned an empty installation token", nil)
	}
	var repos struct {
		Total int `json:"total_count"`
	}
	if err := a.request(ctx, "list_repositories", http.MethodGet, "/installation/repositories?per_page=1", token.Token, nil, &repos, http.StatusOK); err != nil {
		return err
	}
	if repos.Total < 1 {
		return fail("repository_missing", "install the GitHub App on at least one repository", nil)
	}
	return nil
}

// UpdateConnection updates the GitHub IDs, preserves the other parameters and
// prior template, and waits for the stack update to finish. It does not authorize
// access or verify ownership. The caller must verify an owned fresh setup stack,
// both GitHub ID parameters, and positive appID and installationID values.
func UpdateConnection(ctx context.Context, c CloudFormation, stack *cfntypes.Stack, appID, installationID int64) error {
	params := make([]cfntypes.Parameter, 0, len(stack.Parameters))
	for _, p := range stack.Parameters {
		name := aws.ToString(p.ParameterKey)
		switch name {
		case "GitHubAppId":
			params = append(params, cfntypes.Parameter{ParameterKey: aws.String(name), ParameterValue: aws.String(strconv.FormatInt(appID, 10))})
		case "GitHubInstallationId":
			params = append(params, cfntypes.Parameter{ParameterKey: aws.String(name), ParameterValue: aws.String(strconv.FormatInt(installationID, 10))})
		default:
			params = append(params, cfntypes.Parameter{ParameterKey: aws.String(name), UsePreviousValue: aws.Bool(true)})
		}
	}
	_, err := c.UpdateStack(ctx, &cloudformation.UpdateStackInput{StackName: stack.StackName, UsePreviousTemplate: aws.Bool(true), Parameters: params, Capabilities: []cfntypes.Capability{cfntypes.CapabilityCapabilityIam}})
	if err != nil {
		return awsFailure(ctx, "connection_update_failed", "CloudFormation", "UpdateStack", "MultiAgentReviewer", err, "GitHub connection parameters could not be updated (%s); resume the saved browser setup")
	}
	last := ""
	for {
		current, loadErr := c.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: stack.StackName})
		if loadErr != nil {
			return awsFailure(ctx, "connection_update_uninspectable", "CloudFormation", "DescribeStacks", "MultiAgentReviewer", loadErr, "GitHub connection stack update could not be inspected (%s); resume the saved browser setup")
		}
		if len(current.Stacks) != 1 {
			return fail("connection_update_uninspectable", "GitHub connection stack update could not be inspected", nil)
		}
		status := stackStatusLabel(current.Stacks[0].StackStatus)
		if status != last {
			slog.DebugContext(ctx, "stack_status", "stack", "MultiAgentReviewer", "stack_id", aws.ToString(current.Stacks[0].StackId), "status", status, "operation", "github_connection_update")
			last = status
		}
		switch current.Stacks[0].StackStatus {
		case cfntypes.StackStatusUpdateComplete:
			return nil
		case cfntypes.StackStatusUpdateInProgress, cfntypes.StackStatusUpdateCompleteCleanupInProgress, cfntypes.StackStatusUpdateRollbackInProgress, cfntypes.StackStatusUpdateRollbackCompleteCleanupInProgress:
		case cfntypes.StackStatusUpdateRollbackComplete:
			return fail("connection_update_rolled_back", "GitHub connection stack update rolled back; inspect CloudFormation events, correct the cause, and resume the saved browser setup", nil)
		default:
			return fail("connection_update_failed_state", fmt.Sprintf("GitHub connection stack update ended in %s", status), nil)
		}
		select {
		case <-ctx.Done():
			return fail("local_wait_interrupted", "local wait interrupted; AWS update continues", ctx.Err())
		case <-time.After(stackPollInterval):
		}
	}
}

var stackStatusPattern = regexp.MustCompile(`^[A-Z_]{1,64}$`)

// stackStatusLabel keeps a CloudFormation status in output, logs and messages
// only in its documented shape.
func stackStatusLabel(status cfntypes.StackStatus) string {
	if stackStatusPattern.MatchString(string(status)) {
		return string(status)
	}
	return "UNRECOGNIZED"
}

func verifyConnection(ctx context.Context, c CloudFormation, appID, installationID int64) error {
	out, err := c.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String("MultiAgentReviewer")})
	if err != nil {
		return awsFailure(ctx, "connection_unverified", "CloudFormation", "DescribeStacks", "MultiAgentReviewer", err, "updated GitHub connection could not be verified (%s); resume the saved browser setup")
	}
	if len(out.Stacks) != 1 {
		return fail("connection_unverified", "updated GitHub connection could not be verified", nil)
	}
	values := map[string]string{}
	for _, p := range out.Stacks[0].Parameters {
		values[aws.ToString(p.ParameterKey)] = aws.ToString(p.ParameterValue)
	}
	if values["GitHubAppId"] != strconv.FormatInt(appID, 10) || values["GitHubInstallationId"] != strconv.FormatInt(installationID, 10) {
		return fail("connection_mismatch", "updated GitHub connection parameters do not match", nil)
	}
	return nil
}
