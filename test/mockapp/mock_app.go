package mockapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"wsgw/internal/contract"
	"wsgw/pkgs/logging"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/mock"
)

const BadCredential = "bad-credential"

// NoContentCredential makes the app answer 204 instead of 200 to every request of the connection's client.
const NoContentCredential = "no-content"

// RefusingCredential makes the app refuse the connection with 503, which is neither a success nor a 401.
const RefusingCredential = "refusing"

// PushOnConnectCredential makes the app push WelcomeMessage to the client as soon as it is asked to accept the
// connection, before it answers: the push reaches the gateway before the WebSocket exists.
const PushOnConnectCredential = "push-on-connect"

const WelcomeMessage = "welcome"

// successStatus is the status the app answers a request with, when it succeeds.
func successStatus(g *gin.Context) int {
	if g.GetHeader("Authorization") == NoContentCredential {
		return http.StatusNoContent
	}
	return http.StatusOK
}

const (
	MockMethodConnect         = "connect"
	MockMethodDisconnected    = "disconnected"
	MockMethodMessageReceived = "messageReceived"
)

type MockApp interface {
	Start(ctx context.Context) error
	GetAppAddress() string
	Stop(ctx context.Context)
	SendToClient(ctx context.Context, connId contract.ConnectionID, message MessageJSON) error
	// SendToClientVia POSTs the message to a specific wsgw base URL. Used by cluster
	// tests to deliberately target a non-owner instance and exercise the relay path.
	SendToClientVia(ctx context.Context, baseUrl string, connId contract.ConnectionID, message MessageJSON) error
	On(methodName string, connId contract.ConnectionID, arguments ...any)
	ExpectConnDisconn(connId contract.ConnectionID)
	// BeforeAccepting makes the app run hook when it is asked to accept the connection, before it answers.
	BeforeAccepting(connId contract.ConnectionID, hook func())
	GetCalls(connId contract.ConnectionID) []mock.Call
	OnDisconnect(connectionId contract.ConnectionID) chan struct{}
	// NewConnectionCount is the number of HTTP connections accepted so far.
	NewConnectionCount() int64
}

type MessageJSON map[string]string

type MyMock struct {
	disconnectNotification chan struct{}
	// callsMux guards Calls, which mock.Mock appends to under a lock of its own that GetCalls can't take.
	callsMux sync.Mutex
	mock.Mock
}

// called records a call, like mock.Mock.Called, so that GetCalls can read the calls while the app takes more.
func (m *MyMock) called(arguments ...any) {
	m.callsMux.Lock()
	defer m.callsMux.Unlock()
	m.MethodCalled(callerMethodName(), arguments...)
}

// callerMethodName is the name of the MyMock method that calls called, as mock.Mock.Called would find it.
func callerMethodName() string {
	pc, _, _, _ := runtime.Caller(2)
	name := runtime.FuncForPC(pc).Name()
	return name[strings.LastIndex(name, ".")+1:]
}

// calls returns a copy of the calls recorded so far.
func (m *MyMock) calls() []mock.Call {
	m.callsMux.Lock()
	defer m.callsMux.Unlock()
	return append([]mock.Call(nil), m.Calls...)
}

func newClientPeer() *MyMock {
	// cap-1: lets the disconnect handler post its notification without blocking
	// even if the test hasn't yet started reading from OnDisconnect's channel.
	return &MyMock{disconnectNotification: make(chan struct{}, 1)}
}

func (m *MyMock) connect() {
	m.called()
}

func (m *MyMock) disconnected() {
	m.called()
	m.disconnectNotification <- struct{}{}
}

func (m *MyMock) messageReceived(msg MessageJSON) {
	m.called(msg)
}

type mockApplication struct {
	// getwsgwUrl makes available the URL of the WSGS server
	getwsgwUrl   func() string
	listener     net.Listener
	stop         func(ctx context.Context)
	logger       zerolog.Logger
	connMocks    map[string]*MyMock
	connMocksMux sync.Mutex
	// acceptHooks are the hooks set with BeforeAccepting. connMocksMux guards them, too.
	acceptHooks map[string]func()
	newConns    atomic.Int64
}

