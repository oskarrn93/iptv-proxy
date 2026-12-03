package iptvproxy

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testFeedConfig is the config every test feed starts from; the "alice"/
// "secret" pair it carries is what resolveStreamLinks asserts rewritten links
// contain.
func testFeedConfig(upstream string) FeedConfig {
	return FeedConfig{
		Name:        "test",
		UpstreamURL: upstream,
		Credentials: Credentials{Username: "alice", Password: "secret"},
		Timeout:     5 * time.Second,
	}
}

// disabledClientBuffer is what every test builds its feedService with unless
// it's specifically exercising the delay buffer — most tests assert on
// timing or exact byte sequences that a several-second delay would make slow
// or awkward to express.
var disabledClientBuffer = ClientBufferConfig{Enabled: new(false)}

// buildService constructs a feedService from cfg, wiring up the repository,
// logger, and metrics every caller would otherwise spell out identically.
func buildService(cfg FeedConfig) (*feedService, error) {
	return newFeedService(cfg, newUpstreamRepository(testLogger(), cfg.Timeout), testLogger(), newFeedMetrics(cfg.Name, true, testLogger()), disabledClientBuffer)
}

func newServiceFor(t *testing.T, cfg FeedConfig) *feedService {
	t.Helper()
	s, err := buildService(cfg)
	require.NoError(t, err)
	return s
}

func newTestService(t *testing.T, upstream string) *feedService {
	t.Helper()
	return newServiceFor(t, testFeedConfig(upstream))
}

// rewriteBody rewrites a playlist held in memory, adapting it to
// rewritePlaylist's streaming signature.
func rewriteBody(s *feedService, body []byte, srcURL *url.URL) (string, error) {
	return s.rewritePlaylist(bytes.NewReader(body), srcURL, int64(len(body)), s.writeStreamURI)
}

// newCountingPlaylistUpstream serves a fixed playlist and counts how many
// times it was actually fetched, so cache behavior can be asserted on.
func newCountingPlaylistUpstream(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write([]byte("#EXTM3U\nsegment1.ts\n"))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// streamLinkPattern extracts the prefix/username/password/rest path segments
// from one rewritten stream link, e.g. "/live/alice/secret/12345.ts". The
// prefix segment's charset is restricted the same as username/password (word
// chars only) so the match can't slide left into a preceding host[:port]
// segment, which may itself contain dots/colons that would otherwise look
// like a valid prefix.
var streamLinkPattern = regexp.MustCompile(`/([A-Za-z0-9_-]+)/([A-Za-z0-9_-]+)/([A-Za-z0-9_-]+)/([^\s"']*)`)

// resolveStreamLinks finds every rewritten stream link in out and turns each
// back into the upstream URL it stands for, the same way handleStream does —
// asserting along the way that the link really does carry s's own credentials
// where the upstream's would have been.
func resolveStreamLinks(t *testing.T, s *feedService, out string) []string {
	t.Helper()
	matches := streamLinkPattern.FindAllStringSubmatch(out, -1)
	targets := make([]string, 0, len(matches))
	for _, m := range matches {
		assert.Equal(t, s.creds.Username, m[2])
		assert.Equal(t, s.creds.Password, m[3])
		rest, query, _ := strings.Cut(m[4], "?")
		// The link carries an escaped path; handleStream receives it decoded
		// by ServeMux's wildcard matching, so decode before rebuilding.
		decoded, err := url.PathUnescape(rest)
		require.NoError(t, err)
		targets = append(targets, s.streamTarget(m[1], decoded, query).String())
	}
	return targets
}

func TestNewFeedService_InvalidUpstreamURL(t *testing.T) {
	tests := []string{
		"",
		"not a url",
		"ftp://example.com",
		"example.com/get.php", // opaque, no scheme
	}
	for _, u := range tests {
		t.Run(u, func(t *testing.T) {
			_, err := buildService(FeedConfig{
				Name:        "f",
				UpstreamURL: u,
				Credentials: Credentials{Username: "a", Password: "b"},
				Timeout:     5 * time.Second,
			})
			assert.Error(t, err)
		})
	}
}

// TestNewFeedService_RejectsUnsafeCredentials covers credentials that a stream
// link's path would spell differently than the config does. A feed's own would
// then leave links no client can authenticate against; the upstream's would go
// unrecognized and stay in the link instead of being swapped out. Both are
// startup errors rather than unplayable channels or a quiet leak.
func TestNewFeedService_RejectsUnsafeCredentials(t *testing.T) {
	safe := Credentials{Username: "alice", Password: "secret"}
	tests := map[string]FeedConfig{
		"slash in username":      {Credentials: Credentials{Username: "ali/ce", Password: "secret"}},
		"space in password":      {Credentials: Credentials{Username: "alice", Password: "sec ret"}},
		"question in password":   {Credentials: Credentials{Username: "alice", Password: "sec?ret"}},
		"slash in upstream user": {Credentials: safe, UpstreamURL: "http://upstream.example.com/get.php?username=xtream%2Fuser"},
		"space in upstream pass": {Credentials: safe, UpstreamURL: "http://upstream.example.com/get.php?password=xtream+pass"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := tc
			cfg.Name = "f"
			if cfg.UpstreamURL == "" {
				cfg.UpstreamURL = "http://upstream.example.com/get.php"
			}
			_, err := buildService(cfg)
			assert.Error(t, err)
		})
	}
}

