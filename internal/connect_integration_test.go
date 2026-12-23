package wsgw_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"wsgw/internal/config"
	"wsgw/internal/contract"

	"github.com/stretchr/testify/require"
)

// connectSettings are the default ones, but with a short wait for the app, and few timeouts allowed.
func connectSettings() config.ConnectSettings {
	settings := config.DefaultConnectSettings
	settings.ConnectFailurePreemptThreshold = 2
	settings.ConnectWaitTimeout = 100 * time.Millisecond
	return settings
}

// connectFixture is a gateway with an app behind it, both on real HTTP servers. The app has only the connect endpoint.
type connectFixture struct {
	gateway  *httptest.Server
	appCalls atomic.Int64
	metrics  metrics
}

func newConnectFixture(t *testing.T, settings config.ConnectSettings, app http.HandlerFunc) *connectFixture {
	return newConnectFixtureWithClient(t, settings, app, &http.Client{})
}

// newConnectFixtureWithClient returns a fixture whose gateway calls the app with httpClient.
func newConnectFixtureWithClient(t *testing.T, settings config.ConnectSettings, app http.HandlerFunc, httpClient *http.Client) *connectFixture {
	f := &connectFixture{metrics: collectMetrics(t)}
	appServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.appCalls.Add(1)
		app(w, r)
	}))
	t.Cleanup(appServer.Close)
	configuration := defaultConfiguration(appServer.URL)
	configuration.Connect = settings
	f.gateway = startGateway(t, configuration, httpClient)
	// Cleanups run last first: this ends the gateway's calls to a slow app, so that the gateway can shut down.
	t.Cleanup(appServer.CloseClientConnections)
	return f
}

// connect asks for a connection, but not for a WebSocket: it is only for connects that the gateway refuses.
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

// An app that doesn't answer within the connect-wait timeout makes the gateway answer 504. The wait is a latency
// sample, and a timeout in the response phase.
func TestConnectTheAppDoesntAnswerInTime(t *testing.T) {
	f := newConnectFixture(t, connectSettings(), slowApp(t, time.Minute))

	start := time.Now()
	response := f.connect(t)
	require.Equal(t, http.StatusGatewayTimeout, response.StatusCode)
	require.Less(t, time.Since(start), time.Second)

	require.Equal(t, int64(1), f.metrics.count(t, "wsgw.connect.latency"))
	require.Equal(t, map[string]int64{"response": 1}, f.metrics.byTag(t, "wsgw.connect.timeouts", "phase"))

	// A push would wait for a connection that is still being established.
	client := http.Client{Timeout: time.Second}
	push, err := client.Post(f.gateway.URL+contract.MessagePath+"/conn-1", "", strings.NewReader("too late"))
	require.NoError(t, err)
	push.Body.Close()
	require.Equal(t, http.StatusGone, push.StatusCode, "the connection is removed")
}

// A connection to the app that isn't established within the connect-wait timeout is a timeout in the connect phase.
func TestConnectTheAppCantBeReachedInTime(t *testing.T) {
	httpClient := &http.Client{Transport: &http.Transport{
		// A dial that never completes, as to a blackholed address
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}}
	f := newConnectFixtureWithClient(t, connectSettings(), slowApp(t, 0), httpClient)

	require.Equal(t, http.StatusGatewayTimeout, f.connect(t).StatusCode)
	require.Equal(t, map[string]int64{"connect": 1}, f.metrics.byTag(t, "wsgw.connect.timeouts", "phase"))
	require.Zero(t, f.appCalls.Load())
}

// More timeouts than the threshold within the window make the gateway shed new connections with 503, without asking
// the app, and with the jittered remaining hold-down as Retry-After.
func TestConnectTimeoutsShedNewConnections(t *testing.T) {
	f := newConnectFixture(t, connectSettings(), slowApp(t, time.Minute))
	for range connectSettings().ConnectFailurePreemptThreshold + 1 {
		require.Equal(t, http.StatusGatewayTimeout, f.connect(t).StatusCode)
	}
	appCalls := f.appCalls.Load()

	response := f.connect(t)
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
	holdDown := int(connectSettings().ConnectPreemptHoldDown.Seconds())
	requireRetryAfterWithin(t, response, holdDown/2, holdDown)
	require.Equal(t, appCalls, f.appCalls.Load(), "a shed connect doesn't reach the app")
}

// An app that can't be reached at all is no timeout: 502, no latency sample, and nothing for the breaker.
func TestConnectTheAppIsUnreachable(t *testing.T) {
	refusingClient := &http.Client{Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("connection refused") },
	}}
	f := newConnectFixtureWithClient(t, connectSettings(), slowApp(t, 0), refusingClient)

	for range connectSettings().ConnectFailurePreemptThreshold + 2 {
		require.Equal(t, http.StatusBadGateway, f.connect(t).StatusCode)
	}
	require.Zero(t, f.metrics.count(t, "wsgw.connect.latency"))
	require.Empty(t, f.metrics.byTag(t, "wsgw.connect.timeouts", "phase"))
}

// Above MaxInFlightConnects, a connect is refused with 503. Its Retry-After is the default hold-down, jittered, as long
// as there is no connect latency to estimate it from.
func TestConnectAboveTheInFlightBound(t *testing.T) {
	settings := connectSettings()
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
	require.Equal(t, int64(1), f.metrics.count(t, "wsgw.connect.inflight"))

	response := f.connect(t)
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
	holdDown := int(settings.DefaultAdmissionHoldDown.Seconds())
	requireRetryAfterWithin(t, response, holdDown/2, holdDown)
	require.Equal(t, int64(1), f.appCalls.Load(), "the refused connect doesn't reach the app")
	require.Equal(t, int64(1), f.metrics.count(t, "wsgw.connect.inflight"), "the refused connect doesn't stay in flight")
}

// A registration timeout is an establishment that failed: it counts towards shedding new connections, as a connect
// timeout does.
func TestRegistrationTimeoutsShedNewConnections(t *testing.T) {
	pushStatuses := make(chan int, 10)
	var gatewayUrl string
	// The app pushes to each connection before accepting it, and accepts it once the push has given up waiting.
	appServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response, err := http.Post(gatewayUrl+contract.MessagePath+"/"+path.Base(r.URL.Path), "", strings.NewReader("too early"))
		if err == nil {
			response.Body.Close()
			pushStatuses <- response.StatusCode
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(appServer.Close)
	f := &connectFixture{metrics: collectMetrics(t)}
	configuration := defaultConfiguration(appServer.URL)
	configuration.Connect.ConnectFailurePreemptThreshold = 2
	configuration.Push.RegistrationWaitTimeout = 10 * time.Millisecond
	f.gateway = startGateway(t, configuration, &http.Client{})
	gatewayUrl = f.gateway.URL

	for range configuration.Connect.ConnectFailurePreemptThreshold + 1 {
		require.Equal(t, http.StatusUpgradeRequired, f.connect(t).StatusCode, "accepted by the app, but not a WebSocket")
		require.Equal(t, http.StatusGone, <-pushStatuses)
	}
	require.Empty(t, f.metrics.byTag(t, "wsgw.connect.timeouts", "phase"), "the app has answered every connect in time")

	require.Equal(t, http.StatusServiceUnavailable, f.connect(t).StatusCode)
}
