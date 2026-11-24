package logctx

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/credential"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

const PhaseMessage = "work_phase"
const PublishPhaseMessage = "publish_phase"

// Phase records entry into a consequential operation before work can block.
// operation is a fixed label. Attributes are validated correlation fields.
func Phase(ctx context.Context, operation string, attrs ...any) {
	MarkPhase(ctx, operation)
	slog.InfoContext(ctx, PhaseMessage, append([]any{"operation", operation}, attrs...)...)
}

// MarkPhase updates the sampler where an existing record covers entry.
func MarkPhase(ctx context.Context, operation string) {
	if progress := stageprogress.From(ctx); progress != nil {
		progress.Phase.Store(&operation)
	}
}

var executionARN = regexp.MustCompile("^arn:aws(?:-[a-z0-9-]+)?:states:[a-z0-9-]+:[0-9]{12}:execution:[a-zA-Z0-9_-]{1,80}:[a-zA-Z0-9_-]{1,80}$")
var workID = regexp.MustCompile("^[a-z0-9]{16}$")

func ExecutionARN(value string) string {
	if executionARN.MatchString(value) && !credential.Contains([]byte(value)) {
		return value
	}
	return ""
}

// ExecutionFor derives the execution ARN for an idempotent named launch.
func ExecutionFor(machine, name string) string {
	prefix := strings.Replace(machine, ":stateMachine:", ":execution:", 1)
	if prefix == machine {
		return ""
	}
	return ExecutionARN(prefix + ":" + name)
}

// ReviewExecution binds run and generation for review executions whose name
// carries the canonical run identity. Other workflows carry only the ARN.
func ReviewExecution(ctx context.Context, arn string) context.Context {
	arn = ExecutionARN(arn)
	if arn == "" {
		return ctx
	}
	ctx = With(ctx, "execution_arn", arn)
	name := arn[strings.LastIndexByte(arn, ':')+1:]
	if workID.MatchString(name) && Token(name) != "" {
		return With(ctx, RunID, name, Generation, int64(0))
	}
	if parts := strings.Split(name, "-"); len(parts) == 3 && parts[0] == "resume" && workID.MatchString(parts[1]) && Token(parts[1]) != "" {
		gen, err := strconv.ParseInt(parts[2], 10, 64)
		if err == nil && gen > 0 && strconv.FormatInt(gen, 10) == parts[2] {
			return With(ctx, RunID, parts[1], Generation, gen)
		}
	}
	if hash, ok := strings.CutPrefix(name, "github-"); ok && legacyDeliveryHash.MatchString(hash) {
		return With(ctx, RunID, hash[:16], Generation, int64(0))
	}
	return ctx
}

var legacyDeliveryHash = regexp.MustCompile("^[0-9a-f]{64}$")

// IsReviewWorkflow recognizes the installed review workflow families when
// a shared observer receives events from review and from non-review tasks.
func IsReviewWorkflow(arn string) bool {
	if arn = ExecutionARN(arn); arn == "" {
		return false
	}
	parts := strings.Split(arn, ":")
	machine := parts[6]
	return strings.Contains(machine, "ReviewMachine") ||
		strings.Contains(machine, "FixtureMachine") ||
		strings.Contains(machine, "ResumeCanaryMachine")
}

