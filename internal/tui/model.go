package tui

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/Gigoo25/youtube-music-tui/internal/api"
	"github.com/Gigoo25/youtube-music-tui/internal/config"
	"github.com/Gigoo25/youtube-music-tui/internal/player"
)

type view int

const (
	viewHome view = iota
	viewSearch
	viewQueue
	viewFavorites
	viewHistory
	viewAlbum
	viewArtist
	viewGenres
	viewHelp
	viewPlaylists
	viewPlaylistDetail // tracks of one saved playlist (contextual, from Playlists)
	viewPlaylistPick   // "add track to playlist" picker (contextual, from any track list)
)

type repeatMode int

const (
	repeatOff repeatMode = iota
	repeatAll
	repeatOne
)

type focusArea int

const (
	focusSidebar focusArea = iota
	focusPanel
)

// navEntry is a single Quick Links sidebar item.
type navEntry struct {
	label string
	view  view
}

// navEntries lists the sidebar Quick Links in display order. The selected
// entry stays in sync with activeView.
var navEntries = []navEntry{
	{"Home", viewHome},
	{"Search", viewSearch},
	{"Queue", viewQueue},
	{"Favorites", viewFavorites},
	{"History", viewHistory},
	{"Playlists", viewPlaylists},
	{"Help", viewHelp},
}

// navIndexOf returns the sidebar index for a view (0 if not found).
func navIndexOf(v view) int {
	for i, e := range navEntries {
		if e.view == v {
			return i
		}
	}
	return 0
}

type model struct {
	player *player.Player
	cfg    *config.Config
	api    *api.Client
	mpris  *mprisServer // in-process MPRIS server; nil if the session bus is unavailable

	// apiCancel holds the cancel func of the request in flight in each API lane
	// (see reqCtx), so a superseded one can be dropped.
	apiCancel map[string]context.CancelFunc

	activeView  view
	focus       focusArea
	navCursor   int
	width       int
	height      int
	viewportH   int  // visible list height (set during render), for page scrolling
	pendingG    bool // first 'g' of a 'gg' (go-to-top) chord was pressed
	themeIdx    int  // index into themes of the active color theme
	genreCursor int  // selection in the random genre picker

	// home (drop-in view): Listen Again (from local history) + Quick Picks
	// (related to most-recent play, falling back to Trending). The cursor spans
	// both sections as one flat list.
	homeListenAgain []api.Track
	homeQuickPicks  []api.Track
	homeCursor      int
	homeQPLoading   bool
	homeQPErr       string
	homeQPAt        time.Time // last Quick Picks fetch, for the retry cooldown
	helpCursor      int       // help screen scroll offset (the only scroll with no visible cursor)

	// artist view (top songs + albums for an artist) — contextual like album view
	artistName    string
	artistSongs   []api.Track
	artistAlbums  []api.AlbumRef
	artistCursor  int // spans songs then albums
	artistLoading bool
	artistErr     string
	artistGen     int // bumped per artist load; a slow older response must not clobber a newer one

	// search (global YouTube Music search — its own view)
	searchInput        textinput.Model
	searchTyping       bool // true = editing query; false = browsing results
	searching          bool
	searchGen          int    // bumped per search; a slow older response must not clobber a newer one
	randomGen          int    // epoch for random-genre searches; a stale result must not hijack playback
	searchContinuation string // token for the next page of results ("" = none / exhausted)
	searchMoreLoading  bool   // a load-more page request is in flight
	searchResults      []api.Track
	searchCursor       int

	// playlists (saved locally; a Quick Links view)
	playlistCursor int

	// playlist detail / add-to-playlist picker state.
	openPlaylist   string    // name of the playlist shown in viewPlaylistDetail
	plDetailCursor int       // cursor within that playlist's tracks
	pickTrack      api.Track // track pending "add to playlist"
	pickCursor     int       // cursor in the picker (len(playlists) = "new playlist…")
	pickPrev       view      // view to return to when the picker closes

	// naming overlay: capturing a name for "save queue as playlist" or, when
	// nameTrack is set, "new playlist for this track".
	nameTrack     *api.Track
	naming        bool
	playlistInput textinput.Model

	// pending confirmation for a destructive action: while confirmFn is non-nil
	// the next key either confirms (y) or cancels (anything else).
	confirmPrompt string
	confirmFn     func()

	// local filter ("/"): narrows the CURRENT pane's list in-memory. filtering =
	// editing the query; filter != "" = an applied filter being browsed.
	filterInput textinput.Model
	filtering   bool
	filter      string

	// queue
	queue       []api.Track
	queueCursor int
	queuePos    int
	shuffle     bool
	repeat      repeatMode

	// shuffleNextID is the pre-rolled next shuffle pick, prefetched like the
	// sequential next tracks so a shuffle advance is a cache hit.
	shuffleNextID string
	// aheadSeed/aheadTracks: the auto-continue batch fetched while the queue's
	// last track (aheadSeed) plays, held back until the queue actually runs out.
	aheadSeed   string
	aheadTracks []api.Track

	// favorites
	favCursor int

	// history
	historyCursor int

	// album view (the album a track belongs to)
	albumTracks  []api.Track
	albumCursor  int
	albumTitle   string
	albumLoading bool
	albumErr     string
	albumGen     int    // bumped per album load; a slow older response must not clobber a newer one
	viewStack    []view // return path for contextual views (album/artist/genres)

	// player snapshot (refreshed each tick)
	playerState player.State
	current     api.Track // the track currently loaded (value copy, not a slice ptr)
	hasCurrent  bool

	// playback robustness (see handlePlaybackFailure / watchdogCheck)
	pendingSeek      float64   // resume position to apply once a reloaded track is playing
	retryID          string    // track id the retry budget applies to
	retries          int       // failed attempts for retryID since it last played cleanly
	retryFrom        float64   // position the last retry resumed at; progress is measured from here
	consecutiveSkips int       // failure-skips since the last clean play (breaks repeat-all offline loops)
	stallPos         float64   // last observed position (stall watchdog)
	stallAt          time.Time // when stallPos last advanced

	// transient status line (auto-clears after statusTTL)
	status    string
	statusErr bool
	statusAt  time.Time

	// render caches: rebuilt only when their input key changes (sidebar and
	// shortcuts bar are otherwise re-rendered from scratch every frame)
	sbKey   sidebarKey
	sbCache string
	scKey   shortcutsKey
	scCache string

	// mouse: geometry of the last frame, which list item each panel body line
	// shows (-1 = none; see hit), and the previous click for double-clicks.
	lay       layout
	panelHits []int
	click     lastClick

	// debounced config persistence: mutations mark dirty; the tick flushes after
	// configSaveDelay so favoriting/queue churn doesn't re-marshal+write on every
	// action. main.go does a final Save() on exit, so nothing is lost on quit.
	cfgDirty   bool
	cfgDirtyAt time.Time
}

// configSaveDelay is how long config changes are batched before being written.
const configSaveDelay = 3 * time.Second

// markConfigDirty flags the in-memory config for a debounced disk write. The
// actual Save happens in the tick handler (the single Update goroutine).
func (m *model) markConfigDirty() {
	if !m.cfgDirty {
		m.cfgDirty = true
		m.cfgDirtyAt = time.Now()
	}
}

// statusTTL is how long a transient status message stays on screen.
const statusTTL = 5 * time.Second

type searchDoneMsg struct {
	tracks []api.Track
	next   string // continuation token for the next page
	gen    int    // searchGen at dispatch; stale responses are dropped
	err    error
}

// searchMoreMsg carries an appended page of search results (load-more).
type searchMoreMsg struct {
	tracks []api.Track
	next   string
	token  string // the token this page was fetched with, restored on error so retry works
	gen    int
	err    error
}

type tickMsg time.Time

type randomDoneMsg struct {
	tracks []api.Track
	gen    int
	err    error
}

type radioDoneMsg struct {
	tracks []api.Track
	seed   string // m.current.ID at dispatch; a changed current track drops the response
	err    error
}

// autoAheadMsg carries the auto-continue batch fetched ahead of the queue
// running out (see autoContinueAhead). It is held, not queued or played.
type autoAheadMsg struct {
	tracks []api.Track
	seed   string
	err    error
}

// playerEventMsg is sent by the player (via SetNotify) when a track ends or
// playback fails, so the queue reacts without waiting for the next tick.
type playerEventMsg struct{}

// PlayerNotify builds the player's SetNotify callback, delivering playerEventMsg
// into the bubbletea loop via send (Program.Send).
func PlayerNotify(send func(tea.Msg)) func() {
	return func() { send(playerEventMsg{}) }
}

// autoContinueMsg carries radio tracks fetched to keep playback going after the
// queue ran out (auto-continue). Unlike radioDoneMsg it resumes playback.
type autoContinueMsg struct {
	tracks []api.Track
	seed   string // current.ID at dispatch; stale responses are dropped
	err    error
}

type albumDoneMsg struct {
	tracks []api.Track
	title  string
	gen    int // albumGen at dispatch; stale responses are dropped
	err    error
}

type homeQuickPicksMsg struct {
	tracks []api.Track
	err    error
}

type artistDoneMsg struct {
	res api.ArtistResult
	gen int // artistGen at dispatch; stale responses are dropped
	err error
}

// randomSeeds drive the "play random" feature (z): a random seed is searched
// and a random result is played. No extra API endpoint required.
var randomSeeds = []string{
	"lofi", "rock", "jazz", "pop hits", "electronic", "hip hop",
	"classical", "indie", "chill", "80s", "90s", "metal", "r&b", "funk",
}

func New(p *player.Player, cfg *config.Config) *model {
	ti := textinput.New()
	ti.Placeholder = "Search YouTube Music..."
	ti.CharLimit = 200

	fi := textinput.New()
	fi.Placeholder = "filter…"
	fi.CharLimit = 100

	pi := textinput.New()
	pi.Placeholder = "playlist name"
	pi.CharLimit = 80

	client := api.NewClient()
	client.SetTimeout(api.RequestTimeout)

	// A colors.json next to config.json (e.g. generated by a dotfiles setup
	// from the desktop palette) becomes the "desktop" theme and is selected at
	// startup, so the managed palette wins over the saved choice. Cycling with
	// the theme key still works for the session.
	fromFile := false
	if t, ok := loadThemeFile(config.ColorsPath()); ok {
		themes = withDesktopTheme(themes, t)
		fromFile = true
	}

	// Otherwise restore the saved color theme (default to the first if
	// unset/unknown).
	themeIdx := 0
	if i := themeIndex(cfg.Theme); !fromFile && i >= 0 {
		themeIdx = i
	}
	applyTheme(themes[themeIdx])

	m := &model{
		player:        p,
		cfg:           cfg,
		api:           client,
		apiCancel:     map[string]context.CancelFunc{},
		activeView:    viewHome,
		focus:         focusPanel,
		navCursor:     navIndexOf(viewHome),
		searchInput:   ti,
		filterInput:   fi,
		playlistInput: pi,
		searchTyping:  false,
		themeIdx:      themeIdx,
		playerState:   player.State{Volume: min(max(cfg.Volume, 0), 150)},
	}
	m.restoreSession()
	return m
}

