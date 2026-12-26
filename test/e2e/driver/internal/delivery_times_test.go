package internal

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestDeliveryTimes(t *testing.T) {
	start := time.Now()
	at := func(ms int) time.Time { return start.Add(time.Duration(ms) * time.Millisecond) }

	t.Run("nothing delivered", func(t *testing.T) {
		_, delivered := (&deliveryTimes{}).summarize()
		assert.False(t, delivered)
	})

	t.Run("one delivery", func(t *testing.T) {
		times := deliveryTimes{}
		times.add(at(5))
		summary, delivered := times.summarize()
		assert.True(t, delivered)
		assert.Equal(t, deliverySummary{first: at(5), last: at(5)}, summary)
	})

	t.Run("out of order, with gaps below, at and above the threshold", func(t *testing.T) {
		times := deliveryTimes{}
		for _, ms := range []int{50, 0, 9, 19} { // gaps: 9, 10 and 31 ms
			times.add(at(ms))
		}
		summary, delivered := times.summarize()
		assert.True(t, delivered)
		assert.Equal(t, deliverySummary{first: at(0), last: at(50), stalled: 41 * time.Millisecond}, summary)
	})
}
