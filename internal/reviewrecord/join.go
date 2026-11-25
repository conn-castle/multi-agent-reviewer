package reviewrecord

import (
	"bytes"
	"encoding/json"
	"regexp"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// JoinResults is the part of the gate observation unavailable from control
// state names and step commits. Instances follow the frozen workflow roster.
type JoinResults struct {
	Received  int            `json:"received_count"`
	Instances []JoinInstance `json:"instances"`
}

type JoinInstance struct {
	ReviewerID        string `json:"reviewer_id"`
	Provider          string `json:"provider"`
	AttemptID         string `json:"attempt_id"`
	Reconciliation    string `json:"reconciliation"`
	Normalization     string `json:"extraction,omitempty"`
	ReportError       string `json:"extraction_report_error,omitempty"`
	UnreconciledError string `json:"unreconciled_error,omitempty"`
	InvalidReason     string `json:"invalid_reason,omitempty"`
}

const (
	ReconciliationRecorded     = "recorded"
	ReconciliationUnreconciled = "unreconciled"
)

// BranchResult is one Map iteration's typed callback result. Error fields are
// workflow error names. The workflow does not put causes in this result.
type BranchResult struct {
	ReviewerID        string                        `json:"reviewer_id"`
	Provider          string                        `json:"provider"`
	ProviderAttemptID string                        `json:"provider_attempt_id"`
	Reconciliation    string                        `json:"reconciliation"`
	Normalization     manifests.NormalizationStatus `json:"extraction"`
	ReportError       string                        `json:"extraction_report_error,omitempty"`
	UnreconciledError string                        `json:"unreconciled_error,omitempty"`
}

var joinError = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// Observe applies the branch wire contract to the expected identity.
func (i *JoinInstance) Observe(raw json.RawMessage) {
	var branch BranchResult
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&branch)
	result := JoinInstance{Reconciliation: branch.Reconciliation, Normalization: string(branch.Normalization),
		ReportError: branch.ReportError, UnreconciledError: branch.UnreconciledError}
	switch {
	case err != nil || decoder.More():
		i.InvalidReason = "undecodable"
	case branch.ReviewerID != i.ReviewerID || branch.Provider != i.Provider || branch.ProviderAttemptID != i.AttemptID:
		i.InvalidReason = "identity_mismatch"
	default:
		i.InvalidReason = result.resultError()
	}
	if i.InvalidReason != "" {
		i.Reconciliation, i.Normalization = "invalid", "invalid"
		return
	}
	i.Reconciliation, i.Normalization = result.Reconciliation, result.Normalization
	i.ReportError, i.UnreconciledError = result.ReportError, result.UnreconciledError
}

func (i JoinInstance) resultError() string {
	switch {
	case i.ReportError != "" && (i.Normalization != string(manifests.NormalizationFailed) || !safeJoinError(i.ReportError)):
		return "invalid_report_error"
	case i.UnreconciledError != "" && (i.Reconciliation != ReconciliationUnreconciled || !safeJoinError(i.UnreconciledError)):
		return "invalid_unreconciled_error"
	case i.Reconciliation == ReconciliationRecorded && (i.Normalization == string(manifests.NormalizationRecorded) ||
		i.Normalization == string(manifests.NormalizationFailed) || i.Normalization == string(manifests.NormalizationSkippedNativeFailure)):
	case i.Reconciliation == ReconciliationUnreconciled && i.Normalization == string(manifests.NormalizationSkippedNativeFailure) && i.ReportError == "":
	default:
		return "invalid_status_combination"
	}
	return ""
}

func safeJoinError(code string) bool {
	return joinError.MatchString(code) && logctx.Token(code) == code
}

func (j JoinResults) Valid() bool {
	if j.Received < 0 || len(j.Instances) == 0 || len(j.Instances) > reviewsettings.MaxEnabledReviewers {
		return false
	}
	seen := map[string]bool{}
	for n, i := range j.Instances {
		if i.ReviewerID == "" || logctx.Token(i.ReviewerID) != i.ReviewerID || i.Provider == "" ||
			logctx.Token(i.Provider) != i.Provider || !artifacts.ValidID(i.AttemptID) || seen[i.ReviewerID] {
			return false
		}
		seen[i.ReviewerID] = true
		switch {
		case n >= j.Received:
			if i.Reconciliation != "missing" || i.Normalization != "missing" || i.InvalidReason != "" || i.ReportError != "" || i.UnreconciledError != "" {
				return false
			}
		case i.InvalidReason != "":
			switch i.InvalidReason {
			case "undecodable", "identity_mismatch", "invalid_report_error", "invalid_unreconciled_error", "invalid_status_combination":
			default:
				return false
			}
			if i.Reconciliation != "invalid" || i.Normalization != "invalid" || i.ReportError != "" || i.UnreconciledError != "" {
				return false
			}
		case i.resultError() != "":
			return false
		}
	}
	return true
}

// JoinDecision decodes the gate path from the workflow-authored state name.
func JoinDecision(state string) string {
	switch state {
	case "ReviewMachineReportJoined", "FixtureMachineReportJoined", "ResumeCanaryMachineReportJoined":
		return "passed"
	case "ReviewMachineReportUnreconciled", "FixtureMachineReportUnreconciled", "ResumeCanaryMachineReportUnreconciled":
		return "blocked"
	}
	return ""
}
