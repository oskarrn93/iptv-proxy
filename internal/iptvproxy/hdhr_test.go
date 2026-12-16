package iptvproxy

import (
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/oskarrn93/iptv-proxy/internal/iptvproxy/curation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHDHRLineup_NumbersComeFromTheChannelNotItsPosition(t *testing.T) {
	entry := func(info, path string) string { return "#EXTINF:-1" + info + "\n" + baseURLPlaceholder + path + "\n" }
	numbers := func(entries ...string) map[string]string {
		got := map[string]string{}
		for _, c := range hdhrLineup("#EXTM3U\n" + strings.Join(entries, "")) {
			got[c.entry.Name] = c.number
		}
		return got
	}
	named := entry(",Named", "/stream/u/p/hls/news.m3u8")
	byID := entry(",By id", "/bare-creds/u/p/501.ts")
	byChno := entry(" tvg-chno=\"7\",By chno", "/live/u/p/502.ts")
	duplicate := entry(",Duplicate", "/live/u/p/501.ts")
	low := entry(",Low id", "/live/u/p/1.ts")

	got := numbers(named, byID, byChno, duplicate, low)
	assert.Equal(t, "501", got["By id"])
	assert.Equal(t, "7", got["By chno"])
	assert.Equal(t, "1", got["Low id"])
	for _, name := range []string{"Named", "Duplicate"} {
		n, err := strconv.Atoi(got[name])
		require.NoError(t, err)
		assert.GreaterOrEqual(t, n, 10_000_000)
	}

	fewer := numbers(duplicate, byID)
	assert.Equal(t, numbers(named)["Named"], got["Named"])
	assert.NotEqual(t, fewer["By id"], fewer["Duplicate"])
}

func TestHDHRLineup_LeavesOutVOD(t *testing.T) {
	var body string
	for _, path := range []string{
		"/movie/u/p/1.mkv", "/series/u/p/2.mkv", "/timeshift/u/p/60/start/3.ts",
		"/stream/u/p/movie/abc/4.mkv", "/stream/u/p/series/abc/5.mkv",
		"/stream/u/p/live/abc/6.ts",
	} {
		body += "#EXTINF:-1,x\n" + baseURLPlaceholder + path + "\n"
	}
	got := hdhrLineup(body)
	require.Len(t, got, 1)
	assert.Equal(t, "6", got[0].number)
}

func TestHDHR_ViewTunerListsAndPlaysOnlyItsChannels(t *testing.T) {
	p, _ := newViewProxy(t, curation.Rules{Include: []curation.Pattern{{Field: curation.FieldGroup, Regex: "Sports"}}})
	view := p.views.List()[0]
	tuner := "/hdhr/" + view.Username + "/" + view.Password

	var discover struct{ BaseURL, LineupURL, DeviceID string }
	if err := json.Unmarshal(get(p, "http://proxy.test"+tuner+"/discover.json").Body.Bytes(), &discover); err != nil {
		t.Fatal(err)
	}
	if discover.LineupURL != "http://proxy.test"+tuner+"/lineup.json" || len(discover.DeviceID) != 8 {
		t.Errorf("discover = %+v", discover)
	}

	var lineup []struct{ GuideNumber, GuideName, URL string }
	if err := json.Unmarshal(get(p, "http://proxy.test"+tuner+"/lineup.json").Body.Bytes(), &lineup); err != nil {
		t.Fatal(err)
	}
	if len(lineup) != 2 || lineup[0].GuideName != "Sky Sports" || lineup[0].GuideNumber != "102" {
		t.Fatalf("lineup = %+v", lineup)
	}
	if !strings.Contains(lineup[0].URL, "/"+view.Username+"/"+view.Password+"/") {
		t.Errorf("stream URL must carry the view's login: %s", lineup[0].URL)
	}

	if rec := get(p, "http://proxy.test"+tuner+"/guide.xml"); rec.Code != http.StatusOK {
		t.Errorf("guide: status %d %s", rec.Code, rec.Body)
	}
	if code := get(p, "/hdhr/"+view.Username+"/wrong/lineup.json").Code; code != http.StatusUnauthorized {
		t.Errorf("wrong password: status %d", code)
	}
}

func TestHDHR_UnknownTunerRequestIsNotProxied(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("reached upstream: %s", r.URL.Path)
	}))
	defer upstream.Close()
	p := newTestProxy(t, upstream.URL+"/get.php?username=u1&password=p1")

	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/hdhr/alice/secret/device.xml", nil),
		httptest.NewRequest(http.MethodPost, "/hdhr/alice/secret/discover.json", nil),
	} {
		rec := httptest.NewRecorder()
		p.Mux().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code, req.URL.Path)
	}
}

