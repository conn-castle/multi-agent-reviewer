package nativebuild

// Internal worker modes, intentionally outside the public MAR CLI. Release
// packaging executes the exact Linux worker subsequently distributed to AWS.
import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ecrpublic"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/lambdacode"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/daemon"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/moby/moby/client"
)

type NativePins struct {
	WorkerSHA      string                          `json:"worker_sha256"`
	NativeTools    install.NativeRecipe            `json:"native_tools"`
	NativeRecipe   string                          `json:"native_recipe"`
	PreparedImages map[string]string               `json:"prepared_images"`
	Images         map[string]string               `json:"images"`
	LambdaCode     map[string]install.CodeIdentity `json:"lambda_code"`
}

type ImageIdentity struct {
	Manifest string   `json:"manifest"`
	Config   string   `json:"config"`
	Layers   []string `json:"layers"`
	LocalID  string   `json:"local_id,omitempty"`
}

var (
	publicAliasPattern                   = regexp.MustCompile(`^[a-z][a-z0-9]+([._-][a-z0-9]+)*$`)
	digestPattern                        = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	registryTransport  http.RoundTripper = remote.DefaultTransport
)

func fail(reason, message string, cause error) error {
	return &install.Error{Reason: reason, Message: message, Cause: cause}
}

func awsFailure(ctx context.Context, reason, message, service, operation, target string, err error) error {
	cause := artifacts.ServiceFailure(ctx, service, operation, target, err)
	d, _ := artifacts.ServiceDetails(cause)
	return &install.Error{Reason: reason, Message: fmt.Sprintf("%s (%s)", message, d.Code), Cause: cause}
}

func publicImageAlias(source, target string) (string, bool) {
	ref, err := name.NewDigest(source, name.StrictValidation)
	if err != nil || source != ref.Name() || !digestPattern.MatchString(ref.DigestStr()) {
		return "", false
	}
	parts := strings.Split(source, "/")
	if len(parts) != 4 || parts[0] != "public.ecr.aws" || parts[2] != "mar" || parts[3] != target+"@"+ref.DigestStr() {
		return "", false
	}
	if len(parts[1]) < 2 || len(parts[1]) > 50 || !publicAliasPattern.MatchString(parts[1]) {
		return "", false
	}
	return parts[1], true
}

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

