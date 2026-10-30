package lifecycle

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	secretTypes "github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmTypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

type preservationConfig struct {
	parameter, secret string
	removed           bool
}

func (p *preservationConfig) GetParameterHistory(context.Context, *ssm.GetParameterHistoryInput, ...func(*ssm.Options)) (*ssm.GetParameterHistoryOutput, error) {
	return &ssm.GetParameterHistoryOutput{Parameters: []ssmTypes.ParameterHistory{{Name: aws.String("settings"), Version: 1, Value: aws.String(p.parameter)}}}, nil
}
func (p *preservationConfig) ListSecretVersionIds(context.Context, *secretsmanager.ListSecretVersionIdsInput, ...func(*secretsmanager.Options)) (*secretsmanager.ListSecretVersionIdsOutput, error) {
	out := &secretsmanager.ListSecretVersionIdsOutput{}
	if !p.removed {
		out.Versions = []secretTypes.SecretVersionsListEntry{{VersionId: aws.String("original-version"), VersionStages: []string{"AWSCURRENT"}}}
	}
	return out, nil
}
func (p *preservationConfig) GetSecretValue(context.Context, *secretsmanager.GetSecretValueInput, ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	return &secretsmanager.GetSecretValueOutput{VersionId: aws.String("original-version"), SecretString: aws.String(p.secret)}, nil
}
func TestRepeatedConfigurationChecksDetectOriginalSettingsAndCredentialChanges(t *testing.T) {
	for _, change := range []string{"settings", "credential", "version-removal"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			api := &preservationConfig{parameter: "original-setting", secret: "synthetic-only-credential"}
			cache := memoryRecovery()
			operation := strings.Repeat("e", 64)
			check := func() error {
				_, e := CopyConfiguration(ctx, api, api, cache, operation, []string{"settings"}, []string{"secret"})
				return e
			}
			if e := check(); e != nil {
				t.Fatal(e)
			}
			for retry := 0; retry < 3; retry++ {
				if e := check(); e != nil {
					t.Fatalf("unchanged configuration retry: %v", e)
				}
			}
			switch change {
			case "settings":
				api.parameter = "changed"
			case "credential":
				api.secret = "changed-synthetic-credential"
			case "version-removal":
				api.removed = true
			}
			if e := check(); e == nil {
				t.Fatal("original configuration/credential changed without blocking")
			}
		})
	}
}
