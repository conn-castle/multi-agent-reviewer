package reviewindex_test

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
)

// A current record that names a member in another letter case is invalid:
// the typed decoder would bind it while the exact-name lookups miss it. The
// long s is lowercase, so only the plain-name rule refuses it.
func TestCurrentRecordsWithCaseVariantMembersAreInvalid(t *testing.T) {
	url, _ := database(t)
	for _, name := range []string{"run-manifest", "stored-input", "description", "end", "provider", "extraction", "normalization", "stop-report", "receipt"} {
		t.Run(name, func(t *testing.T) {
			s := fixtureStore{t.TempDir()}
			i := completeRun(t, s)
			p := i.Providers[0]
			task := taskARN(10)
			key := map[string]string{
				"run-manifest":  runKey(i.RunID, "run-manifest.json"),
				"stored-input":  runKey(i.RunID, cloudstage.StoredInputPath),
				"description":   runKey(i.RunID, reviewrecord.DescriptionPath),
				"end":           recorder.ExecutionEndKey(i.RunID, 0, 0),
				"provider":      runKey(i.RunID, manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID)),
				"extraction":    runKey(i.RunID, manifests.NormalizationAttemptPath(p.ReviewerKey(), i.ConsolidationAttemptID)),
				"normalization": runKey(i.RunID, manifests.ConsolidationAttemptPath(i.ConsolidationAttemptID)),
				"stop-report":   taskproof.ReportKey(task),
				"receipt":       taskproof.Key(task),
			}[name]
			if name == "receipt" {
				w := workflow{machine: "ReviewMachine", run: i.RunID}
				writeReceipt(t, s, task, w.arn(), "EssentialContainerExited")
			}
			var members map[string]json.RawMessage
			if err := json.Unmarshal(storedBytes(t, s, key), &members); err != nil {
				t.Fatal(err)
			}
			if name == "stored-input" {
				// The decoder reads AUTOMATIC as automatic; the admission check
				// and the review row look for automatic by name.
				delete(members, "automatic")
				members["AUTOMATIC"] = json.RawMessage("true")
			} else {
				field := "schema_version"
				if members[field] == nil {
					field = "version"
				}
				members[strings.Replace(field, "s", "ſ", 1)] = members[field]
			}
			if err := os.WriteFile(s.path(key), encode(t, members), 0600); err != nil {
				t.Fatal(err)
			}
			hasIssue(t, runLoad(t, url, s, false), key, "invalid_record")
		})
	}
}

// A Muse usage entry list the decoder binds under another letter case is
// invalid rather than read in part, and never stops the load.
func TestMuseUsageWithCaseVariantModelsIsInvalid(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Muse)
	m := prepareRun(t, s, i, true)
	p := i.Providers[0]
	providerWithCapture(t, s, i, p, m, true, true, nil, func(body []byte) []byte {
		if bytes.Count(body, []byte(`"models":`)) != 1 {
			t.Fatalf("fixture capture has no single models member: %s", body)
		}
		return bytes.Replace(body, []byte(`"models":`), []byte(`"MODELS":`), 1)
	})
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	call := cloudstage.ReviewRequest{RunID: i.RunID, Bucket: testBucket, Provider: p.Provider, ReviewerID: p.ReviewerKey(), ProviderAttemptID: p.ProviderAttemptID}
	task := taskARN(81)
	_, done := w.task("MuseReview1", w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0), task, callDigest(t, s, "review", call), "review", "")
	w.end(t, s, i, types.ExecutionStatusSucceeded, done)
	fullStop(t, s, task, w.arn())
	r := runLoad(t, url, s, false)
	hasIssue(t, r, runKey(i.RunID, strings.TrimSuffix(manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID), "manifest.json")+"evidence/native/index.json"), "invalid_record")
	get(t, c, int64(0), `SELECT count(*) FROM mar_index.token_use WHERE run_id=$1`, i.RunID)
	get(t, c, true, `SELECT native_version IS NULL AND unavailable->>'native_version'='invalid_record'
		FROM mar_index.steps WHERE kind='review' AND run_id=$1`, i.RunID)
}
