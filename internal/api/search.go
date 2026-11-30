package api

import (
	"context"
	"encoding/json"
	"strings"
)

// songsFilterParam restricts a YouTube Music search to the "Songs" tab — the
// official audio tracks (videoType ATV) rather than music videos (OMV), so the
// resolved stream is the clean song version, not a video edit/live/remix. This is
// the same opaque `params` value ytmusicapi uses for filter="songs".
const songsFilterParam = "EgWKAQIIAWoMEAMQBBAJEAUQChAV"

// SearchSongs is like Search but filters to the Songs tab, avoiding music-video
// results. Song rows are parsed here (rather than via extractTrack) because the
// Songs-tab flexColumn layout puts artist/album/duration in the second column.
func (c *Client) SearchSongs(ctx context.Context, query string) ([]Track, error) {
	tracks, _, err := c.SearchSongsPage(ctx, query, "")
	return tracks, err
}

// SearchSongsPage runs a Songs-tab search (continuation == "") or fetches the
// next page of an earlier one (continuation != "", the token from a prior call).
// It returns the page's tracks plus the token for the following page ("" when
// the results are exhausted), so callers can lazily load more.
func (c *Client) SearchSongsPage(ctx context.Context, query, continuation string) ([]Track, string, error) {
	payload := c.clientCtx()
	if continuation != "" {
		// The token already encodes the filtered search context, so query/params
		// are not resent.
		payload["continuation"] = continuation
	} else {
		payload["query"] = query
		payload["params"] = songsFilterParam
	}

	body, err := c.post(ctx, "search", payload)
	if err != nil {
		return nil, "", err
	}

	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, "", err
	}

	var tracks []Track
	seen := map[string]bool{}
	var modernTok, legacyTok string
	walkRenderersMulti(root, map[string]func(map[string]any){
		"musicResponsiveListItemRenderer": func(r map[string]any) {
			addTrack(extractSongRow(r), &tracks, seen)
		},
		"continuationCommand": func(cc map[string]any) {
			if modernTok == "" {
				modernTok = str(cc["token"])
			}
		},
		"nextContinuationData": func(nc map[string]any) {
			if legacyTok == "" {
				legacyTok = str(nc["continuation"])
			}
		},
	})
	tok := modernTok
	if tok == "" {
		tok = legacyTok
	}
	return CleanTracks(tracks), tok, nil
}

// findSearchContinuation locates the token for the next page of results. Modern
// Innertube responses carry it in a continuationCommand; older shelf layouts use
// nextContinuationData. Returns "" when there is no further page.
func findSearchContinuation(node any) string {
	var tok string
	walkFirst(node, func(m map[string]any) bool {
		if cc, ok := m["continuationCommand"].(map[string]any); ok {
			tok = str(cc["token"])
		}
		if tok == "" {
			if nc, ok := m["nextContinuationData"].(map[string]any); ok {
				tok = str(nc["continuation"])
			}
		}
		return tok != ""
	})
	return tok
}

// extractSongRow parses a search "Songs" row. flexColumn[0] is the title (and may
// carry the watch endpoint); flexColumn[1] is "Artist • Album • Duration" (some
// rows omit the album). The videoId is most reliably in playlistItemData.
func extractSongRow(r map[string]any) Track {
	var t Track
	t.ID = str(dig(r, "playlistItemData", "videoId"))

	byline := flexRuns(r, 1)

	if titleRuns := flexRuns(r, 0); len(titleRuns) > 0 {
		t.Title = str(dig(titleRuns[0], "text"))
		if t.ID == "" {
			t.ID = str(dig(titleRuns[0], "navigationEndpoint", "watchEndpoint", "videoId"))
		}
	}

	// The album run links the album page — keep its browse id so "open album"
	// can browse directly instead of relying on search (which can't find some
	// albums, e.g. deluxe editions, by name).
	t.AlbumID = firstAlbumID(byline)

	// Second column: "•"-separated groups are Artist(s) [, Album][, Duration].
	// Grouping on "•" (rather than flat extractTexts) keeps multi-artist runs
	// like "Artist A", " & ", "Artist B" together instead of leaking "&" into
	// the album slot. The trailing group is the duration only when it reads as
	// one; otherwise it is the album.
	groups := bylineGroups(byline)
	if len(groups) > 0 {
		t.Artist = strings.TrimSpace(groups[0])
	}
	if len(groups) > 1 {
		if last := strings.TrimSpace(groups[len(groups)-1]); durationRe.MatchString(last) {
			t.Duration = last
			if len(groups) > 2 {
				t.Album = strings.TrimSpace(groups[1])
			}
		} else {
			t.Album = strings.TrimSpace(groups[1])
		}
	}

	if t.ID == "" {
		t.ID = str(dig(r, "overlay", "musicItemThumbnailOverlayRenderer", "content",
			"musicPlayButtonRenderer", "playNavigationEndpoint", "watchEndpoint", "videoId"))
	}
	return t
}
