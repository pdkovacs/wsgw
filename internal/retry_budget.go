package wsgw

import (
	"math"
	"sync"
	"time"
)

// retryBudget limits the share of the recent relay attempts, first sends and retries alike, that may be retries. One
// budget is shared by all connections. A port of wsgw-jakarta's RetryBudget.
//
// The windows are fixed, not sliding: attempts and retries restart from zero when a window ends. The first retry in
// each window is always allowed.
type retryBudget struct {
	share      float64
	windowSize time.Duration
	now        func() time.Time

	mux         sync.Mutex
	windowStart time.Time
	attempts    int
	retries     int
}

func newRetryBudget(share float64, windowSize time.Duration) *retryBudget {
	return &retryBudget{share: share, windowSize: windowSize, now: time.Now}
}

// recordAttempt counts an attempt. It is to be called before every send, retries included.
func (b *retryBudget) recordAttempt() {
	b.mux.Lock()
	defer b.mux.Unlock()
	b.restartExpiredWindow()
	b.attempts++
}

// tryReserveRetry tells whether the budget allows one more retry, and counts it if so.
func (b *retryBudget) tryReserveRetry() bool {
	b.mux.Lock()
	defer b.mux.Unlock()
	b.restartExpiredWindow()
	// The retry to come is an attempt, too.
	if b.retries > 0 && float64(b.retries+1) > math.Floor(float64(b.attempts+1)*b.share) {
		return false
	}
	b.retries++
	return true
}

func (b *retryBudget) restartExpiredWindow() {
	now := b.now()
	if b.windowStart.IsZero() || now.Sub(b.windowStart) > b.windowSize {
		b.windowStart = now
		b.attempts = 0
		b.retries = 0
	}
}
