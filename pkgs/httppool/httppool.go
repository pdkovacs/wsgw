// Package httppool builds HTTP/1.1 clients with a pool of idle connections sized for one busy host, and metrics that
// show whether the pool is large enough.
package httppool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// IdleConnTimeout is how long an unused connection is kept. It is shorter than the 90 s after which wsgw and the e2e
// app close idle connections on their side, so that a client doesn't pick a connection that the server is closing.
const IdleConnTimeout = 60 * time.Second

type Options struct {
	// MaxIdleConns is the number of idle connections kept to the host: at least 1.
	MaxIdleConns int
	// Timeout for the whole request, as in http.Client: none if 0.
	Timeout time.Duration
	// MetricPrefix comes before the metrics' names, as in "wsgw.app".
	MetricPrefix string
	// MeterProvider for the metrics. The global one if nil.
	MeterProvider metric.MeterProvider
	// OtelScope is the name of the meter.
	OtelScope string
}

// NewClient returns a client whose pool keeps up to MaxIdleConns idle connections.
//
// Metrics, after MetricPrefix:
//   - connections.opened: connections opened.
//   - connections.open: connections open now, in use or idle.
//   - requests: requests sent, by "reused" (whether the connection came from the pool) and "outcome" ("ok" or
//     "error"). A connection that another request dialed, but didn't need, goes to the pool before its first request:
//     connections.opened, not reused="false", counts the requests that needed a new connection.
//   - peak_in_flight_requests: the most requests in progress at once since the last export. A request is in progress
//     until its connection goes back to the pool: when the response arrives if it has no body, as a 204 does, and
//     otherwise when the body is closed.
func NewClient(opts Options) (*http.Client, error) {
	if opts.MaxIdleConns < 1 {
		return nil, fmt.Errorf("the number of idle connections to keep must be at least 1, not %d", opts.MaxIdleConns)
	}

	m, err := newMetrics(opts)
	if err != nil {
		return nil, err
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	// MaxIdleConns limits all hosts together, and is 100 by default; MaxIdleConnsPerHost is 2 by default.
	transport.MaxIdleConns = opts.MaxIdleConns
	transport.MaxIdleConnsPerHost = opts.MaxIdleConns
	transport.IdleConnTimeout = IdleConnTimeout

	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, dialErr := dial(ctx, network, addr)
		if dialErr != nil {
			return nil, dialErr
		}
		m.connOpened(ctx)
		return &countedConn{Conn: conn, onClose: func() { m.connClosed(context.Background()) }}, nil
	}

	return &http.Client{
		Transport: &instrumentedTransport{base: transport, metrics: m},
		Timeout:   opts.Timeout,
	}, nil
}

type metrics struct {
	opened   metric.Int64Counter
	open     metric.Int64UpDownCounter
	requests metric.Int64Counter

	inFlight atomic.Int64
	peak     atomic.Int64
}

func newMetrics(opts Options) (*metrics, error) {
	provider := opts.MeterProvider
	if provider == nil {
		provider = otel.GetMeterProvider()
	}
	meter := provider.Meter(opts.OtelScope)
	name := func(suffix string) string { return opts.MetricPrefix + "." + suffix }

	m := &metrics{}
	var errs [4]error
	m.opened, errs[0] = meter.Int64Counter(name("connections.opened"),
		metric.WithDescription("HTTP connections opened"), metric.WithUnit("{connection}"))
	m.open, errs[1] = meter.Int64UpDownCounter(name("connections.open"),
		metric.WithDescription("HTTP connections open, in use or idle"), metric.WithUnit("{connection}"))
	m.requests, errs[2] = meter.Int64Counter(name("requests"),
		metric.WithDescription("HTTP requests sent, by whether their connection came from the pool, and by outcome"),
		metric.WithUnit("{request}"))
	_, errs[3] = meter.Int64ObservableGauge(name("peak_in_flight_requests"),
		metric.WithDescription("The most HTTP requests in progress at once since the last export"),
		metric.WithUnit("{request}"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			// Start the next period from the requests still in progress.
			o.Observe(m.peak.Swap(m.inFlight.Load()))
			return nil
		}))
	if err := errors.Join(errs[:]...); err != nil {
		return nil, fmt.Errorf("failed to create the HTTP pool's metrics: %w", err)
	}
	return m, nil
}

func (m *metrics) connOpened(ctx context.Context) {
	m.opened.Add(ctx, 1)
	m.open.Add(ctx, 1)
}

func (m *metrics) connClosed(ctx context.Context) {
	m.open.Add(ctx, -1)
}

func (m *metrics) requestStarted() {
	n := m.inFlight.Add(1)
	for {
		peak := m.peak.Load()
		if n <= peak || m.peak.CompareAndSwap(peak, n) {
			return
		}
	}
}

func (m *metrics) requestEnded() {
	m.inFlight.Add(-1)
}

type countedConn struct {
	net.Conn
	closeOnce sync.Once
	onClose   func()
}

func (c *countedConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(c.onClose)
	return err
}

type instrumentedTransport struct {
	base    http.RoundTripper
	metrics *metrics
}

func (t *instrumentedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.metrics.requestStarted()

	// GotConn can run more than once, if the transport retries the request on another connection: the last one counts.
	var reused atomic.Bool
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused.Store(info.Reused) },
	}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))

	response, err := t.base.RoundTrip(req)

	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	t.metrics.requests.Add(req.Context(), 1, metric.WithAttributes(
		attribute.Bool("reused", reused.Load()),
		attribute.String("outcome", outcome),
	))

	// With no body to read, the connection is back in the pool as soon as the response arrives, whether or not the
	// caller ever closes it, so the request ends here rather than when the body is closed.
	if err != nil || response.Body == http.NoBody {
		t.metrics.requestEnded()
		return response, err
	}
	response.Body = &bodyCloser{ReadCloser: response.Body, onClose: t.metrics.requestEnded}
	return response, nil
}

// CloseIdleConnections makes http.Client.CloseIdleConnections reach the pool.
func (t *instrumentedTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// bodyCloser ends the request once the body is closed, when the connection goes back to the pool.
type bodyCloser struct {
	io.ReadCloser
	closeOnce sync.Once
	onClose   func()
}

func (b *bodyCloser) Close() error {
	err := b.ReadCloser.Close()
	b.closeOnce.Do(b.onClose)
	return err
}
