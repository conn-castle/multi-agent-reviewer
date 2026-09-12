package reviewsettings

import (
	"encoding/json"
	"testing"
)

func TestFollowupSettingsDefaultZeroAndInheritance(t *testing.T) {
	d := Empty()
	if d.Defaults.FollowupLimit() != 2 {
		t.Fatal("default must allow two follow-ups, not two total reviews")
	}
	zero, four := 0, 4
	d.Defaults.AutomaticFollowups = &four
	d.Repositories["42"] = Override{Name: "acme/widget", AutomaticFollowups: &zero}
	s, err := d.Resolve(42)
	if err != nil || s.Settings.FollowupLimit() != 0 {
		t.Fatalf("zero override: %+v, %v", s, err)
	}
	zero = 1
	if s.Settings.FollowupLimit() != 0 {
		t.Fatal("resolved snapshot changed with document")
	}
	inherited, err := d.Resolve(43)
	if err != nil || inherited.Settings.FollowupLimit() != 4 {
		t.Fatalf("inherited limit: %+v, %v", inherited, err)
	}
	raw, err := json.Marshal(s.Settings)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Settings
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.FollowupLimit() != 0 {
		t.Fatalf("zero round trip: %s %v", raw, err)
	}
	negative := -1
	d.Defaults.AutomaticFollowups = &negative
	if d.Validate() == nil {
		t.Fatal("negative allowance accepted")
	}
}
