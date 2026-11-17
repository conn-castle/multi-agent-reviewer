package lifecycle

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// SafeDiagnostic keeps actionable authored errors and AWS codes, never raw
// provider/server messages, request bodies, parameter values or credentials.
func SafeDiagnostic(err error) string {
	if err == nil {
		return ""
	}
	var authored *install.Error
	if errors.As(err, &authored) {
		return authored.Message
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		return "AWS " + api.ErrorCode()
	}
	if reflect.TypeOf(err).String() == "*errors.errorString" {
		return err.Error()
	}
	return fmt.Sprintf("dependency failure (%T)", err)
}
