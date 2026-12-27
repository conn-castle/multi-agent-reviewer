package management

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
)

const licensePrefix = "/multi-agent-reviewer/license/"

const (
	licenseAccountChanged = "This installation is connected to a different MAR account than before. Reconnect using the original account."
	invalidLicenseState   = "The saved MAR account connection is invalid. Ask your AWS operator to check the management logs."
	licenseCleanupPending = "The connection is confirmed. MAR still needs to remove a saved credential it no longer uses; refresh this page to finish."
)

type licenseParameters interface {
	GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
	PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error)
	DeleteParameter(context.Context, *ssm.DeleteParameterInput, ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error)
}

// Only safe metadata goes in the auth table. Both credentials are separate
// SecureStrings, inaccessible to review-task IAM policies.
type licensePending struct{ ID, URL, Expires string }
type licenseState struct {
	Installation                       string
	Pending                            *licensePending `json:",omitempty"`
	KeyAttempt                         string          `json:",omitempty"`
	AccountID, Use, Status, Connection string
	DetailsHash                        string   `json:"details_hash,omitempty"`
	Cleanup                            []string `json:",omitempty"`
}
type LicenseConnection struct {
	SignSetup  func(context.Context, string) (map[string]string, error)
	Store      ConnectionStore
	CacheStore LicenseCacheStore
	Parameters licenseParameters
	Client     *licensing.Client
	Now        func() time.Time
}
type licenseView struct {
	State, Message, URL, Use, Status string
	Poll                             bool
	RetryAfter                       int
	detailsPending                   bool
}

type ReviewAdmissionRequest struct {
	AuthorID        int64
	AuthorType      string
	AuthorLogin     string
	AllowTrialStart bool
	Now             time.Time
}

type ReviewAdmissionDecision struct {
	Allowed           bool
	Reason            string
	Use               string
	Status            string
	PaymentWarning    bool
	UsedOutageGrace   bool
	TrialStarted      bool
	PendingTrialStart bool
	GenuineDependabot bool
	Denial            *LicenseDenial
}

func (p *LicenseConnection) now() time.Time {
	if p != nil && p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

func (p *LicenseConnection) cacheStore() (LicenseCacheStore, error) {
	if p.CacheStore != nil {
		return p.CacheStore, nil
	}
	if cs, ok := p.Store.(LicenseCacheStore); ok {
		return cs, nil
	}
	return nil, fail("license_cache_unavailable", "Licensing cache storage is not configured.", nil)
}

func uuid() string {
	var b [16]byte
	if _, e := rand.Read(b[:]); e != nil {
		panic("MAR could not create an installation ID; retry shortly")
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
func (p *LicenseConnection) read(ctx context.Context, name string) (string, error) {
	out, e := p.Parameters.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(name), WithDecryption: aws.Bool(true)})
	var missing *ssmtypes.ParameterNotFound
	if errors.As(e, &missing) {
		return "", ErrMissing
	}
	if e != nil {
		return "", fail("license_secret_read_failed", "The saved MAR account connection could not be read. Retry shortly.", e)
	}
	if out == nil || out.Parameter == nil || out.Parameter.Type != ssmtypes.ParameterTypeSecureString || aws.ToString(out.Parameter.Value) == "" {
		return "", fail("license_secret_invalid", "The saved MAR account connection is damaged. Ask your AWS operator to check the management logs.", nil)
	}
	return aws.ToString(out.Parameter.Value), nil
}
func (p *LicenseConnection) saveSecret(ctx context.Context, name, value string) error {
	_, e := p.Parameters.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(name), Type: ssmtypes.ParameterTypeSecureString, Value: aws.String(value), Overwrite: aws.Bool(false)})
	if e == nil {
		return nil
	}
	// Create-only immutable paths make response-loss recovery safe: an old
	// invocation cannot overwrite a newer connection's credential.
	saved, readErr := p.read(ctx, name)
	if readErr == nil && saved == value {
		return nil
	}
	return fail("license_secret_write_failed", "Your MAR account connection could not be saved. Refresh this page before trying again.", e)
}

