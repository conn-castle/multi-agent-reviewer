package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/backup"
	btypes "github.com/aws/aws-sdk-go-v2/service/backup/types"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

// These are the relevant response fields from the retained actual AWS
// s3-backup-status.json / s3-recovery-point.json in the 20261030 qualification
// aws-components directory, with synthetic identities. In particular, the job
// has false IsEncrypted and zero size, while its exact point is encrypted.
// Timestamps and size are not completion/encryption proof. EFS uses the same
// response fields and independent vault encryption, not its source key.
func encryptedBackupFixture(t *testing.T, kind string) (Backups, Backup, *backupNative) {
	t.Helper()
	source := "arn:aws:s3:::history"
	if kind == "efs" {
		source = "arn:aws:elasticfilesystem:us-east-1:111122223333:file-system/owned"
	}
	fields := `
		"BackupVaultArn":"arn:aws:backup:us-east-1:111122223333:backup-vault:vault",
		"BackupVaultName":"vault",
		"IamRoleArn":"arn:aws:iam::111122223333:role/backup",
		"RecoveryPointArn":"arn:aws:backup:us-east-1:111122223333:recovery-point:copy",
		"ResourceArn":"` + source + `",
		"ResourceType":"` + strings.ToUpper(kind) + `"`
	n := &backupNative{job: &backup.DescribeBackupJobOutput{}, point: &backup.DescribeRecoveryPointOutput{}}
	if e := json.Unmarshal([]byte(`{"AccountId":"111122223333","BackupJobId":"job","BackupSizeInBytes":0,"IsEncrypted":false,"MessageCategory":"SUCCESS","State":"COMPLETED",`+fields+`}`), n.job); e != nil {
		t.Fatal(e)
	}
	key := "arn:aws:kms:us-east-1:111122223333:key/recovery"
	if e := json.Unmarshal([]byte(`{"BackupSizeInBytes":0,"IsEncrypted":true,"Status":"COMPLETED","EncryptionKeyArn":"`+key+`",`+fields+`}`), n.point); e != nil {
		t.Fatal(e)
	}
	b := Backups{AWS: n, Vault: "vault", Role: aws.ToString(n.job.IamRoleArn), KeyARN: key}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := Backup{ID: strings.Repeat("b", 64), Operation: strings.Repeat("a", 64), Account: "111122223333", Region: "us-east-1", Created: now, Expires: now.AddDate(0, 0, 60), Hold: true, Resources: []BackupResource{{Kind: kind, Source: source, Job: "job", Status: "COPYING"}}}
	return b, m, n
}

type backupProofCase struct {
	name       string
	change     func(*Backups, *Backup, *backupNative)
	usable     bool
	pending    bool
	reconciled bool
	err        bool
}

