package wsgw

import (
	"context"
	"math"
	"math/rand/v2"
	"strconv"
	"sync/atomic"
	"time"
	"wsgw/internal/config"
	"wsgw/pkgs/monitoring"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// admissionQuantile is the connect-latency quantile the admission 503's Retry-After is derived from.
const admissionQuantile = 0.9

// The CONNECT flow's outbound hop: the app's answer to a connect.
var connectOutboundHop = []attribute.KeyValue{attribute.String("flow", "connect"), attribute.String("site", "gw_to_app")}

// timeoutPhase is the phase of an exchange with the app that a timeout ended in.
type timeoutPhase string

const (
	// phaseConnect: the HTTP connection to the app was not established in time, so the app wasn't reached at all.
	phaseConnect timeoutPhase = "connect"
	// phaseResponse: the app was reached, and didn't answer in time.
	phaseResponse timeoutPhase = "response"
)

type connectMetrics struct {
	latency  metric.Float64Histogram
	timeouts metric.Int64Counter
}

// newConnectMetrics creates the metrics of the CONNECT flow. wsgw.connect.inflight reads inFlight when the metrics are
// collected.
func newConnectMetrics(inFlight *atomic.Int64) connectMetrics {
	attributes := metric.WithAttributes(connectOutboundHop...)
	_, err := otel.Meter(config.OtelScope).Int64ObservableUpDownCounter("wsgw.connect.inflight",
		metric.WithDescription("Connects awaiting the app's answer"),
		metric.WithUnit("{call}"),
		metric.WithInt64Callback(func(_ context.Context, observer metric.Int64Observer) error {
			observer.Observe(inFlight.Load(), attributes)
			return nil
		}))
	if err != nil {
		panic(err)
	}
	latency, err := otel.Meter(config.OtelScope).Float64Histogram("wsgw.connect.latency",
		metric.WithDescription("How long the app takes to answer a connect, timeouts included"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(pushDurationBuckets...))
	if err != nil {
		panic(err)
	}
	return connectMetrics{
		latency:  latency,
		timeouts: monitoring.CreateCounter(config.OtelScope, "wsgw.connect.timeouts", "Connects the app didn't answer within the connect-wait timeout, by phase"),
	}
}

// connectAdmission is the door for new connections (docs/backpressure.md 2.4 in wsgw-jakarta). It refuses them with
// 503 while too many establishments have failed lately, or while too many connects await the app's answer.
type connectAdmission struct {
	settings config.ConnectSettings
	// breaker counts the establishments that failed: timeouts on the app's connect, and registration timeouts. It
	// is shared by all connections, unlike the send-lock breaker of each.
	breaker  *circuitBreaker
	inFlight atomic.Int64
	latency  *latencyEstimate
	jitter   func() float64 // in [0, 1)
	metrics  connectMetrics
}

func newConnectAdmission(settings config.ConnectSettings) *connectAdmission {
	admission := &connectAdmission{
		settings: settings,
		breaker:  newCircuitBreaker(settings.ConnectFailureCountWindow, settings.ConnectFailurePreemptThreshold, settings.ConnectPreemptHoldDown),
		latency:  newLatencyEstimate(2*time.Minute, 3),
		jitter:   rand.Float64,
	}
	admission.metrics = newConnectMetrics(&admission.inFlight)
	return admission
}

// connectRefusal tells why a connect was refused, and when to try again.
type connectRefusal struct {
	retryAfter string
	reason     string
}

// admit lets a connect in, unless the gateway sheds new connections, or too many connects await the app's answer
// already. The admitted connect counts as in flight until it calls done, once the app has answered.
func (a *connectAdmission) admit() (done func(), refusal *connectRefusal) {
	if remaining, shedding := a.breaker.jitteredRemaining(); shedding {
		return nil, &connectRefusal{retryAfter: retryAfterSeconds(remaining), reason: "too many connect requests"}
	}

	inFlight := a.inFlight.Add(1)
	done = func() { a.inFlight.Add(-1) }
	if inFlight > int64(a.settings.MaxInFlightConnects) {
		done()
		return nil, &connectRefusal{retryAfter: a.admissionRetryAfter(), reason: "too many connect requests in-flight"}
	}
	return done, nil
}

// admissionRetryAfter sizes the Retry-After of the in-flight bound's 503: the time the app takes to answer a connect
// now, as the 0.9 quantile of the recent connect latencies, or defaultAdmissionHoldDown without any. Jittered down to
// as little as half of it, and at least 1 s.
func (a *connectAdmission) admissionRetryAfter() string {
	exact := a.latency.quantile(admissionQuantile)
	if exact == 0 {
		exact = a.settings.DefaultAdmissionHoldDown
	}
	fraction := minJitterFraction + a.jitter()*(1-minJitterFraction)
	return strconv.Itoa(max(1, int(math.Round(exact.Seconds()*fraction))))
}

// answered records how long the app took to answer a connect.
func (a *connectAdmission) answered(ctx context.Context, latency time.Duration) {
	a.metrics.latency.Record(ctx, latency.Seconds(), metric.WithAttributes(connectOutboundHop...))
	a.latency.record(latency)
}

// timedOut records a connect that the app didn't answer within the connect-wait timeout. It burned the whole wait, so
// it is a latency sample too: the timeouts are the slow tail.
func (a *connectAdmission) timedOut(ctx context.Context, latency time.Duration, phase timeoutPhase) {
	a.answered(ctx, latency)
	a.metrics.timeouts.Add(ctx, 1, metric.WithAttributes(append(connectOutboundHop, attribute.String("phase", string(phase)))...))
	a.breaker.increment()
}

// establishmentFailed counts a connection that failed to establish after the app had accepted it: a push gave up
// waiting for it to open.
func (a *connectAdmission) establishmentFailed() {
	a.breaker.increment()
}
