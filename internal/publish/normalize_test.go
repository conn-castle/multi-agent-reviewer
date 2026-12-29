package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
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

func (fx *fixture) setNormalized(doc []byte) {
	fx.normalized = doc
	fx.normalization.NormalizationOutput = &manifests.RetainedObject{Path: "extraction-output", SizeBytes: int64(len(doc)), SHA256: sumOf(doc)}
	fx.putManifests()
}

func (fx *fixture) addFailedProvider(provider, attemptID string, class reviewer.Classification) {
	failed := fx.provider
	failed.Provider, failed.ProviderAttemptID, failed.Model = provider, attemptID, "gemini"
	failed.Outcome, failed.Classification, failed.NativeOutput = "failed", string(class), nil
	fx.failed = append(fx.failed, failed)
	fx.run.SelectedReviewers = append(fx.run.SelectedReviewers, provider)
}

func TestPublishPublishesSelectedCommentUnchangedWithNonblockingWarning(t *testing.T) {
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
	review, err := findings.Revalidate(fx.canonical)
	if err != nil {
		t.Fatal(err)
	}
	want := "# Multi-agent review\n\n" + review.OverallMarkdown + "\n\n" + MarkerLine(fx.runID)
	if pub.LastCreate.Event != "COMMENT" || pub.LastCreate.Body != want {
		t.Fatalf("Publish task rewrote the selected publication:\n%s", pub.LastCreate.Body)
	}
	if strings.Contains(pub.LastCreate.Body, "overstate") || strings.Contains(pub.LastCreate.Body, "⚠") {
		t.Fatal("protected warning text reached the publication")
	}
}

func TestPublishRejectsWarningsNotLinkedToVerifiedFindings(t *testing.T) {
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
		{"other provider attempt", "not linked to a verified normalization", func(fx *fixture, w *manifests.FidelityWarningRecord) {
			w.ProviderAttemptID = "codexattempt0002"
		}},
		{"reviewer without normalization", "not linked to a verified normalization", func(fx *fixture, w *manifests.FidelityWarningRecord) {
			w.Provider = reviewer.Grok
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			w := valid(fx)
			tc.mutate(fx, &w)
			fx.warnings.Warnings = []manifests.FidelityWarningRecord{w}
			fx.putManifests()
			if tc.name == "reviewer without normalization" {
				// putManifests links every warning to the Codex normalization;
				// restore the Grok path so only the missing linkage remains.
				fx.warnings.Warnings[0].Normalization.Path = manifests.NormalizeResultPath(reviewer.Grok, fx.normID)
				raw, err := json.Marshal(fx.warnings)
				if err != nil {
					t.Fatal(err)
				}
				wsize, wsum := artifacts.HashBytes(raw)
				fx.norm.Warnings = &manifests.RetainedObject{Path: "warnings", SizeBytes: wsize, SHA256: wsum}
				fx.putConsolidation()
			}
			requireRejected(t, fx, tc.want)
		})
	}
	t.Run("other normalization attempt", func(t *testing.T) {
		fx := newFixture(t)
		fx.warnings.RunID = "otherrunidentity"
		fx.putManifests()
		requireRejected(t, fx, "do not match the consolidation attempt")
	})
	t.Run("missing identity", func(t *testing.T) {
		fx := newFixture(t)
		fx.putManifests()
		fx.norm.Warnings = nil
		fx.putConsolidation()
		requireRejected(t, fx, "missing output")
	})
	for _, tc := range []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{"tampered embedded warnings", func(body []byte) []byte {
			return bytes.Replace(body, []byte("Advisory."), []byte("Tampered."), 1)
		}},
		{"removed embedded warnings", func([]byte) []byte { return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.warnings.Warnings = []manifests.FidelityWarningRecord{valid(fx)}
			fx.putManifests()
			path := manifests.ConsolidateResultPath(fx.normID)
			result, err := manifests.DecodeConsolidateResult(fx.store.objects[fx.key(path)])
			if err != nil {
				t.Fatalf("valid Consolidate fixture: %v", err)
			}
			// Keep the manifest's warning pin while changing the embedded bytes.
			result.Warnings = tc.mutate(result.Warnings)
			fx.putBytes(path, testevidence.Gzip(t, result))
			requireRejected(t, fx, "embedded warnings failed size or checksum verification")
		})
	}
}

