package player

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// loadTimeout caps how long a single yt-dlp stream extraction may run before it
// is abandoned, so a hung extraction can't pin the player in "loading" forever.
const loadTimeout = 60 * time.Second

// socketPathFor returns a per-process IPC socket path plus a directory to clean
// up on shutdown ("" when nothing was created). The mpv IPC socket accepts
// arbitrary commands (including `run`, i.e. code execution), so it goes in
// $XDG_RUNTIME_DIR — a per-user 0700 directory — rather than the shared /tmp,
// where another local user could connect if the umask allowed it. Without a
// runtime dir a private 0700 directory is created under the temp dir instead of
// falling back to the shared one; the pid suffix keeps instances from colliding.
func socketPathFor() (sockPath, cleanupDir string) {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir != "" {
		return filepath.Join(dir, fmt.Sprintf("ytmusic-mpv-%d.sock", os.Getpid())), ""
	}
	tmp, err := os.MkdirTemp(os.TempDir(), "ytmusic-mpv-")
	if err != nil {
		// Last resort: still better than no socket at all.
		return filepath.Join(os.TempDir(), fmt.Sprintf("ytmusic-mpv-%d.sock", os.Getpid())), ""
	}
	return filepath.Join(tmp, fmt.Sprintf("mpv-%d.sock", os.Getpid())), tmp
}

type State struct {
	Position float64
	Duration float64
	Volume   float64
	Paused   bool
	Idle     bool
	Loading  bool
	Muted    bool
}

type Player struct {
	cmd          *exec.Cmd
	procMu       sync.Mutex // serializes mpv process kill/spawn (recover vs Close)
	sockPath     string
	cleanupDir   string // private temp dir for the socket ("" when XDG_RUNTIME_DIR was used)
	conn         net.Conn
	mu           sync.Mutex         // protects state, conn, loadGen, loadCancel, playingID, urlCache, inflight, resolvingGen, deferred
	sendCh       chan []byte        // serialized writes
	loadGen      int                // epoch token: cancels stale async loads
	loadCancel   context.CancelFunc // cancels the in-flight load's yt-dlp, if any
	playingID    string             // videoID mpv actually has open (cache invalidation on stream error)
	pendingID    string             // videoID of the most recent loadfile, promoted on start-file
	state        State
	lastErr      string                     // most recent load/playback failure, for the UI
	lastErrFinal bool                       // lastErr can't be fixed by a retry (see ResolveError)
	restarted    bool                       // set after an automatic mpv respawn; polled by the TUI
	alive        bool                       // readLoop running; false once recovery has given up
	respawns     int                        // consecutive respawn attempts (reset after a stable session)
	spawnedAt    time.Time                  // when the current mpv process started (not the current connection)
	resolveSeq   int                        // monotonic claim id, so a late release can't cancel a newer claim
	urlCache     map[string]cachedURL       // videoID -> resolved stream URL (prefetch)
	inflight     map[string]inflightResolve // videoID -> cancel + claim generation
	inflightFIFO []string                   // claim order, oldest first (eviction queue)
	resolvingGen int                        // loadGen of the Load still resolving its URL (0: none)
	deferred     []string                   // Prefetch ids held back until that resolve finishes
	notifyFn     atomic.Pointer[func()]     // SetNotify callback
	done         chan struct{}              // signalled on natural end-of-file
	closed       chan struct{}              // closed once on shutdown
	closeOnce    sync.Once
	baseCtx      context.Context    // parent of every resolve ctx; cancelled by Close
	baseCancel   context.CancelFunc // set in New, then immutable
}

// inflightResolve is one claimed resolve slot. gen distinguishes successive
// claims of the same videoID so a goroutine whose claim was already evicted
// can't cancel its replacement on the way out. done is closed once the resolve
// has finished (after a successful result is cached), so a Load of the same id
// can wait on it instead of starting over.
type inflightResolve struct {
	cancel context.CancelFunc
	gen    int
	done   chan struct{}
}

// cachedURL is a yt-dlp-resolved stream URL with the time it was resolved.
// googlevideo URLs carry an `expire` param (hours out); urlTTL keeps us well
// inside that window so a prefetched URL is never stale when finally played.
type cachedURL struct {
	url string
	at  time.Time
}

const urlTTL = 30 * time.Minute

// maxURLCache caps the resolved-URL cache. Prefetching only needs the next few
// tracks; the cap keeps the per-put eviction sweep bounded no matter how long
// the session runs.
const maxURLCache = 64

type ipcCmd struct {
	Command []any `json:"command"`
}

// ipcResp is the subset of mpv's IPC reply/event schema this client reads;
// command acknowledgements are ignored, so error/request_id are not decoded.
type ipcResp struct {
	Data   any    `json:"data"`
	Event  string `json:"event"`
	ID     int    `json:"id"`
	Reason string `json:"reason"`
}

