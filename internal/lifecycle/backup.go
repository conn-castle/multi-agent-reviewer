package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/backup"
	btypes "github.com/aws/aws-sdk-go-v2/service/backup/types"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rtypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
)

type Backup struct {
	SourceKey        string           `json:"source_key"`
	BaselineKey      string           `json:"baseline_key"`
	CredentialKey    string           `json:"credential_key"`
	ID               string           `json:"id"`
	Operation        string           `json:"operation"`
	Account          string           `json:"account"`
	Region           string           `json:"region"`
	Created          time.Time        `json:"created"`
	Expires          time.Time        `json:"expires"`
	Hold             bool             `json:"hold"`
	Complete         bool             `json:"complete"`
	Resources        []BackupResource `json:"resources"`
	ConfigurationKey string           `json:"configuration_key"`
	InventoryKey     string           `json:"inventory_key"`
	QueueWatermark   string           `json:"queue_watermark"`
	Qualification    string           `json:"qualification"`
	CacheExpired     bool             `json:"cache_expired,omitempty"`
}
type BackupResource struct {
	Identity         string `json:"identity,omitempty"`
	IdentityIndex    int    `json:"identity_index,omitempty"`
	Superseded       bool   `json:"superseded,omitempty"`
	Kind             string `json:"kind"`
	Source           string `json:"source"`
	Name             string `json:"name"`
	Job              string `json:"job"`
	Copy             string `json:"copy"`
	Status           string `json:"status"`
	Deleted          bool   `json:"deleted"`
	DeleteAuthorized bool   `json:"delete_authorized,omitempty"`
	Requested        bool   `json:"requested,omitempty"`
}
type BackupAPI interface {
	StartBackupJob(context.Context, *backup.StartBackupJobInput, ...func(*backup.Options)) (*backup.StartBackupJobOutput, error)
	DescribeBackupJob(context.Context, *backup.DescribeBackupJobInput, ...func(*backup.Options)) (*backup.DescribeBackupJobOutput, error)
	DescribeRecoveryPoint(context.Context, *backup.DescribeRecoveryPointInput, ...func(*backup.Options)) (*backup.DescribeRecoveryPointOutput, error)
	ListTags(context.Context, *backup.ListTagsInput, ...func(*backup.Options)) (*backup.ListTagsOutput, error)
	DeleteRecoveryPoint(context.Context, *backup.DeleteRecoveryPointInput, ...func(*backup.Options)) (*backup.DeleteRecoveryPointOutput, error)
}
type RDSAPI interface {
	CreateDBClusterSnapshot(context.Context, *rds.CreateDBClusterSnapshotInput, ...func(*rds.Options)) (*rds.CreateDBClusterSnapshotOutput, error)
	DescribeDBClusterSnapshots(context.Context, *rds.DescribeDBClusterSnapshotsInput, ...func(*rds.Options)) (*rds.DescribeDBClusterSnapshotsOutput, error)
	DeleteDBClusterSnapshot(context.Context, *rds.DeleteDBClusterSnapshotInput, ...func(*rds.Options)) (*rds.DeleteDBClusterSnapshotOutput, error)
	ListTagsForResource(context.Context, *rds.ListTagsForResourceInput, ...func(*rds.Options)) (*rds.ListTagsForResourceOutput, error)
}
type DynamoBackups interface {
	CreateBackup(context.Context, *dynamodb.CreateBackupInput, ...func(*dynamodb.Options)) (*dynamodb.CreateBackupOutput, error)
	ListBackups(context.Context, *dynamodb.ListBackupsInput, ...func(*dynamodb.Options)) (*dynamodb.ListBackupsOutput, error)
	DescribeBackup(context.Context, *dynamodb.DescribeBackupInput, ...func(*dynamodb.Options)) (*dynamodb.DescribeBackupOutput, error)
	DeleteBackup(context.Context, *dynamodb.DeleteBackupInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteBackupOutput, error)
}
type Backups struct {
	AWS          BackupAPI
	RDS          RDSAPI
	Dynamo       DynamoBackups
	Vault, Role  string
	KeyARN       string
	BeforeEffect func(context.Context, *Backup) error
	BeforeDelete func(context.Context, *Backup, int) error
}