func backupProofCases() []backupProofCase {
	return []backupProofCase{
		{name: "false job flag and encrypted point", usable: true, reconciled: true},
		{name: "available point", change: func(_ *Backups, _ *Backup, n *backupNative) { n.point.Status = btypes.RecoveryPointStatusAvailable }, usable: true, reconciled: true},
		{name: "available unencrypted point", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.point.Status = btypes.RecoveryPointStatusAvailable
			n.point.IsEncrypted = false
		}, reconciled: true},
		{name: "available wrong key", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.point.Status = btypes.RecoveryPointStatusAvailable
			n.point.EncryptionKeyArn = aws.String("arn:aws:kms:us-east-1:111122223333:key/other")
		}, reconciled: true},
		{name: "creating point", change: func(_ *Backups, _ *Backup, n *backupNative) { n.point.Status = btypes.RecoveryPointStatusCreating }, pending: true},
		{name: "creating point without final encryption fields", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.point.Status = btypes.RecoveryPointStatusCreating
			n.point.IsEncrypted = false
			n.point.EncryptionKeyArn = nil
		}, pending: true},
		{name: "creating point provenance mismatch", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.point.Status = btypes.RecoveryPointStatusCreating
			n.point.ResourceArn = aws.String("arn:aws:s3:::other")
		}, err: true},
		{name: "available point provenance mismatch", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.point.Status = btypes.RecoveryPointStatusAvailable
			n.point.BackupVaultName = aws.String("other")
		}, err: true},
		{name: "true job flag and unencrypted point", change: func(_ *Backups, _ *Backup, n *backupNative) { n.job.IsEncrypted = true; n.point.IsEncrypted = false }, reconciled: true},
		{name: "missing point", change: func(_ *Backups, _ *Backup, n *backupNative) { n.point = nil }, err: true},
		{name: "point not found", change: func(_ *Backups, _ *Backup, n *backupNative) { n.pointErr = &btypes.ResourceNotFoundException{} }, reconciled: true},
		{name: "point access denied", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.pointErr = &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "synthetic denied read"}
		}, err: true},
		{name: "point read unavailable", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.pointErr = errors.New("synthetic recovery point read failure")
		}, err: true},
		{name: "different point", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.point.RecoveryPointArn = aws.String("arn:aws:backup:us-east-1:111122223333:recovery-point:other")
		}, err: true},
		{name: "different source", change: func(_ *Backups, _ *Backup, n *backupNative) { n.point.ResourceArn = aws.String("arn:aws:s3:::other") }, err: true},
		{name: "different resource type", change: func(_ *Backups, _ *Backup, n *backupNative) { n.point.ResourceType = aws.String("RDS") }, err: true},
		{name: "different point vault name", change: func(_ *Backups, _ *Backup, n *backupNative) { n.point.BackupVaultName = aws.String("other") }, err: true},
		{name: "different point vault ARN", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.point.BackupVaultArn = aws.String("arn:aws:backup:us-east-1:111122223333:backup-vault:other")
		}, err: true},
		{name: "different point role", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.point.IamRoleArn = aws.String("arn:aws:iam::111122223333:role/other")
		}, err: true},
		{name: "different point account", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.RecoveryPointArn = aws.String("arn:aws:backup:us-east-1:444455556666:recovery-point:copy")
			n.point.RecoveryPointArn = n.job.RecoveryPointArn
		}, err: true},
		{name: "different point region", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.RecoveryPointArn = aws.String("arn:aws:backup:us-west-1:111122223333:recovery-point:copy")
			n.point.RecoveryPointArn = n.job.RecoveryPointArn
		}, err: true},
		{name: "different point partition", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.RecoveryPointArn = aws.String("arn:aws-cn:backup:us-east-1:111122223333:recovery-point:copy")
			n.point.RecoveryPointArn = n.job.RecoveryPointArn
		}, err: true},
		{name: "different encryption key", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.point.EncryptionKeyArn = aws.String("arn:aws:kms:us-east-1:111122223333:key/other")
		}, reconciled: true},
		{name: "missing encryption key proof", change: func(_ *Backups, _ *Backup, n *backupNative) { n.point.EncryptionKeyArn = nil }, reconciled: true},
		{name: "missing configured key", change: func(b *Backups, _ *Backup, _ *backupNative) { b.KeyARN = "" }, err: true},
		{name: "configured key wrong account", change: func(b *Backups, _ *Backup, _ *backupNative) {
			b.KeyARN = "arn:aws:kms:us-east-1:444455556666:key/recovery"
		}, err: true},
		{name: "configured key wrong region", change: func(b *Backups, _ *Backup, _ *backupNative) {
			b.KeyARN = "arn:aws:kms:us-west-1:111122223333:key/recovery"
		}, err: true},
		{name: "partial point", change: func(_ *Backups, _ *Backup, n *backupNative) { n.point.Status = btypes.RecoveryPointStatusPartial }, reconciled: true},
		{name: "point status absent", change: func(_ *Backups, _ *Backup, n *backupNative) { n.point.Status = "" }, reconciled: true},
		{name: "point status unknown", change: func(_ *Backups, _ *Backup, n *backupNative) { n.point.Status = "UNKNOWN" }, reconciled: true},
		{name: "point issues", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.point.StatusMessage = aws.String("some objects failed")
		}, reconciled: true},
		{name: "completed job with issues", change: func(_ *Backups, _ *Backup, n *backupNative) { n.job.MessageCategory = aws.String("AccessDenied") }, reconciled: true},
		{name: "job category absent", change: func(_ *Backups, _ *Backup, n *backupNative) { n.job.MessageCategory = nil }, reconciled: true},
		{name: "job status message", change: func(_ *Backups, _ *Backup, n *backupNative) { n.job.StatusMessage = aws.String("some objects failed") }, reconciled: true},
		{name: "failed children", change: func(_ *Backups, _ *Backup, n *backupNative) { n.job.ChildJobsInState = map[string]int64{"FAILED": 1} }, reconciled: true},
		{name: "running children", change: func(_ *Backups, _ *Backup, n *backupNative) { n.job.ChildJobsInState = map[string]int64{"RUNNING": 1} }, pending: true},
		{name: "missing child outcomes", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.NumberOfChildJobs = aws.Int64(2)
			n.job.ChildJobsInState = map[string]int64{"COMPLETED": 1}
		}, pending: true},
		{name: "completed children", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.NumberOfChildJobs = aws.Int64(2)
			n.job.ChildJobsInState = map[string]int64{"COMPLETED": 2}
		}, usable: true, reconciled: true},
		{name: "known parent missing total and child states", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.IsParent = true
		}, pending: true},
		{name: "known parent missing total with completed children", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.IsParent = true
			n.job.ChildJobsInState = map[string]int64{"COMPLETED": 2}
		}, pending: true},
		{name: "known parent explicit zero", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.IsParent = true
			n.job.NumberOfChildJobs = aws.Int64(0)
		}, usable: true, reconciled: true},
		{name: "known parent matching completed total", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.IsParent = true
			n.job.NumberOfChildJobs = aws.Int64(2)
			n.job.ChildJobsInState = map[string]int64{"COMPLETED": 2}
		}, usable: true, reconciled: true},
		{name: "known parent failed children missing total", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.IsParent = true
			n.job.ChildJobsInState = map[string]int64{"FAILED": 1}
		}},
		{name: "known parent mixed terminal children missing total", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.IsParent = true
			n.job.ChildJobsInState = map[string]int64{"FAILED": 1, "COMPLETED": 1}
		}},
		{name: "different job ID", change: func(_ *Backups, _ *Backup, n *backupNative) { n.job.BackupJobId = aws.String("other") }, err: true},
		{name: "different job source", change: func(_ *Backups, _ *Backup, n *backupNative) { n.job.ResourceArn = aws.String("arn:aws:s3:::other") }, err: true},
		{name: "different job account", change: func(_ *Backups, _ *Backup, n *backupNative) { n.job.AccountId = aws.String("444455556666") }, err: true},
		{name: "different job vault region", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.BackupVaultArn = aws.String("arn:aws:backup:us-west-1:111122223333:backup-vault:vault")
		}, err: true},
		{name: "different job vault name", change: func(_ *Backups, _ *Backup, n *backupNative) { n.job.BackupVaultName = aws.String("other") }, err: true},
		{name: "different job vault account", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.BackupVaultArn = aws.String("arn:aws:backup:us-east-1:444455556666:backup-vault:vault")
		}, err: true},
		{name: "different job vault resource", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.BackupVaultArn = aws.String("arn:aws:backup:us-east-1:111122223333:backup-vault:other")
		}, err: true},
		{name: "different job role", change: func(_ *Backups, _ *Backup, n *backupNative) {
			n.job.IamRoleArn = aws.String("arn:aws:iam::111122223333:role/other")
		}, err: true},
		{name: "different job type", change: func(_ *Backups, _ *Backup, n *backupNative) { n.job.ResourceType = aws.String("RDS") }, err: true},
		{name: "missing job", change: func(_ *Backups, _ *Backup, n *backupNative) { n.job = nil }, err: true},
		{name: "retained copy changed", change: func(_ *Backups, m *Backup, _ *backupNative) {
			m.Resources[0].Copy = "arn:aws:backup:us-east-1:111122223333:recovery-point:retained"
		}, err: true},
	}
}

