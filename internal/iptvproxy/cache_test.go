package iptvproxy

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSingleflightCache_BacksOffAfterFailedRefresh(t *testing.T) {
	c := newSingleflightCache[int](time.Hour, time.Hour)
	c.store(1)
	c.backdate(2 * time.Hour)
	calls := 0
	failing := func() (int, error) { calls++; return 0, errors.New("upstream down") }

	for range 3 {
		v, _, _, err := c.getOrFetch(failing)
		require.NoError(t, err)
		assert.Equal(t, 1, v)
	}
	assert.Equal(t, 1, calls, "requests within the backoff should get the stale value without refetching")

	c.failedAt = c.failedAt.Add(-refreshBackoff - time.Second)
	v, _, _, err := c.getOrFetch(func() (int, error) { return 2, nil })
	require.NoError(t, err)
	assert.Equal(t, 2, v, "upstream should be tried again once the backoff ends")
}

func TestSingleflightCache_NoBackoffWithoutStaleValue(t *testing.T) {
	c := newSingleflightCache[int](time.Hour, time.Hour)
	calls := 0
	failing := func() (int, error) { calls++; return 0, errors.New("upstream down") }

	for range 2 {
		_, _, _, err := c.getOrFetch(failing)
		require.Error(t, err)
	}
	assert.Equal(t, 2, calls)
}

func TestSingleflightCache_ServesStaleWhileSlowRefreshRuns(t *testing.T) {
	c := newSingleflightCache[int](time.Hour, 10*time.Millisecond)
	c.store(1)
	c.backdate(2 * time.Hour)

	release := make(chan struct{})
	fetch := func() (int, error) {
		<-release
		return 2, nil
	}

	v, cached, _, err := c.getOrFetch(fetch)
	require.NoError(t, err)
	assert.Equal(t, 1, v)
	assert.True(t, cached)

	_, ok := c.get()
	assert.True(t, ok, "later callers shouldn't wait on the same fetch")

	close(release)
	assert.Eventually(t, func() bool {
		v, _ := c.lastStored()
		return v == 2
	}, time.Second, time.Millisecond)
}