func NewBackup(o Operation, resources []BackupResource, now time.Time) Backup {
	return Backup{Operation: o.ID, Account: o.Source.Account, Region: o.Source.Region, Created: now, Expires: now.AddDate(0, 0, 60), Hold: true, Resources: resources, Qualification: fingerprint(o.Target.Compatibility.Restore)}
}
func backupName(operation string, index int) string {
	return fmt.Sprintf("mar-%s-%d", fingerprint(operation)[:48], index)
}

// Step advances one native component. Native identities are deterministic or
// idempotent before effects, so retries never silently create a different copy.
// The caller must save the returned receipt before advancing another component.
func (b Backups) Step(ctx context.Context, m *Backup, index int) (bool, error) {
	if index < 0 || index >= len(m.Resources) || m.Operation == "" {
		return false, errors.New("backup manifest identity is invalid")
	}
	r := &m.Resources[index]
	backupID := m.ID
	if backupID == "" {
		backupID = m.Operation
	}
	identity := backupID
	if r.Identity != "" {
		identity = r.Identity
	}
	name := resourceBackupName(backupID, *r, index)
	switch r.Kind {
	case "efs", "s3":
		if r.Job == "" {
			r.Requested = true
			if b.BeforeEffect != nil {
				if e := b.BeforeEffect(ctx, m); e != nil {
					return false, e
				}
			}
			out, e := b.AWS.StartBackupJob(ctx, &backup.StartBackupJobInput{BackupVaultName: aws.String(b.Vault), IamRoleArn: aws.String(b.Role), ResourceArn: aws.String(r.Source), IdempotencyToken: aws.String(fingerprint(name)[:50]), RecoveryPointTags: map[string]string{"mar:managed-backup": "lifecycle-v1", "mar:operation": m.Operation, "mar:backup": backupID, "mar:backup-resource": identity, "mar:source": r.Source}})
			if e != nil {
				return false, fmt.Errorf("start independent %s backup: %w", r.Kind, e)
			}
			if out == nil || aws.ToString(out.BackupJobId) == "" {
				return false, errors.New("backup start returned no job identity")
			}
			r.Job = aws.ToString(out.BackupJobId)
			r.Status = "COPYING"
			return false, nil
		}
		out, e := b.inspectBackupJob(ctx, *r, m.Account, m.Region)
		if out != nil {
			r.Status = string(out.State)
			r.Copy = aws.ToString(out.RecoveryPointArn)
			if errors.Is(e, errRecoveryPointPending) {
				r.Status = "COPYING"
				return false, nil
			}
			if out.State == btypes.BackupJobStateCompleted && e != nil {
				r.Status = "INCOMPLETE"
			}
		}
		if e != nil {
			return false, e
		}
		if out.State == btypes.BackupJobStateCompleted {
			return true, nil
		}
		if out.State == btypes.BackupJobStateFailed || out.State == btypes.BackupJobStateAborted || out.State == btypes.BackupJobStateExpired || out.State == btypes.BackupJobStatePartial {
			return false, errors.New("independent backup failed or is partial; maintenance and hold remain")
		}
		return false, nil
	case "aurora":
		out, e := b.RDS.DescribeDBClusterSnapshots(ctx, &rds.DescribeDBClusterSnapshotsInput{DBClusterSnapshotIdentifier: aws.String(name)})
		var missing *rtypes.DBClusterSnapshotNotFoundFault
		if errors.As(e, &missing) {
			r.Job = name
			r.Requested = true
			if b.BeforeEffect != nil {
				if e := b.BeforeEffect(ctx, m); e != nil {
					return false, e
				}
			}
			_, e = b.RDS.CreateDBClusterSnapshot(ctx, &rds.CreateDBClusterSnapshotInput{DBClusterIdentifier: aws.String(r.Name), DBClusterSnapshotIdentifier: aws.String(name), Tags: []rtypes.Tag{{Key: aws.String("mar:managed-backup"), Value: aws.String("lifecycle-v1")}, {Key: aws.String("mar:operation"), Value: aws.String(m.Operation)}, {Key: aws.String("mar:backup"), Value: aws.String(backupID)}, {Key: aws.String("mar:backup-resource"), Value: aws.String(identity)}}})
			if e != nil {
				return false, e
			}
			r.Job = name
			r.Status = "COPYING"
			return false, nil
		}
		if e != nil {
			return false, e
		}
		if out == nil || len(out.DBClusterSnapshots) != 1 {
			return false, errors.New("snapshot identity is not unique")
		}
		snap := out.DBClusterSnapshots[0]
		if aws.ToString(snap.DBClusterIdentifier) != r.Name || !aws.ToBool(snap.StorageEncrypted) {
			return false, errors.New("snapshot source/encryption differs from manifest")
		}
		r.Copy = aws.ToString(snap.DBClusterSnapshotArn)
		r.Job = name
		r.Status = aws.ToString(snap.Status)
		if r.Status == "available" {
			return true, nil
		}
		if r.Status == "failed" {
			return false, errors.New("Aurora snapshot failed")
		}
		return false, nil
	case "dynamodb":
		if r.Copy == "" {
			// CreateBackup has no idempotency token. Reconcile its deterministic name
			// over ALL pages before attempting creation, including a lost response.
			in := &dynamodb.ListBackupsInput{TableName: aws.String(r.Name), BackupType: dtypes.BackupTypeFilterUser}
			var found string
			for {
				out, e := b.Dynamo.ListBackups(ctx, in)
				if e != nil {
					return false, e
				}
				if out == nil {
					return false, errors.New("empty DynamoDB backup list")
				}
				for _, v := range out.BackupSummaries {
					if aws.ToString(v.BackupName) == name {
						if found != "" {
							return false, errors.New("multiple native backups match one operation; reconciliation required")
						}
						found = aws.ToString(v.BackupArn)
					}
				}
				if aws.ToString(out.LastEvaluatedBackupArn) == "" {
					break
				}
				in.ExclusiveStartBackupArn = out.LastEvaluatedBackupArn
			}
			if found == "" {
				if r.Job != "" {
					return false, errors.New("DynamoDB backup creation is unconfirmed; preserve maintenance and reconcile its exact native receipt before retrying")
				}
				if b.BeforeEffect == nil {
					return false, errors.New("durable backup effect registration is required before DynamoDB CreateBackup")
				}
				r.Job = name
				r.Status = "REQUESTED"
				if e := b.BeforeEffect(ctx, m); e != nil {
					return false, e
				}
				out, e := b.Dynamo.CreateBackup(ctx, &dynamodb.CreateBackupInput{TableName: aws.String(r.Name), BackupName: aws.String(name)})
				if e != nil {
					return false, e
				}
				if out == nil || out.BackupDetails == nil {
					return false, errors.New("DynamoDB backup returned no receipt")
				}
				found = aws.ToString(out.BackupDetails.BackupArn)
			}
			r.Copy = found
			r.Job = name
			r.Status = "COPYING"
			return false, nil
		}
		out, e := b.Dynamo.DescribeBackup(ctx, &dynamodb.DescribeBackupInput{BackupArn: aws.String(r.Copy)})
		if e != nil {
			return false, e
		}
		if out == nil || out.BackupDescription == nil || out.BackupDescription.BackupDetails == nil || out.BackupDescription.SourceTableDetails == nil {
			return false, errors.New("incomplete DynamoDB backup receipt")
		}
		d := out.BackupDescription
		if aws.ToString(d.BackupDetails.BackupName) != name || aws.ToString(d.SourceTableDetails.TableArn) != r.Source {
			return false, errors.New("DynamoDB backup does not match source/operation")
		}
		r.Status = string(d.BackupDetails.BackupStatus)
		return d.BackupDetails.BackupStatus == dtypes.BackupStatusAvailable, nil
	default:
		return false, fmt.Errorf("unsupported backup resource %s; apply is blocked", r.Kind)
	}
}
func (m Backup) Usable() error {
	if !hashPattern.MatchString(m.Operation) || m.Account == "" || m.Region == "" || m.Created.IsZero() || !m.Expires.Equal(m.Created.AddDate(0, 0, 60)) || !hashPattern.MatchString(m.Qualification) || m.SourceKey == "" || m.BaselineKey == "" || m.CredentialKey == "" || m.ConfigurationKey == "" || m.InventoryKey == "" || m.QueueWatermark == "" || !m.Complete {
		return errors.New("backup coverage or provenance is incomplete")
	}
	covered := map[string]bool{}
	sources := map[string]bool{}
	for _, r := range m.Resources {
		if r.Superseded {
			continue
		}
		expected := map[string]string{"aurora": "available", "dynamodb": "AVAILABLE", "efs": "COMPLETED", "s3": "COMPLETED"}[r.Kind]
		if expected == "" || r.Status != expected || r.Copy == "" || r.Source == "" || r.Deleted || sources[r.Source] {
			return errors.New("a required recovery copy is incomplete, unrecognized or duplicated")
		}
		sources[r.Source] = true
		covered[r.Kind] = true
	}
	for _, kind := range []string{"aurora", "dynamodb", "efs", "s3"} {
		if !covered[kind] {
			return fmt.Errorf("%s recovery copy is incomplete", kind)
		}
	}
	return nil
}

