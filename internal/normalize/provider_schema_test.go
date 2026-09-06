package normalize

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The provider rejects optional object properties even when the document is a
// valid general-purpose JSON Schema. Inactive fields must be required/nullable.
// https://developers.openai.com/api/docs/guides/structured-outputs#all-fields-must-be-required
func TestModelSchemasRequireEveryPropertyForStructuredOutputs(t *testing.T) {
	for _, name := range []string{DraftSchemaFileName, DispositionSchemaFileName, ReconcileSchemaFileName} {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "..", "schemas", name))
			if err != nil {
				t.Fatal(err)
			}
			var schema map[string]any
			if err := json.Unmarshal(raw, &schema); err != nil {
				t.Fatal(err)
			}
			var check func(any, string)
			check = func(node any, path string) {
				switch value := node.(type) {
				case map[string]any:
					if properties, ok := value["properties"].(map[string]any); ok {
						if value["additionalProperties"] != false {
							t.Errorf("%s must set additionalProperties=false", path)
						}
						required := map[string]bool{}
						if list, ok := value["required"].([]any); ok {
							for _, item := range list {
								if key, ok := item.(string); ok {
									required[key] = true
								}
							}
						}
						for key := range properties {
							if !required[key] {
								t.Errorf("%s.%s is optional: Structured Outputs requires every declared property; use null for inactive fields", path, key)
							}
						}
					}
					for key, child := range value {
						check(child, path+"/"+key)
					}
				case []any:
					for _, child := range value {
						check(child, path+"/item")
					}
				}
			}
			check(schema, "$")
		})
	}
}
