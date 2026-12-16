package iptvproxy

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/oskarrn93/iptv-proxy/internal/iptvproxy/curation"
)

func TestRejectUnauthorized_DoesNotLogPasswordFromPath(t *testing.T) {
	p, _ := newViewProxy(t, curation.Rules{})
	var logs bytes.Buffer
	p.logger = slog.New(slog.NewTextHandler(&logs, nil))

	for _, path := range []string{
		"/live/user/s3cret/1.ts",
		"/user/s3cret/1.ts",
		"/timeshift/user/s3cret/60/2026-01-01:00-00/1.ts",
		"/hdhr/user/s3cret/lineup.json",
		"/hdhr/user/s3cret",
	} {
		logs.Reset()
		get(p, path)
		if got := logs.String(); !strings.Contains(got, "auth failed") || strings.Contains(got, "s3cret") {
			t.Errorf("%s logged: %s", path, got)
		}
	}
}
