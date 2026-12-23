package wsgw

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
	"wsgw/internal/appclient"
	"wsgw/internal/config"
	"wsgw/internal/contract"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

var testConnectSettings = config.ConnectSettings{
	MaxInFlightConnects:            100,
	DefaultAdmissionHoldDown:       10 * time.Second,
	ConnectFailureCountWindow:      30 * time.Second,
	ConnectFailurePreemptThreshold: 2,
	ConnectPreemptHoldDown:         30 * time.Second,
	ConnectWaitTimeout:             100 * time.Millisecond,
}

// connectFixture is a gateway with an app behind it, both on real HTTP servers. The gateway's /connect can only be
// refused here: the client doesn't ask for a WebSocket.
type connectFixture struct {
	gateway   *httptest.Server
	appCalls  atomic.Int64
	admission *connectAdmission
	ws        *wsConnections
}

func newConnectFixture(t *testing.T, settings config.ConnectSettings, app http.HandlerFunc) *connectFixture {
	return newConnectFixtureWithClient(t, settings, app, &http.Client{})
}

// newConnectFixtureWithClient returns a fixture whose gateway calls the app with httpClient.
func newConnectFixtureWithClient(t *testing.T, settings config.ConnectSettings, app http.HandlerFunc, httpClient *http.Client) *connectFixture {
	f := &connectFixture{
		admission: newConnectAdmission(settings),
		ws:        newTestConnections(testSettings),
	}
	f.ws.onRegistrationTimeout = f.admission.establishmentFailed

	appServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.appCalls.Add(1)
		app(w, r)
	}))
	t.Cleanup(appServer.Close)
	f.gateway = newGateway(t, appServer.URL, httpClient, f)
	// Cleanups run last first: this ends the gateway's calls to a slow app, so that the gateway can shut down.
	t.Cleanup(appServer.CloseClientConnections)
	return f
}

func newGateway(t *testing.T, appUrl string, httpClient *http.Client, f *connectFixture) *httptest.Server {
	var lastId atomic.Int64
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	app := appclient.New(appUrl, httpClient)
	engine.GET(contract.ConnectPath, connectHandler(app, f.ws, f.admission, newRelays(config.DefaultRelaySettings, app), "", func(context.Context) contract.ConnectionID {
		return contract.ConnectionID(fmt.Sprintf("conn-%d", lastId.Add(1)))
	}, false))
	gateway := httptest.NewServer(engine)
	t.Cleanup(gateway.Close)
	return gateway
}

func (f *connectFixture) connect(t *testing.T) *http.Response {
	client := http.Client{Timeout: 5 * time.Second}
	response, err := client.Get(f.gateway.URL + contract.ConnectPath)
	require.NoError(t, err)
	response.Body.Close()
	return response
}

// slowApp answers after delay, or when the test ends.
func slowApp(t *testing.T, delay time.Duration) http.HandlerFunc {
	testDone := make(chan struct{})
	t.Cleanup(func() { close(testDone) })
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(delay):
		case <-testDone:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func requireRetryAfterWithin(t *testing.T, response *http.Response, low, high int) {
	retryAfter, err := strconv.Atoi(response.Header.Get("Retry-After"))
	require.NoError(t, err, "Retry-After: %q", response.Header.Get("Retry-After"))
	require.GreaterOrEqual(t, retryAfter, low)
	require.LessOrEqual(t, retryAfter, high)
}

// withMetricReader makes the meters created from here on readable by the test.
func withMetricReader(t *testing.T) *sdkmetric.ManualReader {
	reader := sdkmetric.NewManualReader()
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(previous) })
	return reader
}

func timeoutsByPhase(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &collected))
	byPhase := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "wsgw.connect.timeouts" {
				continue
			}
			for _, point := range m.Data.(metricdata.Sum[int64]).DataPoints {
				phase, _ := point.Attributes.Value("phase")
				byPhase[phase.AsString()] += point.Value
			}
		}
	}
	return byPhase
}

// An app that doesn't answer within the connect-wait timeout makes the gateway answer 504. The wait is a latency
// sample, and a timeout in the response phase.
func TestConnectTheAppDoesntAnswerInTime(t *testing.T) {
	reader := withMetricReader(t)
	f := newConnectFixture(t, testConnectSettings, slowApp(t, time.Minute))

	start := time.Now()
	response := f.connect(t)
	require.Equal(t, http.StatusGatewayTimeout, response.StatusCode)
	require.Less(t, time.Since(start), time.Second)

	require.GreaterOrEqual(t, f.admission.latency.quantile(1), testConnectSettings.ConnectWaitTimeout)
	require.Equal(t, map[string]int64{"response": 1}, timeoutsByPhase(t, reader))
	_, found := f.ws.getConnection("conn-1")
	require.False(t, found, "the connection is removed")
}

