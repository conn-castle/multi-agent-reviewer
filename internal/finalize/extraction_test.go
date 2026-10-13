package finalize

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func runFixture(fx *fixture) (Result, *FakePublisher, *MemoryDB, error) {
	pub := &FakePublisher{Login: "publisher"}
	db := NewMemoryDB()
	result, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: pub})
	return result, pub, db, err
}

// requireRejected asserts a verification failure that neither publishes nor
// records history.
func requireRejected(t *testing.T, fx *fixture, want string) {
	t.Helper()
	_, pub, db, err := runFixture(fx)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err=%v, want %q", err, want)
	}
	if pub.Creates != 0 || len(db.Runs) != 0 {
		t.Fatalf("rejected run published or recorded: creates=%d runs=%d", pub.Creates, len(db.Runs))
	}
}

func (fx *fixture) setExtracted(doc []byte) {
	fx.extracted = doc
	fx.extraction.ExtractionOutput = &manifests.RetainedObject{Path: "extraction-output", SizeBytes: int64(len(doc)), SHA256: sumOf(doc)}
	fx.putBytes(manifests.ExtractionPath(fx.extraction.ReviewerKey(), fx.normID, "extraction-output"), doc)
	fx.putManifests()
}

func (fx *fixture) addFailedProvider(provider, attemptID string, class reviewer.Classification) {
	failed := fx.provider
	failed.Provider, failed.ProviderAttemptID, failed.Model = provider, attemptID, "gemini"
	failed.Outcome, failed.Classification, failed.NativeOutput = "failed", string(class), nil
	fx.failed = append(fx.failed, failed)
	fx.run.SelectedReviewers = append(fx.run.SelectedReviewers, provider)
}

