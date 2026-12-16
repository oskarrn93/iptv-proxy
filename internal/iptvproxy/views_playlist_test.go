package iptvproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oskarrn93/iptv-proxy/internal/iptvproxy/curation"
)

const viewTestPlaylist = `#EXTM3U
#EXTINF:-1 tvg-id="news" group-title="News",BBC News
http://up.example/live/u1/p1/101.ts
#EXTINF:-1 group-title="Sports",Sky Sports
#EXTVLCOPT:network-caching=1000
http://up.example/live/u1/p1/102.ts
#EXTINF:-1 group-title="Sports",ESPN
http://up.example/live/u1/p1/103.ts
`

func newViewProxy(t *testing.T, rules curation.Rules) (*Proxy, *httptest.Server) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/get.php" {
			io.WriteString(w, viewTestPlaylist)
			return
		}
		if r.URL.Path == "/xmltv.php" {
			io.WriteString(w, "<tv></tv>")
			return
		}
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, "#EXTM3U\n#EXTINF:4,\nseg1.ts\n")
			return
		}
		io.WriteString(w, "stream-bytes")
	}))
	t.Cleanup(upstream.Close)

	feed := testFeedConfig(upstream.URL + "/get.php?username=u1&password=p1")
	p, err := NewProxy(&Config{
		ListenAddr: ":0",
		Feeds:      []FeedConfig{feed},
		ViewsFile:  filepath.Join(t.TempDir(), "views.json"),
	}, testLogger(), false)
	require.NoError(t, err)
	require.NoError(t, p.views.Put(View{
		Name: "sports", Feed: "test", Credentials: Credentials{Username: "viewer", Password: "vpw"}, Rules: rules,
	}))
	return p, upstream
}

