package ecscompletion

import (
	"reflect"
	"testing"
)

func TestCompactDefinitionsPreserveExactPinsAndFixtureOwnership(t *testing.T) {
	compact := `{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["repo@sha256:first","repo@sha256:second"],"definitions":[{"name":"review:7","stage":"review","image":0},{"name":"fixture:12","stage":"normalize","image":1,"fixture":true}]}`
	got, err := DecodeDefinitions([]byte(compact))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Definition{"arn:aws:ecs:us-east-1:123456789012:task-definition/review:7": {Stage: "review", Image: "repo@sha256:first"}, "arn:aws:ecs:us-east-1:123456789012:task-definition/fixture:12": {Stage: "normalize", Image: "repo@sha256:second", Fixture: true}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("configuration changed exact ownership pins: %+v", got)
	}
	if _, allowed := got["arn:aws:ecs:us-east-1:123456789012:task-definition/review:8"]; allowed {
		t.Fatal("another task revision became trusted")
	}
}

func TestCompactDefinitionsRejectAmbiguousOrIncompletePins(t *testing.T) {
	for _, body := range []string{
		`{"version":2,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["image"],"definitions":[{"name":"review:1","stage":"review","image":0}]}`,
		`{"version":1,"prefix":"untrusted/","images":["image"],"definitions":[{"name":"review:1","stage":"review","image":0}]}`,
		`{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["image"],"definitions":[{"name":"review:0","stage":"review","image":0}]}`,
		`{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["image"],"definitions":[{"name":"review:1","stage":"review"}]}`,
		`{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["image"],"definitions":[{"name":"review:1","stage":"review","image":1}]}`,
		`{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["image"],"definitions":[{"name":"review:1","stage":"review","image":0},{"name":"review:1","stage":"normalize","image":0}]}`,
		`{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["image"],"definitions":[{"name":"review:1","stage":"auth","image":0}]}`,
	} {
		if _, err := DecodeDefinitions([]byte(body)); err == nil {
			t.Fatal("invalid configuration accepted", body)
		}
	}
}
