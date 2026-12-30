package githubonboarding

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle/lifecycletest"
)

func TestBrowserBuildReentryThroughConfiguredNativeSDK(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprint(lost), func(t *testing.T) {
			ctx := context.Background()
			client, native, starts := lifecycletest.NativeClient(t, lost, false)
			if e := native.Store.Initialize(ctx, lifecycle.Binding{OwnerID: 1, AppID: 2, InstallationID: 3, Account: "111122223333", Region: "us-east-1", AppStack: "app", AssetsStack: "assets", Origin: "https://lifecycle.test", Installed: strings.Repeat("a", 64)}); e != nil {
				t.Fatal(e)
			}

			records := buildStore{}
			raw, _ := json.Marshal(testInstallMachine)
			parameters := &memoryParameters{values: map[string]string{SetupPrefix + "workflow": string(raw)}}
			release := strings.Repeat("a", 64)
			e := StartBrowserBuild(ctx, client, parameters, records, release, "github")
			if (e != nil) != lost {
				t.Fatalf("first browser start %v", e)
			}
			saved := records["github"].ID
			if e = StartBrowserBuild(ctx, client, parameters, records, release, "github"); e != nil {
				t.Fatalf("browser retry could not join exact native launch: %v", e)
			}
			if records["github"].ID != saved {
				t.Fatal("browser retry minted a new execution")
			}
			want := int32(1)
			if lost {
				want = 2
			}
			if starts.Load() != want {
				t.Fatalf("native submissions=%d want=%d", starts.Load(), want)
			}
		})
	}
}
