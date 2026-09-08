package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestAccessInputValidation(t *testing.T) {
	for _, args := range [][]string{{"access"}, {"access", "configure"}, {"access", "configure", "--owner", "a@b.com", "--client-id", "x", "--account", "123456789012", "--region", "us-east-1"}, {"access", "configure", "--client-secret", "do-not-use-flags"}} {
		if err := run(context.Background(), args, strings.NewReader(""), &bytes.Buffer{}); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"access", "configure", "--help"}, strings.NewReader(""), &out); err != nil || !strings.Contains(out.String(), "replace") {
		t.Fatal("missing access help")
	}
}

func TestSecretInputIsBoundedAndNotEchoed(t *testing.T) {
	for _, in := range []string{"secret\n", "secret"} {
		got, err := readSecret(strings.NewReader(in))
		if err != nil || got != "secret" {
			t.Fatal("piped input failed")
		}
	}
	for _, in := range []string{"", strings.Repeat("x", 514), "a\x00b"} {
		if _, err := readSecret(strings.NewReader(in)); err == nil {
			t.Fatal("invalid secret accepted")
		}
	}
}
