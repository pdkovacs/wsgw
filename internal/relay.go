package wsgw

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
	"wsgw/internal/appclient"
	"wsgw/internal/config"
	"wsgw/internal/contract"
	"wsgw/pkgs/congestion"
	"wsgw/pkgs/monitoring"

	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// The RELAY flow's hops, as in wsgw-jakarta: the client's frames arrive on the inbound one, and go to the app on the
// outbound one.
var (
	relayInboundHop  = []attribute.KeyValue{attribute.String("flow", "relay"), attribute.String("site", "client_to_gw")}
	relayOutboundHop = []attribute.KeyValue{attribute.String("flow", "relay"), attribute.String("site", "gw_to_app")}
)

// withTag returns an option with the hop's attributes and one more.
func withTag(hop []attribute.KeyValue, key string, value string) metric.MeasurementOption {
	return metric.WithAttributeSet(attribute.NewSet(append(hop[:len(hop):len(hop)], attribute.String(key, value))...))
}

// failureReason tells why a relay attempt failed, other than by a timeout. Only the class of the app's status, so that
// the metric's tag stays bounded.
func failureReason(statusCode int) string {
	switch statusCode / 100 {
	case 4:
		return "4xx"
	case 5:
		return "5xx"
	default:
		return "other"
	}
}

// Up to the default enqueue timeout, 40 s, and beyond.
var relayEnqueueWaitBuckets = append(pushDurationBuckets[:len(pushDurationBuckets):len(pushDurationBuckets)], 20, 40, 60)

type relayMetrics struct {
	enqueueWait      metric.Float64Histogram
	enqueueDrops     metric.Int64Counter
	latency          metric.Float64Histogram
	attempts         metric.Int64Counter
	retries          metric.Int64Counter
	retryExhaustions metric.Int64Counter
	budgetDrops      metric.Int64Counter
	failures         metric.Int64Counter
}