func TestNewFeedService_ValidUpstreamURL(t *testing.T) {
	s := newTestService(t, "http://example.com/get.php?type=m3u")
	assert.Equal(t, "example.com", s.target.Host)
}

// TestEPGTarget covers epgTarget's two shapes: an upstream_url that embeds
// Xtream credentials gets them carried onto /xmltv.php, since that's the
// upstream's own scheme, not something this proxy invents; one with none gets
// a bare /xmltv.php, matching what an upstream with no such scheme expects.
func TestEPGTarget(t *testing.T) {
	t.Run("carries upstream credentials", func(t *testing.T) {
		s := newTestService(t, "http://upstream.example.com/get.php?username=xtreamuser&password=xtreampass")
		target := s.epgTarget()
		assert.Equal(t, "http://upstream.example.com/xmltv.php?password=xtreampass&username=xtreamuser", target.String())
	})

	t.Run("no query when upstream has no credentials", func(t *testing.T) {
		s := newTestService(t, "http://upstream.example.com/get.php")
		target := s.epgTarget()
		assert.Equal(t, "http://upstream.example.com/xmltv.php", target.String())
	})
}

// TestRewritePlaylist_BaseURLPerRequest covers auto-detecting the public host
// from the request instead of a configured public_base_url: rewritePlaylist
// writes baseURLPlaceholder into every link, and applyBaseURL — called once
// per response, not once per cached rewrite — substitutes in whichever host
// a given request actually reached the proxy through. The same cached
// rewrite this way serves distinct absolute links to a LAN client and an
// external one.
func TestRewritePlaylist_BaseURLPerRequest(t *testing.T) {
	s := newTestService(t, "http://upstream.example.com/get.php")

	srcURL, _ := url.Parse("http://upstream.example.com/live/index.m3u8")
	body := []byte("#EXTM3U\n#EXTINF:10,\nsegment1.ts\n")

	out, err := rewriteBody(s, body, srcURL)
	require.NoError(t, err)

	assert.Contains(t, out, baseURLPlaceholder+"/stream/")
	assert.NotContains(t, out, "upstream.example.com") // raw upstream host never appears

	for _, host := range []string{"http://192.168.1.50:58033", "https://public.example.com"} {
		resolved := applyBaseURL(out, host)
		assert.Contains(t, resolved, host+"/stream/")
		assert.NotContains(t, resolved, baseURLPlaceholder)
	}
}

func TestRewritePlaylist(t *testing.T) {
	s := newTestService(t, "http://upstream.example.com/get.php")
	srcURL, _ := url.Parse("http://upstream.example.com/live/index.m3u8")

	body := []byte("#EXTM3U\n#EXTINF:10,\nsegment1.ts\n#EXTINF:10,\nsegment2.ts?token=abc\n")

	out, err := rewriteBody(s, body, srcURL)
	require.NoError(t, err)

	assert.Contains(t, out, "#EXTM3U")
	assert.NotContains(t, out, "upstream.example.com") // raw upstream host never appears

	targets := resolveStreamLinks(t, s, out)
	assert.Contains(t, targets, "http://upstream.example.com/live/segment1.ts")
	// A segment's own query survives the round trip — some upstreams put a
	// per-segment token there, and dropping it would make the segment 403.
	assert.Contains(t, targets, "http://upstream.example.com/live/segment2.ts?token=abc")
}

