package wsgw

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
	"wsgw/internal/appclient"
	"wsgw/internal/config"
	"wsgw/internal/contract"
	"wsgw/test/metricstest"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// fakeClient stands for a client's WebSocket. It never sends anything. Its writes go to written, unless blocked: then
// they wait until unblock is closed. With writeErr set, they fail.
type fakeClient struct {
	written  chan string
	blocked  bool
	unblock  chan struct{}
	writeErr error
}

func newFakeClient() *fakeClient {
	return &fakeClient{written: make(chan string, 16), unblock: make(chan struct{})}
}

// stalled is a client that doesn't read: its writes block until the test ends.
func stalled(t *testing.T) *fakeClient {
	client := newFakeClient()
	client.blocked = true
	t.Cleanup(func() { close(client.unblock) })
	return client
}

func (c *fakeClient) Close() error { return nil }

func (c *fakeClient) Write(ctx context.Context, msg string) error {
	if c.blocked {
		select {
		case <-c.unblock:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if c.writeErr != nil {
		return c.writeErr
	}
	c.written <- msg
	return nil
}

func (c *fakeClient) Read(ctx context.Context) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

var testSettings = config.PushSettings{
	RegistrationWaitTimeout:          time.Second,
	SendLockTimeout:                  50 * time.Millisecond,
	SendLockTimeoutCountWindow:       30 * time.Second,
	SendLockTimeoutsPreemptThreshold: 3,
	SendLockTimeoutPreemptHoldDown:   30 * time.Second,
}

func newTestConnections(settings config.PushSettings) *wsConnections {
	ws := newWsConnections(settings)
	ws.clientWriteTimeout = 5 * time.Second
	return ws
}

// open opens a registered connection, runs its message loop until the test ends, and returns the loop's result.
func open(t *testing.T, ws *wsConnections, conn *connection, client wsIO) <-chan error {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, ws.open(ctx, conn, client))
	relay := newRelays(config.DefaultRelaySettings, appclient.New("", &http.Client{})).newRelay(conn.id, nil)
	result := make(chan error, 1)
	go func() {
		result <- ws.processMessages(ctx, conn, relay)
	}()
	return result
}

// startConnection registers a connection and opens it.
func startConnection(t *testing.T, ws *wsConnections, connId contract.ConnectionID, client wsIO) (*connection, <-chan error) {
	conn, err := ws.register(connId)
	require.NoError(t, err)
	return conn, open(t, ws, conn, client)
}

func newTestEngine(ws *wsConnections) *gin.Engine {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.POST(fmt.Sprintf("%s/:%s", contract.MessagePath, contract.ConnIdPathParamName), pushHandler(ws, 1024, nil))
	engine.POST(fmt.Sprintf("%s/:%s", contract.DisconnectPath, contract.ConnIdPathParamName), disconnectHandler(ws, nil))
	return engine
}

func post(engine *gin.Engine, path string) *httptest.ResponseRecorder {
	return postWith(context.Background(), engine, path)
}

// postWith posts as an app that gives up when ctx is canceled.
func postWith(ctx context.Context, engine *gin.Engine, path string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader("hello")))
	return recorder
}

func pushPath(connId contract.ConnectionID) string {
	return fmt.Sprintf("%s/%s", contract.MessagePath, connId)
}

// postInBackground pushes without waiting for the answer, which the returned channel gets.
func postInBackground(engine *gin.Engine, path string) <-chan *httptest.ResponseRecorder {
	return postInBackgroundWith(context.Background(), engine, path)
}

func postInBackgroundWith(ctx context.Context, engine *gin.Engine, path string) <-chan *httptest.ResponseRecorder {
	answer := make(chan *httptest.ResponseRecorder, 1)
	go func() { answer <- postWith(ctx, engine, path) }()
	return answer
}

func receive[T any](t *testing.T, ch <-chan T) T {
	select {
	case value := <-ch:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("nothing received")
		panic("unreachable")
	}
}

