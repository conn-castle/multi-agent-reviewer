package install

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/google/go-containerregistry/pkg/name"
)

//go:embed assets/*
var assets embed.FS

var Targets = []string{"trusted", "codex", "claude", "antigravity", "grok", "webhook", "review-status", "management"}
var versionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-[a-zA-Z0-9]+(?:[.-][a-zA-Z0-9]+)*)?$`)

type Bundle struct {
	Version             string            `json:"version"`
	Images              map[string]string `json:"images"`
	AssetsTemplate      json.RawMessage   `json:"assets_template"`
	ApplicationTemplate json.RawMessage   `json:"application_template"`
}

func Embedded() (Bundle, error) {
	raw, err := assets.ReadFile("assets/release.json")
	if err != nil {
		return Bundle{}, fmt.Errorf("this is a source build, not an installable release; download a packaged mar release")
	}
	return DecodeBundle(raw)
}

func DecodeBundle(raw []byte) (Bundle, error) {
	var b Bundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return b, fmt.Errorf("invalid embedded release: %w", err)
	}
	if !versionPattern.MatchString(b.Version) || len(b.Images) != len(Targets) {
		return b, fmt.Errorf("release must have a version and exactly %d images", len(Targets))
	}
	for _, target := range Targets {
		ref, err := name.NewDigest(b.Images[target], name.StrictValidation)
		if err != nil || ref.RegistryStr() != "ghcr.io" || !regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(ref.DigestStr()) {
			return b, fmt.Errorf("release image %s must be a digest-pinned GHCR image", target)
		}
	}
	for label, raw := range map[string]json.RawMessage{"assets": b.AssetsTemplate, "application": b.ApplicationTemplate} {
		var t struct{ Resources map[string]json.RawMessage }
		if json.Unmarshal(raw, &t) != nil || len(t.Resources) == 0 {
			return b, fmt.Errorf("release has no valid %s CloudFormation template", label)
		}
	}
	return b, nil
}

func (b Bundle) ID() string {
	raw, _ := json.Marshal(b)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