// SeedLicenseIdentity binds a browser install to the declaration reserved on
// the website. Existing identities are immutable, including on bootstrap retry.
func SeedLicenseIdentity(ctx context.Context, parameters licenseParameters, id string) error {
	identityPattern := regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)
	if !identityPattern.MatchString(id) {
		return fail("license_identity_invalid", "The installation ID from the MAR website is invalid. Start again from the MAR website.", nil)
	}
	connection := &LicenseConnection{Parameters: parameters}
	err := connection.saveSecret(ctx, licensePrefix+"installation", id)
	if err != nil {
		saved, readErr := connection.read(ctx, licensePrefix+"installation")
		if readErr == nil && saved != id && identityPattern.MatchString(saved) {
			return fail("license_identity_conflict", "This AWS setup already belongs to a saved installation. Use Retry installation at https://multiagentreviewer.com/install?installation="+saved+" with its original administrator and release. Your saved installation and sign-ins were kept.", err)
		}
	}
	return err
}
func (p *LicenseConnection) initial(ctx context.Context) (Record, error) {
	r, e := p.Store.Get(ctx, "licensing", "state")
	if !errors.Is(e, ErrMissing) {
		return r, e
	}
	id, e := p.read(ctx, licensePrefix+"installation")
	if errors.Is(e, ErrMissing) {
		id = uuid()
		if writeErr := p.saveSecret(ctx, licensePrefix+"installation", id); writeErr != nil {
			var readErr error
			id, readErr = p.read(ctx, licensePrefix+"installation")
			if readErr != nil {
				return Record{}, writeErr
			}
		}
	} else if e != nil {
		return Record{}, e
	}
	if len(id) != 36 {
		return Record{}, fail("license_identity_invalid", "The saved installation ID is invalid. Ask your AWS operator to check the management logs.", nil)
	}
	r = Record{License: &licenseState{Installation: id, Connection: "unlinked"}}
	if e = p.Store.Create(ctx, "licensing", "state", r); errors.Is(e, ErrExists) {
		return p.Store.Get(ctx, "licensing", "state")
	}
	return r, e
}
func (p *LicenseConnection) update(ctx context.Context, before Record, state licenseState) (Record, error) {
	next := Record{License: &state}
	if e := p.Store.Replace(ctx, "licensing", "state", before, next); e != nil {
		return Record{}, e
	}
	return p.Store.Get(ctx, "licensing", "state")
}
func (p *LicenseConnection) locked(ctx context.Context, run func(context.Context) error) error {
	old, e := p.Store.Get(ctx, "licensing", "lock")
	if e != nil && !errors.Is(e, ErrMissing) {
		return e
	}
	now := time.Now().Unix()
	if e == nil && old.Expires > now {
		return fail("license_connection_busy", "Another connection request is still running. Refresh shortly.", nil)
	}
	lock := Record{Generation: secret(), Expires: now + 45}
	if errors.Is(e, ErrMissing) {
		e = p.Store.Create(ctx, "licensing", "lock", lock)
	} else {
		e = p.Store.Replace(ctx, "licensing", "lock", old, lock)
	}
	if e != nil {
		return e
	}
	// All network/SSM operations finish within this foreground request, before
	// the lock can expire. The metadata pointer also uses exact-record CAS.
	bounded, cancel := context.WithTimeout(ctx, 24*time.Second)
	defer cancel()
	runErr := run(bounded)
	releaseCtx, releaseCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer releaseCancel()
	releaseErr := p.Store.Replace(releaseCtx, "licensing", "lock", lock, Record{Generation: lock.Generation})
	if releaseErr != nil {
		operationFailed(releaseCtx, 503, "license_lock_release_failed", releaseErr, "lease_expires_at", lock.Expires)
	}
	// Cleanup cannot replace the primary result; the exact-record lease expires
	// within 45 seconds if its bounded release could not finish.
	return runErr
}
func (p *LicenseConnection) cleanup(ctx context.Context, r Record) (Record, error) {
	if r.License == nil {
		return r, errors.New("the saved MAR account connection is invalid; check the management logs")
	}
	state := *r.License
	for _, name := range state.Cleanup {
		_, e := p.Parameters.DeleteParameter(ctx, &ssm.DeleteParameterInput{Name: aws.String(name)})
		var missing *ssmtypes.ParameterNotFound
		if e != nil && !errors.As(e, &missing) {
			return r, fail("license_secret_cleanup_failed", licenseCleanupPending, e)
		}
	}
	if len(state.Cleanup) > 0 {
		state.Cleanup = nil
		return p.update(ctx, r, state)
	}
	return r, nil
}
func (p *LicenseConnection) view(ctx context.Context, start bool, label string, initialOnly bool) (licenseView, error) {
	var view licenseView
	if p.Store == nil || p.Parameters == nil || p.Client == nil {
		return view, fail("license_connection_unavailable", "MAR account linking is not configured for this deployment.", nil)
	}
	if !start {
		r, err := p.Store.Get(ctx, "licensing", "state")
		if err == nil && r.License != nil && r.License.Pending == nil && len(r.License.Cleanup) == 0 && r.License.KeyAttempt != "" {
			return p.viewActive(ctx, r)
		}
	}
	e := p.locked(ctx, func(ctx context.Context) error {
		r, e := p.initial(ctx)
		if e != nil {
			return e
		}
		if r.License == nil {
			return fail("license_state_invalid", invalidLicenseState, nil)
		}
		r, e = p.cleanup(ctx, r)
		if e != nil {
			if r.License != nil && r.License.Connection == "connected" {
				view = licenseView{State: "Previously confirmed connection", Message: "MAR still needs to remove a saved credential it no longer uses; refresh this page to finish. Your saved connection and original trial are unchanged.", Use: r.License.Use, Status: r.License.Status}
			}
			return e
		}
		state := *r.License
		if start {
			if initialOnly {
				if state.Connection == "connected" {
					return nil
				}
				if state.Connection == "disconnected" || state.KeyAttempt != "" {
					return fail("license_connection_disconnected", "This installation needs explicit account reconnection from its workspace.", nil)
				}
			}
			// POST creates an attempt; its303 target performs the first status
			// read. Never consume the hosted poll gate before that redirect.
			if state.Pending != nil {
				return nil
			}
			attempt, e := p.Client.Start(ctx, state.Installation, label)
			if e != nil {
				return e
			}
			// Reserve durable cleanup before creating the SecureString. If the
			// secret write or the final pending-state write is lost, a refresh can
			// remove the orphan without relying on the failing request to undo it.
			state.Cleanup = []string{licensePrefix + "claim/" + attempt.ID}
			r, e = p.update(ctx, r, state)
			if e != nil {
				return e
			}
			if e = p.saveSecret(ctx, state.Cleanup[0], attempt.Secret); e != nil {
				return e
			}
			state.Pending = &licensePending{ID: attempt.ID, URL: attempt.URL, Expires: attempt.Expires}
			state.Cleanup = nil
			r, e = p.update(ctx, r, state)
			if e != nil {
				return e
			}
			return nil
		}
		if state.Pending != nil {
			attempt := state.Pending
			key, e := p.read(ctx, licensePrefix+"key/"+attempt.ID)
			if errors.Is(e, ErrMissing) {
				expires, parseErr := time.Parse(time.RFC3339Nano, attempt.Expires)
				if parseErr != nil {
					return fail("license_attempt_invalid", "The saved connection attempt is invalid.", nil)
				}
				if !expires.After(time.Now()) {
					state.Pending = nil
					state.Cleanup = append(state.Cleanup, licensePrefix+"claim/"+attempt.ID)
					if _, e = p.update(ctx, r, state); e != nil {
						return e
					}
					view = licenseView{State: "Connection expired", Message: "Start a new connection. Your existing setup and original trial are retained."}
					return nil
				}
				claimSecret, readErr := p.read(ctx, licensePrefix+"claim/"+attempt.ID)
				if readErr != nil {
					return readErr
				}
				claim, claimErr := p.Client.Claim(ctx, licensing.Attempt{ID: attempt.ID, Secret: claimSecret})
				if claimErr != nil {
					var failure *licensing.Error
					if errors.As(claimErr, &failure) && failure.Status == 429 {
						view = licenseView{State: "Waiting for connection status", Message: "The service requested a short delay. Checking again automatically.", URL: attempt.URL, Poll: true, RetryAfter: failure.RetryAfter}
						return nil
					}
					if errors.As(claimErr, &failure) && (failure.Code == "link_denied" || failure.Code == "link_expired" || failure.Code == "key_delivery_interrupted") {
						state.Pending = nil
						state.Cleanup = append(state.Cleanup, licensePrefix+"claim/"+attempt.ID)
						if _, e = p.update(ctx, r, state); e != nil {
							return e
						}
						view = licenseView{State: "Connection not approved", Message: failure.Message}
						return nil
					}
					return claimErr
				}
				if claim.Status == "pending" {
					view = licenseView{State: "Waiting for your approval", Message: "Open the approval page, sign in to your MAR account and explicitly approve this installation, then return here.", URL: attempt.URL, Poll: true}
					return nil
				}
				// Persist before the first authenticated licensing request. On response
				// loss the next request finds this same key instead of claiming another.
				if e = p.saveSecret(ctx, licensePrefix+"key/"+attempt.ID, claim.Key); e != nil {
					return e
				}
				key = claim.Key
			} else if e != nil {
				return e
			}
			license, e := p.Client.License(ctx, key)
			if e != nil {
				var failure *licensing.Error
				if (errors.As(e, &failure) && failure.Code == "link_expired") || licensing.IsPermanentRevocation(e) {
					state.Pending = nil
					state.Cleanup = append(state.Cleanup, licensePrefix+"claim/"+attempt.ID, licensePrefix+"key/"+attempt.ID)
					if _, e = p.update(ctx, r, state); e != nil {
						return e
					}
					view = licenseView{State: "Connection needs approval again", Message: "This approval can no longer be used. Reconnect to the same MAR account; your setup and original trial are unchanged."}
					return nil
				}
				return e
			}
			if state.AccountID != "" && state.AccountID != license.AccountID {
				state.Pending = nil
				state.Cleanup = append(state.Cleanup, licensePrefix+"claim/"+attempt.ID, licensePrefix+"key/"+attempt.ID)
				if _, e = p.update(ctx, r, state); e != nil {
					return e
				}
				view = licenseView{State: "Connection account mismatch", Message: "Reconnect using the MAR account previously associated with this installation. Your saved connection and original trial are retained."}
				return fail("license_account_changed", view.Message, nil)
			}
			if state.KeyAttempt != "" && state.KeyAttempt != attempt.ID {
				state.Cleanup = append(state.Cleanup, licensePrefix+"key/"+state.KeyAttempt)
			}
			state.Cleanup = append(state.Cleanup, licensePrefix+"claim/"+attempt.ID)
			state.KeyAttempt = attempt.ID
			state.DetailsHash = ""
			state.Pending = nil
			state.AccountID = license.AccountID
			state.Use = license.Use
			state.Status = license.Status
			state.Connection = "connected"
			r, e = p.update(ctx, r, state)
			if e != nil {
				return e
			}
			if _, e = p.syncCacheReconnect(ctx, state, license, p.now()); e != nil {
				return e
			}
			view = connectedLicenseView(state.Use, state.Status)
			if _, e = p.cleanup(ctx, r); e != nil {
				view.Message = licenseCleanupPending
				return e
			}
			view.detailsPending = true
			return nil
		} else if state.KeyAttempt != "" {
			v, e := p.viewActive(ctx, r)
			view = v
			return e
		}
		if state.Connection == "connected" {
			view = connectedLicenseView(state.Use, state.Status)
		} else {
			view = licenseView{State: "Connect your MAR account", Message: "Connect this installation to your MAR account. The approval link includes the code; no credentials to copy."}
		}
		return nil
	})
	return view, e
}