// reqCtx returns the context for an API request in the given lane, cancelling
// whatever request was already running in that lane. Superseding a search or an
// album load otherwise leaves the old request holding its socket for the whole
// RequestTimeout.
func (m *model) reqCtx(lane string) context.Context {
	if cancel := m.apiCancel[lane]; cancel != nil {
		cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.apiCancel[lane] = cancel
	return ctx
}

// restoreSession reloads the queue and playback toggles saved on last exit. The
// queue is copied (not aliased) and playback is left stopped — the user resumes
// with Enter/p on the queue, so a launch never starts audio unprompted.
func (m *model) restoreSession() {
	if len(m.cfg.Queue) > 0 {
		m.queue = append([]api.Track(nil), m.cfg.Queue...)
		m.queuePos = m.cfg.QueuePos
		if m.queuePos < 0 || m.queuePos >= len(m.queue) {
			m.queuePos = 0
		}
		m.queueCursor = m.queuePos // land the cursor on the track that was playing
	}
	m.shuffle = m.cfg.Shuffle
	if m.cfg.Repeat >= int(repeatOff) && m.cfg.Repeat <= int(repeatOne) {
		m.repeat = repeatMode(m.cfg.Repeat)
	}
}

// maxSaveQueue caps the persisted queue the way maxHistory caps history: an
// auto-continue session grows the live queue without bound, and the whole thing
// is re-marshalled on every debounced save.
const maxSaveQueue = 500

// SnapshotSession copies the live session state into the config so the next
// launch can restore it. Exported so main.go can call it on the final model
// before the exit Save (the model holds the only authoritative queue).
func (m *model) SnapshotSession() {
	q, pos := m.queue, m.queuePos
	if len(q) > maxSaveQueue {
		// Keep a window around the playing track so resume lands on the same song.
		start := pos - maxSaveQueue/2
		if start < 0 {
			start = 0
		}
		if start+maxSaveQueue > len(q) {
			start = len(q) - maxSaveQueue
		}
		q, pos = q[start:start+maxSaveQueue], pos-start
	}
	m.cfg.Queue = q
	m.cfg.QueuePos = pos
	m.cfg.Shuffle = m.shuffle
	m.cfg.Repeat = int(m.repeat)
	// Volume lives on the player, so this is the single place it reaches the
	// config (the debounced mid-session save used to persist a stale value).
	if m.player != nil {
		m.cfg.Volume = m.player.State().Volume
	}
}

// cycleTheme advances to the next color theme, persists it, and invalidates the
// render caches so re-themed styles take effect immediately.
func (m *model) cycleTheme() {
	m.themeIdx = (m.themeIdx + 1) % len(themes)
	t := themes[m.themeIdx]
	applyTheme(t)
	m.cfg.Theme = t.name
	m.markConfigDirty()
	m.sbCache, m.scCache = "", "" // cached sidebar/shortcuts use the old palette
	m.setStatus("theme: " + t.name)
}

func (m *model) Init() tea.Cmd {
	// Drop into Home: Listen Again is built synchronously from history; Quick
	// Picks loads asynchronously.
	m.refreshListenAgain()
	if len(m.queue) > 0 {
		m.setStatus(fmt.Sprintf("restored %d queued tracks — press space to resume", len(m.queue)))
		// Warm the track a space-press will resume: prefetching only resolves a
		// URL, it never starts audio, so launch → play stays instant.
		if m.player != nil {
			idx := m.queuePos
			if idx < 0 || idx >= len(m.queue) {
				idx = 0
			}
			m.player.Prefetch(m.queue[idx].ID)
		}
	}
	return tea.Batch(
		textinput.Blink,
		m.nextTick(),
		m.loadHomeQuickPicks(),
	)
}

func tickEvery(d time.Duration) tea.Cmd {
	return tea.Tick(d, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

// nextTick schedules the player-snapshot refresh. Fast cadence only while a track
// is actively playing (so the progress bar advances smoothly); backs off when idle
// or paused to cut steady-state wakeups ~4x.
func (m *model) nextTick() tea.Cmd {
	if m.hasCurrent && !m.playerState.Paused {
		return tickEvery(500 * time.Millisecond)
	}
	return tickEvery(2 * time.Second)
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil

	case playerEventMsg:
		cmds := m.pollPlayer()
		m.pushMPRIS()
		return m, tea.Batch(cmds...)

	case tickMsg:
		cmds := m.pollPlayer()
		if c := m.autoContinueAhead(); c != nil {
			cmds = append(cmds, c)
		}
		// A track that has played cleanly for a while earns its retry budget
		// back (so one hiccup an hour ago doesn't turn the next into a skip).
		// Measured from where the retry resumed: a mid-track retry seeks straight
		// past 30s, and counting that as clean play would retry the same failure
		// forever instead of ever skipping.
		if m.retries > 0 && m.hasCurrent && m.current.ID == m.retryID && m.playerState.Position > m.retryFrom+30 {
			m.retries = 0
		}
		if m.consecutiveSkips > 0 && m.hasCurrent && !m.playerState.Loading && m.playerState.Position > 5 {
			m.consecutiveSkips = 0
		}
		if c := m.watchdogCheck(); c != nil {
			cmds = append(cmds, c)
		}
		// Apply a deferred resume-seek once the reloaded track is actually up.
		if m.pendingSeek > 0 && m.hasCurrent && !m.playerState.Loading && m.playerState.Duration > 0 {
			if m.pendingSeek < m.playerState.Duration-2 {
				m.player.SeekAbs(m.pendingSeek)
			}
			m.pendingSeek = 0
		}
		// Auto-clear a transient status message once it has been shown long enough.
		if m.status != "" && time.Since(m.statusAt) >= statusTTL {
			m.status = ""
			m.statusErr = false
		}
		// Flush any debounced config changes (capturing the live queue too, so a
		// crash keeps a recent session, not just a clean exit).
		if m.cfgDirty && time.Since(m.cfgDirtyAt) >= configSaveDelay {
			m.SnapshotSession()
			if err := m.cfg.Save(); err != nil {
				m.setError("config save failed: " + err.Error())
			}
			m.cfgDirty = false
		}
		// Quick Picks is otherwise fetched once at startup: retry slowly while the
		// user is looking at Home so a launch without network isn't broken for the
		// whole session.
		if m.activeView == viewHome && !m.homeQPLoading && m.homeQPErr != "" &&
			time.Since(m.homeQPAt) >= 30*time.Second {
			cmds = append(cmds, m.loadHomeQuickPicks())
		}
		m.pushMPRIS()
		cmds = append(cmds, m.nextTick())
		return m, tea.Batch(cmds...)

	case mprisActionMsg:
		return m.handleMPRISAction(msg.action)

	case mprisSeekMsg:
		// Refresh first: the cached snapshot is up to a tick (2s when idle) old,
		// and the position reported to D-Bus is pre-seek + offset.
		m.playerState = m.player.State()
		m.player.Seek(float64(msg.offsetUS) / 1e6)
		if m.mpris != nil {
			target := max(int64(m.playerState.Position*1e6)+msg.offsetUS, 0)
			if m.playerState.Duration > 0 {
				target = min(target, int64(m.playerState.Duration*1e6))
			}
			m.mpris.Seeked(target)
		}
		return m, nil

	case mprisSetPosMsg:
		// Per MPRIS spec, ignore negative positions or positions past the track length.
		if msg.posUS < 0 || (m.playerState.Duration > 0 && float64(msg.posUS)/1e6 > m.playerState.Duration) {
			return m, nil
		}
		m.player.SeekAbs(float64(msg.posUS) / 1e6)
		if m.mpris != nil {
			m.mpris.Seeked(msg.posUS)
		}
		return m, nil

	case mprisSetVolMsg:
		// The player clamps to 0–150; mirror that so the bar never shows a level
		// mpv refused.
		vol := min(max(msg.level*100, 0), 150)
		m.player.SetVolume(vol)
		m.playerState.Volume = vol // don't let the shortcuts bar lag a tick behind
		return m, nil

	case autoAheadMsg:
		if msg.seed != m.aheadSeed || msg.err != nil {
			// Stale, or failed: aheadSeed stays set so the tick doesn't refetch,
			// and running out of queue falls back to a live fetch.
			return m, nil
		}
		m.aheadTracks = nil
		for _, t := range msg.tracks {
			if t.ID != "" && t.ID != msg.seed {
				m.aheadTracks = append(m.aheadTracks, t)
			}
		}
		// Warm the track that will play first (appendNew skips queued ids).
		for _, t := range m.aheadTracks {
			if m.queueIndexOf(t.ID) < 0 {
				if m.player != nil {
					m.player.Prefetch(t.ID)
				}
				break
			}
		}
		return m, nil

	case autoContinueMsg:
		if !m.hasCurrent || m.current.ID != msg.seed {
			return m, nil // the user started something else while the request was in flight
		}
		if superseded(msg.err) {
			// A second advance (n pressed again) replaced this fetch with one for the
			// same seed. Clearing hasCurrent here would make that one drop its result.
			return m, nil
		}
		if msg.err != nil {
			if m.queuePos+1 < len(m.queue) {
				m.playAt(m.queuePos + 1) // queued while the fetch was in flight
				return m, nil
			}
			// Nothing is playing any more; hasCurrent was only held true so the
			// seed survived the fetch.
			m.hasCurrent = false
			m.setError("auto-continue failed: " + msg.err.Error())
			return m, nil
		}
		m.continueWith(msg.tracks, msg.seed)
		// No nextTick here: the tick handler already re-arms the chain, and a
		// second one would double every wakeup for the rest of the session.
		return m, nil

	case randomDoneMsg:
		if msg.gen != m.randomGen {
			return m, nil // the user asked for something else while this was in flight
		}
		tracks := msg.tracks // SearchSongs already cleans at the API boundary
		if msg.err != nil {
			m.setError("random failed: " + msg.err.Error())
		} else if len(tracks) == 0 {
			m.setError("no random track found")
		} else {
			m.playNow(tracks[rand.Intn(len(tracks))])
		}
		return m, nil

	case radioDoneMsg:
		if !m.hasCurrent || msg.seed != m.current.ID {
			return m, nil // the seed track changed while the request was in flight
		}
		if superseded(msg.err) {
			return m, nil // R pressed again: the newer request for this seed reports
		}
		if msg.err != nil {
			m.setError("radio failed: " + msg.err.Error())
		} else if len(msg.tracks) == 0 {
			m.setError("no related tracks found")
		} else if added := m.startRadioQueue(msg.tracks); added > 0 {
			m.setStatus(fmt.Sprintf("radio: %d tracks", added))
		} else {
			m.setStatus("radio: no new tracks found")
		}
		return m, nil

	case albumDoneMsg:
		if msg.gen != m.albumGen {
			return m, nil // a newer album load superseded this response
		}
		m.albumLoading = false
		if msg.err != nil {
			m.albumErr = msg.err.Error()
		} else {
			m.albumErr = ""
			m.albumTracks = msg.tracks
			if msg.title != "" {
				m.albumTitle = msg.title
			}
			if len(msg.tracks) == 0 {
				m.setStatus("album not found")
			}
		}
		return m, nil

	case homeQuickPicksMsg:
		if superseded(msg.err) {
			return m, nil // a newer Quick Picks load cancelled this one and owns the state
		}
		m.homeQPLoading = false
		if msg.err != nil {
			m.homeQPErr = msg.err.Error()
		} else {
			m.homeQPErr = ""
			m.homeQuickPicks = msg.tracks
		}
		// homeLen() is filter-relative to whatever view is active, which may not be
		// Home right now; activateView re-clamps on the way back in.
		if m.activeView == viewHome && m.homeCursor >= m.homeLen() {
			m.homeCursor = max(0, m.homeLen()-1)
		}
		return m, nil

	case artistDoneMsg:
		if msg.gen != m.artistGen {
			return m, nil // a newer artist load superseded this response
		}
		m.artistLoading = false
		if msg.err != nil {
			m.artistErr = msg.err.Error()
		} else {
			m.artistErr = ""
			if msg.res.Name != "" {
				m.artistName = msg.res.Name
			}
			m.artistSongs = msg.res.Songs
			m.artistAlbums = msg.res.Albums
			if len(m.artistSongs) == 0 && len(m.artistAlbums) == 0 {
				m.setStatus("artist not found")
			}
		}
		m.artistCursor = 0
		return m, nil

	case searchDoneMsg:
		if msg.gen != m.searchGen {
			return m, nil // a newer search superseded this response
		}
		m.searching = false
		if msg.err != nil {
			m.setError("search failed: " + msg.err.Error())
		} else {
			m.searchResults = msg.tracks // SearchSongsPage already cleans
			m.searchContinuation = msg.next
			m.searchCursor = 0
			if len(msg.tracks) == 0 {
				m.setStatus("no results")
			} else {
				m.setStatus(fmt.Sprintf("%d results", len(msg.tracks)))
			}
		}
		return m, nil

	case searchMoreMsg:
		if msg.gen != m.searchGen {
			return m, nil // a newer search replaced the list this page belonged to
		}
		m.searchMoreLoading = false
		if msg.err != nil {
			// Restore the consumed token so scrolling down retries the page —
			// otherwise one transient failure would end pagination for this search.
			m.searchContinuation = msg.token
			m.setError("load more failed: " + msg.err.Error())
			return m, nil
		}
		// Append the new page, skipping ids already shown.
		seen := make(map[string]bool, len(m.searchResults))
		for _, t := range m.searchResults {
			seen[t.ID] = true
		}
		for _, t := range msg.tracks {
			if t.ID != "" && !seen[t.ID] {
				m.searchResults = append(m.searchResults, t)
				seen[t.ID] = true
			}
		}
		m.searchContinuation = msg.next
		m.setStatus(fmt.Sprintf("%d results", len(m.searchResults)))
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)

	case tea.MouseMsg:
		return m.handleMouse(msg)
	}

	// Forward any other message to the active text input (e.g. paste, cursor
	// blink) so its cursor animates.
	if m.typing() {
		var cmd tea.Cmd
		m.searchInput, cmd = m.searchInput.Update(msg)
		return m, cmd
	}
	if m.naming {
		var cmd tea.Cmd
		m.playlistInput, cmd = m.playlistInput.Update(msg)
		return m, cmd
	}
	if m.filtering {
		var cmd tea.Cmd
		m.filterInput, cmd = m.filterInput.Update(msg)
		return m, cmd
	}
	return m, nil
}

// typing reports whether the user is actively editing the search query.
func (m *model) typing() bool {
	return m.activeView == viewSearch && m.searchTyping
}

// ── Local filter ──

// filterableView reports whether the active view has a list the "/" filter
// applies to.
func (m *model) filterableView() bool {
	switch m.activeView {
	case viewHome, viewQueue, viewFavorites, viewHistory,
		viewAlbum, viewArtist, viewPlaylistDetail:
		return true
	}
	return false
}

// filterActive reports whether a filter query is currently shaping the list.
func (m *model) filterActive() bool {
	return m.filter != "" && m.filterableView()
}

// matchStr reports whether s contains q. q must already be lower-cased: the
// callers below lower the filter query once per list, not once per track field.
func matchStr(s, q string) bool {
	return strings.Contains(strings.ToLower(s), q)
}

func matchTrack(t api.Track, q string) bool {
	return matchStr(t.Title, q) || matchStr(t.Artist, q)
}

// filt returns src filtered by the active query (or src unchanged when no filter).
func (m *model) filt(src []api.Track) []api.Track {
	if !m.filterActive() {
		return src
	}
	q := strings.ToLower(m.filter)
	out := make([]api.Track, 0, len(src))
	for _, t := range src {
		if matchTrack(t, q) {
			out = append(out, t)
		}
	}
	return out
}

// filtAlbums is filt for album refs (matches title/artist).
func (m *model) filtAlbums(src []api.AlbumRef) []api.AlbumRef {
	if !m.filterActive() {
		return src
	}
	q := strings.ToLower(m.filter)
	out := make([]api.AlbumRef, 0, len(src))
	for _, a := range src {
		if matchStr(a.Title, q) || matchStr(a.Artist, q) {
			out = append(out, a)
		}
	}
	return out
}

// filtHistory is filt for history entries.
func (m *model) filtHistory(src []config.HistoryEntry) []config.HistoryEntry {
	if !m.filterActive() {
		return src
	}
	q := strings.ToLower(m.filter)
	out := make([]config.HistoryEntry, 0, len(src))
	for _, e := range src {
		if matchTrack(e.Track, q) {
			out = append(out, e)
		}
	}
	return out
}

// trackVisibleIndices maps filtered positions back to original indices in src —
// needed by views with positional semantics (Queue removal, Album/Artist
// "play from here").
func (m *model) trackVisibleIndices(src []api.Track) []int {
	out := make([]int, 0, len(src))
	active := m.filterActive()
	q := strings.ToLower(m.filter)
	for i, t := range src {
		if !active || matchTrack(t, q) {
			out = append(out, i)
		}
	}
	return out
}

// activeCursorPtr returns a pointer to the active view's list cursor, or nil.
func (m *model) activeCursorPtr() *int {
	switch m.activeView {
	case viewHome:
		return &m.homeCursor
	case viewQueue:
		return &m.queueCursor
	case viewFavorites:
		return &m.favCursor
	case viewHistory:
		return &m.historyCursor
	case viewAlbum:
		return &m.albumCursor
	case viewArtist:
		return &m.artistCursor
	case viewPlaylists:
		return &m.playlistCursor
	case viewPlaylistDetail:
		return &m.plDetailCursor
	}
	return nil
}

// countTracks/countAlbums/countHistory count items matching the active filter
// without allocating a filtered slice.
func (m *model) countTracks(src []api.Track) int {
	if !m.filterActive() {
		return len(src)
	}
	q := strings.ToLower(m.filter)
	n := 0
	for _, t := range src {
		if matchTrack(t, q) {
			n++
		}
	}
	return n
}

func (m *model) countAlbums(src []api.AlbumRef) int {
	if !m.filterActive() {
		return len(src)
	}
	q := strings.ToLower(m.filter)
	n := 0
	for _, a := range src {
		if matchStr(a.Title, q) || matchStr(a.Artist, q) {
			n++
		}
	}
	return n
}

func (m *model) countHistory(src []config.HistoryEntry) int {
	if !m.filterActive() {
		return len(src)
	}
	q := strings.ToLower(m.filter)
	n := 0
	for _, e := range src {
		if matchTrack(e.Track, q) {
			n++
		}
	}
	return n
}

// activeFilteredLen is the number of rows currently selectable in the active view
// under the live filter.
func (m *model) activeFilteredLen() int {
	switch m.activeView {
	case viewHome:
		return m.countTracks(m.homeListenAgain) + m.countTracks(m.homeQuickPicks)
	case viewQueue:
		return m.countTracks(m.queue)
	case viewFavorites:
		return m.countTracks(m.cfg.Favorites)
	case viewHistory:
		return m.countHistory(m.cfg.History)
	case viewAlbum:
		return m.countTracks(m.albumTracks)
	case viewArtist:
		return m.countTracks(m.artistSongs) + m.countAlbums(m.artistAlbums)
	case viewPlaylists:
		return len(m.cfg.Playlists)
	case viewPlaylistDetail:
		if pl := m.cfg.PlaylistByName(m.openPlaylist); pl != nil {
			return m.countTracks(pl.Tracks)
		}
		return 0
	}
	return 0
}

// clampActiveCursor keeps the active view's cursor within the filtered list.
func (m *model) clampActiveCursor() {
	cp := m.activeCursorPtr()
	if cp == nil {
		return
	}
	n := m.activeFilteredLen()
	if *cp >= n {
		*cp = max(0, n-1)
	}
	if *cp < 0 {
		*cp = 0
	}
}

// clearFilterKeepSelection drops the filter while the user stays in the view,
// moving the cursor from its filtered row to the same item in the full list so
// esc doesn't throw away their place. A filter matching nothing lands on 0.
func (m *model) clearFilterKeepSelection() {
	cp := m.activeCursorPtr()
	idx := 0
	if cp != nil {
		if vis := m.visibleIndices(); *cp >= 0 && *cp < len(vis) {
			idx = vis[*cp]
		}
	}
	m.clearFilter()
	if cp != nil {
		*cp = idx
		m.clampActiveCursor()
	}
}

// visibleIndices maps each filtered row of the active view to its index in the
// unfiltered list (flat across sections for Home and Artist) — the inverse of
// what the filter hides.
func (m *model) visibleIndices() []int {
	switch m.activeView {
	case viewHome:
		out := m.trackVisibleIndices(m.homeListenAgain)
		for _, i := range m.trackVisibleIndices(m.homeQuickPicks) {
			out = append(out, len(m.homeListenAgain)+i)
		}
		return out
	case viewQueue:
		return m.trackVisibleIndices(m.queue)
	case viewFavorites:
		return m.trackVisibleIndices(m.cfg.Favorites)
	case viewHistory:
		q := strings.ToLower(m.filter)
		var out []int
		for i, e := range m.cfg.History {
			if !m.filterActive() || matchTrack(e.Track, q) {
				out = append(out, i)
			}
		}
		return out
	case viewAlbum:
		return m.trackVisibleIndices(m.albumTracks)
	case viewArtist:
		out := m.trackVisibleIndices(m.artistSongs)
		q := strings.ToLower(m.filter)
		for i, a := range m.artistAlbums {
			if !m.filterActive() || matchStr(a.Title, q) || matchStr(a.Artist, q) {
				out = append(out, len(m.artistSongs)+i)
			}
		}
		return out
	case viewPlaylistDetail:
		if pl := m.cfg.PlaylistByName(m.openPlaylist); pl != nil {
			return m.trackVisibleIndices(pl.Tracks)
		}
	}
	return nil
}

// clearFilter drops any active filter (called when leaving a view).
func (m *model) clearFilter() {
	m.filter = ""
	m.filtering = false
	m.filterInput.SetValue("")
	m.filterInput.Blur()
}

func (m *model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// ctrl+c always quits, even while typing.
	if msg.String() == "ctrl+c" {
		return m, tea.Quit
	}

	// A pending destructive-action confirmation captures the next key: y runs
	// the action, anything else cancels.
	if m.confirmFn != nil {
		fn, prompt := m.confirmFn, m.confirmPrompt
		m.confirmFn = nil
		m.confirmPrompt = ""
		if s := msg.String(); s == "y" || s == "Y" {
			fn()
		} else {
			m.setStatus("cancelled: " + prompt)
		}
		return m, nil
	}

	// Naming overlay (save queue as playlist) owns the keyboard until confirmed.
	if m.naming {
		switch msg.String() {
		case "enter":
			name := strings.TrimSpace(m.playlistInput.Value())
			if name == "" {
				// Stay in the overlay so the user can just type a name — tearing it
				// down here would also discard the track being added.
				m.setError("playlist name cannot be empty")
				return m, nil
			}
			m.naming = false
			m.playlistInput.Blur()
			if t := m.nameTrack; t != nil {
				m.nameTrack = nil
				if m.cfg.AddToPlaylist(name, *t) {
					m.setStatus(fmt.Sprintf("added %q to playlist %q", t.Title, name))
				} else {
					m.setStatus(fmt.Sprintf("%q is already in playlist %q", t.Title, name))
				}
				m.markConfigDirty()
				return m, nil
			}
			// Saving over an existing playlist destroys it — confirm first, the
			// same way deleting one does.
			if m.cfg.PlaylistByName(name) != nil {
				n, q := name, m.queue
				m.confirmPrompt = fmt.Sprintf("replace playlist %q with the queue (%d tracks)?", n, len(q))
				m.confirmFn = func() {
					m.cfg.SavePlaylist(n, q)
					m.markConfigDirty()
					m.clampActiveCursor()
					m.setStatus(fmt.Sprintf("saved playlist %q (%d tracks)", n, len(q)))
				}
				return m, nil
			}
			m.cfg.SavePlaylist(name, m.queue)
			m.markConfigDirty()
			m.setStatus(fmt.Sprintf("saved playlist %q (%d tracks)", name, len(m.queue)))
			return m, nil
		case "esc":
			m.naming = false
			m.nameTrack = nil
			m.playlistInput.Blur()
			m.playlistInput.SetValue("")
			return m, nil
		}
		var cmd tea.Cmd
		m.playlistInput, cmd = m.playlistInput.Update(msg)
		return m, cmd
	}

	// While typing in the search box, the input owns the keyboard except for
	// the explicit control keys handled here.
	if m.typing() {
		switch msg.String() {
		case "enter":
			query := m.searchInput.Value()
			if query == "" {
				return m, nil
			}
			m.searchTyping = false
			m.searchInput.Blur()
			m.searching = true
			m.setStatus("searching...")
			return m, m.doSearch(query)
		case "esc":
			// Stop typing. If there are results, browse them; otherwise (e.g. on
			// first open with an empty query) move focus to the Quick Links sidebar.
			m.searchTyping = false
			m.searchInput.Blur()
			if len(m.searchResults) == 0 {
				m.focus = focusSidebar
				m.navCursor = navIndexOf(m.activeView)
			}
			return m, nil
		case "tab", "shift+tab":
			// Jump straight to the sidebar from the search box.
			m.searchTyping = false
			m.searchInput.Blur()
			m.focus = focusSidebar
			m.navCursor = navIndexOf(m.activeView)
			return m, nil
		}
		var cmd tea.Cmd
		m.searchInput, cmd = m.searchInput.Update(msg)
		return m, cmd
	}

	// While editing the local "/" filter, the filter input owns the keyboard
	// except for confirm/cancel.
	if m.filtering {
		switch msg.String() {
		case "enter":
			// Keep the filter applied; drop back to navigating the results.
			m.filtering = false
			m.filterInput.Blur()
			return m, nil
		case "esc":
			m.clearFilterKeepSelection()
			return m, nil
		}
		var cmd tea.Cmd
		m.filterInput, cmd = m.filterInput.Update(msg)
		m.filter = m.filterInput.Value()
		m.clampActiveCursor()
		return m, cmd
	}

	// gg chord: any key other than a second 'g' cancels a pending go-to-top.
	if msg.String() != "g" {
		m.pendingG = false
	}

	// ── Global keys (active in every view when not typing) ──

	// Playback: match Space by both string and key type so it fires reliably
	// regardless of how the terminal reports the event.
	if msg.Type == tea.KeySpace || msg.String() == " " {
		m.togglePlayback()
		return m, nil
	}

	switch msg.String() {
	case "q":
		return m, tea.Quit
	case "n":
		return m, m.nextTrack()
	case "b":
		m.prevTrack()
		return m, nil
	case ">", "shift+right":
		m.player.Seek(10)
		return m, nil
	case "<", "shift+left":
		m.player.Seek(-10)
		return m, nil
	case "+", "=":
		m.playerState.Volume = m.player.VolumeUp()
		return m, nil
	case "-":
		m.playerState.Volume = m.player.VolumeDown()
		return m, nil
	case "m":
		m.player.ToggleMute()
		m.playerState.Muted = !m.playerState.Muted
		if m.playerState.Muted {
			m.setStatus("muted")
		} else {
			m.setStatus("unmuted")
		}
		return m, nil
	case "s":
		m.shuffle = !m.shuffle
		m.markConfigDirty()
		m.shuffleNextID = ""
		m.prefetchNext() // the upcoming track just changed: warm the new one
		if m.shuffle {
			m.setStatus("shuffle on")
		} else {
			m.setStatus("shuffle off")
		}
		return m, nil
	case "r":
		m.repeat = (m.repeat + 1) % 3
		m.markConfigDirty()
		m.setStatus([]string{"repeat off", "repeat all", "repeat one"}[m.repeat])
		return m, nil
	case "f":
		m.toggleFavoriteContext()
		return m, nil
	case "a":
		return m, m.goToAlbum()
	case "A":
		return m, m.goToArtist()
	case "/":
		// Local filter of the current pane. In the global Search view, "/" instead
		// re-focuses the query box (global search lives on the sidebar / key 2).
		if m.filterableView() {
			// The filter box lives in the panel — move focus with the keyboard.
			m.focus = focusPanel
			m.filtering = true
			m.filterInput.Focus()
			return m, textinput.Blink
		}
		if m.activeView == viewSearch {
			m.searchTyping = true
			m.searchInput.Focus()
			return m, textinput.Blink
		}
		return m, nil
	case "tab", "shift+tab":
		// Toggle focus between sidebar and panel.
		if m.focus == focusSidebar {
			m.focus = focusPanel
		} else {
			m.focus = focusSidebar
		}
		return m, nil
	case "1":
		m.activateView(viewHome)
		return m, nil
	case "2":
		m.activateView(viewSearch)
		return m, nil
	case "3":
		m.activateView(viewQueue)
		return m, nil
	case "4":
		m.activateView(viewFavorites)
		return m, nil
	case "5":
		m.activateView(viewHistory)
		return m, nil
	case "6":
		m.activateView(viewPlaylists)
		return m, nil
	case "S":
		// Save the current queue as a named playlist.
		if len(m.queue) == 0 {
			m.setError("queue is empty — nothing to save")
			return m, nil
		}
		m.naming = true
		m.focus = focusPanel // the naming overlay renders in the panel
		m.playlistInput.SetValue("")
		m.playlistInput.Focus()
		return m, textinput.Blink
	case "P":
		// Add the selected song to a playlist (picker; works in any track list).
		if t, ok := m.selectedTrack(); ok {
			m.openPlaylistPicker(t)
		} else if m.hasCurrent {
			m.openPlaylistPicker(m.current)
		} else {
			m.setError("no song selected")
		}
		return m, nil
	case "z":
		m.openGenres()
		return m, nil
	case "R":
		return m, m.startRadio()
	case "C":
		m.cfg.AutoContinue = !m.cfg.AutoContinue
		m.markConfigDirty()
		if m.cfg.AutoContinue {
			m.setStatus("auto-continue on")
		} else {
			m.setStatus("auto-continue off")
		}
		return m, nil
	case "T":
		m.cycleTheme()
		return m, nil
	case "?":
		// Contextual, like album/artist: help returns to wherever it was opened
		// from instead of dumping the user on Home with the back stack gone.
		if m.activeView == viewHelp {
			m.activeView = m.popView()
			m.navCursor = navIndexOf(m.activeView)
		} else {
			m.pushView()
			m.clearFilter()
			m.activeView = viewHelp
			m.focus = focusPanel
			m.helpCursor = 0
		}
		return m, nil
	}

	// ── Sidebar focus owns navigation ──
	if m.focus == focusSidebar {
		return m.handleSidebarKey(msg)
	}

	// ── Panel focus: return-to-sidebar keys ──
	switch msg.String() {
	case "h", "left":
		// Contextual views step back to where they were opened from (same as
		// esc); top-level views hand focus to the sidebar.
		if m.backFromContextual() {
			return m, nil
		}
		m.focus = focusSidebar
		m.navCursor = navIndexOf(m.activeView)
		return m, nil
	case "esc":
		// An applied local filter clears first, before any navigation.
		if m.filter != "" {
			m.clearFilterKeepSelection()
			return m, nil
		}
		if m.backFromContextual() {
			return m, nil
		}
		// In search results, esc clears results first; a second esc returns focus.
		if m.activeView == viewSearch && len(m.searchResults) > 0 {
			m.searchResults = nil
			m.searchCursor = 0
			// Invalidate requests already on the wire: dropping the continuation
			// token alone doesn't stop a page that was fetched before this esc.
			m.searchGen++
			if cancel := m.apiCancel["search"]; cancel != nil {
				cancel()
			}
			m.searching = false
			// Drop pagination state with the results — a leftover continuation
			// token would let j/k on the now-empty list fetch a page of the old
			// query as orphan results.
			m.searchContinuation = ""
			m.searchMoreLoading = false
			m.searchInput.SetValue("")
			return m, nil
		}
		m.focus = focusSidebar
		m.navCursor = navIndexOf(m.activeView)
		return m, nil
	}

	// ── Panel focus: view-specific keys ──
	switch m.activeView {
	case viewHome:
		return m.handleHomeKey(msg)
	case viewSearch:
		return m.handleSearchKey(msg)
	case viewQueue:
		return m.handleQueueKey(msg)
	case viewFavorites:
		return m.handleFavKey(msg)
	case viewHistory:
		return m.handleHistoryKey(msg)
	case viewAlbum:
		return m.handleAlbumKey(msg)
	case viewArtist:
		return m.handleArtistKey(msg)
	case viewGenres:
		return m.handleGenresKey(msg)
	case viewPlaylists:
		return m.handlePlaylistsKey(msg)
	case viewPlaylistDetail:
		return m.handlePlaylistDetailKey(msg)
	case viewPlaylistPick:
		return m.handlePlaylistPickKey(msg)
	case viewHelp:
		m.helpCursor, _ = m.vimMove(msg.String(), m.helpCursor, helpRowCount())
		return m, nil
	}
	return m, nil
}

// pushView records the current view as the place a contextual view (album,
// artist, genres) returns to. Chained hops (album → artist → album …) stack up
// so back unwinds them in order instead of ping-ponging between the last two.
func (m *model) pushView() {
	const maxDepth = 16
	m.viewStack = append(m.viewStack, m.activeView)
	if len(m.viewStack) > maxDepth {
		m.viewStack = m.viewStack[len(m.viewStack)-maxDepth:]
	}
}

// popView returns the view to go back to, falling back to Home when the
// stack is empty.
func (m *model) popView() view {
	if n := len(m.viewStack); n > 0 {
		v := m.viewStack[n-1]
		m.viewStack = m.viewStack[:n-1]
		return v
	}
	return viewHome
}

// backFromContextual steps a contextual view back to the screen it was opened
// from: album/artist/genre-picker/help → the view stack, playlist detail → the
// playlist list, the add-to-playlist picker → its origin view. Returns false
// when the active view is a top-level screen (nothing to step back from).
func (m *model) backFromContextual() bool {
	switch m.activeView {
	case viewAlbum, viewArtist, viewGenres, viewHelp:
		// Help is contextual too: both "?" and its sidebar entry push the view it
		// was opened from, so h/esc return there just like "?" does.
		m.clearFilter()
		m.activeView = m.popView()
	case viewPlaylistDetail:
		m.clearFilter()
		m.activeView = viewPlaylists
	case viewPlaylistPick:
		m.activeView = m.pickPrev
	default:
		return false
	}
	m.navCursor = navIndexOf(m.activeView)
	m.focus = focusPanel
	return true
}

// trackIndexAt resolves visible row cursor in src back to its original index
// in src without allocating when no filter is active. Returns -1 when out of range.
func (m *model) trackIndexAt(src []api.Track, cursor int) int {
	if cursor < 0 {
		return -1
	}
	if !m.filterActive() {
		if cursor < len(src) {
			return cursor
		}
		return -1
	}
	q := strings.ToLower(m.filter)
	seen := 0
	for i, t := range src {
		if matchTrack(t, q) {
			if seen == cursor {
				return i
			}
			seen++
		}
	}
	return -1
}

// selectedTrack returns the track under the cursor in the current view's list
// (mirroring each view's own filter/cursor logic), for actions that work on
// "the selected song" from anywhere — e.g. add-to-playlist.
func (m *model) selectedTrack() (api.Track, bool) {
	switch m.activeView {
	case viewHome:
		return m.homeTrackAt(m.homeCursor)
	case viewSearch:
		if m.searchCursor >= 0 && m.searchCursor < len(m.searchResults) {
			return m.searchResults[m.searchCursor], true
		}
	case viewQueue:
		if orig := m.trackIndexAt(m.queue, m.queueCursor); orig >= 0 {
			return m.queue[orig], true
		}
	case viewFavorites:
		if orig := m.trackIndexAt(m.cfg.Favorites, m.favCursor); orig >= 0 {
			return m.cfg.Favorites[orig], true
		}
	case viewHistory:
		hist := m.filtHistory(m.cfg.History)
		if m.historyCursor >= 0 && m.historyCursor < len(hist) {
			return hist[m.historyCursor].Track, true
		}
	case viewAlbum:
		if orig := m.trackIndexAt(m.albumTracks, m.albumCursor); orig >= 0 {
			return m.albumTrackAt(orig), true
		}
	case viewArtist:
		if orig := m.trackIndexAt(m.artistSongs, m.artistCursor); orig >= 0 {
			return m.artistSongAt(orig), true
		}
	case viewPlaylistDetail:
		if pl := m.cfg.PlaylistByName(m.openPlaylist); pl != nil {
			if orig := m.trackIndexAt(pl.Tracks, m.plDetailCursor); orig >= 0 {
				return pl.Tracks[orig], true
			}
		}
	}
	return api.Track{}, false
}

// openPlaylistPicker starts the add-to-playlist flow for t.
func (m *model) openPlaylistPicker(t api.Track) {
	m.pickTrack = t
	m.pickCursor = 0
	// P inside the picker re-targets it; keep the original return view so esc
	// can't loop the picker back into itself.
	if m.activeView != viewPlaylistPick {
		m.pickPrev = m.activeView
	}
	m.clearFilter()
	m.activeView = viewPlaylistPick
	m.focus = focusPanel
}

func (m *model) handlePlaylistDetailKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	pl := m.cfg.PlaylistByName(m.openPlaylist)
	if pl == nil {
		// Deleted out from under the view: step back the normal way, so the
		// filter is cleared and the sidebar cursor follows.
		m.backFromContextual()
		return m, nil
	}
	if nc, ok := m.vimMove(msg.String(), m.plDetailCursor, m.countTracks(pl.Tracks)); ok {
		m.plDetailCursor = nc
		return m, nil
	}
	switch msg.String() {
	case "enter":
		if orig := m.trackIndexAt(pl.Tracks, m.plDetailCursor); orig >= 0 {
			m.enqueue(pl.Tracks[orig])
		}
	case "p":
		// Play the playlist from the selected track, replacing the queue — the
		// same as p on an album (and on the Playlists list, which starts at the top).
		if len(pl.Tracks) == 0 {
			return m, nil
		}
		start := 0
		if orig := m.trackIndexAt(pl.Tracks, m.plDetailCursor); orig >= 0 {
			start = orig
		}
		m.replaceQueue(pl.Tracks, start)
		m.setStatus(fmt.Sprintf("queue replaced with playlist %q (%d tracks)", pl.Name, len(pl.Tracks)))
	case "e":
		// Queues the whole playlist, so it deliberately sits outside the
		// cursor-range checks — a filter matching nothing must not disable it.
		m.enqueueAll(pl.Tracks)
	case "d", "x":
		if orig := m.trackIndexAt(pl.Tracks, m.plDetailCursor); orig >= 0 {
			removed := pl.Tracks[orig].Title
			m.cfg.RemoveFromPlaylist(m.openPlaylist, orig)
			m.markConfigDirty()
			m.clampActiveCursor()
			m.setStatus("removed from playlist: " + removed)
		}
	}
	return m, nil
}

