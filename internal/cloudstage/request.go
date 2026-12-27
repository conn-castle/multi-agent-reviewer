package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

const (
	RequestEnv        = "MAR_CLOUD_REQUEST"
	maxRequestBytes   = 32 << 10
	AuthHandoffPrefix = "/multi-agent-reviewer/auth-handoff"
)

type RecoveryReference struct {
	RequestedBy   int64                         `json:"requested_by"`
	Generation    int64                         `json:"generation"`
	OriginalInput manifests.FixedObjectIdentity `json:"original_input"`
	PreviousInput manifests.ObjectIdentity      `json:"previous_input"`
}

type ProviderWork struct {
	ReuseNative       bool   `json:"reuse_native,omitempty"`
	ReviewerID        string `json:"reviewer_id,omitempty"`
	Provider          string `json:"provider"`
	ProviderAttemptID string `json:"provider_attempt_id"`
	ProductOutcome    string `json:"product_outcome,omitempty"`
}

type PrepareRequest struct {
	LifecycleEpoch         int64                          `json:"lifecycle_epoch,omitempty"`
	StageAgents            *StageAgents                   `json:"stage_agents,omitempty"`
	StoredInputPath        string                         `json:"stored_input_path,omitempty"`
	Recovery               *RecoveryReference             `json:"recovery,omitempty"`
	Deployment             *manifests.FixedObjectIdentity `json:"deployment,omitempty"`
	Admission              *manifests.FixedObjectIdentity `json:"admission,omitempty"`
	StoredInput            *manifests.FixedObjectIdentity `json:"stored_input,omitempty"`
	Automatic              bool                           `json:"automatic"`
	Settings               *reviewsettings.Snapshot       `json:"settings,omitempty"`
	RunID                  string                         `json:"run_id"`
	Repository             string                         `json:"repository"`
	PullNumber             int                            `json:"pull_number"`
	Bucket                 string                         `json:"bucket"`
	ConsolidationAttemptID string                         `json:"normalization_attempt_id"`
	Providers              []ProviderWork                 `json:"providers"`
}

type ReviewRequest struct {
	ReviewerID        string `json:"reviewer_id,omitempty"`
	RunID             string `json:"run_id"`
	Repository        string `json:"repository,omitempty"`
	PullNumber        int    `json:"pull_number,omitempty"`
	Bucket            string `json:"bucket"`
	Provider          string `json:"provider"`
	ProviderAttemptID string `json:"provider_attempt_id"`
	ProductOutcome    string `json:"product_outcome,omitempty"`
	Fixture           bool   `json:"fixture,omitempty"`
}

// NormalizeRequest identifies one branch's Normalize task. It carries identities
// only: the source, model and reasoning come from committed run artifacts.
type NormalizeRequest struct {
	Agent                  string `json:"agent,omitempty"`
	ProductOutcome         string `json:"product_outcome,omitempty"`
	RunID                  string `json:"run_id"`
	Bucket                 string `json:"bucket"`
	ReviewerID             string `json:"reviewer_id,omitempty"`
	Provider               string `json:"provider"`
	ProviderAttemptID      string `json:"provider_attempt_id"`
	ConsolidationAttemptID string `json:"normalization_attempt_id"`
	Fixture                bool   `json:"fixture,omitempty"`
}

type ConsolidateRequest struct {
	Agent                  string                         `json:"agent,omitempty"`
	StoredInputPath        string                         `json:"stored_input_path,omitempty"`
	Recovery               *RecoveryReference             `json:"recovery,omitempty"`
	StoredInput            *manifests.FixedObjectIdentity `json:"stored_input,omitempty"`
	RunID                  string                         `json:"run_id"`
	Repository             string                         `json:"repository,omitempty"`
	PullNumber             int                            `json:"pull_number,omitempty"`
	Bucket                 string                         `json:"bucket"`
	ConsolidationAttemptID string                         `json:"normalization_attempt_id"`
	Providers              []ProviderWork                 `json:"providers"`
	Fixture                bool                           `json:"fixture,omitempty"`
	SkipGitHub             bool                           `json:"skip_github,omitempty"`
}