func (p *LicenseConnection) viewActive(ctx context.Context, r Record) (licenseView, error) {
	if r.License == nil {
		return licenseView{}, fail("license_state_invalid", invalidLicenseState, nil)
	}
	state := *r.License
	key, err := p.read(ctx, licensePrefix+"key/"+state.KeyAttempt)
	if err != nil {
		return licenseView{}, err
	}
	now := p.now()
	license, err := p.Client.License(ctx, key)
	if err != nil {
		return p.handleActiveCheckError(ctx, r, state, err, now)
	}
	r, license, err = p.syncConnectedLicense(ctx, r, key, license, now)
	if err != nil {
		if licensing.IsPermanentRevocation(err) {
			return disconnectedView(), nil
		}
		if licensing.IsUseRequired(err) {
			return useRequiredView(), nil
		}
		return licenseView{}, err
	}
	view := connectedLicenseView(license.Use, license.Status)
	view.detailsPending = r.License.DetailsHash == ""
	return view, nil
}

func connectedLicenseView(use, status string) licenseView {
	return licenseView{
		State:   "Connected",
		Message: "Licensing is connected to your MAR account. Linking starts no review, purchase or trial.",
		Use:     use,
		Status:  status,
	}
}

func disconnectedView() licenseView {
	return licenseView{
		State:   "Disconnected",
		Message: "Choose Reconnect and approve this same MAR account. Billing, setup and original trial are retained.",
	}
}

func useRequiredView() licenseView {
	return licenseView{
		State:   "Installation use required",
		Message: "Choose commercial or non-commercial use for this installation in your MAR account, then refresh.",
		Status:  "use_required",
	}
}

func (p *LicenseConnection) handleActiveCheckError(ctx context.Context, r Record, state licenseState, err error, now time.Time) (licenseView, error) {
	if dec, handled, derr := p.persistDenialFromError(ctx, r, state, err, now); handled {
		if derr != nil {
			return licenseView{}, derr
		}
		if dec.Reason == "use_required" {
			return useRequiredView(), nil
		}
		return disconnectedView(), nil
	}
	p.touchCacheOutage(ctx, state.KeyAttempt, now)
	return licenseView{}, err
}

// EvaluateReview checks live licensing (lockless) or outage-grace cache per
// docs/licensing-api.md and activates a commercial trial if AllowTrialStart is
// true and status is trial_not_started.
func (p *LicenseConnection) EvaluateReview(ctx context.Context, req ReviewAdmissionRequest) (ReviewAdmissionDecision, error) {
	if p == nil || p.Store == nil || p.Parameters == nil || p.Client == nil {
		return ReviewAdmissionDecision{}, fail("license_connection_unavailable", "MAR account linking is not configured for this deployment.", nil)
	}
	cs, err := p.cacheStore()
	if err != nil {
		return ReviewAdmissionDecision{}, err
	}
	now := req.Now.UTC()
	if req.Now.IsZero() {
		now = p.now()
	}

	r, stateErr := p.Store.Get(ctx, "licensing", "state")
	if errors.Is(stateErr, ErrMissing) {
		return ReviewAdmissionDecision{Allowed: false, Reason: "never_connected"}, nil
	}
	if stateErr != nil {
		return ReviewAdmissionDecision{}, stateErr
	}
	if r.License == nil {
		return ReviewAdmissionDecision{}, fail("license_state_invalid", invalidLicenseState, nil)
	}
	state := *r.License
	if state.Connection == "" || state.Connection == "unlinked" || state.KeyAttempt == "" {
		return ReviewAdmissionDecision{Allowed: false, Reason: "never_connected"}, nil
	}
	if state.Connection == "disconnected" {
		cache, _, cacheErr := cs.GetLicenseCache(ctx)
		if cacheErr != nil && !errors.Is(cacheErr, ErrMissing) {
			return ReviewAdmissionDecision{}, cacheErr
		}
		return ReviewAdmissionDecision{Allowed: false, Reason: "disconnected", Denial: cache.Denial}, nil
	}

	key, err := p.read(ctx, licensePrefix+"key/"+state.KeyAttempt)
	if err != nil {
		return ReviewAdmissionDecision{}, err
	}

	lic, err := p.Client.License(ctx, key)
	if err != nil {
		if dec, handled, derr := p.persistDenialFromError(ctx, r, state, err, now); handled {
			return dec, derr
		}
		if licensing.IsTransient(err) {
			return p.evaluateCachedOutage(ctx, cs, state, req, now)
		}
		return ReviewAdmissionDecision{}, err
	}

	r, lic, err = p.syncConnectedLicense(ctx, r, key, lic, now)
	if err != nil {
		return p.mapSyncConnectedLicenseError(ctx, cs, r, req, err, now)
	}

	return p.evaluateLiveLicense(ctx, r, key, lic, req, now)
}

func (p *LicenseConnection) persistDenialFromError(ctx context.Context, r Record, state licenseState, err error, now time.Time) (ReviewAdmissionDecision, bool, error) {
	switch {
	case licensing.IsPermanentRevocation(err):
		var remote *licensing.Error
		_ = errors.As(err, &remote)
		cache, cacheErr := p.recordCacheDenial(ctx, state, remote.Status, remote.Code, now)
		if cacheErr != nil {
			return ReviewAdmissionDecision{}, true, cacheErr
		}
		if _, stateErr := p.markDisconnected(ctx, r, state.KeyAttempt); stateErr != nil {
			return ReviewAdmissionDecision{}, true, stateErr
		}
		return ReviewAdmissionDecision{Allowed: false, Reason: "disconnected", Denial: cache.Denial}, true, nil
	case licensing.IsUseRequired(err):
		var remote *licensing.Error
		_ = errors.As(err, &remote)
		cache, cacheErr := p.recordCacheDenial(ctx, state, remote.Status, remote.Code, now)
		if cacheErr != nil {
			return ReviewAdmissionDecision{}, true, cacheErr
		}
		return ReviewAdmissionDecision{Allowed: false, Reason: "use_required", Denial: cache.Denial}, true, nil
	default:
		return ReviewAdmissionDecision{}, false, nil
	}
}

