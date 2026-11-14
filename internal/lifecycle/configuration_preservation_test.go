package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3Types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	secretTypes "github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmTypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
)

type preservationConfig struct {
	parameter, secret string
	removed           bool
}

func (p *preservationConfig) GetParameterHistory(context.Context, *ssm.GetParameterHistoryInput, ...func(*ssm.Options)) (*ssm.GetParameterHistoryOutput, error) {
	return &ssm.GetParameterHistoryOutput{Parameters: []ssmTypes.ParameterHistory{{Name: aws.String("settings"), Version: 1, Value: aws.String(p.parameter)}}}, nil
}
func (p *preservationConfig) ListSecretVersionIds(context.Context, *secretsmanager.ListSecretVersionIdsInput, ...func(*secretsmanager.Options)) (*secretsmanager.ListSecretVersionIdsOutput, error) {
	out := &secretsmanager.ListSecretVersionIdsOutput{}
	if !p.removed {
		out.Versions = []secretTypes.SecretVersionsListEntry{{VersionId: aws.String("original-version"), VersionStages: []string{"AWSCURRENT"}}}
	}
	return out, nil
}
func (p *preservationConfig) GetSecretValue(context.Context, *secretsmanager.GetSecretValueInput, ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	return &secretsmanager.GetSecretValueOutput{VersionId: aws.String("original-version"), SecretString: aws.String(p.secret)}, nil
}
func TestRepeatedConfigurationChecksDetectOriginalSettingsAndCredentialChanges(t *testing.T) {
	for _, change := range []string{"settings", "credential", "version-removal"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			api := &preservationConfig{parameter: "original-setting", secret: "synthetic-only-credential"}
			cache := memoryRecovery()
			operation := strings.Repeat("e", 64)
			check := func() error {
				_, e := CopyConfiguration(ctx, api, api, cache, operation, []string{"settings"}, []string{"secret"})
				return e
			}
			if e := check(); e != nil {
				t.Fatal(e)
			}
			for retry := 0; retry < 3; retry++ {
				if e := check(); e != nil {
					t.Fatalf("unchanged configuration retry: %v", e)
				}
			}
			switch change {
			case "settings":
				api.parameter = "changed"
			case "credential":
				api.secret = "changed-synthetic-credential"
			case "version-removal":
				api.removed = true
			}
			if e := check(); e == nil {
				t.Fatal("original configuration/credential changed without blocking")
			}
		})
	}
}

// These are the raw SDK records used by existing configuration snapshots.
type rawConfiguration struct {
	parameters []ssmTypes.ParameterHistory
	histories  map[string][]ssmTypes.ParameterHistory
	metadata   []secretTypes.SecretVersionsListEntry
	values     map[string]*secretsmanager.GetSecretValueOutput
}

func (p *rawConfiguration) GetParameterHistory(_ context.Context, in *ssm.GetParameterHistoryInput, _ ...func(*ssm.Options)) (*ssm.GetParameterHistoryOutput, error) {
	if p.histories != nil {
		return &ssm.GetParameterHistoryOutput{Parameters: p.histories[aws.ToString(in.Name)]}, nil
	}
	return &ssm.GetParameterHistoryOutput{Parameters: p.parameters}, nil
}
func (p *rawConfiguration) ListSecretVersionIds(context.Context, *secretsmanager.ListSecretVersionIdsInput, ...func(*secretsmanager.Options)) (*secretsmanager.ListSecretVersionIdsOutput, error) {
	return &secretsmanager.ListSecretVersionIdsOutput{Versions: p.metadata}, nil
}
func (p *rawConfiguration) GetSecretValue(_ context.Context, in *secretsmanager.GetSecretValueInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	return p.values[aws.ToString(in.VersionId)], nil
}