// A URI on another host is rewritten like any other (its host must not leak),
// and the link leads back to that host.
func TestRewritePlaylist_ForeignHostIsCarriedSealed(t *testing.T) {
	s := newTestService(t, "http://upstream.example.com/get.php?username=u1&password=p1")
	srcURL, _ := url.Parse("http://upstream.example.com/live/index.m3u8")

	body := []byte("#EXTM3U\n#EXTINF:10,\nhttps://other.com:8443/hls/u1/p1/segment2.ts?t=1\n")

	out, err := rewriteBody(s, body, srcURL)
	require.NoError(t, err)
	assert.NotContains(t, out, "other.com")
	assert.NotContains(t, out, "u1")

	targets := resolveStreamLinks(t, s, out)
	require.Len(t, targets, 1)
	assert.Equal(t, "https://other.com:8443/hls/u1/p1/segment2.ts?t=1", targets[0])
}

// The sealed origin is good for its own path only, and only for the feed that
// sealed it.
func TestStreamTarget_IgnoresMisusedOrigin(t *testing.T) {
	s := newTestService(t, "http://upstream.example.com/get.php")
	foreign, _ := url.Parse("http://other.com/a.ts")
	sealed := originParam + "=" + s.origins.seal(foreign)

	assert.Equal(t, "other.com", s.streamTarget(fallbackStreamPrefix, "a.ts", sealed).Host)
	assert.Equal(t, "upstream.example.com", s.streamTarget(fallbackStreamPrefix, "b.ts", sealed).Host)
	assert.Equal(t, "upstream.example.com", s.streamTarget(fallbackStreamPrefix, "a.ts", originParam+"=forged").Host)
	other := newTestService(t, "http://upstream.example.com/get.php?x=1")
	assert.Equal(t, "upstream.example.com", other.streamTarget(fallbackStreamPrefix, "a.ts", sealed).Host)
}

func TestRewritePlaylist_ExcludeGroupPrefixes(t *testing.T) {
	cfg := testFeedConfig("http://upstream.example.com/get.php")
	cfg.ExcludeGroupPrefixes = []string{"movies:", "series:"}
	s := newServiceFor(t, cfg)

	srcURL, _ := url.Parse("http://upstream.example.com/live/index.m3u8")
	body := []byte(`#EXTM3U
#EXTINF:-1 tvg-ID="" group-title="Sweden - Nationella",SE: SVT 1
http://upstream.example.com/live/svt1
#EXTINF:-1 tvg-ID="" group-title="Movies: Action",Some Movie
http://upstream.example.com/movie/12345.mkv
#EXTINF:-1 tvg-ID="" group-title="Series: Nordic Disney",Some Show S01 E01
http://upstream.example.com/series/67890.mkv
`)

	out, err := rewriteBody(s, body, srcURL)
	require.NoError(t, err)

	assert.Contains(t, out, "SE: SVT 1")
	assert.Contains(t, out, "/stream/")
	assert.NotContains(t, out, "Some Movie")
	assert.NotContains(t, out, "movie/12345.mkv")
	assert.NotContains(t, out, "Some Show")
	assert.NotContains(t, out, "series/67890.mkv")
}

func TestRewritePlaylist_KeyAndMapTags(t *testing.T) {
	s := newTestService(t, "http://upstream.example.com/get.php")
	srcURL, _ := url.Parse("http://upstream.example.com/live/index.m3u8")

	body := []byte(`#EXTM3U
#EXT-X-KEY:METHOD=AES-128,URI="key.bin",IV=0x1234
#EXT-X-MAP:URI="init.mp4"
segment1.ts
`)

	out, err := rewriteBody(s, body, srcURL)
	require.NoError(t, err)

	assert.Contains(t, out, "METHOD=AES-128")
	assert.Contains(t, out, "IV=0x1234")
	assert.NotContains(t, out, "upstream.example.com") // raw upstream host never appears
	targets := resolveStreamLinks(t, s, out)
	assert.Contains(t, targets, "http://upstream.example.com/live/key.bin")
	assert.Contains(t, targets, "http://upstream.example.com/live/init.mp4")
	assert.Contains(t, targets, "http://upstream.example.com/live/segment1.ts")
}

func TestRewriteAttrURI_SingleQuotes(t *testing.T) {
	s := newTestService(t, "http://upstream.example.com/get.php")
	base, _ := url.Parse("http://upstream.example.com/live/index.m3u8")

	line := `#EXT-X-KEY:METHOD=AES-128,URI='key.bin'`
	out := rewriteAttrURI(line, base, s.writeStreamURI)
	assert.Contains(t, out, "URI='"+baseURLPlaceholder+"/stream/")
	assert.NotContains(t, out, "upstream.example.com") // raw upstream host never appears

	targets := resolveStreamLinks(t, s, out)
	require.Len(t, targets, 1)
	assert.Equal(t, "http://upstream.example.com/live/key.bin", targets[0])
}

