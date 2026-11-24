package cloudstage

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// Normalize groups the verified extractions of exactly the requested branches
// and commits the published review. It never extracts: a successful native
// review without a recorded extraction fails the aggregate.
func Normalize(ctx context.Context, raw []byte, host Host) (outcome Outcome, retErr error) {
	defer func() { describeStage(ctx, "normalize", raw, &outcome, &retErr) }()
	host = host.defaults()
	req, err := DecodeNormalize(raw)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	fromStoredInput := req.StoredInput != nil
	ctx = telemetry.Local(ctx, "normalize", req.RunID)
	ctx = logctx.With(ctx, "normalization_attempt_id", req.NormalizationAttemptID)
	storePhase := telemetry.StartStage(ctx, "open_store")
	store, err := host.loadStore(ctx)
	storePhase(err)
	if err != nil {
		ctx = logctx.With(ctx, "operation", "open_store", slog.Attr{Key: "dependency_cause", Value: logctx.CauseOf(err).Attr().Value})
		return uncommittedNormalize(req.Agent, reviewer.LaunchFailed, "S3 store could not be opened")
	}
	logctx.Phase(ctx, "hydrate_grouping_input")
	hydratePhase := telemetry.StartStage(ctx, "hydrate_input")
	err = req.hydrate(ctx, store)
	hydratePhase(err)
	if err != nil {
		return uncommittedNormalize(req.Agent, reviewer.InvalidRequest, "stored normalization input could not be verified: "+safeDetail(err))
	}
	ctx = withRecoveryGeneration(ctx, req.Recovery, fromStoredInput)
	var cancel context.CancelFunc
	ctx, cancel = withStageTimeout(ctx, normalize.DefaultTimeout)
	defer cancel()
	prefix, _ := artifacts.NormalizationPrefix(req.RunID, req.NormalizationAttemptID)
	ctx, trace, err := func() (context.Context, *telemetry.Trace, error) {
		defer telemetry.MarkPart(ctx, "initialize_durable_timing")()
		return telemetry.With(ctx, store, req.Bucket, prefix+"/timing")
	}()
	if err != nil {
		out, failure := uncommittedNormalize(req.Agent, reviewer.LaunchFailed, reviewer.FailureMessage(err))
		out.DiagnosticsIncomplete = true
		return out, failure
	}
	defer finishStageTrace(ctx, &outcome, &retErr, trace)
	schemas, err := host.Schemas()
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed, Classification: string(reviewer.Classify(err))}, err
	}
	selected := make([]stage.ProviderAttemptIdentity, 0, len(req.Providers))
	for _, item := range req.Providers {
		selected = append(selected, stage.ProviderAttemptIdentity{Provider: item.Provider, AttemptID: item.ProviderAttemptID, ReviewerID: item.ReviewerID})
	}
	// Model settings are the run's frozen combination selection; the grouping
	// stage resolves them from the run manifest before the lazy runtime starts.
	n, workDir, cleanup, err := stageNormalizer(req.Fixture, "normalization", reviewer.EvidenceConfig{Store: store, Bucket: req.Bucket, Prefix: prefix + "/evidence", Provider: req.Agent, Operation: string(normalize.OpGroup), RunID: req.RunID, NormalizationAttemptID: req.NormalizationAttemptID})
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed, Classification: string(reviewer.Classify(err))}, err
	}
	defer cleanup()
	phase := telemetry.StartStage(ctx, "group_extractions")
	nativeCtx, stopWork := nativeWorkContext(ctx, !req.Fixture)
	defer stopWork()
	result := stage.ExecuteGrouping(ctx, stage.GroupingRequest{
		Agent:                  req.Agent,
		BeforeCommit:           reviewer.TerminateContainerNative,
		NativeWork:             nativeCtx,
		Store:                  store,
		Now:                    host.Now,
		Bucket:                 req.Bucket,
		RunID:                  req.RunID,
		NormalizationAttemptID: req.NormalizationAttemptID,
		Providers:              selected,
		Schemas:                schemas,
		Normalizer:             n,
		WorkDir:                workDir,
	})
	phase(result.Err)
	logEndedDeadline(ctx, slog.LevelError, "run_id", req.RunID, "normalization_attempt_id", req.NormalizationAttemptID)
	logNormalizationCompletion(ctx, req, result)
	if result.Skipped {
		return Outcome{Status: StatusNoop, Classification: string(reviewer.NativeFailed)}, nil
	}
	if !stage.ManifestCommittedNormalization(result) {
		agent := result.Manifest.Agent
		if agent == "" {
			// Verification or termination can fail before a manifest is returned.
			// Keep the scheduled stage identity until a frozen selection is known.
			agent = req.Agent
		}
		out := Outcome{Status: StatusFinalizerFailed, Classification: result.Manifest.Classification}
		if result.Err != nil {
			if out.Classification == "" {
				out.Classification = string(reviewer.Classify(result.Err))
			}
			return out, errors.Join(reviewerClass(agent, reviewer.Classification(out.Classification), "launch", stageDiagnostic(result.Err)), result.Err)
		}
		return out, reviewerClass(agent, stage.ClassificationArtifactTransfer, "manifest", "normalization manifest could not be uploaded")
	}
	out := Outcome{Status: StatusRecorded, Classification: result.Manifest.Classification}
	return withFailureDetail(out, result.Err), nil
}

