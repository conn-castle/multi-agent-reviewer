package reviewindex

import (
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
)

type admissionEvidence struct {
	repositoryID int64
	outcome      string
	reason       string
}

// readAdmission validates admission.json once, against the run manifest and
// the original input, so every projection of it uses the same result.
func (p *projection) readAdmission() {
	key := p.key("admission.json")
	body, reason := p.record(key, artifacts.MaxManifestBytes)
	if reason == "" {
		reason = version(body, "schema_version", cloudstage.AdmissionSchema)
	}
	if reason == "" {
		p.admission = p.decodeAdmission(body)
		reason = p.admission.reason
	}
	if reason != "" {
		p.admission = admissionEvidence{reason: p.reject(key, reason)}
	}
}

func (p *projection) decodeAdmission(body []byte) admissionEvidence {
	h, err := cloudstage.DecodeAdmissionRecord(body, p.run)
	if err != nil {
		return admissionEvidence{reason: invalid}
	}
	a := h.Admission
	raw := fields(fields(body)["admission"])
	if !present(raw, "automatic") || !present(raw, "ordinal") || !present(raw, "followups") {
		return admissionEvidence{reason: invalid}
	}
	outcome := firstText(a.Rejection, "accepted")
	x := p.generations[0]
	if x.input != nil && (a.Automatic != x.input.Automatic ||
		x.input.Settings != nil && h.RepositoryID != x.input.Settings.RepositoryID) ||
		p.manifestReason == "" && (h.RepositoryID != p.manifest.Manifest.Repository.ID ||
			a.Head != p.manifest.Manifest.HeadCommit || a.Base != p.manifest.Manifest.BaseCommit) {
		return admissionEvidence{reason: invalid}
	}
	return admissionEvidence{repositoryID: h.RepositoryID, outcome: outcome}
}

func (p *projection) projectAdmissionRepository(r *row) {
	a := p.admission
	switch {
	case a.repositoryID > 0:
		r.set("repository_id", a.repositoryID)
		p.sourceFor(r, p.key("admission.json"))
	case a.reason != "" && r.reasons["repository_id"] == layout:
		// The admission record is the first dependency that could hold it.
		r.mark(a.reason, "repository_id")
	}
}

func (p *projection) projectAdmissionOutcome(r *row) {
	if _, known := r.values["admission_outcome"]; known {
		return
	}
	a := p.admission
	if a.outcome != "" {
		r.set("admission_outcome", a.outcome)
		p.sourceFor(r, p.key("admission.json"))
	} else if a.reason != "" {
		r.mark(a.reason, "admission_outcome")
	}
}
