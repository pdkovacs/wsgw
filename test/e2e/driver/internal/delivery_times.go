package internal

import (
	"slices"
	"sync"
	"time"
)

// Two deliveries at least this far apart count as the run standing still in between.
const stallThreshold = 10 * time.Millisecond

// deliveryTimes collects when a run's messages arrived at the clients. Metrics are exported only every few seconds, which is
// longer than most runs take, so the driver has to work out itself how long the deliveries took.
type deliveryTimes struct {
	lock  sync.Mutex
	times []time.Time
}

func (d *deliveryTimes) add(receivedAt time.Time) {
	d.lock.Lock()
	defer d.lock.Unlock()
	d.times = append(d.times, receivedAt)
}

type deliverySummary struct {
	first   time.Time
	last    time.Time
	stalled time.Duration // all the gaps of stallThreshold or more
}

// summarize returns false if nothing has been delivered.
func (d *deliveryTimes) summarize() (deliverySummary, bool) {
	d.lock.Lock()
	defer d.lock.Unlock()

	if len(d.times) == 0 {
		return deliverySummary{}, false
	}

	// The clients run concurrently, so they don't add their times in order
	slices.SortFunc(d.times, time.Time.Compare)
	summary := deliverySummary{first: d.times[0], last: d.times[len(d.times)-1]}
	for i, t := range d.times[1:] {
		if gap := t.Sub(d.times[i]); gap >= stallThreshold {
			summary.stalled += gap
		}
	}
	return summary, true
}
