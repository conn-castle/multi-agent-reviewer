package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
)

type listedVersion struct {
	key, version, body, metadata string
	deleted                      bool
}

func retainTestFixture(t *testing.T, a *AWS, o *Operation, attempt int) fixtureEvidence {
	t.Helper()
	input, e := hosted.NewExecutionInput(hosted.StartOptions{Fixture: true, Bucket: "history", Repository: "acme/widget", PullNumber: 1})
	if e != nil {
		t.Fatal(e)
	}
	machine := "arn:aws:states:us-east-1:111122223333:stateMachine:fixture"
	f := fixtureEvidence{Operation: o.ID, Attempt: attempt, Source: fingerprint(o.Source), Machine: machine, Launch: fixtureLaunch{Input: input, Started: hosted.Started{ARN: replaceMachine(machine) + ":" + input.RunID, RunID: input.RunID, Bucket: input.Bucket, NormalizationAttemptID: input.NormalizationAttemptID, Providers: input.Providers, Fixture: true}}}
	key := fmt.Sprintf("fixture/%s/%d", o.ID, attempt)
	if e = a.Store.Record(context.Background(), key, f, nil); e != nil {
		t.Fatal(e)
	}
	o.FixtureKeys = append(o.FixtureKeys, key)
	return f
}

// Exercise the public bounded helper, actual SDK XML pagination/GETs, encrypted
// immutable cache and real loopback Dynamo checkpoints across helper restarts.
func TestStorageRetryPreservesOriginalVersionsAcrossMovingPages(t *testing.T) {
	for _, scenario := range []string{"interleaved", "trailing", "removed-version", "removed-marker", "content", "metadata", "unowned", "collision", "missing-evidence", "wrong-evidence", "configuration"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			store, api := localStore(t)
			appStore, _ := localStore(t)
			rows := []listedVersion{{key: "a", version: "old", body: "a"}, {key: "runs/0000000000000000/x", version: "v2", body: "b"}, {key: "runs/0000000000000000/x", version: "v1", body: "c"}, {key: "runs/0000000000000000/x", version: "marker", deleted: true}}
			if scenario != "trailing" {
				rows = append(rows, listedVersion{key: "z", version: "v1", body: "z"})
			}
			gets, lists := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Has("versions") {
					lists++
					start := 0
					marker := r.URL.Query().Get("key-marker")
					version := r.URL.Query().Get("version-id-marker")
					if marker != "" {
						start = -1
						for i, v := range rows {
							if v.key == marker && v.version == version {
								start = i + 1
								break
							}
						}
						if start < 0 {
							t.Error("invalid native cursor")
							http.Error(w, "cursor", 400)
							return
						}
					}
					end := min(start+2, len(rows))
					fmt.Fprintf(w, `<ListVersionsResult><IsTruncated>%t</IsTruncated>`, end < len(rows))
					if end < len(rows) {
						fmt.Fprintf(w, "<NextKeyMarker>%s</NextKeyMarker><NextVersionIdMarker>%s</NextVersionIdMarker>", rows[end-1].key, rows[end-1].version)
					}
					for _, v := range rows[start:end] {
						if v.deleted {
							fmt.Fprintf(w, `<DeleteMarker><Key>%s</Key><VersionId>%s</VersionId><LastModified>2026-10-01T00:00:00Z</LastModified></DeleteMarker>`, v.key, v.version)
						} else {
							fmt.Fprintf(w, `<Version><Key>%s</Key><VersionId>%s</VersionId><LastModified>2026-10-01T00:00:00Z</LastModified><Size>%d</Size><ETag>etag</ETag></Version>`, v.key, v.version, len(v.body))
						}
					}
					fmt.Fprint(w, "</ListVersionsResult>")
					return
				}
				gets++
				key := strings.TrimPrefix(r.URL.Path, "/history/")
				for _, v := range rows {
					if v.key == key && v.version == r.URL.Query().Get("versionId") && !v.deleted {
						w.Header().Set("Content-Type", "text/plain")
						if v.metadata != "" {
							w.Header().Set("X-Amz-Meta-test", v.metadata)
						}
						fmt.Fprint(w, v.body)
						return
					}
				}
				http.Error(w, "missing", 404)
			}))
			defer server.Close()
			a := &AWS{Store: store, Dynamo: api, Cache: memoryRecovery(), S3: s3.NewFromConfig(syntheticConfig(server.URL), func(o *s3.Options) { o.UsePathStyle = true })}
			st, _ := store.Read(ctx)
			o := &Operation{ID: strings.Repeat("e", 64), Source: st.Binding, Phase: "backup", Attempt: 1, Hold: true, Native: map[string]string{}, Target: fixtureCandidate().Pinned(), Backup: &Backup{ID: strings.Repeat("b", 64)}}
			source := SourceInventory{Bucket: "history", Table: appStore.Table}
			if _, e := a.Cache.Write(ctx, sourceKey(o), source); e != nil {
				t.Fatal(e)
			}
			save := func() {
				t.Helper()
				before, e := store.Read(ctx)
				if e != nil {
					t.Fatal(e)
				}
				after := before
				after.AdmissionOpen = false
				after.WritersOpen = false
				after.Operation = o
				if e = store.Save(ctx, before, after); e != nil {
					t.Fatal(e)
				}
			}
			save()
			env := map[string]string{"MAR_OPERATION_ID": o.ID, "MAR_WORKER_SHA256": o.Target.Compatibility.WorkerSHA, "MAR_BUILD_MODE": "inventory-0", "MAR_BUILD_KEY": "baseline"}
			getenv := func(k string) string { return env[k] }
			if e := RunBuild(ctx, a, getenv); e != nil {
				t.Fatal(e)
			}
			raw, e := a.Cache.Read(ctx, "operations/"+o.ID+"/build/baseline.json", 16<<20)
			if e != nil {
				t.Fatal(e)
			}
			var last InventoryPage
			if json.Unmarshal(raw, &last) != nil {
				t.Fatal("invalid baseline")
			}
			o.Backup.InventoryKey = fmt.Sprintf("%sinventory/%d.json", backupPrefix(o), last.Page)
			o.Phase = "verify"
			f := retainTestFixture(t, a, o, 1)
			run := f.Launch.Input.RunID
			for i := 0; i < 7; i++ {
				rows = append(rows, listedVersion{key: "runs/" + run + fmt.Sprintf("/artifact-%d", i), version: "fixture", body: "fixture"})
			}
			switch scenario {
			case "removed-version":
				rows = append(rows[:1], rows[2:]...)
			case "removed-marker":
				rows = append(rows[:3], rows[4:]...)
			case "content":
				rows[1].body = "tampered"
			case "metadata":
				rows[1].metadata = "tampered"
			case "unowned":
				rows = append(rows, listedVersion{key: "zz-unowned", version: "new", body: "unowned"})
			case "collision": // Even a valid operation launch can never exempt a baseline prefix.
				f.Launch.Input.RunID = "0000000000000000"
				f.Launch.Started.RunID = f.Launch.Input.RunID
				f.Launch.Started.ARN = replaceMachine(f.Machine) + ":" + f.Launch.Input.RunID
				var old fixtureEvidence
				_ = store.get(ctx, o.FixtureKeys[0], &old)
				if e := store.Record(ctx, o.FixtureKeys[0], f, old); e != nil {
					t.Fatal(e)
				}
			case "missing-evidence":
				if e := store.DeleteRecord(ctx, o.FixtureKeys[0]); e != nil {
					t.Fatal(e)
				}
			case "wrong-evidence":
				old := f
				f.Operation = "foreign"
				if e := store.Record(ctx, o.FixtureKeys[0], f, old); e != nil {
					t.Fatal(e)
				}
			case "configuration":
				if e := appStore.Record(ctx, "settings-changed", map[string]string{"synthetic": "tamper"}, nil); e != nil {
					t.Fatal(e)
				}
			}
			sort.SliceStable(rows, func(i, j int) bool { return rows[i].key < rows[j].key })
			save()
			gets = 0
			lists = 0
			env["MAR_BUILD_MODE"] = "verify-storage"
			verify := func() error {
				for batch := 0; batch < 30; batch++ {
					env["MAR_BUILD_KEY"] = fmt.Sprintf("verify-%d-%d", o.Attempt, batch)
					bounded, cancel := context.WithTimeout(ctx, 40*time.Second)
					e := RunBuild(bounded, a, getenv)
					cancel()
					if e != nil {
						return e
					}
					raw, e := a.Cache.Read(ctx, "operations/"+o.ID+"/build/"+env["MAR_BUILD_KEY"]+".json", 16<<20)
					if e != nil {
						return e
					}
					var result struct{ Finished bool }
					if e = json.Unmarshal(raw, &result); e != nil {
						return e
					}
					if result.Finished {
						return nil
					}
				}
				return fmt.Errorf("verification never finished")
			}
			e = verify()
			success := scenario == "interleaved" || scenario == "trailing"
			if (e == nil) != success {
				t.Fatalf("scenario %s: %v", scenario, e)
			}
			if success {
				if gets != len(rows)-1 || lists < 4 {
					t.Fatalf("incomplete scan gets=%d listings=%d rows=%d", gets, lists, len(rows))
				}
				// A new checks attempt must rescan originals, with two prior fixture runs.
				o.Attempt++
				f2 := retainTestFixture(t, a, o, 2)
				rows = append(rows, listedVersion{key: "runs/" + f2.Launch.Input.RunID + "/second", version: "v", body: "fixture"})
				sort.SliceStable(rows, func(i, j int) bool { return rows[i].key < rows[j].key })
				save()
				gets = 0
				if e = verify(); e != nil {
					t.Fatal(e)
				}
				if gets != len(rows)-1 {
					t.Fatal("retry did not reread every original version")
				}
			}
		})
	}
}
