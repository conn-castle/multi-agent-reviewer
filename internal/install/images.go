package install

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// registryTransport carries every registry call. Install's destination is the
// fixed <account>.dkr.ecr.<region>.amazonaws.com host, so tests substitute a
// transport that routes it to a local registry.
var registryTransport http.RoundTripper = remote.DefaultTransport

func readImage(ctx context.Context, source string, auth authn.Authenticator) (v1.Image, error) {
	ref, err := name.NewDigest(source, name.StrictValidation)
	if err != nil {
		return nil, fail("image_reference_invalid", "invalid release image reference", nil)
	}
	img, err := remote.Image(ref, remote.WithContext(ctx), remote.WithAuth(auth), remote.WithTransport(registryTransport))
	if err != nil {
		return nil, registryError("image_read_failed", "source", "read_image", "read release image", err)
	}
	media, err := img.MediaType()
	if err != nil {
		return nil, registryError("image_read_failed", "source", "read_manifest", "read release manifest", err)
	}
	if media != types.DockerManifestSchema2 {
		return nil, fail("image_platform", "release image must be a Docker schema2 single-platform manifest", nil)
	}
	digest, err := img.Digest()
	if err != nil || digest.String() != ref.DigestStr() {
		return nil, fail("image_platform", "release image digest does not match; a single-platform image is required", err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, registryError("image_read_failed", "source", "read_config", "read image configuration", err)
	}
	if cfg.OS != "linux" || cfg.Architecture != "amd64" {
		return nil, fail("image_platform", "release image must be linux/amd64", nil)
	}
	return img, nil
}

func copyImage(ctx context.Context, img v1.Image, destination string, auth authn.Authenticator) error {
	return copyImageGuarded(ctx, img, destination, auth, nil)
}

// imageFenceError identifies a publication refusal before the manifest request
// reaches the registry. Its cause remains available without another store read.
type imageFenceError struct{ cause error }

func (e *imageFenceError) Error() string { return "image publication ownership check failed" }
func (e *imageFenceError) Unwrap() error { return e.cause }

type fencedRegistryTransport struct {
	base  http.RoundTripper
	fence func() error
}

func (t fencedRegistryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.fence != nil && r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/") {
		if err := t.fence(); err != nil {
			return nil, &imageFenceError{cause: err}
		}
	}
	return t.base.RoundTrip(r)
}
func copyImageGuarded(ctx context.Context, img v1.Image, destination string, auth authn.Authenticator, fence func() error) error {
	ref, err := name.NewTag(destination, name.StrictValidation)
	if err != nil {
		return fail("image_reference_invalid", "invalid destination image reference", nil)
	}
	want, err := img.Digest()
	if err != nil {
		return fail("image_digest_unavailable", "cannot calculate source image digest", err)
	}
	opts := []remote.Option{remote.WithContext(ctx), remote.WithAuth(auth), remote.WithTransport(fencedRegistryTransport{base: registryTransport, fence: fence})}
	existing, err := remote.Head(ref, opts...)
	if err == nil {
		if existing.Digest != want {
			return fail("ecr_tag_conflict", "destination tag already contains a different image; refusing to overwrite it", nil)
		}
		return nil
	}
	var re *transport.Error
	if !errors.As(err, &re) || re.StatusCode != http.StatusNotFound {
		return registryError("image_copy_failed", "destination", "inspect_destination", "inspect destination image", err)
	}
	if err = remote.Write(ref, img, opts...); err != nil {
		return registryError("image_copy_failed", "destination", "copy_image", "copy image to ECR", err)
	}
	actual, err := remote.Head(ref, opts...)
	if err != nil {
		return registryError("image_copy_failed", "destination", "verify_copy", "verify copied image", err)
	}
	if actual.Digest != want {
		return fail("image_copy_mismatch", "copied image digest does not match release", nil)
	}
	return nil
}

// Registry errors can contain signed URLs or untrusted response bodies. Surface
// operation/status, never those bodies or either registry's credentials.
// registry is the side that failed ("source" release registry or
// "destination" ECR) and operation the stable registry call; label names the
// call in the message.
func registryError(reason, registry, operation, label string, err error) error {
	e := &Error{Registry: registry, RegistryOperation: operation, Cause: err}
	var re *transport.Error
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		e.Reason, e.Message = "local_wait_interrupted", label+": interrupted"
	case errors.As(err, &re):
		e.Reason, e.Message, e.HTTPStatus = reason, fmt.Sprintf("%s: registry HTTP %d; check package access and credentials", label, re.StatusCode), re.StatusCode
	default:
		e.Reason, e.Message = reason, label+": registry transport failed; check network connectivity and registry availability"
	}
	return e
}
