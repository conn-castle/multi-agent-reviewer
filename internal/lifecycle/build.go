package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	st "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

type VersionProof struct {
	Modified    time.Time         `json:"modified"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	ContentType string            `json:"content_type,omitempty"`
	Key         string            `json:"key"`
	Version     string            `json:"version"`
	Deleted     bool              `json:"deleted"`
	SHA256      string            `json:"sha256,omitempty"`
	ETag        string            `json:"etag,omitempty"`
	Size        int64             `json:"size"`
}
type InventoryPage struct {
	Page          int            `json:"page"`
	KeyMarker     string         `json:"key_marker"`
	VersionMarker string         `json:"version_marker"`
	NextKey       string         `json:"next_key"`
	NextVersion   string         `json:"next_version"`
	Finished      bool           `json:"finished"`
	Objects       []VersionProof `json:"objects"`
	DynamoKey     string         `json:"dynamo_key"`
}

func RunBuild(ctx context.Context, a *AWS, getenv func(string) string) error {
	st, e := a.Store.Read(ctx)
	if e != nil {
		return e
	}
	o := st.Operation
	id, mode, key := getenv("MAR_OPERATION_ID"), getenv("MAR_BUILD_MODE"), getenv("MAR_BUILD_KEY")
	if strings.HasPrefix(mode, "prepare-") {
		if o == nil || o.ID != id {
			return ErrStale
		}
		return a.runPrepare(ctx, o, mode, key, getenv)
	}
	if o == nil || o.ID != id || !o.Hold || st.AdmissionOpen || st.WritersOpen || o.Cancel {
		return errors.New("bounded lifecycle helper does not own a quiesced operation")
	}
	expectedSHA := getenv("MAR_WORKER_SHA256")
	if expectedSHA != o.Target.Compatibility.WorkerSHA {
		return errors.New("executing helper checksum differs from accepted target")
	}
	source, e := a.inventory(ctx, o)
	if e != nil {
		return e
	}
	receipt := "operations/" + id + "/build/" + key + ".json"
	if strings.HasPrefix(mode, "image-") {
		if o.Phase != "apply" || !o.ApplyStarted || o.Backup == nil || o.Backup.Usable() != nil {
			return errors.New("image mutation lacks committed apply ownership and complete backup")
		}
		target, e := a.Catalog.Hydrate(ctx, o.Target)
		if e != nil {
			return e
		}
		if e = install.VerifyPinnedImage(ctx, a.Config, target.Bundle, strings.TrimPrefix(mode, "image-"), source.Assets.Outputs["RepositoryUri"]); e != nil {
			return e
		}
		_, e = a.Cache.Write(ctx, receipt, map[string]string{"operation": id, "image": mode, "release": target.Compatibility.BundleID})
		return e
	}
	if strings.HasPrefix(mode, "inventory-") {
		if o.Phase != "backup" || o.ApplyStarted {
			return errors.New("inventory task is outside backup preparation")
		}
		page, _ := strconv.Atoi(strings.TrimPrefix(mode, "inventory-"))
		cursor := InventoryPage{Page: page, KeyMarker: o.Native["inventory-key-marker"], VersionMarker: o.Native["inventory-version-marker"]}
		proof, e := a.inventoryBatch(ctx, source.Bucket, cursor, o)
		if e != nil {
			return e
		}
		proof.DynamoKey = backupPrefix(o) + "durable-dynamodb.json"
		if page == 0 {
			items, e := a.durableDynamo(ctx, source.Table)
			if e != nil {
				return e
			}
			if _, e = a.Cache.Write(ctx, proof.DynamoKey, items); e != nil {
				return e
			}
		}
		if _, e = a.Cache.Write(ctx, fmt.Sprintf("%sinventory/%d.json", backupPrefix(o), proof.Page), proof); e != nil {
			return e
		}
		_, e = a.Cache.Write(ctx, receipt, proof)
		return e
	}
	if strings.HasPrefix(mode, "verify-storage") {
		if o.Phase != "verify" || o.Backup == nil {
			return errors.New("storage verification lacks operation ownership")
		}
		raw, e := a.Cache.Read(ctx, o.Backup.InventoryKey, 16<<20)
		if e != nil {
			return e
		}
		var last InventoryPage
		if json.Unmarshal(raw, &last) != nil || !last.Finished || last.Page < 0 {
			return errors.New("all-version inventory is incomplete")
		}
		runs, e := a.fixtureRuns(ctx, o)
		if e != nil {
			return e
		}
		finished, e := a.verifyVersions(ctx, source.Bucket, o, last, runs)
		if e != nil {
			return e
		}
		if !finished {
			_, e = a.Cache.Write(ctx, receipt, map[string]any{"finished": false})
			return e
		}
		before, e := a.Cache.Read(ctx, last.DynamoKey, 128<<20)
		if e != nil {
			return e
		}
		after, e := a.durableDynamo(ctx, source.Table)
		if e != nil {
			return e
		}
		if string(before) != string(mustJSON(after)) {
			return errors.New("durable settings/grants/review-progress records changed")
		}
		_, e = a.Cache.Write(ctx, receipt, map[string]any{"finished": true, "operation": id, "all_original_versions": true, "delete_markers": true, "durable_configuration": true})
		return e
	}
	return errors.New("unsupported bounded lifecycle helper mode")
}
func (a *AWS) versionPage(ctx context.Context, bucket string, cursor InventoryPage) (InventoryPage, error) {
	proof := InventoryPage{Page: cursor.Page, KeyMarker: cursor.KeyMarker, VersionMarker: cursor.VersionMarker, Objects: []VersionProof{}}
	in := &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), ExpectedBucketOwner: aws.String(a.Cache.Account), MaxKeys: aws.Int32(1000)}
	if cursor.KeyMarker != "" {
		in.KeyMarker = aws.String(cursor.KeyMarker)
	}
	if cursor.VersionMarker != "" {
		in.VersionIdMarker = aws.String(cursor.VersionMarker)
	}
	out, e := a.S3.ListObjectVersions(ctx, in)
	if e != nil {
		return proof, e
	}
	if out == nil {
		return proof, errors.New("all-version inventory returned no response")
	}
	proof.NextKey = aws.ToString(out.NextKeyMarker)
	proof.NextVersion = aws.ToString(out.NextVersionIdMarker)
	proof.Finished = !aws.ToBool(out.IsTruncated)
	for _, v := range out.Versions {
		if aws.ToString(v.VersionId) == "" {
			return proof, errors.New("S3 versioning/provenance identity is missing")
		}
		object, e := a.S3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), ExpectedBucketOwner: aws.String(a.Cache.Account), Key: v.Key, VersionId: v.VersionId})
		if e != nil {
			return proof, e
		}
		h := sha256.New()
		size, e := io.Copy(h, object.Body)
		object.Body.Close()
		if e != nil || size != aws.ToInt64(v.Size) {
			return proof, errors.New("historical S3 object content could not be verified")
		}
		proof.Objects = append(proof.Objects, VersionProof{Modified: aws.ToTime(v.LastModified), Metadata: object.Metadata, ContentType: aws.ToString(object.ContentType), Key: aws.ToString(v.Key), Version: aws.ToString(v.VersionId), SHA256: hex.EncodeToString(h.Sum(nil)), ETag: aws.ToString(v.ETag), Size: size})
	}
	for _, v := range out.DeleteMarkers {
		proof.Objects = append(proof.Objects, VersionProof{Modified: aws.ToTime(v.LastModified), Key: aws.ToString(v.Key), Version: aws.ToString(v.VersionId), Deleted: true})
	}
	sort.Slice(proof.Objects, func(i, j int) bool {
		return proof.Objects[i].Key+"\x00"+proof.Objects[i].Version < proof.Objects[j].Key+"\x00"+proof.Objects[j].Version
	})
	return proof, nil
}
func (a *AWS) durableDynamo(ctx context.Context, table string) ([]map[string]dtypes.AttributeValue, error) {
	in := &dynamodb.ScanInput{TableName: aws.String(table), ConsistentRead: aws.Bool(true)}
	var result []map[string]dtypes.AttributeValue
	for {
		out, e := a.Dynamo.Scan(ctx, in)
		if e != nil {
			return nil, e
		}
		if out == nil {
			return nil, errors.New("durable configuration inventory is empty")
		}
		for _, item := range out.Items {
			pk, ok := item["pk"].(*dtypes.AttributeValueMemberS)
			if !ok {
				return nil, errors.New("durable configuration key is invalid")
			}
			_, ephemeral := item["expires"]
			for _, prefix := range []string{"session:", "flow:", "login-rate:"} {
				ephemeral = ephemeral || strings.HasPrefix(pk.Value, prefix)
			}
			if !ephemeral {
				result = append(result, item)
			}
		}
		if len(out.LastEvaluatedKey) == 0 {
			break
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
	sort.Slice(result, func(i, j int) bool { return string(mustJSON(result[i])) < string(mustJSON(result[j])) })
	return result, nil
}

func backupPrefix(o *Operation) string { return "operations/" + o.ID + "/backups/" + o.Backup.ID + "/" }

// One bounded helper consumes many native pages. Each complete page and its
// checkpoint are persisted before the next page; a restarted helper resumes it.
type inventoryCheckpoint struct {
	Page                          int
	NextKey, NextVersion, Receipt string
	Finished                      bool
}

func (a *AWS) inventoryBatch(ctx context.Context, bucket string, cursor InventoryPage, o *Operation) (InventoryPage, error) {
	checkpoint := "inventory/" + o.ID + "/" + o.Backup.ID
	var saved inventoryCheckpoint
	var previous any
	e := a.Store.get(ctx, checkpoint, &saved)
	if e == nil {
		previous = saved
		if saved.Finished {
			raw, e := a.Cache.Read(ctx, saved.Receipt, 16<<20)
			if e != nil {
				return cursor, e
			}
			var proof InventoryPage
			if json.Unmarshal(raw, &proof) != nil {
				return cursor, errors.New("inventory checkpoint page is invalid")
			}
			return proof, nil
		}
		cursor = InventoryPage{Page: saved.Page + 1, KeyMarker: saved.NextKey, VersionMarker: saved.NextVersion}
	} else if !errors.Is(e, ErrMissing) {
		return cursor, e
	}
	until := time.Now().Add(5 * time.Minute)
	if deadline, ok := ctx.Deadline(); ok && deadline.Add(-time.Minute).Before(until) {
		until = deadline.Add(-time.Minute)
	}
	for {
		proof, e := a.versionPage(ctx, bucket, cursor)
		if e != nil {
			return proof, e
		}
		proof.DynamoKey = backupPrefix(o) + "durable-dynamodb.json"
		pageKey := fmt.Sprintf("%sinventory/%d.json", backupPrefix(o), proof.Page)
		if _, e = a.Cache.Write(ctx, pageKey, proof); e != nil {
			return proof, e
		}
		next := inventoryCheckpoint{Page: proof.Page, NextKey: proof.NextKey, NextVersion: proof.NextVersion, Finished: proof.Finished, Receipt: pageKey}
		if e = a.Store.Record(ctx, checkpoint, next, previous); e != nil {
			return proof, e
		}
		previous = next
		if proof.Finished || time.Now().After(until) {
			return proof, nil
		}
		if proof.NextKey == cursor.KeyMarker && proof.NextVersion == cursor.VersionMarker {
			return proof, errors.New("S3 inventory pagination did not advance")
		}
		cursor = InventoryPage{Page: proof.Page + 1, KeyMarker: proof.NextKey, VersionMarker: proof.NextVersion}
	}
}

func missingObject(e error) bool {
	var missing *st.NoSuchKey
	var api smithy.APIError
	return errors.As(e, &missing) || (errors.As(e, &api) && (api.ErrorCode() == "NoSuchKey" || api.ErrorCode() == "NotFound"))
}

// Native S3 pages shift when this operation adds fixture keys. Compare the
// original proof stream across current page boundaries, retaining only bounded
// matched-proof hashes. Every current version is either an exact original proof
// or inside a proven new fixture namespace; every original must be encountered.
type versionVerification struct {
	Page                 int
	Matched              []string
	NextKey, NextVersion string
	Started, Finished    bool
	Fixtures             string
}

func (a *AWS) verifyVersions(ctx context.Context, bucket string, o *Operation, last InventoryPage, runs []string) (bool, error) {
	key := "inventory/" + o.ID + "/verify/" + strconv.Itoa(o.Attempt)
	progress := versionVerification{Fixtures: fingerprint(runs)}
	var previous any
	if e := a.Store.get(ctx, key, &progress); e == nil {
		previous = progress
		if progress.Fixtures != fingerprint(runs) {
			return false, errors.New("storage checkpoint fixture authority changed")
		}
	} else if !errors.Is(e, ErrMissing) {
		return false, e
	}
	if progress.Page < 0 || progress.Page > last.Page+1 {
		return false, errors.New("storage checkpoint page is invalid")
	}
	owned := func(key string) bool {
		for _, run := range runs {
			if strings.HasPrefix(key, "runs/"+run+"/") {
				return true
			}
		}
		return false
	}
	until := time.Now().Add(5 * time.Minute)
	if deadline, ok := ctx.Deadline(); ok && deadline.Add(-time.Minute).Before(until) {
		until = deadline.Add(-time.Minute)
	}
	loaded := -1
	var expected map[string]bool
	matched := map[string]bool{}
	for _, id := range progress.Matched {
		matched[id] = true
	}
	load := func() error {
		if loaded == progress.Page {
			return nil
		}
		expected = map[string]bool{}
		if progress.Page <= last.Page {
			raw, e := a.Cache.Read(ctx, fmt.Sprintf("%sinventory/%d.json", backupPrefix(o), progress.Page), 16<<20)
			if e != nil {
				return e
			}
			var before InventoryPage
			if json.Unmarshal(raw, &before) != nil || before.Page != progress.Page || before.Finished != (progress.Page == last.Page) {
				return errors.New("source provenance inventory is invalid")
			}
			for _, proof := range before.Objects {
				if owned(proof.Key) {
					return errors.New("fixture namespace collides with original S3 provenance")
				}
				expected[fingerprint(proof)] = true
			}
		}
		for id := range matched {
			if !expected[id] {
				return errors.New("storage checkpoint differs from original provenance")
			}
		}
		loaded = progress.Page
		return nil
	}
	for {
		if e := load(); e != nil {
			return false, e
		}
		if progress.Started && progress.Finished {
			if progress.Page <= last.Page {
				return false, errors.New("historical S3 versions or delete markers are missing")
			}
			return true, nil
		}
		after, e := a.versionPage(ctx, bucket, InventoryPage{KeyMarker: progress.NextKey, VersionMarker: progress.NextVersion})
		if e != nil {
			return false, e
		}
		if !after.Finished && (after.NextKey == progress.NextKey && after.NextVersion == progress.NextVersion) {
			return false, errors.New("S3 verification pagination did not advance")
		}
		pending := make([]VersionProof, 0, len(after.Objects))
		for _, proof := range after.Objects {
			if !owned(proof.Key) {
				pending = append(pending, proof)
			}
		}
		for {
			if e := load(); e != nil {
				return false, e
			}
			remaining := make([]VersionProof, 0, len(pending))
			for _, proof := range pending {
				id := fingerprint(proof)
				if expected[id] && !matched[id] {
					matched[id] = true
				} else {
					remaining = append(remaining, proof)
				}
			}
			pending = remaining
			if progress.Page <= last.Page && len(matched) == len(expected) {
				progress.Page++
				matched = map[string]bool{}
				continue
			}
			if len(pending) > 0 {
				return false, errors.New("historical S3 version/content/delete-marker provenance changed or unowned versions were added")
			}
			break
		}
		progress.Started, progress.Finished = true, after.Finished
		progress.NextKey, progress.NextVersion = after.NextKey, after.NextVersion
		progress.Matched = nil
		for id := range matched {
			progress.Matched = append(progress.Matched, id)
		}
		sort.Strings(progress.Matched)
		if e = a.Store.Record(ctx, key, progress, previous); e != nil {
			return false, e
		}
		previous = progress
		if !progress.Finished && time.Now().After(until) {
			return false, nil
		}
	}
}
