package wsgw

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"wsgw/internal/appclient"
	"wsgw/internal/config"
	"wsgw/internal/contract"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// Large enough for every fill band to be reachable: low = 1..2, high = 3, full = 4.
const testRelayBufferBound = 4

func testRelaySettings() config.RelaySettings {
	settings := config.DefaultRelaySettings
	settings.AppwardDispatcherQueueSize = testRelayBufferBound
	settings.RelayRetryInterval = 10 * time.Millisecond
	return settings
}

// relayFixture is a gateway with an app behind it, both on real HTTP servers. The app accepts every connection.
type relayFixture struct {
	gateway *httptest.Server
	app     *httptest.Server
	reader  *sdkmetric.ManualReader
	// arrived gets the messages that have reached the app, before any stall.
	arrived chan string
	// handled gets the messages the app has handled, and "disconnected" for a disconnect notification.
	handled chan string
	// status is what the app answers a message with.
	status atomic.Int64

	mux sync.Mutex
	// stalls has a channel for each connection whose messages the app holds back until the channel is closed.
	stalls map[string]chan struct{}
}

// withMetricReader makes the meters created from here on readable by the test.
func withMetricReader(t *testing.T) *sdkmetric.ManualReader {
	reader := sdkmetric.NewManualReader()
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(previous) })
	return reader
}

const disconnectedNotice = "disconnected"

func newRelayFixture(t *testing.T, settings config.RelaySettings) *relayFixture {
	return newRelayFixtureWithClient(t, settings, &http.Client{})
}

// newRelayFixtureWithClient returns a fixture whose gateway calls the app with httpClient.
func newRelayFixtureWithClient(t *testing.T, settings config.RelaySettings, httpClient *http.Client) *relayFixture {
	f := &relayFixture{
		reader:  withMetricReader(t),
		arrived: make(chan string, 100),
		handled: make(chan string, 100),
		stalls:  make(map[string]chan struct{}),
	}
	f.status.Store(http.StatusOK)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/connect/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("POST /ws/message/{id}", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mux.Lock()
		stall := f.stalls[r.PathValue("id")]
		f.mux.Unlock()
		f.arrived <- string(body)
		if stall != nil {
			<-stall
		}
		f.handled <- string(body)
		w.WriteHeader(int(f.status.Load()))
	})
	mux.HandleFunc("POST /ws/disconnected/{id}", func(http.ResponseWriter, *http.Request) { f.handled <- disconnectedNotice })
	f.app = httptest.NewServer(mux)
	t.Cleanup(f.app.Close)

	gin.SetMode(gin.TestMode)
	var lastId atomic.Int64
	app := appclient.New(f.app.URL, httpClient)
	ws := newTestConnections(testSettings)
	engine := gin.New()
	var handlers sync.WaitGroup
	engine.Use(func(g *gin.Context) {
		handlers.Add(1)
		defer handlers.Done()
		g.Next()
	})
	engine.GET(contract.ConnectPath, connectHandler(app, ws, newConnectAdmission(config.DefaultConnectSettings),
		newRelays(settings, app), "", func(context.Context) contract.ConnectionID {
			return contract.ConnectionID(fmt.Sprintf("conn-%d", lastId.Add(1)))
		}, true))
	engine.POST(fmt.Sprintf("%s/:%s", contract.DisconnectPath, contract.ConnIdPathParamName), disconnectHandler(ws))
	f.gateway = httptest.NewServer(engine)
	t.Cleanup(f.gateway.Close)
	// The server doesn't wait for the handlers of WebSockets. The clients and the stalls end before this.
	t.Cleanup(handlers.Wait)
	return f
}

type relayClient struct {
	*websocket.Conn
	id string
}

func (f *relayFixture) connect(t *testing.T) *relayClient {
	conn, response, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(f.gateway.URL, "http")+contract.ConnectPath, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.CloseNow() })
	return &relayClient{Conn: conn, id: response.Header.Get(contract.ConnectionIDHeaderKey)}
}

func (c *relayClient) send(t *testing.T, msg string) {
	require.NoError(t, c.Write(context.Background(), websocket.MessageText, []byte(msg)))
}

