// Package metricstest lets tests read the OpenTelemetry metrics that the code under test records.
package metricstest

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// Metrics reads the metrics created since Collect was called.
type Metrics struct{ reader *sdkmetric.ManualReader }

// Collect makes the metrics created from now on, until the test ends, readable through the returned Metrics. It replaces the
// global meter provider: tests that use it must not run in parallel.
func Collect(t *testing.T) Metrics {
	reader := sdkmetric.NewManualReader()
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(previous) })
	return Metrics{reader}
}

// ByTag returns the metric's values by the values of the attributes named by tags: a counter's or a gauge's value, or
// the number of a histogram's samples. The keys are the attributes' values, in the order of tags, separated by spaces. The map is
// empty if nothing has been recorded.
//
// For example, after two pushes that were answered, and a disconnect whose owner was unreachable:
//
//	m.ByTag(t, "wsgw.cluster.forwards", "path", "outcome") // {"/message answered": 2, "/disconnect unreachable": 1}
//	m.ByTag(t, "wsgw.cluster.forwards", "outcome")         // {"answered": 2, "unreachable": 1}
//	m.ByTag(t, "wsgw.cluster.forwards")                    // {"": 3}, see Count
func (m Metrics) ByTag(t *testing.T, name string, tags ...string) map[string]int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, m.reader.Collect(context.Background(), &collected))
	values := map[string]int64{}
	add := func(attributes attribute.Set, n int64) {
		var tagValues []string
		for _, tag := range tags {
			value, _ := attributes.Value(attribute.Key(tag))
			tagValues = append(tagValues, value.AsString())
		}
		values[strings.Join(tagValues, " ")] += n
	}
	for _, scope := range collected.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if metric.Name != name {
				continue
			}
			switch data := metric.Data.(type) {
			case metricdata.Sum[int64]:
				for _, point := range data.DataPoints {
					add(point.Attributes, point.Value)
				}
			case metricdata.Gauge[int64]:
				for _, point := range data.DataPoints {
					add(point.Attributes, point.Value)
				}
			case metricdata.Histogram[float64]:
				for _, point := range data.DataPoints {
					add(point.Attributes, int64(point.Count))
				}
			default:
				t.Fatalf("unexpected type of metric %s: %T", name, data)
			}
		}
	}
	return values
}

// Count returns the metric's value over all attributes.
func (m Metrics) Count(t *testing.T, name string) int64 {
	t.Helper()
	return m.ByTag(t, name)[""]
}
