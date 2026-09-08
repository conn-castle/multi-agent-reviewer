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
	"net/http"
	"net/url"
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
)

const (
	PrivateKeyParameter    = "/multi-agent-reviewer/github-app/private-key"
	WebhookSecretParameter = "/multi-agent-reviewer/github-app/webhook-secret"
)

type ConnectOptions struct {
	Owner, OwnerType, Admin, BundleID string
	Out                               io.Writer
	Now                               func() time.Time
}

type ConnectClients struct {
	SSM              ConnectParameters
	CFN              CloudFormation
	HTTP             *http.Client
	GitHubAPI        string
	ManagementGitHub management.GitHub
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

func Connect(ctx context.Context, opts ConnectOptions, clients ConnectClients) error {
	if !validOwner(opts.Owner) || !validOwner(opts.Admin) || (opts.OwnerType != "User" && opts.OwnerType != "Organization") || opts.BundleID == "" {
		return errors.New("valid GitHub owner, owner type, administrator, and release identity are required")
	}
	if clients.SSM == nil || clients.CFN == nil {
		return errors.New("GitHub onboarding clients are unavailable")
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
		return errors.New("this installed release does not support automatic GitHub App creation; use mar access configure to adopt an existing App")
	}
	configuredIDs := connectionIDCount(stack)
	if configuredIDs == 1 {
		return errors.New("the CloudFormation GitHub connection has only one identifier; recover it rather than creating another App")
	}
	if configuredIDs == 2 {
		if allCanonical(ctx, clients.SSM) {
			attempt, resumeErr := resumeAttempt(ctx, clients.SSM, opts.Owner, opts.OwnerType, opts.Admin, now)
			if resumeErr != nil {
				return resumeErr
			}
			if attempt.State != "" {
				if err = cleanupAttempt(ctx, clients.SSM, attempt.State); err != nil {
					return err
				}
			}
			fmt.Fprintln(opts.Out, "GitHub is already connected to this installation.")
			return nil
		}
		return errors.New("the GitHub connection is inconsistent; use the documented recovery path rather than creating another App")
	}
	mg := clients.ManagementGitHub
	if mg.HTTP == nil {
		mg = management.NewGitHub()
	}
	attempt, err := resumeAttempt(ctx, clients.SSM, opts.Owner, opts.OwnerType, opts.Admin, now)
	if err != nil {
		return err
	}
	if attempt.State == "" {
		if anyCanonical(ctx, clients.SSM) {
			return errors.New("GitHub credentials already exist without a resumable onboarding attempt; use the recovery path rather than creating another App")
		}
		if _, err = mg.Lookup(ctx, opts.Admin); err != nil {
			return fmt.Errorf("validate initial GitHub administrator: %w", err)
		}
		attempt, err = newRequest(opts, managementURL, webhookURL, now)
		if err != nil {
			return err
		}
		raw, _ := json.Marshal(attempt)
		_, err = clients.SSM.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(path(attempt.State, "request")), Type: ssmtypes.ParameterTypeSecureString, Value: aws.String(string(raw)), Overwrite: aws.Bool(false)})
		if err != nil {
			return errors.New("GitHub onboarding request could not be stored")
		}
	}
	setupURL := strings.TrimRight(managementURL, "/") + "/github/setup?state=" + url.QueryEscape(attempt.State)
	fmt.Fprintln(opts.Out, "Open this secure setup link:", setupURL)
	fmt.Fprintln(opts.Out, "Approve App creation and repository access in GitHub. This command will continue automatically.")
	result, err := waitResult(ctx, clients.SSM, attempt.State)
	if err != nil {
		return err
	}
	if err = validateResult(attempt, result); err != nil {
		_ = putSameOrNew(ctx, clients.SSM, path(attempt.State, "failed"), "app-settings-mismatch", ssmtypes.ParameterTypeString)
		return errors.New("stored GitHub App credentials do not match this onboarding request")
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
	if err = putSameOrNew(ctx, clients.SSM, PrivateKeyParameter, result.PEM, ssmtypes.ParameterTypeSecureString); err != nil {
		return err
	}
	if err = putSameOrNew(ctx, clients.SSM, WebhookSecretParameter, result.WebhookSecret, ssmtypes.ParameterTypeSecureString); err != nil {
		return err
	}
	if _, err = management.ConfigureGenerated(ctx, clients.SSM, mg, opts.Admin, result.ClientID, result.ClientSecret); err != nil {
		return fmt.Errorf("configure management sign-in: %w", err)
	}
	if err = putSameOrNew(ctx, clients.SSM, path(attempt.State, "ready"), result.Slug, ssmtypes.ParameterTypeString); err != nil {
		return err
	}
	fmt.Fprintln(opts.Out, "If the browser was closed, install the App here: https://github.com/apps/"+result.Slug+"/installations/new")
	fmt.Fprintln(opts.Out, "App credentials secured. In GitHub, install the App and choose at least one repository.")
	installationID, err := api.waitInstallation(ctx, attempt)
	if err != nil {
		return err
	}
	if err = updateConnection(ctx, clients.CFN, stack, result.ID, installationID, opts.Out); err != nil {
		return err
	}
	if err = verifyConnection(ctx, clients.CFN, result.ID, installationID); err != nil {
		return err
	}
	if err = cleanupAttempt(ctx, clients.SSM, attempt.State); err != nil {
		return err
	}
	fmt.Fprintf(opts.Out, "GitHub connected as %s. Management: %s\n", result.Slug, managementURL)
	return nil
}

