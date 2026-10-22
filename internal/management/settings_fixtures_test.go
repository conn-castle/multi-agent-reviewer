package management

import (
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"net/url"
)

func customReviewerBlock(edits map[string]reviewsettings.Reviewer) []reviewsettings.Instance {
	items := reviewsettings.Defaults().ReviewerInstances()
	for i := range items {
		if r, ok := edits[items[i].ID]; ok {
			items[i].Reviewer = r
		}
	}
	return items
}
func defaultSettingsForm(token string, revision int64, defaults reviewsettings.Settings) url.Values {
	f := blockSettingsForm(token, revision, defaults)
	f.Del("repository")
	for _, key := range []string{"reviewers_inherit", "followups_inherit", "_normalization_inherit", "_combination_inherit"} {
		f.Del(key)
	}
	return f
}

func providerIndex(provider string) int {
	for i, p := range reviewsettings.Providers {
		if p == provider {
			return i
		}
	}
	panic("unknown fixture provider")
}
