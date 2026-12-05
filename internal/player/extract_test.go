package player

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// fakeYtdlp writes a shell script to a temp dir and puts it on PATH as
// "yt-dlp". The script's stdout becomes extractURL's returned URL (when exit
// code is 0) and its stderr becomes the error message (when exit code != 0).
// t.TempDir() is cleaned up automatically, including the fake binary, so each
// test gets a pristine PATH.
//
// ytdlpPath is a sync.OnceValues cached at package init, so without resetting
// it the first test's LookPath result would persist for all later tests —
// including ones that change PATH. We reassign it to a fresh OnceValues so
// each test gets a clean lookup.
func fakeYtdlp(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "yt-dlp")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	ytdlpPath = sync.OnceValues(func() (string, error) { return exec.LookPath("yt-dlp") })
}

// TestExtractURLSuccess: a successful yt-dlp run returns the trimmed stdout as
// the stream URL with resolved=true. This is the happy path — every track
// change goes through it on a cache miss.
func TestExtractURLSuccess(t *testing.T) {
	fakeYtdlp(t, `echo "https://stream.example/x"`)

	url, resolved, err := extractURL(context.Background(), "dQw4w9WgXcQ")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !resolved {
		t.Fatal("resolved must be true on success")
	}
	if url != "https://stream.example/x" {
		t.Fatalf("url = %q, want %q", url, "https://stream.example/x")
	}
}

// TestExtractURLNotFound: when yt-dlp is absent from PATH, extractURL must
// return errNoYtdlp specifically (not a generic "exec: ..." error), so the TUI
// can show "install yt-dlp" instead of a confusing system error. This is the
// only error path the TUI translates into an actionable message.
func TestExtractURLNotFound(t *testing.T) {
	// Empty PATH — no yt-dlp, nothing.
	t.Setenv("PATH", t.TempDir())
	// Reset the cached lookpath — without this, the result from a previous
	// test's fakeYtdlp would still be cached and mask the "not found" path.
	ytdlpPath = sync.OnceValues(func() (string, error) { return exec.LookPath("yt-dlp") })

	_, _, err := extractURL(context.Background(), "dQw4w9WgXcQ")
	if !errors.Is(err, errNoYtdlp) {
		t.Fatalf("error = %v, want errNoYtdlp", err)
	}
}

// TestExtractURLFailureSurfacesStderr: yt-dlp returns a human-readable reason
// on failure (age-gate, geo-block, bot check). extractURL must surface that
// reason — not a generic "exit status 1" — so the TUI can show the user
// something actionable.
func TestExtractURLFailureSurfacesStderr(t *testing.T) {
	fakeYtdlp(t, `echo "ERROR: video unavailable" >&2; exit 1`)

	_, resolved, err := extractURL(context.Background(), "dQw4w9WgXcQ")
	if resolved {
		t.Fatal("resolved must be false on failure")
	}
	if err == nil {
		t.Fatal("expected an error on failure")
	}
	if !strings.Contains(err.Error(), "video unavailable") {
		t.Fatalf("error = %q, want it to contain 'video unavailable'", err.Error())
	}
}

// TestExtractURLCancellation: a cancelled context must make extractURL return
// promptly (not wait the full loadTimeout = 60s). Without this, a user who
// skips quickly through a queue would be stuck waiting for each abandoned
// resolve to time out before the next skip becomes responsive.
func TestExtractURLCancellation(t *testing.T) {
	fakeYtdlp(t, `sleep 5`)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, resolved, err := extractURL(ctx, "dQw4w9WgXcQ")
	if resolved {
		t.Fatal("resolved must be false on cancellation")
	}
	if err == nil {
		t.Fatal("expected an error on cancellation")
	}
}

// TestExtractURLInvalidVideoID: a videoID with characters outside the YouTube
// alphabet must be rejected before any subprocess is spawned. The id is
// interpolated into a URL and passed to yt-dlp; an unvalidated id could
// smuggle extra URL components or argv content into the subprocess.
func TestExtractURLInvalidVideoID(t *testing.T) {
	// Even with a working yt-dlp, invalid ids must not reach it.
	fakeYtdlp(t, `echo "should not be called"`)

	_, resolved, err := extractURL(context.Background(), "has spaces")
	if resolved {
		t.Fatal("resolved must be false for invalid video id")
	}
	if err == nil {
		t.Fatal("expected an error for invalid video id")
	}
}