func cleanupAttempt(ctx context.Context, p ConnectParameters, state string) error {
	// Delete the request last so any interrupted cleanup remains discoverable.
	for _, name := range []string{"result", "complete", "ready", "failed", "request"} {
		_, err := p.DeleteParameter(ctx, &ssm.DeleteParameterInput{Name: aws.String(path(state, name))})
		if err != nil && !parameterNotFound(err) {
			return errors.New("GitHub is connected, but temporary onboarding data cleanup failed; rerun this command")
		}
	}
	return nil
}

func newRequest(opts ConnectOptions, managementURL, webhookURL string, now time.Time) (Request, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Request{}, errors.New("secure onboarding identity could not be generated")
	}
	state := base64.RawURLEncoding.EncodeToString(raw[:])
	ownerLabel := opts.Owner
	if len(ownerLabel) > 23 {
		ownerLabel = ownerLabel[:23]
	}
	name := fmt.Sprintf("MAR %s %s", ownerLabel, state[:6])
	return Request{State: state, Owner: opts.Owner, OwnerType: opts.OwnerType, Admin: opts.Admin, AppName: name, ManagementURL: strings.TrimRight(managementURL, "/"), WebhookURL: webhookURL, ExpiresAt: now.Add(24 * time.Hour)}, nil
}

func resumeAttempt(ctx context.Context, p ConnectParameters, owner, ownerType, admin string, now time.Time) (Request, error) {
	var matches []Request
	var token *string
	for {
		out, err := p.GetParametersByPath(ctx, &ssm.GetParametersByPathInput{Path: aws.String(Prefix), Recursive: aws.Bool(true), WithDecryption: aws.Bool(true), NextToken: token})
		if err != nil {
			return Request{}, errors.New("existing GitHub onboarding attempts could not be inspected")
		}
		for _, parameter := range out.Parameters {
			if !strings.HasSuffix(aws.ToString(parameter.Name), "/request") || parameter.Value == nil {
				continue
			}
			var req Request
			if json.Unmarshal([]byte(aws.ToString(parameter.Value)), &req) == nil && req.valid(now) {
				matches = append(matches, req)
			}
		}
		token = out.NextToken
		if token == nil {
			break
		}
	}
	if len(matches) > 1 {
		return Request{}, errors.New("multiple active GitHub onboarding attempts exist; remove stale attempt parameters before continuing")
	}
	if len(matches) == 1 {
		r := matches[0]
		if !strings.EqualFold(r.Owner, owner) || r.OwnerType != ownerType || !strings.EqualFold(r.Admin, admin) {
			return Request{}, errors.New("an active GitHub onboarding attempt has different owner settings; rerun with the original settings or remove the stale attempt")
		}
		return r, nil
	}
	return Request{}, nil
}

func waitResult(ctx context.Context, p ConnectParameters, state string) (Result, error) {
	for {
		out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(path(state, "result")), WithDecryption: aws.Bool(true)})
		if err == nil && out != nil && out.Parameter != nil && out.Parameter.Value != nil {
			var result Result
			if json.Unmarshal([]byte(aws.ToString(out.Parameter.Value)), &result) != nil {
				return result, errors.New("stored GitHub conversion result is invalid")
			}
			return result, nil
		}
		if err != nil && !parameterNotFound(err) {
			return Result{}, errors.New("GitHub onboarding result could not be read")
		}
		select {
		case <-ctx.Done():
			return Result{}, fmt.Errorf("local wait interrupted; rerun the same command to resume: %w", ctx.Err())
		case <-time.After(3 * time.Second):
		}
	}
}

