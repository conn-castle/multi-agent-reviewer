package reviewindex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

const (
	missing   = "missing_object"
	invalid   = "invalid_record"
	mismatch  = "hash_mismatch"
	unknown   = "unknown_version"
	ambiguous = "ambiguous_attempt"
	layout    = "not_recorded_in_layout"
	// loadFailed names a run whose index transaction failed and rolled back.
	loadFailed = "load_failed"
)

type sourceRef struct {
	Key    string `json:"key"`
	SHA256 string `json:"sha256"`
}

type object struct {
	size        int64
	sum, reason string
}

type row struct {
	values  map[string]any
	reasons map[string]string
	sources map[string]string
}

func newRow(keys map[string]any) *row {
	return &row{keys, map[string]string{}, map[string]string{}}
}

func (r *row) mark(reason, columns string) {
	for _, column := range strings.Fields(columns) {
		delete(r.values, column)
		r.reasons[column] = reason
	}
}

func (r *row) set(column string, value any) {
	r.values[column] = value
	delete(r.reasons, column)
}

func (r *row) text(column, value string) {
	if value != "" {
		r.set(column, value)
	}
}

func fact[T any](r *row, column string, value *T, reason string) {
	if value != nil {
		r.set(column, *value)
	} else if reason != "" {
		r.mark(reason, column)
	}
}

func (r *row) json() map[string]any {
	refs := make([]sourceRef, 0, len(r.sources))
	for _, key := range slices.Sorted(maps.Keys(r.sources)) {
		refs = append(refs, sourceRef{key, r.sources[key]})
	}
	values := maps.Clone(r.values)
	values["unavailable"], values["sources"] = r.reasons, refs
	return values
}

type Issue struct {
	RunID        string `json:"run_id,omitempty"`
	Key          string `json:"key"`
	SourceKey    string `json:"source_key,omitempty"`
	Reason       string `json:"reason"`
	unrecognized bool
	EventIDs     []int64 `json:"event_ids,omitempty"`
	// Detail identifies the failed check or database action.
	Detail string `json:"detail,omitempty"`
}

type projection struct {
	ctx                   context.Context
	source                directory
	run, prefix           string
	objects               map[string]object
	checkedSealedParts    map[string]bool
	issues                []Issue
	pending               map[string]bool
	stops                 map[[2]string]stopEvidence
	rows                  map[string][]*row
	review                *row
	manifest              stage.LoadedRun
	manifestKey           string
	manifestReason        string
	manifestRoster        map[string]string
	admission             admissionEvidence
	admissionOnly         bool
	generations           map[int64]*execution
	latest                int64
	historyKeys, joinKeys []string
}

type execution struct {
	input                           *cloudstage.PrepareRequest
	inputReason                     string
	oldSettings                     *oldSettings
	inputSources                    []string
	raw                             map[string]json.RawMessage
	ends                            []endRecord
	gateEvent                       recorder.ExecutionHistoryEvent
	gateJoinKey                     string
	endReason                       string
	segmentGaps                     map[int32]string
	rejectedEnds                    bool
	fixture                         *bool
	machine                         string
	preRecorder, recorderDeployment bool
	deploymentKey, deploymentReason string
	legacy                          legacyExecution
}

type endRecord struct {
	key     string
	redrive int32
	record  recorder.ExecutionEnd
}

func (p *projection) add(table string, r *row) {
	p.rows[table] = append(p.rows[table], r)
}

func (p *projection) sourceFor(r *row, keys ...string) {
	for _, key := range keys {
		if o := p.objects[key]; o.sum != "" && o.reason == "" {
			r.sources[key] = o.sum
		}
	}
}

// stepPath maps historical artifact prefixes to the current step names.
func stepPath(rel string) string {
	step, rest, ok := strings.Cut(rel, "/")
	if !ok {
		return rel
	}
	switch step {
	case "preparation":
		return "prepare/" + rest
	case "extraction":
		return "normalize/" + rest
	case "normalization":
		return "consolidate/" + rest
	case "finalization":
		return "publish/" + rest
	default:
		return rel
	}
}

func (p *projection) key(rel string) string { return p.prefix + rel }

func (p *projection) issue(key, reason string) {
	p.issues = append(p.issues, Issue{RunID: p.run, Key: key, Reason: reason})
}

func (p *projection) read(key string, max int64) ([]byte, string) {
	var b bytes.Buffer
	size, sum, err := p.source.GetExact(p.ctx, "", key, &b, max)
	result := object{size: size, sum: sum}
	if errors.Is(err, fs.ErrNotExist) {
		result.reason = missing
	} else if err != nil {
		result.reason = invalid
	}
	p.objects[key] = result
	return b.Bytes(), result.reason
}

