package install

import (
	"context"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"slices"
	"strings"
)

// CopyPinnedImage is called only by the lifecycle's committed apply phase. It
// copies one qualified image and performs no stack/template/admission mutation.
func CopyPinnedImage(ctx context.Context, cfg aws.Config, b Bundle, target, repository string) error {
	if !slices.Contains(Targets, target) || !strings.HasPrefix(repository, fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com/", strings.Split(repository, ".")[0], cfg.Region)) {
		return fail("image_copy_binding", "release image/destination binding is invalid", nil)
	}
	source, e := publicECRAuthenticator(ctx, cfg)
	if e != nil {
		return e
	}
	image, e := readImage(ctx, b.Images[target], source)
	if e != nil {
		return e
	}
	token, e := ecr.NewFromConfig(cfg).GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if e != nil {
		return e
	}
	destination, e := ecrAuthenticator(token)
	if e != nil {
		return e
	}
	return copyImage(ctx, image, repository+":"+b.Version+"-"+target, destination)
}