// waitUntilHeld waits until a push holds the connection's send lock.
func waitUntilHeld(t *testing.T, conn *connection) {
	require.Eventually(t, func() bool { return len(conn.sendLock) == 1 }, time.Second, time.Millisecond)
}

// A push is answered once it is written to the client.
func TestPushIsWrittenBeforeTheAnswer(t *testing.T) {
	metrics := metricstest.Collect(t)
	ws := newTestConnections(testSettings)
	client := newFakeClient()
	startConnection(t, ws, "conn", client)

	require.Equal(t, http.StatusNoContent, post(newTestEngine(ws), pushPath("conn")).Code)
	select {
	case msg := <-client.written:
		require.Equal(t, "hello", msg)
	default:
		t.Fatal("answered before the message was written")
	}
	requirePushCounted(t, metrics, pushDelivered)
}

// A push that doesn't get the send lock within the send-lock timeout is refused with 429.
func TestPushWaitingTooLongForTheSendLock(t *testing.T) {
	metrics := metricstest.Collect(t)
	ws := newTestConnections(testSettings)
	conn, _ := startConnection(t, ws, "conn", stalled(t))
	engine := newTestEngine(ws)

	postInBackground(engine, pushPath("conn"))
	waitUntilHeld(t, conn)

	start := time.Now()
	answer := post(engine, pushPath("conn"))
	require.Equal(t, http.StatusTooManyRequests, answer.Code)
	require.GreaterOrEqual(t, time.Since(start), testSettings.SendLockTimeout)
	requirePushCounted(t, metrics, pushTimedOutOnSendLock) // the other one is still being written
}

// Once there are more send-lock timeouts than the threshold, the pushes to the connection are refused with 503 and a
// jittered Retry-After, at once, while the hold-down lasts.
func TestBreakerShedsThePushesToAConnection(t *testing.T) {
	metrics := metricstest.Collect(t)
	ws := newTestConnections(testSettings)
	conn, _ := startConnection(t, ws, "conn", stalled(t))
	engine := newTestEngine(ws)

	postInBackground(engine, pushPath("conn"))
	waitUntilHeld(t, conn)
	for range testSettings.SendLockTimeoutsPreemptThreshold + 1 {
		require.Equal(t, http.StatusTooManyRequests, post(engine, pushPath("conn")).Code)
	}

	start := time.Now()
	answer := post(engine, pushPath("conn"))
	require.Less(t, time.Since(start), testSettings.SendLockTimeout, "a shed push doesn't wait for the send lock")
	require.Equal(t, http.StatusServiceUnavailable, answer.Code)
	retryAfter, err := strconv.Atoi(answer.Header().Get("Retry-After"))
	require.NoError(t, err)
	holdDown := int(testSettings.SendLockTimeoutPreemptHoldDown.Seconds())
	require.GreaterOrEqual(t, retryAfter, holdDown/2)
	require.LessOrEqual(t, retryAfter, holdDown)
	require.Equal(t, map[string]int64{
		string(pushTimedOutOnSendLock): int64(testSettings.SendLockTimeoutsPreemptThreshold + 1),
		string(pushShed):               1,
	}, metrics.ByTag(t, "wsgw.push.attempts", "outcome"))
}

// The breaker is per connection: a stalled client costs only the pushes addressed to it.
func TestBreakerOfOneConnectionSparesTheOthers(t *testing.T) {
	ws := newTestConnections(testSettings)
	stalledConn, _ := startConnection(t, ws, "stalled", stalled(t))
	startConnection(t, ws, "healthy", newFakeClient())
	engine := newTestEngine(ws)

	postInBackground(engine, pushPath("stalled"))
	waitUntilHeld(t, stalledConn)
	for range testSettings.SendLockTimeoutsPreemptThreshold + 1 {
		post(engine, pushPath("stalled"))
	}
	require.Equal(t, http.StatusServiceUnavailable, post(engine, pushPath("stalled")).Code)

	require.Equal(t, http.StatusNoContent, post(engine, pushPath("healthy")).Code)
}