// Populate the other coverage and provenance so Usable detects whether this
// particular AWS Backup component can authorize apply, rather than failing on
// an unrelated missing recovery-set field.
func completeOtherBackupCoverage(m *Backup) {
	m.Complete = true
	m.SourceKey, m.BaselineKey, m.CredentialKey = "source", "baseline", "credentials"
	m.ConfigurationKey, m.InventoryKey, m.QueueWatermark = "config", "inventory", "watermark"
	m.Qualification = strings.Repeat("c", 64)
	for kind, status := range map[string]string{"aurora": "available", "dynamodb": "AVAILABLE", "s3": "COMPLETED", "efs": "COMPLETED"} {
		if kind != m.Resources[0].Kind {
			m.Resources = append(m.Resources, BackupResource{Kind: kind, Source: "other-" + kind, Copy: "other-copy-" + kind, Status: status})
		}
	}
}

func TestBackupStepVerifiesExactEncryptedRecoveryPoint(t *testing.T) {
	for _, kind := range []string{"s3", "efs"} {
		for _, tc := range backupProofCases() {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				b, m, n := encryptedBackupFixture(t, kind)
				if tc.change != nil {
					tc.change(&b, &m, n)
				}
				completeOtherBackupCoverage(&m)
				done, e := b.Step(context.Background(), &m, 0)
				if done != tc.usable || (e == nil) != (tc.usable || tc.pending) || (m.Usable() == nil) != tc.usable {
					t.Fatalf("step done=%v error=%v usable=%v receipt=%+v", done, e, m.Usable(), m.Resources[0])
				}
				if tc.pending && m.Resources[0].Status != "COPYING" {
					t.Fatalf("in-progress point was classified as terminal: %+v", m.Resources[0])
				}
				if n.pointErr != nil && !errors.Is(e, n.pointErr) {
					t.Fatalf("lost recovery point failure cause: %v", e)
				}
				if !m.Hold || n.deletes != 0 || n.start != nil {
					t.Fatal("verification changed preservation or started new work")
				}
				if tc.usable && (n.pointRead == nil || aws.ToString(n.pointRead.RecoveryPointArn) != m.Resources[0].Copy || aws.ToString(n.pointRead.BackupVaultName) != b.Vault) {
					t.Fatal("accepted copy without reading its exact point in the configured vault")
				}
			})
		}
	}
}