// TestRewritePlaylist_HidesEmbeddedUpstreamCredentials covers the leak this
// whole rewrite scheme exists for: an Xtream upstream embeds its own
// username/password directly in the stream path (/live/<user>/<pass>/<id>.ts).
// writeStreamURI mimics that exact shape for the client-facing link, so the
// credentials sitting in those two segments must be this feed's own, never the
// upstream's — otherwise mimicking the shape would reintroduce the very leak
// it hides.
func TestRewritePlaylist_HidesEmbeddedUpstreamCredentials(t *testing.T) {
	s := newTestService(t, "http://upstream.example.com/get.php?username=xtreamuser&password=xtreampass")
	srcURL, _ := url.Parse("http://upstream.example.com/live/index.m3u8")

	body := []byte("#EXTM3U\n#EXTINF:10,\nhttp://upstream.example.com/live/xtreamuser/xtreampass/12345.ts\n")

	out, err := rewriteBody(s, body, srcURL)
	require.NoError(t, err)

	assert.NotContains(t, out, "upstream.example.com") // upstream host
	assert.NotContains(t, out, "xtreamuser")           // upstream's own embedded username
	assert.NotContains(t, out, "xtreampass")           // upstream's own embedded password

	// The rewritten link still mimics the /<prefix>/<user>/<pass>/<file> shape...
	assert.Contains(t, out, "/live/alice/secret/12345.ts")
	// ...and resolves back to the real upstream URL, credentials and all.
	targets := resolveStreamLinks(t, s, out)
	require.Len(t, targets, 1)
	assert.Equal(t, "http://upstream.example.com/live/xtreamuser/xtreampass/12345.ts", targets[0])
}

// TestRewritePlaylist_HidesEmbeddedUpstreamCredentialsNoTypeSegment covers an
// upstream that omits the type segment for live channels — the path is just
// /<user>/<pass>/<id>.ts, credentials at the very start rather than after a
// "live"/"movie"/etc. segment. Regression test: this used to be
// indistinguishable from an unrecognized shape, so the whole path (including
// the credentials) was carried as-is in rest and writeStreamURI's own
// username/password segments duplicated the ones already inside it, emitting
// /stream/alice/secret/alice/secret/12345.ts instead of
// /stream/alice/secret/12345.ts.
func TestRewritePlaylist_HidesEmbeddedUpstreamCredentialsNoTypeSegment(t *testing.T) {
	s := newTestService(t, "http://upstream.example.com/get.php?username=xtreamuser&password=xtreampass")
	srcURL, _ := url.Parse("http://upstream.example.com/live/index.m3u8")

	body := []byte("#EXTM3U\n#EXTINF:10,\nhttp://upstream.example.com/xtreamuser/xtreampass/12345.ts\n")

	out, err := rewriteBody(s, body, srcURL)
	require.NoError(t, err)

	assert.NotContains(t, out, "upstream.example.com")
	assert.NotContains(t, out, "xtreamuser")
	assert.NotContains(t, out, "xtreampass")

	// The credentials must appear exactly once, not duplicated.
	assert.Contains(t, out, "/alice/secret/12345.ts")
	assert.NotContains(t, out, "/alice/secret/alice/secret/12345.ts")

	targets := resolveStreamLinks(t, s, out)
	require.Len(t, targets, 1)
	assert.Equal(t, "http://upstream.example.com/xtreamuser/xtreampass/12345.ts", targets[0])
}

// TestRewritePlaylist_HidesCredentialsOutsideXtreamShape covers a path that
// carries the upstream credentials somewhere other than the two segments an
// Xtream stream URL puts them in — Xtream's own HLS segment paths
// (/hlsr/<token>/<user>/<pass>/...) do exactly this. The link can't mimic that
// shape, so it falls back to carrying the whole path; the credentials in it
// still have to be swapped out, and swapped back on the way in.
func TestRewritePlaylist_HidesCredentialsOutsideXtreamShape(t *testing.T) {
	s := newTestService(t, "http://upstream.example.com/get.php?username=xtreamuser&password=xtreampass")
	srcURL, _ := url.Parse("http://upstream.example.com/live/index.m3u8")

	body := []byte("#EXTM3U\n#EXTINF:10,\n/hlsr/tok3n/xtreamuser/xtreampass/451/9/12345.ts\n")

	out, err := rewriteBody(s, body, srcURL)
	require.NoError(t, err)

	assert.NotContains(t, out, "xtreamuser")
	assert.NotContains(t, out, "xtreampass")
	assert.Contains(t, out, "/stream/alice/secret/hlsr/tok3n/alice/secret/451/9/12345.ts")

	targets := resolveStreamLinks(t, s, out)
	require.Len(t, targets, 1)
	assert.Equal(t, "http://upstream.example.com/hlsr/tok3n/xtreamuser/xtreampass/451/9/12345.ts", targets[0])
}

