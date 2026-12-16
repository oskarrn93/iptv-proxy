// Package curation decides which channels of a playlist a view may see.
// It is pure (no I/O, no HTTP) so rules can be re-evaluated against every
// freshly fetched playlist: a rule set is stored, never its results.
package curation

import (
	"fmt"
	"math"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Entry is one channel of a playlist.
type Entry struct {
	Name     string
	Group    string
	TvgID    string
	StreamID string
}

// Key is the stable identity pins and blocks refer to. It deliberately is not
// the URL, which changes whenever the upstream rotates hosts or tokens.
func (e Entry) Key() string {
	switch {
	case e.TvgID != "":
		return "tvg:" + e.TvgID
	case e.StreamID != "":
		return "id:" + e.StreamID
	default:
		return "name:" + strings.ToLower(strings.TrimSpace(e.Name))
	}
}

var (
	groupTitlePattern = regexp.MustCompile(`(?i)group-title="([^"]*)"`)
	tvgIDPattern      = regexp.MustCompile(`(?i)tvg-id="([^"]*)"`)
)

// GroupTitle returns a #EXTINF line's group-title attribute.
func GroupTitle(extinf string) (string, bool) {
	m := groupTitlePattern.FindStringSubmatch(extinf)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// DisplayName returns the channel name from a #EXTINF line: everything after
// the comma that ends the duration and attributes. The name may contain commas
// itself, and so may a quoted attribute value.
func DisplayName(extinf string) string {
	quoted := false
	idx := strings.IndexFunc(extinf, func(r rune) bool {
		if r == '"' {
			quoted = !quoted
		}
		return r == ',' && !quoted
	})
	// An unbalanced quote hides every separator; take the last comma then.
	if idx == -1 {
		idx = strings.LastIndex(extinf, ",")
	}
	if idx != -1 && idx+1 < len(extinf) {
		return strings.TrimSpace(extinf[idx+1:])
	}
	return extinf
}

// ParseEntry builds an Entry from a #EXTINF line and the URI line after it.
func ParseEntry(extinf, uri string) Entry {
	e := Entry{Name: DisplayName(extinf)}
	e.Group, _ = GroupTitle(extinf)
	if m := tvgIDPattern.FindStringSubmatch(extinf); m != nil {
		e.TvgID = m[1]
	}
	// Xtream stream links end in /<numeric stream_id>.<ext>.
	base := path.Base(strings.SplitN(uri, "?", 2)[0])
	id := strings.TrimSuffix(base, path.Ext(base))
	if id != "" && strings.Trim(id, "0123456789") == "" {
		e.StreamID = id
	}
	return e
}

const (
	FieldName  = "name"
	FieldGroup = "group"
	FieldTvgID = "tvg_id"
)

// Pattern is a regular expression applied to one field of an Entry.
type Pattern struct {
	Field string `json:"field"`
	Regex string `json:"regex"`
}

// Rules is the stored, user-edited selection.
type Rules struct {
	Include []Pattern `json:"include,omitempty"`
	Exclude []Pattern `json:"exclude,omitempty"`
	Pinned  []string  `json:"pinned,omitempty"`
	Blocked []string  `json:"blocked,omitempty"`
	// Order lists the channels that come first, in this order. It selects
	// nothing: unlisted channels follow in the playlist's own order.
	Order []string `json:"order,omitempty"`
}

type compiledPattern struct {
	field string
	re    *regexp.Regexp
}

// Matcher is a compiled Rules, safe for concurrent use.
type Matcher struct {
	include, exclude []compiledPattern
	pinned, blocked  map[string]struct{}
	rank             map[string]int
}

// UsesGroup reports whether any pattern looks at the group, so a caller that
// has to look group names up can skip the lookup when no rule needs it.
func (m *Matcher) UsesGroup() bool {
	isGroup := func(p compiledPattern) bool { return p.field == FieldGroup }
	return slices.ContainsFunc(m.include, isGroup) || slices.ContainsFunc(m.exclude, isGroup)
}

func compile(ps []Pattern) ([]compiledPattern, error) {
	out := make([]compiledPattern, 0, len(ps))
	for _, p := range ps {
		switch p.Field {
		case FieldName, FieldGroup, FieldTvgID:
		default:
			return nil, fmt.Errorf("unknown field %q", p.Field)
		}
		re, err := regexp.Compile(p.Regex)
		if err != nil {
			return nil, fmt.Errorf("invalid regex %q: %w", p.Regex, err)
		}
		out = append(out, compiledPattern{p.Field, re})
	}
	return out, nil
}

func set(keys []string) map[string]struct{} {
	m := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		m[k] = struct{}{}
	}
	return m
}

// Compile validates and compiles rules.
func Compile(r Rules) (*Matcher, error) {
	inc, err := compile(r.Include)
	if err != nil {
		return nil, fmt.Errorf("include: %w", err)
	}
	exc, err := compile(r.Exclude)
	if err != nil {
		return nil, fmt.Errorf("exclude: %w", err)
	}
	rank := make(map[string]int, len(r.Order))
	for i, k := range r.Order {
		if _, ok := rank[k]; !ok {
			rank[k] = i
		}
	}
	return &Matcher{inc, exc, set(r.Pinned), set(r.Blocked), rank}, nil
}

func (c compiledPattern) matches(e Entry) bool {
	switch c.field {
	case FieldGroup:
		return c.re.MatchString(e.Group)
	case FieldTvgID:
		return c.re.MatchString(e.TvgID)
	default:
		return c.re.MatchString(e.Name)
	}
}

func anyMatch(ps []compiledPattern, e Entry) bool {
	return slices.ContainsFunc(ps, func(p compiledPattern) bool { return p.matches(e) })
}

// Allow applies, in order: blocked, pinned, exclude, include. With no include
// patterns everything not otherwise excluded is allowed.
func (m *Matcher) Allow(e Entry) bool {
	// Key allocates, and most rule sets pin and block nothing.
	if len(m.pinned) > 0 || len(m.blocked) > 0 {
		key := e.Key()
		if _, ok := m.blocked[key]; ok {
			return false
		}
		if _, ok := m.pinned[key]; ok {
			return true
		}
	}
	if anyMatch(m.exclude, e) {
		return false
	}
	return len(m.include) == 0 || anyMatch(m.include, e)
}

// Ordered reports whether the rules reorder anything.
func (m *Matcher) Ordered() bool { return len(m.rank) > 0 }

// Rank is the sort key of e: a stable sort by it puts the ordered channels
// first and leaves every other one where the playlist had it.
func (m *Matcher) Rank(e Entry) int {
	if len(m.rank) == 0 {
		return 0
	}
	if r, ok := m.rank[e.Key()]; ok {
		return r
	}
	return math.MaxInt
}

// Orphans returns pinned and blocked keys that no entry in the current
// playlist carries any more, so the UI can flag rules the upstream outgrew.
func (m *Matcher) Orphans(entries []Entry) []string {
	if len(m.pinned) == 0 && len(m.blocked) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		seen[e.Key()] = struct{}{}
	}
	var out []string
	for _, s := range []map[string]struct{}{m.pinned, m.blocked} {
		for k := range s {
			if _, ok := seen[k]; !ok {
				out = append(out, k)
			}
		}
	}
	return out
}