func (p *projection) linked(key string, size int64, sum string, max int64) ([]byte, string) {
	body, reason := p.read(key, max)
	o := p.objects[key]
	if reason == "" && (o.size != size || o.sum != sum) || reason == invalid && o.size > max && size <= max {
		reason = mismatch
	}
	if reason != "" {
		p.issue(key, reason)
	}
	return body, reason
}

// record reads a JSON record the loader takes facts from. A record that fails
// plainRecord is invalid before any decoder or raw lookup sees it.
func (p *projection) record(key string, max int64) ([]byte, string) {
	body, reason := p.read(key, max)
	if reason == "" && !plainRecord(body) {
		reason = invalid
	}
	return body, reason
}

// linkedRecord is record for a pinned record, and reports its own issue as
// linked does.
func (p *projection) linkedRecord(key string, size int64, sum string, max int64) ([]byte, string) {
	body, reason := p.linked(key, size, sum, max)
	if reason == "" && !plainRecord(body) {
		reason = p.reject(key, invalid)
	}
	return body, reason
}

func (p *projection) checkLink(key string, size int64, sum string) string {
	o, found := p.objects[key]
	if !found {
		_, _ = p.read(key, artifacts.MaxManifestBytes)
		o = p.objects[key]
	}
	if o.reason != "" {
		return o.reason
	}
	if o.size != size || o.sum != sum {
		return mismatch
	}
	return ""
}

func (p *projection) digest() string {
	h := sha256.New()
	part := func(value string) {
		_ = binary.Write(h, binary.BigEndian, uint64(len(value)))
		_, _ = io.WriteString(h, value)
	}
	for _, key := range slices.Sorted(maps.Keys(p.objects)) {
		o := p.objects[key]
		part(key)
		part(o.reason)
		part(strconv.FormatInt(o.size, 10))
		part(o.sum)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (p *projection) generation(n int64) *execution {
	if p.generations[n] == nil {
		p.generations[n] = &execution{inputReason: missing, endReason: missing}
	}
	p.latest = max(p.latest, n)
	return p.generations[n]
}

func fields(body []byte) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(body, &m)
	return m
}

var plainName = regexp.MustCompile(`^[a-z0-9_.-]+$`)

// plainRecord admits a record only if it is exactly one JSON value whose
// objects never repeat a member name and name members only with lowercase
// ASCII letters, digits, '_', '-' and '.'. Every writer stayed within these
// names. Go's decoder binds names case-insensitively and lets a repeated
// member win, so only such a record lets the exact-name raw lookups and the
// typed decode read the same member.
func plainRecord(body []byte) bool {
	return recordWithNames(body, plainName.MatchString)
}

func recordWithNames(body []byte, validName func(string) bool) bool {
	type object struct {
		names   map[string]bool
		wantKey bool
	}
	var stack []*object // nil entries are arrays
	valueDone := func() {
		if n := len(stack); n > 0 && stack[n-1] != nil {
			stack[n-1].wantKey = true
		}
	}
	// json.Valid applies Go's nesting limit before the walk allocates per
	// level, and the token reader would replace invalid UTF-8 silently.
	if !utf8.Valid(body) || !json.Valid(body) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(body))
	for {
		t, err := d.Token()
		if err != nil {
			return false
		}
		if n := len(stack); n > 0 && stack[n-1] != nil && stack[n-1].wantKey && t != json.Delim('}') {
			name, _ := t.(string)
			folded := strings.ToLower(name)
			if !validName(name) || stack[n-1].names[folded] {
				return false
			}
			stack[n-1].names[folded], stack[n-1].wantKey = true, false
			continue
		}
		switch t {
		case json.Delim('{'):
			stack = append(stack, &object{names: map[string]bool{}, wantKey: true})
		case json.Delim('['):
			stack = append(stack, nil)
		case json.Delim('}'), json.Delim(']'):
			stack = stack[:len(stack)-1]
			valueDone()
		default:
			valueDone()
		}
		if len(stack) == 0 {
			_, err := d.Token()
			return err == io.EOF
		}
	}
}

func present(m map[string]json.RawMessage, name string) bool {
	value := m[name]
	return len(value) > 0 && !bytes.Equal(value, []byte("null"))
}

func version(body []byte, field, want string) string {
	m := fields(body)
	if m == nil || !present(m, field) {
		return invalid
	}
	var got string
	if json.Unmarshal(m[field], &got) != nil || got == "" {
		return invalid
	}
	if got != want {
		return unknown
	}
	return ""
}

