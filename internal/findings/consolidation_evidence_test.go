package findings

import "testing"

func TestConsolidationEvidenceRetainsIndependentSourcesAndRejectsInventedAgreement(t *testing.T) {
	input := []byte(`{"findings":[{"id":"security-entry-1","source":"The session survives revocation.","comment":"Expire the session when access is revoked."},{"id":"general-entry-1","source":"Revoked administrators can keep using an existing session.","comment":"Recheck access for existing sessions."}]}`)
	output := []byte(`{"groups":[{"members":["security-entry-1","general-entry-1"],"representative":"security-entry-1","rationale":"Same session-revocation defect"}],"warnings":[]}`)
	got, err := DecodeConsolidationEvidence(input, output)
	if err != nil || len(got.Groups) != 1 || len(got.Groups[0].Members) != 2 || got.Findings["general-entry-1"].Source != "Revoked administrators can keep using an existing session." {
		t.Fatalf("source evidence lost: %+v %v", got, err)
	}
	for _, invalid := range []string{
		`{"groups":[{"members":["security-entry-1","invented-entry-1"],"representative":"security-entry-1","rationale":"Agreement"}],"warnings":[]}`,
		`{"groups":[{"members":["security-entry-1"],"representative":"security-entry-1","rationale":"Distinct"}],"warnings":[]}`,
		`{"groups":[{"members":["security-entry-1","general-entry-1"],"representative":"invented-entry-1","rationale":"Agreement"}],"warnings":[]}`,
	} {
		if _, err := DecodeConsolidationEvidence(input, []byte(invalid)); err == nil {
			t.Fatal("invented or omitted source agreement accepted")
		}
	}
}
