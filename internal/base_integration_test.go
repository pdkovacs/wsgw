package wsgw_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"wsgw/internal/config"
	"wsgw/pkgs/logging"
	"wsgw/test/mockapp"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"

	wsgw "wsgw/internal"
	"wsgw/internal/contract"
)

type baseTestSuite struct {
	suite.Suite
	wsgwServerName  string
	ctx             context.Context
	cancel          context.CancelFunc
	wsGateway       *wsgw.Server
	mockApp         mockapp.MockApp
	connIdGenerator func() contract.ConnectionID
	// pushSettings are the gateway's. A suite may change them before it is run.
	pushSettings config.PushSettings
	// Fall-back connection-id in case no generator is specified to be used in strictly sequential test cases
	// testing in isolation the connection setup itself
	nextConnId contract.ConnectionID
}

func NewBaseTestSuite(ctx context.Context) *baseTestSuite {
	return &baseTestSuite{
		ctx:          ctx,
		pushSettings: config.DefaultPushSettings,
	}
}

func (s *baseTestSuite) startMockApp() {
	s.mockApp = mockapp.NewMockApp(func() string {
		return fmt.Sprintf("http://%s", s.wsgwServerName)
	})
	mockAppStartErr := s.mockApp.Start(s.ctx)
	if mockAppStartErr != nil {
		panic(mockAppStartErr)
	}
}

func (s *baseTestSuite) SetupSuite() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	s.cancel = stop

	logger := logging.Get().With().Logger()
	s.ctx = logger.WithContext(ctx)

	logger.Info().Msg("BEGIN")

	s.startMockApp()

	configuration := config.Config{
		ServerHost:           "localhost",
		ServerPort:           0,
		AppBaseUrl:           fmt.Sprintf("http://%s", s.mockApp.GetAppAddress()),
		MaxIdleAppConns:      config.DefaultMaxIdleAppConns,
		MaxPushBytes:         config.DefaultMaxPushBytes,
		Push:                 s.pushSettings,
		Connect:              config.DefaultConnectSettings,
		Relay:                config.DefaultRelaySettings,
		AckNewConnWithConnId: true,
		LoadBalancerAddress:  "",
	}

	server := wsgw.NewServer(
		configuration,
		func(_ context.Context) contract.ConnectionID {
			if s.connIdGenerator == nil {
				return s.nextConnId
			}
			return s.connIdGenerator()
		},
	)
	s.wsGateway = server

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		logger.Debug().Msg("Setting up and starting the server...")
		err := server.SetupAndStart(
			s.ctx,
			configuration,
			func(ctx context.Context, port int, _ func(ctx context.Context) error) {
				logger.Info().Msg("WsGateway is ready!")
				s.wsgwServerName = fmt.Sprintf("localhost:%d", port)
				wg.Done()
			})
		logger.Warn().Err(err).Msg("error during server start")
	}()
	wg.Wait()
}

func (s *baseTestSuite) TearDownSuite() {
	if s.mockApp != nil {
		s.mockApp.Stop(s.ctx)
	}
	if s.wsGateway != nil {
		// The gateway would wait 5 s for the connections that the client has opened, but never used.
		http.DefaultClient.CloseIdleConnections()
		s.wsGateway.Stop(s.ctx)
	}
	s.cancel()
}

func (s *baseTestSuite) getCall(connId contract.ConnectionID, callIndex int) mock.Call {
	calls := s.mockApp.GetCalls(connId)
	return calls[callIndex]
}

func (s *baseTestSuite) assertArguments(call *mock.Call, objects ...interface{}) {
	call.Arguments.Assert(s.T(), objects...)
}

func toWsMessage(content string) mockapp.MessageJSON {
	return mockapp.MessageJSON{"message": content}
}

// postToGateway POSTs body to the gateway's path, as the app would, and returns the response with its body read and
// closed. A body whose length the HTTP client can't tell in advance is sent in chunks, without Content-Length.
func (s *baseTestSuite) postToGateway(ctx context.Context, path string, body io.Reader) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("http://%s%s", s.wsgwServerName, path), body)
	if err != nil {
		return nil, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	return response, nil
}
