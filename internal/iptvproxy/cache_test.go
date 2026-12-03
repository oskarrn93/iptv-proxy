package iptvproxy

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSingleflightCache_BacksOffAfterFailedRefresh(t *testing.T) {
	c := newSingleflightCache[int](time.Hour)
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
	c := newSingleflightCache[int](time.Hour)
	calls := 0
	failing := func() (int, error) { calls++; return 0, errors.New("upstream down") }

	for range 2 {
		_, _, _, err := c.getOrFetch(failing)
		require.Error(t, err)
	}
	assert.Equal(t, 2, calls)
}
