package iptvproxy

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// commentURLPattern finds absolute URLs on a playlist's tag and comment lines:
// url-tvg, tvg-logo, #EXTVLCOPT and whatever else a provider invents. A quoted
// value may hold a comma-separated list; an unquoted one ends at a comma, which
// on an #EXTINF line starts the channel name.
var commentURLPattern = regexp.MustCompile(`(?i)"https?://[^"]*"|'https?://[^']*'|https?://[^\s"',|]+`)

// rewriteCommentURLs rewrites the URLs on a tag or comment line that would give
// the upstream away. Others, such as logos on a public CDN, are left alone.
func (s *feedService) rewriteCommentURLs(line string, writeURI uriWriter) string {
	if !strings.Contains(line, "://") {
		return line
	}
	rewrite := func(raw string) string {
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
	return commentURLPattern.ReplaceAllStringFunc(line, func(match string) string {
		quote := ""
		if match[0] == '"' || match[0] == '\'' {
			quote, match = match[:1], match[1:len(match)-1]
		}
		var urls []string
		for _, part := range strings.Split(match, ",") {
			lower := strings.ToLower(part)
			if len(urls) == 0 || strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
				urls = append(urls, part)
				continue
			}
			urls[len(urls)-1] += "," + part
		}
		for i := range urls {
			urls[i] = rewrite(urls[i])
		}
		return quote + strings.Join(urls, ",") + quote
	})
}

// revealsUpstream reports whether u is on the upstream's host or carries one of
// its credentials.
func (s *feedService) revealsUpstream(u *url.URL) bool {
	if strings.EqualFold(u.Hostname(), s.target.Hostname()) {
		return true
	}
	values := strings.Split(u.Path, "/")
	for _, vs := range u.Query() {
		values = append(values, vs...)
	}
	return slices.ContainsFunc(values, func(v string) bool {
		return v != "" && (v == s.upstreamCreds.Username || v == s.upstreamCreds.Password)
	})
}
