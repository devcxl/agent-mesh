package kanban

// Filter narrows the cards a column shows. TagIDs match cards carrying any of
// the tags; Unlabeled shows cards with no tags at all. With both set the filter
// is a union: labelled matches plus unlabelled cards.
type Filter struct {
	TagIDs    []string
	Unlabeled bool
}

// Clone copies the filter.
func (f Filter) Clone() Filter {
	return Filter{TagIDs: append([]string(nil), f.TagIDs...), Unlabeled: f.Unlabeled}
}

// Empty reports that the filter lets every card through.
func (f Filter) Empty() bool { return len(f.TagIDs) == 0 && !f.Unlabeled }

// HasTag reports whether tagID is selected.
func (f Filter) HasTag(tagID string) bool {
	for _, id := range f.TagIDs {
		if id == tagID {
			return true
		}
	}
	return false
}

// Match reports whether a card passes the filter.
func (f Filter) Match(card *Card) bool {
	if card == nil {
		return false
	}
	if f.Empty() {
		return true
	}
	if f.Unlabeled && len(card.Tags) == 0 {
		return true
	}
	for _, tag := range card.Tags {
		if f.HasTag(tag.ID) {
			return true
		}
	}
	return false
}

// ToggleTagFilter adds or removes a tag from the filter.
func (s *State) ToggleTagFilter(tagID string) {
	if tagID == "" {
		return
	}
	for i, id := range s.Filter.TagIDs {
		if id == tagID {
			s.Filter.TagIDs = append(s.Filter.TagIDs[:i], s.Filter.TagIDs[i+1:]...)
			return
		}
	}
	s.Filter.TagIDs = append(s.Filter.TagIDs, tagID)
}

// ToggleUnlabeledFilter flips the "未打标" sole/union toggle.
func (s *State) ToggleUnlabeledFilter() { s.Filter.Unlabeled = !s.Filter.Unlabeled }

// ClearFilters resets the toolbar filters.
func (s *State) ClearFilters() { s.Filter = Filter{} }

// Filtered reports whether any filter is active.
func (s State) Filtered() bool { return !s.Filter.Empty() }
