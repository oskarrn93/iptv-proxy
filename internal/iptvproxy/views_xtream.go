package iptvproxy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"

	"github.com/oskarrn93/iptv-proxy/internal/iptvproxy/curation"
)

// forView returns s speaking as one of its views: links and logins it writes
// carry the view's credentials, and the view's credentials in a request are
// swapped for the upstream's. Everything else, the upstream and the metrics
// included, is shared with the feed. That includes playlistCache, so never
// call getPlaylist on the copy: it could cache links carrying the view's
// credentials for the whole feed.
func (s *feedService) forView(c Credentials) *feedService {
	vs := *s
	vs.creds = c
	return &vs
}

// serveViewXtreamAPI serves player_api.php to a view. Live channel and
// category listings are filtered by the view's rules; every other action
// (VOD, series, EPG lookups, login) passes through unfiltered, with the view's
// own credentials in place of the upstream's.
func (p *Proxy) serveViewXtreamAPI(ctx context.Context, w http.ResponseWriter, header http.Header, rawQuery, baseURL string, f *feedService, v *resolvedView) {
	rawQuery, err := viewQuery(rawQuery)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	vs := f.forView(v.Credentials)
	vs.serveXtreamAPI(ctx, w, header, rawQuery, baseURL, vs.liveFilter(ctx, header, rawQuery, v.Matcher))
}

// plainParamName is a parameter name every server reads the same way. PHP
// upstreams rewrite others (" action", "action[]"), which would let the
// upstream run an action the filter never saw.
var plainParamName = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// viewQuery re-encodes a view's query so the proxy and the upstream agree on
// which action runs.
func viewQuery(rawQuery string) (string, error) {
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", errors.New("malformed query")
	}
	for name := range query {
		if !plainParamName.MatchString(name) {
			return "", errors.New("unsupported parameter name")
		}
	}
	if len(query["action"]) > 1 {
		return "", errors.New("repeated action parameter")
	}
	return query.Encode(), nil
}

// liveFilter returns the filter for the request's action, or nil when the
// action isn't one a view restricts.
func (s *feedService) liveFilter(ctx context.Context, header http.Header, rawQuery string, m *curation.Matcher) xtreamFilter {
	query, _ := url.ParseQuery(rawQuery)
	switch query.Get("action") {
	case "get_live_streams":
		return func(parsed interface{}) (interface{}, error) {
			streams, err := asObjects(parsed)
			if err != nil {
				return nil, err
			}
			groups, err := s.liveCategoryNames(ctx, header, rawQuery, m)
			if err != nil {
				return nil, err
			}
			return filterLiveStreams(streams, groups, m), nil
		}
	case "get_live_categories":
		return func(parsed interface{}) (interface{}, error) {
			categories, err := asObjects(parsed)
			if err != nil {
				return nil, err
			}
			all, err := s.fetchXtreamList(ctx, header, rawQuery, "get_live_streams")
			if err != nil {
				return nil, err
			}
			groups := categoryNames(categories)
			kept := map[string]bool{}
			for _, st := range filterLiveStreams(all, groups, m.Unordered()) {
				kept[scalar(st.(map[string]interface{})["category_id"])] = true
			}
			out := make([]interface{}, 0, len(categories))
			for _, c := range categories {
				if kept[scalar(c["category_id"])] {
					out = append(out, c)
				}
			}
			return out, nil
		}
	}
	return nil
}

// liveCategoryNames maps category_id to name for group-based rules. It costs
// an extra upstream call, so it is made only when a rule looks at groups.
func (s *feedService) liveCategoryNames(ctx context.Context, header http.Header, rawQuery string, m *curation.Matcher) (map[string]string, error) {
	if !m.UsesGroup() {
		return nil, nil
	}
	categories, err := s.fetchXtreamList(ctx, header, rawQuery, "get_live_categories")
	if err != nil {
		return nil, err
	}
	return categoryNames(categories), nil
}

func categoryNames(categories []map[string]interface{}) map[string]string {
	names := make(map[string]string, len(categories))
	for _, c := range categories {
		names[scalar(c["category_id"])], _ = c["category_name"].(string)
	}
	return names
}

// fetchXtreamList fetches an unfiltered list action for the same login as the
// client's own request.
func (s *feedService) fetchXtreamList(ctx context.Context, header http.Header, rawQuery, action string) ([]map[string]interface{}, error) {
	query, _ := url.ParseQuery(rawQuery)
	query.Set("action", action)
	query.Del("category_id")
	_, body, pfErr := s.fetchXtreamAPI(ctx, header, query.Encode())
	if pfErr != nil {
		return nil, pfErr
	}
	var parsed interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	return asObjects(parsed)
}

// asObjects reads a decoded JSON array of objects. An upstream that answers an
// empty list with `false` or `null` counts as empty.
func asObjects(parsed interface{}) ([]map[string]interface{}, error) {
	switch val := parsed.(type) {
	case nil, bool:
		return nil, nil
	case []interface{}:
		out := make([]map[string]interface{}, 0, len(val))
		for _, item := range val {
			m, ok := item.(map[string]interface{})
			if !ok {
				return nil, errors.New("unexpected list item in xtream response")
			}
			out = append(out, m)
		}
		return out, nil
	}
	return nil, errors.New("unexpected xtream response shape")
}

// scalar renders a JSON id, which providers send as either a string or a
// number, as a string.
func scalar(v interface{}) string {
	switch val := v.(type) {
	case string:
		return val
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	}
	return ""
}

// filterLiveStreams returns the allowed streams as []interface{}, the shape
// rewriteXtreamValue walks.
func filterLiveStreams(streams []map[string]interface{}, groups map[string]string, m *curation.Matcher) []interface{} {
	type ranked struct {
		rank   int
		stream map[string]interface{}
	}
	kept := make([]ranked, 0, len(streams))
	for _, st := range streams {
		name, _ := st["name"].(string)
		tvg, _ := st["epg_channel_id"].(string)
		entry := curation.Entry{
			Name:     name,
			Group:    groups[scalar(st["category_id"])],
			TvgID:    tvg,
			StreamID: scalar(st["stream_id"]),
		}
		if m.Allow(entry) {
			kept = append(kept, ranked{m.Rank(entry), st})
		}
	}
	slices.SortStableFunc(kept, func(a, b ranked) int { return cmp.Compare(a.rank, b.rank) })
	out := make([]interface{}, len(kept))
	for i, k := range kept {
		// Many players sort by num rather than by list position. It depends
		// only on the stream and the order, so a category listing and the full
		// one agree and categories don't collide: placed channels take their
		// place in the order, the rest keep their num shifted past it.
		if m.Ordered() {
			if k.rank < m.OrderLen() {
				k.stream["num"] = k.rank + 1
			} else if num, err := strconv.Atoi(scalar(k.stream["num"])); err == nil {
				k.stream["num"] = num + m.OrderLen()
			}
		}
		out[i] = k.stream
	}
	return out
}