type PublishRequest struct {
	RedriveCount           int32                          `json:"redrive_count,omitempty"`
	StoredInputPath        string                         `json:"stored_input_path,omitempty"`
	Recovery               *RecoveryReference             `json:"recovery,omitempty"`
	StoredInput            *manifests.FixedObjectIdentity `json:"stored_input,omitempty"`
	RunID                  string                         `json:"run_id"`
	Repository             string                         `json:"repository,omitempty"`
	PullNumber             int                            `json:"pull_number,omitempty"`
	Bucket                 string                         `json:"bucket"`
	ConsolidationAttemptID string                         `json:"normalization_attempt_id"`
	Providers              []ProviderWork                 `json:"providers"`
	Fixture                bool                           `json:"fixture,omitempty"`
	SkipGitHub             bool                           `json:"skip_github,omitempty"`
}

type AuthRequest struct {
	Operation           string `json:"operation,omitempty"`
	Provider            string `json:"provider"`
	AttemptID           string `json:"attempt_id"`
	HandoffID           string `json:"handoff_id"`
	CheckpointParameter string `json:"checkpoint_parameter"`
	ResponseParameter   string `json:"response_parameter,omitempty"`
	ResultParameter     string `json:"result_parameter,omitempty"`
}

type Outcome struct {
	RunID                 string `json:"run_id,omitempty"`
	Stage                 string `json:"stage,omitempty"`
	CommittedStatus       string `json:"committed_status,omitempty"`
	DiagnosticsIncomplete bool   `json:"diagnostics_incomplete,omitempty"`
	Publication           string `json:"publication,omitempty"`
	History               string `json:"history,omitempty"`
	Status                string `json:"status"`
	Classification        string `json:"classification,omitempty"`
	Provider              string `json:"provider,omitempty"`
	Phase                 string `json:"phase,omitempty"`
	Message               string `json:"message,omitempty"`
	ExitCode              *int   `json:"exit_code,omitempty"`
	Signal                string `json:"signal,omitempty"`
}

// withFailureDetail retains only the adapter's secret-safe diagnosis, never
// native streams or arbitrary underlying error strings. A MAR-authored failure
// (internal/failure) keeps its fixed message; deadline and cancellation have
// fixed messages; other errors are reported with one generic message and identified
// in stage_failure by their error types. A phase
// the stage already recorded is kept unless a classified error names its own.
func withFailureDetail(out Outcome, err error) Outcome {
	if err == nil {
		return out
	}
	var classified *reviewer.Error
	if errors.As(err, &classified) {
		out.Phase, out.Message = phaseOr(classified.Phase, out.Phase), classified.Message
		out.ExitCode, out.Signal = classified.ExitCode, classified.Signal
		return out
	}
	var publisher *publish.Error
	if errors.As(err, &publisher) {
		// The full credential-screened Publish task text keeps the authored cause
		// (for example a SQLSTATE or GitHub request detail) with its reason.
		out.Phase, out.Message = phaseOr(publisher.Phase, out.Phase), reviewer.FailureMessage(publisher)
		return out
	}
	if message, ok := artifacts.ServiceMessage(err); ok {
		out.Message = message
		return out
	}
	var githubFailure *githubcli.RequestError
	if errors.As(err, &githubFailure) {
		// A MAR-authored wrapper can say what preparation was trying to do;
		// its text already contains the screened GitHub diagnosis.
		if authored := failure.Message(err); authored != "" {
			out.Message = reviewer.FailureMessage(err)
		} else {
			out.Message = githubFailure.Error()
		}
		return out
	}
	var authored reviewer.AuthoredFailure
	if errors.As(err, &authored) {
		out.Message = reviewer.FailureMessage(err)
		return out
	}
	if errors.Is(err, context.DeadlineExceeded) {
		out.Message = "this step ran out of time"
		return out
	}
	if errors.Is(err, context.Canceled) {
		out.Message = "task cancelled"
		return out
	}
	out.Message = "this step failed; check the MAR logs for details"
	return out
}

