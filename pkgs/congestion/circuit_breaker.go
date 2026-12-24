package congestion

import (
	"math/rand/v2"
	"sync"
	"time"
)

// MinJitterFraction: Retry-After is jittered to a random fraction in [MinJitterFraction, 1.0] of the true remaining
// hold-down, so that callers shed at different points during one hold-down don't all come back at the same instant.
const MinJitterFraction = 0.5

// CircuitBreaker counts events in consecutive windows of windowSize. Once the count within a window exceeds
// threshold, it breaks for holdDown: callers are to shed load until it ends. A port of wsgw-jakarta's CircuitBreaker.
//
// The windows are fixed, not sliding: the count restarts from zero when a window ends, so a burst that straddles two
// windows is counted as two smaller ones.
type CircuitBreaker struct {
	windowSize time.Duration
	threshold  int
	holdDown   time.Duration
	now        func() time.Time
	jitter     func() float64 // in [0, 1)

	mux           sync.Mutex
	countingSince time.Time
	count         int
	breakingSince time.Time
}

// NewCircuitBreaker returns a breaker that isn't breaking.
func NewCircuitBreaker(windowSize time.Duration, threshold int, holdDown time.Duration) *CircuitBreaker {
	return &CircuitBreaker{
		windowSize: windowSize,
		threshold:  threshold,
		holdDown:   holdDown,
		now:        time.Now,
		jitter:     rand.Float64,
	}
}

// Increment counts one event. It returns the hold-down remaining, and true, if the breaker is breaking, either from
// before or because of this event.
func (cb *CircuitBreaker) Increment() (time.Duration, bool) {
	cb.mux.Lock()
	defer cb.mux.Unlock()

	now := cb.now()
	if cb.countingSince.IsZero() || now.Sub(cb.countingSince) > cb.windowSize {
		cb.countingSince = now
		cb.count = 0
	}

	if remaining, breaking := cb.remainingLocked(now); breaking {
		return remaining, true
	}

	cb.count++
	if cb.count > cb.threshold {
		cb.breakingSince = now
		return cb.holdDown, true
	}
	return 0, false
}

// Remaining returns the hold-down remaining, and true, if the breaker is breaking.
func (cb *CircuitBreaker) Remaining() (time.Duration, bool) {
	cb.mux.Lock()
	defer cb.mux.Unlock()
	return cb.remainingLocked(cb.now())
}

// JitteredRemaining is the value to send as Retry-After: Remaining, scaled down by a random fraction in
// [MinJitterFraction, 1.0].
func (cb *CircuitBreaker) JitteredRemaining() (time.Duration, bool) {
	cb.mux.Lock()
	defer cb.mux.Unlock()
	exact, breaking := cb.remainingLocked(cb.now())
	if !breaking {
		return 0, false
	}
	fraction := MinJitterFraction + cb.jitter()*(1-MinJitterFraction)
	return time.Duration(float64(exact) * fraction), true
}

func (cb *CircuitBreaker) remainingLocked(now time.Time) (time.Duration, bool) {
	if cb.breakingSince.IsZero() {
		return 0, false
	}
	elapsed := now.Sub(cb.breakingSince)
	if elapsed >= cb.holdDown {
		cb.breakingSince = time.Time{}
		cb.count = 0
		return 0, false
	}
	return cb.holdDown - elapsed, true
}