func (m *model) handlePlaylistPickKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	pls := m.cfg.Playlists
	// One extra row at the end: "new playlist…".
	if nc, ok := m.vimMove(msg.String(), m.pickCursor, len(pls)+1); ok {
		m.pickCursor = nc
		return m, nil
	}
	if msg.String() != "enter" {
		return m, nil
	}
	m.activeView = m.pickPrev
	m.navCursor = navIndexOf(m.activeView)
	if m.pickCursor < len(pls) {
		name := pls[m.pickCursor].Name
		if m.cfg.AddToPlaylist(name, m.pickTrack) {
			m.setStatus(fmt.Sprintf("added %q to playlist %q", m.pickTrack.Title, name))
		} else {
			m.setStatus(fmt.Sprintf("%q is already in playlist %q", m.pickTrack.Title, name))
		}
		m.markConfigDirty()
		return m, nil
	}
	// "new playlist…": capture a name, then add the track on confirm.
	t := m.pickTrack
	m.nameTrack = &t
	m.naming = true
	m.playlistInput.SetValue("")
	m.playlistInput.Focus()
	return m, textinput.Blink
}

// goToAlbum opens the album the selected/playing track belongs to and loads it.
func (m *model) goToAlbum() tea.Cmd {
	// On an artist page the cursor may sit on an album row: open that album,
	// matching what enter/l/right already do on the same row.
	if ref, ok := m.selectedArtistAlbum(); ok {
		return m.openAlbumByID(ref)
	}
	t := m.contextTrack()
	if t == nil {
		m.setError("no track selected")
		return nil
	}
	if m.activeView != viewAlbum {
		m.pushView()
	}
	m.clearFilter()
	m.activeView = viewAlbum
	m.focus = focusPanel
	m.albumLoading = true
	m.albumErr = ""
	m.albumTracks = nil
	m.albumCursor = 0
	m.albumGen++
	name := t.Album
	if name == "" {
		name = t.Title
	}
	m.albumTitle = name
	// The album panel shows its own "Loading…" — no transient status needed.

	album, artist, albumID := t.Album, t.Artist, t.AlbumID
	if album == "" {
		album = t.Title
	}
	client := m.api
	gen := m.albumGen
	ctx := m.reqCtx("album")
	return func() tea.Msg {
		// A track that carries the album's browse id skips search entirely —
		// search can't find some albums by name (deluxe editions especially).
		if albumID != "" {
			tracks, title, err := api.AlbumByID(ctx, client, albumID)
			if err == nil && len(tracks) > 0 {
				return albumDoneMsg{tracks: tracks, title: title, gen: gen, err: nil}
			}
		}
		tracks, title, err := api.AlbumByQuery(ctx, client, album, artist)
		return albumDoneMsg{tracks: tracks, title: title, gen: gen, err: err}
	}
}