// TestExtractURLEmptyOutput: yt-dlp returning an empty URL (no stdout) must be
// treated as a failure. An empty URL handed to mpv would cause it to error out
// with a confusing message the user can't act on.
func TestExtractURLEmptyOutput(t *testing.T) {
	fakeYtdlp(t, `echo ""`)

	_, resolved, err := extractURL(context.Background(), "dQw4w9WgXcQ")
	if resolved {
		t.Fatal("resolved must be false on empty output")
	}
	if err == nil {
		t.Fatal("expected an error on empty output")
	}
}

// TestExtractURLTrimsWhitespace: yt-dlp's output may carry a trailing newline.
// extractURL must trim it — an untrimmed URL with a newline would fail to
// connect because mpv would try to open a URL ending in \n.
func TestExtractURLTrimsWhitespace(t *testing.T) {
	// echo adds a newline; the script returns "url\n" which must be trimmed.
	fakeYtdlp(t, `echo "https://stream.example/trimmed"`)

	url, resolved, err := extractURL(context.Background(), "dQw4w9WgXcQ")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !resolved {
		t.Fatal("resolved must be true")
	}
	if url != "https://stream.example/trimmed" {
		t.Fatalf("url = %q, want %q (trailing newline must be trimmed)", url, "https://stream.example/trimmed")
	}
}

// TestYtdlpReasonUTF8Safe: capping a long stderr line with multi-byte UTF-8
// characters must never split a rune mid-sequence.
func TestYtdlpReasonUTF8Safe(t *testing.T) {
	long := strings.Repeat("音", 250)
	got := ytdlpReason([]byte("ERROR: " + long))
	if !utf8.ValidString(got) {
		t.Fatalf("ytdlpReason produced invalid UTF-8: %q", got)
	}
	if len([]rune(got)) != 200 {
		t.Fatalf("rune length = %d, want 200", len([]rune(got)))
	}
}

// TestParseResolve: "<available_at> <url>" output splits into both parts; a
// bare URL or yt-dlp's "NA" placeholder means playable now.
func TestParseResolve(t *testing.T) {
	cases := []struct {
		in   string
		url  string
		unix int64
	}{
		{"1796464065 https://s/x\n", "https://s/x", 1796464065},
		{"NA https://s/x\n", "https://s/x", 0},
		{"https://s/x\n", "https://s/x", 0},
		{"\n", "", 0},
	}
	for _, c := range cases {
		url, at := parseResolve([]byte(c.in))
		var got int64
		if !at.IsZero() {
			got = at.Unix()
		}
		if url != c.url || got != c.unix {
			t.Errorf("parseResolve(%q) = %q, %d; want %q, %d", c.in, url, got, c.url, c.unix)
		}
	}
}

// TestExtractURLFallbackCookiesAndWait: when visionos fails (bot check), the
// fallback resolve carries the configured browser cookies, and its URL is held
// back until available_at — a TV-client URL handed to mpv earlier 403s.
func TestExtractURLFallbackCookiesAndWait(t *testing.T) {
	log := filepath.Join(t.TempDir(), "args")
	at := time.Now().Add(1500 * time.Millisecond).Unix()
	fakeYtdlp(t, `echo "$@" >> `+log+`
case "$2" in
*=visionos) echo "ERROR: Sign in to confirm you're not a bot" >&2; exit 1;;
esac
echo "`+strconv.FormatInt(at, 10)+` https://stream.example/tv"`)
	SetCookiesFromBrowser("firefox")
	t.Cleanup(func() { SetCookiesFromBrowser("") })

	url, resolved, err := extractURL(context.Background(), "dQw4w9WgXcQ")
	if err != nil || !resolved || url != "https://stream.example/tv" {
		t.Fatalf("extractURL = %q, %v, %v", url, resolved, err)
	}
	if time.Now().Unix() < at {
		t.Fatal("returned before available_at")
	}
	b, _ := os.ReadFile(log)
	calls := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(calls) != 2 || strings.Contains(calls[0], "--cookies") ||
		!strings.Contains(calls[1], "--cookies-from-browser firefox") {
		t.Fatalf("yt-dlp calls:\n%s", b)
	}
}

// TestExtractURLWaitCancelled: waiting for available_at must honour ctx, so a
// superseded load doesn't sit out the full wait.
func TestExtractURLWaitCancelled(t *testing.T) {
	fakeYtdlp(t, `echo "`+strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)+` https://s/x"`)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, resolved, _ := extractURL(ctx, "dQw4w9WgXcQ"); resolved {
		t.Fatal("resolved despite cancelled wait")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("wait ignored ctx")
	}
}