type emptyBackupReconciliationStore struct{ maintenance.API }

func (emptyBackupReconciliationStore) Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	return &dynamodb.QueryOutput{}, nil
}

func TestBackupReconcileUsesSameRecoveryPointProof(t *testing.T) {
	for _, kind := range []string{"s3", "efs"} {
		for _, tc := range backupProofCases() {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				b, m, n := encryptedBackupFixture(t, kind)
				if tc.change != nil {
					tc.change(&b, &m, n)
				}
				completeOtherBackupCoverage(&m)
				// Only this component owns native work in this boundary fixture.
				for i := 1; i < len(m.Resources); i++ {
					m.Resources[i].Job = ""
				}
				a := &AWS{Store: Store{API: emptyBackupReconciliationStore{}}, Backups: b}
				o := &Operation{ID: m.Operation, Source: Binding{Account: m.Account, Region: m.Region}, Backup: &m, Cancel: true, Hold: true}
				done, e := a.Reconcile(context.Background(), o)
				if done != tc.reconciled || (e != nil) != tc.err || (m.Usable() == nil) != tc.usable {
					t.Fatalf("reconcile done=%v error=%v usable=%v receipt=%+v", done, e, m.Usable(), m.Resources[0])
				}
				if !o.Hold || !m.Hold || n.deletes != 0 || n.start != nil {
					t.Fatal("reconciliation released holds or changed native work")
				}
				if tc.pending && m.Resources[0].Status != "COPYING" {
					t.Fatalf("in-progress point was classified as terminal: %+v", m.Resources[0])
				}
				if tc.err && n.pointErr != nil && !errors.Is(e, n.pointErr) {
					t.Fatalf("lost recovery point failure cause: %v", e)
				}
			})
		}
	}
}