func phaseOr(named, recorded string) string {
	if named != "" {
		return named
	}
	return recorded
}

const (
	StatusRecorded = "recorded"
	// Stage failures use the workflow's wire value.
	StatusStageFailed = "finalizer_failed"
	StatusNoop        = "noop"
)

func LoadRequest(raw []byte, dest any) error {
	if int64(len(raw)) > maxRequestBytes {
		return failure.New("cloud request exceeds size limit")
	}
	if err := manifests.DecodeJSON(raw, dest); err != nil {
		return failure.New("cloud request is invalid")
	}
	return nil
}

func RequestFromEnv() ([]byte, error) {
	raw := strings.TrimSpace(os.Getenv(RequestEnv))
	if raw == "" {
		return nil, failure.New("cloud request is missing")
	}
	return []byte(raw), nil
}

func DecodePrepare(raw []byte) (PrepareRequest, error) {
	var req PrepareRequest
	if err := LoadRequest(raw, &req); err != nil {
		return PrepareRequest{}, err
	}
	if err := validatePrepare(req); err != nil {
		return PrepareRequest{}, err
	}
	return req, nil
}

func DecodeReview(raw []byte) (ReviewRequest, error) {
	var req ReviewRequest
	if err := LoadRequest(raw, &req); err != nil {
		return ReviewRequest{}, err
	}
	if err := validateReview(req); err != nil {
		return ReviewRequest{}, err
	}
	return req, nil
}

func DecodeNormalize(raw []byte) (NormalizeRequest, error) {
	var req NormalizeRequest
	if err := LoadRequest(raw, &req); err != nil {
		return NormalizeRequest{}, err
	}
	if err := validateNormalize(req); err != nil {
		return NormalizeRequest{}, err
	}
	return req, nil
}

func DecodeConsolidate(raw []byte) (ConsolidateRequest, error) {
	var req ConsolidateRequest
	if err := LoadRequest(raw, &req); err != nil {
		return ConsolidateRequest{}, err
	}
	if err := validateConsolidate(req); err != nil {
		return ConsolidateRequest{}, err
	}
	return req, nil
}

func DecodePublish(raw []byte) (PublishRequest, error) {
	var req PublishRequest
	if err := LoadRequest(raw, &req); err != nil {
		return PublishRequest{}, err
	}
	if err := validatePublish(req); err != nil {
		return PublishRequest{}, err
	}
	return req, nil
}

func DecodeAuth(raw []byte) (AuthRequest, error) {
	var req AuthRequest
	if err := LoadRequest(raw, &req); err != nil {
		return AuthRequest{}, err
	}
	if err := validateAuth(req); err != nil {
		return AuthRequest{}, err
	}
	return req, nil
}

func validatePrepare(req PrepareRequest) error {
	if req.StageAgents != nil {
		if err := req.StageAgents.Validate(); err != nil {
			return err
		}
	}
	if req.Deployment != nil {
		if _, err := deployment.Key(*req.Deployment); err != nil {
			return err
		}
	}
	if req.StoredInput != nil {
		return validateStoredRequest(req.RunID, req.Bucket, req.StoredInput, len(req.Providers) == 0 && req.Settings == nil)
	}
	if req.Settings != nil {
		if err := req.Settings.Validate(); err != nil {
			return err
		}
	}
	if !artifacts.ValidID(req.RunID) {
		return failure.New("run id is invalid")
	}
	if !artifacts.ValidID(req.ConsolidationAttemptID) {
		return failure.New("attempt identity is invalid")
	}
	if _, _, err := prepare.ParseRepository(req.Repository); err != nil {
		return err
	}
	if req.PullNumber < 1 {
		return failure.New("pull request number is invalid")
	}
	if !artifacts.ValidBucket(req.Bucket) {
		return failure.New("S3 bucket name is invalid")
	}
	if err := validateProviderWork(req.Providers); err != nil {
		return err
	}
	if req.Settings == nil {
		return nil
	}
	for _, p := range req.Providers {
		item, ok := req.Settings.Settings.FindInstance(p.ReviewerKey())
		if !ok || item.Provider != p.Provider || !item.Enabled {
			return failure.New(fmt.Sprintf("selected reviewer %s is disabled", p.Provider))
		}
	}
	return nil
}

