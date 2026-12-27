package install

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// inspectPrepared is deliberately called before any public/vendor access.
func inspectPrepared(ctx context.Context, destination, want string, auth authn.Authenticator) (bool, error) {
	ref, err := name.NewTag(destination, name.StrictValidation)
	if err != nil {
		return false, fail("image_reference_invalid", "invalid private image reference", nil)
	}
	actual, err := remote.Head(ref, remote.WithContext(ctx), remote.WithAuth(auth), remote.WithTransport(registryTransport))
	if err == nil {
		if actual.Digest.String() != want {
			return false, fail("ecr_tag_conflict", "destination tag already contains a different image; refusing to overwrite it", nil)
		}
		return true, nil
	}
	var re *transport.Error
	if errors.As(err, &re) && re.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return false, registryError("image_copy_failed", "destination", "inspect_destination", "inspect prepared image", err)
}

// prepareImage does no provider execution and checks the expected digest before
// any write.
func prepareImage(ctx context.Context, b Bundle, target, repository string, source func() (authn.Authenticator, error), destination authn.Authenticator, progress func(string) error) error {
	if !slices.Contains(Targets, target) || !digestPattern.MatchString(b.DeploymentDigest(target)) {
		return fail("image_reference_invalid", "invalid prepared image target/pin", nil)
	}
	tag := repository + ":" + b.Version + "-" + target
	ready, err := inspectPrepared(ctx, tag, b.DeploymentDigest(target), destination)
	if err != nil || ready {
		return err
	}
	if slices.Contains(NativeTargets, target) && (b.NativeRecipe != EmbeddedNativeRecipe().ID() || b.NativeTools.ID() != b.NativeRecipe) {
		return fail("native_recipe_mismatch", "the review tools listed in the MAR worker image do not match this release", nil)
	}
	auth, err := source()
	if err != nil {
		return err
	}
	base, err := readImage(ctx, b.Images[target], auth)
	if err != nil {
		return err
	}
	image := base
	cleanup := func() {}
	defer func() { cleanup() }()
	if slices.Contains(NativeTargets, target) {
		image, cleanup, err = AssembleNative(ctx, base, b.NativeTools, target, progress)
		if err != nil {
			return fail("native_tool_preparation_failed", "Couldn’t prepare review tools. Your setup progress is saved.", err)
		}
	}
	return writePreparedImage(ctx, image, b.DeploymentDigest(target), tag, destination)
}
func writePreparedImage(ctx context.Context, image v1.Image, want, tag string, destination authn.Authenticator) error {
	digest, err := image.Digest()
	if err != nil {
		return err
	}
	if digest.String() != want {
		return fail("native_runtime_mismatch", "the prepared review tools do not match this MAR release", nil)
	}
	if err = copyImage(ctx, image, tag, destination); err != nil {
		// The registry may have committed despite a lost response. Its immutable
		// pin is authoritative, including on process restart.
		ready, check := inspectPrepared(ctx, tag, want, destination)
		if check == nil && ready {
			return nil
		}
		return err
	}
	return nil
}

// prepareTargets prepares every release image in the private repository. First
// installation and updates use this same loop.
func prepareTargets(ctx context.Context, b Bundle, repository string, source func() (authn.Authenticator, error), destination authn.Authenticator, progress func(string) error) error {
	for _, target := range Targets {
		if err := prepareImage(ctx, b, target, repository, source, destination, progress); err != nil {
			return prefixed(target, preparationFailure(err))
		}
	}
	return nil
}

func privateAuth(ctx context.Context, cfg aws.Config, repository string) (authn.Authenticator, error) {
	prefix := fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com/", strings.Split(repository, ".")[0], cfg.Region)
	if !strings.HasPrefix(repository, prefix) || repository == prefix || !accountPattern.MatchString(strings.Split(repository, ".")[0]) {
		return nil, fail("image_copy_binding", "the image destination for this release is invalid", nil)
	}
	token, err := ecr.NewFromConfig(cfg).GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return nil, err
	}
	return ecrAuthenticator(token)
}

// PrepareImages prepares all release images in repository, the installation's
// private ECR repository. Update image preparation runs it in CodeBuild.
func PrepareImages(ctx context.Context, cfg aws.Config, b Bundle, repository string, progress func(string) error) error {
	destination, err := privateAuth(ctx, cfg, repository)
	if err != nil {
		return preparationFailure(err)
	}
	var sourceAuth authn.Authenticator
	return prepareTargets(ctx, b, repository, func() (authn.Authenticator, error) {
		if sourceAuth == nil {
			var e error
			if sourceAuth, e = publicECRAuthenticator(ctx, cfg); e != nil {
				return nil, e
			}
		}
		return sourceAuth, nil
	}, destination, progress)
}

// NativeFailureCode is safe diagnostic metadata; it never contains URLs,
// vendor response text, filesystem paths or environment values.
func NativeFailureCode(err error) string {
	// Preserve authored outer metadata before inspecting underlying transport
	// causes. The generic preparation message deliberately delegates its code.
	for current := err; current != nil; current = errors.Unwrap(current) {
		if native, ok := current.(*NativeDownloadError); ok {
			return native.Code
		}
		if typed, ok := current.(*Error); ok && typed.Reason != "native_tool_preparation_failed" {
			return typed.Reason
		}
	}
	var native *NativeDownloadError
	if errors.As(err, &native) {
		return native.Code
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline_exceeded"
	}
	return "dependency_failed"
}
func preparationFailure(err error) error {
	e := &Error{Reason: "native_tool_preparation_failed", Message: "Couldn’t prepare review tools. Your setup progress is saved.", Cause: err}
	var detail *Error
	if errors.As(err, &detail) {
		e.Registry = detail.Registry
		e.RegistryOperation = detail.RegistryOperation
		e.HTTPStatus = detail.HTTPStatus
	}
	return e
}
