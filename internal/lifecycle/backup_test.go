package lifecycle

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/backup"
	btypes "github.com/aws/aws-sdk-go-v2/service/backup/types"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

type backupNative struct {
	BackupAPI
	job     *backup.DescribeBackupJobOutput
	tags    map[string]string
	deletes int
	start   *backup.StartBackupJobInput
}

func (n *backupNative) StartBackupJob(_ context.Context, in *backup.StartBackupJobInput, _ ...func(*backup.Options)) (*backup.StartBackupJobOutput, error) {
	n.start = in
	return &backup.StartBackupJobOutput{BackupJobId: aws.String("job")}, nil
}
func (n *backupNative) DescribeBackupJob(context.Context, *backup.DescribeBackupJobInput, ...func(*backup.Options)) (*backup.DescribeBackupJobOutput, error) {
	return n.job, nil
}
func (n *backupNative) ListTags(context.Context, *backup.ListTagsInput, ...func(*backup.Options)) (*backup.ListTagsOutput, error) {
	return &backup.ListTagsOutput{Tags: n.tags}, nil
}
func (n *backupNative) DeleteRecoveryPoint(context.Context, *backup.DeleteRecoveryPointInput, ...func(*backup.Options)) (*backup.DeleteRecoveryPointOutput, error) {
	n.deletes++
	return &backup.DeleteRecoveryPointOutput{}, nil
}
func TestPartialNativeBackupCannotAuthorizeApply(t *testing.T) {
	ctx := context.Background()
	native := &backupNative{}
	b := Backups{AWS: native, Vault: "vault", Role: "backup-role"}
	m := Backup{Operation: strings.Repeat("a", 64), Account: "111122223333", Resources: []BackupResource{{Kind: "s3", Source: "arn:aws:s3:::history"}}}
	done, e := b.Step(ctx, &m, 0)
	if e != nil || done {
		t.Fatalf("start=%v %v", done, e)
	}
	if native.start.Lifecycle != nil {
		t.Fatal("provider lifecycle could expire a held recovery point")
	}
	if aws.ToString(native.start.IdempotencyToken) == "" {
		t.Fatal("backup started without a replay identity")
	}
	native.job = &backup.DescribeBackupJobOutput{BackupJobId: aws.String("job"), AccountId: aws.String(m.Account), ResourceArn: aws.String(m.Resources[0].Source), BackupVaultName: aws.String("vault"), State: btypes.BackupJobStateCompleted, MessageCategory: aws.String("AccessDenied"), IsEncrypted: true, RecoveryPointArn: aws.String("copy")}
	if done, e = b.Step(ctx, &m, 0); e == nil || done {
		t.Fatal("completed-with-issues was accepted")
	}
	native.job.MessageCategory = aws.String("SUCCESS")
	native.job.ChildJobsInState = map[string]int64{"FAILED": 1}
	if done, e = b.Step(ctx, &m, 0); e == nil || done {
		t.Fatal("failed objects/child jobs were accepted")
	}
	native.job.ChildJobsInState = nil
	if done, e = b.Step(ctx, &m, 0); e != nil || !done {
		t.Fatalf("complete native receipt=%v %v", done, e)
	}
	if m.Usable() == nil {
		t.Fatal("one component was called a complete recovery set")
	}
}
func TestExpiryProtectsHoldsAndOnlyDeletesOwnedCopies(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	id := strings.Repeat("a", 64)
	resource := "arn:aws:backup:us-east-1:111122223333:recovery-point:copy"
	source := "arn:aws:s3:::history"
	native := &backupNative{tags: map[string]string{"mar:managed-backup": "lifecycle-v1", "mar:operation": id, "mar:source": source}}
	b := Backups{AWS: native, Vault: "vault"}
	m := Backup{Operation: id, Account: "111122223333", Region: "us-east-1", Created: created, Expires: created.AddDate(0, 0, 60), Hold: true, Resources: []BackupResource{{Kind: "s3", Source: source, Copy: resource}}}
	if e := b.Expire(context.Background(), &m, created.AddDate(0, 0, 200), false); e != nil || native.deletes != 0 {
		t.Fatal("held copy expired")
	}
	m.Hold = false
	if e := b.Expire(context.Background(), &m, m.Expires, true); e != nil || native.deletes != 0 {
		t.Fatal("unresolved operation copy expired")
	}
	if e := b.Expire(context.Background(), &m, m.Expires.Add(-time.Second), false); e != nil || native.deletes != 0 {
		t.Fatal("copy expired before day 60")
	}
	native.tags["mar:operation"] = "another"
	if e := b.Expire(context.Background(), &m, m.Expires, false); e == nil || native.deletes != 0 {
		t.Fatal("unowned copy was deleted")
	}
	native.tags["mar:operation"] = id
	if e := b.Expire(context.Background(), &m, m.Expires, false); e != nil || native.deletes != 1 || !m.Resources[0].Deleted {
		t.Fatalf("owned expiry=%d %v", native.deletes, e)
	}
	if e := b.Expire(context.Background(), &m, m.Expires, false); e != nil || native.deletes != 1 {
		t.Fatal("confirmed deletion was repeated")
	}
}