// pageSize returns the number of list rows that fit in the panel, used for
// half/full-page scrolling. Falls back to a sane minimum before the first render.
func (m *model) pageSize() int {
	n := m.viewportH - 1 // minus the list header row
	if m.naming || m.filtering || m.filter != "" {
		n-- // renderPanel gives a row to the naming/filter line
	}
	if n < 1 {
		n = 10
	}
	return n
}

// vimMove applies vim-style list navigation to a cursor over `total` items and
// reports whether the key was a navigation key. Handles j/k (and arrows), ctrl+d/
// ctrl+u (half page), ctrl+f/ctrl+b (full page), G (bottom), and the gg chord
// (top) via m.pendingG. The returned cursor is clamped to [0, total-1].
func (m *model) vimMove(key string, cursor, total int) (int, bool) {
	page := m.pageSize()
	half := page / 2
	if half < 1 {
		half = 1
	}
	switch key {
	case "j", "down":
		cursor++
	case "k", "up":
		cursor--
	case "ctrl+d":
		cursor += half
	case "ctrl+u":
		cursor -= half
	case "ctrl+f", "pgdown":
		cursor += page
	case "ctrl+b", "pgup":
		cursor -= page
	case "G", "end":
		cursor = total - 1
	case "home":
		cursor = 0
	case "g":
		if !m.pendingG {
			m.pendingG = true // first 'g'; wait for the second
			return cursor, true
		}
		cursor = 0
	default:
		return cursor, false
	}
	m.pendingG = false
	if cursor > total-1 {
		cursor = total - 1
	}
	if cursor < 0 {
		cursor = 0
	}
	return cursor, true
}

