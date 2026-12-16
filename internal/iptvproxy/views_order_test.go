package iptvproxy

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/oskarrn93/iptv-proxy/internal/iptvproxy/curation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMoveKey(t *testing.T) {
	shown := []string{"a", "b", "c", "d"}
	for _, tc := range []struct {
		name     string
		order    []string
		key, ref string
		after    bool
		want     []string
	}{
		{"up stores only the moved one", nil, "b", "a", false, []string{"b"}},
		{"down", nil, "a", "b", true, []string{"b", "a"}},
		{"top keeps earlier choices", []string{"a"}, "d", "", false, []string{"d", "a"}},
		{"absent channel keeps its place", []string{"a", "gone", "b"}, "b", "a", false, []string{"b", "a", "gone"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := moveKey(shown, tc.order, tc.key, tc.ref, tc.after)
			require.True(t, ok)
			assert.Equal(t, tc.want, got)
		})
	}
	_, ok := moveKey(shown, nil, "nope", "", false)
	assert.False(t, ok)
}

func TestView_PlaylistFollowsManualOrder(t *testing.T) {
	p, _ := newViewProxy(t, curation.Rules{Order: []string{"id:103", "id:102"}})

	body := get(p, "/playlist.m3u8?username=viewer&password=vpw").Body.String()

	espn, sky, bbc := strings.Index(body, ",ESPN"), strings.Index(body, ",Sky Sports"), strings.Index(body, "BBC News")
	assert.True(t, strings.HasPrefix(body, "#EXTM3U"))
	assert.True(t, espn < sky && sky < bbc, body)
	assert.Regexp(t, `Sky Sports\n#EXTVLCOPT:network-caching=1000\n\S+/102\.ts\S*\n`, body, "an entry moves whole")
}

func TestFilterLiveStreams_OrderRenumbers(t *testing.T) {
	m, err := curation.Compile(curation.Rules{Order: []string{"id:2"}})
	require.NoError(t, err)

	out := filterLiveStreams([]map[string]interface{}{
		{"stream_id": 1.0, "num": 1.0}, {"stream_id": 2.0, "num": 2.0},
	}, nil, m)

	assert.Equal(t, []interface{}{
		map[string]interface{}{"stream_id": 2.0, "num": 1},
		map[string]interface{}{"stream_id": 1.0, "num": 2},
	}, out)
}

func TestAdminViews_MoveUpdatesOrder(t *testing.T) {
	p, _ := newViewProxy(t, curation.Rules{})
	get(p, "/playlist.m3u8?username=alice&password=secret")

	rec := postForm(p.handleAdminViewMove, "/admin/views/move", url.Values{"feed": {"test"}, "key": {"id:103"}})

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "rules-changed", rec.Header().Get("HX-Trigger-After-Swap"), "the preview must re-read the swapped-in lists")
	assert.Contains(t, rec.Body.String(), ">id:103</textarea>")
}

func TestFilterLiveStreams_NumAgreesAcrossCategoryListings(t *testing.T) {
	m, err := curation.Compile(curation.Rules{Order: []string{"id:3"}})
	require.NoError(t, err)
	stream := func(id, num float64) map[string]interface{} {
		return map[string]interface{}{"stream_id": id, "num": num}
	}

	category := filterLiveStreams([]map[string]interface{}{stream(2, 2), stream(3, 3)}, nil, m)

	assert.Equal(t, []interface{}{
		map[string]interface{}{"stream_id": 3.0, "num": 1},
		map[string]interface{}{"stream_id": 2.0, "num": 3},
	}, category)
}

func TestOrderLineup(t *testing.T) {
	const feed = "#EXTM3U\n" +
		"#EXTINF:-1 tvg-chno=\"5\" tvg-id=\"x\",A\n" + baseURLPlaceholder + "/live/alice/secret/1.ts\n" +
		"#EXTINF:-1 tvg-chno=\"5\" tvg-id=\"x\",B\n" + baseURLPlaceholder + "/live/alice/secret/2.ts\n"
	m, err := curation.Compile(curation.Rules{Order: []string{"id:2"}})
	require.NoError(t, err)

	channels := hdhrLineup(buildViewPlaylist(feed, m.Unordered(), Credentials{Username: "alice", Password: "secret"}, Credentials{Username: "v", Password: "p"}).body)

	require.Len(t, channels, 2)
	assert.Equal(t, "5", channels[0].number, "the feed's first keeps the contested number")
	orderLineup(m, channels)
	assert.Equal(t, "B", channels[0].entry.Name, "variants sharing a tvg-id are placed separately")
	assert.Equal(t, "1", channels[0].number)
	assert.Equal(t, "100005", channels[1].number, "an unplaced channel keeps its own, above a fixed base")
}

func TestAdminViews_PreviewFiltersAndNamesTheRule(t *testing.T) {
	p, _ := newViewProxy(t, curation.Rules{})
	preview := func(show string) string {
		rec := postForm(p.handleAdminViewPreview, "/admin/views/preview", url.Values{
			"feed": {"test"}, "exclude": {"name:^BBC"}, "show": {show},
		})
		require.Equal(t, http.StatusOK, rec.Code)
		return rec.Body.String()
	}

	excluded := preview("excluded")
	assert.Contains(t, excluded, "exclude name:^BBC")
	assert.NotContains(t, excluded, "ESPN")

	included := preview("included")
	assert.Contains(t, included, "ESPN")
	assert.Contains(t, included, "no include rules")
	assert.NotContains(t, included, "BBC News")
}
