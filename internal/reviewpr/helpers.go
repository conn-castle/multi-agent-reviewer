package reviewpr

import (
	"errors"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func classifyRunFailure(provider string, err error) error {
	if err == nil {
		return nil
	}
	var classified *reviewer.Error
	if errors.As(err, &classified) {
		return err
	}
	class := reviewer.Classify(err)
	if class == reviewer.Success {
		class = reviewer.NativeFailed
	}
	return reviewerClass(provider, class, "docker-wait", err.Error())
}