// spawnMPV starts a fresh mpv subprocess serving IPC on sockPath. Shared by the
// initial startup and crash-recovery respawn so both run identical flags.
func spawnMPV(sockPath string) (*exec.Cmd, error) {
	// MPRIS is served in-process (see internal/mpris); the mpv-mpris plugin is no
	// longer loaded, so media-key controls map straight to the app's queue.
	args := []string{
		"--no-video",
		"--idle=yes",
		"--input-ipc-server=" + sockPath,
		"--really-quiet",
		"--no-terminal",

		// Memory footprint: mpv's default demuxer cache (150 MiB forward +
		// 50 MiB back) is sized for video. For audio-only streaming at up to
		// 320 kbps (≈ 40 KB/s) a 4 MiB forward buffer holds ~100 s ahead,
		// which is more than sufficient and cuts RSS by ~80–90 MB.
		"--demuxer-max-bytes=4MiB",
		"--demuxer-max-back-bytes=2MiB",

		// We resolve stream URLs ourselves via yt-dlp; suppress mpv's own
		// ytdl hook (a Lua script that would otherwise be loaded and run the
		// separate yt-dlp path in parallel, wasting a Lua runtime and memory).
		"--ytdl=no",

		// Don't load user-installed mpv scripts or the on-screen controller —
		// both irrelevant for a headless audio-only subprocess.
		"--load-scripts=no",
		"--osc=no",

		// Robustness: googlevideo connections get reset routinely mid-stream.
		// Let ffmpeg transparently reconnect instead of surfacing a transient
		// drop as a fatal stream error, and fail a truly dead connection in
		// seconds (default 60) so the TUI's retry path kicks in promptly.
		"--stream-lavf-o=reconnect=1,reconnect_streamed=1,reconnect_delay_max=5",
		"--network-timeout=15",
	}

	cmd := exec.Command("mpv", args...)
	// glibc creates up to 8×ncores 64 MiB malloc arenas for a threaded process
	// and rarely returns freed pages, which alone accounts for tens of MB of
	// mpv's RSS. One arena is plenty for audio decoding (allocation contention
	// is negligible at ~44 kHz), and a low trim threshold hands freed pages
	// back to the kernel between tracks.
	cmd.Env = append(os.Environ(),
		"MALLOC_ARENA_MAX=1",
		"MALLOC_TRIM_THRESHOLD_=131072",
	)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start mpv: %w", err)
	}
	return cmd, nil
}

// New starts mpv and restores the given initial volume (0–150) once connected.
func New(volume float64) (*Player, error) {
	volume = clampVolume(volume)
	sockPath, cleanupDir := socketPathFor()
	os.Remove(sockPath) //nolint:errcheck

	cmd, err := spawnMPV(sockPath)
	if err != nil {
		if cleanupDir != "" {
			os.RemoveAll(cleanupDir) //nolint:errcheck
		}
		return nil, err
	}

	p := &Player{
		cmd:        cmd,
		sockPath:   sockPath,
		cleanupDir: cleanupDir,
		sendCh:     make(chan []byte, 64),
		done:       make(chan struct{}, 1),
		closed:     make(chan struct{}),
		alive:      true,
		spawnedAt:  time.Now(),
		state: State{
			Volume: volume,
			Idle:   true,
		},
	}

	conn, err := dialWithRetry(sockPath, 30, 100*time.Millisecond, p.closed)
	if err != nil {
		reap(cmd)
		if cleanupDir != "" {
			os.RemoveAll(cleanupDir) //nolint:errcheck
		}
		return nil, fmt.Errorf("connect mpv IPC: %w", err)
	}
	p.conn = conn
	p.baseCtx, p.baseCancel = context.WithCancel(context.Background())

	go p.writeLoop()
	go p.readLoop()

	p.observeProperties()

	// Restore the saved volume (mpv starts at 100 by default).
	p.SetVolume(volume)

	return p, nil
}

// observeProperties (re)subscribes the property observations the state snapshot
// depends on. Must run after every new IPC connection.
func (p *Player) observeProperties() {
	p.send([]any{"observe_property", 1, "time-pos"})
	p.send([]any{"observe_property", 2, "duration"})
	p.send([]any{"observe_property", 3, "pause"})
	p.send([]any{"observe_property", 4, "volume"})
	p.send([]any{"observe_property", 5, "idle-active"})
	p.send([]any{"observe_property", 6, "mute"})
}

// dialWithRetry connects to the mpv IPC socket, retrying until attempts run out.
// abort short-circuits the wait so Close() isn't stuck behind a full retry budget
// (recover holds procMu across this call, and Close blocks on procMu).
func dialWithRetry(path string, attempts int, delay time.Duration, abort <-chan struct{}) (net.Conn, error) {
	var (
		conn net.Conn
		err  error
	)
	for range attempts {
		conn, err = net.Dial("unix", path)
		if err == nil {
			return conn, nil
		}
		select {
		case <-abort:
			return nil, errors.New("player closed")
		case <-time.After(delay):
		}
	}
	return nil, err
}

// reap kills c and waits for it so a dead mpv never lingers as a zombie. Nil-safe
// and idempotent: Kill on an already-exited process and a repeated Wait both just
// return errors we don't care about.
func reap(c *exec.Cmd) {
	if c == nil || c.Process == nil {
		return
	}
	c.Process.Kill() //nolint:errcheck
	c.Wait()         //nolint:errcheck
}

func (p *Player) writeLoop() {
	for {
		select {
		case <-p.closed:
			return
		case b := <-p.sendCh:
			p.mu.Lock()
			conn := p.conn
			p.mu.Unlock()
			if conn != nil {
				conn.Write(b) //nolint:errcheck
			}
		}
	}
}

