package wsgw_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	wsgw "wsgw/internal"
	"wsgw/internal/config"
	"wsgw/internal/contract"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// defaultConfiguration returns the configuration of a gateway with the default settings, listening on any free port.
func defaultConfiguration(appBaseUrl string) config.Config {
	return config.Config{
		ServerHost:           "localhost",
		ServerPort:           0,
		AppBaseUrl:           appBaseUrl,
		MaxIdleAppConns:      config.DefaultMaxIdleAppConns,
		MaxPushBytes:         config.DefaultMaxPushBytes,
		Push:                 config.DefaultPushSettings,
		Connect:              config.DefaultConnectSettings,
		Relay:                config.DefaultRelaySettings,
		AckNewConnWithConnId: true,
	}
}

// startGateway runs a gateway until the test ends. It calls the app with httpClient, and assigns the connection ids
// conn-1, conn-2 and so on.
func startGateway(t *testing.T, configuration config.Config, httpClient *http.Client) *httptest.Server {
	var lastId atomic.Int64
	gateway := httptest.NewServer(wsgw.NewHandler(configuration, httpClient, func(context.Context) contract.ConnectionID {
		return contract.ConnectionID(fmt.Sprintf("conn-%d", lastId.Add(1)))
	}))
	t.Cleanup(gateway.Close)
	return gateway
}

// metrics reads the metrics of the gateways started since collectMetrics was called.
type metrics struct{ reader *sdkmetric.ManualReader }

func collectMetrics(t *testing.T) metrics {
	reader := sdkmetric.NewManualReader()
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(previous) })
	return metrics{reader}
}

// byTag returns the metric's values by the value of the attribute named by tag: a counter's value, or the number of a
// histogram's samples. It is empty if nothing has been recorded.
func (m metrics) byTag(t *testing.T, name string, tag string) map[string]int64 {
	var collected metricdata.ResourceMetrics
	require.NoError(t, m.reader.Collect(context.Background(), &collected))
	values := map[string]int64{}
	add := func(attributes attribute.Set, n int64) {
		value, _ := attributes.Value(attribute.Key(tag))
		values[value.AsString()] += n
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

// count returns the metric's value over all attributes.
func (m metrics) count(t *testing.T, name string) int64 {
	return m.byTag(t, name, "")[""]
}