func (p *projection) identity(key string) manifests.ObjectIdentity {
	o := p.objects[p.key(key)]
	return manifests.ObjectIdentity{Path: key, SizeBytes: o.size, SHA256: o.sum}
}

func (p *projection) reject(key string, reason string) string {
	p.issue(key, reason)
	return reason
}

func (p *projection) readManifest() {
	currentKey, legacyKey := p.key(artifacts.PrepareResultPath), p.key(stage.LegacyManifestPath)
	current, currentReason := p.read(currentKey, stage.MaxPrepareResultBytes)
	p.manifestKey = legacyKey
	if currentReason != missing {
		p.manifestKey = currentKey
		_, legacyReason := p.read(legacyKey, artifacts.MaxManifestBytes)
		if legacyReason == missing {
			delete(p.objects, legacyKey) // An absent alternative is not source evidence.
		}
		if currentReason != "" || legacyReason != missing {
			p.manifestReason = invalid
			if legacyReason != missing {
				p.issue(legacyKey, invalid)
			}
			return
		}
		loaded, _, err := stage.DecodePrepareResult(current, p.run)
		if err != nil || !plainRecord(loaded.Raw) || version(loaded.Raw, "schema_version", manifests.RunManifestSchema) != "" {
			p.manifestReason = invalid
			return
		}
		p.manifest = loaded
		return
	}
	delete(p.objects, currentKey) // An absent alternative is not source evidence.
	body, reason := p.record(legacyKey, artifacts.MaxManifestBytes)
	p.manifestReason = reason
	if reason != "" {
		return
	}
	o := p.objects[legacyKey]
	live, err := stage.DecodeRunManifest(body, p.run)
	if err == nil && version(body, "schema_version", manifests.RunManifestSchema) == "" {
		p.manifest = live
		return
	}
	m, roster, reason := decodeOldRun(body, p.run)
	p.manifestReason = reason
	if reason == "" {
		p.manifest = stage.LoadedRun{Manifest: m, Size: o.size, SHA256: o.sum}
		p.manifestRoster = roster
	}
}

func (p *projection) checkManifestLink(rel string, size int64, sum string) string {
	if rel != stage.LegacyManifestPath {
		return invalid
	}
	if size != p.manifest.Size || sum != p.manifest.SHA256 {
		return mismatch
	}
	return ""
}

func (p *projection) readInput(g int64, rel string) {
	x := p.generation(g)
	key := p.key(rel)
	body, reason := p.record(key, artifacts.MaxManifestBytes)
	if reason != "" {
		// Only a generation with no end-record key can be on legacy evidence.
		if reason == missing && g == 0 && p.manifestV1() && len(x.ends) == 0 && !x.rejectedEnds {
			x.inputReason = layout
		} else {
			x.inputReason = p.reject(key, reason)
		}
		return
	}
	i, old, ok := decodeStoredInput(body, g)
	raw := fields(body)
	_, compact := raw["stored_input"]
	if !ok || compact || i.RunID != p.run ||
		(g == 0 && (i.Recovery != nil || i.StoredInputPath != "" && i.StoredInputPath != rel)) ||
		(g > 0 && (i.Recovery == nil || i.Recovery.Generation != g || i.StoredInputPath != rel)) {
		x.inputReason = p.reject(key, invalid)
		return
	}
	x.inputSources = []string{key}
	if g > 0 {
		original := p.key(cloudstage.StoredInputPath)
		previous := cloudstage.StoredInputPath
		if g > 1 {
			previous = cloudstage.RecoveryInputPath(g - 1)
		}
		if i.Recovery.PreviousInput.Path != previous {
			x.inputReason = p.reject(key, invalid)
			return
		}
		for _, link := range []manifests.ObjectIdentity{
			{Path: cloudstage.StoredInputPath, SizeBytes: i.Recovery.OriginalInput.SizeBytes, SHA256: i.Recovery.OriginalInput.SHA256},
			i.Recovery.PreviousInput,
		} {
			if link.SizeBytes < 1 || link.SizeBytes > artifacts.MaxManifestBytes || !artifacts.ValidSHA256(link.SHA256) {
				x.inputReason = p.reject(key, invalid)
				return
			}
			linkedKey := p.key(link.Path)
			if reason := p.checkLink(linkedKey, link.SizeBytes, link.SHA256); reason != "" {
				p.issue(linkedKey, reason)
				x.inputReason = p.reject(key, reason)
				return
			}
			x.inputSources = append(x.inputSources, linkedKey)
		}
		root := p.generations[0]
		prior := p.generations[g-1]
		if root == nil || root.input == nil || prior == nil || prior.input == nil {
			x.inputReason = p.reject(key, invalid)
			return
		}
		if root.input.Bucket != i.Bucket || prior.input.Bucket != i.Bucket ||
			!strings.EqualFold(root.input.Repository, i.Repository) || root.input.PullNumber != i.PullNumber ||
			!reflect.DeepEqual(root.input.Settings, i.Settings) || !reflect.DeepEqual(root.oldSettings, old) || !sameRecoveryRoster(prior.input.Providers, i.Providers) {
			x.inputReason = p.reject(key, invalid)
			return
		}
		for number, earlier := range p.generations {
			if number >= g || earlier.input == nil {
				continue
			}
			if earlier.input.ConsolidationAttemptID == i.ConsolidationAttemptID {
				x.inputReason = p.reject(key, invalid)
				return
			}
			for idx, provider := range i.Providers {
				if !provider.ReuseNative && provider.ProviderAttemptID == earlier.input.Providers[idx].ProviderAttemptID {
					x.inputReason = p.reject(key, invalid)
					return
				}
			}
		}
		x.inputSources = append(x.inputSources, original)
	}
	if p.manifestReason == "" {
		m := p.manifest.Manifest
		if !strings.EqualFold(m.Repository.Owner+"/"+m.Repository.Name, i.Repository) || m.PullRequest != i.PullNumber {
			x.inputReason = p.reject(key, invalid)
			return
		}
		x.inputSources = append(x.inputSources, p.manifestKey)
	}
	x.input, x.inputReason, x.raw, x.oldSettings = &i, "", raw, old
}

