package management

import (
	"context"
	"encoding/base64"
	"fmt"
	"github.com/aws/aws-lambda-go/events"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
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
			form := url.Values{"csrf": {csrf(t, page)}, "revision": {"0"}, "reviewer_list_version": {"1"}, "synthesis_model": {"gpt-5.6-luna"}, "synthesis_reasoning": {"low"}}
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