func NewMockApp(getwsgwUrl func() string) MockApp {
	return &mockApplication{
		getwsgwUrl:  getwsgwUrl,
		connMocks:   make(map[string]*MyMock),
		acceptHooks: make(map[string]func()),
	}
}

func (m *mockApplication) Start(ctx context.Context) error {
	address := fmt.Sprintf(":%d", 0)
	listener, listenErr := net.Listen("tcp", address)
	if listenErr != nil {
		return fmt.Errorf("failed to listen on %s: %w", address, listenErr)
	}
	m.listener = listener

	handler, creHandlerErr := m.createMockAppRequestHandler()
	if creHandlerErr != nil {
		return fmt.Errorf("failed to create mockApp request handler: %w", creHandlerErr)
	}

	server := &http.Server{
		Handler: handler,
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				m.newConns.Add(1)
			}
		},
	}
	go func() {
		serveErr := server.Serve(listener)
		if serveErr != nil {
			m.logger.Error().Err(serveErr)
		}
	}()

	m.stop = func(ctx context.Context) {
		listener.Close()
	}

	return nil
}

func (m *mockApplication) GetAppAddress() string {
	return m.listener.Addr().String()
}

func (m *mockApplication) NewConnectionCount() int64 {
	return m.newConns.Load()
}

func (m *mockApplication) Stop(ctx context.Context) {
	m.stop(ctx)
}

