package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"log/slog"
	"reflect"
)

func logPreparationRetry(ctx context.Context, o *Operation, key string, err error) {
	slog.WarnContext(ctx, "lifecycle_preparation_retry", "operation", o.ID, "execution", o.Execution, "key", key, "error_type", fmt.Sprintf("%T", err), "reason", SafeDiagnostic(err))
}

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