type unknownDynamoBackup struct {
	DynamoBackups
	creates int
}

func (n *unknownDynamoBackup) ListBackups(context.Context, *dynamodb.ListBackupsInput, ...func(*dynamodb.Options)) (*dynamodb.ListBackupsOutput, error) {
	return &dynamodb.ListBackupsOutput{}, nil
}
func (n *unknownDynamoBackup) CreateBackup(context.Context, *dynamodb.CreateBackupInput, ...func(*dynamodb.Options)) (*dynamodb.CreateBackupOutput, error) {
	n.creates++
	return nil, errors.New("response lost after native creation")
}
func TestUnknownDynamoBackupStartNeverCreatesSecondCopy(t *testing.T) {
	native := &unknownDynamoBackup{}
	registered := false
	b := Backups{Dynamo: native, BeforeEffect: func(_ context.Context, m *Backup) error { registered = m.Resources[0].Job != ""; return nil }}
	m := Backup{Operation: strings.Repeat("a", 64), Resources: []BackupResource{{Kind: "dynamodb", Source: "arn:aws:dynamodb:us-east-1:111122223333:table/settings", Name: "settings"}}}
	if _, e := b.Step(context.Background(), &m, 0); e == nil || !registered || native.creates != 1 {
		t.Fatal("unknown native start was not registered before the effect")
	}
	if _, e := b.Step(context.Background(), &m, 0); e == nil || native.creates != 1 {
		t.Fatal("ambiguous response created another backup")
	}
}

func TestBackupManifestRequiresEveryOwnedComponentCopy(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := Backup{Operation: strings.Repeat("a", 64), Account: "111122223333", Region: "us-east-1", Created: now, Expires: now.AddDate(0, 0, 60), Complete: true, SourceKey: "source", BaselineKey: "sql", CredentialKey: "efs", ConfigurationKey: "configuration", InventoryKey: "all-versions", QueueWatermark: "watermark", Qualification: strings.Repeat("b", 64), Resources: []BackupResource{{Kind: "aurora", Source: "cluster", Copy: "snapshot", Status: "available"}, {Kind: "dynamodb", Source: "table1", Copy: "backup1", Status: "AVAILABLE"}, {Kind: "dynamodb", Source: "table2", Copy: "", Status: "CREATING"}, {Kind: "efs", Source: "filesystem", Copy: "efs-point", Status: "COMPLETED"}, {Kind: "s3", Source: "bucket", Copy: "s3-point", Status: "COMPLETED"}}}
	if m.Usable() == nil {
		t.Fatal("one incomplete DynamoDB table was hidden by another complete table")
	}
	m.Resources[2].Copy = "backup2"
	m.Resources[2].Status = "AVAILABLE"
	if e := m.Usable(); e != nil {
		t.Fatal(e)
	}
}

type lostDeleteBackup struct {
	*backupNative
	gone bool
}

func (n *lostDeleteBackup) DeleteRecoveryPoint(context.Context, *backup.DeleteRecoveryPointInput, ...func(*backup.Options)) (*backup.DeleteRecoveryPointOutput, error) {
	n.deletes++
	n.gone = true
	return nil, errors.New("response lost after deleting exact owned copy")
}
func (n *lostDeleteBackup) ListTags(ctx context.Context, in *backup.ListTagsInput, opts ...func(*backup.Options)) (*backup.ListTagsOutput, error) {
	if n.gone {
		return nil, &btypes.ResourceNotFoundException{}
	}
	return n.backupNative.ListTags(ctx, in, opts...)
}
func TestExpiryReconcilesLostDeleteOnlyAfterPersistedOwnershipAuthorization(t *testing.T) {
	id := strings.Repeat("a", 64)
	source := "arn:aws:s3:::history"
	native := &lostDeleteBackup{backupNative: &backupNative{tags: map[string]string{"mar:managed-backup": "lifecycle-v1", "mar:operation": id, "mar:source": source}}}
	created := time.Now().UTC().AddDate(0, 0, -61)
	m := Backup{ID: id, Operation: id, Account: "111122223333", Region: "us-east-1", Created: created, Expires: created.AddDate(0, 0, 60), Resources: []BackupResource{{Kind: "s3", Source: source, Copy: "arn:aws:backup:us-east-1:111122223333:recovery-point:owned"}}}
	b := Backups{AWS: native, Vault: "owned-vault", BeforeDelete: func(_ context.Context, current *Backup, index int) error {
		current.Resources[index].DeleteAuthorized = true
		return nil
	}}
	if e := b.Expire(context.Background(), &m, time.Now(), false); e == nil || !m.Resources[0].DeleteAuthorized || m.Resources[0].Deleted {
		t.Fatal("ambiguous delete was not retained for reconciliation")
	}
	if e := b.Expire(context.Background(), &m, time.Now(), false); e != nil || !m.Resources[0].Deleted || native.deletes != 1 {
		t.Fatalf("lost delete did not reconcile safely: %v %+v", e, m)
	}
	m.Resources[0].Deleted = false
	m.Resources[0].DeleteAuthorized = false
	if e := b.Expire(context.Background(), &m, time.Now(), false); e == nil {
		t.Fatal("missing copy without durable authorization was treated as owned deletion")
	}
}

