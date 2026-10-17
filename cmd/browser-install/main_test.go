package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestInvalidAdministratorEnvironmentFailsBeforeAWS(t *testing.T) {
	if os.Getenv("MAR_TEST_ADMIN_PROCESS") == "1" {
		main()
		return
	}
	for _, value := range []string{"", "not-a-number", "0", "-1", "9999999999999999999999999999"} {
		t.Run(value, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestInvalidAdministratorEnvironmentFailsBeforeAWS$")
			cmd.Env = append(os.Environ(), "MAR_TEST_ADMIN_PROCESS=1", "MAR_INITIAL_ADMIN_ID="+value, "MAR_INSTALL_DEADLINE=invalid")
			output, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(output), `"reason":"administrator_id_invalid"`) {
				t.Fatalf("invalid administrator did not fail explicitly before other setup: %v %s", err, output)
			}
			if strings.Contains(string(output), value) && value == "not-a-number" {
				t.Fatal("invalid environment content was logged")
			}
		})
	}
}