func TestWriteGuide_RenamesAndCopiesPerChannel(t *testing.T) {
	var out strings.Builder
	err := writeGuide(&out, strings.NewReader(`<?xml version="1.0"?><!DOCTYPE tv SYSTEM "xmltv.dtd"><tv>
<channel id="svt1"><display-name>up</display-name></channel>
<programme start="1" channel="svt1"><title>News &amp; more</title></programme>
<programme start="2" channel="other"><title>Dropped</title></programme></tv>`),
		[]hdhrChannel{{number: "10", entry: curation.Entry{Name: "SVT1 HD", TvgID: "svt1"}}, {number: "11", entry: curation.Entry{Name: "SVT1 <FHD>", TvgID: "svt1"}}}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		`<programme start="1" channel="10"><title>News &amp; more</title></programme>`,
		`<programme start="1" channel="11">`,
		`<display-name>SVT1 &lt;FHD&gt;</display-name>`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("guide lacks %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Dropped") || strings.Contains(got, `id="svt1"`) {
		t.Errorf("guide keeps upstream channels:\n%s", got)
	}
}

func TestWriteGuide_FillsChannelsWithoutProgrammes(t *testing.T) {
	channels := []hdhrChannel{
		{entry: curation.Entry{Name: "SVT1", TvgID: "svt1"}, number: "10"},
		{entry: curation.Entry{Name: "No <ID>"}, number: "11"},
		{entry: curation.Entry{Name: "Not in guide", TvgID: "gone"}, number: "12"},
	}
	now := time.Date(2026, 3, 1, 13, 30, 0, 0, time.FixedZone("", 3600))

	var out strings.Builder
	require.NoError(t, writeGuide(&out, strings.NewReader(`<tv><programme channel="svt1"><title>News</title></programme></tv>`), channels, now))

	got := out.String()
	assert.Equal(t, 1, strings.Count(got, `channel="10"`))
	assert.Contains(t, got, `<programme start="20260301080000 +0000" stop="20260301120000 +0000" channel="11"><title>No &lt;ID&gt;</title></programme>`)
	assert.Contains(t, got, `<programme start="20260308120000 +0000" stop="20260308160000 +0000" channel="12">`)
	assert.NotContains(t, got, `start="20260308160000 +0000"`)
}

func TestWriteGuide_ToleratesProviderXML(t *testing.T) {
	channels := []hdhrChannel{{number: "10", entry: curation.Entry{Name: "SVT1", TvgID: "svt1"}}}
	for name, tc := range map[string]struct{ guide, want string }{
		"latin-1": {
			"<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><tv><programme channel=\"svt1\"><title>V\xe4der</title></programme></tv>",
			"<title>Väder</title>",
		},
		"html entity and bare ampersand": {
			`<tv><programme channel="svt1"><title>A&nbsp;B & C</title></programme></tv>`,
			"<title>A B &amp; C</title>",
		},
		"invalid UTF-8 and control character": {
			"<tv><programme channel=\"svt1\"><title>a\xffb\x01c</title></programme></tv>",
			"<title>a�b c</title>",
		},
		"unclosed tag": {
			`<tv><programme channel="svt1"><desc>a<br>b</desc></programme></tv>`,
			"<desc>a<br>b</br></desc>",
		},
		"namespace prefixes": {
			`<tv xmlns:x="urn:x"><programme xml:lang="sv" channel="svt1"><x:y x:z="1"/></programme></tv>`,
			`<programme xml:lang="sv" channel="10"><x:y x:z="1"></x:y></programme>`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var out strings.Builder
			require.NoError(t, writeGuide(&out, strings.NewReader(tc.guide), channels, time.Time{}))
			assert.Contains(t, out.String(), tc.want)
			assertWellFormed(t, out.String())
		})
	}
}

func TestWriteGuide_RejectsTruncatedGuide(t *testing.T) {
	var out strings.Builder
	err := writeGuide(&out, strings.NewReader(`<tv><programme channel="other"></programme>`), nil, time.Time{})
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
}

func assertWellFormed(t *testing.T, doc string) {
	t.Helper()
	dec := xml.NewDecoder(strings.NewReader(doc))
	for {
		if _, err := dec.Token(); err != nil {
			assert.ErrorIs(t, err, io.EOF, doc)
			return
		}
	}
}

type goneClient struct{ *httptest.ResponseRecorder }

func (goneClient) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestHDHRGuide_DepartedClientIsNotAGuideFailure(t *testing.T) {
	p, _ := newViewProxy(t, curation.Rules{})
	view := p.views.List()[0]
	req := httptest.NewRequest(http.MethodGet, "/hdhr/"+view.Username+"/"+view.Password+"/guide.xml", nil)
	assert.NotPanics(t, func() { p.Mux().ServeHTTP(goneClient{httptest.NewRecorder()}, req) })
}

func TestHDHRGuide_FailureIsCounted(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/xmltv.php" {
			io.WriteString(w, "<tv>")
			return
		}
		io.WriteString(w, "#EXTM3U\n")
	}))
	defer upstream.Close()
	p := newTestProxy(t, upstream.URL+"/get.php?username=u1&password=p1")

	assert.PanicsWithValue(t, http.ErrAbortHandler, func() { get(p, "/hdhr/alice/secret/guide.xml") })
	assert.Contains(t, get(p, "/metrics").Body.String(), `route="hdhr",status="502"`)
}
