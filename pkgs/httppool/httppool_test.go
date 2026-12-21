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

// A request that waits for a new connection takes one that another request returns, if that comes first. Its own
// connection, once dialed, goes to the pool, and the next request counts as reused on it, although it is the
// connection's first. So reused="false" counts fewer requests than connections.opened: the measurements on minikube
// showed it with 2 idle connections and 256 users: about 505 connections opened for 512 requests, and still 7 to 26 %
// of the requests counted as reused. The tuning hints use connections.opened for this reason.
func TestAConnectionDialedButNotNeededCountsAsReusedOnItsFirstRequest(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/held" {
			<-release
		}
		_, _ = io.WriteString(w, "ok")
	}))
	var newConns atomic.Int64
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	client, reader := newTestClient(t, 2)

	// The second dial waits until the test lets it go on.
	secondDialStarted, letSecondDialGoOn, secondDialDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	transport := client.Transport.(*instrumentedTransport).base.(*http.Transport)
	countedDial := transport.DialContext
	var dials atomic.Int64
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch dials.Add(1) {
		case 1:
			return countedDial(ctx, network, addr)
		case 2:
			close(secondDialStarted)
			<-letSecondDialGoOn
			defer close(secondDialDone)
			return countedDial(ctx, network, addr)
		default:
			t.Error("a third connection was dialed")
			return countedDial(ctx, network, addr)
		}
	}

	get := func(path string) {
		response, err := client.Get(srv.URL + path)
		if !assert.NoError(t, err) {
			return
		}
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
	}

	// A holds the first connection, so B has to dial the second.
	var a sync.WaitGroup
	a.Go(func() { get("/held") })
	var b sync.WaitGroup
	b.Go(func() { get("/") })
	<-secondDialStarted

	// A returns the first connection, and B, still waiting for its own, takes it.
	close(release)
	a.Wait()
	b.Wait()

	// B's connection arrives when B no longer needs it, and goes to the pool.
	close(letSecondDialGoOn)
	<-secondDialDone
	time.Sleep(200 * time.Millisecond)

	// C takes it from the pool: its first request, counted as reused.
	get("/")

	assert.EqualValues(t, 2, newConns.Load())
	values := collect(t, reader)
	assert.EqualValues(t, 2, values["connections.opened"][noAttributes()])
	assert.EqualValues(t, 1, values["requests"][requestsWith(false, "ok")])
	assert.EqualValues(t, 2, values["requests"][requestsWith(true, "ok")])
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