// TestStreamURIPathParts_RoundTrip checks that every path shape survives being
// split into a link and rebuilt, including the two that could otherwise be
// confused for each other: a real Xtream path and one that merely starts with
// the fallback prefix.
func TestStreamURIPathParts_RoundTrip(t *testing.T) {
	paths := []string{
		"/live/alice/secret/12345.ts",
		"/timeshift/alice/secret/60/2024-01-01:00-00/12345.ts",
		"/live/segment1.ts",
		"/hlsr/tok3n/alice/secret/451/9/12345.ts",
		"/stream/alice/secret/12345.ts",     // collides with fallbackStreamPrefix
		"/alice/secret/12345.ts",            // no type segment, credentials at the start
		"/bare-creds/alice/secret/12345.ts", // collides with bareCredsStreamPrefix
		"/",
		"",
	}
	creds := Credentials{Username: "alice", Password: "secret"}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			prefix, rest := streamURIPathParts(path, creds)
			got := streamURIPath(prefix, creds, rest)
			assert.Equal(t, "/"+strings.Trim(path, "/"), got)
		})
	}
}

func TestClassifySessionKind(t *testing.T) {
	cases := []struct {
		prefix string
		want   sessionKind
	}{
		{"live", sessionKindLive},
		{bareCredsStreamPrefix, sessionKindLive},
		{"movie", sessionKindVOD},
		{"series", sessionKindVOD},
		{"timeshift", sessionKindOther},
		{fallbackStreamPrefix, sessionKindOther},
		{"hlsr", sessionKindOther},
	}
	for _, tc := range cases {
		t.Run(tc.prefix, func(t *testing.T) {
			assert.Equal(t, tc.want, classifySessionKind(tc.prefix))
		})
	}
}

func TestServePlaylist_CachesAcrossRequests(t *testing.T) {
	upstream, upstreamHits := newCountingPlaylistUpstream(t)

	s := newTestService(t, upstream.URL+"/get.php")
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		s.servePlaylist(ctx, w, http.Header{}, "http://proxy.example.com")
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), "#EXTM3U")
	}

	assert.Equal(t, int64(1), upstreamHits.Load(), "later requests should be served from cache, not re-fetched")
}

func TestServePlaylist_RefetchesAfterCacheExpires(t *testing.T) {
	upstream, upstreamHits := newCountingPlaylistUpstream(t)

	s := newTestService(t, upstream.URL+"/get.php")
	ctx := context.Background()

	w := httptest.NewRecorder()
	s.servePlaylist(ctx, w, http.Header{}, "http://proxy.example.com")
	assert.Equal(t, int64(1), upstreamHits.Load())

	// Force the cache to look stale rather than sleeping playlistCacheTTL.
	s.playlistCache.backdate(playlistCacheTTL + time.Second)

	w = httptest.NewRecorder()
	s.servePlaylist(ctx, w, http.Header{}, "http://proxy.example.com")
	assert.Equal(t, int64(2), upstreamHits.Load(), "expired cache should trigger a fresh upstream fetch")
}

func TestLiveTargetTracker_RejectsSecondAcquire(t *testing.T) {
	tr := newLiveTargetTracker()

	assert.True(t, tr.acquire("http://upstream.example.com/live/x.ts"), "first acquire of an unclaimed target should succeed")
	assert.False(t, tr.acquire("http://upstream.example.com/live/x.ts"), "second acquire of the same target should be rejected")

	tr.release("http://upstream.example.com/live/x.ts")
	assert.True(t, tr.acquire("http://upstream.example.com/live/x.ts"), "acquire should succeed again once released")
}

func TestLiveTargetTracker_DistinctTargetsDontCollide(t *testing.T) {
	tr := newLiveTargetTracker()

	assert.True(t, tr.acquire("http://upstream.example.com/live/x.ts"))
	assert.True(t, tr.acquire("http://upstream.example.com/live/y.ts"), "a different target must not be blocked by an unrelated one")
}

