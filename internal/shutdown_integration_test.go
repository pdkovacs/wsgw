package wsgw_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	wsgw "wsgw/internal"
	"wsgw/internal/config"
	"wsgw/internal/contract"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

// The counterpart of ShutdownIT in wsgw-jakarta.

// gate holds back whoever waits at it, until it is closed. A nil gate holds nobody back.
type gate chan struct{}

// shutdownFixture is a gateway that can be stopped, with an app behind it. The app accepts every connection.
type shutdownFixture struct {
	// beforeAccepting and beforeHandling hold back the app's answers to connects and messages. To be set before start.
	beforeAccepting gate
	beforeHandling  gate

	address string
	stop    func(context.Context) error
	metrics metrics

	// asked gets the ids of the connections that the app is asked to accept, before beforeAccepting.
	asked chan string
	// arrived gets the messages that have reached the app, before beforeHandling.
	arrived chan string
	// handled gets the messages that the app has handled, and "disconnected conn-1" for a disconnect notification.
	handled chan string
}

func (f *shutdownFixture) start(t *testing.T) {
	f.metrics = collectMetrics(t)
	f.asked = make(chan string, 100)
	f.arrived = make(chan string, 100)
	f.handled = make(chan string, 100)

	// The app's answers that are still held back are given up when the test ends: closing the app waits for them.
	testEnded := make(chan struct{})
	pass := func(g gate) {
		if g == nil {
			return
		}
		select {
		case <-g:
		case <-testEnded:
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/connect/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.asked <- r.PathValue("id")
		pass(f.beforeAccepting)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /ws/message/{id}", func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.arrived <- string(body)
		pass(f.beforeHandling)
		f.handled <- string(body)
	})
	mux.HandleFunc("POST /ws/disconnected/{id}", func(_ http.ResponseWriter, r *http.Request) {
		f.handled <- disconnectedNotice + " " + r.PathValue("id")
	})
	app := httptest.NewServer(mux)
	t.Cleanup(app.Close)
	t.Cleanup(func() { close(testEnded) })

	var lastId atomic.Int64
	configuration := defaultConfiguration(app.URL)
	server := wsgw.NewServer(configuration, func(context.Context) contract.ConnectionID {
		return contract.ConnectionID(fmt.Sprintf("conn-%d", lastId.Add(1)))
	})
	serverCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ready := make(chan struct{})
	go func() {
		_ = server.SetupAndStart(serverCtx, configuration, func(_ context.Context, port int, stop func(context.Context) error) {
			f.address = fmt.Sprintf("localhost:%d", port)
			f.stop = stop
			close(ready)
		})
	}()
	receive(t, ready)
}

// stopInBackground stops the gateway with the time limit, and returns what stop will return.
func (f *shutdownFixture) stopInBackground(t *testing.T, limit time.Duration) <-chan error {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	t.Cleanup(cancel)
	stopped := make(chan error, 1)
	go func() { stopped <- f.stop(ctx) }()
	return stopped
}

// shutdownClient is a client that notes what it gets from the gateway, once startReading has been called.
type shutdownClient struct {
	*websocket.Conn
	id string
	// messages has the messages received. To be read only after closed got its value.
	messages []string
	// closed gets the status that the gateway closes the WebSocket with, or -1 if it ends without a close frame.
	closed chan websocket.StatusCode
}

// connect connects a client that doesn't read yet.
func (f *shutdownFixture) connect() (*shutdownClient, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, response, err := websocket.Dial(ctx, "ws://"+f.address+contract.ConnectPath, nil)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(-1)
	return &shutdownClient{
		Conn:   conn,
		id:     response.Header.Get(contract.ConnectionIDHeaderKey),
		closed: make(chan websocket.StatusCode, 1),
	}, nil
}

// startReading makes the client read until the WebSocket ends, so that it also answers a close frame. To be called once.
func (c *shutdownClient) startReading() {
	go func() {
		for {
			_, msg, err := c.Read(context.Background())
			if err != nil {
				c.closed <- websocket.CloseStatus(err)
				return
			}
			c.messages = append(c.messages, string(msg))
		}
	}()
}

