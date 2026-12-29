// Package modelcatalog stores provider-discovered choices independently of review settings.
package modelcatalog

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const RefreshWindow = 10 * time.Minute

// Leave slack for the daily scheduler window and task startup/completion.
const MaxAge = 23 * time.Hour

var ErrConflict = errors.New("model catalog refresh changed")
var ErrMissing = errors.New("model catalog is not recorded")
var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/\[\]-]{0,127}$`)
var effort = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
var digest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var hash = regexp.MustCompile(`^[a-f0-9]{64}$`)
var jobID = regexp.MustCompile(`^[a-f0-9]{32}$`)

type Choices struct {
	Models  []string `json:"models"`
	Efforts []string `json:"efforts"`
	CLI     string   `json:"cli_version"`
}

func (c Choices) Validate() error {
	if len(c.Models) == 0 || len(c.Models) > 256 || len(c.Efforts) == 0 || len(c.Efforts) > 32 || len(c.CLI) > 128 {
		return errors.New("discovered model choices are invalid")
	}
	for _, value := range c.Models {
		if !identifier.MatchString(value) {
			return errors.New("discovered model ID is invalid")
		}
	}
	for _, value := range c.Efforts {
		if !effort.MatchString(value) {
			return errors.New("discovered reasoning effort is invalid")
		}
	}
	return nil
}

type Job struct {
	Provider   string `json:"provider"`
	ID         string `json:"id"`
	Image      string `json:"image_digest"`
	Connection string `json:"connection_hash"`
	Started    int64  `json:"started"`
	Expires    int64  `json:"expires"`
}

func (j Job) Validate() error {
	if !reviewsettings.Known(j.Provider) || !jobID.MatchString(j.ID) || !digest.MatchString(j.Image) || !hash.MatchString(j.Connection) || j.Started <= 0 || j.Expires != j.Started+int64(RefreshWindow/time.Second) {
		return errors.New("model catalog request is invalid")
	}
	return nil
}

type Catalog struct {
	Choices           Choices `json:"choices"`
	Updated           int64   `json:"updated"`
	Image             string  `json:"image_digest"`
	Connection        string  `json:"connection_hash"`
	Pending           *Job    `json:"pending,omitempty"`
	Attempted         int64   `json:"attempted"`
	AttemptImage      string  `json:"attempt_image"`
	AttemptConnection string  `json:"attempt_connection"`
	Error             string  `json:"error,omitempty"`
}

func ConnectionHash(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

// launchDeferred is the Error of a pending claim whose launch an update
// refused. Its expiry is not a failed attempt: the next refresh replaces it.
const launchDeferred = "launch_deferred"

func (c Catalog) Deferred() bool { return c.Error == launchDeferred }
func (c Catalog) NeedsRefresh(image, connection string, now time.Time) bool {
	return c.Deferred() || c.Updated == 0 || c.Image != image || c.Connection != connection || now.Unix()-c.Updated >= int64(MaxAge/time.Second)
}
func (c Catalog) Active(now time.Time) bool {
	return c.Pending != nil && now.Unix() < c.Pending.Expires
}
