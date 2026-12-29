package install

import (
	"crypto/sha256"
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

// Targets are the release's container images. Only ECS tasks run them.
var Targets = slices.Concat([]string{"trusted"}, reviewsettings.Providers)
var versionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-[a-zA-Z0-9]+(?:[.-][a-zA-Z0-9]+)*)?$`)
var publicAliasPattern = regexp.MustCompile(`^[a-z][a-z0-9]+([._-][a-z0-9]+)*$`)
var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

type Bundle struct {
	NativeWorkerSHA string            `json:"native_worker_sha256"`
	NativeTools     NativeRecipe      `json:"native_tools"`
	NativeRecipe    string            `json:"native_recipe"`
	PreparedImages  map[string]string `json:"prepared_images"`
	Version         string            `json:"version"`
	Images          map[string]string `json:"images"`
	// LambdaCode pins the Lambda packages the release worker carries.
	LambdaCode          map[string]CodeIdentity `json:"lambda_code"`
	AssetsTemplate      json.RawMessage         `json:"assets_template"`
	ApplicationTemplate json.RawMessage         `json:"application_template"`
	BootstrapTemplate   json.RawMessage         `json:"bootstrap_template"`
	LifecycleTemplate   json.RawMessage         `json:"lifecycle_template"`
	// Schema is the SHA-256 of the release's history database schema. Updates
	// only install releases whose schema equals the installed one.
	Schema string `json:"schema"`
}

// DecodeBundle validates release image pins and stack parameter contracts before
// installation can copy images or change CloudFormation stacks.
func DecodeBundle(raw []byte) (Bundle, error) {
	var b Bundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return b, fail("release_invalid", "release is not valid JSON", err)
	}
	return b, b.validate()
}

func (b Bundle) validate() error {
	if !digestPattern.MatchString("sha256:" + b.Schema) {
		return fail("release_invalid", "release schema must be a 64-character lowercase SHA-256", nil)
	}
	if !versionPattern.MatchString(b.Version) || len(b.Images) != len(Targets) {
		return fail("release_invalid", fmt.Sprintf("release must have a version and exactly %d images", len(Targets)), nil)
	}
	if err := b.NativeTools.Validate(); err != nil || !digestPattern.MatchString("sha256:"+b.NativeWorkerSHA) || b.NativeRecipe != b.NativeTools.ID() || len(b.PreparedImages) != len(NativeTargets) {
		return fail("release_invalid", "release requires complete native inputs, recipe identity and prepared image pins", err)
	}
	for _, target := range NativeTargets {
		if !digestPattern.MatchString(b.PreparedImages[target]) {
			return fail("release_invalid", "release prepared image pin is invalid", nil)
		}
	}
	alias := ""
	for _, target := range Targets {
		source := b.Images[target]
		publicAlias, ok := PublicImageAlias(source, target)
		if !ok || (alias != "" && alias != publicAlias) {
			return fail("release_invalid", fmt.Sprintf("release image %s must be canonical public.ecr.aws/<alias>/mar/%s@sha256:<digest> with one shared alias", target, target), nil)
		}
		alias = publicAlias
	}
	if err := b.validateLambdaCode(); err != nil {
		return err
	}
	return b.validateTemplates()
}

func (b Bundle) validateTemplates() error {
	templates := map[string]json.RawMessage{
		"assets": b.AssetsTemplate, "application": b.ApplicationTemplate,
		"lifecycle": b.LifecycleTemplate, "bootstrap": b.BootstrapTemplate,
	}
	for label, raw := range templates {
		if err := validateReleaseContract(raw); err != nil {
			return fail("release_invalid", fmt.Sprintf("release %s template has an invalid ReleaseID contract", label), err)
		}
		var t struct {
			Resources  map[string]json.RawMessage
			Parameters map[string]json.RawMessage
		}
		if json.Unmarshal(raw, &t) != nil || len(t.Resources) == 0 {
			return fail("release_invalid", fmt.Sprintf("release has no valid %s CloudFormation template", label), nil)
		}
		if label == "assets" {
			continue
		}
		if _, ok := t.Parameters["CatalogURL"]; !ok {
			return fail("release_invalid", fmt.Sprintf("release %s template does not declare CatalogURL", label), nil)
		}
		if label == "application" || label == "bootstrap" {
			for _, key := range applicationParameterKeys() {
				if _, ok := t.Parameters[key]; !ok {
					return fail("release_invalid", fmt.Sprintf("release %s template does not declare the %s parameter", label, key), nil)
				}
			}
		}
	}
	return validateAttachmentSecrets(b.ApplicationTemplate, b.BootstrapTemplate)
}

// Local references prove new secrets on create; exact inventory does so on completion.
// Inspect only template references, never secret values or native Add details.
func validateAttachmentSecrets(application, bootstrap json.RawMessage) error {
	var app, boot struct {
		Resources map[string]struct {
			Type       string
			Properties map[string]json.RawMessage
		}
	}
	if json.Unmarshal(application, &app) != nil || json.Unmarshal(bootstrap, &boot) != nil {
		return fail("release_invalid", "release secret attachment template structure is invalid", nil)
	}
	for id, resource := range boot.Resources {
		if resource.Type == "AWS::SecretsManager::SecretTargetAttachment" || resource.Type == "AWS::SecretsManager::RotationSchedule" {
			return fail("release_invalid", fmt.Sprintf("endpoint-only bootstrap must not contain secret writer %s (%s)", id, resource.Type), nil)
		}
	}
	for id, resource := range app.Resources {
		if resource.Type == "AWS::SecretsManager::RotationSchedule" {
			return fail("release_invalid", fmt.Sprintf("release application contains unsupported rotation schedule %s", id), nil)
		}
		if resource.Type != "AWS::SecretsManager::SecretTargetAttachment" {
			continue
		}
		var binding map[string]json.RawMessage
		var secret string
		if json.Unmarshal(resource.Properties["SecretId"], &binding) == nil && len(binding) == 1 && json.Unmarshal(binding["Ref"], &secret) == nil && secret != "" && app.Resources[secret].Type == "AWS::SecretsManager::Secret" {
			if _, exists := boot.Resources[secret]; !exists {
				continue
			}
		}
		return fail("release_invalid", fmt.Sprintf("release attachment %s SecretId must be a direct Ref to an application Secret absent from bootstrap", id), nil)
	}
	return nil
}

// PublicImageAlias accepts only the exact public.ecr.aws/<alias>/mar/<target>
// repository and canonical SHA-256 digest form; DecodeBundle enforces one alias
// across all targets.
func PublicImageAlias(source, target string) (string, bool) {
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

// artifactParameter is the application-template parameter carrying an image's
// digest (kind Digest) or a Lambda package's SHA-256 (kind Code). It mirrors
// artifactParameter in infrastructure/lib/release.ts.
func artifactParameter(name, kind string) string {
	parts := strings.Split(name, "-")
	for i, p := range parts {
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, "") + kind
}

// applicationParameterKeys lists every parameter BrowserPhase or GitHub connect
// submits to the application stack.
func applicationParameterKeys() []string {
	keys := []string{"ReleaseID", "ArtifactsBucket", "ImageRepositoryName", "GitHubAppId", "GitHubInstallationId"}
	for _, target := range Targets {
		keys = append(keys, artifactParameter(target, "Digest"))
	}
	for _, name := range LambdaPackages {
		keys = append(keys, artifactParameter(name, "Code"))
	}
	return keys
}

// ReleaseParameters are the application stack's image digest and Lambda
// package parameters.
func ReleaseParameters(b Bundle) []cfntypes.Parameter {
	parameters := make([]cfntypes.Parameter, 0, len(Targets)+len(LambdaPackages))
	for _, target := range Targets {
		parameters = append(parameters, cfntypes.Parameter{ParameterKey: aws.String(artifactParameter(target, "Digest")), ParameterValue: aws.String(b.DeploymentDigest(target))})
	}
	for _, name := range LambdaPackages {
		parameters = append(parameters, cfntypes.Parameter{ParameterKey: aws.String(artifactParameter(name, "Code")), ParameterValue: aws.String(b.LambdaCode[name].SHA256)})
	}
	return parameters
}

func (b Bundle) ID() string {
	raw, _ := json.Marshal(b)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// DeploymentDigest preserves public base inputs while selecting prepared provider runtimes.
func (b Bundle) DeploymentDigest(target string) string {
	if slices.Contains(NativeTargets, target) {
		return b.PreparedImages[target]
	}
	_, digest, _ := strings.Cut(b.Images[target], "@")
	return digest
}

// A referenced output makes a parameter-only release change executable without
// propagating release identity into resource properties or tags.
func validateReleaseContract(raw []byte) error {
	var template struct {
		Parameters map[string]map[string]json.RawMessage
		Outputs    map[string]map[string]json.RawMessage
	}
	if err := json.Unmarshal(raw, &template); err != nil {
		return err
	}
	p := template.Parameters["ReleaseID"]
	if string(p["Type"]) != `"String"` || string(p["AllowedPattern"]) != `"[a-f0-9]{64}"` || p["Default"] != nil || p["NoEcho"] != nil {
		return fmt.Errorf("ReleaseID must be a required String with AllowedPattern [a-f0-9]{64}")
	}
	output := template.Outputs["ReleaseID"]
	var ref map[string]string
	if len(output) != 1 || json.Unmarshal(output["Value"], &ref) != nil || len(ref) != 1 || ref["Ref"] != "ReleaseID" {
		return fmt.Errorf("ReleaseID output must be exactly Value: Ref: ReleaseID")
	}
	return nil
}
