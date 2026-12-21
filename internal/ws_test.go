package wsgw

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// stalledClient stands for a client that doesn't read: every write blocks until its context ends.
type stalledClient struct{}

func (stalledClient) Close() error { return nil }

func (stalledClient) Write(ctx context.Context, _ string) error {
	<-ctx.Done()
	return ctx.Err()
}

func (stalledClient) Read(ctx context.Context) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

// startConnection runs a connection's message loop until the test ends, and returns the loop's result.
func startConnection(t *testing.T, ws *wsConnections, connId ConnectionID) <-chan error {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	result := make(chan error, 1)
	go func() {
		result <- ws.processMessages(ctx, connId, stalledClient{}, func(context.Context, string) error { return nil })
	}()
	require.Eventually(t, func() bool {
		_, err := ws.getConnection(connId)
		return err == nil
	}, time.Second, time.Millisecond)
	return result
}

func newTestEngine(ws *wsConnections) *gin.Engine {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.POST(fmt.Sprintf("%s/:%s", MessagePath, connIdPathParamName), pushHandler(ws, 1024))
	engine.POST(fmt.Sprintf("%s/:%s", DisconnectPath, connIdPathParamName), disconnectHandler(ws))
	return engine
}

func post(engine *gin.Engine, path string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, path, strings.NewReader("hello")))
	return recorder
}

// When the connection's queue is full, a push is refused with 503, and Retry-After, which the contract requires for
// every 503.
func TestPushToAFullQueue(t *testing.T) {
	ws := newWsConnections()
	connId := ConnectionID("stalled")
	startConnection(t, ws, connId)
	engine := newTestEngine(ws)
	path := fmt.Sprintf("%s/%s", MessagePath, connId)

	// The loop takes one push and blocks writing it, and the queue holds connectionMessageBuffer more.
	var answer *httptest.ResponseRecorder
	accepted := 0
	for range ws.connectionMessageBuffer + 2 {
		answer = post(engine, path)
		if answer.Code != http.StatusNoContent {
			break
		}
		accepted++
	}

	require.GreaterOrEqual(t, accepted, ws.connectionMessageBuffer)
	require.Equal(t, http.StatusServiceUnavailable, answer.Code)
	require.Equal(t, "1", answer.Header().Get("Retry-After"))
}

func TestPushToAnUnknownConnection(t *testing.T) {
	engine := newTestEngine(newWsConnections())

	require.Equal(t, http.StatusNotFound, post(engine, fmt.Sprintf("%s/%s", MessagePath, "unknown")).Code)
}

// The app's disconnect request ends the connection's loop without an error, so that the WebSocket is closed normally.
func TestDisconnectEndsTheConnection(t *testing.T) {
	ws := newWsConnections()
	connId := ConnectionID("to-close")
	result := startConnection(t, ws, connId)

	require.Equal(t, http.StatusNoContent, post(newTestEngine(ws), fmt.Sprintf("%s/%s", DisconnectPath, connId)).Code)

	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("the connection's loop didn't end")
	}
	_, err := ws.getConnection(connId)
	require.ErrorIs(t, err, errConnectionNotFound)
}

func TestRetryAfterSeconds(t *testing.T) {
	require.Equal(t, "1", retryAfterSeconds(0))
	require.Equal(t, "1", retryAfterSeconds(time.Second))
	require.Equal(t, "2", retryAfterSeconds(1500*time.Millisecond))
}