// lambdaIdentity projects only identifier fields from the invocation envelope.
// This is log correlation; handlers still enforce their own trust boundaries.
func lambdaIdentity(ctx context.Context, raw []byte) context.Context {
	type branch struct {
		Provider string `json:"provider"`
		Reviewer string `json:"reviewer_id"`
		Attempt  string `json:"provider_attempt_id"`
	}
	type identity struct {
		branch
		Normalization   branch          `json:"extraction"`
		ProviderBranch  branch          `json:"provider_branch"`
		LaunchAttempt   json.RawMessage `json:"launch_attempt"`
		LegacyExecution string          `json:"execution"`
		Operation       string          `json:"operation"`
		Step            string          `json:"step"`
		RawPath         string          `json:"rawPath"`

		ConsolidationAttempt string          `json:"normalization_attempt_id"`
		Execution            string          `json:"execution_arn"`
		Task                 string          `json:"task_arn"`
		Run                  string          `json:"run_id"`
		Request              json.RawMessage `json:"request"`
		ResourceRequest      string          `json:"RequestId"`
		Source               string          `json:"source"`
		EventID              string          `json:"id"`
		Detail               struct {
			Execution string `json:"executionArn"`
			Task      string `json:"taskArn"`
			Group     string `json:"group"`
		} `json:"detail"`
		RequestContext struct {
			ID string `json:"requestId"`
		} `json:"requestContext"`
		Headers map[string]string `json:"headers"`
		Records []struct {
			ID   string `json:"messageId"`
			Body string `json:"body"`
		} `json:"Records"`
	}
	var in identity
	if !decodeIdentity(raw, &in) {
		return ctx
	}
	statusEnvelope := false
	if len(in.Records) == 1 {
		var queued struct {
			Event identity `json:"event"`
		}
		id := RequestID(in.Records[0].ID)
		if decodeIdentity([]byte(in.Records[0].Body), &queued) && queued.Event.Execution != "" {
			in = queued.Event
			statusEnvelope = true
		} else {
			var event identity
			if decodeIdentity([]byte(in.Records[0].Body), &event) {
				in = event
			}
		}
		ctx = With(ctx, "message_id", id)
	}
	if len(in.Request) != 0 {
		var nested identity
		var encoded string
		if json.Unmarshal(in.Request, &encoded) == nil && decodeIdentity([]byte(encoded), &nested) && nested.Run != "" {
			in.Run = nested.Run
		}
	}
	execution := ExecutionARN(in.Execution)
	if execution == "" {
		execution = ExecutionARN(in.LegacyExecution)
	}
	if execution == "" {
		execution = ExecutionARN(in.Detail.Execution)
	}
	if execution == "" {
		execution = ExecutionARN(in.Detail.Group)
	}
	task := LogTaskARN(in.Task)
	if task == "" {
		task = LogTaskARN(in.Detail.Task)
	}
	ctx = With(ctx, "execution_arn", execution)
	if statusEnvelope || in.Run != "" || IsReviewWorkflow(execution) {
		ctx = ReviewExecution(ctx, execution)
	}
	ctx = With(ctx, TaskARN, task, HTTPRequestID, RequestID(in.RequestContext.ID),
		"cloudformation_request_id", RequestID(in.ResourceRequest))
	if in.Source == "aws.ecs" || in.Source == "aws.states" || in.Source == "aws.events" || in.Source == "aws.rds" || in.Source == "aws.cloudformation" || in.Source == "aws.backup" {
		ctx = With(ctx, "event_id", RequestID(in.EventID))
	}
	if workID.MatchString(in.Run) && Token(in.Run) != "" {
		ctx = With(ctx, RunID, in.Run)
	}
	if workID.MatchString(in.ConsolidationAttempt) {
		ctx = With(ctx, ConsolidationAttemptID, in.ConsolidationAttempt)
	}
	b := in.branch
	if in.Normalization.Provider != "" {
		b = in.Normalization
	} else if in.ProviderBranch.Provider != "" {
		b = in.ProviderBranch
	}
	switch b.Provider {
	case "codex", "claude", "grok", "muse", "antigravity":
		ctx = With(ctx, Provider, b.Provider)
		if refreshID.MatchString(in.EventID) && in.Source == "" {
			ctx = With(ctx, "refresh_id", in.EventID)
		} else if b.Reviewer == "" {
			b.Reviewer = b.Provider
		}
		if Token(b.Reviewer) != "" && reviewerID.MatchString(b.Reviewer) {
			ctx = With(ctx, ReviewerID, b.Reviewer)
		}
		if workID.MatchString(b.Attempt) {
			ctx = With(ctx, ProviderAttemptID, b.Attempt)
		}
	}
	// A raw value, so a mistyped field cannot decode as attempt zero.
	var launch *int
	if json.Unmarshal(in.LaunchAttempt, &launch) == nil && launch != nil && *launch >= 0 && *launch <= 3 {
		ctx = With(ctx, LaunchAttempt, *launch)
	}
	if in.Step != "" {
		switch in.Step {
		case "prepare", "prepared", "images", "pause", "backup", "apply", "check", "resume", "fail", "wait":
			ctx = With(ctx, "step", in.Step, "update_operation_id", Token(in.Operation))
		}
	} else {
		switch in.Operation {
		case "catalog_refresh", "lifecycle_replay", "lifecycle_metadata":
			ctx = With(ctx, "mode", in.Operation)
		}
	}
	if in.RawPath != "" {
		ctx = With(ctx, "route", HTTPRoute(in.RawPath))
	}
	for k, v := range in.Headers {
		if strings.EqualFold(k, "X-GitHub-Delivery") {
			if id := Token(v); deliveryID.MatchString(id) {
				ctx = With(ctx, "delivery_id", id)
			} else {
				hash := sha256.Sum256([]byte(v))
				ctx = With(ctx, "delivery_sha256", hex.EncodeToString(hash[:]))
			}
			break
		}
	}
	return ctx
}

// decodeIdentity keeps the fields that decoded when another field of the
// projection has an unexpected JSON type. Every kept field is still screened.
func decodeIdentity(raw []byte, v any) bool {
	err := json.Unmarshal(raw, v)
	var typeErr *json.UnmarshalTypeError
	return err == nil || errors.As(err, &typeErr)
}

var cloudFormationARN = regexp.MustCompile(`^arn:aws[a-z-]*:cloudformation:[a-z0-9-]+:[0-9]{12}:(?:stack|changeSet)/[A-Za-z][A-Za-z0-9-]{0,127}/[A-Za-z0-9-]{1,64}$`)

// CloudFormationID admits a stack or change-set ARN, which can exceed Token's
// length, or else a Token-shaped stack or change-set name.
func CloudFormationID(value string) string {
	if cloudFormationARN.MatchString(value) && !credential.Contains([]byte(value)) {
		return value
	}
	return Token(value)
}

// HTTPRoute projects a fixed route category without exposing URL segments.
func HTTPRoute(path string) string {
	switch {
	case path == "/":
		return "workspace"
	case path == "/health":
		return "health"
	case path == "/setup" || strings.HasPrefix(path, "/setup/"):
		return "setup"
	case strings.HasPrefix(path, "/github/"):
		return "github_onboarding"
	case strings.HasPrefix(path, "/auth/"):
		return "sign_in"
	default:
		return "other"
	}
}

var reviewerID = regexp.MustCompile("^[a-z][a-z0-9_-]{0,63}$")
var refreshID = regexp.MustCompile("^[0-9a-f]{32}$")
var deliveryID = regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$")

var requestID = regexp.MustCompile("^[A-Za-z0-9_-]{1,128}={0,2}$")

// RequestID accepts identifiers and optional base64 padding, with no URL characters.
func RequestID(value string) string {
	if requestID.MatchString(value) && !credential.Contains([]byte(value)) {
		return value
	}
	return ""
}
