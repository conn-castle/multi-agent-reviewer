package maintenance_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

func TestValidStatusGroup(t *testing.T) {
	for _, valid := range []string{
		maintenance.StatusGroup,
		"review-status/run/testrun000000001",
		"review-status/exec/0123456789abcdef",
		"review-status/" + strings.Repeat("a", 128-len(maintenance.StatusGroupPrefix)),
	} {
		if !maintenance.ValidStatusGroup(valid) {
			t.Errorf("ValidStatusGroup(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{
		"",
		"other",
		"review-status/",
		"review-status-2",
		"review-status/" + strings.Repeat("a", 129-len(maintenance.StatusGroupPrefix)),
		"review-status/has space",
		"review-status/has\ttab",
		"review-status/has\x7fdel",
	} {
		if maintenance.ValidStatusGroup(invalid) {
			t.Errorf("ValidStatusGroup(%q) = true, want false", invalid)
		}
	}
}

func TestDeferStatusAcceptsLegacyAndScopedGroups(t *testing.T) {
	const queue = "arn:aws:sqs:us-east-1:111122223333:status.fifo"
	const dlq = queue + "-dlq"
	const invalid = "source_or_group_invalid"
	message := func(source, group string) events.SQSMessage {
		return events.SQSMessage{
			MessageId: "msg-1", EventSource: "aws:sqs", EventSourceARN: source,
			Body:       `{"version":1,"kind":"refresh","event_id":"e1","event":{"execution_arn":"arn"}}`,
			Attributes: map[string]string{"MessageGroupId": group, "SentTimestamp": "1000"},
		}
	}
	main := message(queue, maintenance.StatusGroup)
	dead := message(dlq, "review-status/exec/0123456789abcdef")
	missingID, nonSQS := dead, dead
	missingID.MessageId = ""
	nonSQS.EventSource = "aws:sns"

	for _, tc := range []struct {
		name, queue, dlq string
		records          []events.SQSMessage
		fromDLQ          bool
		arn, reject      string
	}{
		{"legacy group", queue, dlq, []events.SQSMessage{main}, false, queue, ""},
		{"scoped run group", queue, dlq, []events.SQSMessage{message(queue, "review-status/run/testrun000000001")}, false, queue, ""},
		{"scoped exec dlq", queue, dlq, []events.SQSMessage{dead}, true, queue, ""},
		{"foreign group", queue, dlq, []events.SQSMessage{message(queue, "other")}, false, queue, invalid},
		{"foreign group on DLQ", queue, dlq, []events.SQSMessage{message(dlq, "other")}, true, dlq, invalid},
		{"empty scoped suffix", queue, dlq, []events.SQSMessage{message(queue, "review-status/")}, false, queue, invalid},
		{"missing ID", queue, dlq, []events.SQSMessage{missingID}, true, dlq, invalid},
		{"missing queue", "", dlq, []events.SQSMessage{dead}, true, dlq, invalid},
		{"unconfigured DLQ", queue, "", []events.SQSMessage{message("", maintenance.StatusGroup)}, false, "", invalid},
		{"wrong service", queue, dlq, []events.SQSMessage{nonSQS}, false, dlq, invalid},
		{"batch", queue, dlq, []events.SQSMessage{dead, dead}, false, "", "expected_one_sqs_record"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MAR_STATUS_QUEUE_ARN", tc.queue)
			t.Setenv("MAR_STATUS_DLQ_ARN", tc.dlq)
			raw, err := json.Marshal(events.SQSEvent{Records: tc.records})
			if err != nil {
				t.Fatal(err)
			}
			record, fromDLQ, reject := maintenance.StatusRecord(raw, tc.queue, tc.dlq)
			if fromDLQ != tc.fromDLQ || record.EventSourceARN != tc.arn || reject != tc.reject {
				t.Errorf("fromDLQ=%t ARN=%q reject=%q", fromDLQ, record.EventSourceARN, reject)
			}

			db := &registrationDB{open: true}
			saved, err := (maintenance.Store{API: db, Table: "fixture"}).DeferStatus(context.Background(), raw)
			wantSaved := tc.reject == ""
			wantWrites := 0
			if wantSaved {
				wantWrites = 1
			}
			if err != nil || saved != wantSaved || db.writes != wantWrites {
				t.Fatalf("saved=%t writes=%d want %d writes, err=%v", saved, db.writes, wantWrites, err)
			}
		})
	}
}