func TestConfigurationVerificationPreservesRawSnapshot(t *testing.T) {
	for _, change := range []string{
		"unchanged", "access-date-advanced", "access-date-appeared", "access-date-removed",
		"settings", "parameter-version", "credential-string", "credential-binary",
		"version-added", "version-removed", "version-id", "version-stages", "kms-key", "created-date",
		"encryption-key", "integrity", "invalid-json", "missing-account", "missing-key", "missing-bucket",
	} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			created := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
			accessed := created.Add(24 * time.Hour)
			api := &rawConfiguration{
				parameters: []ssmTypes.ParameterHistory{{Name: aws.String("settings"), Version: 9007199254740992, Value: aws.String("original-setting")}},
				metadata: []secretTypes.SecretVersionsListEntry{
					{VersionId: aws.String("older-version"), CreatedDate: &created, LastAccessedDate: &accessed, KmsKeyIds: []string{"original-key"}},
					{VersionId: aws.String("current-version"), CreatedDate: &created, VersionStages: []string{"AWSCURRENT"}},
				},
				values: map[string]*secretsmanager.GetSecretValueOutput{
					"older-version":   {VersionId: aws.String("older-version"), SecretBinary: []byte("synthetic-old-credential"), CreatedDate: &created},
					"current-version": {VersionId: aws.String("current-version"), SecretString: aws.String("synthetic-current-credential"), CreatedDate: &created, VersionStages: []string{"AWSCURRENT"}},
				},
			}
			if change == "access-date-appeared" {
				api.metadata[0].LastAccessedDate = nil
			}
			cache := memoryRecovery()
			objects := cache.API.(*encryptedCache)
			operation := strings.Repeat("e", 64)
			key := "backups/original/configuration.json"
			// Seed the legacy shape directly, independently of CopyConfiguration.
			snapshot := map[string]any{"settings": api.parameters, "secret": []any{
				map[string]any{"metadata": api.metadata[0], "value": api.values["older-version"]},
				map[string]any{"metadata": api.metadata[1], "value": api.values["current-version"]},
			}}
			if _, e := cache.Write(ctx, key, snapshot); e != nil {
				t.Fatal(e)
			}
			want, e := json.Marshal(snapshot)
			if e != nil {
				t.Fatal(e)
			}
			wantSuccess := false
			wantError := "retained configuration differs from current configuration"
			switch change {
			case "unchanged":
				wantSuccess = true
			case "access-date-advanced", "access-date-appeared":
				api.metadata[0].LastAccessedDate = aws.Time(accessed.Add(24 * time.Hour))
				wantSuccess = true
			case "access-date-removed":
				api.metadata[0].LastAccessedDate = nil
				wantSuccess = true
			case "settings":
				api.parameters[0].Value = aws.String("changed")
			case "parameter-version":
				api.parameters[0].Version++
			case "credential-string":
				api.values["current-version"].SecretString = aws.String("changed")
			case "credential-binary":
				api.values["older-version"].SecretBinary = []byte("changed")
			case "version-added":
				api.metadata = append(api.metadata, secretTypes.SecretVersionsListEntry{VersionId: aws.String("added-version")})
				api.values["added-version"] = &secretsmanager.GetSecretValueOutput{VersionId: aws.String("added-version"), SecretString: aws.String("synthetic-added")}
			case "version-removed":
				api.metadata = api.metadata[1:]
			case "version-id":
				api.metadata[0].VersionId = aws.String("different-version")
				api.values["different-version"] = api.values["older-version"]
			case "version-stages":
				api.metadata[0].VersionStages = []string{"AWSPREVIOUS"}
			case "kms-key":
				api.metadata[0].KmsKeyIds = []string{"changed-key"}
			case "created-date":
				api.metadata[0].CreatedDate = aws.Time(created.Add(time.Hour))
			case "missing-account":
				cache.Account = ""
				wantError = "independent encrypted lifecycle cache is not configured"
			case "missing-key":
				cache.KeyARN = ""
				wantError = "independent encrypted lifecycle cache is not configured"
			case "missing-bucket":
				cache.Bucket = ""
				wantError = "independent encrypted lifecycle cache is not configured"
			case "encryption-key", "integrity", "invalid-json":
				wantError = "configuration recovery snapshot could not be read: recovery cache encryption/content proof is invalid"
				object := objects.objects[key]
				switch change {
				case "encryption-key":
					object.key = "wrong-key"
				case "integrity":
					object.body = append(bytes.Clone(object.body), ' ')
				case "invalid-json":
					wantError = "configuration recovery snapshot could not be compared: "
					object.body = []byte("invalid json")
					sum := sha256.Sum256(object.body)
					object.metadata = map[string]string{"sha256": hex.EncodeToString(sum[:])}
				}
				objects.objects[key] = object
			}
			before := objects.objects[key]
			for retry := 0; retry < 3; retry++ {
				gotKey, e := CopyConfiguration(ctx, api, api, cache, operation, []string{"settings"}, []string{"secret"}, key)
				if wantSuccess && (e != nil || gotKey != key) {
					t.Errorf("configuration verification retry %d: key=%q error=%v", retry, gotKey, e)
				}
				if !wantSuccess {
					switch {
					case e == nil:
						t.Errorf("configuration change %q accepted", change)
					case change == "invalid-json":
						if !strings.HasPrefix(e.Error(), wantError) {
							t.Errorf("configuration change %q: got %q, want prefix %q", change, e, wantError)
						}
					default:
						if e.Error() != wantError {
							t.Errorf("configuration change %q: got %q, want %q", change, e, wantError)
						}
					}
				}
				if !reflect.DeepEqual(before, objects.objects[key]) || len(objects.versions[key]) != 1 {
					t.Fatal("verification rewrote the original encrypted object")
				}
			}
			if wantSuccess {
				got, e := cache.Read(ctx, key, int64(len(want)))
				if e != nil || !bytes.Equal(got, want) {
					t.Fatalf("original raw snapshot is no longer readable unchanged: %v", e)
				}
			}
		})
	}
}