// waitUntilPushWaits waits until a push is waiting for the connection to open.
func waitUntilPushWaits(t *testing.T, conn *connection) {
	t.Helper()
	require.Eventually(t, func() bool {
		conn.state.mux.Lock()
		defer conn.state.mux.Unlock()
		return conn.state.pushWaited
	}, time.Second, time.Millisecond)
}

// A push that arrives before the WebSocket is accepted waits for it, and is delivered.
func TestPushWaitsForTheConnectionToOpen(t *testing.T) {
	ws := newTestConnections(testSettings)
	conn, err := ws.register("conn")
	require.NoError(t, err)
	answer := postInBackground(newTestEngine(ws), pushPath("conn"))
	waitUntilPushWaits(t, conn)

	client := newFakeClient()
	open(t, ws, conn, client)

	require.Equal(t, http.StatusNoContent, receive(t, answer).Code)
	require.Equal(t, "hello", receive(t, client.written))
}

// A push that waits longer than the registration-wait timeout gets 410, and so do the later ones. The connection is
// flagged: when the WebSocket is accepted at last, the connection can't be opened, so that it is closed with 1013.
func TestPushGivesUpWaitingForTheConnectionToOpen(t *testing.T) {
	metrics := metricstest.Collect(t)
	settings := testSettings
	settings.RegistrationWaitTimeout = 50 * time.Millisecond
	ws := newTestConnections(settings)
	engine := newTestEngine(ws)
	conn, err := ws.register("conn")
	require.NoError(t, err)

	require.Equal(t, http.StatusGone, post(engine, pushPath("conn")).Code)
	start := time.Now()
	require.Equal(t, http.StatusGone, post(engine, pushPath("conn")).Code)
	require.Less(t, time.Since(start), settings.RegistrationWaitTimeout, "a flagged connection is refused at once")
	require.Equal(t, map[string]int64{string(pushConnectionGone): 2}, metrics.ByTag(t, "wsgw.push.attempts", "outcome"))

	require.ErrorIs(t, ws.open(context.Background(), conn, newFakeClient()), errOpenedTooLate)
}

// A push waiting for a connection that the app refuses, or whose WebSocket can't be accepted, gets 410.
func TestPushToAConnectionRemovedBeforeItOpens(t *testing.T) {
	metrics := metricstest.Collect(t)
	ws := newTestConnections(testSettings)
	conn, err := ws.register("conn")
	require.NoError(t, err)
	answer := postInBackground(newTestEngine(ws), pushPath("conn"))
	waitUntilPushWaits(t, conn)

	ws.remove(conn)

	require.Equal(t, http.StatusGone, receive(t, answer).Code)
	requirePushCounted(t, metrics, pushConnectionGone)
	_, found := ws.getConnection("conn")
	require.False(t, found)
}

func TestPushToAnUnknownConnection(t *testing.T) {
	metrics := metricstest.Collect(t)
	engine := newTestEngine(newTestConnections(testSettings))

	require.Equal(t, http.StatusGone, post(engine, pushPath("unknown")).Code)
	requirePushCounted(t, metrics, pushConnectionGone)
}

// A push whose write fails gets 502, and the connection is closed.
func TestPushFailingToWrite(t *testing.T) {
	metrics := metricstest.Collect(t)
	ws := newTestConnections(testSettings)
	client := newFakeClient()
	client.writeErr = errors.New("broken pipe")
	_, result := startConnection(t, ws, "conn", client)

	require.Equal(t, http.StatusBadGateway, post(newTestEngine(ws), pushPath("conn")).Code)
	require.NoError(t, receive(t, result))
	requirePushCounted(t, metrics, pushWriteFailed)
}

// The error is also that of a context then, but not because the app stopped waiting.
func TestPushIsCountedAsWriteErrorWhenTheWriteTimesOut(t *testing.T) {
	metrics := metricstest.Collect(t)
	ws := newTestConnections(testSettings)
	ws.clientWriteTimeout = 20 * time.Millisecond
	startConnection(t, ws, "conn", stalled(t))

	require.Equal(t, http.StatusBadGateway, post(newTestEngine(ws), pushPath("conn")).Code)
	requirePushCounted(t, metrics, pushWriteFailed)
}