func sameRecoveryRoster(previous, next []cloudstage.ProviderWork) bool {
	if len(previous) != len(next) {
		return false
	}
	for i, item := range next {
		if item.ReviewerKey() != previous[i].ReviewerKey() || item.Provider != previous[i].Provider ||
			(item.ProviderAttemptID == previous[i].ProviderAttemptID) != item.ReuseNative {
			return false
		}
	}
	return true
}

func (p *projection) readEnd(g int64, redrive int32, key string) {
	x := p.generation(g)
	body, reason := p.record(key, recorder.MaxExecutionEndBytes)
	if reason == "" {
		reason = version(body, "schema_version", recorder.ExecutionEndSchema)
	}
	if reason == "" {
		e, err := recorder.DecodeExecutionEnd(body, p.run, g, redrive)
		if err != nil || !endName(e.ExecutionARN, p.run, g) {
			reason = invalid
		} else {
			x.ends = append(x.ends, endRecord{key, redrive, e})
			return
		}
	}
	x.endReason = p.reject(key, reason)
	// A rejected end's segment is missing for completeness.
	x.rejectedEnds = true
}

func endName(arn, run string, g int64) bool {
	name := arn[strings.LastIndexByte(arn, ':')+1:]
	if g > 0 {
		return name == "resume-"+run+"-"+strconv.FormatInt(g, 10)
	}
	hash, legacy := strings.CutPrefix(name, "github-")
	return name == run || legacy && strings.HasPrefix(hash, run) && artifacts.ValidSHA256(hash)
}

func (p *projection) readDescription(body []byte) (*reviewrecord.Description, string) {
	if reason := version(body, "schema_version", reviewrecord.DescriptionVersion); reason != "" {
		return nil, reason
	}
	d, err := reviewrecord.DecodeDescription(body)
	if err != nil {
		return nil, invalid
	}
	if p.manifestReason != "" {
		return nil, p.manifestReason
	}
	if reason := p.checkManifestLink(d.RunManifest.Path, d.RunManifest.SizeBytes, d.RunManifest.SHA256); reason != "" {
		return nil, reason
	}
	return d, ""
}