func get(p *Proxy, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	p.Mux().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

func TestView_PlaylistFiltersAndRewritesCredentials(t *testing.T) {
	p, _ := newViewProxy(t, curation.Rules{Include: []curation.Pattern{{Field: curation.FieldGroup, Regex: "Sports"}}})

	rec := get(p, "/playlist.m3u8?username=viewer&password=vpw")
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()

	assert.Contains(t, body, "#EXTM3U")
	assert.Contains(t, body, "Sky Sports")
	assert.Contains(t, body, "#EXTVLCOPT:network-caching=1000", "tags inside an allowed entry are kept")
	assert.Contains(t, body, "ESPN")
	assert.NotContains(t, body, "BBC News")
	assert.NotContains(t, body, "101.ts", "an excluded entry's link goes with it")
	assert.Contains(t, body, "/live/viewer/vpw/102.ts")

	// The sealed origin is ciphertext that differs per run (the fake upstream's
	// port keys it) and can spell a short credential by chance.
	visible := regexp.MustCompile(originParam+`=[A-Za-z0-9_-]+`).ReplaceAllString(body, originParam)
	for _, leak := range []string{"alice", "secret", "u1", "p1", "up.example", "\x00"} {
		assert.NotContains(t, visible, leak)
	}
}

func TestView_PlaylistReMatchesWhenUpstreamChanges(t *testing.T) {
	p, _ := newViewProxy(t, curation.Rules{Include: []curation.Pattern{{Field: curation.FieldGroup, Regex: "Sports"}}})
	first := get(p, "/playlist.m3u8?username=viewer&password=vpw").Body.String()
	assert.NotContains(t, first, "Eurosport")

	f := p.feedByName("test")
	res, _ := f.playlistCache.lastStored()
	res.body += "#EXTINF:-1 group-title=\"Sports\",Eurosport\n" + baseURLPlaceholder + "/live/alice/secret/104.ts\n"
	f.playlistCache.store(res)

	assert.Contains(t, get(p, "/playlist.m3u8?username=viewer&password=vpw").Body.String(), "Eurosport")
}

func TestView_StreamGate(t *testing.T) {
	p, _ := newViewProxy(t, curation.Rules{Include: []curation.Pattern{{Field: curation.FieldGroup, Regex: "Sports"}}})
	get(p, "/playlist.m3u8?username=viewer&password=vpw") // warm the feed cache

	assert.Equal(t, http.StatusOK, get(p, "/live/viewer/vpw/102.ts").Code)
	assert.Equal(t, http.StatusNotFound, get(p, "/live/viewer/vpw/101.ts").Code)
	assert.Equal(t, http.StatusNotFound, get(p, "/live/viewer/vpw/101.m3u8").Code, "another extension must not bypass the gate")
	assert.Equal(t, http.StatusNotFound, get(p, "/live/viewer/vpw/%31%30%31.ts").Code, "percent-encoding must not bypass the gate")
	assert.Equal(t, http.StatusOK, get(p, "/hls/viewer/vpw/segment-9.ts").Code, "links that are not listed channels pass")

	assert.Equal(t, http.StatusNotFound, get(p, "/bare-creds/viewer/vpw/101").Code, "the short live form of a denied channel")
	assert.Equal(t, http.StatusNotFound, get(p, "/timeshift/viewer/vpw/60/2026-01-01:00-00/101.ts").Code, "catch-up of a denied channel")
	assert.Equal(t, http.StatusOK, get(p, "/bare-creds/viewer/vpw/102").Code)
	assert.Equal(t, http.StatusNotFound, get(p, "/live/viewer/vpw/999.ts").Code, "a live channel the playlist doesn't list")

	assert.Equal(t, http.StatusOK, get(p, "/live/alice/secret/101.ts").Code, "the feed itself is unfiltered")
	assert.Equal(t, http.StatusUnauthorized, get(p, "/live/viewer/wrong/102.ts").Code)
}

func TestView_FeedPlaylistStaysUnfiltered(t *testing.T) {
	p, _ := newViewProxy(t, curation.Rules{Include: []curation.Pattern{{Field: curation.FieldGroup, Regex: "Sports"}}})
	body := get(p, "/playlist.m3u8?username=alice&password=secret").Body.String()
	assert.Contains(t, body, "BBC News")
	assert.Contains(t, body, "/live/alice/secret/101.ts")
}

func TestView_WrongPasswordRejected(t *testing.T) {
	p, _ := newViewProxy(t, curation.Rules{})
	assert.Equal(t, http.StatusUnauthorized, get(p, "/playlist.m3u8?username=viewer&password=nope").Code)
}

func TestSwapLinkCredentials(t *testing.T) {
	from, to := Credentials{Username: "a", Password: "b"}, Credentials{Username: "x", Password: "y"}
	p := baseURLPlaceholder
	assert.Equal(t, p+"/live/x/y/1.ts", swapLinkCredentials(p+"/live/a/b/1.ts", from, to))
	assert.Equal(t, `#EXT-X-KEY:URI="`+p+`/stream/x/y/k",IV=0`, swapLinkCredentials(`#EXT-X-KEY:URI="`+p+`/stream/a/b/k",IV=0`, from, to))
	assert.Equal(t, "#EXTINF:-1,/a/b/ show", swapLinkCredentials("#EXTINF:-1,/a/b/ show", from, to), "free text is never touched")
	assert.Equal(t, p+"/stream/x/y/timeshift.php?password=y&stream=1&username=x",
		swapLinkCredentials(p+"/stream/a/b/timeshift.php?password=b&username=a&stream=1", from, to), "credentials in the query")
	assert.Equal(t, p+"/stream/x/y/dir/x/y/f.ts", swapLinkCredentials(p+"/stream/a/b/dir/a/b/f.ts", from, to), "credential segments deeper in the path")
}

func TestBuildViewPlaylist_SwapsCredentialsInTagsInsideAnEntry(t *testing.T) {
	m, err := curation.Compile(curation.Rules{})
	require.NoError(t, err)
	p := baseURLPlaceholder
	body := "#EXTINF:-1,A\n#EXT-X-KEY:METHOD=AES-128,URI=\"" + p + "/stream/alice/secret/key\"\n" + p + "/live/alice/secret/1.ts\n"

	vp := buildViewPlaylist(body, m, Credentials{Username: "alice", Password: "secret"}, Credentials{Username: "viewer", Password: "vpw"})
	assert.NotContains(t, vp.body, "alice")
	assert.Contains(t, vp.body, "/stream/viewer/vpw/key")
}

func TestView_NestedPlaylistLinksCarryTheViewsCredentials(t *testing.T) {
	p, _ := newViewProxy(t, curation.Rules{})
	get(p, "/playlist.m3u8?username=viewer&password=vpw")

	rec := get(p, "/live/viewer/vpw/102.m3u8")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "/live/viewer/vpw/seg1.ts")
	for _, leak := range []string{"alice", "secret", "u1", "p1"} {
		assert.NotContains(t, rec.Body.String(), leak)
	}
}

