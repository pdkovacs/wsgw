package wsgw

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newTestEstimate(clock *fakeClock) *latencyEstimate {
	estimate := newLatencyEstimate(2*time.Minute, 3)
	estimate.now = clock.now
	return estimate
}

func TestEstimateIsEmptyWithoutSamples(t *testing.T) {
	require.Zero(t, newTestEstimate(newFakeClock()).quantile(0.9))
}

func TestEstimateReadsAQuantileBack(t *testing.T) {
	estimate := newTestEstimate(newFakeClock())
	for i := 1; i <= 100; i++ {
		estimate.record(time.Duration(i) * time.Millisecond)
	}

	q90 := estimate.quantile(0.9)
	require.GreaterOrEqual(t, q90, 90*time.Millisecond)
	require.LessOrEqual(t, q90, time.Duration(float64(90*time.Millisecond)*latencyBucketGrowth))
}

func TestEstimateCoversTheWholeRange(t *testing.T) {
	estimate := newTestEstimate(newFakeClock())
	for _, latency := range []time.Duration{0, time.Microsecond, 3 * time.Second, time.Hour} {
		estimate.record(latency)
		q := estimate.quantile(1)
		require.GreaterOrEqual(t, q, latency)
		require.LessOrEqual(t, q, max(latencyBucketBase, time.Duration(float64(latency)*latencyBucketGrowth)))
		estimate = newTestEstimate(newFakeClock())
	}
}

// The samples stay as long as their slot is within the window, and are gone once it slid past them.
func TestEstimateSlides(t *testing.T) {
	clock := newFakeClock()
	estimate := newTestEstimate(clock)
	estimate.record(5 * time.Second)

	clock.advance(80 * time.Second)
	estimate.record(time.Millisecond)
	require.Greater(t, estimate.quantile(1), time.Second, "the first sample is still in the window")

	clock.advance(40 * time.Second)
	require.Less(t, estimate.quantile(1), time.Second, "the first sample's slot has slid out")

	clock.advance(2 * time.Minute)
	require.Zero(t, estimate.quantile(1), "all slots have slid out")
}
