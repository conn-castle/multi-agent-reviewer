package cloudstage

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// Consolidate groups verified Normalize results from the requested branches
// and commits the review that Publish consumes. Every successful native
// review needs a verified Normalize result.
func Consolidate(ctx context.Context, raw []byte, host Host) (outcome Outcome, retErr error) {
	defer func() { describeStage(ctx, "normalize", raw, &outcome, &retErr) }()
	host = host.defaults()
	req, err := DecodeConsolidate(raw)
	if err != nil {
		return Outcome{Status: StatusStageFailed}, err
	}
	fromStoredInput := req.StoredInput != nil
	ctx = telemetry.Local(ctx, "consolidate", req.RunID)
	telemetry.RecordMeasurements(ctx)
	ctx = logctx.With(ctx, "normalization_attempt_id", req.ConsolidationAttemptID)
	storePhase := telemetry.StartStage(ctx, "open_store")
	store, err := host.loadStore(ctx)
	storePhase(err)
	if err != nil {
		ctx = logctx.With(ctx, "operation", "open_store", slog.Attr{Key: "dependency_cause", Value: logctx.CauseOf(err).Attr().Value})
		return uncommittedConsolidate(req.Agent, reviewer.LaunchFailed, "S3 store could not be opened")
	}
	logctx.Phase(ctx, "hydrate_consolidate_input")
	hydratePhase := telemetry.StartStage(ctx, "hydrate_input")
	err = req.hydrate(ctx, store)
	hydratePhase(err)
	if err != nil {
		return uncommittedConsolidate(req.Agent, reviewer.InvalidRequest, "stored consolidation input could not be verified: "+safeDetail(err))
	}
	ctx = withRecoveryGeneration(ctx, req.Recovery, fromStoredInput)
	var cancel context.CancelFunc
	ctx, cancel = withStageTimeout(ctx, findings.DefaultTimeout)
	defer cancel()
	path := manifests.ConsolidateResultPath(req.ConsolidationAttemptID)
	prefix, err := artifacts.RunKey(req.RunID, reviewer.StepCapturePath(path))
	if err != nil {
		return uncommittedConsolidate(req.Agent, reviewer.InvalidRequest, "invalid Consolidate identity")
	}
	telemetry.RecordTaskMetadata(ctx)
	capture, err := findingsStepCapture(ctx, path)
	if err != nil {
		return Outcome{Status: StatusStageFailed}, err
	}
	schemas, err := host.Schemas()
	if err != nil {
		return Outcome{Status: StatusStageFailed, Classification: string(reviewer.Classify(err))}, err
	}
	selected := make([]stage.ProviderAttemptIdentity, 0, len(req.Providers))
	for _, item := range req.Providers {
		selected = append(selected, stage.ProviderAttemptIdentity{Provider: item.Provider, AttemptID: item.ProviderAttemptID, ReviewerID: item.ReviewerID})
	}
	// Model settings are the run's frozen consolidation selection; the consolidation
	// stage resolves them from the run manifest before the lazy runtime starts.
	n, workDir, cleanup, err := stageFindingsAgent(req.Fixture, "consolidate", reviewer.EvidenceConfig{Sealed: &reviewer.SealedCaptureConfig{Step: capture}, Store: store, Bucket: req.Bucket, Prefix: prefix, Provider: req.Agent, Operation: string(findings.OpConsolidate), RunID: req.RunID, ConsolidationAttemptID: req.ConsolidationAttemptID})
	if err != nil {
		return Outcome{Status: StatusStageFailed, Classification: string(reviewer.Classify(err))}, err
	}
	defer cleanup()
	finish := telemetry.MarkPart(ctx, "consolidate_findings")
	defer finish()
	nativeCtx, stopWork := nativeWorkContext(ctx, !req.Fixture)
	defer stopWork()
	result := stage.ExecuteConsolidate(ctx, stage.ConsolidateRequest{
		Agent:                  req.Agent,
		BeforeCommit:           reviewer.TerminateContainerNative,
		NativeWork:             nativeCtx,
		Store:                  store,
		Now:                    host.Now,
		Bucket:                 req.Bucket,
		RunID:                  req.RunID,
		ConsolidationAttemptID: req.ConsolidationAttemptID,
		Providers:              selected,
		Schemas:                schemas,
		FindingsAgent:          n,
		Capture:                capture,
		WorkDir:                workDir,
	})
	logEndedDeadline(ctx, slog.LevelError, "run_id", req.RunID, "normalization_attempt_id", req.ConsolidationAttemptID)
	logConsolidationCompletion(ctx, req, result)
	if result.Skipped {
		return Outcome{Status: StatusNoop, Classification: string(reviewer.NativeFailed)}, nil
	}
	if !stage.ManifestCommittedConsolidation(result) {
		agent := result.Manifest.Agent
		if agent == "" {
			// Verification or termination can fail before a manifest is returned.
			// Keep the scheduled stage identity until a frozen selection is known.
			agent = req.Agent
		}
		out := Outcome{Status: StatusStageFailed, Classification: result.Manifest.Classification}
		if result.Err != nil {
			if out.Classification == "" {
				out.Classification = string(reviewer.Classify(result.Err))
			}
			return out, errors.Join(reviewerClass(agent, reviewer.Classification(out.Classification), "launch", stageDiagnostic(result.Err)), result.Err)
		}
		return out, reviewerClass(agent, stage.ClassificationArtifactTransfer, "manifest", "Consolidate result could not be uploaded")
	}
	out := Outcome{Status: StatusRecorded, Classification: result.Manifest.Classification}
	return withFailureDetail(out, result.Err), nil
}

