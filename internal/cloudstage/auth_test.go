package cloudstage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"

	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type authSSM struct {
	mu     sync.Mutex
	values map[string]string
}

func (f *authSSM) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	value, ok := f.values[aws.ToString(in.Name)]
	if !ok {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Value: aws.String(value)}}, nil
}

func (f *authSSM) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.values[aws.ToString(in.Name)] = aws.ToString(in.Value)
	return &ssm.PutParameterOutput{}, nil
}

func (f *authSSM) DeleteParameter(_ context.Context, in *ssm.DeleteParameterInput, _ ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.values, aws.ToString(in.Name))
	return &ssm.DeleteParameterOutput{}, nil
}

func TestAntigravityAuthUsesInteractivePTYCommand(t *testing.T) {
	path, args, env, err := authCommand(reviewer.Antigravity)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/opt/providers/antigravity/agy" || len(args) != 0 {
		t.Fatalf("path=%q args=%v", path, args)
	}
	joined := strings.Join(env, "\n")
	for _, want := range []string{"JETSKI_APP_DATA_DIR=/auth", "TERM=xterm-256color", "SSH_TTY=/dev/pts/0"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("environment omitted %q", want)
		}
	}
}

func TestAuthExtractionUsesPackageRegexes(t *testing.T) {
	plain := stripANSI([]byte("\x1b[31menter this code: ABCD-EFGH\nhttps://accounts.x.ai/oauth2/device?user_code=ABCD-EFGH\x1b[0m"))
	if got := firstDeviceCode(plain); got != "ABCD-EFGH" {
		t.Fatalf("device code=%q", got)
	}
	if got := firstProviderURL(reviewer.Grok, plain); got != "https://accounts.x.ai/oauth2/device?user_code=ABCD-EFGH" {
		t.Fatalf("url=%q", got)
	}
}

func TestAuthURLsAreProviderBound(t *testing.T) {
	cases := []struct {
		provider string
		url      string
		want     bool
	}{
		{reviewer.Codex, codexDeviceURL, true},
		{reviewer.Codex, "https://evil.example/codex/device", false},
		{reviewer.Grok, "https://accounts.x.ai/oauth2/device?user_code=ABCD", true},
		{reviewer.Grok, "https://accounts.x.ai.evil.example/oauth2/device", false},
		{reviewer.Antigravity, "https://accounts.google.com/o/oauth2/auth?state=x", true},
		{reviewer.Antigravity, "https://accounts.google.com:444/o/oauth2/auth?state=x", false},
	}
	for _, tc := range cases {
		if got := validProviderURL(tc.provider, tc.url); got != tc.want {
			t.Errorf("validProviderURL(%q, %q)=%v want %v", tc.provider, tc.url, got, tc.want)
		}
	}
}

func TestAntigravityResponseValidation(t *testing.T) {
	if !validAntigravityResponse("code-part#state-part") {
		t.Fatal("valid authorization response was rejected")
	}
	for _, invalid := range []string{"", "abc", "has space", "AIza-secret", "GOOGLE_API_KEY=value"} {
		if validAntigravityResponse(invalid) {
			t.Fatalf("invalid response %q was accepted", invalid)
		}
	}
}

func TestAntigravityTokenDigestTreatsEmptyFileAsUnwritten(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "antigravity-oauth-token"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := antigravityTokenDigest(root)
	if err != nil || digest != "" {
		t.Fatalf("digest=%q err=%v", digest, err)
	}
}

func TestAntigravityAuthRunsInteractivePTYAndConfirmsDurableToken(t *testing.T) {
	root := t.TempDir()
	authRoot := filepath.Join(root, "auth")
	if err := os.Mkdir(authRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "fake-antigravity")
	body := "#!/bin/sh\n" +
		"printf 'Select login method:\\n > 1. Google OAuth\\n'\n" +
		"IFS= read -r menu\n" +
		"printf 'https://accounts.google.com/o/oauth2/auth?state=test\\n'\n" +
		"IFS= read -r response\n" +
		"test \"$response\" = 'code-part#state-part'\n" +
		"printf 'durable-token' > \"$TEST_AUTH_ROOT/antigravity-oauth-token\"\n" +
		"sleep 30\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	client := &authSSM{values: map[string]string{}}
	handoff, err := authhandoff.New(client, authhandoff.Binding{
		Provider:            reviewer.Antigravity,
		AttemptID:           "antigravity00001",
		HandoffID:           "0123456789abcdef0123456789abcdef",
		CheckpointParameter: "/auth/checkpoint",
		ResponseParameter:   "/auth/response",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, found, _ := handoff.TakeCheckpoint(ctx); found {
				_ = handoff.PutResponse(ctx, "code-part#state-part")
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	env := []string{"PATH=" + os.Getenv("PATH"), "TEST_AUTH_ROOT=" + authRoot, "TERM=xterm-256color"}
	if err := runAntigravityAuthProcess(ctx, script, env, handoff, nil, authRoot, root); err != nil {
		t.Fatal(err)
	}
	if digest, err := antigravityTokenDigest(authRoot); err != nil || digest == "" {
		t.Fatalf("digest=%q err=%v", digest, err)
	}
}