// TestServeWith_RejectsConcurrentLiveStreamToSameTarget is the "one stream
// per upstream url" guarantee end to end: while a live TS relay for a target
// is in flight, a second request for the exact same target is rejected with
// 409 instead of opening a second upstream connection. liveTargetTracker's
// own release-then-reacquire round trip is covered separately by
// TestLiveTargetTracker_RejectsSecondAcquire; this test only needs the first
// relay to still be running when the second request lands.
func TestServeWith_RejectsConcurrentLiveStreamToSameTarget(t *testing.T) {
	release := make(chan struct{})
	// serveWith peeks 512 bytes to sniff the body before deciding it's a live
	// stream, so the handler has to hand over at least that much up front —
	// otherwise the peek itself blocks waiting for more bytes that never come,
	// well before this test's own acquire/reject logic is even reached.
	filler := bytes.Repeat([]byte{0x47}, 1024)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(filler) // no Content-Length -> unbounded body -> "live"
		w.(http.Flusher).Flush()
		<-release
	}))
	defer func() {
		close(release)
		upstream.Close()
	}()

	s := newTestService(t, upstream.URL+"/get.php")
	target, err := url.Parse(upstream.URL + "/live/x.ts")
	require.NoError(t, err)

	firstStarted := make(chan struct{})
	firstDone := make(chan struct{})
	firstCtx, firstCancel := context.WithCancel(context.Background())
	defer firstCancel()
	go func() {
		defer close(firstDone)
		w := newFlushRecorder()
		go func() {
			<-w.wroteHeader
			close(firstStarted)
		}()
		s.serve(firstCtx, w, http.MethodGet, http.Header{}, target, "http://proxy.example.com")
	}()

	<-firstStarted

	rec := httptest.NewRecorder()
	s.serve(context.Background(), rec, http.MethodGet, http.Header{}, target, "http://proxy.example.com")
	assert.Equal(t, http.StatusConflict, rec.Code, "a second concurrent request for the same live target must be rejected")

	firstCancel()
	<-firstDone
}

// flushRecorder wraps httptest.ResponseRecorder with a working Flush that
// signals wroteHeader once headers are written, so a test can wait for the
// live relay to actually start before racing a second request against it.
type flushRecorder struct {
	*httptest.ResponseRecorder
	wroteHeader chan struct{}
	once        sync.Once
}

func newFlushRecorder() *flushRecorder {
	return &flushRecorder{ResponseRecorder: httptest.NewRecorder(), wroteHeader: make(chan struct{})}
}

func (f *flushRecorder) WriteHeader(status int) {
	f.ResponseRecorder.WriteHeader(status)
	f.once.Do(func() { close(f.wroteHeader) })
}

func (f *flushRecorder) Flush() {}

// backdate pushes the cached entry's timestamp back by d, so a test can make
// it look stale without sleeping ttl.
func (c *singleflightCache[T]) backdate(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cachedAt = c.cachedAt.Add(-d)
}

func TestRewritePlaylist_RewritesEveryURIAttributeTag(t *testing.T) {
	s := newTestService(t, "http://upstream.example.com/get.php")
	src, _ := url.Parse("http://upstream.example.com/hls/master.m3u8")
	body := "#EXTM3U\n" +
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a",NAME="en",URI="audio/en.m3u8"` + "\n" +
		`#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=1,URI="http://upstream.example.com/iframe.m3u8"` + "\n" +
		"#EXT-X-MEDIA-SEQUENCE:7\n"

	out, err := rewriteBody(s, []byte(body), src)

	require.NoError(t, err)
	assert.NotContains(t, out, "upstream.example.com")
	assert.NotContains(t, out, `URI="audio/en.m3u8"`)
	assert.Contains(t, out, "#EXT-X-MEDIA-SEQUENCE:7\n")
}

func TestServePlaylist_ResolvesRelativeURIsAgainstRedirectedURL(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/get.php", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/hls/abc/index.m3u8", http.StatusFound)
	})
	mux.HandleFunc("/hls/abc/index.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\nseg1.ts\n"))
	})
	upstream := httptest.NewServer(mux)
	defer upstream.Close()

	s := newTestService(t, upstream.URL+"/get.php")
	w := httptest.NewRecorder()
	s.servePlaylist(context.Background(), w, http.Header{}, "http://proxy.example.com")

	assert.Contains(t, w.Body.String(), "/hls/abc/seg1.ts")
}

func TestServePlaylist_DoesNotForwardClientRange(t *testing.T) {
	var gotRange atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRange.Store(r.Header.Get("Range"))
		_, _ = w.Write([]byte("#EXTM3U\nsegment1.ts\n"))
	}))
	defer upstream.Close()

	s := newTestService(t, upstream.URL+"/get.php")
	s.servePlaylist(context.Background(), httptest.NewRecorder(), http.Header{"Range": {"bytes=0-5"}}, "http://proxy.example.com")

	assert.Equal(t, "", gotRange.Load())
}