func TestConfigurationVerificationPreservesLargeRawSnapshot(t *testing.T) {
	for _, seed := range []string{"existing-raw", "new-copy"} {
		t.Run(seed, func(t *testing.T) {
			ctx := context.Background()
			accessed := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
			api := &rawConfiguration{
				histories: map[string][]ssmTypes.ParameterHistory{},
				metadata: []secretTypes.SecretVersionsListEntry{
					{VersionId: aws.String("older-version"), LastAccessedDate: &accessed},
					{VersionId: aws.String("current-version"), VersionStages: []string{"AWSCURRENT"}},
				},
				values: map[string]*secretsmanager.GetSecretValueOutput{
					"older-version":   {VersionId: aws.String("older-version"), SecretString: aws.String("synthetic-old")},
					"current-version": {VersionId: aws.String("current-version"), SecretString: aws.String("synthetic-current")},
				},
			}
			// 50 parameters with 100 retained 4 KiB values exceed 16 MiB.
			var names []string
			snapshot := map[string]any{}
			for n := 0; n < 50; n++ {
				name := fmt.Sprintf("settings-%d", n)
				names = append(names, name)
				for version := int64(1); version <= 100; version++ {
					api.histories[name] = append(api.histories[name], ssmTypes.ParameterHistory{Name: aws.String(name), Version: version, Value: aws.String(strings.Repeat("a", 4096))})
				}
				snapshot[name] = api.histories[name]
			}
			snapshot["secret"] = []any{
				map[string]any{"metadata": api.metadata[0], "value": api.values["older-version"]},
				map[string]any{"metadata": api.metadata[1], "value": api.values["current-version"]},
			}
			cache := memoryRecovery()
			objects := cache.API.(*encryptedCache)
			operation := strings.Repeat("e", 64)
			key := "backups/large/configuration.json"
			check := func() (string, error) {
				return CopyConfiguration(ctx, api, api, cache, operation, names, []string{"secret"}, key)
			}
			var e error
			if seed == "existing-raw" {
				_, e = cache.Write(ctx, key, snapshot)
			} else {
				_, e = check()
			}
			if e != nil {
				t.Fatal(e)
			}
			original, e := json.Marshal(snapshot)
			if e != nil || len(original) <= 16<<20 {
				t.Fatalf("large raw fixture must exceed 16 MiB: bytes=%d error=%v", len(original), e)
			}
			before := objects.objects[key]
			for _, change := range []string{"unchanged", "access-date-advanced", "access-date-appeared", "access-date-removed", "value-changed"} {
				api.metadata[0].LastAccessedDate = &accessed
				api.metadata[1].LastAccessedDate = nil
				switch change {
				case "access-date-advanced":
					api.metadata[0].LastAccessedDate = aws.Time(accessed.Add(24 * time.Hour))
				case "access-date-appeared":
					api.metadata[1].LastAccessedDate = &accessed
				case "access-date-removed":
					api.metadata[0].LastAccessedDate = nil
				case "value-changed":
					api.histories[names[0]][0].Value = aws.String(strings.Repeat("b", 4096))
				}
				gotKey, e := check()
				if change == "value-changed" {
					if e == nil || e.Error() != "retained configuration differs from current configuration" {
						t.Errorf("large value change: got %v, want configuration difference", e)
					}
				} else if e != nil || gotKey != key {
					t.Errorf("large snapshot %s: key=%q error=%v", change, gotKey, e)
				}
				if !reflect.DeepEqual(before, objects.objects[key]) || len(objects.versions[key]) != 1 {
					t.Fatal("verification rewrote the original large encrypted object")
				}
				got, e := cache.Read(ctx, key, int64(len(original)))
				if e != nil || !bytes.Equal(got, original) {
					t.Fatalf("original large raw snapshot changed or is unreadable: %v", e)
				}
			}
		})
	}
}

