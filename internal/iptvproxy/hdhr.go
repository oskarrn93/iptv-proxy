package iptvproxy

// HDHomeRun emulation, so Plex (and Emby/Jellyfin) can use a feed or view as a
// network tuner. Plex can't send credentials, so they are part of the address:
// <host>/hdhr/<username>/<password>.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/oskarrn93/iptv-proxy/internal/iptvproxy/curation"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
)

const defaultTunerCount = 1

const (
	dummyBlock  = 4 * time.Hour
	dummyAhead  = 7 * 24 * time.Hour
	xmltvLayout = "20060102150405 -0700"
)

// unplacedBase lifts the channels an ordered view hasn't placed above any
// saved order, by a fixed amount so editing the order doesn't renumber them.
const unplacedBase = 100_000

var tvgChnoPattern = regexp.MustCompile(`(?i)tvg-chno="(\d+(?:\.\d+)?)"`)

type hdhrChannel struct {
	entry        curation.Entry
	number, link string
}

// hdhrLineup lists the live channels of a rewritten playlist. The number is
// what Plex stores its channel mapping and recordings against, so it comes from
// the channel itself (tvg-chno, else stream id, else a hash of its identity),
// never its position, which shifts whenever the upstream changes the playlist.
// An ordered view is renumbered by orderLineup.
func hdhrLineup(body string) []hdhrChannel {
	var channels []hdhrChannel
	var keys []string
	used := map[string]bool{}
	for info, line := range playlistEntries(body) {
		prefix, rest, ok := linkParts(line)
		if !ok || prefix == "timeshift" {
			continue
		}
		// A fallback link carries the whole upstream path, type segment included.
		if prefix == fallbackStreamPrefix {
			prefix, _, _ = strings.Cut(rest, "/")
		}
		if classifySessionKind(prefix) == sessionKindVOD {
			continue
		}
		entry := curation.ParseEntry(info, line)
		number := entry.StreamID
		if m := tvgChnoPattern.FindStringSubmatch(info); m != nil {
			number = m[1]
		}
		if used[number] {
			number = ""
		} else if number != "" {
			used[number] = true
		}
		channels = append(channels, hdhrChannel{entry: entry, number: number, link: line})
		keys = append(keys, entry.Key()+"\x00"+entry.Name)
	}
	// Only now, so a made-up number can't take one a later channel owns.
	for i := range channels {
		if channels[i].number != "" {
			continue
		}
		n := hashedNumber(keys[i])
		for used[strconv.Itoa(n)] {
			n++
		}
		channels[i].number = strconv.Itoa(n)
		used[channels[i].number] = true
	}
	return channels
}

// hashedNumber numbers a channel that has none of its own, above the range
// tvg-chno and stream ids normally use.
func hashedNumber(key string) int {
	sum := sha256.Sum256([]byte(key))
	return 10_000_000 + int(binary.BigEndian.Uint32(sum[:4])%90_000_000)
}

