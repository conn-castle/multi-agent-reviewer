// Package releaseidentity reads the native deployed-release marker without installer dependencies.
package releaseidentity

import (
	"errors"
	"regexp"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
)

var pattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// Valid reports whether id is a canonical lowercase SHA-256 release identity.
func Valid(id string) bool { return pattern.MatchString(id) }

// Read requires exactly one resolved native value. Historical tags never identify a release.
func Read(parameters []types.Parameter) (string, error) {
	id, count := "", 0
	for _, p := range parameters {
		if aws.ToString(p.ParameterKey) == "ReleaseID" {
			count++
			id = aws.ToString(p.ParameterValue)
			if aws.ToBool(p.UsePreviousValue) {
				return "", errors.New("ReleaseID must be an explicit native parameter value")
			}
		}
	}
	if count != 1 || !Valid(id) {
		return "", errors.New("stack requires exactly one ReleaseID parameter containing a lowercase SHA-256 identity; legacy installations require separately qualified owner adoption")
	}
	return id, nil
}