func validateReview(req ReviewRequest) error {
	if !reviewsettings.ValidInstanceID(req.ReviewerKey()) {
		return failure.New("reviewer instance identity is invalid")
	}
	if !artifacts.ValidID(req.RunID) || !artifacts.ValidID(req.ProviderAttemptID) {
		return failure.New("attempt identity is invalid")
	}
	if !artifacts.ValidBucket(req.Bucket) {
		return failure.New("S3 bucket name is invalid")
	}
	if _, err := reviewer.SelectIDs([]string{req.Provider}); err != nil {
		return err
	}
	if err := validProductOutcome(req.ProductOutcome); err != nil {
		return err
	}
	return requireFixtureMode(req.Fixture, false, req.ProductOutcome)
}

func validateNormalize(req NormalizeRequest) error {
	if err := validProductOutcome(req.ProductOutcome); err != nil {
		return err
	}
	if err := requireFixtureMode(req.Fixture, false, req.ProductOutcome); err != nil {
		return err
	}
	if !artifacts.ValidBucket(req.Bucket) {
		return failure.New("S3 bucket name is invalid")
	}
	if !reviewsettings.ValidInstanceID(req.Identity().ReviewerKey()) || !reviewsettings.Known(req.Provider) {
		return failure.New("reviewer instance identity is invalid")
	}
	return req.Identity().Validate()
}

func (r NormalizeRequest) Identity() stage.NormalizationIdentity {
	return stage.NormalizationIdentity{RunID: r.RunID, ReviewerID: r.ReviewerID, Provider: r.Provider, ProviderAttemptID: r.ProviderAttemptID, ConsolidationAttemptID: r.ConsolidationAttemptID}
}

func validateConsolidate(req ConsolidateRequest) error {
	if req.StoredInput != nil {
		return validateStoredRequest(req.RunID, req.Bucket, req.StoredInput, len(req.Providers) == 0)
	}
	if !artifacts.ValidID(req.RunID) || !artifacts.ValidID(req.ConsolidationAttemptID) {
		return failure.New("attempt identity is invalid")
	}
	if !artifacts.ValidBucket(req.Bucket) {
		return failure.New("S3 bucket name is invalid")
	}
	if err := validateProviderWork(req.Providers); err != nil {
		return err
	}
	return requireFixtureMode(req.Fixture, req.SkipGitHub, providerProductOutcome(req.Providers))
}

func validatePublish(req PublishRequest) error {
	if req.RedriveCount < 0 {
		return failure.New("redrive count is invalid")
	}
	if _, err := req.generation(); err != nil {
		return err
	}
	if req.StoredInput != nil {
		return validateStoredRequest(req.RunID, req.Bucket, req.StoredInput, len(req.Providers) == 0)
	}
	if !artifacts.ValidID(req.RunID) || !artifacts.ValidID(req.ConsolidationAttemptID) {
		return failure.New("attempt identity is invalid")
	}
	if !artifacts.ValidBucket(req.Bucket) {
		return failure.New("S3 bucket name is invalid")
	}
	if err := validateProviderWork(req.Providers); err != nil {
		return err
	}
	return requireFixtureMode(req.Fixture, req.SkipGitHub, providerProductOutcome(req.Providers))
}

