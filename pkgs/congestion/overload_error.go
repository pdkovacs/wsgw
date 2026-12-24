// Package congestion has the congestion-control tools: to shed load, and to limit retries, when a peer is overloaded.
package congestion

import "time"

type OverloadError struct {
	RetryAfter time.Duration
	Reason     string
}

func (oe OverloadError) String() string {
	return oe.Reason
}

func (oe OverloadError) Error() string {
	return oe.Reason
}
