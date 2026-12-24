package congestion

import (
	"math"
	"sort"
	"sync"
	"time"
)

const (
	// latencyBucketGrowth: each bucket of the estimate is this much wider than the one before, so a quantile read back
	// is at most 2% above the true one.
	latencyBucketGrowth = 1.02
	// latencyBucketBase is the upper bound of bucket 0. Shorter latencies count in it.
	latencyBucketBase = time.Microsecond
)

// LatencyEstimate keeps recent latencies, for a quantile to be read back: the samples of the last slotCount slots of
// slotLength, as a histogram per slot. A slot is cleared when its turn comes round again, so the window the quantile
// covers slides, and it empties when the samples stop. That is how Micrometer's percentiles work, which wsgw-jakarta
// reads its estimate from (by default: 2 minutes, in 3 slots).
//
// Kept apart from the exported histogram, whose buckets are too coarse to read a quantile back from, and whose values
// can't be read back at all.
type LatencyEstimate struct {
	slotLength time.Duration
	now        func() time.Time

	mux   sync.Mutex
	slots []latencySlot
}

type latencySlot struct {
	epoch  int64 // which slotLength-long period since the Unix epoch the counts are from
	counts map[int]int64
	total  int64
}

// NewLatencyEstimate returns an empty estimate over window, divided into slotCount slots.
func NewLatencyEstimate(window time.Duration, slotCount int) *LatencyEstimate {
	return &LatencyEstimate{
		slotLength: window / time.Duration(slotCount),
		now:        time.Now,
		slots:      make([]latencySlot, slotCount),
	}
}

// Record adds a latency to the current slot.
func (e *LatencyEstimate) Record(latency time.Duration) {
	e.mux.Lock()
	defer e.mux.Unlock()
	epoch := e.now().UnixNano() / int64(e.slotLength)
	slot := &e.slots[epoch%int64(len(e.slots))]
	if slot.epoch != epoch || slot.counts == nil {
		*slot = latencySlot{epoch: epoch, counts: map[int]int64{}}
	}
	slot.counts[latencyBucket(latency)]++
	slot.total++
}

// Quantile returns the q quantile of the recent latencies, or 0 if there are none. The value is the upper bound of the
// bucket the quantile is in.
func (e *LatencyEstimate) Quantile(q float64) time.Duration {
	e.mux.Lock()
	defer e.mux.Unlock()
	current := e.now().UnixNano() / int64(e.slotLength)
	merged := map[int]int64{}
	var total int64
	for _, slot := range e.slots {
		if slot.counts == nil || current-slot.epoch >= int64(len(e.slots)) {
			continue
		}
		for bucket, count := range slot.counts {
			merged[bucket] += count
		}
		total += slot.total
	}
	if total == 0 {
		return 0
	}

	buckets := make([]int, 0, len(merged))
	for bucket := range merged {
		buckets = append(buckets, bucket)
	}
	sort.Ints(buckets)
	rank := int64(math.Ceil(q * float64(total)))
	var cumulative int64
	for _, bucket := range buckets {
		cumulative += merged[bucket]
		if cumulative >= rank {
			return latencyBucketUpperBound(bucket)
		}
	}
	return latencyBucketUpperBound(buckets[len(buckets)-1])
}

func latencyBucket(latency time.Duration) int {
	if latency <= latencyBucketBase {
		return 0
	}
	return int(math.Ceil(math.Log(float64(latency)/float64(latencyBucketBase)) / math.Log(latencyBucketGrowth)))
}

func latencyBucketUpperBound(bucket int) time.Duration {
	return time.Duration(float64(latencyBucketBase) * math.Pow(latencyBucketGrowth, float64(bucket)))
}