// logNormalizationCompletion records the consolidation result as one structured
// record, like review_completion and normalize_completion. A committed FAILED
// aggregate (for example a missing normalization or an upload failure outside the
// model call), an uncommitted attempt, and a run where no native reviewer
// succeeded are ERROR: each means the review as a whole failed.
func logConsolidationCompletion(ctx context.Context, req ConsolidateRequest, result stage.ConsolidateResult) {
	committed := stage.ManifestCommittedConsolidation(result)
	outcome, classification := result.Manifest.Outcome, result.Manifest.Classification
	switch {
	case result.Skipped:
		outcome, classification = "skipped", string(reviewer.NativeFailed)
	case !committed && classification == "":
		classification = string(reviewer.Classify(result.Err))
	}
	if committed && outcome == "success" {
		return
	}
	detail := withFailureDetail(Outcome{}, result.Err)
	if result.Skipped {
		detail.Message = "no native reviewer completed successfully"
	}
	slog.ErrorContext(ctx, "consolidate_completion", "run_id", req.RunID, "normalization_attempt_id", req.ConsolidationAttemptID,
		"committed", committed, "outcome", outcome, "classification", classification, "phase", detail.Phase, "diagnostic", detail.Message,
		"provider_count", len(req.Providers), "warning_count", len(result.Warnings))
}

// safeDetail is the allowlisted service diagnosis when err carries one, else
// the MAR-authored message; never arbitrary error text.
func safeDetail(err error) string {
	if message, ok := artifacts.ServiceMessage(err); ok {
		return message
	}
	return reviewer.FailureMessage(err)
}

// stageDiagnostic keeps a secret-safe, actionable diagnosis for an
// uncommitted consolidation attempt.
func stageDiagnostic(err error) string {
	if message, ok := artifacts.ServiceMessage(err); ok {
		return message
	}
	for _, diagnosis := range []string{
		"provider completion manifest is missing",
		"provider completion manifest is corrupt",
		"provider launch evidence could not be verified",
		"provider launch evidence linkage is invalid",
	} {
		if strings.Contains(err.Error(), diagnosis) {
			return diagnosis
		}
	}
	var classified *reviewer.Error
	if errors.As(err, &classified) && classified.Message != "" {
		return classified.Message
	}
	return "Consolidate result could not be committed"
}

// stageFindingsAgent returns the model boundary for one normalization or consolidation
// task. Fixture tasks use the deterministic in-process findings agent over the
// same contracts; hosted tasks prepare the private native runtime lazily, so
// a zero-finding consolidation never starts a model runtime.
func stageFindingsAgent(fixture bool, name string, evidence reviewer.EvidenceConfig) (findings.Agent, string, func(), error) {
	if fixture {
		root, err := os.MkdirTemp("", "mar-fixture-")
		if err != nil {
			return nil, "", nil, reviewerClass(evidence.Provider, reviewer.LaunchFailed, "output", "private "+name+" directory could not be created")
		}
		return fixtureFindingsAgent{evidence: evidence}, filepath.Join(root, name), func() { _ = os.RemoveAll(root) }, nil
	}
	dir := filepath.Join(taskWorkRoot, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", nil, reviewerClass(evidence.Provider, reviewer.LaunchFailed, "output", "private "+name+" directory could not be created")
	}
	n := &hostedFindingsAgent{evidence: evidence}
	// The stage runs this after consolidation or normalization has terminated its
	// native processes before committing.
	return n, dir, func() {
		if n.cfg != nil {
			releaseStageCredentials(context.Background(), n.evidence.Provider, *n.cfg)
		}
	}, nil
}

