package ecscompletion

import (
	"encoding/json"
	"errors"
	"regexp"

	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
)

var definitionPrefix = regexp.MustCompile(`^arn:[a-z0-9-]+:ecs:[a-z0-9-]+:[0-9]{12}:task-definition/$`)
var definitionName = regexp.MustCompile(`^[A-Za-z0-9_-]+:[1-9][0-9]*$`)

// DecodeDefinitions expands the compact deployment configuration into the exact
// ARN/image pins used by both handlers. Old installations retain their map form.
func DecodeDefinitions(body []byte) (map[string]Definition, error) {
	invalid := errors.New("completion definitions configuration is invalid")
	var fields map[string]json.RawMessage
	if len(body) > 64<<10 || json.Unmarshal(body, &fields) != nil || len(fields) == 0 {
		return nil, invalid
	}
	if _, compact := fields["version"]; !compact {
		var definitions map[string]Definition
		if json.Unmarshal(body, &definitions) != nil || len(definitions) == 0 {
			return nil, invalid
		}
		return definitions, nil
	}
	var config struct {
		Version     int      `json:"version"`
		Prefix      string   `json:"prefix"`
		Images      []string `json:"images"`
		Definitions []struct {
			Name    string `json:"name"`
			Stage   string `json:"stage"`
			Image   *int   `json:"image"`
			Fixture bool   `json:"fixture,omitempty"`
		} `json:"definitions"`
	}
	if manifests.DecodeJSON(body, &config) != nil || config.Version != 1 || !definitionPrefix.MatchString(config.Prefix) || len(config.Images) == 0 || len(config.Definitions) == 0 {
		return nil, invalid
	}
	definitions := make(map[string]Definition, len(config.Definitions))
	for _, entry := range config.Definitions {
		if !definitionName.MatchString(entry.Name) || entry.Image == nil || *entry.Image < 0 || *entry.Image >= len(config.Images) || config.Images[*entry.Image] == "" {
			return nil, invalid
		}
		switch entry.Stage {
		case "review", "extract", "normalize":
		default:
			return nil, invalid
		}
		arn := config.Prefix + entry.Name
		if _, duplicate := definitions[arn]; duplicate {
			return nil, invalid
		}
		definitions[arn] = Definition{Stage: entry.Stage, Image: config.Images[*entry.Image], Fixture: entry.Fixture}
	}
	return definitions, nil
}
