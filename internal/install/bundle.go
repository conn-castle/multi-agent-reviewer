package install

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/google/go-containerregistry/pkg/name"
)

//go:embed assets/*
var assets embed.FS

var Targets = slices.Concat([]string{"trusted"}, reviewsettings.Providers, []string{"webhook", "review-status", "management"})
var versionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-[a-zA-Z0-9]+(?:[.-][a-zA-Z0-9]+)*)?$`)
var publicAliasPattern = regexp.MustCompile(`^[a-z][a-z0-9]+([._-][a-z0-9]+)*$`)
var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

type Bundle struct {
	Version             string            `json:"version"`
	Images              map[string]string `json:"images"`
	AssetsTemplate      json.RawMessage   `json:"assets_template"`
	ApplicationTemplate json.RawMessage   `json:"application_template"`
	BootstrapTemplate   json.RawMessage   `json:"bootstrap_template,omitempty"`
}

func Embedded() (Bundle, error) {
	raw, err := assets.ReadFile("assets/release.json")
	if err != nil {
		return Bundle{}, fail("release_not_embedded", "this is a source build, not an installable release; download a packaged mar release", err)
	}
	return DecodeBundle(raw)
}

// DecodeBundle validates release image pins and stack parameter contracts before
// installation can copy images or change CloudFormation stacks.
func DecodeBundle(raw []byte) (Bundle, error) {
	var b Bundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return b, fail("release_invalid", "embedded release is not valid JSON", err)
	}
	if !versionPattern.MatchString(b.Version) || len(b.Images) != len(Targets) {
		return b, fail("release_invalid", fmt.Sprintf("release must have a version and exactly %d images", len(Targets)), nil)
	}
	alias := ""
	for _, target := range Targets {
		source := b.Images[target]
		publicAlias, ok := publicImageAlias(source, target)
		if !ok || (alias != "" && alias != publicAlias) {
			return b, fail("release_invalid", fmt.Sprintf("release image %s must be canonical public.ecr.aws/<alias>/mar/%s@sha256:<digest> with one shared alias; old releases require an operator-reviewed restart/migration", target, target), nil)
		}
		alias = publicAlias
	}
	templates := map[string]json.RawMessage{"assets": b.AssetsTemplate, "application": b.ApplicationTemplate}
	if len(b.BootstrapTemplate) > 0 {
		templates["bootstrap"] = b.BootstrapTemplate
	}
	for label, raw := range templates {
		var t struct{ Resources map[string]json.RawMessage }
		if json.Unmarshal(raw, &t) != nil || len(t.Resources) == 0 {
			return b, fail("release_invalid", fmt.Sprintf("release has no valid %s CloudFormation template", label), nil)
		}
	}
	// Install submits these parameter names; a template that does not declare
	// each one would fail only after images were copied.
	for _, label := range []string{"application", "bootstrap"} {
		if len(templates[label]) == 0 {
			continue
		}
		var application struct{ Parameters map[string]json.RawMessage }
		_ = json.Unmarshal(templates[label], &application)
		for _, key := range applicationParameterKeys() {
			if _, ok := application.Parameters[key]; !ok {
				return b, fail("release_invalid", fmt.Sprintf("release %s template does not declare the %s parameter", label, key), nil)
			}
		}
	}
	return b, nil
}

// publicImageAlias accepts only the exact public.ecr.aws/<alias>/mar/<target>
// repository and canonical SHA-256 digest form; DecodeBundle enforces one alias
// across all targets.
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

// digestParameter is the application-template parameter carrying target's
// image digest. It mirrors imageParameter in infrastructure/lib/release.ts.
func digestParameter(target string) string {
	parts := strings.Split(target, "-")
	for i, p := range parts {
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, "") + "Digest"
}

// applicationParameterKeys lists every parameter Install or GitHub connect
// submits to the application stack.
func applicationParameterKeys() []string {
	keys := []string{"ArtifactsBucket", "ImageRepositoryName", "GitHubAppId", "GitHubInstallationId"}
	for _, target := range Targets {
		keys = append(keys, digestParameter(target))
	}
	return keys
}

func imageParameters(b Bundle) []cfntypes.Parameter {
	parameters := make([]cfntypes.Parameter, 0, len(Targets))
	for _, target := range Targets {
		ref, _ := name.NewDigest(b.Images[target], name.StrictValidation)
		parameters = append(parameters, cfntypes.Parameter{ParameterKey: aws.String(digestParameter(target)), ParameterValue: aws.String(ref.DigestStr())})
	}
	return parameters
}

func (b Bundle) ID() string {
	raw, _ := json.Marshal(b)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