func (p *projection) describe() {
	const columns = "title author_id author_login head_ref base_ref pr_metadata_source pr_metadata_observed_at"
	r, x := p.review, p.generations[0]
	legacyKey := p.key(reviewrecord.DescriptionPath)
	key := legacyKey
	body, reason := p.record(key, reviewrecord.MaxDescriptionBytes)
	var selected *reviewrecord.Description
	if reason == "" {
		selected, reason = p.readDescription(body)
	}
	if reason != "" && (reason != missing || body != nil) {
		p.issue(key, reason)
	}

	for _, end := range x.ends {
		if len(end.record.Description) == 0 {
			continue
		}
		d, why := p.readDescription(end.record.Description)
		if why != "" {
			p.issue(end.key, why)
			if selected == nil {
				key, reason = end.key, why
			}
			continue
		}
		if selected != nil {
			if !reflect.DeepEqual(selected, d) {
				p.issue(key, ambiguous)
				p.issue(end.key, ambiguous)
				r.mark(ambiguous, columns)
				return
			}
			continue // A late delivery can repeat the same Prepare observation.
		}
		key, selected, reason = end.key, d, ""
	}
	if selected == nil {
		if reason == missing && (p.admissionOnly || x.usesLegacyEvidence() || x.machine == "FixtureMachine") {
			r.mark(layout, columns)
			p.layoutSources(r, x)
			return
		}
		if key == legacyKey && reason == missing && body == nil {
			p.issue(key, reason)
		}
		r.mark(reason, columns)
		return
	}
	d := selected
	fact(r, "title", d.Title, d.Unavailable["title"])
	fact(r, "author_id", d.AuthorID, d.Unavailable["author_id"])
	fact(r, "author_login", d.AuthorLogin, d.Unavailable["author_login"])
	fact(r, "head_ref", d.HeadRef, d.Unavailable["head_ref"])
	fact(r, "base_ref", d.BaseRef, d.Unavailable["base_ref"])
	r.set("pr_metadata_source", d.Source)
	r.set("pr_metadata_observed_at", d.ObservedAt)
	p.sourceFor(r, key, p.manifestKey)
}

func (p *projection) projectReview() {
	r := newRow(map[string]any{"run_id": p.run})
	p.review = r
	reason := orLayout(p.manifestReason)
	if p.admissionOnly && reason == missing {
		reason = layout
	}
	r.mark(reason, "repository_id repository_name pull_number base_commit head_commit merge_base_commit prepared_at selected_reviewers")
	if p.manifestReason == "" {
		m := p.manifest.Manifest
		r.set("repository_id", m.Repository.ID)
		r.set("repository_name", m.Repository.Owner+"/"+m.Repository.Name)
		r.set("pull_number", m.PullRequest)
		r.set("base_commit", m.BaseCommit)
		r.set("head_commit", m.HeadCommit)
		r.set("merge_base_commit", m.MergeBaseCommit)
		if t := timestamp(m.PreparedAt); t != nil {
			r.set("prepared_at", *t)
		}
		if m.SelectedReviewers != nil {
			r.set("selected_reviewers", m.SelectedReviewers)
		}
		p.sourceFor(r, p.manifestKey)
	}
	r.mark(missing, "automatic fixture")
	x := p.generations[0]
	if x != nil {
		r.mark(orLayout(x.inputReason), "automatic")
		switch {
		case x.machine == invalid:
			r.mark(invalid, "fixture")
		case len(x.ends) == 0:
			r.mark(firstText(x.endReason, orLayout(x.inputReason)), "fixture")
		default:
			r.mark(orLayout(x.inputReason), "fixture")
		}
		if x.input != nil {
			if _, known := r.values["repository_name"]; !known {
				r.set("repository_name", x.input.Repository)
				r.set("pull_number", x.input.PullNumber)
				p.sourceFor(r, x.inputSources...)
			}
			if present(x.raw, "automatic") {
				r.set("automatic", x.input.Automatic)
				p.sourceFor(r, x.inputSources...)
			}
		}
	}
	for _, g := range slices.Sorted(maps.Keys(p.generations)) {
		x := p.generations[g]
		if x.fixture == nil {
			continue
		}
		if have, ok := r.values["fixture"]; ok && have != *x.fixture {
			r.mark(invalid, "fixture")
			p.issue(p.prefix, invalid)
			break
		}
		r.set("fixture", *x.fixture)
		p.sourceFor(r, x.inputSources...)
		p.sourceFor(r, x.legacy.historyKeys...)
		for _, end := range x.ends {
			p.sourceFor(r, end.key)
		}
	}
	if p.manifestReason != "" && !(p.admissionOnly && p.manifestReason == missing) {
		p.issue(p.manifestKey, p.manifestReason)
	}
	p.projectAdmissionRepository(r)
	p.describe()
	p.add("reviews", r)
}

func orLayout(reason string) string {
	if reason == "" {
		return layout
	}
	return reason
}

func timestamp(raw string) *time.Time {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || t.IsZero() {
		return nil
	}
	return &t
}

