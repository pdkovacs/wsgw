package wsgw

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"
	"wsgw/internal/appclient"
	"wsgw/internal/cluster"
	"wsgw/internal/config"
	"wsgw/internal/contract"
	"wsgw/pkgs/logging"
	"wsgw/pkgs/monitoring"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
)

type Server struct {
	server             http.Server
	createConnectionId func(ctx context.Context) contract.ConnectionID
	wsConns            *wsConnections
	// clusterMember is nil unless cluster mode is on.
	clusterMember *cluster.Member
	// cancelRequests cancels the context of all requests, those that became WebSockets included.
	cancelRequests context.CancelFunc
}

// abortGracePeriod is how long the connections have to end, once stop has run out of time and canceled them.
const abortGracePeriod = time.Second

func NewServer(
	configuration config.Config,
	createConnectionId func(ctx context.Context) contract.ConnectionID,
) *Server {
	return &Server{
		createConnectionId: createConnectionId,
	}
}

// SetupAndStart sets up and starts server. It calls ready with the function that stops the server gracefully: see stop.
// Canceling serverCtx aborts all requests and connections instead.
func (s *Server) SetupAndStart(serverCtx context.Context, configuration config.Config, ready func(ctx context.Context, port int, stop func(ctx context.Context) error)) error {
	app, err := appclient.NewPooled(configuration.AppBaseUrl, configuration.MaxIdleAppConns)
	if err != nil {
		panic(err)
	}
	s.clusterMember = cluster.NewMember(configuration, longestPush(configuration.Push))
	if s.clusterMember != nil {
		if err := s.clusterMember.Start(serverCtx); err != nil {
			return fmt.Errorf("cluster start: %w", err)
		}
	}
	r, wsConns := createWsgwRequestHandler(configuration, app, s.clusterMember, s.createConnectionId)
	s.wsConns = wsConns
	return s.start(serverCtx, configuration, r, ready)
}

// For now, we assume that the backend authentication is managed ex-machina by the environment (AWS role or K8S NetworkPolicy
// or by a service-mesh provider)
// In the unlikely case of ex-machina control isn't available, OAuth2 client credentials flow could be easily supported.
// (Use https://pkg.go.dev/github.com/golang-jwt/jwt/v4#example-package-GetTokenViaHTTP to verify the token.)
func authenticateBackend(_ *gin.Context) error {
	return nil
}

// start starts the service
func (s *Server) start(serverCtx context.Context, configuration config.Config, r http.Handler, ready func(ctx context.Context, port int, stop func(ctx context.Context) error)) error {
	logger := zerolog.Ctx(serverCtx).With().Logger()

	endpoint := fmt.Sprintf("%s:%d", configuration.ServerHost, configuration.ServerPort)
	listener, err := net.Listen("tcp", endpoint)
	if err != nil {
		panic(fmt.Sprintf("Error while starting to listen at: %s", endpoint))
	}
	logger.Info().Msgf("wsgw instance is listening at %s", listener.Addr().String())

	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		panic(fmt.Sprintf("Error while parsing the server address: %v", err))
	}

	logger.Info().Msgf("Listening on port: %s", port)

	requestsCtx, cancelRequests := context.WithCancel(serverCtx)
	s.cancelRequests = cancelRequests

	// Before ready is called, which gets the function that stops this server
	s.server = http.Server{
		BaseContext:       func(l net.Listener) context.Context { return requestsCtx },
		Handler:           r,
		ReadHeaderTimeout: 90 * time.Second,
		ReadTimeout:       90 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       90 * time.Second,
	}

	if ready != nil {
		portAsInt, err := strconv.Atoi(port)
		if err != nil {
			panic(err)
		}
		ready(serverCtx, portAsInt, s.stop)
	}

	return s.server.Serve(listener)
}

// stop ends the server gracefully. It takes no new connections, closes all WebSockets with 1001 (going away), and waits
// for the pushes in progress, the frames in the relay buffers and the disconnect notifications. When ctx is done, it
// aborts what is left, and returns ctx's error.
func (s *Server) stop(ctx context.Context) error {
	logger := zerolog.Ctx(ctx).With().Logger()
	logger.Info().Msg("Shutting down server...")
	defer s.cancelRequests()
	if s.clusterMember != nil {
		// Last, because the other instances need this one's heartbeat until its connections have ended.
		defer s.clusterMember.Stop(ctx)
	}

	s.wsConns.closeAll()
	// Closes the listener, and waits for the requests in progress, but not for the WebSockets.
	err := s.server.Shutdown(ctx)
	err = errors.Join(err, s.wsConns.awaitHandlers(ctx))
	if err == nil {
		logger.Info().Msg("Server shutdown successfully")
		return nil
	}

	logger.Error().Err(err).Msg("Error while shutting down server: aborting what is still in progress")
	s.cancelRequests()
	_ = s.server.Close()
	graceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortGracePeriod)
	defer cancel()
	if s.wsConns.awaitHandlers(graceCtx) != nil {
		logger.Warn().Msg("some connections haven't ended")
	}
	return err
}

func createWsgwRequestHandler(configuration config.Config, app *appclient.Client, clusterMember *cluster.Member, createConnectionId func(ctx context.Context) contract.ConnectionID) (*gin.Engine, *wsConnections) {
	rootEngine := logging.NewGinEngine()

	rootEngine.Use(logging.RequestLogger("websocketGatewayServer"))

	rootEngine.Use(monitoring.NewOtelTraceExtraction())

	rootEngine.GET("/app-info", func(c *gin.Context) {
		c.JSON(200, config.GetVersionInfo())
	})

	wsConns := newWsConnections(configuration.Push)
	connectAdmission := newConnectAdmission(configuration.Connect)
	// A registration timeout is an establishment that failed, as a connect timeout is.
	wsConns.onRegistrationTimeout = connectAdmission.establishmentFailed

	rootEngine.GET(
		contract.ConnectPath,
		connectHandler(
			app,
			wsConns,
			connectAdmission,
			newRelays(configuration.Relay, app),
			configuration.LoadBalancerAddress,
			createConnectionId,
			configuration.AckNewConnWithConnId,
			clusterMember,
		),
	)

	rootEngine.POST(
		fmt.Sprintf("%s/:%s", contract.MessagePath, contract.ConnIdPathParamName),
		tellInstance(clusterMember),
		pushHandler(wsConns, configuration.MaxPushBytes, clusterMember),
	)

	rootEngine.POST(
		fmt.Sprintf("%s/:%s", contract.DisconnectPath, contract.ConnIdPathParamName),
		tellInstance(clusterMember),
		disconnectHandler(wsConns, clusterMember),
	)

	return rootEngine, wsConns
}
