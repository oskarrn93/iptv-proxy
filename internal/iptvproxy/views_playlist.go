package iptvproxy

import (
	"cmp"
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/oskarrn93/iptv-proxy/internal/iptvproxy/curation"
)

// viewPlaylist is a feed's cached playlist as one view sees it: only the
// channels its rules allow, with the view's own credentials in every link, plus
// the set of channels it must not be able to play.
type viewPlaylist struct {
	body string
	// channels maps streamKey of every channel the playlist lists to whether
	// the view may play it.
	channels map[string]bool
}

// streamKey identifies a channel independent of how a client spells its link:
// rest must already be percent-decoded, and the extension is normalized away,
// because Xtream clients routinely ask for 1234.m3u8 where the playlist says
// 1234.ts. The Xtream live forms of one stream id (/live/u/p/ID.ts,
// /u/p/ID, /timeshift/u/p/<duration>/<start>/ID.ts) share one key, so a
// channel can't be reached through a sibling URL shape. isChannel reports
// whether the link has one of those forms.
func streamKey(prefix, rest string) (key string, isChannel bool) {
	segments := strings.Split(rest, "/")
	last := segments[len(segments)-1]
	stem := strings.TrimSuffix(last, path.Ext(last))
	switch {
	case (prefix == "live" || prefix == bareCredsStreamPrefix) && len(segments) == 1,
		prefix == "timeshift" && len(segments) == 3:
		return "live/" + stem, true
	}
	return prefix + "/" + strings.TrimSuffix(rest, path.Ext(rest)), false
}

// linkParts splits a rewritten link line, which always has the shape
// baseURLPlaceholder/<prefix>/<username>/<password>/<rest> (see
// writeStreamURI), into prefix and rest. ok is false for anything else.
func linkParts(line string) (prefix, rest string, ok bool) {
	after, found := strings.CutPrefix(strings.TrimSpace(line), baseURLPlaceholder+"/")
	if !found {
		return "", "", false
	}
	parts := strings.SplitN(after, "/", 4)
	if len(parts) < 3 {
		return "", "", false
	}
	if len(parts) == 4 {
		rest, _, _ = strings.Cut(parts[3], "?")
	}
	return parts[0], rest, true
}

// swapLinkCredentials rewrites the feed credentials in every rewritten link of
// line (a bare URI line or a URI="..." attribute) to the view's. Only
// placeholder links are touched, never free text. Besides the credential slot
// after the prefix, the feed's credentials are swapped wherever
// writeStreamURI put them: whole path segments of the rest and query values.
func swapLinkCredentials(line string, from, to Credentials) string {
	if !strings.Contains(line, baseURLPlaceholder) {
		return line
	}
	swap := credentialSwap{from: from, to: to}
	var out strings.Builder
	for {
		before, after, found := strings.Cut(line, baseURLPlaceholder+"/")
		out.WriteString(before)
		if !found {
			return out.String()
		}
		if strings.HasPrefix(after, epgLinkPrefix[1:]) {
			end := linkEnd(after)
			_, query := swap.apply("", after[len(epgLinkPrefix)-1:end])
			out.WriteString(baseURLPlaceholder + epgLinkPrefix + query)
			line = after[end:]
			continue
		}
		out.WriteString(baseURLPlaceholder + "/")
		prefix, tail, ok := strings.Cut(after, "/")
		if !ok {
			out.WriteString(after)
			return out.String()
		}
		out.WriteString(prefix + "/")
		rest, ok := strings.CutPrefix(tail, from.Username+"/"+from.Password+"/")
		if !ok {
			line = tail
			continue
		}
		out.WriteString(to.Username + "/" + to.Password + "/")

		end := linkEnd(rest)
		linkPath, linkQuery, _ := strings.Cut(rest[:end], "?")
		linkPath, linkQuery = swap.apply(linkPath, linkQuery)
		out.WriteString(linkPath)
		if linkQuery != "" {
			out.WriteString("?" + linkQuery)
		}
		line = rest[end:]
	}
}

// linkEnd is where the link starting s stops, on a line that may go on. A
// comma may belong to a path, but in a rewritten query it separates list items
// or starts an #EXTINF name.
func linkEnd(s string) int {
	end := strings.IndexAny(s, "\"' \t\x00")
	if end < 0 {
		end = len(s)
	}
	if q := strings.IndexByte(s[:end], '?'); q >= 0 {
		if comma := strings.IndexByte(s[q:end], ','); comma >= 0 {
			end = q + comma
		}
	}
	return len(strings.TrimRight(s[:end], ","))
}