func TestServePlaylist_ServesStaleWhenRefreshFails(t *testing.T) {
	var failing atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if failing.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("#EXTM3U\nsegment1.ts\n"))
	}))
	defer upstream.Close()

	s := newTestService(t, upstream.URL+"/get.php")
	s.servePlaylist(context.Background(), httptest.NewRecorder(), http.Header{}, "http://proxy.example.com")

	failing.Store(true)
	s.playlistCache.backdate(playlistCacheTTL + time.Second)

	w := httptest.NewRecorder()
	s.servePlaylist(context.Background(), w, http.Header{}, "http://proxy.example.com")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "#EXTM3U")
}

func TestServeWith_RelayOutlivesFetchTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// The first write has to fill serveWith's 512-byte sniff, which the
		// fetch timeout does cover.
		w.Header().Set("Content-Length", "1029")
		_, _ = w.Write(bytes.Repeat([]byte("a"), 1024))
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte("56789"))
	}))
	defer upstream.Close()

	cfg := testFeedConfig(upstream.URL + "/get.php")
	cfg.Timeout = 100 * time.Millisecond
	s := newServiceFor(t, cfg)
	target, _ := url.Parse(upstream.URL + "/movie/alice/secret/1.mkv")

	w := httptest.NewRecorder()
	s.serve(context.Background(), w, http.MethodGet, http.Header{}, target, "http://proxy.example.com")

	assert.Equal(t, strings.Repeat("a", 1024)+"56789", w.Body.String())
}

func TestStreamWithReconnect_StopsOnErrorStatus(t *testing.T) {
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "subscription expired", http.StatusForbidden)
	}))
	defer upstream.Close()

	s := newTestService(t, upstream.URL+"/get.php")
	target, _ := url.Parse(upstream.URL + "/live/alice/secret/1.ts")

	w := httptest.NewRecorder()
	err := s.streamWithReconnect(context.Background(), w, http.Header{}, target, io.NopCloser(strings.NewReader("data")))

	require.Error(t, err)
	assert.NotContains(t, w.Body.String(), "subscription expired")
	assert.Equal(t, int64(1), hits.Load())
}

func TestRedactedTarget_HidesPathCredentials(t *testing.T) {
	s := newTestService(t, "http://upstream.example.com/get.php?username=upuser&password=uppass")
	target, _ := url.Parse("http://upstream.example.com/live/upuser/uppass/1.ts")

	out := s.redactedTarget(target)

	assert.NotContains(t, out, "upuser")
	assert.NotContains(t, out, "uppass")
}

func TestRewritePlaylist_LeavesTagsWithoutURIUnchanged(t *testing.T) {
	s := newTestService(t, "http://upstream.example/get.php?username=u&password=p")
	src, _ := url.Parse("http://upstream.example/live/u/p/master.m3u8")
	in := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-STREAM-INF:BANDWIDTH=1,CODECS=\"avc1\"\n"

	out, err := rewriteBody(s, []byte(in), src)

	require.NoError(t, err)
	assert.Equal(t, in, out)
}

func TestServeWith_ExtensionlessLiveKeepsOneConnection(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "video/mp2t")
		for {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
			_, _ = w.Write(make([]byte, 1024))
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(srv.Close)
	cfg := testFeedConfig(srv.URL + "/get.php?username=u&password=p")
	cfg.Timeout = 300 * time.Millisecond
	s := newServiceFor(t, cfg)
	target, _ := url.Parse(srv.URL + "/live/u/p/123")
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()

	s.serveWith(ctx, httptest.NewRecorder(), http.MethodGet, http.Header{}, target, "http://proxy", s.writeStreamURI)

	assert.EqualValues(t, 1, hits.Load())
}

func TestServeWith_HungUpstreamStillTimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	cfg := testFeedConfig(srv.URL + "/get.php?username=u&password=p")
	cfg.Timeout = 200 * time.Millisecond
	s := newServiceFor(t, cfg)
	target, _ := url.Parse(srv.URL + "/movie/u/p/1.mkv")
	rec := httptest.NewRecorder()

	s.serveWith(context.Background(), rec, http.MethodGet, http.Header{}, target, "http://proxy", s.writeStreamURI)

	assert.Equal(t, http.StatusBadGateway, rec.Code)
}

