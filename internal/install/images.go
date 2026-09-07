package install

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

func releaseAuth(username, token string) (authn.Authenticator, error) {
	if (username == "") != (token == "") {
		return nil, fmt.Errorf("set both MAR_RELEASE_USERNAME and MAR_RELEASE_TOKEN for private images")
	}
	if token == "" {
		return authn.Anonymous, nil
	}
	return authn.FromConfig(authn.AuthConfig{Username: username, Password: token}), nil
}

func readImage(ctx context.Context, source string, auth authn.Authenticator) (v1.Image, error) {
	ref, err := name.NewDigest(source, name.StrictValidation)
	if err != nil {
		return nil, fmt.Errorf("invalid release image reference")
	}
	img, err := remote.Image(ref, remote.WithContext(ctx), remote.WithAuth(auth))
	if err != nil {
		return nil, registryError("read release image", err)
	}
	digest, err := img.Digest()
	if err != nil || digest.String() != ref.DigestStr() {
		return nil, fmt.Errorf("release image digest does not match; a single-platform image is required")
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return nil, registryError("read image configuration", err)
	}
	if cfg.OS != "linux" || cfg.Architecture != "amd64" {
		return nil, fmt.Errorf("release image must be linux/amd64")
	}
	return img, nil
}

func copyImage(ctx context.Context, img v1.Image, destination string, auth authn.Authenticator) error {
	ref, err := name.NewTag(destination, name.StrictValidation)
	if err != nil {
		return fmt.Errorf("invalid destination image reference")
	}
	want, err := img.Digest()
	if err != nil {
		return fmt.Errorf("cannot calculate source image digest")
	}
	opts := []remote.Option{remote.WithContext(ctx), remote.WithAuth(auth)}
	existing, err := remote.Head(ref, opts...)
	if err == nil {
		if existing.Digest != want {
			return fmt.Errorf("destination tag already contains a different image; refusing to overwrite it")
		}
		return nil
	}
	var re *transport.Error
	if !errors.As(err, &re) || re.StatusCode != http.StatusNotFound {
		return registryError("inspect destination image", err)
	}
	if err = remote.Write(ref, img, opts...); err != nil {
		return registryError("copy image to ECR", err)
	}
	actual, err := remote.Head(ref, opts...)
	if err != nil {
		return registryError("verify copied image", err)
	}
	if actual.Digest != want {
		return fmt.Errorf("copied image digest does not match release")
	}
	return nil
}

// Registry errors can contain signed URLs or untrusted response bodies. Surface
// operation/status, never those bodies or either registry's credentials.
func registryError(operation string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", operation, err)
	}
	var re *transport.Error
	if errors.As(err, &re) {
		return fmt.Errorf("%s: registry HTTP %d; check package access and credentials", operation, re.StatusCode)
	}
	return fmt.Errorf("%s: registry transport failed; check network connectivity and registry availability", operation)
}