func TestNewAWSUsesCanonicalLifecycleRecoveryKey(t *testing.T) {
	a := NewAWS(syntheticConfig(""), func(name string) string {
		return map[string]string{"MAR_LIFECYCLE_KEY": "arn:aws:kms:us-east-1:111122223333:key/recovery", "MAR_LIFECYCLE_VAULT": "vault", "MAR_BACKUP_ROLE": "arn:aws:iam::111122223333:role/backup"}[name]
	})
	if a.Backups.KeyARN == "" || a.Backups.KeyARN != a.Cache.KeyARN {
		t.Fatal("native backup verifier did not receive the canonical lifecycle key")
	}
}

func TestBackupCancellationWaitsForTerminationAndRetainsCopyReceipts(t *testing.T) {
	for _, scenario := range []string{"encrypted", "available", "creating", "point-not-found", "point-access-denied", "unencrypted", "wrong-key", "issues", "failed-child", "running", "running-child", "missing-child", "point-error", "point-mismatch", "unknown-state", "failed", "parent-total-unknown", "parent-completed-total-unknown", "parent-failed-child-total-unknown", "parent-failed-total-unknown", "parent-explicit-zero"} {
		t.Run(scenario, func(t *testing.T) {
			store, _ := localStore(t)
			ctx := context.Background()
			b, m, n := encryptedBackupFixture(t, "s3")
			canCancel, usable, wantError := true, false, false
			switch scenario {
			case "encrypted":
				usable = true
			case "available":
				n.point.Status = btypes.RecoveryPointStatusAvailable
				usable = true
			case "creating":
				n.point.Status = btypes.RecoveryPointStatusCreating
				canCancel = false
			case "point-not-found":
				n.pointErr = &btypes.ResourceNotFoundException{Message: aws.String("synthetic point is absent")}
			case "point-access-denied":
				n.pointErr = &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "synthetic denied read"}
				canCancel, wantError = false, true
			case "unencrypted":
				n.job.IsEncrypted = true
				n.point.IsEncrypted = false
			case "wrong-key":
				n.point.EncryptionKeyArn = aws.String("arn:aws:kms:us-east-1:111122223333:key/other")
			case "issues":
				n.job.MessageCategory = aws.String("AccessDenied")
			case "failed-child":
				n.job.ChildJobsInState = map[string]int64{"FAILED": 1}
			case "running":
				n.job.State = btypes.BackupJobStateRunning
				canCancel = false
			case "running-child":
				n.job.ChildJobsInState = map[string]int64{"RUNNING": 1}
				canCancel = false
			case "missing-child":
				n.job.NumberOfChildJobs = aws.Int64(1)
				canCancel = false
			case "point-error":
				n.pointErr = errors.New("synthetic read failure")
				canCancel, wantError = false, true
			case "point-mismatch":
				n.point.ResourceArn = aws.String("arn:aws:s3:::other")
				canCancel, wantError = false, true
			case "unknown-state":
				n.job.State = "UNRECOGNIZED"
				canCancel, wantError = false, true
			case "failed":
				n.job.State = btypes.BackupJobStateFailed
			case "parent-total-unknown":
				n.job.IsParent = true
				canCancel = false
			case "parent-completed-total-unknown":
				n.job.IsParent = true
				n.job.ChildJobsInState = map[string]int64{"COMPLETED": 1}
				canCancel = false
			case "parent-failed-child-total-unknown":
				n.job.IsParent = true
				n.job.ChildJobsInState = map[string]int64{"FAILED": 1}
				canCancel = false
			case "parent-failed-total-unknown":
				n.job.IsParent = true
				n.job.State = btypes.BackupJobStateFailed
				canCancel = false
			case "parent-explicit-zero":
				n.job.IsParent = true
				n.job.NumberOfChildJobs = aws.Int64(0)
				usable = true
			}
			// Keep an older copy in the same manifest, plus an independently
			// held manifest: neither may be replaced by current reconciliation.
			oldCopy := BackupResource{Kind: "s3", Source: m.Resources[0].Source, Copy: "arn:aws:backup:us-east-1:111122223333:recovery-point:old", Status: "INCOMPLETE", Superseded: true}
			m.Resources = append(m.Resources, oldCopy)
			independent := m
			independent.ID, independent.Operation = strings.Repeat("d", 64), strings.Repeat("e", 64)
			if e := store.Record(ctx, "backup/"+independent.ID, independent, nil); e != nil {
				t.Fatal(e)
			}
			before, e := store.Read(ctx)
			if e != nil {
				t.Fatal(e)
			}
			after := before
			after.AdmissionOpen, after.WritersOpen = false, false
			after.Operation = &Operation{ID: m.Operation, Execution: "owned", Source: before.Binding, Phase: "backup_failed", Cancel: true, Hold: true, PreviousAdmission: true, PreviousWriters: true, Backup: &m}
			if e = store.Save(ctx, before, after); e != nil {
				t.Fatal(e)
			}
			a := &AWS{Store: store, Backups: b}
			worker := Worker{Controller: Controller{Store: store}, Tasks: a}
			result, e := worker.Tick(ctx, Tick{Operation: m.Operation, Execution: "owned"})
			if (e != nil) != wantError || result.Done != canCancel {
				t.Fatalf("cancel done=%v error=%v", result.Done, e)
			}
			saved, e := store.Read(ctx)
			if e != nil {
				t.Fatal(e)
			}
			if saved.AdmissionOpen != canCancel || saved.WritersOpen != canCancel || saved.Operation.Hold == canCancel || saved.Operation.Backup.Hold == canCancel || saved.Operation.ApplyStarted {
				t.Fatalf("cancel changed admission/hold before native termination: %+v", saved)
			}
			if canCancel && (saved.Operation.Phase != "canceled" || (saved.Operation.Backup.Resources[0].Status == "COMPLETED") != usable) {
				t.Fatalf("cancellation misclassified usable recovery copy: %+v", saved.Operation)
			}
			var held, current Backup
			if e = store.get(ctx, "backup/"+independent.ID, &held); e != nil || !held.Hold || fingerprint(held) != fingerprint(independent) {
				t.Fatalf("independent held backup changed: %v %+v", e, held)
			}
			if e = store.get(ctx, "backup/"+m.ID, &current); e != nil || current.Resources[1] != oldCopy {
				t.Fatalf("older copy receipt was lost: %v %+v", e, current)
			}
			if canCancel && current.Resources[0].Copy != aws.ToString(n.job.RecoveryPointArn) {
				t.Fatal("cancellation lost the exact current native copy receipt")
			}
			if n.deletes != 0 || n.start != nil {
				t.Fatal("cancellation deleted retained copies or started new work")
			}
		})
	}
}