// beginLoad resets playback state and returns the new load epoch plus a context
// scoped to this load. A later load (or skip) bumps the epoch and cancels the
// previous context, so a slow/stale yt-dlp extraction is killed immediately
// instead of running to completion and piling up concurrent requests.
func (p *Player) beginLoad(videoID string) (int, context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loadCancel != nil {
		p.loadCancel() // kill any in-flight yt-dlp from the superseded load
	}
	p.loadGen++
	// Hold back prefetches until this load has its URL (see endResolveLocked).
	p.resolvingGen = p.loadGen
	ctx, cancel := context.WithTimeout(p.baseCtx, loadTimeout)
	p.loadCancel = cancel
	p.state.Position = 0
	p.state.Duration = 0
	p.state.Paused = false
	p.state.Idle = false
	p.state.Loading = true
	p.lastErr = ""
	p.lastErrFinal = false
	select {
	case <-p.done:
	default:
	}
	return p.loadGen, ctx
}

// endResolveLocked marks load gen's URL resolve as finished and returns the
// prefetches deferred behind it, for the caller to start once p.mu is released.
// A superseded load returns nothing: the newer one owns the deferred list.
// Caller holds p.mu.
func (p *Player) endResolveLocked(gen int) []string {
	if p.resolvingGen != gen {
		return nil
	}
	p.resolvingGen = 0
	ids := p.deferred
	p.deferred = nil
	return ids
}

func (p *Player) startDeferred(ids []string) {
	for _, id := range ids {
		p.Prefetch(id)
	}
}

func (p *Player) Load(videoID string) {
	gen, ctx := p.beginLoad(videoID)
	// mpv keeps pause across loadfile: picking a track while paused would load
	// it silently paused. Playing something new means playing it.
	p.send([]any{"set_property", "pause", false})

	// Cache hit (prefetched while the previous track played): skip yt-dlp and
	// hand the URL straight to mpv — the common auto-advance path is instant.
	if url, ok := p.cacheGet(videoID); ok {
		p.mu.Lock()
		if gen != p.loadGen {
			p.mu.Unlock()
			return // a newer Load or a Stop superseded this one while we read the cache
		}
		if p.loadCancel != nil {
			p.loadCancel() // no extraction for this load; release its ctx timer
			p.loadCancel = nil
		}
		p.pendingID = videoID
		p.send([]any{"loadfile", url, "replace"})
		ids := p.endResolveLocked(gen)
		p.mu.Unlock()
		p.startDeferred(ids)
		return
	}

	// Cache miss: the resolve takes seconds, and mpv would keep playing the
	// previous track the whole time — a skip must silence it immediately.
	// (end-file reason "stop" is ignored by scan, so this can't fake a track
	// ending; the loadfile below restarts playback when the URL arrives.)
	p.send([]any{"stop"})

	join, joinGen := p.joinResolve(videoID)

	go func() {
		url, ok := p.awaitResolve(ctx, videoID, join, joinGen)
		var err error
		if !ok && ctx.Err() == nil {
			// Close the window where an in-flight Prefetch finished and cached
			// the URL between cacheGet above and joinResolve.
			url, ok = p.cacheGet(videoID)
		}
		if !ok {
			var resolved bool
			url, resolved, err = extractURL(ctx, videoID)
			if resolved {
				p.cachePut(videoID, url)
			}
		}

		// The epoch check and the loadfile must be one critical section: a Stop()
		// or newer Load() slipping between them would be undone by this send.
		p.mu.Lock()
		ids := p.endResolveLocked(gen)
		p.finishLoadLocked(gen, videoID, url, err)
		p.mu.Unlock()
		p.startDeferred(ids)
	}()
}

// finishLoadLocked delivers a resolved load to mpv, or records why it failed.
// A load superseded by a newer one (or a Stop) does nothing. Caller holds p.mu.
func (p *Player) finishLoadLocked(gen int, videoID, url string, err error) {
	if gen != p.loadGen {
		return // a newer load superseded this one
	}
	if p.loadCancel != nil {
		p.loadCancel() // extraction is done either way; release its ctx timer
		p.loadCancel = nil
	}
	if err != nil {
		p.state.Loading = false
		if errors.Is(err, errNoYtdlp) {
			p.lastErr = "yt-dlp not found in PATH"
			p.lastErrFinal = false
		} else {
			p.lastErr = "could not resolve stream: " + err.Error()
			var re *ResolveError
			if errors.As(err, &re) {
				p.lastErr = "can't play: " + re.Msg
				p.lastErrFinal = re.Permanent
			}
		}
		p.notify()
		return
	}
	p.pendingID = videoID
	p.send([]any{"loadfile", url, "replace"})
}

// joinResolve hands a Load the in-flight prefetch of videoID, if there is one,
// so the load picks up its head start instead of spawning a second yt-dlp. The
// claim is pinned — taken out of the eviction queue — because the prefetches
// that playAt queues right behind the load would otherwise evict it.
func (p *Player) joinResolve(videoID string) (<-chan struct{}, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.inflight[videoID]
	if !ok {
		return nil, 0
	}
	p.inflightFIFO = slices.DeleteFunc(p.inflightFIFO, func(id string) bool { return id == videoID })
	return r.done, r.gen
}

// awaitResolve waits for a joined resolve and returns its cached URL. ok is
// false when there was nothing to join or the resolve failed, and the caller
// resolves on its own (which, after a cancel, fails fast with ctx's error). A
// load that is superseded while waiting cancels the pinned resolve, which is no
// longer capped or evictable.
func (p *Player) awaitResolve(ctx context.Context, videoID string, join <-chan struct{}, joinGen int) (string, bool) {
	if join == nil {
		return "", false
	}
	select {
	case <-join:
		return p.cacheGet(videoID)
	case <-ctx.Done():
		p.releaseResolve(videoID, joinGen)
		return "", false
	}
}

