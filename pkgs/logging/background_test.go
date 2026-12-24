package logging

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// output collects what is written. While it is held, writing waits, as with a stdout that nobody reads.
type output struct {
	mux     sync.Mutex
	written bytes.Buffer
	held    chan struct{}
}

func (o *output) Write(p []byte) (int, error) {
	if o.held != nil {
		<-o.held
	}
	o.mux.Lock()
	defer o.mux.Unlock()
	return o.written.Write(p)
}

func (o *output) lines() []string {
	o.mux.Lock()
	defer o.mux.Unlock()
	return strings.Split(strings.TrimSuffix(o.written.String(), "\n"), "\n")
}

func TestABurstLargerThanTheQueueIsWrittenInFull(t *testing.T) {
	const goroutines, linesEach = 500, 100
	out := &output{}
	w := newBackgroundWriter(out, 64)
	logger := zerolog.New(w)

	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Go(func() {
			for i := range linesEach {
				logger.Debug().Int("goroutine", g).Int("line", i).Send()
			}
		})
	}
	wg.Wait()
	w.stop()

	next := map[int]int{}
	for _, line := range out.lines() {
		var g, i int
		_, err := fmt.Sscanf(line, `{"level":"debug","goroutine":%d,"line":%d}`, &g, &i)
		require.NoError(t, err, line)
		require.Equal(t, next[g], i, "a goroutine's lines stay in order")
		next[g]++
	}
	require.Len(t, next, goroutines)
	for g, count := range next {
		require.Equal(t, linesEach, count, "goroutine %d", g)
	}
}

func TestLoggingDoesNotWaitForTheOutputUntilTheQueueIsFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := &output{held: make(chan struct{})}
		w := newBackgroundWriter(out, 2)
		// The writing goroutine takes the first line, and is then stuck with it.
		_, _ = w.Write([]byte("1\n"))
		synctest.Wait()
		_, _ = w.Write([]byte("2\n"))
		_, _ = w.Write([]byte("3\n"))

		fourthQueued := false
		go func() {
			_, _ = w.Write([]byte("4\n"))
			fourthQueued = true
		}()
		synctest.Wait()
		assert.False(t, fourthQueued, "the queue is full")

		close(out.held)
		synctest.Wait()
		assert.True(t, fourthQueued)
		w.stop()
		assert.Equal(t, []string{"1", "2", "3", "4"}, out.lines())
	})
}

func TestFatalAndPanicLinesAreWrittenWhenTheCallReturns(t *testing.T) {
	for _, level := range []zerolog.Level{zerolog.FatalLevel, zerolog.PanicLevel} {
		out := &output{}
		w := newBackgroundWriter(out, 1000)
		for range 500 {
			_, _ = w.WriteLevel(zerolog.DebugLevel, []byte("before\n"))
		}
		_, _ = w.WriteLevel(level, []byte("the last one\n"))

		lines := out.lines()
		assert.Len(t, lines, 501)
		assert.Equal(t, "the last one", lines[len(lines)-1])
		w.stop()
	}
}

func TestLinesLoggedAfterStopAreWrittenDirectly(t *testing.T) {
	out := &output{}
	w := newBackgroundWriter(out, 10)
	_, _ = w.Write([]byte("queued\n"))
	w.stop()
	w.stop() // does nothing

	_, _ = w.Write([]byte("late\n"))
	_, _ = w.WriteLevel(zerolog.FatalLevel, []byte("late and fatal\n"))
	assert.Equal(t, []string{"queued", "late", "late and fatal"}, out.lines())
}

// chunks collects what each call writes.
type chunks struct {
	output
	each []string
}

func (c *chunks) Write(p []byte) (int, error) {
	n, err := c.output.Write(p)
	c.each = append(c.each, string(p))
	return n, err
}

// Otherwise a line written to stdout directly, by a logger for audit lines for example, could end up inside another one.
func TestOnlyWholeLinesAreWritten(t *testing.T) {
	out := &chunks{output: output{held: make(chan struct{})}}
	w := newBackgroundWriter(out, 1000)
	var want []string
	log := func(length int) {
		line := strings.Repeat("x", length)
		want = append(want, line)
		_, _ = w.Write([]byte(line + "\n"))
	}
	for i := range 500 {
		log(900 + i)
	}
	log(2 * backgroundBufferSize)
	log(10)
	close(out.held)
	w.stop()

	assert.Greater(t, len(out.each), 5, "more than the buffer holds")
	assert.Less(t, len(out.each), len(want), "many lines at once")
	for _, chunk := range out.each {
		assert.True(t, strings.HasSuffix(chunk, "\n"), "ends with a whole line")
	}
	assert.Equal(t, want, out.lines())
}

func TestInBackgroundUnlessSwitchedOff(t *testing.T) {
	for value, want := range map[string]bool{"": true, "on": true, "off": false} {
		got, err := parseInBackground(value)
		require.NoError(t, err)
		assert.Equal(t, want, got, "%q", value)
	}
	_, err := parseInBackground("false")
	assert.ErrorContains(t, err, `"false"`)
}

func TestSwitchedOffChangesNothing(t *testing.T) {
	t.Setenv("LOG_IN_BACKGROUND", "off")
	before, ginBefore := stdout, gin.DefaultWriter
	stop := WriteInBackground()
	assert.Equal(t, before, stdout)
	assert.Equal(t, ginBefore, gin.DefaultWriter)
	stop()
}

type failingOnce struct {
	output
	failed bool
}

func (f *failingOnce) Write(p []byte) (int, error) {
	if !f.failed {
		f.failed = true
		return 0, errors.New("no space left on device")
	}
	return f.output.Write(p)
}

func TestLoggingGoesOnAfterAFailedWrite(t *testing.T) {
	out := &failingOnce{}
	w := newBackgroundWriter(out, 10)
	_, _ = w.WriteLevel(zerolog.FatalLevel, []byte("lost\n"))
	_, _ = w.Write([]byte("written\n"))
	w.stop()
	assert.Equal(t, []string{"written"}, out.lines())
}