func (p *LicenseConnection) mapSyncConnectedLicenseError(ctx context.Context, cs LicenseCacheStore, r Record, req ReviewAdmissionRequest, err error, now time.Time) (ReviewAdmissionDecision, error) {
	switch {
	case licensing.IsPermanentRevocation(err):
		cache, _, cacheErr := cs.GetLicenseCache(ctx)
		if cacheErr != nil && !errors.Is(cacheErr, ErrMissing) {
			return ReviewAdmissionDecision{}, cacheErr
		}
		return ReviewAdmissionDecision{Allowed: false, Reason: "disconnected", Denial: cache.Denial}, nil
	case licensing.IsUseRequired(err):
		cache, _, cacheErr := cs.GetLicenseCache(ctx)
		if cacheErr != nil && !errors.Is(cacheErr, ErrMissing) {
			return ReviewAdmissionDecision{}, cacheErr
		}
		return ReviewAdmissionDecision{Allowed: false, Reason: "use_required", Denial: cache.Denial}, nil
	case licensing.IsTransient(err):
		// syncConnectedLicense already persisted the 200 License (and retained
		// pending_trial_start) before StartTrial failed transiently.
		return p.evaluateCachedOutage(ctx, cs, *r.License, req, now)
	default:
		return ReviewAdmissionDecision{Allowed: false, Reason: "license_error"}, err
	}
}

func (p *LicenseConnection) evaluateLiveLicense(ctx context.Context, r Record, key string, lic licensing.License, req ReviewAdmissionRequest, now time.Time) (ReviewAdmissionDecision, error) {
	return p.evaluateLiveLicenseAttempt(ctx, r, key, lic, req, now, true)
}

func (p *LicenseConnection) evaluateLiveLicenseAttempt(ctx context.Context, r Record, key string, lic licensing.License, req ReviewAdmissionRequest, now time.Time, allowCommercialRetry bool) (ReviewAdmissionDecision, error) {
	eval := lic.Evaluate(licensing.EvaluationInput{
		AuthorID:    req.AuthorID,
		AuthorType:  req.AuthorType,
		AuthorLogin: req.AuthorLogin,
	})
	if !eval.NeedsTrialStart {
		return ReviewAdmissionDecision{
			Allowed:           eval.Allowed,
			Reason:            eval.Reason,
			Use:               lic.Use,
			Status:            lic.Status,
			PaymentWarning:    eval.PaymentWarning,
			GenuineDependabot: eval.GenuineDependabot,
		}, nil
	}
	if !req.AllowTrialStart {
		return ReviewAdmissionDecision{
			Allowed:           true,
			Reason:            "trial_not_started",
			Use:               lic.Use,
			Status:            lic.Status,
			GenuineDependabot: eval.GenuineDependabot,
		}, nil
	}

	state := *r.License
	cache, err := p.ensurePendingTrialStart(ctx, state, now)
	if err != nil {
		return ReviewAdmissionDecision{}, err
	}
	// If a concurrent caller already activated the trial, evaluate the updated license.
	if cache.Outcome == "license" && cache.License != nil && cache.License.Status != "trial_not_started" {
		updatedEval := cache.License.Evaluate(licensing.EvaluationInput{
			AuthorID:    req.AuthorID,
			AuthorType:  req.AuthorType,
			AuthorLogin: req.AuthorLogin,
		})
		return ReviewAdmissionDecision{
			Allowed:           updatedEval.Allowed,
			Reason:            updatedEval.Reason,
			Use:               cache.License.Use,
			Status:            cache.License.Status,
			PaymentWarning:    updatedEval.PaymentWarning,
			GenuineDependabot: updatedEval.GenuineDependabot,
		}, nil
	}
	if cache.PendingTrialStart == nil {
		return ReviewAdmissionDecision{}, fail("license_cache_invalid", "The trial start could not be saved. Retry shortly.", nil)
	}
	startedAt, parseErr := time.Parse(time.RFC3339Nano, cache.PendingTrialStart.StartedAt)
	if parseErr != nil {
		return ReviewAdmissionDecision{}, fail("license_cache_invalid", "The saved trial start time is invalid. Ask your AWS operator to check the management logs.", parseErr)
	}

	activated, startErr := p.Client.StartTrial(ctx, key, cache.PendingTrialStart.OperationID, startedAt)
	if startErr != nil {
		if dec, handled, derr := p.persistDenialFromError(ctx, r, state, startErr, now); handled {
			return dec, derr
		}
		switch {
		case licensing.IsCommercialUseRequired(startErr):
			if _, clearErr := p.clearPendingTrialStart(ctx, state.KeyAttempt); clearErr != nil {
				return ReviewAdmissionDecision{}, clearErr
			}
			refreshed, refErr := p.Client.License(ctx, key)
			if refErr != nil {
				if dec, handled, derr := p.persistDenialFromError(ctx, r, state, refErr, now); handled {
					return dec, derr
				}
				if licensing.IsTransient(refErr) {
					p.touchCacheOutage(ctx, state.KeyAttempt, now)
				}
				return ReviewAdmissionDecision{}, refErr
			}
			r, refreshed, syncErr := p.syncConnectedLicense(ctx, r, key, refreshed, now)
			if syncErr != nil {
				cs, csErr := p.cacheStore()
				if csErr != nil {
					return ReviewAdmissionDecision{}, csErr
				}
				return p.mapSyncConnectedLicenseError(ctx, cs, r, req, syncErr, now)
			}
			if !allowCommercialRetry && refreshed.Use == "commercial" && refreshed.Status == "trial_not_started" {
				return ReviewAdmissionDecision{}, startErr
			}
			return p.evaluateLiveLicenseAttempt(ctx, r, key, refreshed, req, now, false)
		case licensing.IsTransient(startErr):
			p.touchCacheOutage(ctx, state.KeyAttempt, now)
			return ReviewAdmissionDecision{
				Allowed:           true,
				Reason:            "allowed",
				Use:               lic.Use,
				Status:            lic.Status,
				UsedOutageGrace:   true,
				PendingTrialStart: true,
				GenuineDependabot: eval.GenuineDependabot,
			}, nil
		default:
			if licensing.IsIdempotencyConflict(startErr) {
				if _, clearErr := p.clearPendingTrialStart(ctx, state.KeyAttempt); clearErr != nil {
					return ReviewAdmissionDecision{}, clearErr
				}
			}
			return ReviewAdmissionDecision{}, startErr
		}
	}

	if activated.AccountID != state.AccountID {
		return ReviewAdmissionDecision{Allowed: false, Reason: "license_account_mismatch"}, fail("license_account_changed", licenseAccountChanged, nil)
	}
	if state.Use != activated.Use || state.Status != activated.Status {
		state.Use = activated.Use
		state.Status = activated.Status
		if updated, updErr := p.updateAttemptState(ctx, r, state); updErr == nil {
			r = updated
			state = *r.License
		}
	}
	if _, err := p.updateCacheForAttempt(ctx, state.KeyAttempt, true, func(*LicenseCache) (LicenseCache, bool, error) {
		return LicenseCache{
			InstallationID: state.Installation,
			KeyAttempt:     state.KeyAttempt,
			Outcome:        "license",
			License:        &activated,
			UpdatedAt:      now.UTC().Format(time.RFC3339),
		}, true, nil
	}); err != nil {
		return ReviewAdmissionDecision{}, err
	}
	activatedEval := activated.Evaluate(licensing.EvaluationInput{
		AuthorID:    req.AuthorID,
		AuthorType:  req.AuthorType,
		AuthorLogin: req.AuthorLogin,
	})
	return ReviewAdmissionDecision{
		Allowed:           activatedEval.Allowed,
		Reason:            activatedEval.Reason,
		Use:               activated.Use,
		Status:            activated.Status,
		PaymentWarning:    activatedEval.PaymentWarning,
		TrialStarted:      true,
		GenuineDependabot: activatedEval.GenuineDependabot,
	}, nil
}