// Expire deletes ONLY exact product-created copies after an authoritative hold
// check. The caller must persist each Deleted receipt and retain partial errors.
// Never configure provider lifecycle/TTL on these resources: it bypasses holds.
func (b Backups) Expire(ctx context.Context, m *Backup, now time.Time, unresolved bool) error {
	if m.Hold || unresolved || now.Before(m.Expires) {
		return nil
	}
	if m.Operation == "" || !hashPattern.MatchString(m.Operation) || m.Account == "" || m.Region == "" || m.Created.IsZero() || !m.Expires.Equal(m.Created.AddDate(0, 0, 60)) {
		return errors.New("refusing expiry without verified operation ownership")
	}
	backupID := m.ID
	if backupID == "" {
		backupID = m.Operation
	}
	for i := range m.Resources {
		r := &m.Resources[i]
		if r.Deleted || r.Copy == "" {
			continue
		}
		copyARN, e := arn.Parse(r.Copy)
		if e != nil || copyARN.AccountID != m.Account || copyARN.Region != m.Region {
			return errors.New("refusing expiry in another account")
		}
		switch r.Kind {
		case "efs", "s3":
			tags, e := b.AWS.ListTags(ctx, &backup.ListTagsInput{ResourceArn: aws.String(r.Copy)})
			if e != nil {
				if r.DeleteAuthorized && nativeMissing(e) {
					r.Deleted = true
					continue
				}
				return e
			}
			if tags == nil || tags.Tags["mar:managed-backup"] != "lifecycle-v1" || tags.Tags["mar:operation"] != m.Operation || tags.Tags["mar:source"] != r.Source {
				return errors.New("recovery point expiry ownership mismatch")
			}
			if b.BeforeDelete != nil {
				if e = b.BeforeDelete(ctx, m, i); e != nil {
					return e
				}
			}
			_, e = b.AWS.DeleteRecoveryPoint(ctx, &backup.DeleteRecoveryPointInput{BackupVaultName: aws.String(b.Vault), RecoveryPointArn: aws.String(r.Copy)})
			if e != nil {
				return e
			}
		case "aurora":
			if r.Job != resourceBackupName(backupID, *r, i) {
				return errors.New("snapshot expiry name differs from operation ownership")
			}
			snapshot, e := b.RDS.DescribeDBClusterSnapshots(ctx, &rds.DescribeDBClusterSnapshotsInput{DBClusterSnapshotIdentifier: aws.String(r.Job)})
			if e != nil {
				if r.DeleteAuthorized && nativeMissing(e) {
					r.Deleted = true
					continue
				}
				return e
			}
			if snapshot == nil || len(snapshot.DBClusterSnapshots) != 1 || aws.ToString(snapshot.DBClusterSnapshots[0].DBClusterSnapshotArn) != r.Copy || aws.ToString(snapshot.DBClusterSnapshots[0].DBClusterIdentifier) != r.Name {
				return errors.New("snapshot expiry native source/identity mismatch")
			}
			tags, e := b.RDS.ListTagsForResource(ctx, &rds.ListTagsForResourceInput{ResourceName: aws.String(r.Copy)})
			if e != nil {
				return e
			}
			owned, linked := false, false
			if tags != nil {
				for _, t := range tags.TagList {
					owned = owned || (aws.ToString(t.Key) == "mar:managed-backup" && aws.ToString(t.Value) == "lifecycle-v1")
					linked = linked || (aws.ToString(t.Key) == "mar:operation" && aws.ToString(t.Value) == m.Operation)
				}
			}
			if !owned || !linked {
				return errors.New("snapshot expiry ownership mismatch")
			}
			if b.BeforeDelete != nil {
				if e = b.BeforeDelete(ctx, m, i); e != nil {
					return e
				}
			}
			_, e = b.RDS.DeleteDBClusterSnapshot(ctx, &rds.DeleteDBClusterSnapshotInput{DBClusterSnapshotIdentifier: aws.String(r.Job)})
			if e != nil {
				return e
			}
		case "dynamodb":
			out, e := b.Dynamo.DescribeBackup(ctx, &dynamodb.DescribeBackupInput{BackupArn: aws.String(r.Copy)})
			if e != nil {
				if r.DeleteAuthorized && nativeMissing(e) {
					r.Deleted = true
					continue
				}
				return e
			}
			if out == nil || out.BackupDescription == nil || out.BackupDescription.BackupDetails == nil || out.BackupDescription.SourceTableDetails == nil || aws.ToString(out.BackupDescription.BackupDetails.BackupName) != resourceBackupName(backupID, *r, i) || aws.ToString(out.BackupDescription.SourceTableDetails.TableArn) != r.Source {
				return errors.New("DynamoDB backup expiry ownership mismatch")
			}
			if b.BeforeDelete != nil {
				if e = b.BeforeDelete(ctx, m, i); e != nil {
					return e
				}
			}
			_, e = b.Dynamo.DeleteBackup(ctx, &dynamodb.DeleteBackupInput{BackupArn: aws.String(r.Copy)})
			if e != nil {
				return e
			}
		default:
			return errors.New("refusing expiry of an unrecognized copy")
		}
		r.Deleted = true
	}
	return nil
}

