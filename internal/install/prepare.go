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

// ImagePreparationError retains an unsuccessful transfer and its failed
// ownership recheck. Ordinary error inspection follows the transfer; ownership
// remains an explicit safety condition rather than an unrelated joined branch.
type ImagePreparationError struct {
	Transfer  error
	Ownership error
}

func (e *ImagePreparationError) Error() string {
	return "prepared image transfer failed and ownership could not be confirmed"
}
func (e *ImagePreparationError) Unwrap() error { return e.Transfer }
func (e *ImagePreparationError) Is(target error) bool {
	return errors.Is(e.Ownership, target)
}

// Retryable requires recovery of both the transfer and the ownership read.
// Both operations must be retryable under the caller's existing typed classifier.
func (e *ImagePreparationError) Retryable(classify func(error) bool) bool {
	return classify(e.Transfer) && classify(e.Ownership)
}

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
// any write. A live ownership fence is required by lifecycle callers.
func prepareImage(ctx context.Context, b Bundle, target, repository string, source func() (authn.Authenticator, error), destination authn.Authenticator, fence func() error, progress func(string) error) error {
	if !slices.Contains(Targets, target) || !digestPattern.MatchString(b.DeploymentDigest(target)) {
		return fail("image_reference_invalid", "invalid prepared image target/pin", nil)
	}
	if fence != nil {
		if err := fence(); err != nil {
			return err
		}
	}
	tag := repository + ":" + b.Version + "-" + target
	ready, err := inspectPrepared(ctx, tag, b.DeploymentDigest(target), destination)
	if err != nil || ready {
		return err
	}
	if slices.Contains(NativeTargets, target) && (b.NativeRecipe != EmbeddedNativeRecipe().ID() || b.NativeTools.ID() != b.NativeRecipe) {
		return fail("native_recipe_mismatch", "target worker native recipe differs from accepted release", nil)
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
	return writePreparedImage(ctx, image, b.DeploymentDigest(target), tag, destination, fence)
}
func writePreparedImage(ctx context.Context, image v1.Image, want, tag string, destination authn.Authenticator, fence func() error) error {
	digest, err := image.Digest()
	if err != nil {
		return err
	}
	if digest.String() != want {
		return fail("native_runtime_mismatch", "prepared runtime differs from the immutable release pin", nil)
	}
	if fence != nil {
		if err = fence(); err != nil {
			return err
		}
	}
	if err = copyImageGuarded(ctx, image, tag, destination, fence); err != nil {
		var refused *imageFenceError
		if errors.As(err, &refused) {
			return refused.Unwrap()
		}
		if fence != nil {
			if rejected := fence(); rejected != nil {
				// Unknown ownership cannot authorize a HEAD or success, even if
				// the registry may have committed the transfer.
				return &ImagePreparationError{Transfer: err, Ownership: rejected}
			}
		}
		// The registry may have committed despite a lost response. Its immutable pin
		// is authoritative, including on process restart.
		ready, check := inspectPrepared(ctx, tag, want, destination)
		if check == nil && ready {
			return nil
		}
		return err
	}
	return nil
}
func privateAuth(ctx context.Context, cfg aws.Config, repository string) (authn.Authenticator, error) {
	prefix := fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com/", strings.Split(repository, ".")[0], cfg.Region)
	if !strings.HasPrefix(repository, prefix) || repository == prefix || !accountPattern.MatchString(strings.Split(repository, ".")[0]) {
		return nil, fail("image_copy_binding", "release destination binding is invalid", nil)
	}
	token, err := ecr.NewFromConfig(cfg).GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return nil, err
	}
	return ecrAuthenticator(token)
}
func PreparePinnedImage(ctx context.Context, cfg aws.Config, b Bundle, target, repository string, fence func() error, progress func(string) error) error {
	auth, err := privateAuth(ctx, cfg, repository)
	if err != nil {
		return err
	}
	return prepareImage(ctx, b, target, repository, func() (authn.Authenticator, error) { return publicECRAuthenticator(ctx, cfg) }, auth, fence, progress)
}

// VerifyPinnedImage is private-only and is the existing committed image apply
// step. It retains the ApplyStarted boundary without reading external sources.
func VerifyPinnedImage(ctx context.Context, cfg aws.Config, b Bundle, target, repository string) error {
	auth, err := privateAuth(ctx, cfg, repository)
	if err != nil {
		return err
	}
	ready, err := inspectPrepared(ctx, repository+":"+b.Version+"-"+target, b.DeploymentDigest(target), auth)
	if err == nil && !ready {
		return fail("prepared_image_missing", "prepared private runtime is missing", nil)
	}
	return err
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
