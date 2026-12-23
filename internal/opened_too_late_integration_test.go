package wsgw_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	wsgw "wsgw/internal"
	"wsgw/internal/contract"
	"wsgw/pkgs/logging"

	"github.com/coder/websocket"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/suite"
)

// openedTooLateTestSuite runs the gateway with a short registration-wait timeout.
type openedTooLateTestSuite struct {
	*baseTestSuite
}

func TestOpenedTooLateTestSuite(t *testing.T) {
	logger := logging.Get().Level(zerolog.DebugLevel).With().Str("unit", "TestOpenedTooLateTestSuite").Logger()
	base := NewBaseTestSuite(logger.WithContext(context.Background()))
	base.pushSettings.RegistrationWaitTimeout = 50 * time.Millisecond
	suite.Run(t, &openedTooLateTestSuite{baseTestSuite: base})
}

// The app takes so long to accept the connection that a push gives up waiting for it to open, and gets 410. When the
// WebSocket is accepted at last, it is closed with 1013, and the app is notified.
func (s *openedTooLateTestSuite) TestPushGivesUpBeforeTheWebSocketIsAccepted() {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()

	connId := wsgw.CreateID(ctx)
	s.nextConnId = connId
	s.mockApp.ExpectConnDisconn(connId)

	pushStatus := make(chan int, 1)
	s.mockApp.BeforeAccepting(connId, func() {
		response, err := s.postToGateway(ctx, fmt.Sprintf("%s/%s", contract.MessagePath, connId), strings.NewReader("too early"))
		if s.NoError(err) {
			pushStatus <- response.StatusCode
		}
	})

	wsConn, _, err := connectTowsgw(ctx, s.wsgwServerName)
	s.Require().NoError(err)
	defer wsConn.CloseNow()

	select {
	case status := <-pushStatus:
		s.Equal(http.StatusGone, status)
	default:
		s.Fail("the push wasn't answered before the app accepted the connection")
	}

	_, _, readErr := wsConn.Read(ctx)
	var closeError websocket.CloseError
	s.Require().True(errors.As(readErr, &closeError), "expected a close frame, got %v", readErr)
	s.Equal(websocket.StatusTryAgainLater, closeError.Code)

	select {
	case <-s.mockApp.OnDisconnect(connId):
	case <-ctx.Done():
		s.Fail("the app wasn't notified of the disconnect")
	}
}
