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

	for _, tc := range []struct {
		name      string
		source    string
		group     string
		wantSaved bool
	}{
		{name: "legacy group", source: queue, group: maintenance.StatusGroup, wantSaved: true},
		{name: "scoped run group", source: queue, group: "review-status/run/testrun000000001", wantSaved: true},
		{name: "scoped exec dlq", source: dlq, group: "review-status/exec/0123456789abcdef", wantSaved: true},
		{name: "foreign queue rejected", source: "other", group: maintenance.StatusGroup},
		{name: "foreign group rejected", source: queue, group: "other", wantSaved: false},
		{name: "empty scoped suffix rejected", source: queue, group: "review-status/", wantSaved: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &registrationDB{open: true}
			raw, err := json.Marshal(events.SQSEvent{Records: []events.SQSMessage{{
				MessageId:      "msg-1",
				EventSource:    "aws:sqs",
				EventSourceARN: tc.source,
				Body:           `{"version":1,"kind":"refresh","event_id":"e1","event":{"execution_arn":"arn"}}`,
				Attributes:     map[string]string{"MessageGroupId": tc.group, "SentTimestamp": "1000"},
			}}})
			if err != nil {
				t.Fatal(err)
			}
			delivery, ok := maintenance.DecodeStatus(raw, queue, dlq)
			if !ok {
				t.Fatal("single SQS record rejected")
			}
			saved, err := (maintenance.Store{API: db, Table: "fixture"}).DeferStatus(context.Background(), delivery)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if saved != tc.wantSaved {
				t.Fatalf("saved = %v, want %v", saved, tc.wantSaved)
			}
			wantWrites := 0
			if tc.wantSaved {
				wantWrites = 1
			}
			if db.writes != wantWrites {
				t.Fatalf("writes = %d, want %d", db.writes, wantWrites)
			}
		})
	}
}
