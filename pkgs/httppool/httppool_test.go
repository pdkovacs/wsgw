package httppool

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

const prefix = "test.pool"

// server answers once `concurrency` requests have arrived, so that they are all in progress at once.
type server struct {
	*httptest.Server
	newConns atomic.Int64

	mux     sync.Mutex
	arrived int
	release chan struct{}
}

func newServer(t *testing.T, concurrency int) *server {
	s := &server{release: make(chan struct{})}
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mux.Lock()
		s.arrived++
		release := s.release
		if s.arrived == concurrency {
			close(s.release)
			s.arrived = 0
			s.release = make(chan struct{})
		}
		s.mux.Unlock()
		<-release
		_, _ = io.WriteString(w, "ok")
	}))
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			s.newConns.Add(1)
		}
	}
	s.Start()
	t.Cleanup(s.Close)
	return s
}

func sendAtOnce(t *testing.T, client *http.Client, url string, count int) {
	var wg sync.WaitGroup
	for range count {
		wg.Go(func() {
			response, err := client.Get(url)
			if !assert.NoError(t, err) {
				return
			}
			_, _ = io.Copy(io.Discard, response.Body)
			response.Body.Close()
		})
	}
	wg.Wait()
	// A connection goes back to the pool just after its body is closed.
	time.Sleep(200 * time.Millisecond)
}

func newTestClient(t *testing.T, maxIdleConns int) (*http.Client, *sdkmetric.ManualReader) {
	reader := sdkmetric.NewManualReader()
	client, err := NewClient(Options{
		MaxIdleConns:  maxIdleConns,
		Timeout:       10 * time.Second,
		MetricPrefix:  prefix,
		MeterProvider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
		OtelScope:     "httppool-test",
	})
	require.NoError(t, err)
	return client, reader
}

// collect maps each metric's name, without the prefix, to its data points' values, keyed by their attributes.
func collect(t *testing.T, reader *sdkmetric.ManualReader) map[string]map[attribute.Distinct]int64 {
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	values := map[string]map[attribute.Distinct]int64{}
	for _, scope := range rm.ScopeMetrics {
		for _, m := range scope.Metrics {
			points := map[attribute.Distinct]int64{}
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range data.DataPoints {
					points[p.Attributes.Equivalent()] = p.Value
				}
			case metricdata.Gauge[int64]:
				for _, p := range data.DataPoints {
					points[p.Attributes.Equivalent()] = p.Value
				}
			default:
				t.Fatalf("unexpected data type for %s: %T", m.Name, m.Data)
			}
			values[m.Name[len(prefix)+1:]] = points
		}
	}
	return values
}

func noAttributes() attribute.Distinct {
	set := attribute.NewSet()
	return set.Equivalent()
}

func requestsWith(reused bool, outcome string) attribute.Distinct {
	set := attribute.NewSet(attribute.Bool("reused", reused), attribute.String("outcome", outcome))
	return set.Equivalent()
}

func TestAPoolAsLargeAsTheLoadReusesEveryConnection(t *testing.T) {
	const concurrency = 8
	srv := newServer(t, concurrency)
	client, reader := newTestClient(t, concurrency)

	sendAtOnce(t, client, srv.URL, concurrency)
	sendAtOnce(t, client, srv.URL, concurrency)

	assert.EqualValues(t, concurrency, srv.newConns.Load())
	values := collect(t, reader)
	assert.EqualValues(t, concurrency, values["connections.opened"][noAttributes()])
	assert.EqualValues(t, concurrency, values["connections.open"][noAttributes()])
	assert.EqualValues(t, concurrency, values["requests"][requestsWith(false, "ok")])
	assert.EqualValues(t, concurrency, values["requests"][requestsWith(true, "ok")])
	assert.EqualValues(t, concurrency, values["peak_in_flight_requests"][noAttributes()])

	// The peak starts again from the requests in progress: none.
	assert.EqualValues(t, 0, collect(t, reader)["peak_in_flight_requests"][noAttributes()])
}

func TestAPoolSmallerThanTheLoadOpensNewConnections(t *testing.T) {
	const concurrency = 8
	const maxIdleConns = 2
	srv := newServer(t, concurrency)
	client, reader := newTestClient(t, maxIdleConns)

	sendAtOnce(t, client, srv.URL, concurrency)
	sendAtOnce(t, client, srv.URL, concurrency)

	// The second round reuses the 2 connections kept, and opens the others again.
	const opened = 2*concurrency - maxIdleConns
	assert.EqualValues(t, opened, srv.newConns.Load())
	values := collect(t, reader)
	assert.EqualValues(t, opened, values["connections.opened"][noAttributes()])
	assert.EqualValues(t, maxIdleConns, values["connections.open"][noAttributes()])
	assert.EqualValues(t, opened, values["requests"][requestsWith(false, "ok")])
	assert.EqualValues(t, maxIdleConns, values["requests"][requestsWith(true, "ok")])
	// The sign that the pool is too small: more requests at once than connections kept.
	assert.EqualValues(t, concurrency, values["peak_in_flight_requests"][noAttributes()])
}

func TestAFailedRequestIsCountedAsAnError(t *testing.T) {
	srv := newServer(t, 1)
	url := srv.URL
	srv.Close()
	client, reader := newTestClient(t, 1)

	_, err := client.Get(url)
	require.Error(t, err)

	values := collect(t, reader)
	assert.EqualValues(t, 1, values["requests"][requestsWith(false, "error")])
	assert.EqualValues(t, 1, values["peak_in_flight_requests"][noAttributes()])
	assert.EqualValues(t, 0, collect(t, reader)["peak_in_flight_requests"][noAttributes()])
}

func TestARequestWithNoBodyStopsBeingInFlightWhenTheResponseArrives(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	client, reader := newTestClient(t, 1)

	response, err := client.Get(srv.URL)
	require.NoError(t, err)
	// The body isn't closed, as in a caller that closes it later.
	defer response.Body.Close()

	assert.EqualValues(t, 1, collect(t, reader)["peak_in_flight_requests"][noAttributes()])
	assert.EqualValues(t, 0, collect(t, reader)["peak_in_flight_requests"][noAttributes()])
}

func TestAtLeastOneIdleConnectionIsRequired(t *testing.T) {
	_, err := NewClient(Options{MaxIdleConns: 0})
	assert.Error(t, err)
}