func TestView_StreamRejectsRespelledChannelLinks(t *testing.T) {
	p, _ := newViewProxy(t, curation.Rules{Exclude: []curation.Pattern{{Field: curation.FieldName, Regex: "ESPN"}}})

	for _, target := range []string{
		"/live/viewer/vpw/103.ts",
		"/live/viewer/vpw/103.ts/",
		"/live/viewer/vpw/%2F103.ts",
		"/live/viewer/vpw/x%2F..%2F103.ts",
		"/live/viewer/vpw/103.ts%2Fx",
		"/hls/viewer/vpw/x%2F..%2F..%2Flive%2F103.ts",
		"/hls/viewer/vpw/a%5C103.ts",
	} {
		assert.Equal(t, http.StatusNotFound, get(p, target).Code, target)
	}
	assert.Equal(t, http.StatusOK, get(p, "/hls/viewer/vpw/token/seg1.ts").Code)
}

func TestView_StreamRestoresViewCredentials(t *testing.T) {
	p, _ := newViewProxy(t, curation.Rules{Exclude: []curation.Pattern{{Field: curation.FieldName, Regex: "ESPN"}}})
	var got []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/get.php" {
			io.WriteString(w, viewTestPlaylist)
			return
		}
		got = append(got, r.URL.RequestURI())
		io.WriteString(w, "bytes")
	}))
	t.Cleanup(upstream.Close)
	p.feeds[0] = newTestService(t, upstream.URL+"/get.php?username=u1&password=p1")

	require.Equal(t, http.StatusOK, get(p, "/hls/viewer/vpw/seg1.ts?username=viewer&password=vpw").Code)
	require.Equal(t, http.StatusOK, get(p, "/stream/viewer/vpw/hls/viewer/vpw/seg2.ts").Code)
	assert.Equal(t, []string{"/hls/u1/p1/seg1.ts?password=p1&username=u1", "/hls/u1/p1/seg2.ts"}, got)

	for _, target := range []string{
		"/stream/viewer/vpw/live/viewer/vpw/103.ts",
		"/stream/viewer/vpw/viewer/vpw/103",
		"/stream/viewer/vpw/get.php?username=viewer&password=vpw",
		"/stream/viewer/vpw/streaming/clients_live.php?username=viewer&password=vpw&stream=103",
	} {
		assert.Equal(t, http.StatusNotFound, get(p, target).Code, target)
	}
}

func TestSwapLinkCredentials_Commas(t *testing.T) {
	feed, view := Credentials{Username: "alice", Password: "secret"}, Credentials{Username: "v", Password: "w"}
	link := baseURLPlaceholder + "/hls/alice/secret/"
	swapped := baseURLPlaceholder + "/hls/v/w/"

	assert.Equal(t, swapped+"a,b/w/s.ts", swapLinkCredentials(link+"a,b/secret/s.ts", feed, view))
	assert.Equal(t, "x="+swapped+"l.png?k=1,My, Name", swapLinkCredentials("x="+link+"l.png?k=1,My, Name", feed, view))
	assert.Equal(t, `"`+swapped+"a,"+swapped+`b"`, swapLinkCredentials(`"`+link+"a,"+link+`b"`, feed, view))
}