func TestServeWith_HeadOnLiveChannelReturnsWithoutRelaying(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(bytes.Repeat([]byte{0x47}, 1024))
		w.(http.Flusher).Flush()
		<-release
	}))
	defer upstream.Close()
	defer close(release)

	s := newTestService(t, upstream.URL+"/get.php")
	target, _ := url.Parse(upstream.URL + "/live/x.ts")

	s.serve(context.Background(), httptest.NewRecorder(), http.MethodHead, http.Header{}, target, "http://proxy")

	assert.True(t, s.liveTargets.acquire(target.String()))
}

func TestStreamWithReconnect_RetriesAfterRefusedConnection(t *testing.T) {
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Dropping the connection without a response is an error, not a status.
		if hits.Add(1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			require.NoError(t, err)
			_ = conn.(*net.TCPConn).SetLinger(0)
			_ = conn.Close()
			return
		}
		http.Error(w, "done", http.StatusForbidden)
	}))
	defer upstream.Close()

	s := newTestService(t, upstream.URL+"/get.php")
	target, _ := url.Parse(upstream.URL + "/live/alice/secret/1.ts")

	err := s.streamWithReconnect(context.Background(), httptest.NewRecorder(), http.Header{}, target, io.NopCloser(strings.NewReader("data")))

	require.ErrorContains(t, err, "403")
	assert.Equal(t, int64(2), hits.Load())
}

func TestServeWith_FiniteTSWithoutLengthIsNotReplayedForever(t *testing.T) {
	body := bytes.Repeat([]byte{0x47}, 2048)
	for path, wantHits := range map[string]int64{"/movie/u/p/1.ts": 1, "/hls/seg.ts": 2} {
		var hits atomic.Int64
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.(http.Flusher).Flush() // chunked, so no Content-Length
			_, _ = w.Write(body)
		}))

		s := newTestService(t, upstream.URL+"/get.php")
		target, _ := url.Parse(upstream.URL + path)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		s.serve(ctx, httptest.NewRecorder(), http.MethodGet, http.Header{}, target, "http://proxy")

		assert.NoError(t, ctx.Err(), path)
		assert.Equal(t, wantHits, hits.Load(), path)
		cancel()
		upstream.Close()
	}
}

func TestRewritePlaylist_HidesUpstreamInHeaderAttributes(t *testing.T) {
	s := newTestService(t, "http://upstream.example.com/get.php?username=u1&password=p1")
	srcURL, _ := url.Parse("http://upstream.example.com/get.php")

	body := []byte(`#EXTM3U url-tvg="http://upstream.example.com/xmltv.php?username=u1&password=p1,https://public.example/guide.xml" x-tvg-url=http://upstream.example.com/other.xml
#EXTINF:-1 tvg-logo="http://upstream.example.com/logo.png",News
#EXTVLCOPT:http-referrer=http://cdn.example/u1/p1/page
#EXTINF:-1 tvg-logo=http://public.example/logo.png,Sports
http://upstream.example.com/live/u1/p1/1.ts
`)

	out, err := rewriteBody(s, body, srcURL)
	require.NoError(t, err)
	for _, leak := range []string{"upstream.example.com", "u1", "p1", "cdn.example"} {
		assert.NotContains(t, out, leak)
	}
	assert.Contains(t, out, "/epg?password=secret&username=alice,https://public.example/guide.xml\"")
	assert.Contains(t, out, "tvg-logo=http://public.example/logo.png,Sports")
	assert.Contains(t, out, "\",News")

	view := swapLinkCredentials(strings.SplitN(out, "\n", 2)[0], s.creds, Credentials{Username: "viewer", Password: "vpw"})
	assert.Contains(t, view, "/epg?password=vpw&username=viewer,https://public.example/guide.xml")
	assert.NotContains(t, view, "alice")
	assert.NotContains(t, view, "secret")
}

func TestRewritePlaylist_SameHostOtherPortUsesConfiguredOrigin(t *testing.T) {
	s := newTestService(t, "http://upstream.example.com:8080/get.php?username=u1&password=p1")
	srcURL, _ := url.Parse("http://upstream.example.com:8080/get.php")

	out, err := rewriteBody(s, []byte("#EXTM3U\n#EXTINF:-1,A\nhttp://upstream.example.com:80/u1/p1/1\n"), srcURL)
	require.NoError(t, err)
	assert.NotContains(t, out, originParam)
	assert.Equal(t, []string{"http://upstream.example.com:8080/u1/p1/1"}, resolveStreamLinks(t, s, out))
}