func TestPushIsCountedAsCanceledWhenTheAppGivesUpBeforeTheConnectionOpens(t *testing.T) {
	metrics := metricstest.Collect(t)
	ws := newTestConnections(testSettings)
	conn, err := ws.register("conn")
	require.NoError(t, err)

	// The app pushes, and gives up while the push waits for the connection to open.
	appCtx, appGivesUp := context.WithCancel(context.Background())
	answer := postInBackgroundWith(appCtx, newTestEngine(ws), pushPath("conn"))
	waitUntilPushWaits(t, conn)
	appGivesUp()

	receive(t, answer)
	requirePushCounted(t, metrics, pushCanceled)
}

func TestPushIsCountedAsCanceledWhenTheAppGivesUpBeforeThePreviousPushIsWritten(t *testing.T) {
	metrics := metricstest.Collect(t)
	settings := testSettings
	settings.SendLockTimeout = 10 * time.Second // the app gives up long before
	ws := newTestConnections(settings)
	conn, _ := startConnection(t, ws, "conn", stalled(t))
	engine := newTestEngine(ws)
	postInBackground(engine, pushPath("conn"))
	waitUntilHeld(t, conn)

	// The app pushes again, and gives up. It doesn't matter whether the push waits for the send lock by then.
	appCtx, appGivesUp := context.WithCancel(context.Background())
	answer := postInBackgroundWith(appCtx, engine, pushPath("conn"))
	appGivesUp()

	receive(t, answer)
	requirePushCounted(t, metrics, pushCanceled) // the previous one is still being written
}

// The app's disconnect request ends the connection's loop without an error, so that the WebSocket is closed normally.
func TestDisconnectEndsTheConnection(t *testing.T) {
	ws := newTestConnections(testSettings)
	_, result := startConnection(t, ws, "to-close", newFakeClient())

	require.Equal(t, http.StatusNoContent, post(newTestEngine(ws), fmt.Sprintf("%s/%s", contract.DisconnectPath, "to-close")).Code)

	require.NoError(t, receive(t, result))
	_, found := ws.getConnection("to-close")
	require.False(t, found)
}

func TestRetryAfterSeconds(t *testing.T) {
	require.Equal(t, "1", retryAfterSeconds(0))
	require.Equal(t, "1", retryAfterSeconds(time.Second))
	require.Equal(t, "2", retryAfterSeconds(1500*time.Millisecond))
}

// When the gateway stops, the connections in the registry are told why they end, and no new ones are taken.
func TestCloseAll(t *testing.T) {
	ws := newTestConnections(testSettings)
	_, result := startConnection(t, ws, "open", newFakeClient())
	connecting, err := ws.register("connecting")
	require.NoError(t, err)

	ws.closeAll()

	require.ErrorIs(t, receive(t, result), errGatewayStopping)
	require.ErrorIs(t, receive(t, open(t, ws, connecting, newFakeClient())), errGatewayStopping)
	_, err = ws.register("late")
	require.ErrorIs(t, err, errGatewayStopping)
}

// A connect that arrives when the gateway is stopping is refused with 503, and the app doesn't hear of it.
func TestConnectWhileStopping(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the app was called") }))
	defer app.Close()
	engine, ws := createWsgwRequestHandler(config.Config{
		Push:    testSettings,
		Connect: config.DefaultConnectSettings,
		Relay:   config.DefaultRelaySettings,
	}, appclient.New(app.URL, app.Client()), nil, func(context.Context) contract.ConnectionID { return "late" })
	ws.closeAll()

	answer := httptest.NewRecorder()
	engine.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, contract.ConnectPath, nil))

	require.Equal(t, http.StatusServiceUnavailable, answer.Code)
	require.Equal(t, "1", answer.Header().Get("Retry-After"))
}
