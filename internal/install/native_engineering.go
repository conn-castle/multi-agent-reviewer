package install

// Internal worker modes, intentionally outside the public MAR CLI. Release
// packaging executes the exact Linux worker subsequently distributed to AWS.
import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/daemon"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/moby/moby/client"
)

type NativePins struct {
	WorkerSHA      string            `json:"worker_sha256"`
	NativeTools    NativeRecipe      `json:"native_tools"`
	NativeRecipe   string            `json:"native_recipe"`
	PreparedImages map[string]string `json:"prepared_images"`
	Images         map[string]string `json:"images"`
}
type ImageIdentity struct {
	Manifest string   `json:"manifest"`
	Config   string   `json:"config"`
	Layers   []string `json:"layers"`
	LocalID  string   `json:"local_id,omitempty"`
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

// ScanPublicBase reads EVERY lower layer, so a later deletion/whiteout cannot
// hide a payload. Known pinned hashes catch matching raw binaries outside
// reserved paths. Non-directory entries under reserved provider/archive path
// components fail closed regardless of mode or version. Empty directory entries
// alone contain no payload.
func ScanPublicBase(ctx context.Context, img v1.Image) error {
	ls, err := img.Layers()
	if err != nil {
		return err
	}
	hashes := map[string]bool{}
	for _, t := range EmbeddedNativeRecipe().Providers {
		hashes[t.SHA256] = true
		if t.PayloadSHA256 != "" {
			hashes[t.PayloadSHA256] = true
		}
	}
	forbidden := map[string]bool{"codex": true, "claude": true, "agy": true, "antigravity": true, "grok": true, "muse": true, "codex.tgz": true, "agy.tgz": true}
	for _, l := range ls {
		rc, err := l.Uncompressed()
		if err != nil {
			return err
		}
		tr := tar.NewReader(rc)
		for {
			if err = ctx.Err(); err != nil {
				rc.Close()
				return err
			}
			h, e := tr.Next()
			if e == io.EOF {
				break
			}
			if e != nil {
				rc.Close()
				return e
			}
			if h.Typeflag != tar.TypeDir {
				n := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
				reserved := strings.HasPrefix(n, "opt/providers/")
				for _, part := range strings.Split(n, "/") {
					reserved = reserved || forbidden[part]
				}
				if reserved {
					rc.Close()
					return errors.New("public base contains a native provider payload path")
				}
			}
			if h.Typeflag == tar.TypeReg {
				hash := sha256.New()
				if _, e = io.Copy(hash, tr); e != nil {
					rc.Close()
					return e
				}
				if hashes[hex.EncodeToString(hash.Sum(nil))] {
					rc.Close()
					return errors.New("public base contains native provider payload bytes")
				}
			}
		}
		rc.Close()
	}
	return nil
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
		if json.Unmarshal(raw, &bases) != nil || len(bases) != len(Targets) {
			return errors.New("expected nine published base pins")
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
		recipe := EmbeddedNativeRecipe()
		pins := NativePins{WorkerSHA: hex.EncodeToString(hash.Sum(nil)), NativeTools: recipe, NativeRecipe: recipe.ID(), Images: bases, PreparedImages: map[string]string{}}
		alias := ""
		for _, p := range Targets {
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
		for _, p := range NativeTargets {
			img, err := readImage(ctx, bases[p], sourceAuth)
			if err != nil {
				return err
			}
			if err = ScanPublicBase(ctx, img); err != nil {
				return err
			}
			image, cleanup, err := AssembleNative(ctx, img, recipe, p, nil)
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
		if err = ScanPublicBase(ctx, img); err != nil {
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

// PrepareLocalNative is the shared local adapter for qualification and the
// existing demo/review drivers. It downloads no credentials and runs no CLI.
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
	if err = ScanPublicBase(ctx, img); err != nil {
		return ImageIdentity{}, err
	}
	img, cleanup, err := AssembleNative(ctx, img, EmbeddedNativeRecipe(), provider, nil)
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
