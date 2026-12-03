package iptvproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestFetches_TimeoutBoundsStallsNotTotalDownload(t *testing.T) {
	const timeout = 300 * time.Millisecond
	fetches := map[string]func(*feedService, *url.URL) *httptest.ResponseRecorder{
		"playlist": func(s *feedService, _ *url.URL) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			s.servePlaylist(context.Background(), w, http.Header{}, "http://proxy")
			return w
		},
		"nested playlist": func(s *feedService, target *url.URL) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			s.serve(context.Background(), w, http.MethodGet, http.Header{}, target, "http://proxy")
			return w
		},
		"epg": func(s *feedService, _ *url.URL) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			s.serveEPG(context.Background(), w)
			return w
		},
		"xtream api": func(s *feedService, _ *url.URL) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			status, body, err := s.fetchXtreamAPI(context.Background(), http.Header{}, "")
			if err != nil {
				writeUpstreamError(w, err)
				return w
			}
			w.WriteHeader(status)
			_, _ = w.Write(body)
			return w
		},
	}

	for name, fetch := range fetches {
		for _, stalls := range []bool{false, true} {
			t.Run(name+map[bool]string{false: " slow", true: " stalled"}[stalls], func(t *testing.T) {
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					// Longer than serveWith's 512-byte sniff, then more than
					// timeout in total with each gap well inside it.
					_, _ = w.Write([]byte("#EXTM3U\n" + strings.Repeat("# padding\n", 100)))
					for range 8 {
						w.(http.Flusher).Flush()
						gap := timeout / 5
						if stalls {
							gap = 3 * timeout
						}
						select {
						case <-r.Context().Done():
							return
						case <-time.After(gap):
						}
						_, _ = w.Write([]byte("# more\n"))
					}
					_, _ = w.Write([]byte("# end\n"))
				}))
				defer upstream.Close()

				cfg := testFeedConfig(upstream.URL + "/get.php?username=u&password=p")
				cfg.Timeout = timeout
				s := newServiceFor(t, cfg)
				s.playlistTimeout = timeout // below the floor, to stall in test time
				target, _ := url.Parse(upstream.URL + "/live/u/p/index.m3u8")

				w := fetch(s, target)

				if stalls {
					assert.Equal(t, http.StatusBadGateway, w.Code)
					return
				}
				assert.Equal(t, http.StatusOK, w.Code)
				assert.Contains(t, w.Body.String(), "# end")
			})
		}
	}
}

func TestFetchPlaylist_WaitsLongerThanChannelTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte("#EXTM3U\n"))
	}))
	defer upstream.Close()

	cfg := testFeedConfig(upstream.URL + "/get.php?username=u&password=p")
	cfg.Timeout = 100 * time.Millisecond
	s := newServiceFor(t, cfg)

	w := httptest.NewRecorder()
	s.servePlaylist(context.Background(), w, http.Header{}, "http://proxy")

	assert.Equal(t, http.StatusOK, w.Code)
}