func TestBackupWorkerWaitsForCreatingPointAndRetriesDefinitivelyMissingPoint(t *testing.T) {
	for _, scenario := range []string{"creating", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			store, _ := localStore(t)
			ctx := context.Background()
			b, m, n := encryptedBackupFixture(t, "s3")
			// Observe the original public request's replay token, so retry must
			// actually issue a different request rather than resume that job.
			m.Resources[0].Job = ""
			if done, e := b.Step(ctx, &m, 0); done || e != nil {
				t.Fatalf("original backup start: %v %v", done, e)
			}
			oldToken := aws.ToString(n.start.IdempotencyToken)
			n.start = nil
			completeOtherBackupCoverage(&m)
			m.Resources[0].Copy = aws.ToString(n.job.RecoveryPointArn)
			original := m.Resources[0]
			before, e := store.Read(ctx)
			if e != nil {
				t.Fatal(e)
			}
			o := &Operation{ID: m.Operation, Execution: "owned", Source: before.Binding, Phase: "backup", Hold: true, Backup: &m, BaselineKey: "baseline", Native: map[string]string{"efs-baseline": "credentials"}}
			o.Target.Worker.Key = "worker"
			if scenario == "creating" {
				n.point.Status = btypes.RecoveryPointStatusCreating
			} else {
				n.pointErr = &btypes.ResourceNotFoundException{Message: aws.String("synthetic point is absent")}
				o.Predecessor, o.Attempt = "prior", 2
				o.Native["retry-backup"] = "true"
			}
			a := &AWS{Store: store, Backups: b, Cache: memoryRecovery()}
			if _, e = a.Cache.Write(ctx, sourceKey(o), SourceInventory{}); e != nil {
				t.Fatal(e)
			}
			after := before
			after.AdmissionOpen, after.WritersOpen, after.Operation = false, false, o
			if e = store.Save(ctx, before, after); e != nil {
				t.Fatal(e)
			}
			worker := Worker{Controller: Controller{Store: store}, Tasks: a}
			if result, e := worker.Tick(ctx, Tick{Operation: o.ID, Execution: o.Execution}); e != nil || result.Done || result.Failed {
				t.Fatalf("backup tick: %+v %v", result, e)
			}
			saved, e := store.Read(ctx)
			if e != nil {
				t.Fatal(e)
			}
			if saved.Operation.Phase != "backup" || saved.AdmissionOpen || saved.WritersOpen || !saved.Operation.Hold || !saved.Operation.Backup.Hold || saved.Operation.ApplyStarted || saved.Operation.Backup.Resources[0].Status != "COPYING" {
				t.Fatalf("backup bypassed proof or lost holds: %+v", saved)
			}
			current := saved.Operation.Backup
			if scenario == "missing" {
				retained := current.Resources[len(current.Resources)-1]
				if len(current.Resources) != len(m.Resources)+1 || !retained.Superseded || retained.Status != "INCOMPLETE" || retained.Copy != original.Copy || retained.Job != original.Job || current.Complete || current.Usable() == nil {
					t.Fatalf("missing copy was promoted or lost during retry: %+v", current)
				}
				if n.start == nil || aws.ToString(n.start.IdempotencyToken) == oldToken || aws.ToString(n.start.ResourceArn) != original.Source || aws.ToString(n.start.BackupVaultName) != b.Vault || saved.Operation.Native["reconciled-execution"] != o.Execution {
					t.Fatal("retry did not reconcile the predecessor and start a distinct exact replacement")
				}
			} else {
				if n.start != nil || len(current.Resources) != len(m.Resources) || current.Resources[0].Copy != original.Copy || current.Usable() == nil {
					t.Fatal("creating point was replaced, lost or made usable")
				}
				// Once this exact copy is AVAILABLE, a subsequent tick verifies
				// it and normal progression reaches planning without a retry.
				n.point.Status = btypes.RecoveryPointStatusAvailable
				for range 2 {
					if _, e = worker.Tick(ctx, Tick{Operation: o.ID, Execution: o.Execution}); e != nil {
						t.Fatal(e)
					}
				}
				saved, e = store.Read(ctx)
				if e != nil || saved.Operation.Phase != "plan" || saved.Operation.Backup.Usable() != nil || n.start != nil || saved.AdmissionOpen || saved.WritersOpen || !saved.Operation.Backup.Hold {
					t.Fatalf("ready copy did not safely advance to planning: %v %+v", e, saved)
				}
			}
			if n.deletes != 0 {
				t.Fatal("backup verification deleted a retained copy")
			}
		})
	}
}