func registryError(reason, registry, operation, label string, err error) error {
	e := &install.Error{Registry: registry, RegistryOperation: operation, Cause: err}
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

func imageIdentity(img v1.Image) (ImageIdentity, error) {
	var r ImageIdentity
	d, err := img.Digest()
	if err != nil {
		return r, err
	}
	r.Manifest = d.String()
	c, err := img.ConfigName()
	if err != nil {
		return r, err
	}
	r.Config = c.String()
	ls, err := img.Layers()
	if err != nil {
		return r, err
	}
	for _, l := range ls {
		d, err := l.Digest()
		if err != nil {
			return r, err
		}
		r.Layers = append(r.Layers, d.String())
	}
	return r, nil
}

func RunNativeEngineering(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("internal native mode is required")
	}
	flags := flag.NewFlagSet("internal-native", flag.ContinueOnError)
	images := flags.String("images", "", "published public bases")
	out := flags.String("out", "", "new result JSON")
	base := flags.String("base", "", "exact local base reference")
	target := flags.String("target", "", "provider")
	tag := flags.String("tag", "", "owned local output tag")
	destination := flags.String("destination", "", "publication destination")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *out == "" || flags.NArg() != 0 {
		return errors.New("internal native mode requires --out")
	}
	var result any
	switch args[0] {
	case "pins":
		raw, err := os.ReadFile(*images)
		if err != nil {
			return err
		}
		var bases map[string]string
		if json.Unmarshal(raw, &bases) != nil || len(bases) != len(install.Targets) {
			return fmt.Errorf("expected %d published base pins", len(install.Targets))
		}
		workerPath, err := os.Executable()
		if err != nil {
			return err
		}
		worker, err := os.Open(workerPath)
		if err != nil {
			return err
		}
		hash := sha256.New()
		_, err = io.Copy(hash, worker)
		worker.Close()
		if err != nil {
			return err
		}
		recipe := install.EmbeddedNativeRecipe()
		pins := NativePins{WorkerSHA: hex.EncodeToString(hash.Sum(nil)), NativeTools: recipe, NativeRecipe: recipe.ID(), Images: bases, PreparedImages: map[string]string{}, LambdaCode: map[string]install.CodeIdentity{}}
		alias := ""
		for _, p := range install.Targets {
			a, ok := publicImageAlias(bases[p], p)
			if !ok || alias != "" && alias != a {
				return errors.New("expected canonical published base pins")
			}
			alias = a
		}
		accessKey, secretKey, sessionToken := os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY"), os.Getenv("AWS_SESSION_TOKEN")
		if strings.TrimSpace(accessKey) == "" || strings.TrimSpace(secretKey) == "" || strings.TrimSpace(sessionToken) == "" {
			return fail("aws_reader_session_required", "export nonblank AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and AWS_SESSION_TOKEN for an already-assumed ECR Public reader session", ctx.Err())
		}
		cfg, err := awsbody.LoadConfig(ctx, config.WithRegion("us-east-1"),
			config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, sessionToken)),
			config.WithSharedConfigFiles([]string{}), config.WithSharedCredentialsFiles([]string{}))
		if err != nil {
			return fail("aws_config_unavailable", "load AWS credentials for ECR Public native-pin reads", err)
		}
		sourceAuth, err := publicECRAuthenticator(ctx, cfg)
		if err != nil {
			return err
		}
		for _, p := range install.NativeTargets {
			img, err := readImage(ctx, bases[p], sourceAuth)
			if err != nil {
				return err
			}
			if err = install.ScanPublicBase(ctx, img); err != nil {
				return err
			}
			image, cleanup, err := install.AssembleNative(ctx, img, recipe, p, nil)
			if err != nil {
				return err
			}
			d, err := image.Digest()
			cleanup()
			if err != nil {
				return err
			}
			pins.PreparedImages[p] = d.String()
		}
		for name, raw := range lambdacode.Archives() {
			pins.LambdaCode[name] = install.IdentifyCode(raw)
		}
		if len(pins.LambdaCode) != len(install.LambdaPackages) {
			return errors.New("this worker was built without the Lambda packages; run cmd/package-lambdas before building it")
		}
		result = pins
	case "prepare-local":
		var err error
		result, err = PrepareLocalNative(ctx, *base, *target, *tag)
		if err != nil {
			return err
		}
	case "scan-base", "publish-base":
		ref, err := name.ParseReference(*base)
		if err != nil {
			return err
		}
		exports, err := os.MkdirTemp("", "mar-native-export-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(exports)
		img, err := readDaemonImage(ctx, ref, exports)
		if err != nil {
			return err
		}
		if err = install.ScanPublicBase(ctx, img); err != nil {
			return err
		}

		identity, err := imageIdentity(img)
		if err != nil {
			return err
		}
		result = identity
		if args[0] == "publish-base" {
			dest, err := name.NewTag(*destination, name.StrictValidation)
			if err != nil {
				return err
			}
			if err = publishPublicBase(ctx, dest, img, identity.Manifest); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported internal native mode %q", args[0])
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(raw, '\n'))
	ce := f.Close()
	if err == nil {
		err = ce
	}
	return err
}

func publishPublicBase(ctx context.Context, dest name.Tag, img v1.Image, manifest string) error {
	if err := remote.Write(dest, img, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain)); err != nil {
		return err
	}
	// A successful write can precede manifest HEAD visibility. Bound confirmation
	// separately from the upload, retrying only missing manifest responses.
	// The library's retry backoff sleeps cannot be interrupted by the context.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	for {
		got, err := remote.Head(dest, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
		if err == nil {
			if got.Digest.String() != manifest {
				return errors.New("published base manifest transport mismatch")
			}
			return nil
		}
		var registryErr *transport.Error
		if !errors.As(err, &registryErr) || registryErr.StatusCode != http.StatusNotFound ||
			registryErr.Request == nil || registryErr.Request.Method != http.MethodHead {
			return err
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("confirm published base %s: %w (last readback: %v)", dest, ctx.Err(), err)
		case <-timer.C:
		}
	}
}

// Newer Docker image stores may report a manifest/index as inspect.ID. Parse
// exported raw config bytes instead of treating that backend ID as a config hash
// or reconstructing history/timestamps from Docker inspect.
type canonicalDaemonImage struct{ v1.Image }

func (i canonicalDaemonImage) ConfigFile() (*v1.ConfigFile, error) {
	raw, err := i.RawConfigFile()
	if err != nil {
		return nil, err
	}
	var cfg v1.ConfigFile
	err = json.Unmarshal(raw, &cfg)
	return &cfg, err
}

func (i canonicalDaemonImage) ConfigName() (v1.Hash, error) {
	raw, err := i.RawConfigFile()
	if err != nil {
		return v1.Hash{}, err
	}
	hash := sha256.Sum256(raw)
	return v1.NewHash("sha256:" + hex.EncodeToString(hash[:]))
}