func TestFinalizePublishesSelectedCommentUnchangedWithNonblockingWarning(t *testing.T) {
	fx := newFixture(t)
	fx.warnings.Warnings = []manifests.FidelityWarningRecord{{
		FindingID: fixtureFindingID, Provider: reviewer.Codex, ProviderAttemptID: fx.providerID,
		GroupRepresentative: fixtureFindingID, Selected: true, Reason: "The comment may overstate the source.",
	}}
	fx.putManifests()
	result, pub, db, err := runFixture(fx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != "success" || result.FidelityWarnings != 1 || pub.Creates != 1 || len(db.Runs) != 1 {
		t.Fatalf("warning blocked or was not counted: result=%+v creates=%d", result, pub.Creates)
	}
	review, err := normalize.Revalidate(fx.canonical)
	if err != nil {
		t.Fatal(err)
	}
	want := "# Multi-agent review\n\n" + review.OverallMarkdown + "\n\n" + MarkerLine(fx.runID)
	if pub.LastCreate.Event != "COMMENT" || pub.LastCreate.Body != want {
		t.Fatalf("finalizer rewrote the selected publication:\n%s", pub.LastCreate.Body)
	}
	if strings.Contains(pub.LastCreate.Body, "overstate") || strings.Contains(pub.LastCreate.Body, "⚠") {
		t.Fatal("protected warning text reached the publication")
	}
}

func TestFinalizeRejectsWarningsNotLinkedToVerifiedFindings(t *testing.T) {
	valid := func(fx *fixture) manifests.FidelityWarningRecord {
		return manifests.FidelityWarningRecord{FindingID: fixtureFindingID, Provider: reviewer.Codex, ProviderAttemptID: fx.providerID, GroupRepresentative: fixtureFindingID, Selected: true, Reason: "Advisory."}
	}
	for _, tc := range []struct {
		name, want string
		mutate     func(*fixture, *manifests.FidelityWarningRecord)
	}{
		{"unknown finding", "unknown finding", func(fx *fixture, w *manifests.FidelityWarningRecord) {
			w.FindingID, w.GroupRepresentative = "codex-entry-9", "codex-entry-9"
		}},
		{"unknown representative", "unknown group representative", func(fx *fixture, w *manifests.FidelityWarningRecord) {
			w.GroupRepresentative, w.Selected = "codex-entry-9", false
		}},
		{"other provider attempt", "not linked to a verified extraction", func(fx *fixture, w *manifests.FidelityWarningRecord) {
			w.ProviderAttemptID = "codexattempt0002"
		}},
		{"reviewer without extraction", "not linked to a verified extraction", func(fx *fixture, w *manifests.FidelityWarningRecord) {
			w.Provider = reviewer.Grok
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			w := valid(fx)
			tc.mutate(fx, &w)
			fx.warnings.Warnings = []manifests.FidelityWarningRecord{w}
			fx.putManifests()
			if tc.name == "reviewer without extraction" {
				// putManifests links every warning to the Codex extraction;
				// restore the Grok path so only the missing linkage remains.
				fx.warnings.Warnings[0].Extraction.Path = manifests.ExtractionAttemptPath(reviewer.Grok, fx.normID)
				wsize, wsum := artifacts.HashBytes(fx.putJSON(manifests.NormalizationWarningsPath(fx.normID), fx.warnings))
				fx.norm.Warnings = &manifests.RetainedObject{Path: "warnings", SizeBytes: wsize, SHA256: wsum}
				fx.putJSON(manifests.NormalizationAttemptPath(fx.normID), fx.norm)
			}
			requireRejected(t, fx, tc.want)
		})
	}
	t.Run("other normalization attempt", func(t *testing.T) {
		fx := newFixture(t)
		fx.warnings.RunID = "otherrunidentity"
		fx.putManifests()
		requireRejected(t, fx, "do not match the normalization attempt")
	})
	t.Run("corrupt bytes", func(t *testing.T) {
		fx := newFixture(t)
		fx.putBytes(manifests.NormalizationWarningsPath(fx.normID), []byte(`{"tampered":true}`+"\n"))
		requireRejected(t, fx, "retained output could not be verified")
	})
	t.Run("missing object", func(t *testing.T) {
		fx := newFixture(t)
		delete(fx.store.objects, fx.key(manifests.NormalizationWarningsPath(fx.normID)))
		requireRejected(t, fx, "retained output could not be verified")
	})
	t.Run("missing identity", func(t *testing.T) {
		fx := newFixture(t)
		fx.putManifests()
		fx.norm.Warnings = nil
		fx.putJSON(manifests.NormalizationAttemptPath(fx.normID), fx.norm)
		requireRejected(t, fx, "missing output")
	})
}

func TestFinalizeRejectsMismatchedExtractionLinkage(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		mutate     func(*fixture)
	}{
		{"source digest", "not linked to the native review", func(fx *fixture) { fx.extraction.Input.Source.SHA256 = strings.Repeat("e", 64) }},
		{"provider attempt manifest", "not linked to the provider attempt", func(fx *fixture) { fx.extraction.Input.ProviderAttempt.SizeBytes++ }},
		{"run manifest", "not linked to the run manifest", func(fx *fixture) { fx.extraction.Input.RunManifest.SHA256 = strings.Repeat("e", 64) }},
		{"run", "does not match its reviewer or normalization attempt", func(fx *fixture) { fx.extraction.RunID = "otherrunidentity" }},
		// Internally consistent manifests for another attempt: only the
		// finalizer's cross-manifest linkage can reject them.
		{"provider attempt", "does not match its reviewer or normalization attempt", func(fx *fixture) {
			fx.extraction.ProviderAttemptID = "codexattempt0002"
			fx.extraction.Input.ProviderAttempt.Path = manifests.ProviderAttemptPath(reviewer.Codex, "codexattempt0002")
			fx.extraction.Input.Source.Path = manifests.ProviderOutputPath(reviewer.Codex, "codexattempt0002")
		}},
		{"normalization attempt", "does not match its reviewer or normalization attempt", func(fx *fixture) {
			fx.extraction.NormalizationAttemptID = "othernormattempt"
			fx.extraction.ExecutionEvidence.Path = manifests.ExtractionPath(reviewer.Codex, "othernormattempt", "evidence/call-1/index.json")
		}},
		{"model selection", "extraction model does not match", func(fx *fixture) { fx.extraction.Reasoning = "high" }},
		{"agent selection", "extraction model does not match", func(fx *fixture) { fx.extraction.Agent = reviewer.Claude }},
		{"failed extraction", "links an unsuccessful extraction", func(fx *fixture) {
			fx.extraction.Outcome, fx.extraction.Classification, fx.extraction.ExtractionOutput = "failed", string(reviewer.InvalidOutput), nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			tc.mutate(fx)
			fx.putManifests()
			requireRejected(t, fx, tc.want)
		})
	}
	t.Run("reviewer instance", func(t *testing.T) {
		fx := newFixture(t)
		// The same bytes at another reviewer's canonical path must not be
		// accepted for this reviewer.
		fx.extraction.ReviewerID = "codex-other"
		fx.extraction.ExecutionEvidence.Path = manifests.ExtractionPath("codex-other", fx.normID, "evidence/call-1/index.json")
		raw := fx.putJSON(manifests.ExtractionAttemptPath("codex-other", fx.normID), fx.extraction)
		size, sum := artifacts.HashBytes(raw)
		fx.norm.Input.Providers[0].Extraction = &manifests.LinkedObject{Path: manifests.ExtractionAttemptPath(reviewer.Codex, fx.normID), SizeBytes: size, SHA256: sum}
		fx.putBytes(manifests.ExtractionAttemptPath(reviewer.Codex, fx.normID), raw)
		fx.putJSON(manifests.NormalizationAttemptPath(fx.normID), fx.norm)
		requireRejected(t, fx, "does not match its reviewer or normalization attempt")
	})
}