func (m *model) handleAlbumKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if nc, ok := m.vimMove(msg.String(), m.albumCursor, m.countTracks(m.albumTracks)); ok {
		m.albumCursor = nc
		return m, nil
	}
	switch msg.String() {
	case "enter":
		// Queue the selected track (consistent with every other list view).
		if orig := m.trackIndexAt(m.albumTracks, m.albumCursor); orig >= 0 {
			m.enqueue(m.albumTrackAt(orig))
		}
	case "p":
		// Play the whole album: replace the queue with it and start at the
		// selected track (mirrors p on a playlist).
		tracks := m.withAlbum(m.albumTracks)
		if len(tracks) == 0 {
			return m, nil
		}
		start := 0
		if orig := m.trackIndexAt(m.albumTracks, m.albumCursor); orig >= 0 {
			start = orig
		}
		m.replaceQueue(tracks, start)
		m.setStatus(fmt.Sprintf("queue replaced with album %q", m.albumTitle))
	case "e":
		// Append the whole album to the queue without disturbing playback.
		m.enqueueAll(m.withAlbum(m.albumTracks))
	}
	return m, nil
}

// albumTrackAt returns the album track at idx with the (implied) album name
// filled in, so the now-playing bar shows it.
func (m *model) albumTrackAt(idx int) api.Track {
	t := m.albumTracks[idx]
	if t.Album == "" {
		t.Album = m.albumTitle
	}
	return t
}

// withAlbum returns a copy of ts with the (implied) album name filled in, so the
// now-playing bar shows it. Album rows carry the artist but not the album name.
func (m *model) withAlbum(ts []api.Track) []api.Track {
	out := append([]api.Track(nil), ts...)
	for i := range out {
		if out[i].Album == "" {
			out[i].Album = m.albumTitle
		}
	}
	return out
}

// enqueueAll appends every track to the queue. If nothing is playing it starts
// at the first appended track; otherwise playback is undisturbed and the next
// few tracks are warmed.
func (m *model) enqueueAll(ts []api.Track) {
	if len(ts) == 0 {
		m.setError("nothing to queue")
		return
	}
	added := m.appendNew(ts)
	if added == 0 {
		m.setStatus("all already in queue")
		return
	}
	if !m.hasCurrent {
		m.playAt(len(m.queue) - added)
	} else {
		m.prefetchNext()
	}
	m.setStatus(fmt.Sprintf("queued %d tracks", added))
}

// appendNew appends only the tracks not already present in the queue (also
// deduping within the batch) and returns how many were added.
func (m *model) appendNew(ts []api.Track) int {
	seen := make(map[string]bool, len(m.queue))
	for i := range m.queue {
		seen[m.queue[i].ID] = true
	}
	added := 0
	for _, t := range ts {
		if t.ID == "" || seen[t.ID] {
			continue
		}
		seen[t.ID] = true
		m.queue = append(m.queue, t)
		added++
	}
	if added > 0 {
		m.markConfigDirty() // the queue is session state the debounced save captures
	}
	return added
}

// ── Home view ──

// homeSections returns the (filter-aware) Listen Again and Quick Picks lists.
func (m *model) homeSections() (la, qp []api.Track) {
	return m.filt(m.homeListenAgain), m.filt(m.homeQuickPicks)
}

// homeLen is the number of selectable tracks across both home sections.
func (m *model) homeLen() int {
	la, qp := m.homeSections()
	return len(la) + len(qp)
}

// homeTrackAt resolves the track at flat index i (Listen Again then Quick Picks).
func (m *model) homeTrackAt(i int) (api.Track, bool) {
	la, qp := m.homeSections()
	if i < 0 {
		return api.Track{}, false
	}
	if i < len(la) {
		return la[i], true
	}
	i -= len(la)
	if i < len(qp) {
		return qp[i], true
	}
	return api.Track{}, false
}

// refreshListenAgain rebuilds the Listen Again section from recent history,
// deduped by track id (newest first), capped.
func (m *model) refreshListenAgain() {
	const limit = 15
	seen := make(map[string]struct{}, limit)
	out := m.homeListenAgain[:0] // reuse backing array across refreshes
	for _, h := range m.cfg.History {
		if h.Track.ID == "" {
			continue
		}
		if _, dup := seen[h.Track.ID]; dup {
			continue
		}
		seen[h.Track.ID] = struct{}{}
		out = append(out, h.Track)
		if len(out) >= limit {
			break
		}
	}
	m.homeListenAgain = out
}

// loadHomeQuickPicks fetches Quick Picks: tracks related to the most-recent play,
// falling back to Trending when there's no history (or no related results).
func (m *model) loadHomeQuickPicks() tea.Cmd {
	m.homeQPLoading = true
	m.homeQPErr = ""
	m.homeQPAt = time.Now() // starts the retry cooldown (see the tick handler)
	seed := ""
	if len(m.cfg.History) > 0 {
		seed = m.cfg.History[0].Track.ID
	}
	client := m.api
	ctx := m.reqCtx("home")
	return func() tea.Msg {
		var tracks []api.Track
		var err error
		if seed != "" {
			tracks, err = client.Related(ctx, seed)
		}
		// A failed Related falls back too: the seed is the newest history entry,
		// so a seed Related keeps failing on (a removed video, say) would otherwise
		// leave Quick Picks broken through every retry until something else plays.
		if len(tracks) == 0 && ctx.Err() == nil {
			tracks, err = client.Trending(ctx)
		}
		return homeQuickPicksMsg{tracks: tracks, err: err}
	}
}

func (m *model) handleHomeKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if nc, ok := m.vimMove(msg.String(), m.homeCursor, m.homeLen()); ok {
		m.homeCursor = nc
		return m, nil
	}
	switch msg.String() {
	case "enter":
		if t, ok := m.homeTrackAt(m.homeCursor); ok {
			m.enqueue(t)
		}
	case "p":
		if t, ok := m.homeTrackAt(m.homeCursor); ok {
			m.playNow(t)
		}
	}
	return m, nil
}

// ── Artist view ──

// goToArtist opens the artist view for the selected/playing track's artist.
func (m *model) goToArtist() tea.Cmd {
	t := m.contextTrack()
	if t == nil || t.Artist == "" {
		m.setError("no artist for selection")
		return nil
	}
	if m.activeView != viewArtist {
		m.pushView()
	}
	m.clearFilter()
	m.activeView = viewArtist
	m.focus = focusPanel
	m.artistLoading = true
	m.artistGen++
	m.artistErr = ""
	m.artistSongs = nil
	m.artistAlbums = nil
	m.artistCursor = 0
	m.artistName = firstArtistOf(t.Artist)

	client := m.api
	name := m.artistName
	gen := m.artistGen
	ctx := m.reqCtx("artist")
	return func() tea.Msg {
		res, err := api.ArtistByQuery(ctx, client, name)
		return artistDoneMsg{res: res, gen: gen, err: err}
	}
}

func (m *model) handleArtistKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	songCount := m.countTracks(m.artistSongs)
	albums := m.filtAlbums(m.artistAlbums)
	total := songCount + len(albums)
	if nc, ok := m.vimMove(msg.String(), m.artistCursor, total); ok {
		m.artistCursor = nc
		return m, nil
	}
	switch msg.String() {
	case "enter":
		// On a song, queue it (consistent with other views); on an album, open it.
		if orig := m.trackIndexAt(m.artistSongs, m.artistCursor); orig >= 0 {
			m.enqueue(m.artistSongAt(orig))
		} else if ai := m.artistCursor - songCount; ai >= 0 && ai < len(albums) {
			return m, m.openAlbumByID(albums[ai])
		}
	case "l", "right":
		// l/right open things (sidebar, playlists) — here: the selected album.
		if ai := m.artistCursor - songCount; ai >= 0 && ai < len(albums) {
			return m, m.openAlbumByID(albums[ai])
		}
	case "p":
		// Play the selected song now (albums have no play-now; enter opens them).
		if orig := m.trackIndexAt(m.artistSongs, m.artistCursor); orig >= 0 {
			m.playNow(m.artistSongAt(orig))
		}
	case "e":
		// Append the artist's top songs to the queue.
		m.enqueueAll(m.withArtist(m.artistSongs))
	}
	return m, nil
}

// artistSongAt returns the artist song at idx with the (implied) artist name
// filled in.
func (m *model) artistSongAt(idx int) api.Track {
	t := m.artistSongs[idx]
	if t.Artist == "" {
		t.Artist = m.artistName
	}
	return t
}

// selectedArtistAlbum returns the album under the artist view's cursor when the
// cursor sits on an album row rather than a song row. Album rows are a real
// selection that simply isn't a track.
func (m *model) selectedArtistAlbum() (api.AlbumRef, bool) {
	if m.activeView != viewArtist {
		return api.AlbumRef{}, false
	}
	albums := m.filtAlbums(m.artistAlbums)
	if ai := m.artistCursor - m.countTracks(m.artistSongs); ai >= 0 && ai < len(albums) {
		return albums[ai], true
	}
	return api.AlbumRef{}, false
}