// Prefetch resolves a stream URL in the background and caches it so a later
// Load(videoID) is instant. Safe to call repeatedly and concurrently: it is a
// no-op on a cache hit or when a resolve for the same id is already running, so
// rapid re-triggers (e.g. queue reordering) never spawn duplicate yt-dlp
// processes for the same video — which would otherwise multiply requests to
// YouTube and risk rate limiting. Concurrency is capped at maxInflightResolves.
// While a Load is resolving its own URL the prefetch is deferred until that
// finishes, so warm-ups don't compete with the track the user is waiting on.
func (p *Player) Prefetch(videoID string) {
	if videoID == "" {
		return
	}
	// Own timeout, deliberately not tied to loadCancel: a prefetch warms a future
	// track and must survive the current load being superseded.
	ctx, gen, done, ok := p.claimResolve(videoID)
	if !ok {
		return
	}
	go func() {
		defer p.releaseResolve(videoID, gen)
		defer close(done) // after the cachePut: a joined Load reads the cache on wake
		if url, resolved, _ := extractURL(ctx, videoID); resolved {
			p.cachePut(videoID, url)
		}
	}()
}

// maxInflightResolves caps concurrent background yt-dlp processes. Each costs
// ~50MB of RSS and a YouTube round trip, and every track change asks for a fresh
// prefetchAhead batch — so skipping quickly through a queue would otherwise leave
// dozens running for the full loadTimeout. When the cap is reached the oldest
// resolve is cancelled rather than the new one refused: the newest request
// reflects where the user actually is, and a superseded warm-up is wasted work.
// The deferred list is capped the same way, newest kept.
const maxInflightResolves = 3

// claimResolve reserves a resolve slot for videoID, returning the context the
// resolve must run under and the channel to close when it finishes. It returns
// false when the URL is already cached, another resolve for the same id is
// already running, or a Load is resolving (the id is deferred instead), so each
// video is resolved at most once at a time.
func (p *Player) claimResolve(videoID string) (context.Context, int, chan struct{}, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.cachedLocked(videoID); ok {
		return nil, 0, nil, false // already resolved and still fresh
	}
	if _, ok := p.inflight[videoID]; ok {
		return nil, 0, nil, false
	}
	if p.resolvingGen != 0 {
		p.deferred = slices.DeleteFunc(p.deferred, func(id string) bool { return id == videoID })
		p.deferred = append(p.deferred, videoID)
		if n := len(p.deferred); n > maxInflightResolves {
			p.deferred = slices.Delete(p.deferred, 0, n-maxInflightResolves)
		}
		return nil, 0, nil, false
	}
	if p.inflight == nil {
		p.inflight = make(map[string]inflightResolve)
	}
	for len(p.inflightFIFO) >= maxInflightResolves {
		p.dropResolveLocked(p.inflightFIFO[0])
	}
	ctx, cancel := context.WithTimeout(p.baseCtx, loadTimeout)
	done := make(chan struct{})
	p.resolveSeq++
	p.inflight[videoID] = inflightResolve{cancel: cancel, gen: p.resolveSeq, done: done}
	p.inflightFIFO = append(p.inflightFIFO, videoID)
	return ctx, p.resolveSeq, done, true
}

// releaseResolve drops videoID's claim only when it is still the claim gen
// identifies. An evicted resolve must not cancel the claim that replaced it.
func (p *Player) releaseResolve(videoID string, gen int) {
	p.mu.Lock()
	if cur, ok := p.inflight[videoID]; ok && cur.gen == gen {
		p.dropResolveLocked(videoID)
	}
	p.mu.Unlock()
}

// dropResolveLocked cancels and forgets a resolve. Cancelling one that already
// finished is a no-op, so this doubles as both eviction and cleanup.
func (p *Player) dropResolveLocked(videoID string) {
	if cur, ok := p.inflight[videoID]; ok {
		cur.cancel()
		delete(p.inflight, videoID)
	}
	p.inflightFIFO = slices.DeleteFunc(p.inflightFIFO, func(id string) bool { return id == videoID })
}

// cachedLocked returns videoID's cached URL if present and still inside urlTTL.
// Caller holds p.mu.
func (p *Player) cachedLocked(videoID string) (string, bool) {
	c, ok := p.urlCache[videoID]
	return c.url, ok && time.Since(c.at) <= urlTTL
}

func (p *Player) cacheGet(videoID string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cachedLocked(videoID)
}

// Invalidate drops videoID's cached stream URL so the next Load resolves a fresh
// one. The stream-error path does this itself; failures mpv never reports as an
// error (a stall the TUI's watchdog detects) need it from the caller, or the
// retry would replay the same dead URL.
func (p *Player) Invalidate(videoID string) {
	p.mu.Lock()
	delete(p.urlCache, videoID)
	p.mu.Unlock()
}

func (p *Player) cachePut(videoID, url string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.urlCache == nil {
		p.urlCache = make(map[string]cachedURL)
	}
	// Evict expired entries so a long session doesn't grow the cache unbounded
	// (stale entries are otherwise only skipped on read, never removed). The
	// cache is capped below, so this sweep is O(maxURLCache), not O(session).
	for id, c := range p.urlCache {
		if time.Since(c.at) > urlTTL {
			delete(p.urlCache, id)
		}
	}
	p.urlCache[videoID] = cachedURL{url: url, at: time.Now()}
	// Still over cap (nothing expired): drop the oldest entry so a session that
	// resolves thousands of tracks can't grow the map without bound.
	for len(p.urlCache) > maxURLCache {
		oldest, oldestAt := "", time.Time{}
		for id, c := range p.urlCache {
			if oldest == "" || c.at.Before(oldestAt) {
				oldest, oldestAt = id, c.at
			}
		}
		if oldest == "" {
			break
		}
		delete(p.urlCache, oldest)
	}
}