// connectAndRead connects a client that reads all the time.
func (f *shutdownFixture) connectAndRead() (*shutdownClient, error) {
	client, err := f.connect()
	if err != nil {
		return nil, err
	}
	client.startReading()
	return client, nil
}

func (f *shutdownFixture) mustConnectAndRead(t *testing.T) *shutdownClient {
	client, err := f.connectAndRead()
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.CloseNow() })
	return client
}

func (c *shutdownClient) send(t *testing.T, msg string) {
	require.NoError(t, c.Write(context.Background(), websocket.MessageText, []byte(msg)))
}

// connectAttempt is the outcome of connecting: a client or an error.
type connectAttempt struct {
	client *shutdownClient
	err    error
}

// connectAndReadInBackground connects a client, and returns what will get the outcome.
func (f *shutdownFixture) connectAndReadInBackground() <-chan connectAttempt {
	connected := make(chan connectAttempt, 1)
	go func() {
		client, err := f.connectAndRead()
		connected <- connectAttempt{client, err}
	}()
	return connected
}

// push sends the message to the connection in the background. The returned channel gets the HTTP status of the gateway's
// answer, or the error if there is none.
func (f *shutdownFixture) push(connId string, msg string) <-chan any {
	answered := make(chan any, 1)
	go func() {
		// A connection for each push: http.Server.Shutdown would wait 5 s for one that was opened, but never used.
		httpClient := http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		response, err := httpClient.Post("http://"+f.address+contract.MessagePath+"/"+connId, "text/plain", strings.NewReader(msg))
		if err != nil {
			answered <- err
			return
		}
		response.Body.Close()
		answered <- response.StatusCode
	}()
	return answered
}

// pushUntilStuck pushes large messages to a client that doesn't read, until the gateway can't write one: the socket
// buffers are full. It returns all the messages, and the answer to come to the last one, which is still in progress.
func (f *shutdownFixture) pushUntilStuck(t *testing.T, client *shutdownClient) (messages []string, pushInProgress <-chan any) {
	padding := strings.Repeat("x", config.DefaultMaxPushBytes-10)
	for i := range 1000 {
		msg := fmt.Sprintf("%d %s", i, padding)
		messages = append(messages, msg)
		answered := f.push(client.id, msg)
		select {
		case answer := <-answered:
			require.Equal(t, http.StatusNoContent, answer)
		case <-time.After(200 * time.Millisecond):
			return messages, answered
		}
	}
	t.Fatal("the gateway could write all the messages")
	return nil, nil
}

// requireNoNewConnections waits until nothing listens on the gateway's port any more.
func (f *shutdownFixture) requireNoNewConnections(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", f.address)
		if err == nil {
			conn.Close()
		}
		return err != nil
	}, 2*time.Second, 5*time.Millisecond, "the gateway still takes connections")
}

