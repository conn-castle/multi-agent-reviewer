package launchreconcile

import "github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"

func providerIndex(provider string) int {
	for i, p := range reviewsettings.Providers {
		if p == provider {
			return i
		}
	}
	panic("unknown fixture provider")
}