func (p *projection) projectExecution(g int64, x *execution) {
	if x.input == nil && len(x.ends) == 0 && (g != 0 || !p.manifestV1() && p.admission.outcome == "") {
		return
	}
	r := newRow(map[string]any{"run_id": p.run, "generation": g})
	r.mark(orLayout(x.endReason), "execution_arn state_machine_arn started_at stopped_at status error redrive_count admission_outcome ran record_complete")
	r.mark(orLayout(x.inputReason), "requested_by deployment_sha256")
	if x.input != nil {
		p.sourceFor(r, x.inputSources...)
		if x.input.Recovery != nil && x.input.Recovery.RequestedBy > 0 {
			r.set("requested_by", x.input.Recovery.RequestedBy)
		}
		if ref := x.input.Deployment; ref != nil {
			if x.deploymentReason == "" {
				r.set("deployment_sha256", ref.SHA256)
				p.sourceFor(r, x.deploymentKey)
			} else {
				r.mark(x.deploymentReason, "deployment_sha256")
			}
		}
	}
	if len(x.ends) > 0 {
		e := x.ends[len(x.ends)-1].record
		r.set("execution_arn", e.ExecutionARN)
		r.set("status", e.Status)
		fact(r, "state_machine_arn", e.MachineARN, e.Unavailable["state_machine_arn"])
		fact(r, "started_at", e.StartedAt, e.Unavailable["started_at"])
		fact(r, "stopped_at", e.StoppedAt, e.Unavailable["stopped_at"])
		fact(r, "error", e.Error, e.Unavailable["error"])
		fact(r, "redrive_count", e.RedriveCount, e.Unavailable["redrive_count"])
		fact(r, "admission_outcome", e.Admission, e.Unavailable["admission_outcome"])
		r.set("ran", true)
		r.set("record_complete", len(x.segmentGaps) == 0 && !x.rejectedEnds && !slices.ContainsFunc(x.ends, func(end endRecord) bool {
			return end.record.History == nil || end.record.Tasks == nil || end.record.ControlStates == nil
		}))
		for _, end := range x.ends {
			p.sourceFor(r, end.key)
		}
	}
	if len(x.ends) == 0 && x.preRecorder {
		p.projectLegacyExecution(g, x, r)
	}
	p.projectJoin(x, r)
	if g == 0 {
		p.projectAdmissionOutcome(r)
	}
	p.add("executions", r)
}

func generationNumber(raw string) (int64, bool) {
	n, err := strconv.ParseInt(raw, 10, 64)
	return n, err == nil && n >= 0 && strconv.FormatInt(n, 10) == raw
}

func endNumbers(rel string) (int64, int32, bool) {
	numbers, suffix := strings.CutSuffix(strings.TrimPrefix(rel, "execution-end/"), ".json")
	g, r, ok := attemptNumbers(numbers)
	return g, r, ok && suffix
}

func attemptNumbers(numbers string) (int64, int32, bool) {
	left, right, ok := strings.Cut(numbers, "-")
	g, gok := generationNumber(left)
	r, rok := generationNumber(right)
	return g, int32(r), ok && gok && rok && r <= 1<<31-1
}

func attemptKind(rel string) string {
	parts := strings.Split(rel, "/")
	switch {
	case len(parts) == 5 && parts[0] == "review" && reviewsettings.Known(parts[1]) && reviewsettings.ValidInstanceID(parts[2]) && artifacts.ValidID(parts[3]) && parts[4] == manifests.ReviewResultFile:
		return "review"
	case len(parts) == 5 && parts[0] == "providers" && reviewsettings.Known(parts[1]) && parts[2] == "review" && artifacts.ValidID(parts[3]) && parts[4] == "manifest.json":
		return "review"
	case len(parts) == 4 && parts[0] == "normalize" && reviewsettings.ValidInstanceID(parts[1]) && artifacts.ValidID(parts[2]) && parts[3] == manifests.FindingsResultFile:
		return "normalize"
	case len(parts) == 3 && parts[0] == "consolidate" && artifacts.ValidID(parts[1]) && parts[2] == manifests.FindingsResultFile:
		return "consolidate"
	case len(parts) == 4 && parts[0] == "extraction" && (reviewsettings.ValidInstanceID(parts[1]) || reviewsettings.Known(parts[1])) && artifacts.ValidID(parts[2]) && parts[3] == "manifest.json":
		return "normalize"
	case len(parts) == 3 && parts[0] == "normalization" && artifacts.ValidID(parts[1]) && parts[2] == "manifest.json":
		return "consolidate"
	}
	return ""
}