func (p *LicenseConnection) evaluateCachedOutage(ctx context.Context, cs LicenseCacheStore, state licenseState, req ReviewAdmissionRequest, now time.Time) (ReviewAdmissionDecision, error) {
	cache, _, err := cs.GetLicenseCache(ctx)
	if errors.Is(err, ErrMissing) {
		return ReviewAdmissionDecision{Allowed: false, Reason: "outage_no_cache", UsedOutageGrace: true}, nil
	}
	if err != nil {
		return ReviewAdmissionDecision{}, err
	}
	if cache.KeyAttempt != state.KeyAttempt || (state.Installation != "" && cache.InstallationID != state.Installation) {
		if cache.Outcome == "denied" {
			return ReviewAdmissionDecision{Allowed: false, Reason: denialReason(cache.Denial), Denial: cache.Denial, UsedOutageGrace: true}, nil
		}
		return ReviewAdmissionDecision{Allowed: false, Reason: "outage_no_cache", UsedOutageGrace: true}, nil
	}
	p.touchCacheOutage(ctx, state.KeyAttempt, now)
	if cache.Outcome == "denied" {
		return ReviewAdmissionDecision{
			Allowed:         false,
			Reason:          denialReason(cache.Denial),
			Denial:          cache.Denial,
			UsedOutageGrace: true,
		}, nil
	}
	if cache.Outcome != "license" || cache.License == nil || !cache.License.Valid() || cache.License.AccountID != state.AccountID {
		return ReviewAdmissionDecision{Allowed: false, Reason: "outage_no_cache", UsedOutageGrace: true}, nil
	}
	eval := cache.License.Evaluate(licensing.EvaluationInput{
		AuthorID:    req.AuthorID,
		AuthorType:  req.AuthorType,
		AuthorLogin: req.AuthorLogin,
	})
	if eval.NeedsTrialStart {
		if !req.AllowTrialStart {
			return ReviewAdmissionDecision{
				Allowed:           true,
				Reason:            "trial_not_started",
				Use:               cache.License.Use,
				Status:            cache.License.Status,
				UsedOutageGrace:   true,
				PendingTrialStart: cache.PendingTrialStart != nil,
				GenuineDependabot: eval.GenuineDependabot,
			}, nil
		}
		updated, err := p.ensurePendingTrialStart(ctx, state, now)
		if err != nil {
			return ReviewAdmissionDecision{}, err
		}
		if updated.Outcome == "denied" {
			return ReviewAdmissionDecision{Allowed: false, Reason: denialReason(updated.Denial), Denial: updated.Denial, UsedOutageGrace: true}, nil
		}
		if updated.License != nil && updated.License.Status != "trial_not_started" {
			updatedEval := updated.License.Evaluate(licensing.EvaluationInput{
				AuthorID:    req.AuthorID,
				AuthorType:  req.AuthorType,
				AuthorLogin: req.AuthorLogin,
			})
			return ReviewAdmissionDecision{
				Allowed:           updatedEval.Allowed,
				Reason:            updatedEval.Reason,
				Use:               updated.License.Use,
				Status:            updated.License.Status,
				PaymentWarning:    updatedEval.PaymentWarning,
				UsedOutageGrace:   true,
				GenuineDependabot: updatedEval.GenuineDependabot,
			}, nil
		}
		return ReviewAdmissionDecision{
			Allowed:           true,
			Reason:            "allowed",
			Use:               cache.License.Use,
			Status:            cache.License.Status,
			UsedOutageGrace:   true,
			PendingTrialStart: true,
			GenuineDependabot: eval.GenuineDependabot,
		}, nil
	}
	return ReviewAdmissionDecision{
		Allowed:           eval.Allowed,
		Reason:            eval.Reason,
		Use:               cache.License.Use,
		Status:            cache.License.Status,
		PaymentWarning:    eval.PaymentWarning,
		UsedOutageGrace:   true,
		GenuineDependabot: eval.GenuineDependabot,
	}, nil
}

func denialReason(denial *LicenseDenial) string {
	if denial != nil && denial.Code == "use_required" {
		return "use_required"
	}
	return "disconnected"
}

func (p *LicenseConnection) syncCacheReconnect(ctx context.Context, state licenseState, lic licensing.License, now time.Time) (LicenseCache, error) {
	return p.updateCacheForAttempt(ctx, state.KeyAttempt, true, func(*LicenseCache) (LicenseCache, bool, error) {
		return LicenseCache{
			InstallationID: state.Installation,
			KeyAttempt:     state.KeyAttempt,
			Outcome:        "license",
			License:        &lic,
			UpdatedAt:      now.UTC().Format(time.RFC3339),
		}, true, nil
	})
}

func (p *LicenseConnection) syncConnectedLicense(ctx context.Context, r Record, key string, lic licensing.License, now time.Time) (Record, licensing.License, error) {
	return p.syncConnectedLicenseAttempt(ctx, r, key, lic, now, true)
}

