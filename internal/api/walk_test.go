package api

import "testing"

// TestWalkRenderersVisitsEveryMatch: collapsing walkRenderers onto
// walkRenderersMulti must not lose matches, and the visit order must be stable.
func TestWalkRenderersVisitsEveryMatch(t *testing.T) {
	payload := map[string]any{
		"zShelf":   map[string]any{"row": map[string]any{"n": "z"}},
		"aShelf":   map[string]any{"row": map[string]any{"n": "a"}},
		"contents": []any{map[string]any{"row": map[string]any{"n": "1"}}, map[string]any{"row": map[string]any{"n": "2"}}},
	}
	want := "a12z" // aShelf, then contents in slice order, then zShelf
	for range 50 {
		got := ""
		walkRenderers(payload, "row", func(r map[string]any) { got += str(r["n"]) })
		if got != want {
			t.Fatalf("walkRenderers visited %q, want %q", got, want)
		}
	}
}

// TestFindBrowseIDRejectsEmpty: "" doubles as "not found", so a matching
// browseEndpoint with a blank id must not stop the descent.
func TestFindBrowseIDRejectsEmpty(t *testing.T) {
	payload := map[string]any{
		"aShelf": map[string]any{"browseEndpoint": map[string]any{"browseId": ""}},
		"bShelf": map[string]any{"browseEndpoint": map[string]any{"browseId": "MPREb1"}},
	}
	if got := findBrowseID(payload, func(map[string]any) bool { return true }); got != "MPREb1" {
		t.Fatalf("findBrowseID = %q, want MPREb1", got)
	}
}

// TestWalkRenderersUntilStops: the capped artist parsers rely on the early exit
// so a large page isn't walked to the end after the limit is reached.
func TestWalkRenderersUntilStops(t *testing.T) {
	payload := map[string]any{
		"contents": []any{
			map[string]any{"row": map[string]any{"n": "1"}},
			map[string]any{"row": map[string]any{"n": "2"}},
			map[string]any{"row": map[string]any{"n": "3"}},
		},
	}
	var got []string
	walkRenderersUntil(payload, "row", func(r map[string]any) bool {
		got = append(got, str(r["n"]))
		return len(got) < 2
	})
	if len(got) != 2 || got[0] != "1" || got[1] != "2" {
		t.Fatalf("walkRenderersUntil visited %v, want [1 2] and then stop", got)
	}
}

// TestForEachSortedOrder verifies the 0-, 1-, 2-, and 3+-key fast paths visit
// entries in exact lexicographical order and honor early exit.
func TestForEachSortedOrder(t *testing.T) {
	cases := []struct {
		name string
		m    map[string]any
		want string
	}{
		{"empty", map[string]any{}, ""},
		{"one", map[string]any{"b": "1"}, "b"},
		{"two", map[string]any{"z": "1", "a": "2"}, "az"},
		{"three", map[string]any{"c": "1", "a": "2", "b": "3"}, "abc"},
	}
	for _, tc := range cases {
		for range 50 {
			got := ""
			forEachSorted(tc.m, func(k string, _ any) bool {
				got += k
				return true
			})
			if got != tc.want {
				t.Fatalf("%s: visited %q, want %q", tc.name, got, tc.want)
			}
		}
	}
	visited := ""
	forEachSorted(map[string]any{"z": 1, "a": 2}, func(k string, _ any) bool {
		visited += k
		return false
	})
	if visited != "a" {
		t.Fatalf("early stop visited %q, want \"a\"", visited)
	}
}
