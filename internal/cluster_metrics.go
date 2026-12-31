package wsgw

import (
	"context"
	"time"
	"wsgw/internal/config"
	"wsgw/pkgs/monitoring"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// forwardOutcome is how forwarding a request of the app ended.
type forwardOutcome string

const (
	forwardAnswered          forwardOutcome = "answered"      // the owner answered, whatever its answer was
	forwardConnectionGone    forwardOutcome = "gone"          // no instance has the connection
	forwardEntryStale        forwardOutcome = "stale"         // as forwardConnectionGone, but this instance was still registered as the owner: cleaned up
	forwardOwnerLookupFailed forwardOutcome = "lookup_failed" // Valkey didn't tell who the owner is
	forwardOwnerUnreachable  forwardOutcome = "unreachable"   // the owner couldn't be reached, or didn't answer in time
	forwardCanceled          forwardOutcome = "canceled"      // the app stopped waiting
	forwardRequestInvalid    forwardOutcome = "error"         // the request to the owner couldn't be created
)

// A sweep takes a few milliseconds, and longer if there are many connections to reap.
var sweepDurationBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

type clusterMetrics struct {
	sweepDuration        metric.Float64Histogram
	reapedOwners         metric.Int64Counter
	reapedConnections    metric.Int64Counter
	forwards             metric.Int64Counter
	registrationFailures metric.Int64Counter
	reconcileDuration    metric.Float64Histogram
	reconciled           metric.Int64Counter
	instances            metric.Int64Gauge
	refreshes            metric.Int64Counter
}

func newClusterMetrics() clusterMetrics {
	sweepDuration, err := otel.Meter(config.OtelScope).Float64Histogram("wsgw.cluster.sweep.duration",
		metric.WithDescription("How long the sweeps of this instance take, by outcome"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(sweepDurationBuckets...))
	if err != nil {
		panic(err)
	}
	reconcileDuration, err := otel.Meter(config.OtelScope).Float64Histogram("wsgw.cluster.reconcile.duration",
		metric.WithDescription("How long it takes to compare this instance's registrations in Valkey with its connections, and to correct them, by outcome"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(pushDurationBuckets...)) // up to 10 s, as the default ReconcileInterval
	if err != nil {
		panic(err)
	}
	return clusterMetrics{
		sweepDuration:        sweepDuration,
		reapedOwners:         monitoring.CreateCounter(config.OtelScope, "wsgw.cluster.reaped_owners", "Dead instances that the sweeper cleaned up after"),
		reapedConnections:    monitoring.CreateCounter(config.OtelScope, "wsgw.cluster.reaped_connections", "Connections of dead instances that the sweeper cleaned up"),
		forwards:             monitoring.CreateCounter(config.OtelScope, "wsgw.cluster.forwards", "Requests of the app for connections that this instance doesn't have, by path and outcome"),
		registrationFailures: monitoring.CreateCounter(config.OtelScope, "wsgw.cluster.registration_failures", "Failures to register or deregister a connection in Valkey, by operation"),
		reconcileDuration:    reconcileDuration,
		reconciled:           monitoring.CreateCounter(config.OtelScope, "wsgw.cluster.reconciled_connections", "Connections whose registration in Valkey was wrong, and has been corrected, by correction"),
		instances:            monitoring.CreateGague(config.OtelScope, "wsgw.cluster.instances", "Instances of the cluster that this instance knows, itself included", "{instance}"),
		refreshes:            monitoring.CreateCounter(config.OtelScope, "wsgw.cluster.refreshes", "Rounds of renewing this instance's record in Valkey and reading those of all instances, by outcome"),
	}
}

func (m *clusterMetrics) sweepFinished(ctx context.Context, start time.Time, err error) {
	m.sweepDuration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attribute.String("outcome", outcomeOf(err))))
}

// outcomeOf tells how a sweep, a round of reconcile or a refresh of the instances ended.
func outcomeOf(err error) string {
	if err != nil {
		return "error"
	}
	return "ok"
}

// countForward counts a forwarded request. The path is the endpoint's, without the connection id: otherwise, each
// connection would get its own time series.
func (m *clusterMetrics) countForward(ctx context.Context, path string, outcome forwardOutcome) {
	m.forwards.Add(ctx, 1, metric.WithAttributes(attribute.String("path", path), attribute.String("outcome", string(outcome))))
}

func (m *clusterMetrics) countRegistrationFailure(ctx context.Context, operation string) {
	m.registrationFailures.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation)))
}

func (m *clusterMetrics) reconcileFinished(ctx context.Context, start time.Time, err error) {
	m.reconcileDuration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attribute.String("outcome", outcomeOf(err))))
}

// countReconciled counts corrected registrations. The correction is "registered" if the entries were missing, and
// "removed" if they were stale.
func (m *clusterMetrics) countReconciled(ctx context.Context, correction string, connections int) {
	m.reconciled.Add(ctx, int64(connections), metric.WithAttributes(attribute.String("correction", correction)))
}

// instancesRefreshed records how a refresh of the instances ended, and how many instances are known after it.
func (m *clusterMetrics) instancesRefreshed(ctx context.Context, known int, err error) {
	m.instances.Record(ctx, int64(known))
	m.refreshes.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcomeOf(err))))
}
