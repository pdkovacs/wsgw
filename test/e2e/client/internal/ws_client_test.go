package internal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

// The gateway logs a connection that ends without a close frame as an error.
func TestClosesTheWebSocketNormallyWhenTheRunEnds(t *testing.T) {
	const message = "hello"
	serverReadErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			serverReadErr <- err
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if err := conn.Write(r.Context(), websocket.MessageText, []byte(message)); err != nil {
			serverReadErr <- err
			return
		}
		_, _, err = conn.Read(r.Context())
		serverReadErr <- err
	}))
	defer server.Close()

	runCtx, endRun := context.WithCancel(context.Background())
	defer endRun()
	cli := newWSClient(strings.TrimPrefix(server.URL, "http://"))
	_, err := cli.connect(runCtx, "test-run", "user", "password")
	require.NoError(t, err)

	select {
	case received := <-cli.msgFromAppChan:
		require.Equal(t, message, received)
	case <-time.After(5 * time.Second):
		t.Fatal("the message didn't arrive")
	}

	endRun()

	select {
	case err := <-serverReadErr:
		require.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(err), "the server's read ended with: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the client didn't close the connection")
	}
}