func TestFinalizeChecksFrozenCombinationSelection(t *testing.T) {
	for _, change := range []string{"none", "agent", "omitted agent", "model", "reasoning"} {
		t.Run(change, func(t *testing.T) {
			fx := newFixture(t)
			settings := reviewsettings.Defaults()
			settings.Combination = &reviewsettings.AgentSelection{Agent: reviewer.Claude, Selection: reviewsettings.Selection{Model: "sonnet", Reasoning: "high"}}
			fx.run.Settings = &reviewsettings.Snapshot{RepositoryID: fx.run.Repository.ID, Revision: 1, Settings: settings}
			fx.norm.Agent, fx.norm.Model, fx.norm.Reasoning = reviewer.Claude, "sonnet", "high"
			switch change {
			case "agent":
				fx.norm.Agent = reviewer.Grok
			case "omitted agent":
				fx.norm.Agent = ""
			case "model":
				fx.norm.Model = "other-model"
			case "reasoning":
				fx.norm.Reasoning = "low"
			}
			fx.putAll()
			if change != "none" {
				requireRejected(t, fx, "does not match the combination selection")
				return
			}
			_, pub, _, err := runFixture(fx)
			if err != nil || pub.Creates != 1 {
				t.Fatalf("independent combination selection rejected: %v creates=%d", err, pub.Creates)
			}
		})
	}
}

func TestFinalizeRecordsFailedCombinationBeforeInputOnlyWithVerifiedSelection(t *testing.T) {
	for _, change := range []string{"historical Codex", "matching Claude", "omitted Claude agent", "mismatched model"} {
		t.Run(change, func(t *testing.T) {
			fx := newFixture(t)
			settings := reviewsettings.Defaults()
			if change != "historical Codex" {
				settings.Combination = &reviewsettings.AgentSelection{Agent: reviewer.Claude, Selection: reviewsettings.Selection{Model: "sonnet", Reasoning: "high"}}
				fx.norm.Agent, fx.norm.Model, fx.norm.Reasoning = reviewer.Claude, "sonnet", "high"
			}
			fx.run.Settings = &reviewsettings.Snapshot{RepositoryID: fx.run.Repository.ID, Revision: 1, Settings: settings}
			fx.putAll()
			fx.norm.Outcome, fx.norm.Classification = "failed", string(reviewer.InvalidRequest)
			fx.norm.Input, fx.norm.NormalizedOutput, fx.norm.CallLog, fx.norm.Instruction, fx.norm.OutputSchema, fx.norm.Warnings = nil, nil, nil, nil, nil, nil
			switch change {
			case "historical Codex", "omitted Claude agent":
				fx.norm.Agent = ""
			case "mismatched model":
				fx.norm.Model = "other-model"
			}
			fx.putJSON(manifests.NormalizationAttemptPath(fx.normID), fx.norm)
			if change == "omitted Claude agent" || change == "mismatched model" {
				requireRejected(t, fx, "does not match the combination selection")
				return
			}
			result, pub, db, err := runFixture(fx)
			if err != nil || result.Outcome != "failed" || pub.Creates != 0 || len(db.Runs) != 1 {
				t.Fatalf("valid early failure was not recorded: result=%+v creates=%d history=%d err=%v", result, pub.Creates, len(db.Runs), err)
			}
		})
	}
}

