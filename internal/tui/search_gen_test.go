package tui

import (
	"strings"
	"testing"

	"github.com/Gigoo25/youtube-music-tui/internal/api"
)

// TestEscClearingSearchInvalidatesInFlight guards F16: esc empties the results
// list, so any search response still on the wire must be dropped. Clearing
// without bumping the epoch lets a late searchDoneMsg refill the list the user
// just emptied.
func TestEscClearingSearchInvalidatesInFlight(t *testing.T) {
	m := newTestModel()
	m.activeView = viewSearch
	m.focus = focusPanel
	m.searchResults = []api.Track{{ID: "a", Title: "one"}, {ID: "b", Title: "two"}}

	gen := m.searchGen
	m.Update(key("esc"))

	if m.searchResults != nil {
		t.Fatalf("esc left %d search results, want nil", len(m.searchResults))
	}
	if m.searchGen == gen {
		t.Fatalf("esc did not bump searchGen (still %d): in-flight results can refill the list", gen)
	}
}

// TestEscClearingSearchClearsSearchingFlag: pressing esc while a new search is
// in flight on top of prior results must clear m.searching and cancel the lane
// context, otherwise the dropped searchDoneMsg leaves "Searching..." stuck.
func TestEscClearingSearchClearsSearchingFlag(t *testing.T) {
	m := newTestModel()
	m.activeView = viewSearch
	m.focus = focusPanel
	m.searchResults = []api.Track{{ID: "a", Title: "one"}}
	m.searching = true
	ctx := m.reqCtx("search")

	m.Update(key("esc"))

	if m.searching {
		t.Fatal("esc must clear searching when invalidating an in-flight search")
	}
	if ctx.Err() == nil {
		t.Fatal("esc must cancel the in-flight search lane context")
	}
}

// TestShortcutsBarUpdatesWhenSearchResultsChange: shortcutsKey must track
// whether searchResults is non-empty so "[esc] clear results" appears when
// results arrive and vanishes when cleared.
func TestShortcutsBarUpdatesWhenSearchResultsChange(t *testing.T) {
	m := newTestModel()
	m.activeView = viewSearch
	m.focus = focusPanel

	before := m.renderShortcutsBar(120)
	if strings.Contains(before, "clear results") {
		t.Fatalf("empty search should not show clear results: %q", before)
	}

	m.searchResults = []api.Track{{ID: "a", Title: "one"}}
	withResults := m.renderShortcutsBar(120)
	if !strings.Contains(withResults, "clear results") {
		t.Fatalf("non-empty search must show clear results (stale cache?): %q", withResults)
	}

	m.searchResults = nil
	afterClear := m.renderShortcutsBar(120)
	if strings.Contains(afterClear, "clear results") {
		t.Fatalf("cleared search must drop clear results (stale cache?): %q", afterClear)
	}
}
