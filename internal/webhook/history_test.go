package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
)

// The fixture contains only retained routing fields. Synthetic signing exercises
// today's handler, not the authenticity of unavailable historical request bytes.
func TestHistoricalPR28WebhookRouting(t *testing.T) {
	raw, err := os.ReadFile("testdata/pr28-deliveries.json")
	if err != nil {
		t.Fatal(err)
	}
	var dataset struct {
		Cases []struct {
			ID       string          `json:"id"`
			Event    string          `json:"event"`
			Payload  json.RawMessage `json:"payload"`
			Status   int             `json:"status"`
			Response string          `json:"response"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &dataset); err != nil {
		t.Fatal(err)
	}
	if len(dataset.Cases) != 19 {
		t.Fatal("historical delivery set changed; reassess coverage")
	}
	for _, c := range dataset.Cases {
		t.Run(c.ID, func(t *testing.T) {
			starter := &fakeStarter{}
			h := testHandler(starter)
			h.InstallationID = 160204428
			mac := hmac.New(sha256.New, []byte("synthetic-secret"))
			mac.Write(c.Payload)
			req := events.LambdaFunctionURLRequest{Body: string(c.Payload), Headers: map[string]string{
				"x-github-event": c.Event, "x-github-delivery": c.ID, "x-hub-signature-256": "sha256=" + hex.EncodeToString(mac.Sum(nil)),
			}, RequestContext: events.LambdaFunctionURLRequestContext{HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: "POST"}}}
			out, err := h.Handle(context.Background(), req)
			if err != nil || out.StatusCode != c.Status || (c.Response != "" && out.Body != c.Response) {
				t.Fatalf("response=%+v err=%v; historical expected %d %s", out, err, c.Status, c.Response)
			}
			if c.Status != 202 {
				if len(starter.calls) != 0 {
					t.Fatal("ignored delivery started work")
				}
				return
			}
			if len(starter.calls) != 1 {
				t.Fatal("accepted delivery did not schedule exactly once")
			}
			var input hosted.ExecutionInput
			if err := json.Unmarshal([]byte(*starter.calls[0].Input), &input); err != nil {
				t.Fatal(err)
			}
			if input.Repository != "conn-castle/multi-agent-reviewer" || input.PullNumber != 28 || !input.Automatic || input.RunID == "" {
				t.Fatalf("incorrect admission handoff: %+v", input)
			}
		})
	}
}