// logNormalizationCompletion records the grouping result as one structured
// record, like review_completion and extraction_completion. A committed FAILED
// aggregate (for example a missing extraction or an upload failure outside the
// model call), an uncommitted attempt, and a run where no native reviewer
// succeeded are ERROR: each means the review as a whole failed.
func logNormalizationCompletion(ctx context.Context, req NormalizeRequest, result stage.NormalizationResult) {
	committed := stage.ManifestCommittedNormalization(result)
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
	slog.ErrorContext(ctx, "normalization_completion", "run_id", req.RunID, "normalization_attempt_id", req.NormalizationAttemptID,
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
// uncommitted grouping attempt.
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
	return "normalization manifest could not be committed"
}

// stageNormalizer returns the model boundary for one extraction or grouping
// task. Fixture tasks use the deterministic in-process normalizer over the
// same contracts; hosted tasks prepare the private native runtime lazily, so
// a zero-finding grouping never starts a model runtime.
func stageNormalizer(fixture bool, name string, evidence reviewer.EvidenceConfig) (normalize.Normalizer, string, func(), error) {
	if fixture {
		root, err := os.MkdirTemp("", "mar-fixture-")
		if err != nil {
			return nil, "", nil, reviewerClass(evidence.Provider, reviewer.LaunchFailed, "output", "private "+name+" directory could not be created")
		}
		return fixtureNormalizer{evidence: evidence}, filepath.Join(root, name), func() { _ = os.RemoveAll(root) }, nil
	}
	dir := filepath.Join(taskWorkRoot, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", nil, reviewerClass(evidence.Provider, reviewer.LaunchFailed, "output", "private "+name+" directory could not be created")
	}
	n := &hostedNormalizer{evidence: evidence}
	// The stage runs this after grouping or extraction has terminated its
	// native processes before committing.
	return n, dir, func() {
		if n.cfg != nil {
			releaseStageCredentials(context.Background(), n.evidence.Provider, *n.cfg)
		}
	}, nil
}

// hostedNormalizer runs each model call as the unprivileged native child with
// a private runtime and evidence prefix per call.
type hostedNormalizer struct {
	evidence reviewer.EvidenceConfig
	cfg      *reviewer.Config
}

func (h *hostedNormalizer) Normalize(ctx context.Context, req normalize.Request) error {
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
	return normalize.NewDispatch(cfg).Normalize(ctx, req)
}

// callID names one model call from its task work directory and sequence,
// for example extraction-call-01.
func callID(req normalize.Request) string {
	call := filepath.Dir(filepath.Dir(req.InputPath))
	return filepath.Base(filepath.Dir(call)) + "-" + filepath.Base(call)
}

// callEvidence scopes task evidence to one call and binds the call's model
// settings, which come from the run's frozen combination selection.
func callEvidence(e reviewer.EvidenceConfig, req normalize.Request) reviewer.EvidenceConfig {
	e.Prefix += "/" + callID(req)
	e.Operation = string(req.Operation)
	e.Model, e.Reasoning = req.Model, req.Reasoning
	e.Result = req.Evidence
	return e
}

func uncommittedNormalize(agent string, class reviewer.Classification, message string) (Outcome, error) {
	out := Outcome{Status: StatusFinalizerFailed, Classification: string(class)}
	return out, reviewerClass(agent, class, "launch", message)
}