func TestPublishRejectsTamperedNormalizeMembers(t *testing.T) {
	for _, tc := range []struct {
		member string
		mutate func(*manifests.NormalizeResult)
	}{
		{"instruction", func(r *manifests.NormalizeResult) {
			r.Instruction = bytes.Repeat([]byte{'x'}, len(r.Instruction))
		}},
		{"call log", func(r *manifests.NormalizeResult) {
			r.CallLog = []byte("[]\n\n")
		}},
	} {
		t.Run(tc.member, func(t *testing.T) {
			fx := newFixture(t)
			link := fx.norm.Input.Providers[0].Normalization
			result, err := manifests.DecodeNormalizeResult(fx.store.objects[fx.key(link.Path)])
			if err != nil {
				t.Fatalf("valid Normalize fixture: %v", err)
			}
			// Only update the enclosing result's pin so Publish checks the
			// changed member against its original manifest pin.
			tc.mutate(&result)
			raw := testevidence.Gzip(t, result)
			fx.putBytes(link.Path, raw)
			link.SizeBytes, link.SHA256 = artifacts.HashBytes(raw)
			fx.putConsolidation()
			requireRejected(t, fx, "embedded "+tc.member+" failed size or checksum verification")
		})
	}
}

func TestPublishRejectsMismatchedNormalizationLinkage(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		mutate     func(*fixture)
	}{
		{"source digest", "not linked to the native review", func(fx *fixture) { fx.normalization.Input.Source.SHA256 = strings.Repeat("e", 64) }},
		{"provider attempt manifest", "not linked to the provider attempt", func(fx *fixture) { fx.normalization.Input.ProviderAttempt.SizeBytes++ }},
		{"run manifest", "not linked to the run manifest", func(fx *fixture) { fx.normalization.Input.RunManifest.SHA256 = strings.Repeat("e", 64) }},
		{"run", "normalization manifest could not be verified", func(fx *fixture) { fx.normalization.RunID = "otherrunidentity" }},
		// The loader rejects a result stored under a different branch or attempt.
		{"provider attempt", "normalization manifest could not be verified", func(fx *fixture) {
			fx.normalization.ProviderAttemptID = "codexattempt0002"
		}},
		{"normalization attempt", "normalization manifest could not be verified", func(fx *fixture) {
			fx.normalization.ConsolidationAttemptID = "othernormattempt"
		}},
		// The path uses the same reviewer key, but the bound Review manifest
		// omitted the reviewer ID. Publish requires the exact identity.
		{"reviewer ID alias", "normalization attempt does not match its reviewer or consolidation attempt", func(fx *fixture) {
			fx.normalization.ReviewerID = reviewer.Codex
		}},
		{"model selection", "normalization model does not match", func(fx *fixture) { fx.normalization.Reasoning = "high" }},
		{"agent selection", "normalization model does not match", func(fx *fixture) { fx.normalization.Agent = reviewer.Claude }},
		{"failed normalization", "links an unsuccessful normalization", func(fx *fixture) {
			fx.normalization.Outcome, fx.normalization.Classification, fx.normalization.NormalizationOutput = "failed", string(reviewer.InvalidOutput), nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			tc.mutate(fx)
			fx.putManifests()
			requireRejected(t, fx, tc.want)
		})
	}
	t.Run("different reviewer at the expected path", func(t *testing.T) {
		fx := newFixture(t)
		fx.normalization.ReviewerID = "codex-other"
		reviewPath := manifests.ReviewResultPath(fx.normalization.Provider, fx.normalization.ReviewerKey(), fx.providerID)
		fx.normalization.Input.ProviderAttempt.Path = reviewPath
		fx.normalization.Input.Source.Path = reviewPath
		fx.putManifests()

		link := fx.norm.Input.Providers[0].Normalization
		otherPath := link.Path
		raw := fx.store.objects[fx.key(otherPath)]
		expectedPath := manifests.NormalizeResultPath(fx.provider.ReviewerKey(), fx.normID)
		fx.putBytes(expectedPath, raw)
		delete(fx.store.objects, fx.key(otherPath))
		// The linked size and digest still match the bytes at the expected key.
		link.Path = expectedPath
		fx.putConsolidation()
		requireRejected(t, fx, "Normalize result does not match its reviewer or consolidation attempt")
	})
}

