package wsgw

import (
	"context"
	"wsgw/internal/config"
	"wsgw/pkgs/monitoring"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// forwardOutcome is how forwarding a request of the app ended.
type forwardOutcome string

const (
	forwardAnswered          forwardOutcome = "answered"      // the owner answered, whatever its answer was
	forwardConnectionGone    forwardOutcome = "gone"          // no instance has the connection
	forwardOwnerLookupFailed forwardOutcome = "lookup_failed" // this instance doesn't know the owner, and Valkey couldn't be asked
	forwardOwnerUnreachable  forwardOutcome = "unreachable"   // the owner couldn't be reached, or didn't answer in time, or something else answered
	forwardCanceled          forwardOutcome = "canceled"      // the app stopped waiting
	forwardRequestInvalid    forwardOutcome = "error"         // the request to the owner couldn't be created
)

type clusterMetrics struct {
	forwards  metric.Int64Counter
	instances metric.Int64Gauge
	refreshes metric.Int64Counter
}

func newClusterMetrics() clusterMetrics {
	return clusterMetrics{
		forwards:  monitoring.CreateCounter(config.OtelScope, "wsgw.cluster.forwards", "Requests of the app for connections that this instance doesn't have, by path and outcome"),
		instances: monitoring.CreateGague(config.OtelScope, "wsgw.cluster.instances", "Instances of the cluster that this instance knows, itself included", "{instance}"),
		refreshes: monitoring.CreateCounter(config.OtelScope, "wsgw.cluster.refreshes", "Rounds of renewing this instance's heartbeat in Valkey and reading those of all instances, by outcome"),
	}
}

// outcomeOf tells how a refresh of the instances ended.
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

// instancesRefreshed records how a refresh of the instances ended, and how many instances are known after it.
func (m *clusterMetrics) instancesRefreshed(ctx context.Context, known int, err error) {
	m.instances.Record(ctx, int64(known))
	m.refreshes.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcomeOf(err))))
}
