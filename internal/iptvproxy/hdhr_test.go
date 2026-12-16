package iptvproxy

import (
	"bufio"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/oskarrn93/iptv-proxy/internal/iptvproxy/curation"
)

func TestHDHRLineup_NumbersAreStableAndVODIsLeftOut(t *testing.T) {
	link := func(path string) string { return baseURLPlaceholder + path + "\n" }
	got := hdhrLineup("#EXTM3U\n" +
		"#EXTINF:-1,By id\n" + link("/bare-creds/u/p/501.ts") +
		"#EXTINF:-1 tvg-chno=\"7\",By chno\n" + link("/live/u/p/502.ts") +
		"#EXTINF:-1,Movie\n" + link("/movie/u/p/503.mkv") +
		"#EXTINF:-1,Duplicate\n" + link("/live/u/p/501.ts") +
		"#EXTINF:-1,Named\n" + link("/stream/u/p/hls/news.m3u8"))

	var numbers []string
	for _, c := range got {
		numbers = append(numbers, c.name+"="+c.number)
	}
	want := "By id=501 By chno=7 Duplicate=1 Named=2"
	if strings.Join(numbers, " ") != want {
		t.Errorf("lineup = %v, want %s", numbers, want)
	}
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

func TestWriteGuide_RenamesAndCopiesPerChannel(t *testing.T) {
	var out strings.Builder
	w := bufio.NewWriter(&out)
	err := writeGuide(w, strings.NewReader(`<?xml version="1.0"?><!DOCTYPE tv SYSTEM "xmltv.dtd"><tv>
<channel id="svt1"><display-name>up</display-name></channel>
<programme start="1" channel="svt1"><title>News &amp; more</title></programme>
<programme start="2" channel="other"><title>Dropped</title></programme></tv>`),
		[]hdhrChannel{{number: "10", name: "SVT1 HD", tvgID: "svt1"}, {number: "11", name: "SVT1 <FHD>", tvgID: "svt1"}})
	if err != nil {
		t.Fatal(err)
	}
	w.Flush()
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
