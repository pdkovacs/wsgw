package congestion

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newTestEstimate(clock *fakeClock) *LatencyEstimate {
	estimate := NewLatencyEstimate(2*time.Minute, 3)
	estimate.now = clock.now
	return estimate
}

func TestEstimateIsEmptyWithoutSamples(t *testing.T) {
	require.Zero(t, newTestEstimate(newFakeClock()).Quantile(0.9))
}

func TestEstimateReadsAQuantileBack(t *testing.T) {
	estimate := newTestEstimate(newFakeClock())
	for i := 1; i <= 100; i++ {
		estimate.Record(time.Duration(i) * time.Millisecond)
	}

	q90 := estimate.Quantile(0.9)
	require.GreaterOrEqual(t, q90, 90*time.Millisecond)
	require.LessOrEqual(t, q90, time.Duration(float64(90*time.Millisecond)*latencyBucketGrowth))
}

func TestEstimateCoversTheWholeRange(t *testing.T) {
	estimate := newTestEstimate(newFakeClock())
	for _, latency := range []time.Duration{0, time.Microsecond, 3 * time.Second, time.Hour} {
		estimate.Record(latency)
		q := estimate.Quantile(1)
		require.GreaterOrEqual(t, q, latency)
		require.LessOrEqual(t, q, max(latencyBucketBase, time.Duration(float64(latency)*latencyBucketGrowth)))
		estimate = newTestEstimate(newFakeClock())
	}
}

// The samples stay as long as their slot is within the window, and are gone once it slid past them.
func TestEstimateSlides(t *testing.T) {
	clock := newFakeClock()
	estimate := newTestEstimate(clock)
	estimate.Record(5 * time.Second)

	clock.advance(80 * time.Second)
	estimate.Record(time.Millisecond)
	require.Greater(t, estimate.Quantile(1), time.Second, "the first sample is still in the window")

	clock.advance(40 * time.Second)
	require.Less(t, estimate.Quantile(1), time.Second, "the first sample's slot has slid out")

	clock.advance(2 * time.Minute)
	require.Zero(t, estimate.Quantile(1), "all slots have slid out")
}