// errNoYtdlp marks a resolve failure caused by yt-dlp being absent from PATH,
// so the UI can show an actionable message instead of a generic one.
var errNoYtdlp = errors.New("yt-dlp not found in PATH")

// ytdlpPath resolves yt-dlp's location once: PATH doesn't change under a running
// process, and LookPath otherwise re-walked it on every Load miss and Prefetch.
var ytdlpPath = sync.OnceValues(func() (string, error) { return exec.LookPath("yt-dlp") })

// cookiesFromBrowser is yt-dlp's --cookies-from-browser value for the fallback
// resolve ("" = none). Set once at startup, before any resolve runs.
var cookiesFromBrowser string

// SetCookiesFromBrowser makes the fallback resolve send the given browser's
// YouTube cookies (e.g. "firefox"), which gets past YouTube's "confirm you're
// not a bot" check on flagged IPs. Call before New.
func SetCookiesFromBrowser(browser string) { cookiesFromBrowser = browser }

// maxAvailableWait caps how long a resolve waits for a URL's available_at.
const maxAvailableWait = 30 * time.Second

// extractURL resolves a direct stream URL for videoID via yt-dlp. There is no
// watch-page-URL fallback: mpv runs with --ytdl=no, so handing it a watch page
// is a guaranteed playback error — failing fast here lets the caller's
// retry/skip logic react instead.
func extractURL(ctx context.Context, videoID string) (url string, resolved bool, err error) {
	// The id is interpolated into a URL handed to yt-dlp/mpv; reject anything
	// outside the YouTube id alphabet so a malformed API value can't smuggle
	// extra URL components or odd argv content into the subprocesses.
	if !validVideoID(videoID) {
		return "", false, fmt.Errorf("invalid video id %q", videoID)
	}
	ytURL := "https://www.youtube.com/watch?v=" + videoID

	ytdlp, lookErr := ytdlpPath()
	if lookErr != nil {
		return "", false, errNoYtdlp
	}

	// Two attempts: the defaults (minus the slow `tv` client) with browser
	// cookies, and the `visionos` client, whose URLs play immediately at full
	// quality (opus 251) but which supports no cookies (yt-dlp skips it when
	// they're passed) and fails once YouTube bot-checks the IP. With cookies
	// configured, the cookie attempt goes first so a flagged IP doesn't pay
	// for a doomed visionos run on every track.
	type attempt struct{ clients, cookies string }
	attempts := []attempt{{"visionos", ""}, {"default,-tv", ""}}
	if cookiesFromBrowser != "" {
		attempts = []attempt{{"default,-tv", cookiesFromBrowser}, {"visionos", ""}}
	}
	var out []byte
	var firstErr error
	for _, a := range attempts {
		if out, err = ytdlpResolve(ctx, ytdlp, a.clients, ytURL, a.cookies); err == nil || ctx.Err() != nil {
			break
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if err != nil {
		if ctx.Err() == nil && firstErr != nil {
			err = firstErr // the preferred attempt's reason is the relevant one
		}
		// Output() stashes stderr on ExitError; surface its reason so
		// age-gated, geo-blocked and bot-check failures stay distinguishable.
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if reason := ytdlpReason(ee.Stderr); reason != "" {
				return "", false, resolveFailure(reason, cookiesFromBrowser != "")
			}
		}
		return "", false, err
	}
	url, availableAt := parseResolve(out)
	if url == "" {
		return "", false, fmt.Errorf("yt-dlp returned no URL")
	}
	// The TV clients' URLs 403 until available_at (~15s after resolve); yt-dlp's
	// own downloader sleeps until then, and so must we before handing it to mpv.
	if wait := time.Until(availableAt); wait > 0 {
		if wait > maxAvailableWait {
			wait = maxAvailableWait
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return "", false, ctx.Err()
		}
	}
	return url, true, nil
}

// parseResolve splits ytdlpResolve's "<available_at> <url>" output. A missing
// or "NA" timestamp means the URL is playable now.
func parseResolve(out []byte) (url string, availableAt time.Time) {
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return "", time.Time{}
	}
	url = f[len(f)-1]
	if len(f) > 1 {
		if ts, err := strconv.ParseInt(f[0], 10, 64); err == nil && ts > 0 {
			availableAt = time.Unix(ts, 0)
		}
	}
	return url, availableAt
}

// ytdlpResolve runs yt-dlp with the given player clients (and browser cookies,
// if non-empty) and returns "<available_at> <url>" for the bestaudio stream.
func ytdlpResolve(ctx context.Context, ytdlp, clients, ytURL, cookies string) ([]byte, error) {
	args := []string{"--extractor-args", "youtube:player_client=" + clients}
	if cookies != "" {
		args = append(args, "--cookies-from-browser", cookies)
	}
	args = append(args, "-f", "bestaudio", "--print", "%(available_at)s %(url)s", ytURL)
	out, err := exec.CommandContext(ctx, ytdlp, args...).Output()
	if err == nil && len(bytes.TrimSpace(out)) == 0 {
		err = errors.New("yt-dlp returned no URL")
	}
	return out, err
}

