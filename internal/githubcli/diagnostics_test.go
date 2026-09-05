package githubcli

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDiagnosticScreensFullCredentialBeforeTruncation(t *testing.T) {
	secret := "sk-" + strings.Repeat("a", 48)
	for _, message := range []string{secret, strings.Repeat("x", 190) + " " + secret} {
		body, err := json.Marshal(map[string]any{"message": message, "errors": []string{message}})
		if err != nil {
			t.Fatal(err)
		}
		if got := ParseDiagnostic(422, body).Message; got != "GitHub request failed" {
			t.Fatalf("unsafe diagnostic retained: %q", got)
		}
		body, err = json.Marshal(map[string]any{"errors": []map[string]string{{"type": "UNPROCESSABLE", "message": message}}})
		if err != nil {
			t.Fatal(err)
		}
		if got := ParseGraphQLDiagnostic(body).Message; got != "GitHub GraphQL request failed" {
			t.Fatalf("unsafe GraphQL diagnostic retained: %q", got)
		}
	}
}
