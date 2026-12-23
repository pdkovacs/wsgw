package wsgw_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"
	wsgw "wsgw/internal"
	"wsgw/internal/contract"
	"wsgw/pkgs/logging"
	"wsgw/test/mockapp"

	"github.com/coder/websocket"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/suite"
)

type connectingTestSuite struct {
	*baseTestSuite
}

func TestConnectingTestSuite(t *testing.T) {
	logger := logging.Get().Level(zerolog.DebugLevel).With().Str("unit", "TestConnectingTestSuite").Logger()
	ctx := logger.WithContext(context.Background())
	suite.Run(
		t,
		&connectingTestSuite{
			baseTestSuite: NewBaseTestSuite(ctx),
		},
	)
}

func (s *connectingTestSuite) TestConnectionID() {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	connId := wsgw.CreateID(ctx)
	s.nextConnId = connId

	client := NewClient(s.wsgwServerName, nil)

	message := toWsMessage("hi")

	s.mockApp.ExpectConnDisconn(connId)
	s.mockApp.On(mockapp.MockMethodMessageReceived, connId, message)

	s.Len(s.mockApp.GetCalls(connId), 0)

	_, err := client.connect(ctx)
	s.NoError(err)
	if err != nil {
		return
	}
	defer func() {
		client.disconnect(ctx)
		<-s.mockApp.OnDisconnect(connId)
	}()

	callIndex := 0
	s.Len(s.mockApp.GetCalls(connId), callIndex+1)
	call := s.getCall(connId, callIndex)

	err = client.writeMessage(ctx, message)
	s.NoError(err)
	s.Equal(mockapp.MockMethodConnect, call.Method)
}

func (s *connectingTestSuite) TestConnectingWithInvalidCredentials() {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	connId := wsgw.CreateID(ctx)
	s.nextConnId = connId

	client := NewClient(s.wsgwServerName, nil)

	response, wsConnectErr := client.connect(ctx, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{mockapp.BadCredential},
		},
	})
	s.Error(wsConnectErr)
	s.Equal(response.StatusCode, http.StatusUnauthorized)

	s.Len(s.mockApp.GetCalls(connId), 0)
}

func (s *connectingTestSuite) TestDisconnection() {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	connId := wsgw.CreateID(ctx)
	s.nextConnId = connId

	client := NewClient(s.wsgwServerName, nil)

	s.mockApp.ExpectConnDisconn(connId)

	s.Len(s.mockApp.GetCalls(connId), 0)

	_, err := client.connect(ctx)
	s.NoError(err)
	if err != nil {
		return
	}

	s.Equal(connId, client.connectionId)

	callIndex := 0
	s.Len(s.mockApp.GetCalls(connId), callIndex+1)
	call := s.getCall(connId, callIndex)
	s.Equal(mockapp.MockMethodConnect, call.Method)

	zerolog.Ctx(s.ctx).Debug().Msg("TestDisconnection: disconnecting")
	client.disconnect(ctx)
	zerolog.Ctx(s.ctx).Debug().Msg("TestDisconnection: waiting for disconnect ACK")
	<-s.mockApp.OnDisconnect(connId)
	zerolog.Ctx(s.ctx).Debug().Msg("TestDisconnection: disconnect ACKed")

	callIndex++
	call = s.getCall(connId, callIndex)
	s.Len(s.mockApp.GetCalls(connId), callIndex+1)
	s.Equal(mockapp.MockMethodDisconnected, call.Method)
	zerolog.Ctx(s.ctx).Debug().Msg("TestDisconnection: test finished")
}

// The gateway calls the app when a client connects, and again when it disconnects. With enough idle connections kept,
// the second call reuses the connection of the first one: the app sees at most one connection per client.
func (s *connectingTestSuite) TestConnectionsToTheAppAreReused() {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	const clientCount = 32

	var connIdsMux sync.Mutex
	connIds := []contract.ConnectionID{}
	s.connIdGenerator = func() contract.ConnectionID {
		connId := wsgw.CreateID(ctx)
		s.mockApp.ExpectConnDisconn(connId)
		connIdsMux.Lock()
		defer connIdsMux.Unlock()
		connIds = append(connIds, connId)
		return connId
	}
	defer func() { s.connIdGenerator = nil }()

	connsBefore := s.mockApp.NewConnectionCount()

	clients := make([]*Client, clientCount)
	var wg sync.WaitGroup
	for i := range clients {
		clients[i] = NewClient(s.wsgwServerName, nil)
		wg.Go(func() {
			_, err := clients[i].connect(ctx)
			s.NoError(err)
		})
	}
	wg.Wait()
	s.Len(connIds, clientCount)

	for _, client := range clients {
		wg.Go(func() { s.NoError(client.disconnect(ctx)) })
	}
	wg.Wait()
	for _, connId := range connIds {
		select {
		case <-s.mockApp.OnDisconnect(connId):
		case <-ctx.Done():
			s.FailNow("the app wasn't told of every disconnection", "connection %s", connId)
		}
	}

	s.LessOrEqual(s.mockApp.NewConnectionCount()-connsBefore, int64(clientCount))
}

