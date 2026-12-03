package iptvproxy

import (
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// refreshBackoff is how long the stale value is served after a failed refresh
// before upstream is tried again. Without it every request during an outage
// waits out its own fetch, up to the feed's timeout, to get that same value.
const refreshBackoff = time.Minute

// singleflightCache holds one upstream fetch result behind a TTL cache and a
// singleflight.Group, coalescing concurrent callers who miss the cache onto a
// single fetch. It backs both the playlist and EPG routes (see
// feedService.playlistCache/epgCache), which otherwise repeated this same
// mutex/cache/singleflight shape for two unrelated result types.
//
// A feedService has exactly one fetch target per cache (its playlist, or its
// EPG guide), so every call coalesces under the same fixed key rather than one
// derived per-request.
type singleflightCache[T any] struct {
	ttl time.Duration
	// staleWait is how long a caller waits for a refresh before taking the
	// stale value instead.
	staleWait time.Duration

	group singleflight.Group

	// mu guards value/cachedAt/failedAt. Reads and writes happen outside
	// group's own critical section (a cache hit skips group.Do entirely), so
	// they need their own lock rather than riding on singleflight's.
	mu       sync.Mutex
	value    T
	cachedAt time.Time
	failedAt time.Time
}

// newSingleflightCache builds a cache that serves a fetched value for ttl
// before the next request triggers a fresh fetch, coalescing concurrent
// misses via singleflight.
func newSingleflightCache[T any](ttl, staleWait time.Duration) *singleflightCache[T] {
	return &singleflightCache[T]{ttl: ttl, staleWait: staleWait}
}

// get returns the cached value if one has been stored and is either still
// within ttl or too recently failed to refresh (see refreshBackoff). A zero
// cachedAt means nothing has been cached yet, so no separate "is set" flag is
// needed.
func (c *singleflightCache[T]) get() (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	expired := time.Since(c.cachedAt) > c.ttl && time.Since(c.failedAt) > refreshBackoff
	if c.cachedAt.IsZero() || expired {
		var zero T
		return zero, false
	}
	return c.value, true
}

// store records a successful fetch for get to serve until it ages out.
func (c *singleflightCache[T]) store(v T) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.value = v
	c.cachedAt = time.Now()
	c.failedAt = time.Time{}
}

// lastStored returns the most recently stored value regardless of age.
func (c *singleflightCache[T]) lastStored() (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.value, !c.cachedAt.IsZero()
}

// refreshFailed starts the backoff (see refreshBackoff).
func (c *singleflightCache[T]) refreshFailed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failedAt = time.Now()
}

// getOrFetch returns the cached value, or runs fn on a miss and caches its
// result. If fn fails it falls back to the last stored value however old, so
// an upstream outage doesn't take down a feed that was serving fine; with
// nothing stored, the error is returned and the next call tries again. A fetch
// still running after staleWait also yields the stale value, and carries on in
// the background; only a caller with nothing stored waits it out. Storing
// inside the flight closes the window where a request landing just after the
// flight ended would refetch before the result was stored.
// cached reports that the value came from the cache without waiting out a
// fetch; shared reports that this call rode along on another in-flight fetch.
func (c *singleflightCache[T]) getOrFetch(fn func() (T, error)) (result T, cached, shared bool, err error) {
	if v, ok := c.get(); ok {
		return v, true, false, nil
	}
	flight := c.group.DoChan("", func() (any, error) {
		v, err := fn()
		if err == nil {
			c.store(v)
			return v, nil
		}
		c.refreshFailed()
		if stale, ok := c.lastStored(); ok {
			return stale, nil
		}
		return v, err
	})

	var giveUp <-chan time.Time
	stale, hasStale := c.lastStored()
	if hasStale {
		giveUp = time.After(c.staleWait)
	}

	select {
	case r := <-flight:
		if r.Err != nil {
			var zero T
			return zero, false, r.Shared, r.Err
		}
		return r.Val.(T), false, r.Shared, nil
	case <-giveUp:
		// Later callers shouldn't each sit through the same slow fetch.
		c.refreshFailed()
		return stale, true, false, nil
	}
}