// withArtist returns a copy of ts with the (implied) artist name filled in.
func (m *model) withArtist(ts []api.Track) []api.Track {
	out := append([]api.Track(nil), ts...)
	for i := range out {
		if out[i].Artist == "" {
			out[i].Artist = m.artistName
		}
	}
	return out
}

// openAlbumByID opens an album (by browse id) from the artist view; esc returns
// to the artist.
func (m *model) openAlbumByID(a api.AlbumRef) tea.Cmd {
	m.clearFilter()
	m.pushView()
	m.activeView = viewAlbum
	m.focus = focusPanel
	m.albumLoading = true
	m.albumGen++
	m.albumErr = ""
	m.albumTracks = nil
	m.albumCursor = 0
	m.albumTitle = a.Title

	client := m.api
	id := a.ID
	gen := m.albumGen
	ctx := m.reqCtx("album")
	return func() tea.Msg {
		tracks, title, err := api.AlbumByID(ctx, client, id)
		return albumDoneMsg{tracks: tracks, title: title, gen: gen, err: err}
	}
}

// firstArtistOf returns the primary artist from a possibly multi-artist byline.
func firstArtistOf(s string) string {
	for _, sep := range []string{" & ", ", ", " feat", " · ", " x "} {
		if i := strings.Index(s, sep); i > 0 {
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

// openGenres opens the random-genre picker.
func (m *model) openGenres() {
	if m.activeView != viewGenres {
		m.pushView()
	}
	m.clearFilter()
	m.activeView = viewGenres
	m.focus = focusPanel
	m.genreCursor = 0
}

// handleGenresKey drives the random-genre picker. Row 0 is "Any" (a random
// genre); the rest are the seeds. Selecting one plays a random song from it and
// closes the picker.
func (m *model) handleGenresKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if nc, ok := m.vimMove(msg.String(), m.genreCursor, len(randomSeeds)+1); ok {
		m.genreCursor = nc
		return m, nil
	}
	switch msg.String() {
	case "enter":
		var cmd tea.Cmd
		if m.genreCursor == 0 {
			cmd = m.playRandom()
		} else {
			cmd = m.playRandomGenre(randomSeeds[m.genreCursor-1])
		}
		m.activeView = m.popView()
		m.navCursor = navIndexOf(m.activeView)
		return m, cmd
	}
	return m, nil
}

// playRandom searches a random seed genre and plays a random result.
func (m *model) playRandom() tea.Cmd {
	return m.playRandomGenre(randomSeeds[rand.Intn(len(randomSeeds))])
}

// playRandomGenre searches the given genre and plays a random result.
func (m *model) playRandomGenre(seed string) tea.Cmd {
	m.setStatus("finding a random " + seed + " song...")
	m.randomGen++
	gen := m.randomGen
	client := m.api
	ctx := m.reqCtx("random")
	return func() tea.Msg {
		tracks, err := client.SearchSongs(ctx, seed)
		return randomDoneMsg{tracks: tracks, gen: gen, err: err}
	}
}

// startRadio fetches tracks related to the seed song; the result is applied by
// startRadioQueue, which rebuilds the queue around that song. The seed is the
// panel's selected song (cleared queue, played now) unless it is the one already
// playing or nothing is selected — then it's the now-playing track.
func (m *model) startRadio() tea.Cmd {
	if t, ok := m.selectedTrack(); ok && m.focus == focusPanel && (!m.hasCurrent || t.ID != m.current.ID) {
		m.replaceQueue([]api.Track{t}, 0)
		m.markConfigDirty()
	}
	if !m.hasCurrent {
		m.setError("no song selected to start radio from")
		return nil
	}
	id := m.current.ID
	m.setStatus("starting radio...")
	client := m.api
	ctx := m.reqCtx("radio")
	return func() tea.Msg {
		tracks, err := client.Related(ctx, id)
		return radioDoneMsg{tracks: tracks, seed: id, err: err}
	}
}

// startRadioQueue resets the queue to just the now-playing track followed by the
// radio tracks (deduped), so starting radio clears everything else without
// interrupting the current song. Returns how many radio tracks were added.
func (m *model) startRadioQueue(ts []api.Track) int {
	// startRadio guarantees a current track, so the queue resets to just it and
	// keeps playing (no reload); the radio tracks queue up behind it.
	m.replaceQueue([]api.Track{m.current}, -1)
	added := m.appendNew(ts)
	m.prefetchNext()
	return added
}

func (m *model) handleHistoryKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	hist := m.filtHistory(m.cfg.History)
	if nc, ok := m.vimMove(msg.String(), m.historyCursor, len(hist)); ok {
		m.historyCursor = nc
		return m, nil
	}
	switch msg.String() {
	case "enter":
		if m.historyCursor < len(hist) {
			m.enqueue(hist[m.historyCursor].Track)
		}
	case "p":
		if m.historyCursor < len(hist) {
			m.playNow(hist[m.historyCursor].Track)
		}
	case "d", "x":
		// Remove a single history entry (consistent with queue/favorites).
		if m.historyCursor < len(hist) {
			e := hist[m.historyCursor]
			for i := range m.cfg.History {
				if m.cfg.History[i].PlayedAt.Equal(e.PlayedAt) && m.cfg.History[i].Track.ID == e.Track.ID {
					m.cfg.History = append(m.cfg.History[:i], m.cfg.History[i+1:]...)
					break
				}
			}
			m.refreshListenAgain() // Listen Again is built from history
			m.markConfigDirty()
			m.clampActiveCursor()
			m.setStatus("removed from history: " + e.Track.Title)
		}
	case "c":
		if len(m.cfg.History) == 0 {
			m.setStatus("history is already empty")
			return m, nil
		}
		m.confirmPrompt = fmt.Sprintf("clear all %d history entries?", len(m.cfg.History))
		m.confirmFn = func() {
			m.cfg.History = nil
			m.historyCursor = 0
			// Listen Again is built from history — rebuild it so Home matches.
			// No Home cursor clamp here: homeLen() would apply History's filter, and
			// activateView re-clamps (filter cleared) whenever Home is reopened.
			m.refreshListenAgain()
			m.markConfigDirty()
			m.setStatus("history cleared")
		}
	}
	return m, nil
}

func (m *model) handlePlaylistsKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	pls := m.cfg.Playlists
	if nc, ok := m.vimMove(msg.String(), m.playlistCursor, len(pls)); ok {
		m.playlistCursor = nc
		return m, nil
	}
	if m.playlistCursor >= len(pls) {
		return m, nil
	}
	switch msg.String() {
	case "enter", "l", "right":
		// Open the playlist's track list (play/queue happen from there or via
		// p/e). l/right mirror the sidebar's "enter the thing" navigation.
		m.openPlaylist = pls[m.playlistCursor].Name
		m.plDetailCursor = 0
		m.activeView = viewPlaylistDetail
	case "p":
		// Replace the queue with the playlist and start playing.
		m.loadPlaylist(pls[m.playlistCursor], true)
	case "e":
		// Append the playlist to the queue without disturbing playback.
		m.loadPlaylist(pls[m.playlistCursor], false)
	case "d", "x":
		// A playlist is durable user data — confirm before deleting (same as
		// clearing history), unlike removing a single queue/favorite entry.
		name := pls[m.playlistCursor].Name
		m.confirmPrompt = fmt.Sprintf("delete playlist %q (%d tracks)?", name, len(pls[m.playlistCursor].Tracks))
		m.confirmFn = func() {
			m.cfg.DeletePlaylist(name)
			m.markConfigDirty()
			m.clampActiveCursor()
			m.setStatus("deleted playlist: " + name)
		}
	}
	return m, nil
}

// loadPlaylist plays (replace == true) or appends (replace == false) a saved
// playlist's tracks. Replacing starts playback from the top.
func (m *model) loadPlaylist(pl config.Playlist, replace bool) {
	if len(pl.Tracks) == 0 {
		m.setError("playlist is empty")
		return
	}
	if replace {
		m.replaceQueue(pl.Tracks, 0)
		m.setStatus(fmt.Sprintf("queue replaced with playlist %q (%d tracks)", pl.Name, len(pl.Tracks)))
		return
	}
	m.enqueueAll(pl.Tracks)
}

// activateView switches to v, syncs the sidebar selection, and moves focus to
// the panel. Used by quick-jump keys and sidebar activation.
func (m *model) activateView(v view) {
	m.clearFilter()
	// Direct navigation (sidebar, 1-6, ?) abandons any contextual return path.
	m.viewStack = nil
	// Help is reachable from the sidebar as well as "?"; remember where the user
	// was so closing it with "?" returns there instead of falling back to Home.
	if v == viewHelp && m.activeView != viewHelp {
		m.viewStack = append(m.viewStack, m.activeView)
	}
	m.activeView = v
	m.navCursor = navIndexOf(v)
	m.focus = focusPanel
	if v == viewHome {
		// Keep Listen Again current with recent plays each time Home is opened.
		m.refreshListenAgain()
		if m.homeCursor >= m.homeLen() {
			m.homeCursor = 0
		}
	}
}

// handleSidebarKey processes navigation while the Quick Links sidebar is focused.
func (m *model) handleSidebarKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if nc, ok := m.vimMove(msg.String(), m.navCursor, len(navEntries)); ok {
		m.navCursor = nc
		return m, nil
	}
	switch msg.String() {
	case "enter", "l", "right":
		target := navEntries[m.navCursor].view
		m.activateView(target)
		if target == viewSearch {
			m.searchTyping = true
			m.searchInput.Focus()
			return m, textinput.Blink
		}
		return m, nil
	}
	return m, nil
}

func (m *model) handleSearchKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if nc, ok := m.vimMove(msg.String(), m.searchCursor, len(m.searchResults)); ok {
		m.searchCursor = nc
		// Reaching the end of the loaded results pulls in the next page.
		if len(m.searchResults) > 0 && nc >= len(m.searchResults)-1 && m.searchContinuation != "" {
			return m, m.loadMoreSearch()
		}
		return m, nil
	}
	switch msg.String() {
	case "enter":
		if m.searchCursor >= 0 && m.searchCursor < len(m.searchResults) {
			m.enqueue(m.searchResults[m.searchCursor])
		}
	case "p":
		if m.searchCursor >= 0 && m.searchCursor < len(m.searchResults) {
			m.playNow(m.searchResults[m.searchCursor])
		}
	case "e":
		// Append every loaded result to the queue.
		m.enqueueAll(m.searchResults)
	}
	return m, nil
}

func (m *model) handleQueueKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if nc, ok := m.vimMove(msg.String(), m.queueCursor, m.countTracks(m.queue)); ok {
		m.queueCursor = nc
		return m, nil
	}
	switch msg.String() {
	case "J", "K":
		if m.filterActive() {
			// Reordering a filtered view would swap with hidden neighbours.
			m.setError("clear the filter (esc) to reorder")
			return m, nil
		}
		to := m.queueCursor + 1
		if msg.String() == "K" {
			to = m.queueCursor - 1
		}
		m.moveQueueItem(m.queueCursor, to)
	case "enter", "p":
		// Everything here is already queued, so "queue" and "play now" coincide.
		if orig := m.trackIndexAt(m.queue, m.queueCursor); orig >= 0 {
			m.playAt(orig)
		}
	case "d", "x":
		if removed := m.trackIndexAt(m.queue, m.queueCursor); removed >= 0 {
			title := m.queue[removed].Title
			m.queue = append(m.queue[:removed], m.queue[removed+1:]...)
			// Keep queuePos pointing at the same playing track.
			switch {
			case removed < m.queuePos:
				m.queuePos--
			case removed == m.queuePos:
				// The currently-playing entry was removed: mpv keeps playing it, so
				// hasCurrent stays true (Space must still pause, not start some
				// other track), but it is no longer in the queue. Step queuePos back
				// so the next advance plays the track that shifted into the removed
				// slot instead of skipping it (-1 is fine: playAt rejects it and
				// nextTrack's queuePos+1 lands on index 0).
				m.queuePos--
			}
			m.clampActiveCursor() // keep cursor in range of the (refiltered) list
			m.prefetchNext()      // the upcoming tracks may have shifted — re-warm them
			m.markConfigDirty()
			m.setStatus("removed from queue: " + title)
		}
	case ".":
		// Jump the cursor to the now-playing track.
		if m.hasCurrent && m.currentAtQueuePos() {
			if !m.filterActive() {
				m.queueCursor = m.queuePos
			} else {
				for i, orig := range m.trackVisibleIndices(m.queue) {
					if orig == m.queuePos {
						m.queueCursor = i
						break
					}
				}
			}
		}
	case "c":
		if len(m.queue) == 0 {
			m.setStatus("queue is already empty")
			return m, nil
		}
		// Clearing stops playback and discards the session queue — confirm, like
		// clearing history or deleting a playlist.
		m.confirmPrompt = fmt.Sprintf("clear all %d queued tracks?", len(m.queue))
		m.confirmFn = func() {
			m.queue = nil
			m.queueCursor = 0
			m.queuePos = 0
			m.player.Stop()
			m.hasCurrent = false
			m.pushMPRIS()
			m.markConfigDirty()
			m.setStatus("queue cleared")
		}
	}
	return m, nil
}

