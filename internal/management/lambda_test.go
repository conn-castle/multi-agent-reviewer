package management

import (
	"context"
	"encoding/base64"
	"fmt"
	"github.com/aws/aws-lambda-go/events"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestProductionAdapterSavesTwentyUIShapedReviewerEntries(t *testing.T) {
	for _, encoded := range []bool{false, true} {
		t.Run(fmt.Sprint(encoded), func(t *testing.T) {
			f := newFixture(t)
			store := &settingsMemory{doc: reviewsettings.Empty()}
			f.h.Settings = store
			cookie := f.login(t)
			page := f.request("GET", "/settings", nil, cookie)
			form := url.Values{"csrf": {csrf(t, page)}, "revision": {"0"}, "reviewer_list_version": {"4"}, "automatic_followups": {"2"}, "_normalization_agent": {"codex"}, "_normalization_model": {"gpt-5.6-luna"}, "_normalization_reasoning": {"low"}, "_combination_agent": {"codex"}, "_combination_model": {"gpt-5.6-luna"}, "_combination_reasoning": {"low"}}
			for i := 0; i < 20; i++ {
				id := fmt.Sprintf("reviewer-00000000-0000-4000-8000-%012d", i)
				form.Add("reviewer_order", id)
				for field, value := range map[string]string{"provider": "claude", "label": "Opus comparison", "enabled": "on", "model": "opus", "reasoning": "high", "review_intensity": "medium"} {
					form.Set(id+"_"+field, value)
				}
			}
			body := form.Encode()
			if len(body) <= 8192 {
				t.Fatal("fixture must exceed previous Lambda adapter limit")
			}
			if encoded {
				body = base64.StdEncoding.EncodeToString([]byte(body))
			}
			event := events.LambdaFunctionURLRequest{RawPath: "/settings", Body: body, IsBase64Encoded: encoded, Cookies: []string{cookie.String()}, Headers: map[string]string{"origin": f.config.Origin, "content-type": "application/x-www-form-urlencoded"}}
			event.RequestContext.HTTP.Method = "POST"
			response, err := FunctionURL(f.h)(context.Background(), event)
			if err != nil || response.StatusCode != 303 || len(store.doc.Defaults.Instances) != 20 {
				t.Fatalf("save failed: %v %+v", err, response)
			}
			event.Body = strings.Repeat("x", (2<<20)+1)
			event.IsBase64Encoded = false
			response, err = FunctionURL(f.h)(context.Background(), event)
			if err != nil || response.StatusCode != 400 || store.saves != 1 {
				t.Fatal("oversized request not rejected")
			}
		})
	}
}

// A handler that writes nothing responds 200, and the request log records
// that effective status rather than an unset one.
func TestFunctionURLLogsEffectiveStatus(t *testing.T) {
	logs := captureLogs(t)
	response, err := FunctionURL(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))(context.Background(), events.LambdaFunctionURLRequest{RawPath: "/setup", RequestContext: events.LambdaFunctionURLRequestContext{HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: "GET"}}})
	if err != nil || response.StatusCode != 200 || !strings.Contains(logs.buf.String(), `"response_status":200`) {
		t.Fatalf("status %d err %v logs %s", response.StatusCode, err, logs.buf.String())
	}
}
