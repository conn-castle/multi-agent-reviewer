package reviewindex_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
)

// A current record that names a member in another letter case is invalid:
// the typed decoder would bind it while the exact-name lookups miss it. The
// long s is lowercase, so only the plain-name rule refuses it.
func TestCurrentRecordsWithCaseVariantMembersAreInvalid(t *testing.T) {
	url, _ := database(t)
	for _, name := range []string{"stored-input", "end", "stop-report"} {
		t.Run(name, func(t *testing.T) {
			s := fixtureStore{t.TempDir()}
			i := completeRun(t, s)
			task := taskARN(10)
			key := map[string]string{

				"stored-input": runKey(i.RunID, cloudstage.StoredInputPath),

				"end": recorder.ExecutionEndKey(i.RunID, 0, 0),

				"stop-report": taskproof.ReportKey(task),
			}[name]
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
				members["ſchema_version"] = members["schema_version"]
			}
			if err := os.WriteFile(s.path(key), encode(t, members), 0600); err != nil {
				t.Fatal(err)
			}
			hasIssue(t, runLoad(t, url, s, false), key, "invalid_record")
		})
	}
}

func TestBundledRunManifestRejectsAmbiguousMembers(t *testing.T) {
	url, conn := database(t)
	for _, member := range []string{"head_commit", "HEAD_COMMIT"} {
		t.Run(member, func(t *testing.T) {
			s := fixtureStore{t.TempDir()}
			input := start(t, s, "fixture", reviewer.Codex)
			h := host(t, s)
			if _, err := cloudstage.FixturePrepare(t.Context(), encode(t, input), h); err != nil {
				t.Fatal(err)
			}
			loaded, err := stage.LoadPreparedRun(t.Context(), s, testBucket, input.RunID)
			if err != nil {
				t.Fatal(err)
			}
			raw := bytes.Replace(loaded.Raw, []byte(`"head_commit":`),
				[]byte(`"`+member+`":"`+loaded.Manifest.HeadCommit+`","head_commit":`), 1)
			if bytes.Equal(loaded.Raw, raw) {
				t.Fatal("fixture has no head_commit member")
			}
			key := runKey(input.RunID, artifacts.PrepareResultPath)
			if err := os.Remove(s.path(key)); err != nil {
				t.Fatal(err)
			}
			size, sum := artifacts.HashBytes(raw)
			result := prepare.Result{Manifest: loaded.Manifest, ManifestBytes: raw, ManifestSize: size, ManifestSHA256: sum}
			if err := stage.UploadRun(t.Context(), s, testBucket, result, filepath.Join(h.PrepareRoot, "prepare")); err != nil {
				t.Fatal(err)
			}
			hasIssue(t, runLoad(t, url, s, false), key, "invalid_record")
			get(t, conn, true, `SELECT head_commit IS NULL AND unavailable->>'head_commit'='invalid_record'
				FROM mar_index.reviews WHERE run_id=$1`, input.RunID)
		})
	}
}