// hostedFindingsAgent runs each model call as the unprivileged native child with
// a private runtime per call and step-owned output capture.
type hostedFindingsAgent struct {
	evidence reviewer.EvidenceConfig
	cfg      *reviewer.Config
}

func (h *hostedFindingsAgent) Run(ctx context.Context, req findings.Request) error {
	agent := req.Agent
	if scheduled := os.Getenv("MAR_STAGE_AGENT"); scheduled != "" && scheduled != agent {
		return reviewerClass(agent, reviewer.InvalidRequest, "selection", "stage runtime agent differs from frozen run settings")
	}
	if h.cfg == nil {
		if err := PrepareNativeRuntime(); err != nil {
			return err
		}
		cfg, err := StageReviewerConfig(agent)
		if err != nil {
			return err
		}
		h.evidence.Provider = agent
		if err := cfg.ConfigureEvidence(h.evidence); err != nil {
			return err
		}
		h.cfg = &cfg
	}
	if h.evidence.Provider != agent {
		return reviewerClass(agent, reviewer.InvalidRequest, "runtime", "stage changed its selected agent within one invocation")
	}
	inputDir := filepath.Dir(req.InputPath)
	schemaDir := filepath.Dir(req.SchemaPath)
	outputDir := filepath.Dir(req.OutputPath)
	if err := HandOffReadableTree(inputDir); err != nil {
		return err
	}
	if err := HandOffReadableTree(schemaDir); err != nil {
		return err
	}
	if err := HandOffSearchPath(inputDir, taskWorkRoot); err != nil {
		return err
	}
	if err := HandOffSearchPath(schemaDir, taskWorkRoot); err != nil {
		return err
	}
	if err := HandOffSearchPath(outputDir, taskWorkRoot); err != nil {
		return err
	}
	cfg := *h.cfg
	cfg.Runtime = filepath.Join(RuntimeRoot, callID(req))
	if err := prepareNativeRuntime(cfg.Runtime, "/tmp", NativeUID, NativeGID); err != nil {
		return err
	}
	if cfg.Evidence != nil {
		e := callEvidence(*cfg.Evidence, req)
		cfg.Evidence = &e
	}
	return findings.NewDispatch(cfg).Run(ctx, req)
}

// callID names one model call from its task work directory and sequence,
// for example extraction-call-01.
func callID(req findings.Request) string {
	call := filepath.Dir(filepath.Dir(req.InputPath))
	return filepath.Base(filepath.Dir(call)) + "-" + filepath.Base(call)
}

// callEvidence labels each call in the step capture and binds its model
// settings, which come from the run's frozen consolidation selection.
func callEvidence(e reviewer.EvidenceConfig, req findings.Request) reviewer.EvidenceConfig {
	cfg := *e.Sealed
	cfg.Call = req.Sequence
	e.Sealed = &cfg
	e.Provider, e.Operation = req.Agent, string(req.Operation)
	e.Model, e.Reasoning = req.Model, req.Reasoning
	e.Result = req.Evidence
	return e
}

func findingsStepCapture(ctx context.Context, path string) (*reviewer.StepCapture, error) {
	id := agentoutput.Invocation{ECS: telemetry.MeasurementTaskARN(ctx)}
	if id.ECS == "" {
		var err error
		id.Local, err = artifacts.NewID()
		if err != nil {
			return nil, reviewerClass("", reviewer.LaunchFailed, "evidence", "capture invocation identity could not be created")
		}
	}
	return &reviewer.StepCapture{Identity: id, Path: path}, nil
}

func uncommittedConsolidate(agent string, class reviewer.Classification, message string) (Outcome, error) {
	out := Outcome{Status: StatusStageFailed, Classification: string(class)}
	return out, reviewerClass(agent, class, "launch", message)
}
