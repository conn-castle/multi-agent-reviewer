package reviewsettings

func customReviewerBlock(edits map[string]Reviewer) []Instance {
	items := Defaults().ReviewerInstances()
	for i := range items {
		if r, ok := edits[items[i].ID]; ok {
			items[i].Reviewer = r
		}
	}
	for provider, r := range edits {
		if !Known(provider) {
			items = append(items, Instance{ID: provider, Label: provider, Provider: provider, Reviewer: r})
		}
	}
	return items
}

func providerIndex(provider string) int {
	for i, p := range Providers {
		if p == provider {
			return i
		}
	}
	panic("unknown fixture provider")
}