// The app may answer the gateway with any 2xx. Here it answers 204 to the connect, to the client's messages, and to the
// disconnect notification. A 204 to a client's message is a success, so nothing goes back to the client.
func (s *connectingTestSuite) TestAppMayAnswerWith204() {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	connId := wsgw.CreateID(ctx)
	s.nextConnId = connId

	s.mockApp.ExpectConnDisconn(connId)
	message1 := toWsMessage("message_1")
	message2 := toWsMessage("message_2")
	s.mockApp.On(mockapp.MockMethodMessageReceived, connId, message1)
	s.mockApp.On(mockapp.MockMethodMessageReceived, connId, message2)

	msgFromAppChan := make(chan string, 8)
	client := NewClient(s.wsgwServerName, msgFromAppChan)
	_, err := client.connect(ctx, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{mockapp.NoContentCredential}},
	})
	s.Require().NoError(err)
	s.Equal(connId, client.connectionId)

	// The gateway relays a client's frames one at a time. Once the app has the second one, the gateway is done with the
	// app's answer to the first: had it taken that answer for a failure, it would have queued an error for the client.
	s.Require().NoError(client.writeMessage(ctx, message1))
	s.Require().NoError(client.writeMessage(ctx, message2))
	s.Eventually(func() bool { return len(s.mockApp.GetCalls(connId)) == 3 }, 5*time.Second, 10*time.Millisecond)

	pushed := "pushed_" + string(connId)
	s.Require().NoError(s.mockApp.SendToClient(ctx, connId, toWsMessage(pushed)))
	s.Equal(pushed, <-msgFromAppChan)

	s.Require().NoError(client.disconnect(ctx))
	<-s.mockApp.OnDisconnect(connId)
}

// When the app refuses a connection with anything but a 2xx or a 401, the gateway answers 502.
func (s *connectingTestSuite) TestConnectRefusedByTheApp() {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	connId := wsgw.CreateID(ctx)
	s.nextConnId = connId

	client := NewClient(s.wsgwServerName, nil)
	response, err := client.connect(ctx, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{mockapp.RefusingCredential}},
	})
	s.Error(err)
	s.Require().NotNil(response)
	s.Equal(http.StatusBadGateway, response.StatusCode)
	s.Len(s.mockApp.GetCalls(connId), 0)
}

// The app closes a connection with POST /disconnect/{connectionId}: the client sees a normal closure, and the app gets
// the disconnect notification, as when the client closes the connection.
func (s *connectingTestSuite) TestAppClosesTheConnection() {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	connId := wsgw.CreateID(ctx)
	s.nextConnId = connId
	s.mockApp.ExpectConnDisconn(connId)

	wsConn, _, err := connectTowsgw(ctx, s.wsgwServerName)
	s.Require().NoError(err)
	defer wsConn.CloseNow()

	response, err := s.postToGateway(ctx, fmt.Sprintf("%s/%s", contract.DisconnectPath, connId), nil)
	s.Require().NoError(err)
	s.Equal(http.StatusNoContent, response.StatusCode)

	_, _, readErr := wsConn.Read(ctx)
	var closeError websocket.CloseError
	s.Require().True(errors.As(readErr, &closeError), "expected a close frame, got %v", readErr)
	s.Equal(websocket.StatusNormalClosure, closeError.Code)

	select {
	case <-s.mockApp.OnDisconnect(connId):
	case <-ctx.Done():
		s.Fail("the app wasn't notified of the disconnect")
	}
}

// Closing a connection that doesn't exist is not an error: the app gets what it asked for.
func (s *connectingTestSuite) TestAppClosesAnUnknownConnection() {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	response, err := s.postToGateway(ctx, fmt.Sprintf("%s/%s", contract.DisconnectPath, wsgw.CreateID(ctx)), nil)
	s.Require().NoError(err)
	s.Equal(http.StatusNoContent, response.StatusCode)
}
