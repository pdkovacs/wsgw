package wsgw_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"
	wsgw "wsgw/internal"
	"wsgw/internal/config"

	"github.com/stretchr/testify/require"
)

// The stop function that ready gets ends the server: SetupAndStart returns, and nothing listens on the port any more.
func TestStopEndsTheServer(t *testing.T) {
	configuration := config.Config{
		ServerHost:      "localhost",
		MaxIdleAppConns: config.DefaultMaxIdleAppConns,
		Push:            config.DefaultPushSettings,
		Connect:         config.DefaultConnectSettings,
		Relay:           config.DefaultRelaySettings,
	}
	type running struct {
		address string
		stop    func(context.Context) error
	}
	ready := make(chan running, 1)
	ended := make(chan error, 1)
	go func() {
		ended <- wsgw.NewServer(configuration, wsgw.CreateID).SetupAndStart(context.Background(), configuration,
			func(_ context.Context, port int, stop func(context.Context) error) {
				ready <- running{address: fmt.Sprintf("localhost:%d", port), stop: stop}
			})
	}()
	server := <-ready
	conn, err := net.Dial("tcp", server.address)
	require.NoError(t, err)
	conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, server.stop(ctx))
	select {
	case err := <-ended:
		require.ErrorIs(t, err, http.ErrServerClosed)
	case <-ctx.Done():
		t.Fatal("the server is still running")
	}
	_, err = net.Dial("tcp", server.address)
	require.Error(t, err)
}