func TestPublishChecksFrozenConsolidateSelection(t *testing.T) {
	for _, change := range []string{"none", "agent", "omitted agent", "model", "reasoning"} {
		t.Run(change, func(t *testing.T) {
			fx := newFixture(t)
			settings := reviewsettings.Defaults()
			settings.Consolidate = &reviewsettings.AgentSelection{Agent: reviewer.Claude, Selection: reviewsettings.Selection{Model: "sonnet", Reasoning: "high"}}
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
				requireRejected(t, fx, map[bool]string{true: "agent", false: "does not match the consolidation selection"}[change == "omitted agent"])
				return
			}
			_, pub, _, err := runFixture(fx)
			if err != nil || pub.Creates != 1 {
				t.Fatalf("independent Consolidate selection rejected: %v creates=%d", err, pub.Creates)
			}
		})
	}
}

func TestPublishRecordsFailedConsolidationBeforeInputOnlyWithVerifiedSelection(t *testing.T) {
	for _, change := range []string{"matching Codex", "matching Claude", "omitted Claude agent", "mismatched model"} {
		t.Run(change, func(t *testing.T) {
			fx := newFixture(t)
			settings := reviewsettings.Defaults()
			if change != "matching Codex" {
				settings.Consolidate = &reviewsettings.AgentSelection{Agent: reviewer.Claude, Selection: reviewsettings.Selection{Model: "sonnet", Reasoning: "high"}}
				fx.norm.Agent, fx.norm.Model, fx.norm.Reasoning = reviewer.Claude, "sonnet", "high"
			}
			fx.run.Settings = &reviewsettings.Snapshot{RepositoryID: fx.run.Repository.ID, Revision: 1, Settings: settings}
			fx.putAll()
			fx.norm.Outcome, fx.norm.Classification = "failed", string(reviewer.InvalidRequest)
			fx.norm.Input, fx.norm.ConsolidatedOutput, fx.norm.CallLog, fx.norm.Instruction, fx.norm.OutputSchema, fx.norm.Warnings = nil, nil, nil, nil, nil, nil
			switch change {
			case "omitted Claude agent":
				fx.norm.Agent = ""
			case "mismatched model":
				fx.norm.Model = "other-model"
			}
			fx.putConsolidation()
			if change == "omitted Claude agent" || change == "mismatched model" {
				requireRejected(t, fx, map[bool]string{true: "agent", false: "does not match the consolidation selection"}[change == "omitted Claude agent"])
				return
			}
			pub, db := &FakePublisher{}, NewMemoryDB()
			result, err := Run(t.Context(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: pub, AuthenticatePublisher: fx.unexpectedAuthentication})
			if err != nil || result.Outcome != "failed" || pub.Creates != 0 || len(db.Runs) != 1 {
				t.Fatalf("valid early failure was not recorded: result=%+v creates=%d history=%d err=%v", result, pub.Creates, len(db.Runs), err)
			}
		})
	}
}

func TestPublishVerifiesEveryMandatoryNormalizationArtifact(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"missing result", nil},
		{"corrupt result", []byte("{")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			key := fx.key(manifests.NormalizeResultPath(reviewer.Codex, fx.normID))
			if tc.body == nil {
				delete(fx.store.objects, key)
			} else {
				fx.store.objects[key] = tc.body
			}
			requireRejected(t, fx, "normalization manifest could not be verified")
		})
	}
	t.Run("output for another source", func(t *testing.T) {
		fx := newFixture(t)
		fx.setNormalized(normalizeFindings(t, []byte("other review!"), `{"kind":"finding","start_index":0,"end_index":13,"body":"other review!","comment":"### Other\n\nOther review."}`))
		requireRejected(t, fx, "normalization output failed revalidation")
	})
	t.Run("successful native without normalization", func(t *testing.T) {
		fx := newFixture(t)
		fx.norm.Input.Providers[0].Normalization = nil
		fx.putConsolidation()
		requireRejected(t, fx, "normalization identity is invalid")
	})
}