func requireStillRunning(t *testing.T, stopped <-chan error) {
	t.Helper()
	select {
	case err := <-stopped:
		t.Fatalf("the shutdown didn't wait: it returned %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}

// All clients are told that the gateway goes away, and the app is notified for each before the shutdown ends.
func TestShutdownClosesTheConnections(t *testing.T) {
	f := &shutdownFixture{}
	f.start(t)
	clients := []*shutdownClient{f.mustConnectAndRead(t), f.mustConnectAndRead(t), f.mustConnectAndRead(t)}

	stopped := f.stopInBackground(t, 10*time.Second)

	expected := []string{}
	for _, client := range clients {
		require.Equal(t, websocket.StatusGoingAway, receive(t, client.closed))
		expected = append(expected, disconnectedNotice+" "+client.id)
	}
	require.NoError(t, receive(t, stopped))
	require.Len(t, f.handled, len(clients), "the shutdown ended before the app was notified")
	notified := []string{}
	for range clients {
		notified = append(notified, <-f.handled)
	}
	require.ElementsMatch(t, expected, notified)
}

// The app has received a message from the client, but hasn't answered it yet, when the shutdown starts. The gateway
// closes the client's WebSocket without waiting for the answer. The shutdown itself does wait: the app still gets the
// messages left in the relay buffer, and then the disconnect notification.
func TestShutdownWaitsForAStalledRelay(t *testing.T) {
	f := &shutdownFixture{beforeHandling: make(gate)}
	f.start(t)
	client := f.mustConnectAndRead(t)
	client.send(t, "1")
	client.send(t, "2")
	require.Equal(t, "1", receive(t, f.arrived))
	// "2" is in the relay buffer: otherwise, closing the WebSocket could discard it.
	require.Eventually(t, func() bool {
		return f.metrics.byTag(t, "wsgw.relay.buffer.connections", "fill")["low"] == 1
	}, 2*time.Second, 5*time.Millisecond, "the second message isn't buffered")

	stopped := f.stopInBackground(t, 10*time.Second)
	require.Equal(t, websocket.StatusGoingAway, receive(t, client.closed))
	requireStillRunning(t, stopped)
	require.Empty(t, f.handled)

	close(f.beforeHandling)
	require.NoError(t, receive(t, stopped))
	require.Len(t, f.handled, 3, "the shutdown ended before the app got everything")
	require.Equal(t, "1", receive(t, f.handled))
	require.Equal(t, "2", receive(t, f.handled))
	require.Equal(t, disconnectedNotice+" "+client.id, receive(t, f.handled))
}

// A message on its way to a slow client when the shutdown starts is still delivered, if the client reads it in time. The
// client is told only then that the gateway goes away.
func TestShutdownWaitsForAPushInProgress(t *testing.T) {
	f := &shutdownFixture{}
	f.start(t)
	client, err := f.connect()
	require.NoError(t, err)
	defer client.CloseNow()
	messages, pushInProgress := f.pushUntilStuck(t, client)

	stopped := f.stopInBackground(t, 10*time.Second)
	requireStillRunning(t, stopped)
	require.Empty(t, pushInProgress)

	client.startReading()
	require.Equal(t, http.StatusNoContent, receive(t, pushInProgress))
	require.Equal(t, websocket.StatusGoingAway, receive(t, client.closed))
	// Not with Equal: it would print megabytes.
	require.True(t, slices.Equal(messages, client.messages), "sent %d messages, received %d", len(messages), len(client.messages))
	require.NoError(t, receive(t, stopped))
}

// An app that never answers can't hold up the shutdown for longer than the time limit. The client is told all the same.
func TestShutdownEndsAtTheTimeLimit(t *testing.T) {
	const limit = 300 * time.Millisecond
	f := &shutdownFixture{beforeHandling: make(gate)}
	f.start(t)
	client := f.mustConnectAndRead(t)
	client.send(t, "1")
	receive(t, f.arrived)

	start := time.Now()
	stopped := f.stopInBackground(t, limit)
	require.Equal(t, websocket.StatusGoingAway, receive(t, client.closed))
	require.ErrorIs(t, receive(t, stopped), context.DeadlineExceeded)
	require.GreaterOrEqual(t, time.Since(start), limit)
	require.Empty(t, f.handled)
}

// A connection that the app accepts only after the shutdown has started is closed as soon as it opens, and the app is
// notified. No new ones are taken in the meantime.
func TestShutdownClosesAConnectionBeingEstablished(t *testing.T) {
	f := &shutdownFixture{beforeAccepting: make(gate)}
	f.start(t)
	connected := f.connectAndReadInBackground()
	id := receive(t, f.asked)

	stopped := f.stopInBackground(t, 10*time.Second)
	f.requireNoNewConnections(t)
	requireStillRunning(t, stopped)

	close(f.beforeAccepting)
	attempt := receive(t, connected)
	require.NoError(t, attempt.err)
	defer attempt.client.CloseNow()
	require.Equal(t, websocket.StatusGoingAway, receive(t, attempt.client.closed))
	require.NoError(t, receive(t, stopped))
	require.Len(t, f.handled, 1, "the shutdown ended before the app was notified")
	require.Equal(t, disconnectedNotice+" "+id, receive(t, f.handled))
}