func validateAuth(req AuthRequest) error {
	if req.Operation != "" && req.Operation != "disconnect" {
		return failure.New("authentication operation is invalid")
	}
	if _, err := reviewer.SelectIDs([]string{req.Provider}); err != nil {
		return err
	}
	if !artifacts.ValidID(req.AttemptID) {
		return failure.New("attempt identity is invalid")
	}
	if !validHandoffID(req.HandoffID) {
		return failure.New("handoff id is invalid")
	}
	if !validHandoffParameter(req.CheckpointParameter) {
		return failure.New("checkpoint parameter is invalid")
	}
	if (req.Provider == reviewer.Antigravity || req.Provider == reviewer.Claude) && req.ResponseParameter == "" {
		return failure.New("authorization requires a response parameter")
	}
	if req.ResponseParameter != "" && !validHandoffParameter(req.ResponseParameter) {
		return failure.New("response parameter is invalid")
	}
	if req.ResultParameter != "" && (req.ResultParameter != strings.TrimSuffix(req.CheckpointParameter, "/checkpoint")+"/result" || !strings.HasSuffix(req.CheckpointParameter, "/checkpoint")) {
		return failure.New("result parameter must belong to the same handoff")
	}
	return nil
}

func validateProviderWork(providers []ProviderWork) error {
	if len(providers) == 0 {
		return failure.New("provider selection is required")
	}
	seen := map[string]bool{}
	attempts := map[string]bool{}
	for _, item := range providers {
		if !reviewsettings.ValidInstanceID(item.ReviewerKey()) {
			return failure.New("reviewer instance identity is invalid")
		}
		if !reviewsettings.Known(item.Provider) {
			// The value is request input; it is never repeated.
			return failure.New("provider work names an unknown provider; use " + strings.Join(reviewsettings.Providers, ", "))
		}
		if seen[item.ReviewerKey()] || attempts[item.ProviderAttemptID] {
			return failure.New("reviewer instance and attempt identities must be unique")
		}
		seen[item.ReviewerKey()], attempts[item.ProviderAttemptID] = true, true
		if !artifacts.ValidID(item.ProviderAttemptID) {
			return failure.New("attempt identity is invalid")
		}
		if err := validProductOutcome(item.ProductOutcome); err != nil {
			return err
		}
	}
	return nil
}

func (p ProviderWork) ReviewerKey() string {
	if p.ReviewerID != "" {
		return p.ReviewerID
	}
	return p.Provider
}
func (p ReviewRequest) ReviewerKey() string {
	if p.ReviewerID != "" {
		return p.ReviewerID
	}
	return p.Provider
}

func validProductOutcome(value string) error {
	switch value {
	case "", "success", "native_failed", "usage_limit", "extraction_usage_limit", "uncommitted", "launch_failed":
		return nil
	default:
		return failure.New("product outcome is invalid")
	}
}

func providerProductOutcome(providers []ProviderWork) string {
	for _, item := range providers {
		if item.ProductOutcome != "" {
			return item.ProductOutcome
		}
	}
	return ""
}

func requireFixtureMode(fixture, skipGitHub bool, productOutcome string) error {
	if skipGitHub && !fixture {
		return failure.New("GitHub publication skip requires fixture mode")
	}
	if productOutcome != "" && !fixture {
		return failure.New("product outcome requires fixture mode")
	}
	return nil
}

func validHandoffID(value string) bool {
	if len(value) != 32 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' {
			continue
		}
		return false
	}
	return true
}

func validParameterName(name string) bool {
	if name == "" || len(name) > 256 || !strings.HasPrefix(name, "/") {
		return false
	}
	for _, r := range name {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '/' || r == '-' {
			continue
		}
		return false
	}
	return true
}

func validHandoffParameter(name string) bool {
	if !validParameterName(name) {
		return false
	}
	prefix := AuthHandoffPrefix + "/"
	return strings.HasPrefix(name, prefix) && len(name) > len(prefix)
}

func SelectedReviewers(work []ProviderWork) []string {
	out := make([]string, len(work))
	for i, item := range work {
		out[i] = item.ReviewerKey()
	}
	return out
}

func EncodeOutcome(out Outcome) []byte {
	raw, err := json.Marshal(out)
	if err != nil {
		return []byte(`{"status":"finalizer_failed"}`)
	}
	return append(raw, '\n')
}