// moveQueueItem swaps the track at from with the one at to, keeping the cursor on
// the moved track and queuePos pointing at the still-playing entry. No-op if
// either index is out of range.
func (m *model) moveQueueItem(from, to int) {
	if from < 0 || from >= len(m.queue) || to < 0 || to >= len(m.queue) {
		return
	}
	m.queue[from], m.queue[to] = m.queue[to], m.queue[from]
	switch m.queuePos {
	case from:
		m.queuePos = to
	case to:
		m.queuePos = from
	}
	m.queueCursor = to
	// Reordering changes what plays next — warm the new upcoming tracks.
	m.prefetchNext()
	m.markConfigDirty()
}

func (m *model) handleFavKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	favs := m.filt(m.cfg.Favorites)
	if nc, ok := m.vimMove(msg.String(), m.favCursor, len(favs)); ok {
		m.favCursor = nc
		return m, nil
	}
	switch msg.String() {
	case "enter":
		if m.favCursor < len(favs) {
			m.enqueue(favs[m.favCursor])
		}
	case "p":
		if m.favCursor < len(favs) {
			m.playNow(favs[m.favCursor])
		}
	case "d", "x":
		// Remove from favorites (f is the global toggle handled above).
		if m.favCursor < len(favs) {
			t := favs[m.favCursor]
			m.cfg.ToggleFavorite(t)
			m.markConfigDirty()
			m.clampActiveCursor()
			m.setStatus("removed from favorites: " + t.Title)
		}
	case "e":
		// Whole list, like e on an album or playlist (a filter doesn't narrow it).
		m.enqueueAll(m.cfg.Favorites)
	}
	return m, nil
}

// toggleFavoriteContext favorites/unfavorites the track relevant to the active
// view (selected list entry, or the currently playing track on Home/Help).
func (m *model) toggleFavoriteContext() {
	t := m.contextTrack()
	if t == nil {
		return
	}
	added := m.cfg.ToggleFavorite(*t)
	m.markConfigDirty()
	if added {
		m.setStatus("favorited: " + t.Title)
	} else {
		m.setStatus("unfavorited: " + t.Title)
		if m.activeView == viewFavorites {
			// Clamp against the filtered list — the manual len(Favorites) check
			// undershot when a "/" filter was narrowing the view.
			m.clampActiveCursor()
		}
	}
}

// contextTrack resolves the track the user is currently acting on, by view.
func (m *model) contextTrack() *api.Track {
	// One selection source for every view (see selectedTrack), so f/a/A/P all
	// agree on what "the selected song" is — including filled-in album/artist
	// names and the playlist-detail view.
	if t, ok := m.selectedTrack(); ok {
		return &t
	}
	// An album row is a deliberate selection that isn't a song — don't silently
	// retarget the playing track.
	if _, ok := m.selectedArtistAlbum(); ok {
		return nil
	}
	// Fall back to the currently playing track (Help and empty lists).
	if m.hasCurrent {
		t := m.current
		return &t
	}
	return nil
}

// ── Action methods ──

// queueIndexOf returns the queue index of the track with the given id, or -1.
func (m *model) queueIndexOf(id string) int {
	for i := range m.queue {
		if m.queue[i].ID == id {
			return i
		}
	}
	return -1
}

func (m *model) enqueue(t api.Track) {
	// Never add the same track twice: double key-presses and radio batches
	// that already contain it otherwise litter the queue with duplicates.
	if idx := m.queueIndexOf(t.ID); idx >= 0 {
		if !m.hasCurrent {
			m.playAt(idx)
			return
		}
		m.setStatus("already in queue: " + t.Title)
		return
	}
	m.queue = append(m.queue, t)
	m.markConfigDirty()
	m.setStatus("queued: " + t.Title)
	if !m.hasCurrent {
		m.playAt(len(m.queue) - 1)
		return
	}
	// Warm upcoming tracks within prefetchAhead without evicting the immediate
	// next track when queuing further down a long queue.
	m.prefetchNext()
}

func (m *model) playNow(t api.Track) {
	// Already queued: jump to the existing entry instead of inserting a twin.
	if idx := m.queueIndexOf(t.ID); idx >= 0 {
		m.playAt(idx)
		return
	}
	// Insert right after the playing track, not at the head: at the head, the
	// next advance would restart the queue from its top. When the playing track
	// was deleted from the queue, queuePos already stepped back onto its
	// predecessor (or -1), so queuePos+1 is still the slot right after it.
	// Also after a track that has played and stopped (queue ended): inserting
	// before it would replay it next.
	played := m.queuePos >= 0 && m.queuePos < len(m.queue) && m.queue[m.queuePos].ID == m.current.ID
	at := 0
	if m.hasCurrent || played {
		at = min(max(m.queuePos+1, 0), len(m.queue))
	} else if m.queuePos > 0 {
		at = min(m.queuePos, len(m.queue))
	}
	m.queue = slices.Insert(m.queue, at, t)
	if m.queueCursor >= at && len(m.queue) > 1 {
		m.queueCursor++
	}
	m.playAt(at)
}

// replaceQueue swaps the queue for a copy of ts and starts playing at start.
// A negative start keeps whatever is already playing (no reload) and points
// queuePos at the head — that's how radio rebuilds around its seed track.
func (m *model) replaceQueue(ts []api.Track, start int) {
	m.queue = append([]api.Track(nil), ts...)
	if start < 0 {
		m.queuePos, m.queueCursor = 0, 0
		return
	}
	m.queueCursor = start
	m.playAt(start)
}
func (m *model) playAt(idx int) {
	if idx < 0 || idx >= len(m.queue) {
		return
	}
	// A reload of the track already playing (retry, mpv respawn) is not a new
	// play. Must be computed before m.current is reassigned below.
	// ponytail: this also means repeat-one records one entry per track, not per
	// replay — give the reload paths their own entry point if that matters.
	reload := m.hasCurrent && m.current.ID == m.queue[idx].ID
	m.queuePos = idx
	t := m.queue[idx]
	m.current = t
	m.hasCurrent = true
	// Reset the cached position/duration so the now-bar and MPRIS don't briefly
	// show the previous track's values before the next tick refreshes them.
	// Load unpauses mpv immediately, so clear Paused/set Loading here too.
	m.playerState.Position = 0
	m.playerState.Duration = 0
	m.playerState.Paused = false
	m.playerState.Loading = true
	m.consecutiveSkips = 0
	// A stale resume target must not carry over to a different track (the
	// retry/restart paths re-set it right after calling playAt when needed).
	m.pendingSeek = 0
	// Set MPRIS title so shells (noctalia/playerctl) show the song, not the URL.
	title := t.Title
	if t.Artist != "" {
		title += " — " + t.Artist
	}
	m.player.SetTitle(title)
	m.player.Load(t.ID)
	// No transient "loading" status — the now-playing bar shows load state.

	// Warm the next track's stream URL so auto-advance is instant.
	m.prefetchNext()

	// Record the play in history (newest first); persistence is debounced.
	if !reload {
		m.cfg.AddHistory(t)
		m.markConfigDirty()
		m.historyCursor = 0
	}

	// Publish the new track to MPRIS immediately (don't wait for the next tick).
	m.pushMPRIS()
}

// prefetchAhead is how many upcoming tracks to warm. 1 covers auto-advance; a
// few more absorb a manual skip-forward without resolving the whole queue (URLs
// expire, and the queue may be reordered/cleared before they're reached).
const prefetchAhead = 3

// prefetchNext resolves the stream URLs of the next few tracks so upcoming Loads
// are cache hits. Under shuffle it warms the pre-rolled pick instead; otherwise
// it stops at the end of the queue unless repeatAll will wrap.
func (m *model) prefetchNext() {
	if m.player == nil || len(m.queue) == 0 {
		return
	}
	if m.shuffle {
		// Pre-roll the pick nextTrack will take, re-rolling one that has left the
		// queue or is now the playing track.
		if id := m.shuffleNextID; id == "" || (m.hasCurrent && id == m.current.ID) || m.queueIndexOf(id) < 0 {
			m.shuffleNextID = ""
			if i := m.nextShuffleIdx(); i >= 0 {
				m.shuffleNextID = m.queue[i].ID
			}
		}
		if m.shuffleNextID != "" {
			m.player.Prefetch(m.shuffleNextID)
		}
		return
	}
	n := len(m.queue)
	for i := 1; i <= prefetchAhead; i++ {
		idx := m.queuePos + i
		if idx >= n {
			if m.repeat != repeatAll {
				return
			}
			idx %= n // wrap for repeatAll
		}
		if idx == m.queuePos {
			return // wrapped fully around a queue smaller than prefetchAhead
		}
		m.player.Prefetch(m.queue[idx].ID)
	}
}

// nextTrack advances playback. It returns a non-nil tea.Cmd only when the queue
// has run out and auto-continue is on, in which case the cmd fetches radio tracks
// to keep playing.
func (m *model) nextTrack() tea.Cmd {
	if len(m.queue) == 0 {
		// Nothing left to advance to (the playing entry may have been deleted
		// from the queue). Clear the phantom now-playing state instead of leaving
		// a dead track pinned to the bar and MPRIS; auto-continue still gets a
		// chance to keep playing.
		if m.hasCurrent {
			if m.cfg.AutoContinue {
				return m.continueRadio()
			}
			m.hasCurrent = false
			m.setStatus("queue ended")
		}
		return nil
	}
	mode := m.repeat
	if mode == repeatOne && !m.currentAtQueuePos() {
		// The playing entry was deleted from the queue: queuePos now points at its
		// predecessor (or -1), and replaying that would repeat a song the user
		// never picked. Advance like repeat-off into the slot that shifted in.
		mode = repeatOff
	}
	switch mode {
	case repeatOne:
		m.playAt(m.queuePos)
	case repeatAll:
		next := (m.queuePos + 1) % len(m.queue)
		if m.shuffle {
			// -1 means "nothing else to pick": repeat-all on one track replays it.
			if i := m.takeShuffleNext(); i >= 0 {
				next = i
			} else {
				next = m.queuePos
			}
		}
		m.playAt(next)
	default:
		next := -1
		if m.shuffle {
			next = m.takeShuffleNext()
		} else if m.queuePos+1 < len(m.queue) {
			next = m.queuePos + 1
		}
		if next >= 0 {
			m.playAt(next)
		} else if m.cfg.AutoContinue && m.hasCurrent {
			return m.continueRadio()
		} else {
			m.hasCurrent = false
			m.setStatus("queue ended")
		}
	}
	return nil
}

// superseded reports whether err only means a newer request in the same lane
// cancelled this one (see reqCtx) — not a failure worth surfacing.
func superseded(err error) bool {
	return errors.Is(err, context.Canceled)
}

// currentAtQueuePos reports whether queuePos still holds the playing track. It
// doesn't after the playing entry is deleted: queuePos steps back onto its
// predecessor so the next advance lands on the slot that shifted in.
func (m *model) currentAtQueuePos() bool {
	return m.hasCurrent && m.queuePos >= 0 && m.queuePos < len(m.queue) &&
		m.queue[m.queuePos].ID == m.current.ID
}

// takeShuffleNext consumes the pre-rolled shuffle pick (see prefetchNext) and
// returns its queue index, or rolls a fresh one when the pick has left the queue
// or is the playing track. -1 as for nextShuffleIdx.
func (m *model) takeShuffleNext() int {
	id := m.shuffleNextID
	m.shuffleNextID = ""
	if id != "" && (!m.hasCurrent || id != m.current.ID) {
		if i := m.queueIndexOf(id); i >= 0 {
			return i
		}
	}
	return m.nextShuffleIdx()
}