// ytdlpReason condenses yt-dlp's stderr to its last non-empty line, capped so a
// verbose traceback can't flood the one-line UI error slot.
func ytdlpReason(stderr []byte) string {
	lines := strings.Split(strings.TrimSpace(string(stderr)), "\n")
	msg := strings.TrimSpace(lines[len(lines)-1])
	if r := []rune(msg); len(r) > 200 {
		msg = string(r[:200])
	}
	return msg
}

// ResolveError is a yt-dlp failure condensed for the one-line status slot.
// Permanent means a retry can't help (bot check, removed/private/blocked/
// age-gated video), so the track should be skipped straight away.
type ResolveError struct {
	Msg       string
	Permanent bool
}

func (e *ResolveError) Error() string { return e.Msg }

// ytdlpPrefix matches yt-dlp's "ERROR: [youtube] <id>: " lead-in.
var ytdlpPrefix = regexp.MustCompile(`^(ERROR:\s*)?(\[[^\]]+\]\s*)?([A-Za-z0-9_-]{11}:\s*)?`)

// permanentReasons are yt-dlp messages (lowercased) a retry can't fix.
var permanentReasons = []string{
	"video unavailable", "private video", "confirm your age", "blocked",
	"not available", "removed", "members-only", "join this channel",
	"premieres in", "terminated",
}

// resolveFailure turns yt-dlp's raw error line into a short message: no
// ERROR/[youtube]/id prefix, no "Use --cookies… / See https://…" advice.
func resolveFailure(reason string, haveCookies bool) *ResolveError {
	low := strings.ToLower(reason)
	if strings.Contains(low, "not a bot") {
		if haveCookies {
			return &ResolveError{"YouTube bot check: browser cookies rejected — sign in to YouTube again", true}
		}
		return &ResolveError{"YouTube bot check: set YTMUSIC_COOKIES_FROM_BROWSER", true}
	}
	msg := ytdlpPrefix.ReplaceAllString(reason, "")
	var keep []string
	for s := range strings.SplitSeq(msg, ". ") {
		if s = strings.TrimSpace(s); s != "" && !strings.Contains(s, "--") && !strings.Contains(s, "http") {
			keep = append(keep, strings.TrimSuffix(s, "."))
		}
	}
	if len(keep) > 0 {
		msg = strings.Join(keep, ". ")
	}
	if r := []rune(msg); len(r) > 120 {
		msg = string(r[:119]) + "…"
	}
	e := &ResolveError{Msg: msg}
	for _, p := range permanentReasons {
		if strings.Contains(low, p) {
			e.Permanent = true
			break
		}
	}
	return e
}

// validVideoID reports whether s looks like a YouTube video id (URL-safe base64
// alphabet). Length is left loose on purpose — ids are 11 chars today, but the
// format isn't contractual.
func validVideoID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

func (p *Player) PlayPause() {
	p.send([]any{"cycle", "pause"})
}

// Play resumes playback (MPRIS Play — explicit, unlike the PlayPause toggle).
func (p *Player) Play() {
	p.send([]any{"set_property", "pause", false})
}

// Pause pauses playback (MPRIS Pause — explicit, unlike the PlayPause toggle).
func (p *Player) Pause() {
	p.send([]any{"set_property", "pause", true})
}

// ToggleMute flips mpv's mute flag. mpv keeps mute independent of volume, so the
// stored volume level (and its display) is unaffected.
func (p *Player) ToggleMute() {
	p.send([]any{"cycle", "mute"})
}

func (p *Player) Seek(seconds float64) {
	p.send([]any{"seek", seconds, "relative"})
}

// SeekAbs seeks to an absolute position in seconds (MPRIS SetPosition).
func (p *Player) SeekAbs(seconds float64) {
	p.send([]any{"seek", seconds, "absolute"})
}

func (p *Player) SetVolume(vol float64) {
	vol = clampVolume(vol)
	p.mu.Lock()
	// Track the target immediately (as nudgeVolume does) so a snapshot read
	// before mpv's property-change echo doesn't snap MPRIS or a subsequent
	// VolumeUp/VolumeDown back to the old level.
	p.state.Volume = vol
	p.mu.Unlock()
	p.send([]any{"set_property", "volume", vol})
}

func clampVolume(vol float64) float64 {
	return min(max(vol, 0), 150)
}

// VolumeUp/VolumeDown nudge the level by 5 and return the new (clamped) value so
// callers can update their display without waiting for the property observer.
func (p *Player) VolumeUp() float64 { return p.nudgeVolume(5) }

func (p *Player) VolumeDown() float64 { return p.nudgeVolume(-5) }

func (p *Player) nudgeVolume(delta float64) float64 {
	p.mu.Lock()
	vol := clampVolume(p.state.Volume + delta)
	// Track the target immediately: a second press before mpv's property-change
	// arrives would otherwise read the old level and compute the same target.
	p.state.Volume = vol
	p.mu.Unlock()
	p.send([]any{"set_property", "volume", vol})
	return vol
}

func (p *Player) Stop() {
	// Cancel any in-flight load and bump the epoch so a pending yt-dlp extraction
	// can't fire loadfile after the stop and resurrect playback (e.g. clearing the
	// queue while a track was still resolving). The send stays under p.mu so a
	// resolver that already passed its epoch check can't slip loadfile in behind.
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loadCancel != nil {
		p.loadCancel()
		p.loadCancel = nil
	}
	p.loadGen++
	p.resolvingGen = 0 // nothing is loading now: later prefetches run straight away
	p.deferred = nil
	p.state.Loading = false
	p.lastErr = ""
	p.lastErrFinal = false
	select {
	case <-p.done:
	default:
	}
	p.send([]any{"stop"})
}

