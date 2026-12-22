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
