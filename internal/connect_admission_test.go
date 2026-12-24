package wsgw

import (
	"context"
	"testing"
	"time"
	"wsgw/internal/appclient"
	"wsgw/internal/config"

	"github.com/stretchr/testify/require"
)

// With recent connect latencies, the in-flight bound's Retry-After is their 0.9 quantile, jittered, and at least 1 s.
func TestAdmissionRetryAfterFollowsTheLatency(t *testing.T) {
	admission := newConnectAdmission(config.DefaultConnectSettings)
	admission.jitter = func() float64 { return 1 }
	for range 100 {
		admission.latency.Record(4 * time.Second)
	}
	require.Equal(t, "4", admission.admissionRetryAfter())

	admission.jitter = func() float64 { return 0 }
	require.Equal(t, "2", admission.admissionRetryAfter())

	fast := newConnectAdmission(config.DefaultConnectSettings)
	fast.latency.Record(time.Millisecond)
	require.Equal(t, "1", fast.admissionRetryAfter())
}

// A connect that timed out took the whole wait: that counts as a latency, too.
func TestTimedOutConnectIsALatencySample(t *testing.T) {
	admission := newConnectAdmission(config.DefaultConnectSettings)
	require.Zero(t, admission.latency.Quantile(1))
	admission.timedOut(context.Background(), 4*time.Second, appclient.PhaseResponse)
	require.GreaterOrEqual(t, admission.latency.Quantile(1), 4*time.Second)
}