// SetNotify registers fn to be called, on its own goroutine, when a track ends
// or playback fails, so the UI can react at once instead of on its next poll.
func (p *Player) SetNotify(fn func()) { p.notifyFn.Store(&fn) }

// notify fires the SetNotify callback. Lock-free, so it is safe under p.mu.
func (p *Player) notify() {
	if fn := p.notifyFn.Load(); fn != nil {
		go (*fn)()
	}
}

// SetTitle sets mpv's force-media-title so the stream shows a clean track name
// (e.g. in mpv logs) instead of the raw URL. Now-playing metadata for MPRIS
// shells is published separately by internal/mpris.
func (p *Player) SetTitle(title string) {
	if title == "" {
		return
	}
	p.send([]any{"set_property", "force-media-title", title})
}

func (p *Player) State() State {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state
}

// LoadError returns (and clears) the most recent load/playback failure message,
// or "" when none occurred since the last call, and whether a retry is futile
// (bot check, removed video). Polled by the TUI tick so failures surface in the
// status line instead of dying silently.
func (p *Player) LoadError() (msg string, permanent bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	msg, permanent = p.lastErr, p.lastErrFinal
	p.lastErr, p.lastErrFinal = "", false
	return msg, permanent
}

// Restarted reports (and clears) whether the mpv process was automatically
// respawned since the last call. The TUI uses it to reload the current track,
// since all playback state died with the old process.
func (p *Player) Restarted() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.restarted
	p.restarted = false
	return r
}

// Alive reports whether the player still has (or can recover) an mpv process.
// False only after recovery gave up; at that point commands go nowhere and the
// UI should stop retrying.
func (p *Player) Alive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.alive
}

// TrackEnded returns true (and resets) if a track-end event was received since last call.
func (p *Player) TrackEnded() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// send queues an mpv IPC command. Fire-and-forget by design: mpv answers
// commands on the same socket the event stream uses, and nothing correlates
// replies, so there is no error to report — failures surface as missing state
// updates and are handled by readLoop/recover. Takes no lock, so callers may
// hold p.mu (Load and Stop rely on that to make check-then-send atomic).
func (p *Player) send(cmd []any) {
	b, _ := json.Marshal(ipcCmd{Command: cmd})
	b = append(b, '\n')

	// sendCh is never closed. This was a three-way select including <-p.closed,
	// but Go picks uniformly among ready cases, so post-Close sends still enqueued
	// half the time — and the default made the closed case useless as an unblocker.
	if p.isClosed() {
		return
	}
	select {
	case p.sendCh <- b:
	default:
		// channel full (writeLoop wedged); drop the command rather than block
	}
}

// maxRespawns caps consecutive mpv respawn attempts so a crash-looping mpv
// (broken install, repeated OOM kills) can't spin forever. The counter resets
// after a session that stayed up for stableSession.
const (
	maxRespawns   = 3
	stableSession = 60 * time.Second
)

func (p *Player) isClosed() bool {
	select {
	case <-p.closed:
		return true
	default:
		return false
	}
}

// sleep waits d or returns false early when the player is closed.
func (p *Player) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-p.closed:
		return false
	case <-t.C:
		return true
	}
}

// readLoop reads IPC events for the lifetime of the player, surviving both
// dropped connections (redial) and mpv process death (respawn). It exits only
// on shutdown or once the respawn budget is exhausted — in which case the
// failure is surfaced to the UI rather than dying silently.
func (p *Player) readLoop() {
	for {
		p.mu.Lock()
		conn := p.conn
		p.mu.Unlock()
		if conn == nil {
			// Only Close nils conn — a normal shutdown, not an engine failure.
			return
		}

		connStart := time.Now()
		p.scan(conn)

		if p.isClosed() {
			return
		}
		// A connection that died immediately must not spin: recover() redials
		// right away when mpv is still listening.
		if time.Since(connStart) < time.Second && !p.sleep(time.Second) {
			return
		}
		// Uptime of the mpv *process*, not of this connection: a redial after a
		// dropped socket must not restart the clock on a healthy mpv.
		p.mu.Lock()
		if !p.spawnedAt.IsZero() && time.Since(p.spawnedAt) >= stableSession {
			p.respawns = 0 // mpv was stable for a while; forgive past crashes
		}
		p.mu.Unlock()
		if !p.recover() {
			break
		}
	}

	if p.isClosed() {
		return // recover() bailed because we're shutting down, not because mpv died
	}
	p.mu.Lock()
	p.alive = false
	p.state.Idle = true
	p.state.Loading = false
	p.lastErr = "audio engine failed — restart the app"
	p.lastErrFinal = false
	p.mu.Unlock()
	p.notify()
}