func malformedAttemptKey(rel string) bool {
	parts := strings.Split(rel, "/")
	if path.Base(rel) == manifests.ReviewResultFile && (parts[0] == "review" || parts[0] == "normalize" || parts[0] == "consolidate") {
		return attemptKind(rel) == ""
	}
	if path.Base(rel) != "manifest.json" {
		return false
	}
	switch parts[0] {
	case "providers":
		return len(parts) == 5 && reviewsettings.Known(parts[1]) && parts[2] == "review" && !artifacts.ValidID(parts[3])
	case "extraction":
		return len(parts) == 4 && (!reviewsettings.ValidInstanceID(parts[1]) || !artifacts.ValidID(parts[2]))
	case "normalization":
		return len(parts) == 3 && !artifacts.ValidID(parts[1])
	}
	return false
}

// fileKey reports whether the layout places a file at a mirror key under a
// run.
func fileKey(key string) bool {
	_, rel, ok := strings.Cut(strings.TrimPrefix(key, "runs/"), "/")
	if !ok {
		return false
	}
	switch {
	case rel == stage.LegacyManifestPath, rel == artifacts.PrepareResultPath, rel == reviewrecord.DescriptionPath, rel == cloudstage.StoredInputPath, rel == "admission.json", auxiliaryFiles[rel],
		attemptKind(rel) != "", strings.HasPrefix(rel, "execution-end/"),
		publishSource(rel) && strings.HasSuffix(rel, ".json"),
		statusRecord(rel) != "",
		strings.HasPrefix(rel, "recovery/") && path.Base(rel) == cloudstage.StoredInputPath:
		return true
	}
	if _, _, ok := sealedOutputPart(rel); ok {
		return true
	}
	parent, name := path.Split(rel)
	if name == manifests.NormalizationLaunchEvidenceName && attemptKind(parent+manifests.FindingsResultFile) == "normalize" {
		return true
	}
	if folder, capture, ok := strings.Cut(rel, "/evidence/"); ok && attemptKind(folder+"/manifest.json") != "" {
		// An attempt's pinned execution evidence index.
		return path.Base(capture) == "index.json"
	}
	return attemptFiles[name] && attemptKind(parent+"manifest.json") != ""
}

func sealedOutputPart(rel string) (string, int, bool) {
	folder, leaf, ok := strings.Cut(rel, "/output/")
	n, numbered := agentoutput.PartNumber(leaf)
	return folder, n, ok && numbered && attemptKind(folder+"/"+manifests.ReviewResultFile) != ""
}

var auxiliaryFiles = map[string]bool{"checkout.tar.gz": true, "diff.patch": true, "head.json": true, "preparation.json": true}

var attemptFiles = map[string]bool{"native-output": true, "instruction": true, "output-schema": true, "normalized-output": true,
	"warnings": true, "call-log": true, "extraction-output": true, "launch-evidence": true,
	"model-input": true, "draft-output": true}

func auxiliary(rel string) bool {
	folder, _, evidence := strings.Cut(rel, "/evidence/")
	if strings.HasPrefix(rel, "normalize/") && path.Base(rel) == manifests.NormalizationLaunchEvidenceName &&
		attemptKind(path.Dir(rel)+"/"+manifests.FindingsResultFile) == "normalize" {
		return true
	}
	if evidence && strings.HasPrefix(folder, "review/") && attemptKind(folder+"/"+manifests.ReviewResultFile) == "review" {
		return true
	}
	if auxiliaryFiles[rel] {
		return true
	}
	parts := strings.Split(rel, "/")
	switch parts[0] {
	case "timing", "call-logs", "preparation", "finalization", "context":
		return len(parts) > 1
	case "status":
		return len(parts) > 2 && parts[1] == "timing"
	}
	for i := 1; i < len(parts); i++ {
		if attemptKind(strings.Join(parts[:i], "/")+"/manifest.json") == "" {
			continue
		}
		if i == len(parts)-1 && attemptFiles[parts[i]] {
			return true
		}
		return parts[i] == "evidence" || parts[i] == "timing"
	}
	return false
}

// checkLinkedSealedPart records that the inventory check ran even if the read
// or verification failed. A generic read does not establish this.
func (p *projection) checkLinkedSealedPart(key string, info agentoutput.PartInfo, identity agentoutput.Invocation) (agentoutput.SealedPart, string) {
	if p.checkedSealedParts == nil {
		p.checkedSealedParts = make(map[string]bool)
	}
	p.checkedSealedParts[key] = true
	body, reason := p.linked(key, info.Size, info.SHA256, agentoutput.MaxPartBytes)
	if reason != "" {
		return agentoutput.SealedPart{}, reason
	}
	part, actual, err := agentoutput.DecodeSealedPart(body)
	if err != nil || actual != info || part.Identity != identity {
		return part, p.reject(key, invalid)
	}
	return part, ""
}