// nextShuffleIdx picks a random queue index other than the one playing so
// shuffle never repeats a track back-to-back. Maps [0,n-1) onto the queue minus
// the current slot (no rejection loop); falls back to a plain random pick when
// the playing entry isn't in the queue (it was deleted). Returns -1 when
// the queue holds no other track; the caller decides what that means.
func (m *model) nextShuffleIdx() int {
	n := len(m.queue)
	if n == 0 {
		return -1
	}
	// The playing entry was deleted (queuePos is -1 or a neighbour): every queued
	// track is "another track", including the one queuePos now points at.
	if m.queuePos < 0 || m.queuePos >= n || (m.hasCurrent && m.queue[m.queuePos].ID != m.current.ID) {
		return rand.Intn(n)
	}
	if n == 1 {
		return -1 // no other track to pick — the caller decides what that means
	}
	idx := rand.Intn(n - 1)
	if idx >= m.queuePos {
		idx++
	}
	return idx
}

// continueRadio fetches tracks related to the just-finished track so playback
// keeps going after the queue empties (auto-continue). hasCurrent stays true so
// the seed survives until the related tracks arrive.
func (m *model) continueRadio() tea.Cmd {
	seed := m.current.ID
	// The batch was fetched while this track played: no network wait, and its
	// first track's URL is already warm.
	if m.aheadSeed == seed && len(m.aheadTracks) > 0 {
		tracks := m.aheadTracks
		m.aheadSeed, m.aheadTracks = "", nil
		m.continueWith(tracks, seed)
		return nil
	}
	m.setStatus("auto-continue: finding more…")
	client := m.api
	ctx := m.reqCtx("autocontinue")
	return func() tea.Msg {
		tracks, err := client.Related(ctx, seed)
		return autoContinueMsg{tracks: tracks, seed: seed, err: err}
	}
}

// continueWith queues an auto-continue batch fetched from seed and plays its
// first new track.
func (m *model) continueWith(batch []api.Track, seed string) {
	// Related lives in explore.go (not the secret-blocked ytmusic.go), so its
	// tracks are already clean. Drop the seed itself to avoid an instant repeat.
	var tracks []api.Track
	for _, t := range batch {
		if t.ID != "" && t.ID != seed {
			tracks = append(tracks, t)
		}
	}
	added := m.appendNew(tracks)
	// The first radio track, unless the user queued something while the fetch
	// was in flight: that plays first, with the batch behind it.
	next := m.queuePos + 1
	if next >= len(m.queue) {
		m.hasCurrent = false
		m.setError("auto-continue: nothing new found")
		return
	}
	skips := m.consecutiveSkips
	m.playAt(next)
	m.consecutiveSkips = skips // a failure skip that fetched this batch still counts
	m.setStatus(fmt.Sprintf("auto-continue: added %d tracks", added))
}

// autoContinueAhead fetches the auto-continue batch while the queue's last
// track is still playing, so running out of queue starts the next track from a
// prefetched URL instead of waiting on Related and then yt-dlp. The batch is
// held, not queued: anything the user queues before this track ends still
// plays first. One fetch per seed; continueRadio consumes the result.
func (m *model) autoContinueAhead() tea.Cmd {
	if !m.cfg.AutoContinue || m.shuffle || m.repeat != repeatOff ||
		!m.currentAtQueuePos() || m.queuePos != len(m.queue)-1 || m.aheadSeed == m.current.ID {
		return nil
	}
	seed := m.current.ID
	m.aheadSeed, m.aheadTracks = seed, nil
	client := m.api
	ctx := m.reqCtx("autoahead")
	return func() tea.Msg {
		tracks, err := client.Related(ctx, seed)
		return autoAheadMsg{tracks: tracks, seed: seed, err: err}
	}
}

// pollPlayer refreshes the player snapshot and reacts to its events: an mpv
// respawn, a finished track, a load/playback failure. Runs on every tick and on
// each playerEventMsg; every event is consumed once, so the two can't double up.
func (m *model) pollPlayer() []tea.Cmd {
	var cmds []tea.Cmd
	// Handle an automatic mpv respawn before refreshing the snapshot: the
	// stale snapshot still holds the pre-crash position needed to resume.
	if m.player.Restarted() {
		if c := m.resumeAfterRestart(); c != nil {
			cmds = append(cmds, c)
		}
	}
	m.playerState = m.player.State()
	if m.player.TrackEnded() {
		if c := m.nextTrack(); c != nil {
			cmds = append(cmds, c)
		}
	}
	// React to stream-load/playback failures: retry once with a fresh URL,
	// then skip — playback must never silently stop mid-queue.
	if e, permanent := m.player.LoadError(); e != "" {
		if c := m.handlePlaybackFailure(e, permanent); c != nil {
			cmds = append(cmds, c)
		}
	}
	return cmds
}

// maxTrackRetries is how many times a failing track is reloaded (with a freshly
// resolved stream URL) before being skipped so the queue keeps moving.
const maxTrackRetries = 1

// maxFailureSkips stops playback after this many tracks fail in a row under
// auto-continue, where the queue keeps growing and never runs out of tries.
const maxFailureSkips = 10

// handlePlaybackFailure reacts to a load/stream failure: retry the current
// track once with a fresh URL, then give up and advance the queue. A permanent
// failure (bot check, removed video) skips at once — a retry can't help. Worst
// case is a skipped track — never silently stopped playback.
func (m *model) handlePlaybackFailure(errMsg string, permanent bool) tea.Cmd {
	if !m.hasCurrent {
		m.setError(errMsg)
		return nil
	}
	if m.queuePos < 0 || m.queuePos >= len(m.queue) {
		m.setError(errMsg)
		if len(m.queue) == 0 {
			// Nothing left to advance to: drop the phantom now-playing state
			// instead of leaving a dead track on the bar and MPRIS.
			m.hasCurrent = false
			return nil
		}
		// The playing entry was deleted from the queue (queuePos == -1 is normal
		// here). Recover by advancing into the queue rather than stopping dead.
		return m.nextTrack()
	}
	if m.current.ID != m.queue[m.queuePos].ID {
		// The playing entry was deleted while it played, so queuePos points at a
		// neighbour. Retrying would reload that neighbour and seek it to this
		// track's position — advance instead.
		m.setError(errMsg)
		return m.nextTrack()
	}
	if !m.player.Alive() {
		m.setError(errMsg + " — audio engine down, restart the app")
		return nil
	}
	if m.retryID != m.current.ID {
		m.retryID = m.current.ID
		m.retries = 0
	}
	if m.retries < maxTrackRetries && !permanent {
		m.retries++
		pos := m.playerState.Position
		m.setStatus(errMsg + " — retrying…")
		// A stall (watchdog) leaves the URL cached, unlike an mpv stream error —
		// drop it so the retry really resolves a fresh one.
		m.player.Invalidate(m.current.ID)
		m.playAt(m.queuePos)
		m.retryFrom = 0
		if pos > 5 {
			m.pendingSeek = pos // mid-track failure: resume there, don't restart
			m.retryFrom = pos
		}
		return nil
	}
	m.setError(errMsg + " — skipping track")
	from := m.queuePos
	skips := m.consecutiveSkips + 1
	cmd := m.nextTrack()
	// A non-nil cmd is an auto-continue fetch: the queue ran out, not the tries.
	stuck := cmd == nil && (m.queuePos == from || skips >= len(m.queue))
	if m.hasCurrent && (stuck || m.cfg.AutoContinue && skips >= maxFailureSkips) {
		// nextTrack looped back onto the failing track (repeat-one, one-track
		// queue) or every queued track has failed consecutively (repeat-all or
		// shuffle while offline). Stop instead of cycling yt-dlp forever.
		m.hasCurrent = false
		m.consecutiveSkips = 0
		m.player.Stop()
		m.setError(errMsg + " — no playable track")
		return nil
	}
	if m.hasCurrent {
		// playAt inside nextTrack clears consecutiveSkips for manual starts;
		// restore the failure-skip count so an offline loop still hits the cap.
		m.consecutiveSkips = skips
	}
	return cmd
}

// resumeAfterRestart reloads the current track after the player auto-respawned
// a crashed mpv, seeking back to (roughly) where playback died. Must run while
// m.playerState still holds the pre-crash snapshot.
func (m *model) resumeAfterRestart() tea.Cmd {
	if !m.hasCurrent {
		m.setStatus("audio engine restarted")
		return nil
	}
	if !m.currentAtQueuePos() {
		// The playing track was deleted from the queue while it played, so
		// queuePos points at a neighbour (or -1). Don't reload that neighbour at
		// the deleted track's timestamp — advance into the queue or stop.
		m.setStatus("audio engine restarted")
		if len(m.queue) == 0 {
			m.hasCurrent = false
			return nil
		}
		return m.nextTrack()
	}
	pos := m.playerState.Position
	m.setStatus("audio engine restarted — resuming")
	m.playAt(m.queuePos)
	if pos > 1 {
		m.pendingSeek = pos
	}
	return nil
}

// stallTimeout is how long the position may stay frozen while nominally
// playing before the watchdog treats the track as stalled. Generous enough to
// ride out buffering after a network blip (mpv's own reconnect window is 15s).
const stallTimeout = 20 * time.Second

// watchdogCheck catches the silent failure mode: mpv neither playing nor
// erroring (e.g. stuck paused-for-cache forever after the network dropped).
// A frozen position while unpaused is treated like a stream failure.
func (m *model) watchdogCheck() tea.Cmd {
	st := m.playerState
	playing := m.hasCurrent && !st.Paused && !st.Idle && !st.Loading && st.Duration > 0
	if !playing {
		m.stallAt = time.Time{}
		return nil
	}
	if st.Position != m.stallPos || m.stallAt.IsZero() {
		m.stallPos = st.Position
		m.stallAt = time.Now()
		return nil
	}
	if time.Since(m.stallAt) >= stallTimeout {
		m.stallAt = time.Now() // re-arm; the failure handler takes over
		return m.handlePlaybackFailure("playback stalled", false)
	}
	return nil
}

// togglePlayback is the play/pause action (Space, MPRIS PlayPause). When
// nothing is loaded but a queue is present (a restored session, or the queue
// ran out) it starts playback at the queue position rather than toggling a
// paused mpv that has no file — so resuming is just "press play".
func (m *model) togglePlayback() {
	if !m.hasCurrent && len(m.queue) > 0 {
		idx := m.queuePos
		if idx < 0 || idx >= len(m.queue) {
			idx = 0
		}
		m.playAt(idx)
		return
	}
	m.player.PlayPause()
	if m.hasCurrent {
		// Reflect the toggle immediately so the play/pause icon and MPRIS don't
		// lag up to the 2s paused tick cadence behind mpv's property-change echo.
		m.playerState.Paused = !m.playerState.Paused
		m.pushMPRIS()
	}
}

func (m *model) prevTrack() {
	if len(m.queue) == 0 {
		return
	}
	// Restart current track if more than 3s in; otherwise go to previous.
	// SeekAbs, not a relative seek by the cached position: that is up to one
	// tick stale, so the restart could land a fraction of a second in.
	if m.playerState.Position > 3 {
		m.player.SeekAbs(0)
		return
	}
	// When the playing track was deleted from the queue, queuePos already
	// stepped back onto its predecessor (or -1 if it was index 0).
	prev := m.queuePos - 1
	if m.hasCurrent && !m.currentAtQueuePos() {
		prev = m.queuePos
	}
	if prev >= 0 && prev < len(m.queue) {
		m.playAt(prev)
	} else {
		m.player.SeekAbs(0)
	}
}

func (m *model) doSearch(query string) tea.Cmd {
	m.searchGen++
	m.searchContinuation = ""
	m.searchMoreLoading = false
	gen := m.searchGen
	client := m.api
	ctx := m.reqCtx("search")
	return func() tea.Msg {
		// SearchSongsPage filters to the Songs tab so results are the official
		// audio (ATV) versions with proper title/artist/album, not music videos,
		// and returns a continuation token for lazily loading further pages.
		tracks, next, err := client.SearchSongsPage(ctx, query, "")
		return searchDoneMsg{tracks: tracks, next: next, gen: gen, err: err}
	}
}

// loadMoreSearch fetches the next page of search results and appends them. It is
// triggered when the cursor reaches the end of the current results.
func (m *model) loadMoreSearch() tea.Cmd {
	token := m.searchContinuation
	if token == "" || m.searchMoreLoading {
		return nil
	}
	m.searchContinuation = "" // consume; the response refills it (prevents double-fire)
	m.searchMoreLoading = true
	gen := m.searchGen
	client := m.api
	ctx := m.reqCtx("search")
	return func() tea.Msg {
		tracks, next, err := client.SearchSongsPage(ctx, "", token)
		return searchMoreMsg{tracks: tracks, next: next, token: token, gen: gen, err: err}
	}
}

func (m *model) setStatus(s string) {
	m.status = s
	m.statusErr = false
	m.statusAt = time.Now()
}

func (m *model) setError(s string) {
	m.status = s
	m.statusErr = true
	m.statusAt = time.Now()
}