// scan consumes IPC events from one connection until it drops.
func (p *Player) scan(conn net.Conn) {
	scanner := bufio.NewScanner(conn)
	// mpv can emit large property payloads; the default 64KiB token cap would
	// end the scan mid-session and look exactly like a clean disconnect.
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		var resp ipcResp
		if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
			continue
		}

		switch resp.Event {
		case "end-file":
			// Only a natural end-of-file means the track finished. Loading a new
			// file emits end-file with reason "stop"/"redirect" for the previous
			// one — ignore those so we don't falsely advance the queue.
			// While a new Load is still resolving its URL (resolvingGen != 0),
			// loadfile hasn't been sent yet, so any end-file belongs to the old
			// track whose stop command is still in flight.
			switch resp.Reason {
			case "eof":
				p.mu.Lock()
				resolving := p.resolvingGen != 0
				p.mu.Unlock()
				if resolving {
					continue
				}
				select {
				case p.done <- struct{}{}:
				default:
				}
				p.notify()
			case "error":
				// mpv couldn't play the stream (expired URL, network, bad format).
				// Drop the cached URL for this track so a retry resolves a fresh
				// one instead of replaying the same dead URL.
				p.mu.Lock()
				if p.resolvingGen != 0 {
					delete(p.urlCache, p.playingID)
					p.mu.Unlock()
					continue
				}
				p.state.Loading = false
				p.lastErr = "playback failed (stream error)"
				p.lastErrFinal = false
				delete(p.urlCache, p.playingID)
				p.mu.Unlock()
				p.notify()
			}
			continue

		case "start-file":
			p.mu.Lock()
			if p.resolvingGen != 0 {
				p.mu.Unlock()
				continue
			}
			p.state.Loading = false
			// mpv has the new file open: only now does an end-file error belong
			// to it rather than to the track it replaced.
			if p.pendingID != "" {
				p.playingID = p.pendingID
			}
			p.mu.Unlock()
			continue

		case "property-change":
			p.mu.Lock()
			switch resp.ID {
			case 1:
				if v, ok := resp.Data.(float64); ok && p.resolvingGen == 0 {
					p.state.Position = v
					if v > 0 {
						p.state.Loading = false
					}
				}
			case 2:
				if v, ok := resp.Data.(float64); ok && p.resolvingGen == 0 {
					p.state.Duration = v
				}
			case 3:
				if v, ok := resp.Data.(bool); ok {
					p.state.Paused = v
				}
			case 4:
				if v, ok := resp.Data.(float64); ok {
					p.state.Volume = v
				}
			case 5:
				if v, ok := resp.Data.(bool); ok {
					p.state.Idle = v
				}
			case 6:
				if v, ok := resp.Data.(bool); ok {
					p.state.Muted = v
				}
			}
			p.mu.Unlock()
		}
	}
}

// recover re-establishes IPC after a disconnect: first by redialing (mpv alive,
// connection dropped), then by respawning the mpv process (it died). Returns
// false on shutdown or once the respawn budget is spent.
func (p *Player) recover() bool {
	// The connection may have dropped while mpv itself is fine — try redialing.
	for range 5 {
		if p.isClosed() {
			return false
		}
		if conn, err := net.Dial("unix", p.sockPath); err == nil {
			p.adoptConn(conn)
			return true
		}
		if !p.sleep(200 * time.Millisecond) {
			return false
		}
	}

	// Socket gone — mpv is dead. Respawn it.
	for {
		p.procMu.Lock()
		if p.isClosed() {
			p.procMu.Unlock()
			return false
		}
		p.mu.Lock()
		if p.respawns >= maxRespawns {
			p.mu.Unlock()
			reap(p.cmd) // still under procMu: the dead process needs waiting on
			p.procMu.Unlock()
			return false
		}
		p.respawns++
		p.mu.Unlock()

		reap(p.cmd)
		os.Remove(p.sockPath) //nolint:errcheck

		cmd, err := spawnMPV(p.sockPath)
		if err == nil {
			conn, derr := dialWithRetry(p.sockPath, 30, 100*time.Millisecond, p.closed)
			if derr == nil {
				p.cmd = cmd
				p.mu.Lock()
				// Playback state died with the old process; keep user settings.
				p.state = State{Volume: p.state.Volume, Muted: p.state.Muted, Idle: true}
				p.restarted = true
				p.spawnedAt = time.Now()
				p.mu.Unlock()
				p.procMu.Unlock()
				p.adoptConn(conn)
				p.notify()
				return true
			}
			reap(cmd)
		}
		p.procMu.Unlock()
		if !p.sleep(time.Second) {
			return false
		}
	}
}

// adoptConn swaps in a new IPC connection and replays per-connection setup
// (property observation, volume/mute restore).
func (p *Player) adoptConn(conn net.Conn) {
	p.mu.Lock()
	// The closed check must be inside the lock: Close() nils p.conn under the
	// same mutex, and a check outside it would let this resurrect the field.
	if p.isClosed() {
		p.mu.Unlock()
		conn.Close() //nolint:errcheck
		return
	}
	if p.conn != nil {
		p.conn.Close() //nolint:errcheck
	}
	p.conn = conn
	vol := p.state.Volume
	muted := p.state.Muted
	p.mu.Unlock()

	p.observeProperties()
	p.SetVolume(vol)
	p.send([]any{"set_property", "mute", muted})
}

// Close shuts the player down. Safe to call more than once.
func (p *Player) Close() {
	p.closeOnce.Do(func() {
		close(p.closed) // stops writeLoop and the reconnect loop; gates send()
		p.baseCancel()  // kills every in-flight yt-dlp: current load and prefetches

		p.mu.Lock()
		conn := p.conn
		p.conn = nil
		p.mu.Unlock()

		if conn != nil {
			conn.Close() //nolint:errcheck
		}
		// procMu: if recover() is mid-respawn it finishes first, so the process
		// killed here is the current one — a freshly respawned mpv can't leak.
		p.procMu.Lock()
		reap(p.cmd)
		p.procMu.Unlock()
		os.Remove(p.sockPath) //nolint:errcheck
		if p.cleanupDir != "" {
			os.RemoveAll(p.cleanupDir) //nolint:errcheck
		}
	})
}