type configurationReadFault struct {
	RecoveryObjects
	firstError error
	writes     int
}

func (f *configurationReadFault) GetObject(ctx context.Context, in *s3.GetObjectInput, options ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if f.firstError != nil {
		e := f.firstError
		f.firstError = nil
		return nil, e
	}
	return f.RecoveryObjects.GetObject(ctx, in, options...)
}
func (f *configurationReadFault) PutObject(ctx context.Context, in *s3.PutObjectInput, options ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f.writes++
	return f.RecoveryObjects.PutObject(ctx, in, options...)
}

func TestConfigurationCopyDistinguishesMissingObjectsFromReadFailures(t *testing.T) {
	for _, code := range []string{"NoSuchKey", "NotFound", "AccessDenied", "SlowDown"} {
		t.Run(code, func(t *testing.T) {
			readError := &smithy.GenericAPIError{Code: code}
			cache := memoryRecovery()
			fault := &configurationReadFault{RecoveryObjects: cache.API, firstError: readError}
			cache.API = fault
			api := &preservationConfig{parameter: "synthetic-setting", secret: "synthetic-credential"}
			key, e := CopyConfiguration(context.Background(), api, api, cache, strings.Repeat("e", 64), []string{"settings"}, []string{"secret"})
			if code == "NoSuchKey" || code == "NotFound" {
				if e != nil || key == "" || fault.writes != 1 {
					t.Fatalf("missing snapshot: key=%q writes=%d error=%v", key, fault.writes, e)
				}
			} else if !errors.Is(e, readError) || fault.writes != 0 {
				t.Fatalf("read failure must block writes: writes=%d error=%v", fault.writes, e)
			}
		})
	}
}

func TestConfigurationCopyComparesConcurrentSnapshot(t *testing.T) {
	for _, change := range []string{"access-date-advanced", "access-date-appeared", "access-date-removed", "credential"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			accessed := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
			api := &rawConfiguration{
				parameters: []ssmTypes.ParameterHistory{{Name: aws.String("settings"), Version: 1, Value: aws.String("synthetic-setting")}},
				metadata:   []secretTypes.SecretVersionsListEntry{{VersionId: aws.String("original-version"), LastAccessedDate: &accessed}},
				values:     map[string]*secretsmanager.GetSecretValueOutput{"original-version": {VersionId: aws.String("original-version"), SecretString: aws.String("synthetic-credential")}},
			}
			if change == "access-date-appeared" {
				api.metadata[0].LastAccessedDate = nil
			}
			cache := memoryRecovery()
			objects := cache.API.(*encryptedCache)
			key := "backups/concurrent/configuration.json"
			if _, e := cache.Write(ctx, key, map[string]any{"settings": api.parameters, "secret": []any{map[string]any{"metadata": api.metadata[0], "value": api.values["original-version"]}}}); e != nil {
				t.Fatal(e)
			}
			original := bytes.Clone(objects.objects[key].body)
			before := objects.objects[key]
			switch change {
			case "access-date-advanced", "access-date-appeared":
				api.metadata[0].LastAccessedDate = aws.Time(accessed.Add(24 * time.Hour))
			case "access-date-removed":
				api.metadata[0].LastAccessedDate = nil
			case "credential":
				api.values["original-version"].SecretString = aws.String("changed")
			}
			// The winning snapshot appears after our first read reports absence.
			fault := &configurationReadFault{RecoveryObjects: cache.API, firstError: &s3Types.NoSuchKey{}}
			cache.API = fault
			gotKey, e := CopyConfiguration(ctx, api, api, cache, strings.Repeat("e", 64), []string{"settings"}, []string{"secret"}, key)
			if change == "credential" {
				if e == nil || e.Error() != "retained configuration differs from current configuration" {
					t.Errorf("concurrent credential drift: got %v, want configuration difference", e)
				}
			} else if e != nil || gotKey != key {
				t.Errorf("concurrent timestamp-only change: key=%q error=%v", gotKey, e)
			}
			if fault.writes != 1 || !reflect.DeepEqual(before, objects.objects[key]) || len(objects.versions[key]) != 1 {
				t.Fatal("concurrent snapshot was overwritten or write was not conditional")
			}
			got, e := cache.Read(ctx, key, int64(len(original)))
			if e != nil || !bytes.Equal(got, original) {
				t.Fatalf("winning snapshot is no longer readable unchanged: %v", e)
			}
		})
	}
}
