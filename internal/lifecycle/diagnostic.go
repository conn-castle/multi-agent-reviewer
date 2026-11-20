package lifecycle

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// SafeDiagnostic keeps actionable authored errors and AWS codes, never raw
// provider/server messages, request bodies, parameter values or credentials.
func SafeDiagnostic(err error) string {
	if err == nil {
		return ""
	}
	// Only a failureList is rendered part by part: any other multi-error (such
	// as errors.Join or fmt.Errorf with several %w) has its own text, which is
	// not shown.
	if list, ok := err.(failureList); ok {
		parts := make([]string, len(list))
		for i, e := range list {
			parts[i] = SafeDiagnostic(e)
		}
		return strings.Join(parts, "; ")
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

// failureList holds independent failures, each still reported in full: one
// review that cannot be settled must not hide the others.
type failureList []error

func (l failureList) Error() string {
	parts := make([]string, len(l))
	for i, e := range l {
		parts[i] = e.Error()
	}
	return strings.Join(parts, "\n")
}
func (l failureList) Unwrap() []error { return l }

// joinFailures returns the non-nil errors as one failureList, or nil.
func joinFailures(errs ...error) error {
	var l failureList
	for _, e := range errs {
		if e != nil {
			l = append(l, e)
		}
	}
	if len(l) == 0 {
		return nil
	}
	return l
}