// newRelayMetrics creates the metrics of the RELAY flow. wsgw.relay.buffer.connections reads countByFill when the
// metrics are collected.
func newRelayMetrics(countByFill func() map[string]int64) relayMetrics {
	meter := otel.Meter(config.OtelScope)
	_, err := meter.Int64ObservableUpDownCounter("wsgw.relay.buffer.connections",
		metric.WithDescription("Connections, by how full their relay buffer is"),
		metric.WithUnit("{connection}"),
		metric.WithInt64Callback(func(_ context.Context, observer metric.Int64Observer) error {
			for fill, count := range countByFill() {
				observer.Observe(count, withTag(relayInboundHop, "fill", fill))
			}
			return nil
		}))
	if err != nil {
		panic(err)
	}
	enqueueWait, err := meter.Float64Histogram("wsgw.relay.enqueue.wait",
		metric.WithDescription("How long frames wait for space in a full relay buffer, with reading from the client stopped, drops included"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(relayEnqueueWaitBuckets...))
	if err != nil {
		panic(err)
	}
	latency, err := meter.Float64Histogram("wsgw.relay.latency",
		metric.WithDescription("How long the app takes to accept a relay attempt, timeouts included, by phase"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(pushDurationBuckets...))
	if err != nil {
		panic(err)
	}
	return relayMetrics{
		enqueueWait:      enqueueWait,
		enqueueDrops:     monitoring.CreateCounter(config.OtelScope, "wsgw.relay.enqueue.drops", "Frames dropped, because the relay buffer had no space for them in time"),
		latency:          latency,
		attempts:         monitoring.CreateCounter(config.OtelScope, "wsgw.relay.attempts", "Relay attempts, first sends and retries alike"),
		retries:          monitoring.CreateCounter(config.OtelScope, "wsgw.relay.retries", "Messages sent to the app again after a timeout"),
		retryExhaustions: monitoring.CreateCounter(config.OtelScope, "wsgw.relay.retry.exhaustions", "Messages dropped, because their retries ran out"),
		budgetDrops:      monitoring.CreateCounter(config.OtelScope, "wsgw.relay.retry.budget.drops", "Messages dropped without a retry, because the retry budget was spent"),
		failures:         monitoring.CreateCounter(config.OtelScope, "wsgw.relay.failures", "Relay attempts that the app refused, or that didn't reach it, by reason"),
	}
}

// relays has what the relays of all connections share.
type relays struct {
	settings config.RelaySettings
	app      *appclient.Client
	budget   *congestion.RetryBudget
	metrics  relayMetrics

	activeMux sync.Mutex
	active    map[*relay]struct{}
}

func newRelays(settings config.RelaySettings, app *appclient.Client) *relays {
	rs := &relays{
		settings: settings,
		app:      app,
		budget:   congestion.NewRetryBudget(settings.RelayRetryBudget, settings.RelayRetryBudgetWindow),
		active:   make(map[*relay]struct{}),
	}
	rs.metrics = newRelayMetrics(rs.countByFill)
	return rs
}

// countByFill counts the active relays by how full their buffer is. The bands are wsgw-jakarta's.
func (rs *relays) countByFill() map[string]int64 {
	counts := map[string]int64{"empty": 0, "low": 0, "high": 0, "full": 0}
	rs.activeMux.Lock()
	defer rs.activeMux.Unlock()
	for r := range rs.active {
		size, bound := len(r.buffer), cap(r.buffer)
		switch {
		case size == 0:
			counts["empty"]++
		case size >= bound:
			counts["full"]++
		case size <= bound/2:
			counts["low"]++
		default:
			counts["high"]++
		}
	}
	return counts
}

// relay sends the frames of one connection's client to the app, one at a time and in order, and then the notification
// that the connection has ended (docs/backpressure.md 2.5 in wsgw-jakarta). It is best-effort: frames can get lost
// under congestion, and arrive twice after a timeout.
type relay struct {
	*relays
	connId contract.ConnectionID
	// clientHeader is the header of the client's connect request, sent along with every request to the app.
	clientHeader http.Header

	buffer  chan string
	drained sync.WaitGroup
}

func (rs *relays) newRelay(connId contract.ConnectionID, clientHeader http.Header) *relay {
	return &relay{
		relays:       rs,
		connId:       connId,
		clientHeader: clientHeader,
		buffer:       make(chan string, rs.settings.AppwardDispatcherQueueSize),
	}
}

// start begins to send the buffered frames to the app, until noMoreFrames is called and the buffer is empty.
func (r *relay) start(ctx context.Context) {
	r.activeMux.Lock()
	r.active[r] = struct{}{}
	r.activeMux.Unlock()

	r.drained.Go(func() {
		for msg := range r.buffer {
			if ctx.Err() != nil {
				continue // the gateway is stopping: only empty the buffer
			}
			r.sendToApp(ctx, r.app.MessageURL(r.connId), &msg)
		}
	})
}

// enqueue puts a frame in the buffer. If the buffer is full, it waits for space, for at most the enqueue timeout, and
// then drops the frame. The caller is the one that reads from the client, so that nothing is read in the meantime, and
// TCP's flow control holds the client back.
func (r *relay) enqueue(ctx context.Context, msg string) {
	select {
	case r.buffer <- msg:
		return
	default:
	}

	start := time.Now()
	timer := time.NewTimer(r.settings.RelayEnqueueTimeout)
	defer timer.Stop()
	select {
	case r.buffer <- msg:
	case <-timer.C:
		r.metrics.enqueueDrops.Add(ctx, 1, metric.WithAttributes(relayInboundHop...))
		r.logger(ctx).Warn().Msg("dropped a frame from the client: the relay buffer is full")
	case <-ctx.Done():
		return
	}
	r.metrics.enqueueWait.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(relayInboundHop...))
}

// noMoreFrames lets a started relay end once its buffer is empty. Only the caller of enqueue may call it, once.
func (r *relay) noMoreFrames() {
	close(r.buffer)
}

// finish waits until the buffered frames are sent, if the relay was ever started, and then notifies the app that the
// connection has ended.
func (r *relay) finish(ctx context.Context) {
	r.drained.Wait()
	r.sendToApp(ctx, r.app.DisconnectedURL(r.connId), nil)

	r.activeMux.Lock()
	defer r.activeMux.Unlock()
	delete(r.active, r)
}

// sendToApp POSTs body to the app. Only a timeout is retried, as often as the settings and the shared budget allow. Any
// answer ends it, a refusal included, and so does an app that can't be reached.
func (r *relay) sendToApp(ctx context.Context, url string, body *string) {
	logger := r.logger(ctx).With().Str("appUrl", url).Logger()
	outboundHop := metric.WithAttributes(relayOutboundHop...)

	for retries := 0; ; retries++ {
		r.metrics.attempts.Add(ctx, 1, outboundHop)
		r.budget.RecordAttempt()

		start := time.Now()
		status, err := r.app.Send(ctx, http.MethodPost, url, body, r.clientHeader, r.settings.RelayResponseTimeout)
		latency := time.Since(start).Seconds()

		var timeout appclient.TimeoutError
		switch {
		case err == nil && appclient.IsSuccess(status):
			r.metrics.latency.Record(ctx, latency, withTag(relayOutboundHop, "phase", string(appclient.PhaseResponse)))
			return
		case err == nil:
			r.metrics.failures.Add(ctx, 1, withTag(relayOutboundHop, "reason", failureReason(status)))
			logger.Error().Int("status", status).Msg("the app refused a relayed request")
			return
		case errors.As(err, &timeout):
			r.metrics.latency.Record(ctx, latency, withTag(relayOutboundHop, "phase", string(timeout.Phase)))
		case ctx.Err() != nil:
			logger.Info().Err(ctx.Err()).Msg("gave up a relayed request: the gateway is stopping")
			return
		case errors.Is(err, appclient.ErrUnreachable):
			r.metrics.failures.Add(ctx, 1, withTag(relayOutboundHop, "reason", "unreachable"))
			logger.Warn().Err(errors.Unwrap(err)).Msg("dropped a relayed request: the app can't be reached")
			return
		default:
			logger.Error().Err(err).Msg("dropped a relayed request")
			return
		}

		if retries >= r.settings.MaxRelayRetries {
			r.metrics.retryExhaustions.Add(ctx, 1, outboundHop)
			logger.Warn().Int("retries", retries).Msg("dropped a relayed request: the app didn't answer in time, and the retries ran out")
			return
		}
		if !r.budget.TryReserveRetry() {
			r.metrics.budgetDrops.Add(ctx, 1, outboundHop)
			logger.Warn().Int("retries", retries).Msg("dropped a relayed request: the app didn't answer in time, and the retry budget is spent")
			return
		}
		r.metrics.retries.Add(ctx, 1, outboundHop)

		select {
		case <-time.After(r.settings.RelayRetryInterval):
		case <-ctx.Done():
			return
		}
	}
}

func (r *relay) logger(ctx context.Context) *zerolog.Logger {
	logger := zerolog.Ctx(ctx).With().Str("unit", "relay").Str(contract.ConnectionIDKey, string(r.connId)).Logger()
	return &logger
}
