package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func validSnapshot() Snapshot {
	return Snapshot{
		SchemaVersion:   1,
		ImageRepository: "123456789012.dkr.ecr.us-east-1.amazonaws.com/reviewer",
		Images:          map[string]string{"trusted": "sha256:" + strings.Repeat("a", 64)},
		Tasks:           map[string]Task{"prepare": {Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/prepare:1", Image: "trusted", CPU: 256, MemoryMiB: 512, TimeoutSeconds: 900}},
		Functions:       map[string]Function{"webhook": {MemoryMiB: 128, TimeoutSeconds: 8}},
		Workflow:        Workflow{TimeoutSeconds: 11700, ProviderConcurrency: 40, PlatformVersion: "LATEST"},
	}
}

func TestDecodeAcceptsCompleteSnapshot(t *testing.T) {
	body, err := json.Marshal(validSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(body)
	if err != nil {
		t.Fatalf("valid snapshot rejected: %v", err)
	}
	if got.Tasks["prepare"].Image != "trusted" || got.Workflow.ProviderConcurrency != 40 {
		t.Fatalf("decoded snapshot = %+v", got)
	}
}

func TestDecodeRejectsEachInvalidField(t *testing.T) {
	negative := -1
	for _, tc := range []struct {
		name, want string
		mutate     func(*Snapshot)
	}{
		{"schema version", "deployment snapshot schema version is unsupported", func(s *Snapshot) { s.SchemaVersion = 2 }},
		{"image repository", "deployment snapshot configuration is incomplete", func(s *Snapshot) { s.ImageRepository = "" }},
		{"workflow platform", "deployment snapshot configuration is incomplete", func(s *Snapshot) { s.Workflow.PlatformVersion = "" }},
		{"workflow concurrency", "deployment snapshot configuration is incomplete", func(s *Snapshot) { s.Workflow.ProviderConcurrency = 0 }},
		{"workflow concurrency below roster limit", "deployment snapshot provider concurrency is below the enabled-reviewer limit", func(s *Snapshot) {
			s.Workflow.ProviderConcurrency = reviewsettings.MaxEnabledReviewers - 1
		}},
		{"non-sha256 digest", "deployment snapshot image digest is invalid", func(s *Snapshot) { s.Images["trusted"] = "sha512:" + strings.Repeat("a", 64) }},
		{"short digest", "deployment snapshot image digest is invalid", func(s *Snapshot) { s.Images["trusted"] = "sha256:abc" }},
		{"malformed task definition", "deployment snapshot task definition ARN is invalid", func(s *Snapshot) {
			s.Tasks["prepare"] = Task{Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/prepare", Image: "trusted", CPU: 256, MemoryMiB: 512, TimeoutSeconds: 900}
		}},
		{"task image missing", "deployment snapshot task image is not a configured image", func(s *Snapshot) {
			s.Tasks["prepare"] = Task{Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/prepare:1", Image: "untrusted", CPU: 256, MemoryMiB: 512, TimeoutSeconds: 900}
		}},
		{"task resources", "deployment snapshot task resources are invalid", func(s *Snapshot) {
			s.Tasks["prepare"] = Task{Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/prepare:1", Image: "trusted", CPU: 256, MemoryMiB: 0, TimeoutSeconds: 900}
		}},
		{"negative reserved concurrency", "deployment snapshot function configuration is invalid", func(s *Snapshot) {
			s.Functions["webhook"] = Function{MemoryMiB: 128, TimeoutSeconds: 8, ReservedConcurrency: &negative}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := validSnapshot()
			tc.mutate(&snapshot)
			body, err := json.Marshal(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			_, err = Decode(body)
			if err == nil || err.Error() != tc.want || failure.Message(err) != tc.want {
				t.Fatalf("Decode error = %v, want MAR-authored %q", err, tc.want)
			}
		})
	}
}

// An earlier record's lower minimum still gets every other check.
func TestValidateWithConcurrencyUsesOnlyTheGivenMinimum(t *testing.T) {
	s := validSnapshot()
	s.Workflow.ProviderConcurrency = 1
	if err := s.ValidateWithConcurrency(1); err != nil {
		t.Fatalf("positive concurrency rejected under minimum 1: %v", err)
	}
	if got := failure.Message(s.Validate()); got != "deployment snapshot provider concurrency is below the enabled-reviewer limit" {
		t.Fatalf("Validate error = %q", got)
	}
	for want, mutate := range map[string]func(*Snapshot){
		"deployment snapshot configuration is incomplete": func(s *Snapshot) { s.Workflow.ProviderConcurrency = 0 },
		"deployment snapshot image digest is invalid":     func(s *Snapshot) { s.Images["trusted"] = "sha256:abc" },
		"deployment snapshot task resources are invalid": func(s *Snapshot) {
			s.Tasks["prepare"] = Task{Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/prepare:1", Image: "trusted", CPU: 0, MemoryMiB: 512, TimeoutSeconds: 900}
		},
	} {
		s := validSnapshot()
		s.Workflow.ProviderConcurrency = 1
		mutate(&s)
		if got := failure.Message(s.ValidateWithConcurrency(1)); got != want {
			t.Errorf("ValidateWithConcurrency(1) error = %q, want %q", got, want)
		}
	}
}

func TestDecodeRejectsUnknownFields(t *testing.T) {
	body, err := json.Marshal(validSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	body = append(body[:len(body)-1], []byte(`,"environment":{"TOKEN":"x"}}`)...)
	if _, err := Decode(body); err == nil || err.Error() != "deployment snapshot JSON is invalid" {
		t.Fatalf("Decode accepted an undeclared field: %v", err)
	}
}

// A snapshot storage failure names the step while the service diagnosis stays
// reachable, so callers can tell a redeliverable outage from a bad snapshot.
func TestRetainAndLoadNameStorageFailuresWithoutServiceText(t *testing.T) {
	denied := func(operation string) error {
		return artifacts.ServiceFailure(context.Background(), "S3", operation, "deployments/x.json", &smithy.GenericAPIError{Code: "AccessDenied", Message: "raw-service-text"})
	}
	ctx := context.Background()
	stored := &snapshotStore{objects: map[string][]byte{}}
	ref, err := Retain(ctx, stored, "mar-dev-bucket", validSnapshot())
	if err != nil {
		t.Fatalf("retain: %v", err)
	}
	if _, err := Load(ctx, stored, "mar-dev-bucket", *ref); err != nil {
		t.Fatalf("load retained snapshot: %v", err)
	}
	for _, tc := range []struct {
		name, want, operation string
		call                  func(*snapshotStore) error
	}{
		{"retain", "deployment snapshot could not be retained", "PutObject", func(s *snapshotStore) error {
			s.putErr = denied("PutObject")
			_, err := Retain(ctx, s, "mar-dev-bucket", validSnapshot())
			return err
		}},
		{"load", "deployment snapshot could not be verified", "GetObject", func(s *snapshotStore) error {
			s.getErr = denied("GetObject")
			_, err := Load(ctx, s, "mar-dev-bucket", *ref)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call(&snapshotStore{objects: map[string][]byte{}})
			details, ok := artifacts.ServiceDetails(err)
			if err == nil || err.Error() != tc.want || !ok || details.Operation != tc.operation || details.Code != "AccessDenied" {
				t.Fatalf("error = %v, service details = %+v %v", err, details, ok)
			}
			if strings.Contains(err.Error(), "raw-service-text") {
				t.Fatalf("error copied service text: %v", err)
			}
		})
	}
}

type snapshotStore struct {
	objects        map[string][]byte
	putErr, getErr error
}

func (*snapshotStore) HeadBucket(context.Context, string) error { return nil }
func (s *snapshotStore) PutImmutable(_ context.Context, _, key string, body io.Reader, _ int64, _, _ string) error {
	if s.putErr != nil {
		return s.putErr
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	s.objects[key] = raw
	return nil
}
func (s *snapshotStore) GetVerified(_ context.Context, _, key string, dest io.Writer, size int64, sha string) error {
	if s.getErr != nil {
		return s.getErr
	}
	raw, ok := s.objects[key]
	if gotSize, gotSHA := artifacts.HashBytes(raw); !ok || gotSize != size || gotSHA != sha {
		return errors.New("object failed verification")
	}
	_, err := dest.Write(raw)
	return err
}
func (*snapshotStore) GetExact(context.Context, string, string, io.Writer, int64) (int64, string, error) {
	return 0, "", errors.New("unused")
}
