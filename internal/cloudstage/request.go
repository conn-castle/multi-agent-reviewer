package cloudstage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const (
	RequestEnv        = "MAR_CLOUD_REQUEST"
	maxRequestBytes   = 32 << 10
	AuthHandoffPrefix = "/multi-agent-reviewer/auth-handoff"
)

type ProviderWork struct {
	ReviewerID        string `json:"reviewer_id,omitempty"`
	Provider          string `json:"provider"`
	ProviderAttemptID string `json:"provider_attempt_id"`
	ProductOutcome    string `json:"product_outcome,omitempty"`
}

type PrepareRequest struct {
	Deployment             *manifests.FixedObjectIdentity `json:"deployment,omitempty"`
	Admission              *manifests.FixedObjectIdentity `json:"admission,omitempty"`
	StoredInput            *manifests.FixedObjectIdentity `json:"stored_input,omitempty"`
	Automatic              bool                           `json:"automatic"`
	Settings               *reviewsettings.Snapshot       `json:"settings,omitempty"`
	RunID                  string                         `json:"run_id"`
	Repository             string                         `json:"repository"`
	PullNumber             int                            `json:"pull_number"`
	Bucket                 string                         `json:"bucket"`
	NormalizationAttemptID string                         `json:"normalization_attempt_id"`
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

type NormalizeRequest struct {
	StoredInput            *manifests.FixedObjectIdentity `json:"stored_input,omitempty"`
	RunID                  string                         `json:"run_id"`
	Repository             string                         `json:"repository,omitempty"`
	PullNumber             int                            `json:"pull_number,omitempty"`
	Bucket                 string                         `json:"bucket"`
	NormalizationAttemptID string                         `json:"normalization_attempt_id"`
	Providers              []ProviderWork                 `json:"providers"`
	Fixture                bool                           `json:"fixture,omitempty"`
	SkipGitHub             bool                           `json:"skip_github,omitempty"`
}

type FinalizeRequest struct {
	StoredInput            *manifests.FixedObjectIdentity `json:"stored_input,omitempty"`
	RunID                  string                         `json:"run_id"`
	Repository             string                         `json:"repository,omitempty"`
	PullNumber             int                            `json:"pull_number,omitempty"`
	Bucket                 string                         `json:"bucket"`
	NormalizationAttemptID string                         `json:"normalization_attempt_id"`
	Providers              []ProviderWork                 `json:"providers"`
	Fixture                bool                           `json:"fixture,omitempty"`
	SkipGitHub             bool                           `json:"skip_github,omitempty"`
}

type AuthRequest struct {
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
// native streams or arbitrary underlying error strings.
func withFailureDetail(out Outcome, err error) Outcome {
	if err == nil {
		return out
	}
	var classified *reviewer.Error
	if errors.As(err, &classified) {
		out.Phase, out.Message = classified.Phase, classified.Message
		out.ExitCode, out.Signal = classified.ExitCode, classified.Signal
		return out
	}
	var finalizer *finalize.Error
	if errors.As(err, &finalizer) {
		out.Phase, out.Message = finalizer.Phase, finalizer.Message
		return out
	}
	if message, ok := artifacts.ServiceMessage(err); ok {
		out.Message = message
		return out
	}
	var githubFailure *githubcli.RequestError
	if errors.As(err, &githubFailure) {
		out.Message = githubFailure.Error()
		return out
	}
	out.Message = "stage failed"
	return out
}

const (
	StatusRecorded        = "recorded"
	StatusFinalizerFailed = "finalizer_failed"
	StatusNoop            = "noop"
)

func LoadRequest(raw []byte, dest any) error {
	if int64(len(raw)) > maxRequestBytes {
		return fmt.Errorf("cloud request exceeds size limit")
	}
	if err := manifests.DecodeJSON(raw, dest); err != nil {
		return fmt.Errorf("cloud request is invalid")
	}
	return nil
}

func RequestFromEnv() ([]byte, error) {
	raw := strings.TrimSpace(os.Getenv(RequestEnv))
	if raw == "" {
		return nil, fmt.Errorf("cloud request is missing")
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

func DecodeFinalize(raw []byte) (FinalizeRequest, error) {
	var req FinalizeRequest
	if err := LoadRequest(raw, &req); err != nil {
		return FinalizeRequest{}, err
	}
	if err := validateFinalize(req); err != nil {
		return FinalizeRequest{}, err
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
		return fmt.Errorf("run id is invalid")
	}
	if !artifacts.ValidID(req.NormalizationAttemptID) {
		return fmt.Errorf("attempt identity is invalid")
	}
	if _, _, err := prepare.ParseRepository(req.Repository); err != nil {
		return err
	}
	if req.PullNumber < 1 {
		return fmt.Errorf("pull request number is invalid")
	}
	if !artifacts.ValidBucket(req.Bucket) {
		return fmt.Errorf("S3 bucket name is invalid")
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
			return fmt.Errorf("selected reviewer %s is disabled", p.Provider)
		}
	}
	return nil
}

func validateReview(req ReviewRequest) error {
	if !reviewsettings.ValidInstanceID(req.ReviewerKey()) {
		return fmt.Errorf("reviewer instance identity is invalid")
	}
	if !artifacts.ValidID(req.RunID) || !artifacts.ValidID(req.ProviderAttemptID) {
		return fmt.Errorf("attempt identity is invalid")
	}
	if !artifacts.ValidBucket(req.Bucket) {
		return fmt.Errorf("S3 bucket name is invalid")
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
	if req.StoredInput != nil {
		return validateStoredRequest(req.RunID, req.Bucket, req.StoredInput, len(req.Providers) == 0)
	}
	if !artifacts.ValidID(req.RunID) || !artifacts.ValidID(req.NormalizationAttemptID) {
		return fmt.Errorf("attempt identity is invalid")
	}
	if !artifacts.ValidBucket(req.Bucket) {
		return fmt.Errorf("S3 bucket name is invalid")
	}
	if err := validateProviderWork(req.Providers); err != nil {
		return err
	}
	return requireFixtureMode(req.Fixture, req.SkipGitHub, providerProductOutcome(req.Providers))
}

func validateFinalize(req FinalizeRequest) error {
	if req.StoredInput != nil {
		return validateStoredRequest(req.RunID, req.Bucket, req.StoredInput, len(req.Providers) == 0)
	}
	if !artifacts.ValidID(req.RunID) || !artifacts.ValidID(req.NormalizationAttemptID) {
		return fmt.Errorf("attempt identity is invalid")
	}
	if !artifacts.ValidBucket(req.Bucket) {
		return fmt.Errorf("S3 bucket name is invalid")
	}
	if err := validateProviderWork(req.Providers); err != nil {
		return err
	}
	return requireFixtureMode(req.Fixture, req.SkipGitHub, providerProductOutcome(req.Providers))
}

func validateAuth(req AuthRequest) error {
	if _, err := reviewer.SelectIDs([]string{req.Provider}); err != nil {
		return err
	}
	if !artifacts.ValidID(req.AttemptID) {
		return fmt.Errorf("attempt identity is invalid")
	}
	if !validHandoffID(req.HandoffID) {
		return fmt.Errorf("handoff id is invalid")
	}
	if !validHandoffParameter(req.CheckpointParameter) {
		return fmt.Errorf("checkpoint parameter is invalid")
	}
	if (req.Provider == reviewer.Antigravity || req.Provider == reviewer.Claude) && req.ResponseParameter == "" {
		return fmt.Errorf("authorization requires a response parameter")
	}
	if req.ResponseParameter != "" && !validHandoffParameter(req.ResponseParameter) {
		return fmt.Errorf("response parameter is invalid")
	}
	if req.ResultParameter != "" && (req.ResultParameter != strings.TrimSuffix(req.CheckpointParameter, "/checkpoint")+"/result" || !strings.HasSuffix(req.CheckpointParameter, "/checkpoint")) {
		return fmt.Errorf("result parameter must belong to the same handoff")
	}
	return nil
}

func validateProviderWork(providers []ProviderWork) error {
	if len(providers) == 0 {
		return fmt.Errorf("provider selection is required")
	}
	seen := map[string]bool{}
	attempts := map[string]bool{}
	for _, item := range providers {
		if !reviewsettings.ValidInstanceID(item.ReviewerKey()) {
			return fmt.Errorf("reviewer instance identity is invalid")
		}
		if !reviewsettings.Known(item.Provider) {
			return fmt.Errorf("unknown provider %q", item.Provider)
		}
		if seen[item.ReviewerKey()] || attempts[item.ProviderAttemptID] {
			return fmt.Errorf("reviewer instance and attempt identities must be unique")
		}
		seen[item.ReviewerKey()], attempts[item.ProviderAttemptID] = true, true
		if !artifacts.ValidID(item.ProviderAttemptID) {
			return fmt.Errorf("attempt identity is invalid")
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
	case "", "success", "native_failed", "uncommitted", "launch_failed":
		return nil
	default:
		return fmt.Errorf("product outcome is invalid")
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
		return fmt.Errorf("GitHub publication skip requires fixture mode")
	}
	if productOutcome != "" && !fixture {
		return fmt.Errorf("product outcome requires fixture mode")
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
