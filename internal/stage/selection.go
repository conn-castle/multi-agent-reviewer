package stage

import "github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"

// Selection is one confirmed native model/reasoning pair.
type Selection = reviewsettings.Selection

// DefaultSelections contains the default model/reasoning pairs for every known
// provider, including opt-in Muse.
var DefaultSelections = func() map[string]Selection {
	selections := map[string]Selection{}
	for _, r := range reviewsettings.Defaults().ReviewerInstances() {
		selections[r.Provider] = r.Selection
	}
	return selections
}()
