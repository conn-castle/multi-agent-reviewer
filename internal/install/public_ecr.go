package install

import (
	"context"
	"encoding/base64"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecrpublic"
	"github.com/google/go-containerregistry/pkg/authn"
)

// ECR Public's authorization API exists in us-east-1 regardless of destination.
// Use the customer's configured credential chain; anonymous fallback is forbidden.
func publicECRAuthenticator(ctx context.Context, cfg aws.Config) (authn.Authenticator, error) {
	result, err := ecrpublic.NewFromConfig(cfg, func(o *ecrpublic.Options) { o.Region = "us-east-1" }).GetAuthorizationToken(ctx, &ecrpublic.GetAuthorizationTokenInput{})
	if err != nil {
		return nil, awsFailure(ctx, "public_ecr_authorization_failed", "authorize ECR Public in us-east-1; allow ecr-public:GetAuthorizationToken and sts:GetServiceBearerToken for your AWS credentials", "ECR Public", "GetAuthorizationToken", "registry", err)
	}
	if result == nil || result.AuthorizationData == nil {
		return nil, fail("public_ecr_authorization_failed", "ECR Public returned no authorization token", nil)
	}
	raw, err := base64.StdEncoding.DecodeString(aws.ToString(result.AuthorizationData.AuthorizationToken))
	user, token, ok := strings.Cut(string(raw), ":")
	if err != nil || !ok || user != "AWS" || token == "" {
		return nil, fail("public_ecr_authorization_failed", "ECR Public returned an invalid authorization token", nil)
	}
	return authn.FromConfig(authn.AuthConfig{Username: user, Password: token}), nil
}
