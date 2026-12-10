package webhook

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

// decodeCheckAction also reports whether the signed payload names a skipped
// review-limit Check, so a paused save shares that Check's request identity.
func decodeCheckAction(body []byte, delivery string) (*reviewstatus.CheckActionRequest, bool, error) {
	var e struct {
		Action    string `json:"action"`
		Requested struct {
			Identifier string `json:"identifier"`
		} `json:"requested_action"`
		Sender struct {
			ID int64 `json:"id"`
		} `json:"sender"`
		Installation struct {
			ID int64 `json:"id"`
		} `json:"installation"`
		Repository struct {
			ID   int64  `json:"id"`
			Name string `json:"full_name"`
		} `json:"repository"`
		Check reviewstatus.CheckIdentity `json:"check_run"`
	}
	if json.Unmarshal(body, &e) != nil {
		return nil, false, failure.New("invalid Check event")
	}
	if e.Action != "requested_action" && e.Action != "rerequested" {
		return nil, false, nil
	}
	if e.Action == "requested_action" && e.Requested.Identifier != reviewstatus.ResumeAction && e.Requested.Identifier != reviewstatus.RunReviewAction {
		return nil, false, nil
	}
	if delivery == "" || len(delivery) > 128 || e.Sender.ID <= 0 || e.Repository.ID <= 0 || e.Check.ID <= 0 {
		return nil, false, failure.New("missing Check action identity")
	}
	if _, _, err := prepare.ParseRepository(e.Repository.Name); err != nil {
		return nil, false, err
	}
	run, generation, err := reviewstatus.ParseCheckExternalID(e.Check.RunID)
	if err != nil {
		return nil, false, err
	}
	sum := sha256.Sum256([]byte(delivery))
	return &reviewstatus.CheckActionRequest{Action: e.Action, Identifier: e.Requested.Identifier, Delivery: hex.EncodeToString(sum[:]), SenderID: e.Sender.ID, InstallationID: e.Installation.ID, RepositoryID: e.Repository.ID, AppID: e.Check.App.ID, CheckID: e.Check.ID, RunID: run, Generation: generation, Repository: e.Repository.Name, Head: e.Check.Head}, reviewstatus.ReviewLimitCheck(e.Check, run), nil
}