// Check discovered capture independently of whether a workflow slot uses it.
func (p *projection) checkSealedParts(keys []string, attempts map[string]*attempt) {
	for _, key := range keys {
		folder, n, ok := sealedOutputPart(strings.TrimPrefix(key, p.prefix))
		if !ok || p.checkedSealedParts[key] {
			continue
		}
		a := attempts[folder+"/"+manifests.ReviewResultFile]
		if a != nil && a.reason == "" {
			if capture := a.sealedCapture(); capture != nil && n <= len(capture.Parts) {
				p.checkLinkedSealedPart(key, capture.Parts[n-1], capture.Identity)
				continue
			}
		}
		body, reason := p.read(key, agentoutput.MaxPartBytes)
		if reason != "" {
			p.issue(key, reason)
			continue
		}
		_, info, err := agentoutput.DecodeSealedPart(body)
		if err != nil || info.Sequence != n || info.Bytes != agentoutput.SealBytes {
			p.reject(key, invalid)
			continue
		}
		reason = "sealed_capture_without_verified_inventory"
		if a == nil {
			reason = "sealed_capture_without_result"
		}
		p.issue(key, reason)
	}
}

func (p *projection) collect(keys []string) map[string]string {
	inputs := map[int64]string{0: cloudstage.StoredInputPath}
	attempts := map[string]string{}
	hasAdmission := false
	p.readManifest()
	for _, key := range keys {
		rel := strings.TrimPrefix(key, p.prefix)
		if rel == "" || rel == stage.LegacyManifestPath || rel == artifacts.PrepareResultPath || rel == reviewrecord.DescriptionPath || rel == cloudstage.StoredInputPath {
			continue
		}
		statusKind := statusRecord(rel)
		switch {
		case artifacts.ValidRelativePath(rel) != nil:
			p.objects[key] = object{reason: invalid}
			p.issue(key, invalid)
		case strings.HasPrefix(rel, "execution-end/"):
			if g, r, ok := endNumbers(rel); ok && recorder.ExecutionEndKey(p.run, g, r) == key {
				p.readEnd(g, r, key)
			} else {
				p.objects[key] = object{reason: invalid}
				p.issue(key, invalid)
			}
		case strings.HasPrefix(rel, "recovery/") && path.Base(rel) == cloudstage.StoredInputPath:
			parts := strings.Split(rel, "/")
			g, ok := generationNumber(parts[1])
			if !ok || g == 0 || rel != cloudstage.RecoveryInputPath(g) {
				p.objects[key] = object{reason: invalid}
				p.issue(key, invalid)
			} else {
				inputs[g] = rel
			}
		case rel == "admission.json":
			hasAdmission = true
		case statusKind != "":
			p.collectStatusRecord(statusKind, key)
		case attemptKind(rel) != "":
			attempts[rel] = attemptKind(rel)
		case malformedAttemptKey(rel):
			p.objects[key] = object{reason: invalid}
			p.issue(key, invalid)
		case (strings.HasPrefix(rel, "review/") || strings.HasPrefix(rel, "normalize/") || strings.HasPrefix(rel, "consolidate/")) && strings.Contains(rel, "/output/"):
			if _, _, ok := sealedOutputPart(rel); !ok {
				p.reject(key, invalid)
			}
		case publishSource(rel):
			// Publish sources are projected together with their workflow identity.
		case auxiliary(rel):
			if p.source.unsafe[key] {
				p.objects[key] = object{reason: invalid}
				p.issue(key, invalid)
			}
			// Excluded objects contribute no contents to the source digest.
		case p.source.unsafe[key]:
			// A wrong type is a fact about the key before its name is.
			p.objects[key] = object{reason: invalid}
			p.issue(key, invalid)
		default:
			// Unknown names contribute to the digest without opening their files.
			p.objects[key] = object{reason: unknown}
			p.issues = append(p.issues, Issue{RunID: p.run, Key: key, Reason: unknown, unrecognized: true})
		}
	}
	// A generation known only from its end record still expects its input.
	for g := range p.generations {
		if _, listed := inputs[g]; !listed {
			inputs[g] = cloudstage.RecoveryInputPath(g)
		}
	}
	for _, g := range slices.Sorted(maps.Keys(inputs)) {
		p.readInput(g, inputs[g])
	}
	if hasAdmission {
		p.readAdmission()
	}
	return attempts
}