// buildViewPlaylist filters body (a feed's rewritten playlist) down to what m
// allows. Entries are #EXTINF-led blocks ending at their URI line. Lines outside
// a block pass through in place, except under a manual order: then those between
// two entries move with the second (the next allowed one if it is denied).
func buildViewPlaylist(body string, m *curation.Matcher, feed, view Credentials) *viewPlaylist {
	var out strings.Builder
	out.Grow(len(body))
	// With a manual order, each allowed entry's span of out, to be sorted at
	// the end. A span begins where the previous one ended, so the lines between
	// two entries travel with the second.
	type block struct{ rank, start, end int }
	var blocks []block
	first, last := -1, 0
	writeLine := func(line string) {
		out.WriteString(swapLinkCredentials(line, feed, view))
		out.WriteByte('\n')
	}

	// allowed per channel key; a key shared by an allowed and a denied entry
	// (links differing only by query) can't be told apart by path, so allowed
	// wins.
	allowed := map[string]bool{}
	var pending []string
	var extinf string

	for raw := range strings.Lines(body) {
		line := strings.TrimRight(raw, "\r\n")
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "#EXTINF"):
			extinf = trimmed
			if first < 0 {
				first, last = out.Len(), out.Len()
			}
			pending = append(pending[:0], line)
		case pending != nil && (trimmed == "" || strings.HasPrefix(trimmed, "#")):
			pending = append(pending, line)
		case pending != nil:
			entry := curation.ParseEntry(extinf, trimmed)
			ok := m.Allow(entry)
			// Keyed as the view sees the link, which is how it comes back.
			swapped := swapLinkCredentials(line, feed, view)
			if prefix, rest, isLink := linkParts(swapped); isLink {
				if unescaped, err := url.PathUnescape(rest); err == nil {
					rest = unescaped
				}
				key, _ := streamKey(prefix, rest)
				allowed[key] = allowed[key] || ok
			}
			if ok {
				for _, p := range pending {
					writeLine(p)
				}
				out.WriteString(swapped)
				out.WriteByte('\n')
				if m.Ordered() {
					blocks = append(blocks, block{m.Rank(entry), last, out.Len()})
					last = out.Len()
				}
			}
			pending = nil
		default:
			writeLine(line)
		}
	}

	text := out.String()
	if len(blocks) > 0 {
		slices.SortStableFunc(blocks, func(a, b block) int { return cmp.Compare(a.rank, b.rank) })
		var sorted strings.Builder
		sorted.Grow(len(text))
		sorted.WriteString(text[:first])
		for _, b := range blocks {
			sorted.WriteString(text[b.start:b.end])
		}
		sorted.WriteString(text[last:])
		text = sorted.String()
	}

	return &viewPlaylist{body: strings.Clone(text), channels: allowed}
}

// viewPlaylistCache memoizes buildViewPlaylist for one resolvedView. The
// cached feed playlist is replaced only every playlistCacheTTL, so rebuilding
// on every poll or stream request would repeat a pass over tens of thousands
// of lines for nothing. Editing or deleting a view discards its resolvedView,
// and this with it.
type viewPlaylistCache struct {
	mu    sync.Mutex
	body  string
	value *viewPlaylist
}

func (v *resolvedView) playlist(feed *feedService, body string) *viewPlaylist {
	c := v.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.value == nil || c.body != body {
		c.value = buildViewPlaylist(body, v.Matcher, feed.creds, v.Credentials)
	}
	// Kept even when unchanged: comparing the same string again is a pointer
	// check, while a refetched copy of it is compared byte by byte.
	c.body = body
	return c.value
}

// serveViewPlaylist serves the view's filtered copy of the feed's cached
// playlist.
func (p *Proxy) serveViewPlaylist(ctx context.Context, w http.ResponseWriter, header http.Header, baseURL string, f *feedService, v *resolvedView) {
	result, err := f.getPlaylist(ctx, header)
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	vp := v.playlist(f, result.body)
	writePlaylistResponse(w, playlistFetchResult{body: vp.body, status: result.status}, baseURL)
}

// plainPath reports whether rest has no segment an upstream might normalize
// away, turning an unrecognized spelling back into a channel link.
func plainPath(rest string) bool {
	for segment := range strings.SplitSeq(rest, "/") {
		if segment == "" || segment == "." || segment == ".." || strings.Contains(segment, `\`) {
			return false
		}
	}
	return true
}

// isScriptPath reports whether any segment of path names a PHP script.
func isScriptPath(path string) bool {
	return strings.Contains(strings.ToLower(path)+"/", ".php/")
}

// viewMayStream reports whether the view may fetch target, which builder
// rebuilt from the view's request. The check runs on the upstream path rather
// than the request's, so no spelling of a link (say, a whole live path carried
// under the fallback prefix) shows the check one thing and the upstream
// another. A live channel the view's rules exclude, or the playlist doesn't
// list, is refused, so guessing or remembering its URL gets a view nowhere, as
// is any unlisted shape under a live prefix. Other links (HLS segments,
// sub-playlists) pass: they belong to a channel the view already reached.
func (p *Proxy) viewMayStream(r *http.Request, f *feedService, v *resolvedView, builder *feedService, target *url.URL) bool {
	// Debug: this runs for every stream and segment request a view makes.
	result, err := f.getPlaylistLogged(r.Context(), r.Header, slog.LevelDebug)
	if err != nil {
		// Can't tell what is excluded; fail closed rather than open a gap
		// during an upstream outage.
		return false
	}
	vp := v.playlist(f, result.body)
	path, _ := builder.hideCredentials().apply(target.Path, "")
	prefix, rest := streamURIPathParts(path, builder.creds)
	key, isChannel := streamKey(prefix, rest)
	if allowed, listed := vp.channels[key]; listed {
		return allowed
	}
	// A live channel the playlist doesn't list (say, one the feed's
	// exclude_group_prefixes dropped) isn't one the view's rules ever allowed.
	livePrefix := classifySessionKind(prefix) == sessionKindLive || prefix == "timeshift"
	return !isChannel && !livePrefix && plainPath(strings.TrimPrefix(target.Path, "/"))
}