// A connection to the app that isn't established within the connect-wait timeout is a timeout in the connect phase.
func TestConnectTheAppCantBeReachedInTime(t *testing.T) {
	reader := withMetricReader(t)
	httpClient := &http.Client{Transport: &http.Transport{
		// A dial that never completes, as to a blackholed address
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}}
	f := newConnectFixtureWithClient(t, testConnectSettings, slowApp(t, 0), httpClient)

	require.Equal(t, http.StatusGatewayTimeout, f.connect(t).StatusCode)
	require.Equal(t, map[string]int64{"connect": 1}, timeoutsByPhase(t, reader))
	require.Zero(t, f.appCalls.Load())
}

// More timeouts than the threshold within the window make the gateway shed new connections with 503, without asking
// the app, and with the jittered remaining hold-down as Retry-After.
func TestConnectTimeoutsShedNewConnections(t *testing.T) {
	f := newConnectFixture(t, testConnectSettings, slowApp(t, time.Minute))
	for range testConnectSettings.ConnectFailurePreemptThreshold + 1 {
		require.Equal(t, http.StatusGatewayTimeout, f.connect(t).StatusCode)
	}
	appCalls := f.appCalls.Load()

	response := f.connect(t)
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
	holdDown := int(testConnectSettings.ConnectPreemptHoldDown.Seconds())
	requireRetryAfterWithin(t, response, holdDown/2, holdDown)
	require.Equal(t, appCalls, f.appCalls.Load(), "a shed connect doesn't reach the app")
}

// An app that can't be reached at all is no timeout: 502, no latency sample, and nothing for the breaker.
func TestConnectTheAppIsUnreachable(t *testing.T) {
	f := &connectFixture{admission: newConnectAdmission(testConnectSettings), ws: newTestConnections(testSettings)}
	closedApp := httptest.NewServer(http.NotFoundHandler())
	closedApp.Close()
	f.gateway = newGateway(t, closedApp.URL, &http.Client{}, f)

	for range testConnectSettings.ConnectFailurePreemptThreshold + 2 {
		require.Equal(t, http.StatusBadGateway, f.connect(t).StatusCode)
	}
	require.Zero(t, f.admission.latency.quantile(1))
}

// Above MaxInFlightConnects, a connect is refused with 503. Its Retry-After is the default hold-down, jittered, as long
// as there is no connect latency to estimate it from.
func TestConnectAboveTheInFlightBound(t *testing.T) {
	settings := testConnectSettings
	settings.MaxInFlightConnects = 1
	settings.ConnectWaitTimeout = time.Minute
	f := newConnectFixture(t, settings, slowApp(t, time.Minute))

	// The first connect takes the only slot, and keeps it: the app doesn't answer.
	go func() {
		client := http.Client{}
		response, err := client.Get(f.gateway.URL + contract.ConnectPath)
		if err == nil {
			response.Body.Close()
		}
	}()
	// Wait until the first connect has reached the app. It is in flight then, too.
	require.Eventually(t, func() bool { return f.appCalls.Load() == 1 }, time.Second, time.Millisecond)
	require.Equal(t, int64(1), f.admission.inFlight.Load())

	response := f.connect(t)
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
	holdDown := int(settings.DefaultAdmissionHoldDown.Seconds())
	requireRetryAfterWithin(t, response, holdDown/2, holdDown)
	require.Equal(t, int64(1), f.appCalls.Load(), "the refused connect doesn't reach the app")
	require.Equal(t, int64(1), f.admission.inFlight.Load(), "the refused connect doesn't stay in flight")
}

// With recent connect latencies, the in-flight bound's Retry-After is their 0.9 quantile, jittered, and at least 1 s.
func TestAdmissionRetryAfterFollowsTheLatency(t *testing.T) {
	admission := newConnectAdmission(testConnectSettings)
	admission.jitter = func() float64 { return 1 }
	for range 100 {
		admission.latency.record(4 * time.Second)
	}
	require.Equal(t, "4", admission.admissionRetryAfter())

	admission.jitter = func() float64 { return 0 }
	require.Equal(t, "2", admission.admissionRetryAfter())

	fast := newConnectAdmission(testConnectSettings)
	fast.latency.record(time.Millisecond)
	require.Equal(t, "1", fast.admissionRetryAfter())
}

// A registration timeout is an establishment that failed: it counts towards shedding new connections, as a connect
// timeout does.
func TestRegistrationTimeoutsShedNewConnections(t *testing.T) {
	f := newConnectFixture(t, testConnectSettings, slowApp(t, 0))
	settings := testSettings
	settings.RegistrationWaitTimeout = 10 * time.Millisecond
	f.ws.settings = settings
	engine := newTestEngine(f.ws)

	for i := range testConnectSettings.ConnectFailurePreemptThreshold + 1 {
		connId := contract.ConnectionID(fmt.Sprintf("never-registered-%d", i))
		f.ws.register(connId)
		require.Equal(t, http.StatusGone, post(engine, pushPath(connId)).Code)
	}

	require.Equal(t, http.StatusServiceUnavailable, f.connect(t).StatusCode)
}