// readDaemonImage exports ref once into dir, which the caller removes. Reading
// an unbuffered daemon image repeats the whole export for every manifest,
// config and layer access: minutes per image on overlay2 CI runners.
func readDaemonImage(ctx context.Context, ref name.Reference, dir string) (v1.Image, error) {
	docker, err := client.New(client.FromEnv)
	if err != nil {
		return nil, err
	}
	defer docker.Close()
	saved, err := docker.ImageSave(ctx, []string{ref.Name()})
	if err != nil {
		return nil, err
	}
	defer saved.Close()
	f, err := os.CreateTemp(dir, "image-*.tar")
	if err != nil {
		return nil, err
	}
	_, err = io.Copy(f, saved)
	if ce := f.Close(); err == nil {
		err = ce
	}
	if err != nil {
		return nil, err
	}
	file := f.Name()
	img, err := tarball.Image(func() (io.ReadCloser, error) { return os.Open(file) }, nil)
	if err != nil {
		return nil, err
	}
	return canonicalDaemonImage{Image: img}, nil
}

// PrepareLocalNative is the shared local adapter for qualification. It
// downloads no credentials and runs no CLI.
func PrepareLocalNative(ctx context.Context, base, provider, tag string) (ImageIdentity, error) {
	ref, err := name.ParseReference(base)
	if err != nil {
		return ImageIdentity{}, err
	}
	destination, err := name.NewTag(tag)
	if err != nil {
		return ImageIdentity{}, err
	}
	if ref.Name() == destination.Name() {
		return ImageIdentity{}, errors.New("local native preparation requires distinct base and runtime references")
	}
	exports, err := os.MkdirTemp("", "mar-native-export-")
	if err != nil {
		return ImageIdentity{}, err
	}
	defer os.RemoveAll(exports)
	img, err := readDaemonImage(ctx, ref, exports)
	if err != nil {
		return ImageIdentity{}, err
	}
	if err = install.ScanPublicBase(ctx, img); err != nil {
		return ImageIdentity{}, err
	}
	img, cleanup, err := install.AssembleNative(ctx, img, install.EmbeddedNativeRecipe(), provider, nil)
	if err != nil {
		return ImageIdentity{}, err
	}
	defer cleanup()
	identity, err := imageIdentity(img)
	if err != nil {
		return ImageIdentity{}, err
	}
	before, err := img.ConfigFile()
	if err != nil {
		return ImageIdentity{}, err
	}
	if _, err = daemon.Write(destination, img, daemon.WithContext(ctx)); err != nil {
		return ImageIdentity{}, err
	}
	// Nothing reads the base export or assembled layers after the load: release
	// their disk before exporting the runtime, since preparations run
	// concurrently on one disk.
	cleanup()
	if err = os.RemoveAll(exports); err != nil {
		return ImageIdentity{}, err
	}
	runtimeExports, err := os.MkdirTemp("", "mar-native-export-")
	if err != nil {
		return ImageIdentity{}, err
	}
	defer os.RemoveAll(runtimeExports)
	// Compare raw config and uncompressed layer identity separately from the
	// daemon backend's local ID and the prepared registry manifest digest.
	docker, err := client.New(client.FromEnv)
	if err != nil {
		return ImageIdentity{}, err
	}
	defer docker.Close()
	inspected, err := docker.ImageInspect(ctx, destination.String())
	if err != nil {
		return ImageIdentity{}, err
	}
	localID, err := v1.NewHash(inspected.ID)
	if err != nil {
		return ImageIdentity{}, err
	}
	identity.LocalID = localID.String()
	loaded, err := readDaemonImage(ctx, destination, runtimeExports)
	if err != nil {
		return ImageIdentity{}, err
	}
	rawConfig, err := loaded.RawConfigFile()
	if err != nil {
		return ImageIdentity{}, err
	}
	configHash := sha256.Sum256(rawConfig)
	if "sha256:"+hex.EncodeToString(configHash[:]) != identity.Config {
		return ImageIdentity{}, errors.New("local runtime config transport mismatch")
	}
	after, err := loaded.ConfigFile()
	if err != nil {
		return ImageIdentity{}, err
	}
	a, _ := json.Marshal(before.RootFS)
	b, _ := json.Marshal(after.RootFS)
	if string(a) != string(b) {
		return ImageIdentity{}, errors.New("local runtime layer transport mismatch")
	}
	return identity, nil
}
