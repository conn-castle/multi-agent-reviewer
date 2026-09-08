package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestHelpVersionAndInputValidation(t *testing.T) {
	for _, args := range [][]string{{}, {"help"}, {"version"}, {"install", "--help"}} {
		var out bytes.Buffer
		if err := run(context.Background(), args, strings.NewReader(""), &out); err != nil || out.Len() == 0 {
			t.Fatalf("%v: %v %q", args, err, out.String())
		}
	}
	for _, args := range [][]string{{"destroy"}, {"install"}, {"verify"}, {"github"}, {"install", "--account", "123456789012", "--region", "us-east-1", "extra"}, {"install", "--token", "secret"}, {"install", "--account", "123456789012", "--region", "us-east-1", "--github-organization", "org"}, {"install", "--account", "123456789012", "--region", "us-east-1", "--github-personal", "user", "--github-organization", "org", "--github-admin", "user"}} {
		if err := run(context.Background(), args, strings.NewReader(""), &bytes.Buffer{}); err == nil {
			t.Fatalf("accepted invalid args %v", args)
		}
	}
}
