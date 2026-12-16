package iptvproxy

// HDHomeRun emulation, so Plex (and Emby/Jellyfin) can use a feed or view as a
// network tuner. Plex can't send credentials, so they are part of the address:
// <host>/hdhr/<username>/<password>.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/oskarrn93/iptv-proxy/internal/iptvproxy/curation"
)

const defaultTunerCount = 2

var tvgChnoPattern = regexp.MustCompile(`(?i)tvg-chno="(\d+(?:\.\d+)?)"`)

type hdhrChannel struct {
	number, name, tvgID, link string
}

// hdhrLineup lists the live channels of a rewritten playlist. The number is
// what Plex stores its channel mapping and recordings against, so it is taken
// from the channel (tvg-chno, else stream id) rather than its position, which
// shifts whenever the upstream adds a channel.
func hdhrLineup(body string) []hdhrChannel {
	var channels []hdhrChannel
	used := map[string]bool{}
	next := 1
	var extinf string
	for raw := range strings.Lines(body) {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "#EXTINF"):
			extinf = line
		case line == "" || strings.HasPrefix(line, "#"):
		case extinf != "":
			info := extinf
			extinf = ""
			prefix, _, ok := linkParts(line)
			if !ok || prefix == "timeshift" || classifySessionKind(prefix) == sessionKindVOD {
				continue
			}
			entry := curation.ParseEntry(info, line)
			number := entry.StreamID
			if m := tvgChnoPattern.FindStringSubmatch(info); m != nil {
				number = m[1]
			}
			for number == "" || used[number] {
				number = strconv.Itoa(next)
				next++
			}
			used[number] = true
			channels = append(channels, hdhrChannel{number: number, name: entry.Name, tvgID: entry.TvgID, link: line})
		}
	}
	return channels
}

// hdhr authenticates a tuner request and runs next as the matched feed or view.
func (p *Proxy) hdhr(next func(w http.ResponseWriter, r *http.Request, f *feedService, v *resolvedView)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f, v, candidate := p.matchPrincipal(Credentials{
			Username: r.PathValue("username"),
			Password: r.PathValue("password"),
		})
		if f == nil {
			// The path holds the password, which must not reach the log.
			safe := r.Clone(r.Context())
			safe.URL.Path = "/hdhr"
			p.rejectUnauthorized(w, safe, candidate)
			return
		}
		f.instrument(routeHDHR, requestHost(r), w, func(w http.ResponseWriter) {
			next(w, r, f, v)
		})
	}
}

// hdhrBaseURL is the tuner address as the client spelled it.
func hdhrBaseURL(r *http.Request) string {
	return requestBaseURL(r) + "/hdhr/" + url.PathEscape(r.PathValue("username")) + "/" + url.PathEscape(r.PathValue("password"))
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (p *Proxy) handleHDHRDiscover(w http.ResponseWriter, r *http.Request, f *feedService, _ *resolvedView) {
	// Plex tells tuners apart by DeviceID, so every login needs its own.
	id := sha256.Sum256([]byte(r.PathValue("username")))
	base := hdhrBaseURL(r)
	writeJSON(w, map[string]any{
		"FriendlyName":    "iptv-proxy " + r.PathValue("username"),
		"Manufacturer":    "Silicondust",
		"ModelNumber":     "HDTC-2US",
		"FirmwareName":    "hdhomerun3_atsc",
		"FirmwareVersion": "20200101",
		"DeviceID":        hex.EncodeToString(id[:4]),
		"DeviceAuth":      "iptv-proxy",
		"BaseURL":         base,
		"LineupURL":       base + "/lineup.json",
		"TunerCount":      f.tunerCount,
	})
}

func handleHDHRLineupStatus(w http.ResponseWriter, _ *http.Request, _ *feedService, _ *resolvedView) {
	writeJSON(w, map[string]any{"ScanInProgress": 0, "ScanPossible": 0, "Source": "Cable", "SourceList": []string{"Cable"}})
}

func (p *Proxy) hdhrChannels(r *http.Request, f *feedService, v *resolvedView) ([]hdhrChannel, error) {
	result, err := f.getPlaylist(r.Context(), r.Header)
	if err != nil {
		return nil, err
	}
	if v != nil {
		return hdhrLineup(v.playlist(f, result.body).body), nil
	}
	return hdhrLineup(result.body), nil
}

func (p *Proxy) handleHDHRLineup(w http.ResponseWriter, r *http.Request, f *feedService, v *resolvedView) {
	channels, err := p.hdhrChannels(r, f, v)
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	base := requestBaseURL(r)
	lineup := make([]map[string]string, len(channels))
	for i, c := range channels {
		lineup[i] = map[string]string{"GuideNumber": c.number, "GuideName": c.name, "URL": applyBaseURL(c.link, base)}
	}
	writeJSON(w, lineup)
}

func (p *Proxy) handleHDHRGuide(w http.ResponseWriter, r *http.Request, f *feedService, v *resolvedView) {
	channels, err := p.hdhrChannels(r, f, v)
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	epg, _, _, err := f.epgCache.getOrFetch(f.fetchEPG)
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	out := bufio.NewWriter(w)
	if err := writeGuide(out, bytes.NewReader(epg.body), channels); err != nil {
		loggerFromContext(r.Context(), f.logger).ErrorContext(r.Context(), "guide filter failed", "error", err)
		// Headers may be sent already; a cut connection can't pass for a complete guide.
		panic(http.ErrAbortHandler)
	}
	_ = out.Flush()
}

type xmltvProgramme struct {
	Attrs []xml.Attr `xml:",any,attr"`
	Inner string     `xml:",innerxml"`
}

// writeGuide copies the programmes of the lineup's channels out of an XMLTV
// guide, renaming each channel to its lineup number so Plex maps them unaided.
// Several channels may share a tvg-id (HD and FHD variants); each gets a copy.
func writeGuide(out *bufio.Writer, guide io.Reader, channels []hdhrChannel) error {
	escape := func(s string) {
		_ = xml.EscapeText(out, []byte(s))
	}
	numbers := map[string][]string{}
	out.WriteString(xml.Header + "<tv>\n")
	for _, c := range channels {
		if c.tvgID != "" {
			numbers[c.tvgID] = append(numbers[c.tvgID], c.number)
		}
		out.WriteString(`<channel id="`)
		escape(c.number)
		out.WriteString(`"><display-name>`)
		escape(c.name)
		out.WriteString("</display-name></channel>\n")
	}

	dec := xml.NewDecoder(guide)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		start, ok := tok.(xml.StartElement)
		if !ok || start.Name.Local != "programme" {
			continue
		}
		var prog xmltvProgramme
		if err := dec.DecodeElement(&prog, &start); err != nil {
			return err
		}
		var channel string
		for _, a := range prog.Attrs {
			if a.Name.Local == "channel" {
				channel = a.Value
			}
		}
		for _, number := range numbers[channel] {
			out.WriteString("<programme")
			for _, a := range prog.Attrs {
				value := a.Value
				if a.Name.Local == "channel" {
					value = number
				}
				out.WriteString(" " + a.Name.Local + `="`)
				escape(value)
				out.WriteByte('"')
			}
			out.WriteByte('>')
			out.WriteString(prog.Inner)
			out.WriteString("</programme>\n")
		}
	}
	out.WriteString("</tv>\n")
	return nil
}
