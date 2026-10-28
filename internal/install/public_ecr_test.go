package install

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ecrpublic"
)

func TestPublicECRAuthenticationUsesCustomerCredentialsInUSEast1AndFailsClosed(t *testing.T) {
	for _, token := range []string{base64.StdEncoding.EncodeToString([]byte("AWS:secret")), "bad", base64.StdEncoding.EncodeToString([]byte("other:secret")), "denied"} {
		t.Run(token, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if !strings.Contains(r.Header.Get("Authorization"), "customer/") || !strings.Contains(r.Header.Get("Authorization"), "/us-east-1/ecr-public/aws4_request") {
					t.Error("wrong credential scope")
				}
				w.Header().Set("Content-Type", "application/x-amz-json-1.1")
				if token == "denied" {
					w.WriteHeader(403)
					fmt.Fprint(w, `{"__type":"AccessDeniedException"}`)
					return
				}
				fmt.Fprintf(w, `{"authorizationData":{"authorizationToken":%q}}`, token)
			}))
			defer server.Close()
			// Config service endpoint injection still passes the production auth path.
			cfg := aws.Config{Region: "eu-west-1", Credentials: credentials.NewStaticCredentialsProvider("customer", "synthetic", ""), BaseEndpoint: aws.String(server.URL), ServiceOptions: []func(string, any){func(service string, options any) {
				if service == ecrpublic.ServiceID {
					options.(*ecrpublic.Options).BaseEndpoint = aws.String(server.URL)
				}
			}}}
			auth, err := publicECRAuthenticator(context.Background(), cfg)
			if calls != 1 {
				t.Fatalf("calls=%d", calls)
			}
			if strings.HasPrefix(token, "QVdT") {
				if err != nil {
					t.Fatal(err)
				}
				got, _ := auth.Authorization()
				if got.Username != "AWS" || got.Password != "secret" {
					t.Fatal("bad auth")
				}
			} else if err == nil || auth != nil {
				t.Fatal("anonymous or invalid auth accepted")
			}
		})
	}
}