func (m *mockApplication) createMockAppRequestHandler() (http.Handler, error) {
	rootEngine := gin.Default()
	rootEngine.Use(logging.RequestLogger("mockApplication"))

	authorizedGroup := rootEngine.Group("/")
	authorizedGroup.Use(func(g *gin.Context) {
		logger := zerolog.Ctx(g.Request.Context()).With().Logger()

		cred, hasCredHeader := g.Request.Header["Authorization"]
		logger.Debug().Msgf("Request has authorization header: %v and it is: %s", hasCredHeader, cred)
		if !hasCredHeader {
			_ = g.AbortWithError(http.StatusInternalServerError, errors.New("authorization header not found"))
			return
		}
		if cred[0] == BadCredential {
			_ = g.AbortWithError(401, errors.New("bad credentials in Authorization header"))
			return
		}
		if cred[0] == RefusingCredential {
			g.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
	})

	ws := authorizedGroup.Group("/ws")

	connIdParam := contract.ConnIdPathParamName

	ws.GET(fmt.Sprintf("%s/:%s", contract.ConnectPath, connIdParam), func(g *gin.Context) {
		logger := zerolog.Ctx(g.Request.Context()).With().Logger()

		if g.GetHeader("Authorization") == PushOnConnectCredential {
			connId := contract.ConnectionID(g.Param(connIdParam))
			pushed := make(chan struct{})
			go func() {
				close(pushed)
				if err := m.SendToClient(logger.WithContext(context.Background()), connId, MessageJSON{"message": WelcomeMessage}); err != nil {
					logger.Error().Err(err).Msg("failed to push the welcome message")
				}
			}()
			<-pushed
			time.Sleep(10 * time.Millisecond) // let the push reach the gateway first
		}

		m.connMocksMux.Lock()
		acceptHook := m.acceptHooks[g.Param(connIdParam)]
		m.connMocksMux.Unlock()
		if acceptHook != nil {
			acceptHook()
		}

		if connId := g.Param(connIdParam); connId != "" {
			m.connMocksMux.Lock()
			mockConn, ok := m.connMocks[connId]
			if !ok {
				logger.Info().Str(contract.ConnectionIDKey, connId).Msg("No mock for connection yet, creating...")
				m.connMocks[connId] = newClientPeer()
				m.connMocksMux.Unlock()
				g.Status(successStatus(g))
				return
			}
			m.connMocksMux.Unlock()
			mockConn.connect()
		}

		g.Status(successStatus(g))
	})

	ws.POST(fmt.Sprintf("%s/:%s", contract.DisconnectedPath, connIdParam), func(g *gin.Context) {
		logger := zerolog.Ctx(g.Request.Context()).With().Logger()
		res := g

		if connId := g.Param(connIdParam); connId != "" {
			m.connMocksMux.Lock()
			mockConn, ok := m.connMocks[connId]
			m.connMocksMux.Unlock()
			if !ok {
				logger.Error().Str(contract.ConnectionIDKey, connId).Msg("connection not mocked")
				res.Status(http.StatusInternalServerError)
				return
			}
			mockConn.disconnected()
		}
		g.Status(successStatus(g))
	})

	ws.POST(fmt.Sprintf("%s/:%s", contract.MessagePath, connIdParam), func(g *gin.Context) {
		logger := zerolog.Ctx(g.Request.Context()).With().Logger()
		req := g.Request
		res := g

		if connId := g.Param(connIdParam); connId != "" {
			bodyAsBytes, readBodyErr := io.ReadAll(req.Body)
			req.Body.Close()
			if readBodyErr != nil {
				logger.Error().Err(readBodyErr).Send()
				return
			}

			m.connMocksMux.Lock()
			mockConn, ok := m.connMocks[connId]
			m.connMocksMux.Unlock()
			if !ok {
				logger.Error().Str(contract.ConnectionIDKey, connId).Msg("connection not mocked")
				res.Status(http.StatusInternalServerError)
				return
			}
			mockConn.messageReceived(parseMessageJSON(bodyAsBytes))
		}
		g.Status(successStatus(g))
	})

	return rootEngine, nil
}

func (m *mockApplication) OnDisconnect(connId contract.ConnectionID) chan struct{} {
	m.connMocksMux.Lock()
	mockConn := m.connMocks[string(connId)]
	m.connMocksMux.Unlock()
	return mockConn.disconnectNotification
}

func (m *mockApplication) On(methodName string, connId contract.ConnectionID, arguments ...any) {
	m.connMocksMux.Lock()
	defer m.connMocksMux.Unlock()
	if _, ok := m.connMocks[string(connId)]; !ok {
		m.connMocks[string(connId)] = newClientPeer()
	}
	m.connMocks[string(connId)].On(methodName, arguments...)
}

func (s *mockApplication) ExpectConnDisconn(connId contract.ConnectionID) {
	s.On(MockMethodConnect, connId)
	s.On(MockMethodDisconnected, connId)
}

func (m *mockApplication) BeforeAccepting(connId contract.ConnectionID, hook func()) {
	m.connMocksMux.Lock()
	defer m.connMocksMux.Unlock()
	m.acceptHooks[string(connId)] = hook
}

func (m *mockApplication) GetCalls(connId contract.ConnectionID) []mock.Call {
	m.connMocksMux.Lock()
	defer m.connMocksMux.Unlock()
	if _, ok := m.connMocks[string(connId)]; !ok {
		return []mock.Call{}
	}
	return m.connMocks[string(connId)].calls()
}

func (s *mockApplication) SendToClient(ctx context.Context, connId contract.ConnectionID, message MessageJSON) error {
	return s.SendToClientVia(ctx, s.getwsgwUrl(), connId, message)
}

func (s *mockApplication) SendToClientVia(ctx context.Context, baseUrl string, connId contract.ConnectionID, message MessageJSON) error {
	url := fmt.Sprintf("%s%s/%s", baseUrl, contract.MessagePath, connId)
	req, createReqErr := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(message["message"]))
	if createReqErr != nil {
		return createReqErr
	}
	client := http.Client{
		Timeout: time.Second * 15,
	}
	response, sendReqErr := client.Do(req)
	if sendReqErr != nil {
		return sendReqErr
	}
	defer func() {
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
	}()

	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("sending message to client finished with unexpected HTTP status: %v", response.StatusCode)
	}

	return nil
}

func parseMessageJSON(value []byte) MessageJSON {
	message := map[string]string{}
	unmarshalErr := json.Unmarshal(value, &message)
	if unmarshalErr != nil {
		panic(unmarshalErr)
	}
	return message
}
