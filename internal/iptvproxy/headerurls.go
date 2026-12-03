package iptvproxy

import (
	"net/url"
	"slices"
	"strings"
)

// rewriteCommentURLs rewrites the URLs on a tag or comment line that would give
// the upstream away. Others, such as logos on a public CDN, are left alone.
// URLs are found wherever they are: url-tvg, tvg-logo, #EXTVLCOPT and whatever
// else a provider invents.
func (s *feedService) rewriteCommentURLs(line string, writeURI uriWriter) string {
	var out strings.Builder
	copied := 0
	for pos := 0; ; {
		start, end, ok := nextURL(line, pos)
		if !ok {
			break
		}
		if replaced := s.rewriteURLList(line[start:end], writeURI); replaced != line[start:end] {
			out.WriteString(line[copied:start])
			out.WriteString(replaced)
			copied = end
		}
		pos = end
	}
	if copied == 0 {
		return line
	}
	out.WriteString(line[copied:])
	return out.String()
}

// nextURL finds the next absolute http(s) URL in line at or after from,
// including its quotes if it has them. A quoted value runs to the closing
// quote; an unquoted one also ends at a comma, which on an #EXTINF line starts
// the channel name.
//
// Hand-written because nearly every line of a large playlist has a logo URL,
// and a regexp there dominated the whole rewrite.
func nextURL(line string, from int) (start, end int, ok bool) {
	for search := from; ; {
		i := strings.Index(line[search:], "://")
		if i < 0 {
			return 0, 0, false
		}
		sep := search + i
		search = sep + len("://")
		switch {
		case sep-5 >= from && strings.EqualFold(line[sep-5:sep], "https"):
			start = sep - 5
		case sep-4 >= from && strings.EqualFold(line[sep-4:sep], "http"):
			start = sep - 4
		default:
			continue
		}
		if start > from && (line[start-1] == '"' || line[start-1] == '\'') {
			if closing := strings.IndexByte(line[search:], line[start-1]); closing >= 0 {
				return start - 1, search + closing + 1, true
			}
		}
		end = strings.IndexAny(line[search:], " \t\n\f\r\"',|")
		if end < 0 {
			end = len(line) - search
		}
		if end > 0 {
			return start, search + end, true
		}
	}
}

// rewriteURLList rewrites one nextURL match. A quoted value may hold a
// comma-separated list.
func (s *feedService) rewriteURLList(match string, writeURI uriWriter) string {
	if match[0] == '"' || match[0] == '\'' {
		quote := match[:1]
		inner := match[1 : len(match)-1]
		if !strings.Contains(inner, ",") {
			return quote + s.rewriteCommentURL(inner, writeURI) + quote
		}
		var urls []string
		for part := range strings.SplitSeq(inner, ",") {
			lower := strings.ToLower(part)
			if len(urls) == 0 || strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
				urls = append(urls, part)
				continue
			}
			urls[len(urls)-1] += "," + part
		}
		for i := range urls {
			urls[i] = s.rewriteCommentURL(urls[i], writeURI)
		}
		return quote + strings.Join(urls, ",") + quote
	}
	return s.rewriteCommentURL(match, writeURI)
}

func (s *feedService) rewriteCommentURL(raw string, writeURI uriWriter) string {
	u, err := url.Parse(raw)
	if err != nil {
		// Unreadable, so it can't be rewritten; drop it if it may leak.
		if s.upstreamCreds.Password != "" && strings.Contains(raw, s.upstreamCreds.Password) {
			return ""
		}
		return raw
	}
	if !s.revealsUpstream(u) {
		return raw
	}
	var out strings.Builder
	writeURI(&out, u)
	return out.String()
}

// revealsUpstream reports whether u is on the upstream's host or carries one of
// its credentials.
func (s *feedService) revealsUpstream(u *url.URL) bool {
	if s.onUpstreamHost(u) {
		return true
	}
	isCredential := func(v string) bool {
		return v != "" && (v == s.upstreamCreds.Username || v == s.upstreamCreds.Password)
	}
	for segment := range strings.SplitSeq(u.Path, "/") {
		if isCredential(segment) {
			return true
		}
	}
	if u.RawQuery == "" {
		return false
	}
	for _, values := range u.Query() {
		if slices.ContainsFunc(values, isCredential) {
			return true
		}
	}
	return false
}
