package logging

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
)

// backgroundQueueSize is how many lines can wait to be written. When there are as many, logging waits: no line is dropped.
const backgroundQueueSize = 8192

// backgroundBufferSize is how much is written at once, at most, unless a single line is longer.
const backgroundBufferSize = 64 * 1024

// stdout is where the ordinary log lines go, those of Get and gin: directly, unless WriteInBackground was called.
//
// Lines that must be written before the program goes on, as in audit logging, need a logger of their own, on os.Stdout
// instead of this. Both can be used side by side: the background writer writes whole lines only, so a direct line can't end
// up inside another one. It can overtake those still queued, though.
var stdout io.Writer = os.Stdout

// WriteInBackground makes one goroutine write the ordinary log lines, gin's included, so that requests don't wait for each
// other at stdout. Call it once, before Get and before creating a gin engine.
//
// LOG_IN_BACKGROUND=off switches it off: every line is then written directly, and stop does nothing. Any value but on, off
// or none ends the process.
//
// The caller has to call stop as its last step: it writes out the lines still queued. Lines logged after that are written
// directly. A crash, os.Exit or a signal that isn't handled loses the queued lines. A fatal or panic line is written before
// the call that logs it returns, and so are the lines before it.
func WriteInBackground() (stop func()) {
	wanted, err := parseInBackground(os.Getenv("LOG_IN_BACKGROUND"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if !wanted {
		return func() {}
	}
	w := newBackgroundWriter(os.Stdout, backgroundQueueSize)
	stdout = w
	gin.DefaultWriter = w
	return w.stop
}

func parseInBackground(value string) (bool, error) {
	switch value {
	case "", "on":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, fmt.Errorf("LOG_IN_BACKGROUND has to be on or off, not %q", value)
	}
}

type queuedLine struct {
	text []byte
	// written is closed when the line is written. Nil if nobody waits for that.
	written chan struct{}
}

// backgroundWriter writes the lines it gets to out, in the same order, from a goroutine of its own.
type backgroundWriter struct {
	out     io.Writer
	queue   chan queuedLine
	drained chan struct{}

	// mux is held for reading while a line is put in the queue, so that stop doesn't close the queue in the meantime.
	mux     sync.RWMutex
	stopped bool
}

var _ zerolog.LevelWriter = (*backgroundWriter)(nil)

func newBackgroundWriter(out io.Writer, queueSize int) *backgroundWriter {
	w := &backgroundWriter{
		out:     out,
		queue:   make(chan queuedLine, queueSize),
		drained: make(chan struct{}),
	}
	go w.run()
	return w
}

// run writes the queued lines until stop is called and the queue is empty. Under load, it writes many at once, but only
// whole lines: see stdout.
func (w *backgroundWriter) run() {
	defer close(w.drained)
	buffered := bufio.NewWriterSize(w.out, backgroundBufferSize)
	for line := range w.queue {
		var err error
		if len(line.text) > buffered.Available() {
			// Otherwise bufio would fill the buffer up with the start of the line, and write that.
			err = buffered.Flush()
		}
		if err == nil {
			_, err = buffered.Write(line.text)
		}
		if err == nil && (len(w.queue) == 0 || line.written != nil) {
			err = buffered.Flush()
		}
		if err != nil {
			// A bufio.Writer fails for good after an error. Writing directly would have lost this output only.
			buffered.Reset(w.out)
		}
		if line.written != nil {
			close(line.written)
		}
	}
}

func (w *backgroundWriter) Write(p []byte) (int, error) {
	return w.write(p, nil)
}

// WriteLevel is what zerolog calls. The process may end right after a fatal or a panic line, so it waits for those.
func (w *backgroundWriter) WriteLevel(level zerolog.Level, p []byte) (int, error) {
	if level != zerolog.FatalLevel && level != zerolog.PanicLevel {
		return w.write(p, nil)
	}
	written := make(chan struct{})
	n, err := w.write(p, written)
	<-written
	return n, err
}

func (w *backgroundWriter) write(p []byte, written chan struct{}) (int, error) {
	w.mux.RLock()
	defer w.mux.RUnlock()
	if w.stopped {
		<-w.drained
		if written != nil {
			defer close(written)
		}
		return w.out.Write(p)
	}
	// A copy: the caller uses its buffer again
	w.queue <- queuedLine{text: slices.Clone(p), written: written}
	return len(p), nil
}

// stop returns when the queued lines are written.
func (w *backgroundWriter) stop() {
	w.mux.Lock()
	if !w.stopped {
		w.stopped = true
		close(w.queue)
	}
	w.mux.Unlock()
	<-w.drained
}
