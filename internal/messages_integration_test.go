package wsgw_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	wsgw "wsgw/internal"
	"wsgw/internal/config"
	"wsgw/internal/contract"
	"wsgw/pkgs/logging"
	"wsgw/test/mockapp"

	"github.com/coder/websocket"
	"github.com/rs/xid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/suite"
)

type sendMessageTestSuite struct {
	*baseTestSuite
}

func TestSendMessageTestSuite(t *testing.T) {
	logger := logging.Get().Level(zerolog.DebugLevel).With().Str("unit", "TestSendMessageTestSuite").Logger()
	ctx := logger.WithContext(context.Background())
	suite.Run(
		t,
		&sendMessageTestSuite{
			baseTestSuite: NewBaseTestSuite(ctx),
		},
	)
}

func (s *sendMessageTestSuite) TestSendAMessageToApp() {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	s.connIdGenerator = func() contract.ConnectionID {
		return wsgw.CreateID(ctx)
	}

	client := NewClient(s.wsgwServerName, nil)
	_, err := client.connect(ctx)
	s.NoError(err)

	connId := client.connectionId
	message := "message_" + xid.New().String()

	s.mockApp.On(mockapp.MockMethodMessageReceived, connId, toWsMessage(message))
	s.mockApp.On(mockapp.MockMethodDisconnected, connId)

	s.Len(s.mockApp.GetCalls(connId), 0)

	err = client.writeMessage(ctx, toWsMessage(message))
	s.NoError(err)

	_ = client.disconnect(ctx)
	<-s.mockApp.OnDisconnect(connId)

	s.Len(s.mockApp.GetCalls(connId), 2)

	callIndex := 0
	call := s.getCall(connId, callIndex)
	s.Equal(mockapp.MockMethodMessageReceived, call.Method)
	s.assertArguments(&call, toWsMessage(message))

	callIndex++
	call = s.getCall(connId, callIndex)
	s.Equal(mockapp.MockMethodDisconnected, call.Method)
}

func (s *sendMessageTestSuite) TestReceiveAMessageFromApp() {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	s.connIdGenerator = func() contract.ConnectionID {
		return wsgw.CreateID(ctx)
	}

	msgFromAppChan := make(chan string)

	client := NewClient(s.wsgwServerName, msgFromAppChan)
	_, err := client.connect(ctx)
	s.NoError(err)

	connId := client.connectionId
	msgToReceive := "message_" + xid.New().String()

	s.mockApp.On(mockapp.MockMethodDisconnected, connId)

	s.Len(s.mockApp.GetCalls(connId), 0)

	err = s.mockApp.SendToClient(ctx, connId, toWsMessage(msgToReceive))
	s.NoError(err)

	msgFromApp := <-msgFromAppChan
	s.Equal(msgToReceive, msgFromApp)

	_ = client.disconnect(ctx)
	<-s.mockApp.OnDisconnect(connId)

	s.Len(s.mockApp.GetCalls(connId), 1)

	callIndex := 0
	call := s.getCall(connId, callIndex)
	s.Equal(mockapp.MockMethodDisconnected, call.Method)
}

func (s *sendMessageTestSuite) testSendReceiveMessagesFromApp(ctx context.Context, logger zerolog.Logger, nrOneWayMessages int) {
	msgFromAppChan := make(chan string, nrOneWayMessages)

	client := NewClient(s.wsgwServerName, msgFromAppChan)
	_, err := client.connect(ctx)
	s.NoError(err)

	connId := client.connectionId

	s.mockApp.On(mockapp.MockMethodDisconnected, connId)

	s.Len(s.mockApp.GetCalls(connId), 0)

	msgsToSend := generateMessages(nrOneWayMessages)
	msgsToReceive := generateMessages(nrOneWayMessages)

	wg := sync.WaitGroup{}
	wg.Add(3 * nrOneWayMessages)

	sendReceiveStart := time.Now()
	go func() {
		start := time.Now()

		for msg := range msgsToReceive {
			sendErr := s.mockApp.SendToClient(ctx, connId, toWsMessage(msg))
			wg.Done()
			s.NoError(sendErr)
		}

		logger.Debug().Dur("timeTaken", time.Since(start)).Msg("sending to client")
	}()

	go func() {
		start := time.Now()

		for msg := range msgsToSend {
			jsonMsg := toWsMessage(msg)
			s.mockApp.On(mockapp.MockMethodMessageReceived, connId, jsonMsg)
			writeErr := client.writeMessage(ctx, jsonMsg)
			wg.Done()
			s.NoError(writeErr)
		}

		logger.Debug().Dur("timeTaken", time.Since(start)).Msg("sending to app")
	}()

	msgsReceived := map[string]struct{}{}
	go func() {
		start := time.Now()

		for {
			msgFromApp := <-msgFromAppChan
			logger.Debug().Str("msgFromApp", msgFromApp).Msg("client channels message it received")
			msgsReceived[msgFromApp] = struct{}{}
			wg.Done()
			logger.Debug().Dur("timeTaken", time.Since(start)).Msg("receiving from app")
		}
	}()

	wg.Wait()
	sendReceiveDuration := time.Since(sendReceiveStart)

	logger.Info().Dur("timeTaken", sendReceiveDuration).Msg("sending-receiving")

	_ = client.disconnect(ctx)
	<-s.mockApp.OnDisconnect(connId)

	s.Equal(msgsToReceive, msgsReceived)

	s.Len(s.mockApp.GetCalls(connId), nrOneWayMessages+1)

	msgsSent := map[string]struct{}{}
	for index := 0; index < nrOneWayMessages+1; index++ {
		call := s.getCall(connId, index)
		if call.Method == mockapp.MockMethodMessageReceived {
			messageArg := call.Arguments[0]
			msg, ok := messageArg.(mockapp.MessageJSON)
			if !ok {
				panic(fmt.Sprintf("%v (%T) is not a map[string]string", messageArg, messageArg))
			}
			msgsSent[msg["message"]] = struct{}{}
		}
	}

	s.Equal(msgsToSend, msgsSent)
}