func nativeMissing(err error) bool {
	var r *rtypes.DBClusterSnapshotNotFoundFault
	var d *dtypes.BackupNotFoundException
	var b *btypes.ResourceNotFoundException
	return errors.As(err, &r) || errors.As(err, &d) || errors.As(err, &b)
}

func resourceBackupName(id string, r BackupResource, index int) string {
	if r.Identity != "" {
		id, index = r.Identity, r.IdentityIndex
	}
	return backupName(id, index)
}

// A terminal unusable copy blocks apply, but does not by itself block pre-apply
// cancellation. Definitive absence is unusable; other lookup failures and
// ambiguous ownership remain ordinary errors.
var errUnusableBackup = errors.New("backup recovery copy is unusable")

var errRecoveryPointPending = errors.New("backup recovery point is still creating")

// backupChildrenTerminated proves native termination separately from copy
// usability. A terminal failed child makes the copy unusable, but cancellation
// must still await every sibling and a known parent's explicit total.
func backupChildrenTerminated(job *backup.DescribeBackupJobOutput) (bool, string) {
	known := !job.IsParent || job.NumberOfChildJobs != nil
	var terminated int64
	failed := ""
	for state, count := range job.ChildJobsInState {
		if count <= 0 {
			continue
		}
		switch state {
		case "COMPLETED":
			terminated += count
		case "FAILED", "ABORTED", "EXPIRED", "PARTIAL":
			terminated += count
			failed = state
		default:
			known = false
		}
	}
	return known && terminated >= aws.ToInt64(job.NumberOfChildJobs), failed
}