type retryComponentNative struct {
	*backupNative
	jobs map[string]*backup.DescribeBackupJobOutput
}

func (n retryComponentNative) DescribeBackupJob(_ context.Context, in *backup.DescribeBackupJobInput, _ ...func(*backup.Options)) (*backup.DescribeBackupJobOutput, error) {
	return n.jobs[aws.ToString(in.BackupJobId)], nil
}
func TestBackupRetryPreservesCompleteCopiesAndRetainsEarlierIncompleteCopy(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	native := &backupNative{job: &backup.DescribeBackupJobOutput{AccountId: aws.String("111122223333"), ResourceArn: aws.String("arn:aws:s3:::history"), BackupVaultName: aws.String("vault"), State: btypes.BackupJobStateCompleted, MessageCategory: aws.String("AccessDenied"), IsEncrypted: true, RecoveryPointArn: aws.String("arn:aws:backup:us-east-1:111122223333:recovery-point:incomplete")}}
	efsSource := "arn:aws:elasticfilesystem:us-east-1:111122223333:file-system/owned"
	efsCopy := "arn:aws:backup:us-east-1:111122223333:recovery-point:complete-efs"
	m := Backup{ID: strings.Repeat("b", 64), Operation: strings.Repeat("a", 64), Resources: []BackupResource{{Kind: "s3", Name: "history", Source: "arn:aws:s3:::history", Job: "old-job", Status: "COPYING"}, {Kind: "efs", Source: efsSource, Job: "efs-job", Status: "COPYING"}}}
	jobs := retryComponentNative{backupNative: native, jobs: map[string]*backup.DescribeBackupJobOutput{"old-job": native.job, "efs-job": {AccountId: aws.String("111122223333"), ResourceArn: aws.String(efsSource), BackupVaultName: aws.String("vault"), State: btypes.BackupJobStateCompleted, MessageCategory: aws.String("SUCCESS"), IsEncrypted: true, RecoveryPointArn: aws.String(efsCopy)}}}
	a := &AWS{Store: store, Backups: Backups{AWS: jobs, Vault: "vault"}}
	o := &Operation{ID: m.Operation, Source: Binding{Account: "111122223333"}, Backup: &m, Native: map[string]string{}}
	// Native reconciliation proves termination and preserves the complete EFS receipt.
	if done, e := a.Reconcile(ctx, o); e != nil || !done {
		t.Fatalf("native partial reconciliation %v %v", done, e)
	}
	if m.Resources[0].Status != "INCOMPLETE" {
		t.Fatal("COMPLETED with issues became a usable copy during reconciliation")
	}
	oldIdentity := resourceBackupName(m.ID, m.Resources[0], 0)
	m.retryComponents(2)
	if len(m.Resources) != 3 || m.Resources[1].Copy != efsCopy || !m.Resources[2].Superseded || m.Resources[2].Copy != aws.ToString(native.job.RecoveryPointArn) {
		t.Fatalf("retry lost complete/partial copy evidence: %+v", m.Resources)
	}
	if resourceBackupName(m.ID, m.Resources[2], 2) != oldIdentity {
		t.Fatal("retained incomplete copy lost its original expiry identity")
	}
	if resourceBackupName(m.ID, m.Resources[0], 0) == oldIdentity {
		t.Fatal("retry reused a terminal failed native request")
	}
	if done, e := a.Backups.Step(ctx, &m, 0); e != nil || done || native.start == nil {
		t.Fatalf("failed component was not retried: %v %v", done, e)
	}
	if m.Resources[1].Copy != efsCopy {
		t.Fatal("retry replaced an already complete recovery copy")
	}
}