func putSameOrNew(ctx context.Context, p ConnectParameters, name, value string, kind ssmtypes.ParameterType) error {
	out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(name), WithDecryption: aws.Bool(true)})
	if err == nil && out != nil && out.Parameter != nil && out.Parameter.Value != nil {
		if bytes.Equal([]byte(aws.ToString(out.Parameter.Value)), []byte(value)) {
			return nil
		}
		return fmt.Errorf("parameter %s already contains different configuration; refusing to overwrite it", name)
	}
	if err != nil && !parameterNotFound(err) {
		return fmt.Errorf("inspect %s: %w", name, err)
	}
	_, err = p.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(name), Type: kind, Value: aws.String(value), Overwrite: aws.Bool(false)})
	if err != nil {
		return fmt.Errorf("store %s: %w", name, err)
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

func allCanonical(ctx context.Context, p ConnectParameters) bool {
	for _, name := range []string{PrivateKeyParameter, WebhookSecretParameter, management.ConfigParameter} {
		out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(name), WithDecryption: aws.Bool(true)})
		if err != nil || out == nil || out.Parameter == nil || aws.ToString(out.Parameter.Value) == "" {
			return false
		}
	}
	return true
}

func anyCanonical(ctx context.Context, p ConnectParameters) bool {
	for _, name := range []string{PrivateKeyParameter, WebhookSecretParameter, management.ConfigParameter} {
		out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(name)})
		if err == nil && out != nil && out.Parameter != nil {
			return true
		}
		if err != nil && !parameterNotFound(err) {
			return true
		}
	}
	return false
}

