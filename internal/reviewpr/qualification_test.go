package reviewpr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// No mocked implementations: real git/gh, provider containers and native tools,
// native normalization, SDK/S3 emulator, finalizer, PostgreSQL, and GitHub.
// This WRITES a review to an explicitly designated private qualification PR.
func TestNativeEndToEndQualification(t *testing.T) {
	if os.Getenv("MAR_NATIVE_E2E") != "1" {
		t.Skip("explicit native end-to-end qualification required")
	}
	if _, err := reviewer.LoadClaudeSetupToken(os.Getenv("MAR_CLAUDE_SETUP_TOKEN_FILE")); err != nil {
		t.Fatal("qualification requires the same Claude setup-token authentication as hosted MAR")
	}
	repo := os.Getenv("MAR_QUALIFICATION_REPOSITORY")
	pr, err := strconv.Atoi(os.Getenv("MAR_QUALIFICATION_PR"))
	if err != nil || pr < 1 || !strings.HasSuffix(repo, "/example-integration-tests") {
		t.Fatal("explicit PR in an approved example-integration-tests repository is required; never use the shipping PR")
	}
	raw, err := os.ReadFile(os.Getenv("MAR_QUALIFICATION_SETTINGS"))
	if err != nil {
		t.Fatal("read qualification settings snapshot")
	}
	var snapshot reviewsettings.Snapshot
	if json.Unmarshal(raw, &snapshot) != nil || snapshot.Validate() != nil {
		t.Fatal("invalid qualification settings snapshot")
	}
	u, err := url.Parse(postgres.URLFromEnv())
	if err != nil || u.Hostname() != "127.0.0.1" || u.Path != "/mar_qualification" {
		t.Fatal("explicit local qualification database required")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()
	_, metadata, err := (githubcli.Client{}).Get(ctx, "repos/"+repo)
	if err != nil {
		t.Fatal(err)
	}
	var repository struct {
		Private bool
		ID      int64
	}
	if json.Unmarshal(metadata, &repository) != nil || !repository.Private || repository.ID != snapshot.RepositoryID {
		t.Fatal("qualification repository must be private and match settings identity")
	}
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String("http://127.0.0.1:14566"), UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
		}),
	})
	id, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	bucket := "mar-native-qualification-" + id
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatal(err)
	}
	// Inject configuration only. Preparation still uses the production implementation.
	env := Env{Store: &artifacts.S3{Client: client}, Region: "us-east-1", Prepare: func(ctx context.Context, req prepare.Request, deps prepare.Deps) (prepare.Result, error) {
		req.Settings = &snapshot
		prepared, err := prepare.Prepare(ctx, req, deps)
		if err != nil {
			return prepared, err
		}
		for _, file := range []string{"cmd/widgetd/main.go", "internal/users/users.go"} {
			want, err := os.ReadFile(filepath.Join(root, "fixtures/head", file))
			if err != nil {
				return prepared, err
			}
			got, err := os.ReadFile(filepath.Join(prepared.CheckoutDir, file))
			if err != nil || !bytes.Equal(got, want) {
				return prepared, fmt.Errorf("qualification PR must contain fixtures/head/%s", file)
			}
		}
		return prepared, nil
	}}
	providers := []string{}
	for _, p := range reviewsettings.Providers {
		if snapshot.Settings.Instances[providerIndex(p)].Reviewer.Enabled {
			providers = append(providers, p)
		}
	}
	if len(providers) != 4 {
		t.Fatal("all four providers must be enabled for full qualification")
	}
	result, err := Run(ctx, Options{RepoRoot: root, Repository: repo, PullNumber: pr, Bucket: bucket, Providers: providers, Timeout: 30 * time.Minute}, env)
	t.Logf("retained end-to-end evidence: %s", result.RunDir)
	if err != nil {
		t.Fatalf("end-to-end run failed: %v", err)
	}
	if result.Failed || len(result.Attempts) != 4 {
		t.Fatal("incomplete end-to-end run")
	}
	for _, a := range result.Attempts {
		if a.Manifest.Outcome != "success" || a.Manifest.NativeOutput == nil {
			t.Errorf("%s failed or did not retain native output", a.Provider)
		}
		want := snapshot.Settings.Instances[providerIndex(a.Provider)].Reviewer.Selection
		if a.Manifest.Model != want.Model || a.Manifest.Reasoning != want.Reasoning {
			t.Errorf("%s did not use configured selection", a.Provider)
		}
		ext := a.Extraction.Manifest
		if a.ExtractionStatus != manifests.ExtractionRecorded || ext.Agent != snapshot.Settings.NormalizationSelection().Agent || ext.Model != snapshot.Settings.NormalizationSelection().Model || ext.Reasoning != snapshot.Settings.NormalizationSelection().Reasoning {
			t.Errorf("%s extraction=%s did not record the configured normalizer selection: %v", a.Provider, a.ExtractionStatus, a.Extraction.Err)
		}
	}
	if result.Normalization == nil || result.Normalization.Manifest.Outcome != "success" {
		t.Fatal("normalization incomplete")
	}
	if result.Normalization.Manifest.Agent != snapshot.Settings.CombinationSelection().Agent || result.Normalization.Manifest.Model != snapshot.Settings.CombinationSelection().Model || result.Normalization.Manifest.Reasoning != snapshot.Settings.CombinationSelection().Reasoning {
		t.Fatal("normalizer did not use configured selection")
	}
	if result.Finalization == nil || result.Finalization.Publication == nil || result.Finalization.Rendered == nil {
		t.Fatal("publication missing")
	}
	pub := result.Finalization.Publication
	raceFound, paginationFound := false, false
	for _, c := range result.Finalization.Rendered.Comments {
		text := strings.ToLower(c.Body)
		if c.Path == "internal/users/users.go" && (strings.Contains(text, "concurren") || strings.Contains(text, "race")) {
			raceFound = true
		}
		if c.Path == "cmd/widgetd/main.go" && strings.Contains(text, "negative") && (strings.Contains(text, "page") || strings.Contains(text, "slice")) {
			paginationFound = true
		}
	}
	if !raceFound || !paginationFound {
		t.Error("controlled fixture lost a required inline finding: concurrent map access or negative pagination")
	}
	if pub.Commit != result.Prepared.Manifest.HeadCommit {
		t.Fatal("publication was not pinned to reviewed head")
	}
	db, err := postgres.Open(ctx, postgres.URLFromEnv())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stored, err := db.ExistingPublication(ctx, result.RunID)
	if err != nil || stored == nil || stored.ReviewID != pub.ReviewID {
		t.Fatal("published review not recorded in PostgreSQL")
	}
	publisher := finalize.NewGitHubPublisher(githubcli.Run)
	parts := strings.Split(repo, "/")
	found, err := publisher.FindMarker(ctx, parts[0], parts[1], pr, finalize.MarkerLine(result.RunID))
	if err != nil || found == nil || found.ReviewID != pub.ReviewID {
		t.Fatal("GitHub publication readback failed")
	}
	path := fmt.Sprintf("repos/%s/pulls/%d/reviews/%d", repo, pr, pub.ReviewID)
	hub := githubcli.Client{}
	_, raw, err = hub.Get(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	var review struct {
		Body   string
		Commit string `json:"commit_id"`
	}
	if json.Unmarshal(raw, &review) != nil || review.Body != result.Finalization.Rendered.Body || review.Commit != pub.Commit {
		t.Fatal("GitHub changed or lost the review body/commit")
	}
	_, raw, err = hub.SlurpPages(ctx, path+"/comments")
	if err != nil {
		t.Fatal(err)
	}
	var pages [][]struct {
		Path         string
		Body         string
		Line         int
		Side         string
		OriginalLine int    `json:"original_line"`
		Commit       string `json:"commit_id"`
	}
	if json.Unmarshal(raw, &pages) != nil {
		t.Fatal("invalid GitHub comment readback")
	}
	// GitHub can return a different order; compare exact bodies and locations.
	want := result.Finalization.Rendered.Comments
	seen := make([]bool, len(want))
	count := 0
	for _, page := range pages {
		for _, got := range page {
			count++
			matched := false
			for i, c := range want {
				if !seen[i] && c.Path == got.Path && c.Body == got.Body && c.Side == got.Side && c.Line == got.OriginalLine && got.Commit == pub.Commit {
					seen[i] = true
					matched = true
					break
				}
			}
			if !matched {
				t.Error("GitHub inline comment differs from submitted body/location")
			}
		}
	}
	if count != len(want) {
		t.Fatal("GitHub lost or duplicated inline comments")
	}
}
