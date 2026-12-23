package wsgw

import (
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric/noop"
)

// TestMain sets a meter provider before any test runs. Without one, OpenTelemetry would hand the metrics created so far,
// such as those of the integration tests' gateways, to the first provider that a test sets, and mix them with the
// test's own.
func TestMain(m *testing.M) {
	otel.SetMeterProvider(noop.NewMeterProvider())
	m.Run()
}