func loadOwnedStack(ctx context.Context, c CloudFormation, bundleID string) (*cfntypes.Stack, error) {
	var stack *cfntypes.Stack
	for {
		out, err := c.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String("MultiAgentReviewer")})
		if err != nil || len(out.Stacks) != 1 {
			return nil, errors.New("MultiAgentReviewer stack is unavailable")
		}
		stack = &out.Stacks[0]
		if stack.StackStatus != cfntypes.StackStatusUpdateInProgress && stack.StackStatus != cfntypes.StackStatusUpdateCompleteCleanupInProgress && stack.StackStatus != cfntypes.StackStatusUpdateRollbackInProgress && stack.StackStatus != cfntypes.StackStatusUpdateRollbackCompleteCleanupInProgress {
			break
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("local wait interrupted while the existing stack update continues: %w", ctx.Err())
		case <-time.After(5 * time.Second):
		}
	}
	tags := map[string]string{}
	for _, tag := range stack.Tags {
		tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	if tags["mar:managed-by"] != "mar" || tags["mar:release-id"] != bundleID || (stack.StackStatus != cfntypes.StackStatusCreateComplete && stack.StackStatus != cfntypes.StackStatusUpdateComplete && stack.StackStatus != cfntypes.StackStatusUpdateRollbackComplete) {
		return nil, errors.New("MultiAgentReviewer is not a ready stack owned by this exact mar release")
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
func connectionIDCount(stack *cfntypes.Stack) int {
	var found int
	for _, p := range stack.Parameters {
		if (aws.ToString(p.ParameterKey) == "GitHubAppId" || aws.ToString(p.ParameterKey) == "GitHubInstallationId") && aws.ToString(p.ParameterValue) != "0" && aws.ToString(p.ParameterValue) != "" {
			found++
		}
	}
	return found
}

type appAPI struct {
	HTTP    *http.Client
	BaseURL string
	AppID   int64
	Key     string
	Now     func() time.Time
}

func (a appAPI) request(ctx context.Context, method, endpoint, token string, body io.Reader, result any, want int) error {
	base := strings.TrimRight(a.BaseURL, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, method, base+endpoint, body)
	if err != nil {
		return errors.New("GitHub verification request could not be prepared")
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
	resp, err := client.Do(req)
	if err != nil || resp == nil {
		return errors.New("GitHub verification unavailable")
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 256<<10+1))
	if readErr != nil || len(raw) > 256<<10 || resp.StatusCode != want {
		return fmt.Errorf("GitHub verification rejected (HTTP %d)", resp.StatusCode)
	}
	if result != nil && json.Unmarshal(raw, result) != nil {
		return errors.New("GitHub verification response is invalid")
	}
	return nil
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
		return errors.New("generated GitHub private key is invalid")
	}
	var app Result
	if err = a.request(ctx, http.MethodGet, "/app", token, nil, &app, http.StatusOK); err != nil {
		return err
	}
	if err = validateResult(request, Result{ID: app.ID, Slug: app.Slug, ClientID: result.ClientID, ClientSecret: result.ClientSecret, WebhookSecret: result.WebhookSecret, PEM: result.PEM, Owner: app.Owner, Permissions: app.Permissions, Events: app.Events}); err != nil {
		return errors.New("created GitHub App settings were changed and do not match this installation")
	}
	if app.ID != result.ID || !strings.EqualFold(app.Slug, result.Slug) {
		return errors.New("created GitHub App identity changed during setup")
	}
	var hook struct {
		URL         string `json:"url"`
		InsecureSSL any    `json:"insecure_ssl"`
	}
	if err = a.request(ctx, http.MethodGet, "/app/hook/config", token, nil, &hook, http.StatusOK); err != nil {
		return err
	}
	insecure, ok := webhookInsecure(hook.InsecureSSL)
	if !ok {
		return errors.New("GitHub verification response is invalid")
	}
	if hook.URL != request.WebhookURL || insecure {
		return errors.New("created GitHub App webhook settings do not match this installation")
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

func (a appAPI) waitInstallation(ctx context.Context, request Request) (int64, error) {
	for {
		token, err := a.jwt()
		if err != nil {
			return 0, err
		}
		var match *installation
		for page := 1; ; page++ {
			var installs []installation
			if err = a.request(ctx, http.MethodGet, fmt.Sprintf("/app/installations?per_page=100&page=%d", page), token, nil, &installs, http.StatusOK); err != nil {
				return 0, err
			}
			for i := range installs {
				if strings.EqualFold(installs[i].Account.Login, request.Owner) && installs[i].Account.Type == request.OwnerType {
					if match != nil {
						return 0, errors.New("multiple matching GitHub App installations found")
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
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("local wait interrupted; rerun the same command to resume: %w", ctx.Err())
		case <-time.After(4 * time.Second):
		}
	}
}

func validateInstallation(i installation) error {
	if i.ID <= 0 || (i.RepositorySelection != "selected" && i.RepositorySelection != "all") {
		return errors.New("GitHub App installation scope is invalid")
	}
	expected := permissions()
	for k, v := range expected {
		if i.Permissions[k] != v {
			return fmt.Errorf("GitHub App installation is missing %s:%s approval", k, v)
		}
	}
	for k, v := range i.Permissions {
		if k == "metadata" && v == "read" {
			continue
		}
		if expected[k] != v {
			return fmt.Errorf("GitHub App installation has unexpected %s permission", k)
		}
	}
	return nil
}

func (a appAPI) verifyRepositories(ctx context.Context, jwt string, i installation) error {
	var token struct {
		Token string `json:"token"`
	}
	if err := a.request(ctx, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", i.ID), jwt, strings.NewReader("{}"), &token, http.StatusCreated); err != nil {
		return err
	}
	if token.Token == "" {
		return errors.New("GitHub returned an empty installation token")
	}
	var repos struct {
		Total int `json:"total_count"`
	}
	if err := a.request(ctx, http.MethodGet, "/installation/repositories?per_page=1", token.Token, nil, &repos, http.StatusOK); err != nil {
		return err
	}
	if repos.Total < 1 {
		return errors.New("install the GitHub App on at least one repository")
	}
	return nil
}

func updateConnection(ctx context.Context, c CloudFormation, stack *cfntypes.Stack, appID, installationID int64, out io.Writer) error {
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
		return fmt.Errorf("update GitHub connection parameters: %w", err)
	}
	last := ""
	for {
		current, loadErr := c.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: stack.StackName})
		if loadErr != nil || len(current.Stacks) != 1 {
			return errors.New("GitHub connection stack update could not be inspected")
		}
		status := string(current.Stacks[0].StackStatus)
		if status != last {
			fmt.Fprintln(out, "MultiAgentReviewer", status)
			last = status
		}
		switch current.Stacks[0].StackStatus {
		case cfntypes.StackStatusUpdateComplete:
			return nil
		case cfntypes.StackStatusUpdateInProgress, cfntypes.StackStatusUpdateCompleteCleanupInProgress, cfntypes.StackStatusUpdateRollbackInProgress, cfntypes.StackStatusUpdateRollbackCompleteCleanupInProgress:
		case cfntypes.StackStatusUpdateRollbackComplete:
			return errors.New("GitHub connection stack update rolled back; inspect CloudFormation events, correct the cause, and rerun this command to resume")
		default:
			return fmt.Errorf("GitHub connection stack update ended in %s", status)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("local wait interrupted; AWS update continues: %w", ctx.Err())
		case <-time.After(5 * time.Second):
		}
	}
}

func verifyConnection(ctx context.Context, c CloudFormation, appID, installationID int64) error {
	out, err := c.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String("MultiAgentReviewer")})
	if err != nil || len(out.Stacks) != 1 {
		return errors.New("updated GitHub connection could not be verified")
	}
	values := map[string]string{}
	for _, p := range out.Stacks[0].Parameters {
		values[aws.ToString(p.ParameterKey)] = aws.ToString(p.ParameterValue)
	}
	if values["GitHubAppId"] != strconv.FormatInt(appID, 10) || values["GitHubInstallationId"] != strconv.FormatInt(installationID, 10) {
		return errors.New("updated GitHub connection parameters do not match")
	}
	return nil
}
