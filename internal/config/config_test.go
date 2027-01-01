package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseDuration(t *testing.T) {
	for text, expected := range map[string]time.Duration{
		"PT10S":     10 * time.Second,
		"pt10s":     10 * time.Second,
		"PT0.5S":    500 * time.Millisecond,
		"PT1M30S":   90 * time.Second,
		"PT2H":      2 * time.Hour,
		"P1D":       24 * time.Hour,
		"P1DT1S":    24*time.Hour + time.Second,
		"-PT1S":     -time.Second,
		"10s":       10 * time.Second,
		"1m30s":     90 * time.Second,
		"500ms":     500 * time.Millisecond,
		" PT10S ":   10 * time.Second,
		"PT0,25S":   250 * time.Millisecond,
		"PT1H2M3S":  time.Hour + 2*time.Minute + 3*time.Second,
		"PT-10S":    -10 * time.Second,
		"PT10.000S": 10 * time.Second,
	} {
		actual, err := ParseDuration(text)
		require.NoError(t, err, text)
		require.Equal(t, expected, actual, text)
	}

	for _, text := range []string{"", "P", "PT", "P1DT", "10", "PT10", "ten seconds"} {
		_, err := ParseDuration(text)
		require.Error(t, err, text)
	}
}

func TestRelaySettings(t *testing.T) {
	require.Equal(t, DefaultRelaySettings, GetConfig(nil).Relay)

	t.Setenv("WSGW_APPWARD_DISPATCHER_QUEUE_SIZE", "20")
	t.Setenv("WSGW_RELAY_ENQUEUE_TIMEOUT", "PT1S")
	t.Setenv("WSGW_RELAY_RESPONSE_TIMEOUT", "PT2S")
	t.Setenv("WSGW_MAX_RELAY_RETRIES", "0")
	t.Setenv("WSGW_RELAY_RETRY_INTERVAL", "PT0.1S")
	t.Setenv("WSGW_RELAY_RETRY_BUDGET", "0.25")
	t.Setenv("WSGW_RELAY_RETRY_BUDGET_WINDOW", "PT1M")
	require.Equal(t, RelaySettings{
		AppwardDispatcherQueueSize: 20,
		RelayEnqueueTimeout:        time.Second,
		RelayResponseTimeout:       2 * time.Second,
		MaxRelayRetries:            0,
		RelayRetryInterval:         100 * time.Millisecond,
		RelayRetryBudget:           0.25,
		RelayRetryBudgetWindow:     time.Minute,
	}, GetConfig(nil).Relay)

	t.Setenv("WSGW_RELAY_RETRY_BUDGET", "10")
	require.Panics(t, func() { GetConfig(nil) })
}

func TestClusterSettings(t *testing.T) {
	require.Equal(t, DefaultClusterSettings, GetConfig(nil).Cluster)

	t.Setenv("WSGW_HEARTBEAT_INTERVAL", "PT1S")
	t.Setenv("WSGW_HEARTBEAT_TTL", "PT4S")
	require.Equal(t, ClusterSettings{
		HeartbeatInterval: time.Second,
		HeartbeatTTL:      4 * time.Second,
	}, GetConfig(nil).Cluster)

	t.Setenv("WSGW_HEARTBEAT_TTL", "PT1S")
	require.Panics(t, func() { GetConfig(nil) }, "the heartbeat would expire before it is renewed")
}

func TestShutdownTimeout(t *testing.T) {
	require.Equal(t, 20*time.Second, GetConfig(nil).ShutdownTimeout)

	t.Setenv("WSGW_SHUTDOWN_TIMEOUT", "PT5S")
	require.Equal(t, 5*time.Second, GetConfig(nil).ShutdownTimeout)

	t.Setenv("WSGW_SHUTDOWN_TIMEOUT", "0s")
	require.Panics(t, func() { GetConfig(nil) })
}