func (p *LicenseConnection) syncConnectedLicenseAttempt(ctx context.Context, r Record, key string, lic licensing.License, now time.Time, allowCommercialRetry bool) (Record, licensing.License, error) {
	if r.License == nil {
		return r, licensing.License{}, fail("license_state_invalid", invalidLicenseState, nil)
	}
	state := *r.License
	if lic.AccountID != state.AccountID {
		return r, licensing.License{}, fail("license_account_changed", licenseAccountChanged, nil)
	}
	if state.Use != lic.Use || state.Status != lic.Status || state.Connection != "connected" {
		state.Use = lic.Use
		state.Status = lic.Status
		state.Connection = "connected"
		updated, err := p.updateAttemptState(ctx, r, state)
		if err != nil {
			return r, licensing.License{}, err
		}
		r = updated
		state = *r.License
	}
	cache, err := p.updateCacheForAttempt(ctx, state.KeyAttempt, true, func(current *LicenseCache) (LicenseCache, bool, error) {
		var pending *PendingTrialStart
		if current != nil && current.KeyAttempt == state.KeyAttempt {
			pending = current.PendingTrialStart
		}
		return LicenseCache{
			InstallationID:    state.Installation,
			KeyAttempt:        state.KeyAttempt,
			Outcome:           "license",
			License:           &lic,
			PendingTrialStart: pending,
			UpdatedAt:         now.UTC().Format(time.RFC3339),
		}, true, nil
	})
	if err != nil {
		return r, licensing.License{}, err
	}
	if cache.PendingTrialStart == nil {
		return r, lic, nil
	}
	if lic.Use == "commercial" && lic.Status == "trial_not_started" {
		startedAt, parseErr := time.Parse(time.RFC3339Nano, cache.PendingTrialStart.StartedAt)
		if parseErr != nil {
			_, _ = p.clearPendingTrialStart(ctx, state.KeyAttempt)
			return r, lic, nil
		}
		activated, startErr := p.Client.StartTrial(ctx, key, cache.PendingTrialStart.OperationID, startedAt)
		if startErr != nil {
			if _, handled, derr := p.persistDenialFromError(ctx, r, state, startErr, now); handled {
				if derr != nil {
					return r, lic, derr
				}
				return r, lic, startErr
			}
			switch {
			case licensing.IsCommercialUseRequired(startErr):
				if _, clearErr := p.clearPendingTrialStart(ctx, state.KeyAttempt); clearErr != nil {
					return r, lic, clearErr
				}
				refreshed, refErr := p.Client.License(ctx, key)
				if refErr != nil {
					if _, handled, derr := p.persistDenialFromError(ctx, r, state, refErr, now); handled {
						if derr != nil {
							return r, lic, derr
						}
						return r, lic, refErr
					}
					if licensing.IsTransient(refErr) {
						p.touchCacheOutage(ctx, state.KeyAttempt, now)
						return r, lic, startErr
					}
					return r, lic, refErr
				}
				if refreshed.AccountID != state.AccountID {
					return r, licensing.License{}, fail("license_account_changed", licenseAccountChanged, nil)
				}
				if !allowCommercialRetry && refreshed.Use == "commercial" && refreshed.Status == "trial_not_started" {
					return r, lic, startErr
				}
				return p.syncConnectedLicenseAttempt(ctx, r, key, refreshed, now, false)
			case licensing.IsIdempotencyConflict(startErr):
				if _, clearErr := p.clearPendingTrialStart(ctx, state.KeyAttempt); clearErr != nil {
					return r, lic, clearErr
				}
				return r, lic, startErr
			case licensing.IsTransient(startErr):
				p.touchCacheOutage(ctx, state.KeyAttempt, now)
				return r, lic, startErr
			default:
				return r, lic, startErr
			}
		}
		if activated.AccountID != state.AccountID {
			return r, licensing.License{}, fail("license_account_changed", licenseAccountChanged, nil)
		}
		lic = activated
		if state.Use != lic.Use || state.Status != lic.Status {
			state.Use = lic.Use
			state.Status = lic.Status
			if updated, updErr := p.updateAttemptState(ctx, r, state); updErr == nil {
				r = updated
				state = *r.License
			}
		}
		if _, err := p.updateCacheForAttempt(ctx, state.KeyAttempt, true, func(*LicenseCache) (LicenseCache, bool, error) {
			return LicenseCache{
				InstallationID: state.Installation,
				KeyAttempt:     state.KeyAttempt,
				Outcome:        "license",
				License:        &lic,
				UpdatedAt:      now.UTC().Format(time.RFC3339),
			}, true, nil
		}); err != nil {
			return r, lic, err
		}
		return r, lic, nil
	}
	if _, err := p.clearPendingTrialStart(ctx, state.KeyAttempt); err != nil {
		return r, lic, err
	}
	return r, lic, nil
}

func (p *LicenseConnection) recordCacheDenial(ctx context.Context, state licenseState, status int, code string, now time.Time) (LicenseCache, error) {
	return p.updateCacheForAttempt(ctx, state.KeyAttempt, false, func(*LicenseCache) (LicenseCache, bool, error) {
		ts := now.UTC().Format(time.RFC3339)
		return LicenseCache{
			InstallationID: state.Installation,
			KeyAttempt:     state.KeyAttempt,
			Outcome:        "denied",
			Denial: &LicenseDenial{
				HTTPStatus: status,
				Code:       code,
				RecordedAt: ts,
			},
			UpdatedAt: ts,
		}, true, nil
	})
}

func (p *LicenseConnection) ensurePendingTrialStart(ctx context.Context, state licenseState, now time.Time) (LicenseCache, error) {
	return p.updateCacheForAttempt(ctx, state.KeyAttempt, true, func(current *LicenseCache) (LicenseCache, bool, error) {
		if current == nil || current.KeyAttempt != state.KeyAttempt {
			return LicenseCache{}, false, fail("license_cache_missing", "The trial cannot start until this installation is connected to a MAR account.", nil)
		}
		if current.Outcome != "license" || current.License == nil {
			return *current, false, nil
		}
		if current.License.Status != "trial_not_started" || current.PendingTrialStart != nil {
			return *current, false, nil
		}
		next := *current
		next.PendingTrialStart = &PendingTrialStart{
			OperationID: uuid(),
			StartedAt:   now.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano),
		}
		next.UpdatedAt = now.UTC().Format(time.RFC3339)
		return next, true, nil
	})
}

func (p *LicenseConnection) clearPendingTrialStart(ctx context.Context, keyAttempt string) (LicenseCache, error) {
	return p.updateCacheForAttempt(ctx, keyAttempt, false, func(current *LicenseCache) (LicenseCache, bool, error) {
		if current == nil || current.KeyAttempt != keyAttempt || current.PendingTrialStart == nil {
			if current == nil {
				return LicenseCache{}, false, nil
			}
			return *current, false, nil
		}
		next := *current
		next.PendingTrialStart = nil
		next.UpdatedAt = p.now().UTC().Format(time.RFC3339)
		return next, true, nil
	})
}

func (p *LicenseConnection) touchCacheOutage(ctx context.Context, keyAttempt string, now time.Time) {
	_, _ = p.updateCacheForAttempt(ctx, keyAttempt, false, func(current *LicenseCache) (LicenseCache, bool, error) {
		if current == nil || current.KeyAttempt != keyAttempt {
			return LicenseCache{}, false, nil
		}
		next := *current
		next.LastOutageAt = now.UTC().Format(time.RFC3339)
		return next, true, nil
	})
}

func (p *LicenseConnection) updateCacheForAttempt(
	ctx context.Context,
	expectedAttempt string,
	requireConnected bool,
	mutate func(current *LicenseCache) (LicenseCache, bool, error),
) (LicenseCache, error) {
	cs, err := p.cacheStore()
	if err != nil {
		return LicenseCache{}, err
	}
	for range 4 {
		stateRec, err := p.Store.Get(ctx, "licensing", "state")
		if err != nil {
			return LicenseCache{}, err
		}
		if stateRec.License == nil || stateRec.License.KeyAttempt != expectedAttempt || (requireConnected && stateRec.License.Connection != "connected") {
			return LicenseCache{}, fail("license_connection_changed", "The MAR account connection changed.", nil)
		}
		var current *LicenseCache
		var beforeRaw string
		got, raw, err := cs.GetLicenseCache(ctx)
		switch {
		case err == nil:
			current = &got
			beforeRaw = raw
		case errors.Is(err, ErrMissing):
		default:
			return LicenseCache{}, err
		}
		next, write, err := mutate(current)
		if err != nil {
			return LicenseCache{}, err
		}
		if !write {
			return next, nil
		}
		err = cs.PutLicenseCache(ctx, beforeRaw, next)
		if err == nil {
			return next, nil
		}
		if !errors.Is(err, ErrExists) {
			return LicenseCache{}, err
		}
	}
	return LicenseCache{}, ErrExists
}