func (s *sendMessageTestSuite) TestSendReceiveMessagesFromAppSingleClientOneOff() {
	logger := zerolog.Ctx(s.ctx).With().Logger()
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	s.connIdGenerator = func() contract.ConnectionID {
		return wsgw.CreateID(ctx)
	}

	nrOneWayMessages := 50

	s.testSendReceiveMessagesFromApp(ctx, logger, nrOneWayMessages)
}

func (s *sendMessageTestSuite) TestSendReceiveMessagesFromAppSingleClientInParallel() {
	logger := zerolog.Ctx(s.ctx).With().Logger()
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	s.connIdGenerator = func() contract.ConnectionID {
		return wsgw.CreateID(ctx)
	}

	nrOneWayMessages := 50
	nrClients := 7

	wg := sync.WaitGroup{}
	for run := range nrClients {
		task := run
		wg.Go(
			func() {
				start := time.Now()
				s.testSendReceiveMessagesFromApp(ctx, logger, nrOneWayMessages)
				logger.Info().Int("taskId", task).Dur("timeTaken", time.Since(start)).Msg("run time")
			},
		)
	}
	wg.Wait()
}

func generateMessages(nr int) map[string]struct{} {
	messages := map[string]struct{}{}
	for index := 0; index < nr; index++ {
		msg := fmt.Sprintf("message_%d_%s", index, xid.New().String())
		messages[msg] = struct{}{}
	}
	return messages
}

// A push of WSGW_MAX_PUSH_BYTES is delivered whole, whether the app announces its length or sends it in chunks.
func (s *sendMessageTestSuite) TestPushAtTheSizeLimit() {
	for _, lengthAnnounced := range []bool{true, false} {
		s.Run(fmt.Sprintf("lengthAnnounced=%v", lengthAnnounced), func() {
			ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
			defer cancel()

			s.connIdGenerator = func() contract.ConnectionID {
				return wsgw.CreateID(ctx)
			}

			msgFromAppChan := make(chan string, 1)
			client := NewClient(s.wsgwServerName, msgFromAppChan)
			_, err := client.connect(ctx)
			s.Require().NoError(err)
			client.wsConn.SetReadLimit(int64(config.DefaultMaxPushBytes))
			s.mockApp.On(mockapp.MockMethodDisconnected, client.connectionId)

			message := strings.Repeat("a", config.DefaultMaxPushBytes)
			response, err := s.postToGateway(ctx, fmt.Sprintf("%s/%s", contract.MessagePath, client.connectionId), pushBody(message, lengthAnnounced))
			s.Require().NoError(err)
			s.Equal(http.StatusNoContent, response.StatusCode)
			s.Equal(message, <-msgFromAppChan)

			_ = client.disconnect(ctx)
			<-s.mockApp.OnDisconnect(client.connectionId)
		})
	}
}

// A push one byte above WSGW_MAX_PUSH_BYTES is refused with 413, whether the app announces its length or sends it in
// chunks.
func (s *sendMessageTestSuite) TestPushAboveTheSizeLimit() {
	for _, lengthAnnounced := range []bool{true, false} {
		s.Run(fmt.Sprintf("lengthAnnounced=%v", lengthAnnounced), func() {
			ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
			defer cancel()

			s.connIdGenerator = func() contract.ConnectionID {
				return wsgw.CreateID(ctx)
			}

			client := NewClient(s.wsgwServerName, nil)
			_, err := client.connect(ctx)
			s.Require().NoError(err)
			s.mockApp.On(mockapp.MockMethodDisconnected, client.connectionId)

			message := strings.Repeat("a", config.DefaultMaxPushBytes+1)
			response, err := s.postToGateway(ctx, fmt.Sprintf("%s/%s", contract.MessagePath, client.connectionId), pushBody(message, lengthAnnounced))
			s.Require().NoError(err)
			s.Equal(http.StatusRequestEntityTooLarge, response.StatusCode)

			_ = client.disconnect(ctx)
			<-s.mockApp.OnDisconnect(client.connectionId)
		})
	}
}

// pushBody returns the message as a request body. Without its length announced, the HTTP client sends it in chunks.
func pushBody(message string, lengthAnnounced bool) io.Reader {
	if lengthAnnounced {
		return strings.NewReader(message)
	}
	return io.MultiReader(strings.NewReader(message))
}

// A push for a connection that the app has heard of, but whose WebSocket isn't accepted yet, waits for it and is
// delivered.
func (s *sendMessageTestSuite) TestPushBeforeTheWebSocketIsAccepted() {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	s.connIdGenerator = func() contract.ConnectionID {
		return wsgw.CreateID(ctx)
	}

	msgFromAppChan := make(chan string, 1)
	client := NewClient(s.wsgwServerName, msgFromAppChan)
	_, err := client.connect(ctx, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{mockapp.PushOnConnectCredential}},
	})
	s.Require().NoError(err)
	s.mockApp.On(mockapp.MockMethodDisconnected, client.connectionId)

	select {
	case msg := <-msgFromAppChan:
		s.Equal(mockapp.WelcomeMessage, msg)
	case <-time.After(5 * time.Second):
		s.Fail("the push sent before the WebSocket was accepted wasn't delivered")
	}

	_ = client.disconnect(ctx)
	<-s.mockApp.OnDisconnect(client.connectionId)
}
