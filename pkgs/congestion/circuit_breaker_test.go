package congestion

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time            { return c.t }
func (c *fakeClock) advance(d time.Duration)   { c.t = c.t.Add(d) }
func newFakeClock() *fakeClock                 { return &fakeClock{t: time.Unix(1_000_000, 0)} }
func fixedJitter(value float64) func() float64 { return func() float64 { return value } }

func newTestBreaker(clock *fakeClock) *CircuitBreaker {
	cb := NewCircuitBreaker(30*time.Second, 3, 20*time.Second)
	cb.now = clock.now
	cb.jitter = fixedJitter(1)
	return cb
}

func TestBreakerBreaksAboveTheThreshold(t *testing.T) {
	clock := newFakeClock()
	cb := newTestBreaker(clock)

	for range 3 {
		_, breaking := cb.Increment()
		require.False(t, breaking)
	}
	_, breaking := cb.Remaining()
	require.False(t, breaking, "at the threshold")

	remaining, breaking := cb.Increment()
	require.True(t, breaking, "above the threshold")
	require.Equal(t, 20*time.Second, remaining)

	clock.advance(5 * time.Second)
	remaining, breaking = cb.Remaining()
	require.True(t, breaking)
	require.Equal(t, 15*time.Second, remaining)
}

func TestBreakerRecoversAfterTheHoldDown(t *testing.T) {
	clock := newFakeClock()
	cb := newTestBreaker(clock)
	for range 4 {
		cb.Increment()
	}

	clock.advance(20 * time.Second)
	_, breaking := cb.Remaining()
	require.False(t, breaking)

	// The count starts again from zero.
	for range 3 {
		_, breaking := cb.Increment()
		require.False(t, breaking)
	}
}

func TestBreakerCountsInFixedWindows(t *testing.T) {
	clock := newFakeClock()
	cb := newTestBreaker(clock)
	for range 3 {
		cb.Increment()
	}

	clock.advance(31 * time.Second)
	for range 3 {
		_, breaking := cb.Increment()
		require.False(t, breaking, "the count restarted with the new window")
	}
}

func TestBreakerJittersRetryAfter(t *testing.T) {
	clock := newFakeClock()
	cb := newTestBreaker(clock)
	for range 4 {
		cb.Increment()
	}

	cb.jitter = fixedJitter(0)
	remaining, _ := cb.JitteredRemaining()
	require.Equal(t, 10*time.Second, remaining, "the lowest fraction")

	cb.jitter = fixedJitter(0.5)
	remaining, _ = cb.JitteredRemaining()
	require.Equal(t, 15*time.Second, remaining)

	cb.jitter = fixedJitter(1)
	remaining, _ = cb.JitteredRemaining()
	require.Equal(t, 20*time.Second, remaining)
}