func TestFinalizeVerifiesEveryMandatoryExtractionArtifact(t *testing.T) {
	for _, tc := range []struct {
		name, object, want string
		body               []byte
	}{
		{"missing manifest", "manifest.json", "extraction manifest could not be verified", nil},
		{"corrupt manifest", "manifest.json", "extraction manifest could not be verified", []byte("{")},
		{"missing output", "extraction-output", "retained output could not be verified", nil},
		{"corrupt output", "extraction-output", "retained output could not be verified", []byte(`{"version":"x"}`)},
		{"missing instruction", "instruction", "versioned artifact could not be verified", nil},
		{"tampered instruction", "instruction", "versioned artifact could not be verified", []byte("rewrite freely")},
		{"missing call log", "call-log", "retained output could not be verified", nil},
		{"missing execution evidence", "evidence/call-1/index.json", "extraction execution evidence could not be verified", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			key := fx.key(manifests.ExtractionPath(reviewer.Codex, fx.normID, tc.object))
			if tc.body == nil {
				delete(fx.store.objects, key)
			} else {
				fx.store.objects[key] = tc.body
			}
			requireRejected(t, fx, tc.want)
		})
	}
	t.Run("output for another source", func(t *testing.T) {
		fx := newFixture(t)
		fx.setExtracted(extractFindings(t, []byte("other review!"), `{"kind":"finding","start_index":0,"end_index":13,"body":"other review!","comment":"### Other\n\nOther review."}`))
		requireRejected(t, fx, "extraction output failed revalidation")
	})
	t.Run("successful native without extraction", func(t *testing.T) {
		fx := newFixture(t)
		fx.norm.Input.Providers[0].Extraction = nil
		fx.putJSON(manifests.NormalizationAttemptPath(fx.normID), fx.norm)
		requireRejected(t, fx, "extraction identity is invalid")
	})
}