// inspectBackupJob binds the native job before recording any receipt. For S3
// and EFS, AWS Backup independently encrypts the copy with the vault's key;
// DescribeBackupJob.IsEncrypted can be false even for a successful encrypted
// copy. Only the exact recovery point proves its encryption and key binding.
func (b Backups) inspectBackupJob(ctx context.Context, r BackupResource, account, region string) (*backup.DescribeBackupJobOutput, error) {
	out, e := b.AWS.DescribeBackupJob(ctx, &backup.DescribeBackupJobInput{BackupJobId: aws.String(r.Job)})
	if e != nil {
		return nil, fmt.Errorf("describe backup job %s: %w", r.Job, e)
	}
	if out == nil || account == "" || region == "" || b.Vault == "" || b.Role == "" ||
		aws.ToString(out.BackupJobId) != r.Job || aws.ToString(out.AccountId) != account ||
		aws.ToString(out.ResourceArn) != r.Source || aws.ToString(out.ResourceType) != strings.ToUpper(r.Kind) ||
		aws.ToString(out.BackupVaultName) != b.Vault || aws.ToString(out.IamRoleArn) != b.Role {
		return nil, errors.New("backup job identity/source/account/type/vault/role differs from manifest or configuration")
	}
	vault, e := arn.Parse(aws.ToString(out.BackupVaultArn))
	if e != nil || vault.Service != "backup" || vault.AccountID != account || vault.Region != region || vault.Resource != "backup-vault:"+b.Vault {
		return nil, errors.New("backup job vault ARN differs from configured vault/account/region")
	}
	if r.Copy != "" && r.Copy != aws.ToString(out.RecoveryPointArn) {
		return nil, errors.New("backup job recovery point differs from retained copy")
	}
	if out.State != btypes.BackupJobStateCompleted {
		return out, nil
	}
	if aws.ToString(out.MessageCategory) != "SUCCESS" || aws.ToString(out.StatusMessage) != "" || aws.ToString(out.RecoveryPointArn) == "" {
		return out, fmt.Errorf("%w: completed job has issues or no recovery point", errUnusableBackup)
	}
	childrenDone, failedChild := backupChildrenTerminated(out)
	if failedChild != "" {
		return out, fmt.Errorf("%w: child jobs are %s", errUnusableBackup, failedChild)
	}
	if !childrenDone {
		return out, fmt.Errorf("%w: completed child job proof is incomplete", errRecoveryPointPending)
	}
	key, e := arn.Parse(b.KeyARN)
	if e != nil || key.Service != "kms" || key.Partition != vault.Partition || key.AccountID != account || key.Region != region || !strings.HasPrefix(key.Resource, "key/") || len(key.Resource) <= len("key/") {
		return out, errors.New("configured backup encryption key must be an exact KMS key ARN in the source account/region")
	}
	pointARN, e := arn.Parse(aws.ToString(out.RecoveryPointArn))
	// The API specifies an ARN, not a universal service/resource prefix. Bind
	// its scope and exact returned identity without imposing an ARN subtype.
	if e != nil || pointARN.Partition != vault.Partition || pointARN.AccountID != account || pointARN.Region != region {
		return out, errors.New("backup job recovery point ARN differs from expected account/region/partition")
	}
	point, e := b.AWS.DescribeRecoveryPoint(ctx, &backup.DescribeRecoveryPointInput{BackupVaultName: aws.String(b.Vault), RecoveryPointArn: out.RecoveryPointArn})
	if e != nil {
		var missing *btypes.ResourceNotFoundException
		if errors.As(e, &missing) {
			// A terminal job's exact point is absent. Retain its identity for
			// diagnostics/retry; absence never proves a usable copy.
			return out, fmt.Errorf("%w: describe recovery point %s in vault %s: %w", errUnusableBackup, aws.ToString(out.RecoveryPointArn), b.Vault, e)
		}
		return out, fmt.Errorf("describe recovery point %s in vault %s: %w", aws.ToString(out.RecoveryPointArn), b.Vault, e)
	}
	if point == nil || aws.ToString(point.RecoveryPointArn) != aws.ToString(out.RecoveryPointArn) ||
		aws.ToString(point.ResourceArn) != r.Source || aws.ToString(point.ResourceType) != strings.ToUpper(r.Kind) ||
		aws.ToString(point.BackupVaultArn) != aws.ToString(out.BackupVaultArn) || aws.ToString(point.BackupVaultName) != b.Vault ||
		aws.ToString(point.IamRoleArn) != b.Role {
		return out, errors.New("recovery point is missing or its identity/source/type/vault/role differs from the exact backup job")
	}
	if point.Status == btypes.RecoveryPointStatusCreating {
		return out, errRecoveryPointPending
	}
	if (point.Status != btypes.RecoveryPointStatusCompleted && point.Status != btypes.RecoveryPointStatusAvailable) || aws.ToString(point.StatusMessage) != "" || !point.IsEncrypted || aws.ToString(point.EncryptionKeyArn) != b.KeyARN {
		return out, fmt.Errorf("%w: recovery point must be COMPLETED or AVAILABLE without issues and encrypted with the configured vault key", errUnusableBackup)
	}
	return out, nil
}

// Retry only terminal unusable components. Retain every prior copy and its
// original native identity for held diagnostics and the same ownership expiry.
func (m *Backup) retryComponents(attempt int) {
	count := len(m.Resources)
	for i := 0; i < count; i++ {
		r := m.Resources[i]
		if r.Superseded {
			continue
		}
		switch r.Status {
		case "FAILED", "ABORTED", "EXPIRED", "PARTIAL", "INCOMPLETE", "failed":
		default:
			continue
		}
		if r.Identity == "" {
			r.Identity = m.ID
			if r.Identity == "" {
				r.Identity = m.Operation
			}
			r.IdentityIndex = i
		}
		r.Superseded = true
		m.Resources = append(m.Resources, r)
		m.Resources[i] = BackupResource{Kind: r.Kind, Source: r.Source, Name: r.Name, Identity: fingerprint(fmt.Sprintf("%s/%s/retry/%d", m.ID, r.Source, attempt)), IdentityIndex: i}
		m.Complete = false
	}
}
