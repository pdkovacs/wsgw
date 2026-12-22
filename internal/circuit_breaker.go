package wsgw

import (
	"math/rand/v2"
	"sync"
	"time"
)

// minJitterFraction: Retry-After is jittered to a random fraction in [minJitterFraction, 1.0] of the true remaining
// hold-down, so that callers shed at different points during one hold-down don't all come back at the same instant.
const minJitterFraction = 0.5

// circuitBreaker counts events in consecutive windows of windowSize. Once the count within a window exceeds
// threshold, it breaks for holdDown: callers are to shed load until it ends. A port of wsgw-jakarta's CircuitBreaker.
//
// The windows are fixed, not sliding: the count restarts from zero when a window ends, so a burst that straddles two
// windows is counted as two smaller ones.
type circuitBreaker struct {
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

func newCircuitBreaker(windowSize time.Duration, threshold int, holdDown time.Duration) *circuitBreaker {
	return &circuitBreaker{
		windowSize: windowSize,
		threshold:  threshold,
		holdDown:   holdDown,
		now:        time.Now,
		jitter:     rand.Float64,
	}
}

// increment counts one event. It returns the hold-down remaining, and true, if the breaker is breaking, either from
// before or because of this event.
func (cb *circuitBreaker) increment() (time.Duration, bool) {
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

// remaining returns the hold-down remaining, and true, if the breaker is breaking.
func (cb *circuitBreaker) remaining() (time.Duration, bool) {
	cb.mux.Lock()
	defer cb.mux.Unlock()
	return cb.remainingLocked(cb.now())
}

// jitteredRemaining is the value to send as Retry-After: remaining, scaled down by a random fraction in
// [minJitterFraction, 1.0].
func (cb *circuitBreaker) jitteredRemaining() (time.Duration, bool) {
	cb.mux.Lock()
	defer cb.mux.Unlock()
	exact, breaking := cb.remainingLocked(cb.now())
	if !breaking {
		return 0, false
	}
	fraction := minJitterFraction + cb.jitter()*(1-minJitterFraction)
	return time.Duration(float64(exact) * fraction), true
}

func (cb *circuitBreaker) remainingLocked(now time.Time) (time.Duration, bool) {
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