func TestKnownParentMissingTotalWaitsForSameJobProof(t *testing.T) {
	for _, kind := range []string{"s3", "efs"} {
		for _, observed := range []string{"no children", "completed children"} {
			t.Run(kind+"/"+observed, func(t *testing.T) {
				b, m, n := encryptedBackupFixture(t, kind)
				completeOtherBackupCoverage(&m)
				n.job.IsParent = true
				if observed == "completed children" {
					n.job.ChildJobsInState = map[string]int64{"COMPLETED": 2}
				}
				originalJob := m.Resources[0].Job
				done, err := b.Step(context.Background(), &m, 0)
				if done || err != nil || m.Usable() == nil || m.Resources[0].Status != "COPYING" || n.pointRead != nil {
					t.Fatalf("omitted parent total authorized or failed a copy: done=%v error=%v receipt=%+v", done, err, m.Resources[0])
				}
				pending := fingerprint(m.Resources)
				m.retryComponents(2)
				if fingerprint(m.Resources) != pending || m.Resources[0].Job != originalJob || n.start != nil || n.deletes != 0 || !m.Hold {
					t.Fatal("missing total replaced the held job/copy")
				}
				a := &AWS{Store: Store{API: emptyBackupReconciliationStore{}}, Backups: b}
				o := &Operation{ID: m.Operation, Source: Binding{Account: m.Account, Region: m.Region}, Backup: &m, Cancel: true, Hold: true}
				if done, err = a.Reconcile(context.Background(), o); done || err != nil || m.Usable() == nil || m.Resources[0].Job != originalJob || !o.Hold || !m.Hold {
					t.Fatalf("omitted parent total authorized cancellation: done=%v error=%v", done, err)
				}
				n.job.NumberOfChildJobs = aws.Int64(2)
				n.job.ChildJobsInState = map[string]int64{"COMPLETED": 2}
				// Child accounting alone cannot replace the exact point's key proof.
				n.point.EncryptionKeyArn = aws.String("arn:aws:kms:us-east-1:111122223333:key/other")
				if done, err = b.Step(context.Background(), &m, 0); done || !errors.Is(err, errUnusableBackup) || m.Usable() == nil {
					t.Fatalf("reported child total bypassed point encryption: done=%v error=%v", done, err)
				}
				n.point.EncryptionKeyArn = aws.String(b.KeyARN)
				if done, err = b.Step(context.Background(), &m, 0); !done || err != nil || m.Usable() != nil || m.Resources[0].Job != originalJob || m.Resources[0].Copy != aws.ToString(n.job.RecoveryPointArn) || n.pointRead == nil || n.start != nil || n.deletes != 0 {
					t.Fatalf("same exact encrypted point did not become usable: done=%v error=%v receipt=%+v", done, err, m.Resources[0])
				}
				if done, err = a.Reconcile(context.Background(), o); !done || err != nil || !o.Hold || !m.Hold {
					t.Fatalf("known complete accounting did not reconcile: done=%v error=%v", done, err)
				}
			})
		}
	}
}

