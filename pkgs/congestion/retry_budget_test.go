package congestion

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newTestBudget(share float64) (budget *RetryBudget, advance func(time.Duration)) {
	now := time.Unix(0, 0)
	budget = NewRetryBudget(share, 30*time.Second)
	budget.now = func() time.Time { return now }
	return budget, func(d time.Duration) { now = now.Add(d) }
}

func recordAttempts(budget *RetryBudget, n int) {
	for range n {
		budget.RecordAttempt()
	}
}

func TestRetryBudgetAllowsTheFirstRetryOfAWindow(t *testing.T) {
	budget, _ := newTestBudget(0)
	recordAttempts(budget, 1)
	require.True(t, budget.TryReserveRetry())
	require.False(t, budget.TryReserveRetry())
}

func TestRetryBudgetLimitsTheShareOfRetries(t *testing.T) {
	budget, _ := newTestBudget(0.5)
	recordAttempts(budget, 2)
	require.True(t, budget.TryReserveRetry())
	require.False(t, budget.TryReserveRetry(), "2 retries out of 3 attempts")
	require.False(t, budget.TryReserveRetry(), "a refusal changes nothing")

	recordAttempts(budget, 1)
	require.True(t, budget.TryReserveRetry(), "2 retries out of 4 attempts")
}

func TestRetryBudgetRestartsWithTheWindow(t *testing.T) {
	budget, advance := newTestBudget(0.5)
	recordAttempts(budget, 4)
	require.True(t, budget.TryReserveRetry())
	require.True(t, budget.TryReserveRetry())
	require.False(t, budget.TryReserveRetry())

	advance(30 * time.Second)
	require.False(t, budget.TryReserveRetry(), "the window hasn't ended yet")

	advance(time.Nanosecond)
	require.True(t, budget.TryReserveRetry(), "the first retry of the new window")
	require.False(t, budget.TryReserveRetry(), "the attempts of the previous window don't count")
	recordAttempts(budget, 4)
	require.True(t, budget.TryReserveRetry())
	require.False(t, budget.TryReserveRetry())
}