func (p *LicenseConnection) updateAttemptState(ctx context.Context, before Record, state licenseState) (Record, error) {
	if before.License != nil && before.License.KeyAttempt == state.KeyAttempt &&
		before.License.Connection == "disconnected" && state.Connection == "connected" {
		return Record{}, fail("license_connection_changed", "The MAR account connection changed.", nil)
	}
	for range 4 {
		updated, err := p.update(ctx, before, state)
		if err == nil {
			return updated, nil
		}
		if !errors.Is(err, ErrExists) {
			return Record{}, err
		}
		current, getErr := p.Store.Get(ctx, "licensing", "state")
		if getErr != nil {
			return Record{}, getErr
		}
		if current.License == nil || current.License.KeyAttempt != state.KeyAttempt {
			return Record{}, fail("license_connection_changed", "The MAR account connection changed.", nil)
		}
		if current.License.Connection == "disconnected" && state.Connection == "connected" {
			return Record{}, fail("license_connection_changed", "The MAR account connection changed.", nil)
		}
		if current.License.Use == state.Use && current.License.Status == state.Status && current.License.Connection == state.Connection {
			return current, nil
		}
		next := *current.License
		next.Use = state.Use
		next.Status = state.Status
		next.Connection = state.Connection
		before = current
		state = next
	}
	return Record{}, ErrExists
}

func (p *LicenseConnection) markDisconnected(ctx context.Context, before Record, expectedAttempt string) (Record, error) {
	if before.License == nil || before.License.KeyAttempt != expectedAttempt {
		return before, nil
	}
	state := *before.License
	state.Connection = "disconnected"
	return p.updateAttemptState(ctx, before, state)
}

// licenseConnection is the owner-only MAR account connection. The workspace
// API returns JSON: POST starts or reuses an approval and responds 202 without
// claiming, and a later GET reads status. The HTML page keeps its
// redirect-then-render flow. Neither path starts a review, trial, or purchase.
func (h Handler) licenseConnection(w http.ResponseWriter, r *http.Request, c Config, s Record) {
	api := r.URL.Path == "/api/workspace/account"
	rejectConnection := func(status int, reason, message string) {
		if api {
			workspaceError(r, w, status, reason, message)
		} else {
			reject(r.Context(), w, status, reason, message)
		}
	}
	if h.Licensing == nil {
		rejectConnection(503, "license_connection_unavailable", "MAR account linking is not configured for this deployment.")
		return
	}
	if s.User.ID != c.Owner.ID {
		rejectConnection(403, "license_owner_required", "Only this installation's owner can change or inspect its MAR account connection.")
		return
	}
	start := r.Method == "POST" && r.PostForm.Get("action") == "connect"
	if r.Method == "POST" && !start {
		rejectConnection(400, "license_action_invalid", "Choose Connect or Reconnect from the connection page.")
		return
	}
	if start {
		for key := range r.PostForm {
			if (key != "action" && key != "csrf" && key != "label") || len(r.PostForm[key]) != 1 {
				rejectConnection(400, "license_field_invalid", "The connection request contains an unsupported field.")
				return
			}
		}
		if !licensing.ValidLabel(r.PostForm.Get("label")) {
			rejectConnection(400, "license_label_invalid", "Use a label of at most 80 characters without control characters.")
			return
		}
	}
	view, e := h.Licensing.view(r.Context(), start, r.PostForm.Get("label"), false)
	if view.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(view.RetryAfter))
	}
	if e != nil {
		var failure *licensing.Error
		if errors.As(e, &failure) {
			if failure.RetryAfter > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(failure.RetryAfter))
			}
			operationFailed(r.Context(), 503, "license_service_failed", e)
		} else {
			operationFailed(r.Context(), 503, "license_connection_failed", e)
		}
		if view.State == "" {
			view = licenseView{State: "Unable to confirm connection", Message: "Refresh shortly. Previously saved credentials, setup and your original trial are retained."}
		}
		if api {
			workspaceJSON(r.Context(), w, 503, map[string]string{"error": "license_connection_failed", "message": view.Message})
			return
		}
		render(r.Context(), w, 503, page{Title: "MAR account connection", User: s.User, Owner: c.Owner, CSRF: s.CSRF, License: &view})
		return
	}
	// ReportDetails can acquire the licensing lock once view has released it.
	if view.detailsPending && !h.reportLinkedInstallationDetails(r.Context()) {
		view.Message += " Installation details could not be reported to your MAR account. Refresh connection status or open the workspace to retry."
	}
	if api {
		if start {
			// As with the HTML redirect, a separate GET performs the first
			// claim/status read; POST never consumes the hosted poll gate.
			workspaceJSON(r.Context(), w, http.StatusAccepted, licenseView{State: "Connecting your MAR account", Message: "Loading your approval page…", Poll: true})
		} else {
			workspaceJSON(r.Context(), w, http.StatusOK, view)
		}
		return
	}
	if start {
		http.Redirect(w, r, "/license", http.StatusSeeOther)
		return
	}
	render(r.Context(), w, 200, page{Title: "MAR account connection", CSRF: s.CSRF, User: s.User, Owner: c.Owner, License: &view})
}

func (h Handler) reportLinkedInstallationDetails(ctx context.Context) bool {
	if h.Readiness == nil {
		slog.WarnContext(ctx, "installation_details_report_failed", "reason", "github_readiness_unconfigured")
		return false
	}
	readCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var summary *lifecycle.Summary
	var reads sync.WaitGroup
	reads.Go(func() {
		summary = h.installationUpdateSummary(readCtx, 6*time.Second)
	})
	installed, err := h.Readiness(readCtx)
	if err != nil || installed.Account.ID <= 0 {
		cancel()
		reads.Wait()
		slog.WarnContext(ctx, "installation_details_report_failed", failureAttrs("installation_account_metadata_unavailable", err)...)
		return false
	}
	reads.Wait()
	return h.sendInstallationDetails(ctx, installed.Account, summary) == nil
}

func installationUpdateDetails(summary *lifecycle.Summary) licensing.UpdateDetails {
	if summary == nil || !summary.AdmissionOpen || summary.URL == "" {
		return licensing.UpdateDetails{}
	}
	update := licensing.UpdateDetails{LifecycleURL: summary.URL}
	if summary.Blocker == "" && summary.Installed != "" && summary.Checked != "" {
		// The service treats the version fields as one verified observation.
		// An omitted offer in that observation clears the previously saved offer.
		update.InstalledVersion = summary.Installed
		update.AvailableVersion = summary.Available
		update.VersionChecked = summary.Checked
	}
	return update
}