func TestFinalizePublishesVerifiedZeroFindingExtraction(t *testing.T) {
	fx := newFixture(t)
	fx.setExtracted(extractFindings(t, fx.native, `{"kind":"context","start_index":0,"end_index":13,"body":"useful review","reason":"Positive check."}`))
	canonical, err := normalize.Canonicalize([]byte(`{"overall_markdown":"1 of 1 reviewer completed. No findings were reported.","event":"COMMENT","inline_comments":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	fx.replaceNormalized(canonical.Canonical)
	fx.putManifests()
	result, pub, _, err := runFixture(fx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != "success" || pub.Creates != 1 || len(pub.LastCreate.Comments) != 0 ||
		!strings.Contains(pub.LastCreate.Body, "1 of 1 reviewer completed. No findings were reported.") {
		t.Fatalf("zero-finding review=%+v result=%+v", pub.LastCreate, result)
	}
	// A zero-finding extraction cannot anchor a warning.
	fx.warnings.Warnings = []manifests.FidelityWarningRecord{{FindingID: fixtureFindingID, Provider: reviewer.Codex, ProviderAttemptID: fx.providerID, GroupRepresentative: fixtureFindingID, Selected: true, Reason: "Advisory."}}
	fx.putManifests()
	requireRejected(t, fx, "unknown finding")
}

func TestFinalizeRequiresHostRenderedAvailabilityWithoutAppending(t *testing.T) {
	line := "Antigravity · gemini unavailable (launch_failed)."
	lead := "1 of 2 reviewers completed. 1 finding consolidated into 1 comment (0 inline, 1 general).\n\n" + line
	for _, tc := range []struct {
		name, overall string
		ok            bool
	}{
		{"legacy present", lead, true},
		{"current present", strings.ReplaceAll(lead, line, "Antigravity · gemini unavailable: could not start — ask the operator to inspect the worker setup."), true},
		{"omitted", "1 of 2 reviewers completed. 1 finding consolidated into 1 comment (0 inline, 1 general).", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.addFailedProvider(reviewer.Antigravity, "agyattempt000001", reviewer.LaunchFailed)
			canonical, err := normalize.Canonicalize([]byte(`{"overall_markdown":` + quote(tc.overall) + `,"event":"COMMENT","inline_comments":[{"body":"Inline finding.","path":"README","line":1,"side":"RIGHT"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			fx.canonical = canonical.Canonical
			fx.norm.NormalizedOutput = &manifests.RetainedObject{Path: "normalized-output", SizeBytes: int64(len(fx.canonical)), SHA256: sumOf(fx.canonical)}
			fx.putAll()
			if !tc.ok {
				requireRejected(t, fx, "omits a verified unavailable reviewer")
				return
			}
			_, pub, _, err := runFixture(fx)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(pub.LastCreate.Body, "Antigravity · gemini unavailable") != 1 || !strings.Contains(pub.LastCreate.Body, "\n\n"+tc.overall+"\n\n") {
				t.Fatalf("availability was rewritten: %s", pub.LastCreate.Body)
			}
			got := pub.LastCreate.Comments
			if len(got) != 1 || got[0].Path != "README" || got[0].Line != 1 || got[0].Side != "RIGHT" || got[0].Body != "Inline finding." {
				t.Fatalf("representative comment or location changed: %+v", got)
			}
		})
	}
}

func TestFinalizePublishesHostQuotaGuidanceAndValidatedReset(t *testing.T) {
	fx := newFixture(t)
	fx.addFailedProvider(reviewer.Muse, "museattempt00001", reviewer.UsageLimit)
	failed := &fx.failed[0]
	failed.Model = "muse-spark"
	err := reviewer.ClassifyNativeFailure(reviewer.Muse, "exec", reviewer.ProcessResult{ExitCode: 1,
		Stderr: []byte("run ended with Failed: API error 429 [request_id=private-native-id]: Subscription quota exhausted. Your usage window resets at 2026-10-05T00:00:00Z. (rate_limit_error)")}, nil)
	failed.Failure = reviewer.FailureSummary(err)
	fx.setExtracted(extractFindings(t, fx.native, `{"kind":"context","start_index":0,"end_index":13,"body":"useful review","reason":"Positive check."}`))
	grouped, err := normalize.RunGrouping(context.Background(), normalize.NewCodex(reviewer.Config{}), normalize.PipelineWork{Model: "test", Reasoning: "low", WorkDir: t.TempDir()},
		[]normalize.ProviderSource{providerSource(fx.run, fx.provider, fx.native), providerSource(fx.run, *failed, nil)}, nil)
	if err != nil || grouped.Final == nil || len(grouped.Log) != 0 {
		t.Fatalf("host summary did not render without a model call: %v", err)
	}
	fx.replaceNormalized(grouped.Final.Canonical)
	fx.putAll()
	result, pub, db, err := runFixture(fx)
	if err != nil || pub.Creates != 1 || len(db.Runs) != 1 || result.Publication == nil {
		t.Fatalf("partial review did not publish: result=%+v err=%v", result, err)
	}
	for _, want := range []string{
		"1 of 2 reviewers completed. No findings were reported.",
		"Muse · muse-spark unavailable: subscription usage limit reached",
		"wait for the provider allowance to reset",
		"this review will not retry automatically",
		normalize.LiteralMarkdown("vendor reports usage window resets at 2026-10-05T00:00:00Z"),
	} {
		if !strings.Contains(pub.LastCreate.Body, want) {
			t.Fatalf("publication lacks %q: %s", want, pub.LastCreate.Body)
		}
	}
	if strings.Contains(pub.LastCreate.Body, "private-native-id") || strings.Contains(pub.LastCreate.Body, normalize.LiteralMarkdown("private-native-id")) || strings.Contains(pub.LastCreate.Body, "Resume") || strings.Count(pub.LastCreate.Body, "Muse · muse-spark unavailable") != 1 || pub.LastCreate.Event != "COMMENT" {
		t.Fatalf("unsafe, duplicated, or misleading publication: %+v", pub.LastCreate)
	}
}

// Reviews already committed by the deployed build escaped diagnostics with the
// label escaper, and current output can omit diagnostics at the size limit;
// both carry the verified guidance sentence and must finalize unchanged.
func TestFinalizeVerifiesEachUnavailableDiagnosticRendering(t *testing.T) {
	for _, tc := range []struct {
		name       string
		diagnostic func(string) string
	}{
		{"deployed label escaping", func(failure string) string { return "\n\nDiagnostic: " + normalize.EscapeMarkdown(failure) }},
		{"omitted at size limit", func(string) string {
			return "\n\n" + normalize.DiagnosticsOmittedNote
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.addFailedProvider(reviewer.Muse, "museattempt00001", reviewer.UsageLimit)
			failed := &fx.failed[0]
			failed.Model = "muse-spark"
			failed.Failure = "muse exec: usage_limit: subscription quota was exhausted; vendor reports usage window resets at 2026-10-05T00:00:00Z (exit code 1)"
			fx.setExtracted(extractFindings(t, fx.native, `{"kind":"context","start_index":0,"end_index":13,"body":"useful review","reason":"Positive check."}`))
			grouped, err := normalize.RunGrouping(context.Background(), normalize.NewCodex(reviewer.Config{}), normalize.PipelineWork{Model: "test", Reasoning: "low", WorkDir: t.TempDir()},
				[]normalize.ProviderSource{providerSource(fx.run, fx.provider, fx.native), providerSource(fx.run, *failed, nil)}, nil)
			if err != nil || grouped.Final == nil {
				t.Fatalf("host summary: %v", err)
			}
			review := grouped.Final.Review
			current := "\n\nDiagnostic: " + normalize.LiteralMarkdown(failed.Failure)
			if !strings.Contains(review.OverallMarkdown, current) {
				t.Fatalf("current diagnostic missing: %s", review.OverallMarkdown)
			}
			review.OverallMarkdown = strings.Replace(review.OverallMarkdown, current, tc.diagnostic(failed.Failure), 1)
			raw, _ := json.Marshal(review)
			canonical, err := normalize.Canonicalize(raw)
			if err != nil {
				t.Fatal(err)
			}
			fx.replaceNormalized(canonical.Canonical)
			fx.putAll()
			_, pub, _, err := runFixture(fx)
			if err != nil || pub.Creates != 1 || !strings.Contains(pub.LastCreate.Body, tc.diagnostic(failed.Failure)) || strings.Count(pub.LastCreate.Body, "Muse · muse-spark unavailable") != 1 {
				t.Fatalf("retained rendering did not finalize unchanged: err=%v body=%s", err, pub.LastCreate.Body)
			}
		})
	}
}

func TestFinalizeRejectsCurrentNonCommentEvent(t *testing.T) {
	fx := newFixture(t)
	canonical, err := normalize.Canonicalize([]byte(`{"overall_markdown":"1 of 1 reviewer completed. No findings were reported.","event":"APPROVE","inline_comments":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	fx.replaceNormalized(canonical.Canonical)
	requireRejected(t, fx, "not a COMMENT review")
}

// Released v6 history grouped and extracted in one task from a composed model
// input; its model-authored summary is completed with verified availability.
func TestFinalizeRetainsReleasedV6HistoryBehavior(t *testing.T) {
	fx := newFixture(t)
	fx.addFailedProvider(reviewer.Antigravity, "agyattempt000001", reviewer.LaunchFailed)
	fx.putAll()
	modelInput := []byte(`{"providers":[]}`)
	canonical, err := normalize.Canonicalize([]byte(`{"overall_markdown":"Model summary.","event":"REQUEST_CHANGES","inline_comments":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	instruction := []byte("released v6 instruction")
	fx.putBytes(manifests.NormalizationInstructionPath(fx.normID), instruction)
	fx.putBytes(manifests.NormalizationModelInputPath(fx.normID), modelInput)
	fx.putBytes(manifests.NormalizationOutputPath(fx.normID), canonical.Canonical)
	fx.norm.SchemaVersion = "normalization-attempt-manifest.v6"
	fx.norm.Instruction = &manifests.VersionedObject{Path: "instruction", SizeBytes: int64(len(instruction)), SHA256: sumOf(instruction), Version: "normalization-instruction.v6"}
	fx.norm.OutputSchema.Version = "normalized-review.v3"
	fx.norm.ModelInput = &manifests.RetainedObject{Path: "model-input", SizeBytes: int64(len(modelInput)), SHA256: sumOf(modelInput)}
	fx.norm.Input.ModelInput = &manifests.LinkedObject{Path: "model-input", SizeBytes: int64(len(modelInput)), SHA256: sumOf(modelInput)}
	fx.norm.NormalizedOutput = &manifests.RetainedObject{Path: "normalized-output", SizeBytes: int64(len(canonical.Canonical)), SHA256: sumOf(canonical.Canonical)}
	fx.norm.Warnings = nil
	for i := range fx.norm.Input.Providers {
		fx.norm.Input.Providers[i].Extraction = nil
	}
	fx.putJSON(manifests.NormalizationAttemptPath(fx.normID), fx.norm)

	result, pub, _, err := runFixture(fx)
	if err != nil {
		t.Fatal(err)
	}
	if result.FidelityWarnings != 0 || pub.LastCreate.Event != "COMMENT" ||
		!strings.Contains(pub.LastCreate.Body, "Model summary.\n\nAntigravity · gemini unavailable (launch_failed).") {
		t.Fatalf("v6 publication=%+v", pub.LastCreate)
	}

	fx.norm.Input.ModelInput.SHA256 = strings.Repeat("e", 64)
	fx.putJSON(manifests.NormalizationAttemptPath(fx.normID), fx.norm)
	requireRejected(t, fx, "model input identity is invalid")
}

func TestFinalizePublishesNearLimitReleasedReviewWithLongDiagnostic(t *testing.T) {
	for _, version := range []string{"v5", "v6"} {
		t.Run(version, func(t *testing.T) {
			fx := newFixture(t)
			fx.addFailedProvider(reviewer.Antigravity, "agyattempt000001", reviewer.LaunchFailed)
			fx.failed[0].Failure = "worker diagnostic: " + strings.Repeat("[", 2048-len("worker diagnostic: "))
			fx.putAll()
			original := strings.Repeat("x", normalize.MaxOverallMarkdownBytes)
			canonical, err := normalize.Canonicalize([]byte("{\"overall_markdown\":" + quote(original) + ",\"event\":\"COMMENT\",\"inline_comments\":[]}"))
			if err != nil {
				t.Fatal(err)
			}
			modelInput := []byte("{\"providers\":[]}")
			instruction := []byte("released " + version + " instruction")
			fx.putBytes(manifests.NormalizationInstructionPath(fx.normID), instruction)
			fx.putBytes(manifests.NormalizationModelInputPath(fx.normID), modelInput)
			fx.putBytes(manifests.NormalizationOutputPath(fx.normID), canonical.Canonical)
			fx.norm.SchemaVersion = "normalization-attempt-manifest." + version
			fx.norm.Instruction = &manifests.VersionedObject{Path: "instruction", SizeBytes: int64(len(instruction)), SHA256: sumOf(instruction), Version: "normalization-instruction." + version}
			fx.norm.OutputSchema.Version = "normalized-review.v3"
			fx.norm.ModelInput = &manifests.RetainedObject{Path: "model-input", SizeBytes: int64(len(modelInput)), SHA256: sumOf(modelInput)}
			fx.norm.Input.ModelInput = &manifests.LinkedObject{Path: "model-input", SizeBytes: int64(len(modelInput)), SHA256: sumOf(modelInput)}
			fx.norm.NormalizedOutput = &manifests.RetainedObject{Path: "normalized-output", SizeBytes: int64(len(canonical.Canonical)), SHA256: sumOf(canonical.Canonical)}
			if version == "v5" {
				fx.putBytes(manifests.NormalizationDraftPath(fx.normID), canonical.Canonical)
				fx.norm.DraftOutput = &manifests.RetainedObject{Path: "draft-output", SizeBytes: int64(len(canonical.Canonical)), SHA256: sumOf(canonical.Canonical)}
				fx.norm.RawModelOutputSHA256 = sumOf(canonical.Canonical)
			}
			fx.norm.Warnings = nil
			for i := range fx.norm.Input.Providers {
				fx.norm.Input.Providers[i].Extraction = nil
			}
			fx.putJSON(manifests.NormalizationAttemptPath(fx.normID), fx.norm)

			result, pub, _, err := runFixture(fx)
			if err != nil || result.Publication == nil || pub.Creates != 1 {
				t.Fatalf("valid released review did not publish: result=%+v err=%v", result, err)
			}
			if !strings.Contains(pub.LastCreate.Body, original+"\n\nAntigravity · gemini unavailable (launch_failed).") ||
				strings.Contains(pub.LastCreate.Body, "Diagnostic:") || pub.LastCreate.Event != "COMMENT" {
				t.Fatal("released review content or compact availability changed")
			}
		})
	}
}

func quote(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(value) + `"`
}

// A reviewer that failed before its snapshot and settings were resolved
// records no guessed model or label; the published availability line and the
// history row name the run's configured selection and label, or "unresolved"
// without one. The configured selections differ from the provider defaults,
// so a finalizer that guessed defaults would fail.
func TestEarlyFailedReviewerIsNamedByConfiguredSelection(t *testing.T) {
	configured := reviewsettings.Selection{Model: "gemini-3.8-pro-high", Reasoning: "high"}
	if reviewsettings.Defaults().Reviewers[reviewer.Antigravity].Selection == configured {
		t.Fatal("configured selection must differ from the provider default")
	}
	codex := reviewsettings.Defaults().Reviewers[reviewer.Codex]
	for _, tc := range []struct {
		name       string
		reviewerID string
		settings   func(*reviewsettings.Settings)
		line       string
		model      string
		reasoning  string
	}{
		{"configured provider row", "", func(s *reviewsettings.Settings) {
			s.Reviewers[reviewer.Antigravity] = reviewsettings.Reviewer{Enabled: true, Selection: configured}
		}, "Antigravity · gemini-3.8-pro-high · high reasoning unavailable: could not start — ask the operator to inspect the worker setup.", configured.Model, configured.Reasoning},
		{"configured labeled instance", "agy-fast", func(s *reviewsettings.Settings) {
			s.Instances = []reviewsettings.Instance{
				{ID: reviewer.Codex, Label: reviewer.Codex, Provider: reviewer.Codex, Reviewer: codex},
				{ID: "agy-fast", Label: "Fast", Provider: reviewer.Antigravity, Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: configured}},
			}
		}, "Antigravity · gemini-3.8-pro-high · Fast · high reasoning unavailable: could not start — ask the operator to inspect the worker setup.", configured.Model, configured.Reasoning},
		{"no configured selection", "", nil, "Antigravity · " + manifests.UnresolvedSelection + " unavailable: could not start — ask the operator to inspect the worker setup.", manifests.UnresolvedSelection, manifests.UnresolvedSelection},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.addFailedProvider(reviewer.Antigravity, "agyattempt000001", reviewer.LaunchFailed)
			early := &fx.failed[0]
			early.Model, early.Reasoning, early.ReviewIntensity, early.ReviewerLabel = manifests.UnresolvedSelection, manifests.UnresolvedSelection, "", ""
			early.RecordedBy = ""
			early.Input = manifests.InputIdentity{RunManifestPath: "run-manifest.json"}
			if tc.reviewerID != "" {
				early.ReviewerID = tc.reviewerID
				fx.run.SelectedReviewers[len(fx.run.SelectedReviewers)-1] = tc.reviewerID
			}
			if tc.settings != nil {
				settings := reviewsettings.Defaults()
				tc.settings(&settings)
				fx.run.Settings = &reviewsettings.Snapshot{RepositoryID: fx.run.Repository.ID, Revision: 1, Settings: settings}
			}
			canonical, err := normalize.Canonicalize([]byte(`{"overall_markdown":` + quote("1 of 2 reviewers completed. 1 finding consolidated into 1 comment (0 inline, 1 general).\n\n"+tc.line) + `,"event":"COMMENT","inline_comments":[]}`))
			if err != nil {
				t.Fatal(err)
			}
			fx.canonical = canonical.Canonical
			fx.norm.NormalizedOutput = &manifests.RetainedObject{Path: "normalized-output", SizeBytes: int64(len(fx.canonical)), SHA256: sumOf(fx.canonical)}
			fx.putAll()
			if !fx.failed[0].UnverifiedInput() {
				t.Fatal("fixture attempt is not an early failure")
			}
			_, pub, db, err := runFixture(fx)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(pub.LastCreate.Body, tc.line) {
				t.Fatalf("availability line=%s", pub.LastCreate.Body)
			}
			row, ok := db.Attempts[fx.runID+"/antigravity/provider/agyattempt000001"]
			if !ok || row.Model != tc.model || row.Reasoning != tc.reasoning {
				t.Fatalf("history row=%+v ok=%v attempts=%v", row, ok, db.Attempts)
			}
		})
	}
}