func TestKnownParentFailedChildrenNeedTotalBeforeCancellation(t *testing.T) {
	for _, kind := range []string{"s3", "efs"} {
		for _, state := range []string{"FAILED", "ABORTED", "EXPIRED", "PARTIAL"} {
			t.Run(kind+"/"+state, func(t *testing.T) {
				b, m, n := encryptedBackupFixture(t, kind)
				completeOtherBackupCoverage(&m)
				n.job.IsParent = true
				n.job.ChildJobsInState = map[string]int64{state: 1, "COMPLETED": 1}
				done, err := b.Step(context.Background(), &m, 0)
				if done || !errors.Is(err, errUnusableBackup) || m.Resources[0].Status != "INCOMPLETE" || m.Usable() == nil {
					t.Fatalf("unknown total hid terminal child failure: done=%v error=%v", done, err)
				}
				a := &AWS{Store: Store{API: emptyBackupReconciliationStore{}}, Backups: b}
				o := &Operation{ID: m.Operation, Source: Binding{Account: m.Account, Region: m.Region}, Backup: &m, Cancel: true, Hold: true}
				if done, err = a.Reconcile(context.Background(), o); done || err != nil || m.Resources[0].Status != "INCOMPLETE" || m.Usable() == nil || !o.Hold || !m.Hold {
					t.Fatalf("terminal children with unknown siblings released cancellation: done=%v error=%v", done, err)
				}
				n.job.NumberOfChildJobs = aws.Int64(2)
				if done, err = a.Reconcile(context.Background(), o); !done || err != nil || m.Usable() == nil || n.deletes != 0 || n.start != nil || !o.Hold || !m.Hold {
					t.Fatalf("known terminal sibling accounting did not reconcile safely: done=%v error=%v", done, err)
				}
			})
		}
	}
}