func TestPublishPublishesVerifiedZeroFindingNormalization(t *testing.T) {
	fx := newFixture(t)
	fx.setNormalized(normalizeFindings(t, fx.native, `{"kind":"context","start_index":0,"end_index":13,"body":"useful review","reason":"Positive check."}`))
	canonical, err := findings.Canonicalize([]byte(`{"overall_markdown":"1 of 1 reviewer completed. No findings were reported.","event":"COMMENT","inline_comments":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	fx.replaceConsolidated(canonical.Canonical)
	fx.run.ChangedLFSPaths = []string{`"assets/sound.wav"`, strconv.Quote("a`\n" + MarkerLine("ponmlkjihgfedcba"))}
	fx.putAll()
	result, pub, _, err := runFixture(fx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != "success" || pub.Creates != 1 || len(pub.LastCreate.Comments) != 0 ||
		!strings.Contains(pub.LastCreate.Body, "1 of 1 reviewer completed. No findings were reported.") {
		t.Fatalf("zero-finding review=%+v result=%+v", pub.LastCreate, result)
	}
	for _, want := range []string{"contents were not reviewed", "only the Git pointer", "Changed Git LFS files: 2", "    \"assets/sound.wav\"\n    \"a`\\n<!-- mar-review"} {
		if !strings.Contains(pub.LastCreate.Body, want) {
			t.Fatalf("review lacks %q: %s", want, pub.LastCreate.Body)
		}
	}
	// A zero-finding normalization cannot anchor a warning.
	fx.warnings.Warnings = []manifests.FidelityWarningRecord{{FindingID: fixtureFindingID, Provider: reviewer.Codex, ProviderAttemptID: fx.providerID, GroupRepresentative: fixtureFindingID, Selected: true, Reason: "Advisory."}}
	fx.putManifests()
	requireRejected(t, fx, "unknown finding")
}

func TestPublishRequiresHostRenderedAvailabilityWithoutAppending(t *testing.T) {
	line := "Antigravity · gemini unavailable (launch_failed)."
	lead := "1 of 2 reviewers completed. 1 finding consolidated into 1 comment (0 inline, 1 general).\n\n" + line
	const startupFailure = "antigravity startup: native_failed: provider failed to start before any review work began (exit code 1)"
	startupSentence := "Antigravity · gemini unavailable: " + reviewer.ProviderOutcomeText(reviewer.Antigravity, string(reviewer.NativeFailed), startupFailure) + "."
	for _, tc := range []struct {
		name, overall, failure string
		class                  reviewer.Classification
		ok                     bool
	}{
		{"current present", strings.ReplaceAll(lead, line, "Antigravity · gemini unavailable: could not finish because of a MAR setup problem — ask the operator to check the details and logs for this run."), "", reviewer.LaunchFailed, true},
		{"earlier wording accepted for rollout", strings.ReplaceAll(lead, line, "Antigravity · gemini unavailable: could not start — ask the operator to inspect the worker setup."), "", reviewer.LaunchFailed, true},
		{"earlier catch-all wording accepted for rollout", strings.ReplaceAll(lead, line, "Antigravity · gemini unavailable: failed — ask the operator to inspect the execution logs."), "", reviewer.InvalidRequest, true},
		{"proven startup failure present", strings.ReplaceAll(lead, line, startupSentence), startupFailure, reviewer.NativeFailed, true},
		{"proven startup failure with earlier general wording accepted for rollout", strings.ReplaceAll(lead, line, "Antigravity · gemini unavailable: provider process failed — ask the operator to inspect its logs."), startupFailure, reviewer.NativeFailed, true},
		{"proven startup failure with wrong classification sentence rejected", strings.ReplaceAll(lead, line, "Antigravity · gemini unavailable: could not start — ask the operator to inspect the worker setup."), startupFailure, reviewer.NativeFailed, false},
		{"generic native_failed with startup sentence rejected", strings.ReplaceAll(lead, line, startupSentence), "antigravity print: native_failed: native process exited nonzero (exit code 1)", reviewer.NativeFailed, false},
		{"omitted", "1 of 2 reviewers completed. 1 finding consolidated into 1 comment (0 inline, 1 general).", "", reviewer.LaunchFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.addFailedProvider(reviewer.Antigravity, "agyattempt000001", tc.class)
			if tc.failure != "" {
				fx.failed[len(fx.failed)-1].Failure = tc.failure
			}
			canonical, err := findings.Canonicalize([]byte(`{"overall_markdown":` + quote(tc.overall) + `,"event":"COMMENT","inline_comments":[{"body":"Inline finding.","path":"README","line":1,"side":"RIGHT"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			fx.canonical = canonical.Canonical
			fx.norm.ConsolidatedOutput = &manifests.RetainedObject{Path: "normalized-output", SizeBytes: int64(len(fx.canonical)), SHA256: sumOf(fx.canonical)}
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

func TestPublishPublishesHostQuotaGuidanceAndValidatedReset(t *testing.T) {
	fx := newFixture(t)
	fx.addFailedProvider(reviewer.Muse, "museattempt00001", reviewer.UsageLimit)
	failed := &fx.failed[0]
	failed.Model = "muse-spark"
	err := reviewer.ClassifyNativeFailure(reviewer.Muse, "exec", reviewer.ProcessResult{ExitCode: 1,
		Stderr: []byte("run ended with Failed: API error 429 [request_id=private-native-id]: Subscription quota exhausted. Your usage window resets at 2026-10-05T00:00:00Z. (rate_limit_error)")}, nil)
	failed.Failure = reviewer.FailureSummary(err)
	fx.setNormalized(normalizeFindings(t, fx.native, `{"kind":"context","start_index":0,"end_index":13,"body":"useful review","reason":"Positive check."}`))
	grouped, err := findings.RunConsolidate(context.Background(), findings.NewDispatch(reviewer.Config{}), findings.PipelineWork{Agent: "codex", Model: "test", Reasoning: "low", WorkDir: t.TempDir()},
		[]findings.ProviderSource{stage.ProviderSource(fx.run, fx.provider, fx.native), stage.ProviderSource(fx.run, *failed, nil)}, nil)
	if err != nil || grouped.Final == nil || len(grouped.Log) != 0 {
		t.Fatalf("host summary did not render without a model call: %v", err)
	}
	fx.replaceConsolidated(grouped.Final.Canonical)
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
		findings.LiteralMarkdown("vendor reports usage window resets at 2026-10-05T00:00:00Z"),
	} {
		if !strings.Contains(pub.LastCreate.Body, want) {
			t.Fatalf("publication lacks %q: %s", want, pub.LastCreate.Body)
		}
	}
	if strings.Contains(pub.LastCreate.Body, "private-native-id") || strings.Contains(pub.LastCreate.Body, findings.LiteralMarkdown("private-native-id")) || strings.Contains(pub.LastCreate.Body, "Resume") || strings.Count(pub.LastCreate.Body, "Muse · muse-spark unavailable") != 1 || pub.LastCreate.Event != "COMMENT" {
		t.Fatalf("unsafe, duplicated, or misleading publication: %+v", pub.LastCreate)
	}
}

// Reviews already committed by the deployed build escaped diagnostics with the
// label escaper, and current output can omit diagnostics at the size limit;
// both carry the verified guidance sentence and must publish unchanged.
func TestPublishVerifiesEachUnavailableDiagnosticRendering(t *testing.T) {
	for _, tc := range []struct {
		name       string
		diagnostic func(string) string
	}{
		{"deployed label escaping", func(failure string) string { return "\n\nDiagnostic: " + findings.EscapeMarkdown(failure) }},
		{"omitted at size limit", func(string) string {
			return "\n\n" + findings.DiagnosticsOmittedNote
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.addFailedProvider(reviewer.Muse, "museattempt00001", reviewer.UsageLimit)
			failed := &fx.failed[0]
			failed.Model = "muse-spark"
			failed.Failure = "muse exec: usage_limit: subscription quota was exhausted; vendor reports usage window resets at 2026-10-05T00:00:00Z (exit code 1)"
			fx.setNormalized(normalizeFindings(t, fx.native, `{"kind":"context","start_index":0,"end_index":13,"body":"useful review","reason":"Positive check."}`))
			grouped, err := findings.RunConsolidate(context.Background(), findings.NewDispatch(reviewer.Config{}), findings.PipelineWork{Agent: "codex", Model: "test", Reasoning: "low", WorkDir: t.TempDir()},
				[]findings.ProviderSource{stage.ProviderSource(fx.run, fx.provider, fx.native), stage.ProviderSource(fx.run, *failed, nil)}, nil)
			if err != nil || grouped.Final == nil {
				t.Fatalf("host summary: %v", err)
			}
			review := grouped.Final.Review
			current := "\n\nDiagnostic: " + findings.LiteralMarkdown(failed.Failure)
			if !strings.Contains(review.OverallMarkdown, current) {
				t.Fatalf("current diagnostic missing: %s", review.OverallMarkdown)
			}
			review.OverallMarkdown = strings.Replace(review.OverallMarkdown, current, tc.diagnostic(failed.Failure), 1)
			raw, _ := json.Marshal(review)
			canonical, err := findings.Canonicalize(raw)
			if err != nil {
				t.Fatal(err)
			}
			fx.replaceConsolidated(canonical.Canonical)
			fx.putAll()
			_, pub, _, err := runFixture(fx)
			if err != nil || pub.Creates != 1 || !strings.Contains(pub.LastCreate.Body, tc.diagnostic(failed.Failure)) || strings.Count(pub.LastCreate.Body, "Muse · muse-spark unavailable") != 1 {
				t.Fatalf("retained rendering did not publish unchanged: err=%v body=%s", err, pub.LastCreate.Body)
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
// so a Publish task that guessed defaults would fail.
func TestEarlyFailedReviewerIsNamedByConfiguredSelection(t *testing.T) {
	configured := reviewsettings.Selection{Model: "gemini-3.8-pro-high", Reasoning: "high"}
	if reviewsettings.DefaultReviewer(reviewer.Antigravity).Selection == configured {
		t.Fatal("configured selection must differ from the provider default")
	}
	codex := reviewsettings.DefaultReviewer(reviewer.Codex)
	for _, tc := range []struct {
		name       string
		reviewerID string
		settings   func(*reviewsettings.Settings)
		line       string
		model      string
		reasoning  string
	}{
		{"configured provider row", "", func(s *reviewsettings.Settings) {
			s.Instances[providerIndex(reviewer.Antigravity)].Reviewer = reviewsettings.Reviewer{Enabled: true, Selection: configured}
		}, "Antigravity · gemini-3.8-pro-high · high reasoning unavailable: could not finish because of a MAR setup problem — ask the operator to check the details and logs for this run.", configured.Model, configured.Reasoning},
		{"configured labeled instance", "agy-fast", func(s *reviewsettings.Settings) {
			s.Instances = []reviewsettings.Instance{
				{ID: reviewer.Codex, Label: reviewer.Codex, Provider: reviewer.Codex, Reviewer: codex},
				{ID: "agy-fast", Label: "Fast", Provider: reviewer.Antigravity, Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: configured}},
			}
		}, "Antigravity · gemini-3.8-pro-high · Fast · high reasoning unavailable: could not finish because of a MAR setup problem — ask the operator to check the details and logs for this run.", configured.Model, configured.Reasoning},
		{"no configured selection", "", nil, "Antigravity · " + manifests.UnresolvedSelection + " unavailable: could not finish because of a MAR setup problem — ask the operator to check the details and logs for this run.", manifests.UnresolvedSelection, manifests.UnresolvedSelection},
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
			canonical, err := findings.Canonicalize([]byte(`{"overall_markdown":` + quote("1 of 2 reviewers completed. 1 finding consolidated into 1 comment (0 inline, 1 general).\n\n"+tc.line) + `,"event":"COMMENT","inline_comments":[]}`))
			if err != nil {
				t.Fatal(err)
			}
			fx.canonical = canonical.Canonical
			fx.norm.ConsolidatedOutput = &manifests.RetainedObject{Path: "normalized-output", SizeBytes: int64(len(fx.canonical)), SHA256: sumOf(fx.canonical)}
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
