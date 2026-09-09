package githubonboarding

import (
	"context"
	"errors"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"net/http"
	"strings"
	"time"
)

func InstallationCheck(p Parameters, appID, installationID int64) func(context.Context) (management.InstallationStatus, error) {
	return func(ctx context.Context) (management.InstallationStatus, error) {
		if appID <= 0 || installationID <= 0 {
			return management.InstallationStatus{}, errors.New("Finish GitHub App setup with mar github connect")
		}
		out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String("/multi-agent-reviewer/github-app/private-key"), WithDecryption: aws.Bool(true)})
		if err != nil || out == nil || out.Parameter == nil {
			return management.InstallationStatus{}, errors.New("GitHub App credentials are unavailable; reconnect the App")
		}
		return (Client{}).CheckInstallation(ctx, appID, installationID, aws.ToString(out.Parameter.Value))
	}
}

// CheckInstallation verifies current access using a metadata-only installation
// token. It never starts a review or returns credentials.
func (c Client) CheckInstallation(ctx context.Context, appID, installationID int64, key string) (management.InstallationStatus, error) {
	var status management.InstallationStatus
	if appID <= 0 || installationID <= 0 {
		return status, errors.New("GitHub App setup is incomplete")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	a := appAPI{HTTP: c.HTTP, BaseURL: c.APIURL, AppID: appID, Key: key}
	jwt, err := a.jwt()
	if err != nil {
		return status, errors.New("GitHub App credentials could not be verified")
	}
	var current struct {
		installation
		AppID       int64   `json:"app_id"`
		SuspendedAt *string `json:"suspended_at"`
	}
	if err = a.request(ctx, "GET", fmt.Sprintf("/app/installations/%d", installationID), jwt, nil, &current, http.StatusOK); err != nil {
		return status, err
	}
	if current.ID != installationID || current.AppID != appID || current.SuspendedAt != nil {
		return status, errors.New("GitHub App installation is unavailable or suspended")
	}
	if err = validateInstallation(current.installation); err != nil {
		return status, err
	}
	var token struct {
		Token string `json:"token"`
	}
	if err = a.request(ctx, "POST", fmt.Sprintf("/app/installations/%d/access_tokens", installationID), jwt, strings.NewReader(`{"permissions":{"metadata":"read"}}`), &token, http.StatusCreated); err != nil {
		return status, err
	}
	if token.Token == "" {
		return status, errors.New("GitHub returned no repository access")
	}
	const maxRepositoryPages = 10
	for pageNumber := 1; ; pageNumber++ {
		var repos struct {
			Total        int                     `json:"total_count"`
			Repositories []management.Repository `json:"repositories"`
		}
		if err = a.request(ctx, "GET", fmt.Sprintf("/installation/repositories?per_page=100&page=%d", pageNumber), token.Token, nil, &repos, http.StatusOK); err != nil {
			if len(status.Repositories) > 0 && ctx.Err() != nil {
				status.Incomplete = true
				break
			}
			return status, err
		}
		for _, repo := range repos.Repositories {
			parts := strings.Split(repo.Name, "/")
			if repo.ID <= 0 || len(parts) != 2 || !validOwner(parts[0]) || parts[1] == "" || strings.ContainsAny(parts[1], "?#\\ ") {
				return status, errors.New("GitHub returned invalid repository metadata")
			}
		}
		status.Repositories = append(status.Repositories, repos.Repositories...)
		status.Total = repos.Total
		if len(status.Repositories) >= repos.Total {
			break
		}
		if len(repos.Repositories) == 0 {
			return status, errors.New("GitHub repository list changed; refresh and retry")
		}
		if pageNumber >= maxRepositoryPages {
			status.Incomplete = true
			break
		}
	}
	status.SettingsURL = fmt.Sprintf("https://github.com/settings/installations/%d", installationID)
	if current.Account.Type == "Organization" && validOwner(current.Account.Login) {
		status.SettingsURL = fmt.Sprintf("https://github.com/organizations/%s/settings/installations/%d", current.Account.Login, installationID)
	}
	return status, nil
}
