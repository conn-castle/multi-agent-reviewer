package prepare

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResolveAdmissionIdentityHTTPBoundary(t *testing.T) {
	for _, code := range []int{200, 403, 502} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/acme/widget/pulls/3" || r.Header.Get("Authorization") != "Bearer synthetic" || r.UserAgent() == "" {
					t.Error("wrong request")
				}
				w.WriteHeader(code)
				if code != 200 {
					fmt.Fprint(w, "secret-server-response")
					return
				}
				fmt.Fprintf(w, `{"number":3,"base":{"sha":%q,"repo":{"id":42,"full_name":"acme/widget"}},"head":{"sha":%q}}`, strings.Repeat("a", 40), strings.Repeat("b", 40))
			}))
			defer server.Close()
			identity, err := ResolveIdentity(context.Background(), server.Client(), server.URL, "synthetic", "acme/widget", 3)
			if code == 200 {
				if err != nil || identity.RepositoryID != 42 || identity.Head != strings.Repeat("b", 40) {
					t.Fatal(identity, err)
				}
			} else if err == nil || strings.Contains(err.Error(), "secret-server-response") {
				t.Fatal(err)
			}
		})
	}
}