// stall makes the app hold back the client's messages until release is called, or the test ends.
func (f *relayFixture) stall(t *testing.T, client *relayClient) (release func()) {
	stall := make(chan struct{})
	f.mux.Lock()
	defer f.mux.Unlock()
	f.stalls[client.id] = stall
	release = sync.OnceFunc(func() { close(stall) })
	t.Cleanup(release)
	return release
}

// metric returns the metric's values by attributes: a counter's value, or the number of a histogram's samples. The
// attribute named by tag tells them apart; without a tag, there is one value at "".
func (f *relayFixture) metric(t *testing.T, name string, tag string) map[string]int64 {
	var collected metricdata.ResourceMetrics
	require.NoError(t, f.reader.Collect(context.Background(), &collected))
	values := map[string]int64{}
	add := func(attributes attribute.Set, n int64) {
		value, _ := attributes.Value(attribute.Key(tag))
		values[value.AsString()] += n
	}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != name {
				continue
			}
			switch data := m.Data.(type) {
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

func (f *relayFixture) count(t *testing.T, name string) int64 {
	return f.metric(t, name, "")[""]
}

func (f *relayFixture) eventuallyCounted(t *testing.T, name string, expected int64) {
	t.Helper()
	require.Eventually(t, func() bool { return f.count(t, name) == expected }, 2*time.Second, 5*time.Millisecond, name)
}

func (f *relayFixture) eventuallyFilled(t *testing.T, empty, low, high, full int64) {
	t.Helper()
	expected := map[string]int64{"empty": empty, "low": low, "high": high, "full": full}
	require.Eventually(t, func() bool {
		actual := f.metric(t, "wsgw.relay.buffer.connections", "fill")
		return fmt.Sprint(actual) == fmt.Sprint(expected)
	}, 2*time.Second, 5*time.Millisecond, "expected fill bands: %v", expected)
}

// The frames buffered while the app is stalled all reach it, in order. The connection moves through the fill bands.
func TestRelayBuffersWhileTheAppIsStalled(t *testing.T) {
	f := newRelayFixture(t, testRelaySettings())
	client := f.connect(t)
	f.eventuallyFilled(t, 1, 0, 0, 0)
	release := f.stall(t, client)

	client.send(t, "0")
	receive(t, f.arrived) // off the buffer, in flight
	f.eventuallyFilled(t, 1, 0, 0, 0)
	client.send(t, "1")
	f.eventuallyFilled(t, 0, 1, 0, 0)
	client.send(t, "2")
	client.send(t, "3")
	f.eventuallyFilled(t, 0, 0, 1, 0)
	client.send(t, "4")
	f.eventuallyFilled(t, 0, 0, 0, 1)
	require.Zero(t, f.count(t, "wsgw.relay.enqueue.wait"), "no frame had to wait yet")

	release()
	for i := range 5 {
		require.Equal(t, fmt.Sprint(i), receive(t, f.handled))
	}
	f.eventuallyFilled(t, 1, 0, 0, 0)
	require.Eventually(t, func() bool { return f.metric(t, "wsgw.relay.latency", "phase")["response"] == 5 }, time.Second, 5*time.Millisecond)
}

func TestStalledRelaySparesTheOtherConnections(t *testing.T) {
	f := newRelayFixture(t, testRelaySettings())
	stalledClient, flowingClient := f.connect(t), f.connect(t)
	f.stall(t, stalledClient)
	stalledClient.send(t, "stalled")
	require.Equal(t, "stalled", receive(t, f.arrived))

	flowingClient.send(t, "flowing")
	require.Equal(t, "flowing", receive(t, f.handled))
}

// A frame that finds the buffer full is dropped after the enqueue timeout. The ones before it are kept, and so are the
// ones after it, once there is space again.
func TestRelayDropsAFrameWhenTheBufferStaysFull(t *testing.T) {
	settings := testRelaySettings()
	settings.AppwardDispatcherQueueSize = 1
	settings.RelayEnqueueTimeout = 100 * time.Millisecond
	f := newRelayFixture(t, settings)
	client := f.connect(t)
	release := f.stall(t, client)

	client.send(t, "in flight")
	receive(t, f.arrived)
	client.send(t, "buffered")
	start := time.Now()
	client.send(t, "dropped")
	f.eventuallyCounted(t, "wsgw.relay.enqueue.drops", 1)
	require.GreaterOrEqual(t, time.Since(start), settings.RelayEnqueueTimeout)
	require.Equal(t, int64(1), f.count(t, "wsgw.relay.enqueue.wait"))

	release()
	require.Equal(t, "in flight", receive(t, f.handled))
	require.Equal(t, "buffered", receive(t, f.handled))
	client.send(t, "later")
	require.Equal(t, "later", receive(t, f.handled), "\"dropped\" would come before it")
}

// While a frame waits for space, the gateway doesn't read the next one. A frame that gets space in time isn't dropped.
func TestRelayStopsReadingWhileAFrameWaits(t *testing.T) {
	settings := testRelaySettings()
	settings.AppwardDispatcherQueueSize = 1
	f := newRelayFixture(t, settings)
	client := f.connect(t)
	client.CloseRead(context.Background()) // reads the pongs
	// The gateway answers a ping when it reads it, so an unanswered one tells that it isn't reading.
	ping := func(timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		return client.Ping(ctx)
	}
	require.NoError(t, ping(2*time.Second))
	release := f.stall(t, client)

	client.send(t, "0") // gets in flight
	client.send(t, "1") // fills the buffer
	client.send(t, "2") // waits for space
	require.ErrorIs(t, ping(100*time.Millisecond), context.DeadlineExceeded)
	client.send(t, "3")
	f.eventuallyFilled(t, 0, 0, 0, 1)

	release()
	for i := range 4 {
		require.Equal(t, fmt.Sprint(i), receive(t, f.handled))
	}
	require.NoError(t, ping(2*time.Second), "the gateway reads again")
	require.Zero(t, f.count(t, "wsgw.relay.enqueue.drops"))
	require.Positive(t, f.count(t, "wsgw.relay.enqueue.wait"))
}

// The app hears of the disconnect after the frames that the client sent before it, and the relay is gone then.
func TestRelaySendsTheDisconnectLast(t *testing.T) {
	f := newRelayFixture(t, testRelaySettings())
	client := f.connect(t)
	release := f.stall(t, client)
	client.send(t, "1")
	client.send(t, "2")
	require.NoError(t, client.Close(websocket.StatusNormalClosure, ""))

	select {
	case msg := <-f.handled:
		t.Fatalf("received %q from a stalled app", msg)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	require.Equal(t, "1", receive(t, f.handled))
	require.Equal(t, "2", receive(t, f.handled))
	require.Equal(t, disconnectedNotice, receive(t, f.handled))
	f.eventuallyFilled(t, 0, 0, 0, 0)
}

// The app can close a connection whose relay is stalled, and whose client the gateway has stopped reading from.
func TestDisconnectWhileTheRelayIsFull(t *testing.T) {
	settings := testRelaySettings()
	settings.AppwardDispatcherQueueSize = 1
	f := newRelayFixture(t, settings)
	client := f.connect(t)
	release := f.stall(t, client)
	for i := range 3 {
		client.send(t, fmt.Sprint(i))
	}
	receive(t, f.arrived)
	f.eventuallyFilled(t, 0, 0, 0, 1)

	response, err := http.Post(f.gateway.URL+contract.DisconnectPath+"/"+client.id, "", nil)
	require.NoError(t, err)
	response.Body.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, err = client.Read(ctx)
	require.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(err), "%v", err)

	release()
	require.Equal(t, "0", receive(t, f.handled))
	require.Equal(t, "1", receive(t, f.handled))
	next := receive(t, f.handled)
	if next == "2" { // handled only if the gateway read it before closing the connection
		next = receive(t, f.handled)
	}
	require.Equal(t, disconnectedNotice, next)
}

func timingOutSettings(maxRetries int) config.RelaySettings {
	settings := testRelaySettings()
	settings.RelayResponseTimeout = 50 * time.Millisecond
	settings.MaxRelayRetries = maxRetries
	settings.RelayRetryBudget = 1
	return settings
}

// A message the app doesn't accept in time is sent again, up to MaxRelayRetries times, and then dropped.
func TestRelayRetriesAfterATimeout(t *testing.T) {
	for _, maxRetries := range []int{0, 2} {
		t.Run(fmt.Sprintf("maxRetries=%d", maxRetries), func(t *testing.T) {
			f := newRelayFixture(t, timingOutSettings(maxRetries))
			client := f.connect(t)
			f.stall(t, client)
			client.send(t, "slow")

			f.eventuallyCounted(t, "wsgw.relay.retry.exhaustions", 1)
			require.Equal(t, int64(maxRetries), f.count(t, "wsgw.relay.retries"))
			require.Equal(t, int64(maxRetries+1), f.count(t, "wsgw.relay.attempts"))
			require.Equal(t, map[string]int64{"response": int64(maxRetries + 1)}, f.metric(t, "wsgw.relay.latency", "phase"))
			require.Zero(t, f.count(t, "wsgw.relay.retry.budget.drops"))
			require.Empty(t, f.metric(t, "wsgw.relay.failures", "reason"))
		})
	}
}

// The retry budget drops a message that MaxRelayRetries would allow to be sent again.
func TestRelayRetriesWithinTheBudget(t *testing.T) {
	settings := timingOutSettings(5)
	settings.RelayRetryBudget = 0
	f := newRelayFixture(t, settings)
	client := f.connect(t)
	f.stall(t, client)
	client.send(t, "slow")

	f.eventuallyCounted(t, "wsgw.relay.retry.budget.drops", 1)
	require.Equal(t, int64(1), f.count(t, "wsgw.relay.retries"), "the first retry of the window")
	require.Zero(t, f.count(t, "wsgw.relay.retry.exhaustions"))
}

// newBreakableAppClient returns an HTTP client for the gateway's requests to the app. It opens a connection for each
// request, and gets the error of failDial instead while the returned flag is set.
func newBreakableAppClient(failDial func(ctx context.Context) error) (*http.Client, *atomic.Bool) {
	var broken atomic.Bool
	return &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if broken.Load() {
				return nil, failDial(ctx)
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}}, &broken
}

// A timeout while the HTTP connection to the app is being established is retried, too.
func TestRelayTimeoutInTheConnectPhase(t *testing.T) {
	httpClient, breakDialing := newBreakableAppClient(func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	f := newRelayFixtureWithClient(t, timingOutSettings(1), httpClient)
	client := f.connect(t)
	breakDialing.Store(true)
	client.send(t, "never arrives")

	f.eventuallyCounted(t, "wsgw.relay.retry.exhaustions", 1)
	require.Equal(t, map[string]int64{"connect": 2}, f.metric(t, "wsgw.relay.latency", "phase"))
	require.Empty(t, f.arrived)
}

// A relay that doesn't reach the app is a failure, not a timeout: it isn't retried, and the connection stays open.
func TestRelayTheAppIsUnreachable(t *testing.T) {
	httpClient, breakDialing := newBreakableAppClient(func(context.Context) error { return errors.New("connection refused") })
	f := newRelayFixtureWithClient(t, testRelaySettings(), httpClient)
	client := f.connect(t)
	breakDialing.Store(true)
	client.send(t, "lost")

	require.Eventually(t, func() bool { return f.metric(t, "wsgw.relay.failures", "reason")["unreachable"] == 1 }, 2*time.Second, 5*time.Millisecond)
	require.Zero(t, f.count(t, "wsgw.relay.retries"))
	require.Empty(t, f.metric(t, "wsgw.relay.latency", "phase"))

	breakDialing.Store(false)
	client.send(t, "delivered")
	require.Equal(t, "delivered", receive(t, f.handled))
}

// The app's refusal is counted by its status class: 4xx, 5xx or other. It is neither retried nor timed, and the client
// doesn't hear of it.
func TestRelayRefusedByTheApp(t *testing.T) {
	for status, reason := range map[int]string{400: "4xx", 503: "5xx", 304: "other"} {
		t.Run(reason, func(t *testing.T) {
			f := newRelayFixture(t, testRelaySettings())
			f.status.Store(int64(status))
			client := f.connect(t)
			client.send(t, "refused")

			require.Eventually(t, func() bool {
				return fmt.Sprint(f.metric(t, "wsgw.relay.failures", "reason")) == fmt.Sprint(map[string]int64{reason: 1})
			}, 2*time.Second, 5*time.Millisecond)
			require.Equal(t, int64(1), f.count(t, "wsgw.relay.attempts"))
			require.Empty(t, f.metric(t, "wsgw.relay.latency", "phase"))

			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			_, msg, err := client.Read(ctx)
			require.ErrorIs(t, err, context.DeadlineExceeded, "the client received %q", msg)
		})
	}
}
