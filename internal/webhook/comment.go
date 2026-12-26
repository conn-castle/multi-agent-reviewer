package webhook

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/aws/aws-lambda-go/events"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
)

type commentUser struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type issueCommentEvent struct {
	reviewEvent
	Issue struct {
		Number      int       `json:"number"`
		State       string    `json:"state"`
		PullRequest *struct{} `json:"pull_request"`
	} `json:"issue"`
	Comment struct {
		ID   int64       `json:"id"`
		Body string      `json:"body"`
		User commentUser `json:"user"`
	} `json:"comment"`
	Sender commentUser `json:"sender"`
}

var reviewCommand = regexp.MustCompile(`(?i)^/mar[ \t]+review$`)

func (h Handler) reviewIssueComment(d *delivery, body []byte, deliveryID string) events.LambdaFunctionURLResponse {
	var event issueCommentEvent
	if err := json.Unmarshal(body, &event); err != nil {
		return d.reply(400, "invalid delivery")
	}
	d.fields = append(d.fields, "repository_id", event.Repository.ID, "installation_id", event.Installation.ID, "comment_id", event.Comment.ID, "sender_id", event.Sender.ID)
	if event.Issue.PullRequest != nil {
		d.fields = append(d.fields, "pull_number", event.Issue.Number)
	}
	if resp, ok := h.checkInstallation(d, event.reviewEvent); !ok {
		return resp
	}
	if event.Action != "created" {
		return d.reply(200, "action ignored")
	}
	if event.Issue.PullRequest == nil {
		return d.reply(200, "non-pull-request comment ignored")
	}
	if !reviewCommand.MatchString(strings.TrimSpace(event.Comment.Body)) {
		return d.reply(200, "comment ignored")
	}
	if resp, ok := event.validatePull(d, event.Issue.State, event.Issue.Number, deliveryID); !ok {
		return resp
	}
	if event.Comment.ID <= 0 {
		d.fields = append(d.fields, "code", "comment_id_invalid")
		return d.reply(400, "invalid comment")
	}
	if event.Sender.ID <= 0 || event.Comment.User.ID != event.Sender.ID {
		d.fields = append(d.fields, "code", "sender_id_invalid")
		return d.reply(400, "invalid comment")
	}
	if (event.Sender.Type != "" && event.Sender.Type != "User") || (event.Comment.User.Type != "" && event.Comment.User.Type != "User") {
		d.fields = append(d.fields, "code", "sender_not_authorized")
		return d.reply(200, "unauthorized comment ignored")
	}
	if resp, ok := h.authorizeSender(d, "authorize_comment", "comment", event.Sender.ID); !ok {
		return resp
	}
	// Key the permanent receipt by comment, even if GitHub changes the delivery ID.
	sum := sha256.Sum256([]byte(fmt.Sprintf("comment-review:%d:%d:%d", event.Repository.ID, event.Issue.Number, event.Comment.ID)))
	intent := lifecycle.Intent{
		RepositoryID:   event.Repository.ID,
		Repository:     event.Repository.FullName,
		Pull:           event.Issue.Number,
		SenderID:       event.Sender.ID,
		InstallationID: event.Installation.ID,
		Delivery:       hex.EncodeToString(sum[:]),
		Kind:           "manual",
	}
	return h.saveReview(d, intent)
}

// authorizeSender runs before saving to lifecycle storage so an unauthorized
// request can never overwrite or replace a pending automatic or manual intent.
func (h Handler) authorizeSender(d *delivery, operation, subject string, sender int64) (events.LambdaFunctionURLResponse, bool) {
	if h.Authorize == nil {
		return d.reply(503, subject+" authorization is unavailable"), false
	}
	done := d.operation(operation)
	allowed, err := h.Authorize(d.ctx, sender)
	done(err)
	if err != nil {
		return d.fail(operation, err, 503, subject+" authorization could not be verified; redeliver from GitHub"), false
	}
	if !allowed {
		d.fields = append(d.fields, "code", "sender_not_authorized")
		return d.reply(200, "unauthorized "+subject+" ignored"), false
	}
	return events.LambdaFunctionURLResponse{}, true
}