// ConnectSetup completes the initial account link in the trusted installer.
// Existing private delivery, persistence-before-promotion and recovery rules
// are shared with explicit reconnection. It never starts a trial or a review.
func (p *LicenseConnection) ConnectSetup(ctx context.Context, installation, release, proof, label string) error {
	if p.SignSetup == nil {
		return fail("license_setup_identity_unavailable", "The AWS setup role is not configured for this installation. Ask your AWS operator to check the installation.", nil)
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for attempt := 0; ; attempt++ {
		err := p.connectSetup(ctx, installation, release, proof, label)
		var local *opError
		var remote *licensing.Error
		wait := time.Duration(attempt+1) * time.Second
		retry := errors.As(err, &local) && local.reason == "license_connection_busy"
		if errors.As(err, &remote) && (remote.Status == 429 || (remote.Status == 503 && remote.Code == "connection_aws_unavailable")) {
			retry = true
			if remote.RetryAfter > 0 {
				wait = time.Duration(remote.RetryAfter) * time.Second
			}
		}
		if !retry || attempt >= 2 || wait > 30*time.Second {
			return err
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
func (p *LicenseConnection) connectSetup(ctx context.Context, installation, release, proof, label string) error {
	r, err := p.initial(ctx)
	if err != nil {
		return err
	}
	if r.License == nil || r.License.Installation != installation {
		return fail("license_identity_conflict", "The saved MAR account connection belongs to another installation.", nil)
	}
	if r.License.Connection == "disconnected" {
		return fail("license_connection_disconnected", "This installation was disconnected. Reconnect explicitly from its workspace.", nil)
	}
	if r.License.Connection == "connected" {
		_, err := p.view(ctx, false, "", false)
		if err != nil {
			return err
		}
		connected, err := p.setupConnected(ctx, installation)
		if err != nil {
			return err
		}
		if !connected {
			return fail("license_connection_unconfirmed", "The existing MAR account connection could not be confirmed.", nil)
		}
		return nil
	}
	if pending := r.License.Pending; pending != nil {
		expires, err := time.Parse(time.RFC3339Nano, pending.Expires)
		if err != nil {
			return fail("license_attempt_invalid", "The saved connection from setup is invalid. Retry setup.", err)
		}
		if !expires.After(time.Now()) {
			if _, err := p.view(ctx, false, "", false); err != nil {
				return err
			}
		} else if _, err := p.read(ctx, licensePrefix+"key/"+pending.ID); err == nil {
			if _, err := p.view(ctx, false, "", false); err != nil {
				return err
			}
			if connected, err := p.setupConnected(ctx, installation); err != nil {
				return err
			} else if connected {
				return nil
			}
		} else if !errors.Is(err, ErrMissing) {
			return err
		}
	}
	if connected, err := p.setupConnected(ctx, installation); err != nil {
		return err
	} else if connected {
		return nil
	}
	if _, err := p.view(ctx, true, label, true); err != nil {
		return err
	}
	r, err = p.Store.Get(ctx, "licensing", "state")
	if err != nil {
		return err
	}
	if connected, err := p.setupConnected(ctx, installation); err != nil {
		return err
	} else if connected {
		return nil
	}
	if r.License == nil || r.License.Pending == nil {
		return fail("license_attempt_invalid", "The connection from setup could not be saved. Retry setup.", nil)
	}
	digest := sha256.Sum256([]byte(proof))
	identity, err := p.SignSetup(ctx, installation+":"+release+":"+r.License.Pending.ID+":"+hex.EncodeToString(digest[:]))
	if err != nil {
		return err
	}
	if err := p.Client.ApproveSetup(ctx, proof, installation, release, r.License.Pending.ID, identity); err != nil {
		var failure *licensing.Error
		if errors.As(err, &failure) && (failure.Code == "key_delivery_interrupted" || failure.Code == "link_expired") {
			// The existing delivery path retires only definitively dead attempts.
			if _, cleanupErr := p.view(ctx, false, "", false); cleanupErr != nil {
				return cleanupErr
			}
		}
		return err
	}
	view, err := p.view(ctx, false, "", false)
	if err != nil {
		return err
	}
	if view.RetryAfter > 0 {
		return &licensing.Error{Status: 429, Code: "claim_limit", Message: "The account connection is waiting for its next status check.", RetryAfter: view.RetryAfter}
	}
	connected, err := p.setupConnected(ctx, installation)
	if err != nil {
		return err
	}
	if !connected {
		return fail("license_connection_unconfirmed", "MAR account linking is not confirmed. Retry setup; your AWS resources are retained.", nil)
	}
	return nil
}

func (p *LicenseConnection) setupConnected(ctx context.Context, installation string) (bool, error) {
	r, err := p.Store.Get(ctx, "licensing", "state")
	if err != nil {
		return false, err
	}
	if r.License == nil || r.License.Installation != installation {
		return false, fail("license_identity_conflict", "The saved MAR account connection belongs to another installation.", nil)
	}
	return r.License.Connection == "connected" && r.License.AccountID != "" && r.License.KeyAttempt != "", nil
}

// ReportDetails shares the same snapshot and delivery rules across status,
// workspace, installer and scheduled reports.
func (p *LicenseConnection) ReportDetails(ctx context.Context, account licensing.InstalledAccount, summary *lifecycle.Summary) error {
	r, err := p.Store.Get(ctx, "licensing", "state")
	if err != nil {
		return err
	}
	if r.License == nil || r.License.Connection != "connected" || r.License.KeyAttempt == "" {
		return fail("installation_details_unlinked", "Connect this installation to your MAR account before reporting its details.", nil)
	}
	origin, err := LoadOrigin(ctx, p.Parameters)
	if err != nil {
		return err
	}
	details := licensing.InstallationDetails{
		Account: account, DashboardURL: origin + "/", UpdateDetails: installationUpdateDetails(summary),
	}
	detailsForReceipt := details
	detailsForReceipt.VersionChecked = "" // A new check time alone does not require delivery.
	raw, err := json.Marshal(detailsForReceipt)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(append([]byte(r.License.KeyAttempt+"\x00"), raw...))
	receipt := hex.EncodeToString(sum[:])
	if r.License.DetailsHash == receipt {
		return nil
	}
	// Serialize changed reports and their receipts with reconnect/disconnect.
	// Concurrent reports cannot leave a receipt for a newer payload while the
	// website's last accepted payload is older.
	return p.locked(ctx, func(ctx context.Context) error {
		current, err := p.Store.Get(ctx, "licensing", "state")
		if err != nil {
			return err
		}
		if current.License == nil || current.License.Connection != "connected" || current.License.KeyAttempt != r.License.KeyAttempt {
			return fail("installation_details_connection_changed", "The MAR account connection changed. Reload this workspace to report its details.", nil)
		}
		if current.License.DetailsHash == receipt {
			return nil
		}
		key, err := p.read(ctx, licensePrefix+"key/"+current.License.KeyAttempt)
		if err != nil {
			return err
		}
		if err := p.Client.ReportInstallation(ctx, key, details); err != nil {
			return err
		}
		state := *current.License
		state.DetailsHash = receipt
		_, err = p.update(ctx, current, state)
		return err
	})
}