// hdhr authenticates a tuner request and runs next as the matched feed or view.
func (p *Proxy) hdhr(next func(w http.ResponseWriter, r *http.Request, f *feedService, v *resolvedView)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f, v, candidate := p.matchPrincipal(Credentials{
			Username: r.PathValue("username"),
			Password: r.PathValue("password"),
		})
		if f == nil {
			p.rejectUnauthorized(w, r, candidate)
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

func handleHDHRDiscover(w http.ResponseWriter, r *http.Request, f *feedService, _ *resolvedView) {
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

func hdhrChannels(r *http.Request, f *feedService, v *resolvedView) ([]hdhrChannel, error) {
	result, err := f.getPlaylist(r.Context(), r.Header)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return hdhrLineup(result.body), nil
	}
	if !v.Matcher.Ordered() {
		return hdhrLineup(v.playlist(f, result.body).body), nil
	}
	// Numbers are handed out in the feed's order and the view's applied after,
	// so reordering never decides which channel gets a contested number.
	channels := hdhrLineup(buildViewPlaylist(result.body, v.Matcher.Unordered(), f.creds, v.Credentials).body)
	orderLineup(v.Matcher, channels)
	return channels, nil
}

// orderLineup sorts and renumbers an ordered view's lineup, since Plex sorts its
// guide by number. A placed channel takes its place in the saved order, so an absent
// one leaves a gap; the rest keep their own number above unplacedBase.
func orderLineup(m *curation.Matcher, channels []hdhrChannel) {
	curation.Sort(m, channels, func(c hdhrChannel) curation.Entry { return c.entry })
	placed := map[int]bool{}
	for i := range channels {
		if rank := m.Rank(channels[i].entry); rank < m.OrderLen() && !placed[rank] {
			placed[rank] = true
			channels[i].number = strconv.Itoa(rank + 1)
		} else if n, err := strconv.ParseFloat(channels[i].number, 64); err == nil {
			channels[i].number = strconv.FormatFloat(n+unplacedBase, 'f', -1, 64)
		}
	}
}

func handleHDHRLineup(w http.ResponseWriter, r *http.Request, f *feedService, v *resolvedView) {
	channels, err := hdhrChannels(r, f, v)
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	base := requestBaseURL(r)
	lineup := make([]map[string]string, len(channels))
	for i, c := range channels {
		lineup[i] = map[string]string{"GuideNumber": c.number, "GuideName": c.entry.Name, "URL": applyBaseURL(c.link, base)}
	}
	writeJSON(w, lineup)
}

func handleHDHRGuide(w http.ResponseWriter, r *http.Request, f *feedService, v *resolvedView) {
	channels, err := hdhrChannels(r, f, v)
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	epg, err := f.getEPG(r.Context())
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	client := &errWriter{w: w}
	if err := writeGuide(client, bytes.NewReader(epg.body), channels, time.Now()); err != nil {
		logger := loggerFromContext(r.Context(), f.logger)
		if client.err != nil || r.Context().Err() != nil {
			logger.InfoContext(r.Context(), "guide download aborted", "error", err)
			return
		}
		logger.ErrorContext(r.Context(), "guide filter failed", "error", err)
		// For the metrics; the client may have been sent a 200 already.
		if rec, ok := w.(*statusRecorder); ok {
			rec.status = http.StatusBadGateway
		}
		// Headers may be sent already; a cut connection can't pass for a complete guide.
		panic(http.ErrAbortHandler)
	}
}

// errWriter remembers a failed write, telling a departed client apart from a
// bad guide.
type errWriter struct {
	w   io.Writer
	err error
}

func (e *errWriter) Write(p []byte) (int, error) {
	n, err := e.w.Write(p)
	if err != nil {
		e.err = err
	}
	return n, err
}

// writeGuide copies the programmes of the lineup's channels out of an XMLTV
// guide, renaming each channel to its lineup number so Plex maps them unaided.
// Several channels may share a tvg-id (HD and FHD variants); each gets a copy.
// Plex can't enable a channel without guide data, so one the guide has no
// programmes for gets placeholder ones.
//
// Provider guides are often not quite XML, so parsing is lenient and everything
// copied is serialized again: passing the source bytes through would hand Plex
// the same errors.
func writeGuide(w io.Writer, guide io.Reader, channels []hdhrChannel, now time.Time) error {
	out := bufio.NewWriter(w)
	numbers := map[string][]string{}
	covered := map[string]bool{} // by tvg-id
	for _, c := range channels {
		if c.entry.TvgID != "" {
			numbers[c.entry.TvgID] = append(numbers[c.entry.TvgID], c.number)
		}
	}

	headerWritten := false
	writeHeader := func(rootAttrs []xml.Attr) {
		if headerWritten {
			return
		}
		headerWritten = true
		out.WriteString(xml.Header + "<tv")
		// Programmes may use a namespace prefix that the root declares.
		for _, a := range rootAttrs {
			if a.Name.Space == "xmlns" {
				writeAttr(out, a.Name, a.Value)
			}
		}
		out.WriteString(">\n")
		for _, c := range channels {
			out.WriteString(`<channel id="`)
			escapeXML(out, c.number)
			out.WriteString(`"><display-name>`)
			escapeXML(out, c.entry.Name)
			out.WriteString("</display-name></channel>\n")
		}
	}

	dec, err := newGuideDecoder(guide)
	if err != nil {
		return err
	}
	// RawToken keeps namespace prefixes as written, but leaves matching the
	// end tags to us.
	var open []xml.Name
	var programme []xml.Attr // of the programme being copied, else nil
	var channel string
	var inner bytes.Buffer
	depth := 0 // of that programme in open
	for {
		tok, err := dec.RawToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			writeHeader(t.Attr)
			open = append(open, t.Name)
			switch {
			case programme != nil:
				inner.WriteString("<" + xmlName(t.Name))
				for _, a := range t.Attr {
					writeAttr(&inner, a.Name, a.Value)
				}
				inner.WriteByte('>')
			case t.Name.Local == "programme":
				for _, a := range t.Attr {
					if a.Name.Local == "channel" && len(numbers[a.Value]) > 0 {
						programme, channel, depth = t.Copy().Attr, a.Value, len(open)
						inner.Reset()
					}
				}
			}
		case xml.CharData:
			if programme != nil {
				escapeXML(&inner, string(t))
			}
		case xml.EndElement:
			i := len(open) - 1
			for i >= 0 && open[i] != t.Name {
				i--
			}
			if i < 0 {
				continue // a stray end tag
			}
			// Closes whatever was left open inside this element too.
			for len(open) > i {
				name := open[len(open)-1]
				open = open[:len(open)-1]
				if programme != nil && len(open) >= depth {
					inner.WriteString("</" + xmlName(name) + ">")
				}
			}
			if programme == nil || len(open) >= depth {
				continue
			}
			covered[channel] = true
			for _, number := range numbers[channel] {
				out.WriteString("<programme")
				for _, a := range programme {
					value := a.Value
					if a.Name.Local == "channel" {
						value = number
					}
					writeAttr(out, a.Name, value)
				}
				out.WriteByte('>')
				out.Write(inner.Bytes())
				// A write error is sticky; stop parsing once the client is gone.
				if _, err := out.WriteString("</programme>\n"); err != nil {
					return err
				}
			}
			programme = nil
		}
	}
	if len(open) > 0 {
		return io.ErrUnexpectedEOF
	}
	writeHeader(nil)
	blocks := dummyBlocks(now)
	for _, c := range channels {
		if covered[c.entry.TvgID] {
			continue
		}
		if err := writeDummyProgrammes(out, c, blocks); err != nil {
			return err
		}
	}
	out.WriteString("</tv>\n")
	return out.Flush()
}

// dummyBlocks opens a placeholder programme for each block of the week ahead.
// Blocks start on fixed UTC boundaries so a refresh doesn't move them, one block
// back so a recent guide still covers "now".
func dummyBlocks(now time.Time) []string {
	var blocks []string
	first := now.UTC().Truncate(dummyBlock).Add(-dummyBlock)
	for start := first; start.Before(now.Add(dummyAhead)); start = start.Add(dummyBlock) {
		blocks = append(blocks, `<programme start="`+start.Format(xmltvLayout)+`" stop="`+start.Add(dummyBlock).Format(xmltvLayout)+`" channel="`)
	}
	return blocks
}

// writeDummyProgrammes fills a channel's guide with blocks titled after it.
func writeDummyProgrammes(out *bufio.Writer, c hdhrChannel, blocks []string) error {
	var rest strings.Builder
	escapeXML(&rest, c.number)
	rest.WriteString(`"><title>`)
	escapeXML(&rest, c.entry.Name)
	rest.WriteString("</title></programme>\n")
	for _, block := range blocks {
		out.WriteString(block)
		if _, err := out.WriteString(rest.String()); err != nil {
			return err
		}
	}
	return nil
}

var xmlEncodingPattern = regexp.MustCompile(`^(?:\x{FEFF})?<\?xml[^>]*encoding=["']([^"']+)["']`)

// newGuideDecoder decodes a guide in its declared charset, blanking the bytes
// and control characters that encoding/xml rejects even when not strict.
func newGuideDecoder(guide io.Reader) (*xml.Decoder, error) {
	in := bufio.NewReader(guide)
	// A short guide is not an error here; the decoder reports what is wrong.
	prolog, _ := in.Peek(200)
	var r io.Reader = in
	if m := xmlEncodingPattern.FindSubmatch(prolog); m != nil {
		enc, err := htmlindex.Get(string(m[1]))
		if err != nil {
			return nil, fmt.Errorf("guide encoding %q: %w", m[1], err)
		}
		r = enc.NewDecoder().Reader(r)
	}
	dec := xml.NewDecoder(transform.NewReader(r, runes.Map(func(c rune) rune {
		if c < ' ' && c != '\t' && c != '\n' && c != '\r' || c == 0xFFFE || c == 0xFFFF {
			return ' '
		}
		return c
	})))
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	// Already decoded above.
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	return dec, nil
}

// xmlName spells a name from RawToken, whose Space is the prefix as written.
func xmlName(n xml.Name) string {
	if n.Space != "" {
		return n.Space + ":" + n.Local
	}
	return n.Local
}

type xmlWriter interface {
	io.Writer
	io.StringWriter
}

func escapeXML(w io.Writer, s string) {
	_ = xml.EscapeText(w, []byte(s))
}

func writeAttr(w xmlWriter, name xml.Name, value string) {
	w.WriteString(" " + xmlName(name) + `="`)
	escapeXML(w, value)
	w.WriteString(`"`)
}
