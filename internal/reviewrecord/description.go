// Package reviewrecord defines the evidence captured from a live Prepare result.
package reviewrecord

import (
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/credential"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
)

const (
	DescriptionPath     = "review-description.json"
	DescriptionVersion  = "review-description.v1"
	DescriptionSource   = "github_preparation"
	MaxDescriptionBytes = 32 << 10
	maxAuthorID         = 1 << 53
)

type Description struct {
	SchemaVersion  string                   `json:"schema_version"`
	Source         string                   `json:"source"`
	ObservedAt     time.Time                `json:"observed_at"`
	RunManifest    manifests.ObjectIdentity `json:"run_manifest"`
	Title          *string                  `json:"title,omitempty"`
	AuthorID       *int64                   `json:"author_id,omitempty"`
	AuthorLogin    *string                  `json:"author_login,omitempty"`
	HeadRef        *string                  `json:"head_ref,omitempty"`
	BaseRef        *string                  `json:"base_ref,omitempty"`
	HeadRepository *string                  `json:"head_repository,omitempty"`
	BaseRepository *string                  `json:"base_repository,omitempty"`
	Unavailable    map[string]string        `json:"unavailable"`
}

type descriptionText struct {
	name  string
	value **string
	limit int
}

func (d *Description) textFields() []descriptionText {
	return []descriptionText{
		{"title", &d.Title, 1024},
		{"author_login", &d.AuthorLogin, 100},
		{"head_ref", &d.HeadRef, 1024},
		{"base_ref", &d.BaseRef, 1024},
		{"head_repository", &d.HeadRepository, 250},
		{"base_repository", &d.BaseRepository, 250},
	}
}

// ProjectDescription screens decoded GitHub leaves without touching the
// required preparation data. A response without any optional keys is bare.
func ProjectDescription(pull map[string]any) *Description {
	head, base := pull["head"], pull["base"]
	user := pull["user"]
	facts := map[string]any{}
	if title, ok := pull["title"]; ok {
		facts["title"] = title
	}
	copyLeaf(facts, "author_id", user, "id")
	copyLeaf(facts, "author_login", user, "login")
	copyLeaf(facts, "head_ref", head, "ref")
	copyLeaf(facts, "base_ref", base, "ref")
	copyRepository(facts, "head_repository", head)
	copyRepository(facts, "base_repository", base)
	if len(facts) == 0 {
		return nil
	}

	d := &Description{SchemaVersion: DescriptionVersion, Source: DescriptionSource, Unavailable: map[string]string{}}
	for _, field := range d.textFields() {
		raw := facts[field.name]
		value, ok := raw.(string)
		switch {
		case raw == nil:
			d.Unavailable[field.name] = "not_reported"
		case !ok:
			d.Unavailable[field.name] = "invalid"
		default:
			if reason := textReason(value, field.limit); reason != "" {
				d.Unavailable[field.name] = reason
			} else {
				*field.value = &value
			}
		}
	}
	switch raw := facts["author_id"]; {
	case raw == nil:
		d.Unavailable["author_id"] = "not_reported"
	default:
		if n, ok := raw.(float64); ok && n > 0 && n <= maxAuthorID && float64(int64(n)) == n {
			id := int64(n)
			d.AuthorID = &id
		} else {
			d.Unavailable["author_id"] = "invalid"
		}
	}
	return d
}

func copyLeaf(facts map[string]any, name string, parent any, field string) {
	if obj, ok := parent.(map[string]any); ok {
		if value, present := obj[field]; present {
			facts[name] = value
		}
	} else if parent != nil {
		facts[name] = false // A non-object parent makes its leaves invalid.
	}
}

func copyRepository(facts map[string]any, name string, side any) {
	repository := map[string]any{}
	copyLeaf(repository, "repo", side, "repo")
	if repo, present := repository["repo"]; present {
		facts[name] = nil
		copyLeaf(facts, name, repo, "full_name")
	}
}

func textReason(value string, limit int) string {
	if len(value) > limit || !utf8.ValidString(value) || strings.ContainsFunc(value, unicode.IsControl) {
		return "invalid"
	}
	if credential.Contains([]byte(value)) {
		return "withheld"
	}
	return ""
}

// DecodeDescription is used for both candidate writes and reading the
// immutable winner. The containing run path binds the observation to its run.
func DecodeDescription(body []byte) (*Description, error) {
	invalid := errors.New("review description fields are invalid")
	var d Description
	if len(body) > MaxDescriptionBytes || artifacts.DecodeRecord(body, &d) != nil ||
		d.SchemaVersion != DescriptionVersion || d.Source != DescriptionSource ||
		d.ObservedAt.IsZero() || d.ObservedAt.Location() != time.UTC ||
		d.RunManifest.Path != "run-manifest.json" ||
		d.RunManifest.SizeBytes <= 0 ||
		!artifacts.ValidSHA256(d.RunManifest.SHA256) || d.Unavailable == nil {
		return nil, invalid
	}
	missing := 0
	for _, field := range d.textFields() {
		reason, hasReason := d.Unavailable[field.name]
		if value := *field.value; value != nil {
			if hasReason || textReason(*value, field.limit) != "" {
				return nil, invalid
			}
		} else if !validReason(reason) {
			return nil, invalid
		} else {
			missing++
		}
	}
	reason, hasReason := d.Unavailable["author_id"]
	if d.AuthorID != nil {
		if hasReason || *d.AuthorID <= 0 || *d.AuthorID > maxAuthorID {
			return nil, invalid
		}
	} else if !validReason(reason) {
		return nil, invalid
	} else {
		missing++
	}
	if missing != len(d.Unavailable) {
		return nil, invalid
	}
	return &d, nil
}

func validReason(reason string) bool {
	return reason == "not_reported" || reason == "invalid" || reason == "withheld"
}
