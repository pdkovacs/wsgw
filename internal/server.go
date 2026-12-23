package wsgw

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"
	"wsgw/internal/appclient"
	"wsgw/internal/config"
	"wsgw/pkgs/logging"
	"wsgw/pkgs/monitoring"
	"wsgw/pkgs/version_info"

	"github.com/gin-gonic/gin"
	"github.com/rs/xid"
	"github.com/rs/zerolog"
)

type endpointPath string

const (
	ConnectPath     endpointPath = "/connect"
	DisonnectedPath endpointPath = "/disconnected"
	MessagePath     endpointPath = "/message"
	disconnectPath  endpointPath = "/disconnect"
)

type Server struct {
	server             http.Server
	createConnectionId func(ctx context.Context) ConnectionID
}

func NewServer(
	configuration config.Config,
	createConnectionId func(ctx context.Context) ConnectionID,
) *Server {
	return &Server{
		createConnectionId: createConnectionId,
	}
}

// SetupAndStart sets up and starts server.
func (s *Server) SetupAndStart(serverCtx context.Context, configuration config.Config, ready func(ctx context.Context, port int, stop func(ctx context.Context) error)) error {
	r := createWsgwRequestHandler(configuration, s.createConnectionId)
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

	// Before ready is called, which gets the function that stops this server
	s.server = http.Server{
		BaseContext:       func(l net.Listener) context.Context { return serverCtx },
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

// stop closes the listener, and waits for the requests in progress until ctx is done. It doesn't wait for the WebSockets.
func (s *Server) stop(ctx context.Context) error {
	logger := zerolog.Ctx(ctx).With().Logger()
	logger.Info().Msgf("Shutting down server...")
	shutdownErr := s.server.Shutdown(ctx)
	if shutdownErr != nil {
		logger.Error().Err(shutdownErr).Msgf("Error while shutting down server")
	} else {
		logger.Info().Msg("Server shutdown successfully")
	}
	return shutdownErr
}

func createWsgwRequestHandler(configuration config.Config, createConnectionId func(ctx context.Context) ConnectionID) *gin.Engine {
	app, err := appclient.NewPooled(configuration.MaxIdleAppConns)
	if err != nil {
		panic(err)
	}

	rootEngine := gin.Default()

	rootEngine.Use(RequestLogger("websocketGatewayServer"))

	rootEngine.Use(monitoring.NewOtelTraceExtraction())

	rootEngine.GET("/app-info", func(c *gin.Context) {
		c.JSON(200, version_info.GetVersionInfo(config.GetVersionData()))
	})

	wsConns := newWsConnections(configuration.Push)
	connectAdmission := newConnectAdmission(configuration.Connect)
	// A registration timeout is an establishment that failed, as a connect timeout is.
	wsConns.onRegistrationTimeout = connectAdmission.establishmentFailed

	appUrls := &appURLs{
		baseUrl: configuration.AppBaseUrl,
	}

	rootEngine.GET(
		string(ConnectPath),
		connectHandler(
			app,
			appUrls,
			wsConns,
			connectAdmission,
			newRelays(configuration.Relay, app, appUrls),
			configuration.LoadBalancerAddress,
			createConnectionId,
			configuration.AckNewConnWithConnId,
		),
	)

	rootEngine.POST(
		fmt.Sprintf("/message/:%s", connIdPathParamName),
		pushHandler(wsConns, configuration.MaxPushBytes),
	)

	rootEngine.POST(
		fmt.Sprintf("%s/:%s", disconnectPath, connIdPathParamName),
		disconnectHandler(wsConns),
	)

	return rootEngine
}

type appURLs struct {
	baseUrl string
}

func (u *appURLs) connecting(connId ConnectionID) string {
	return fmt.Sprintf("%s/ws%s/%s", u.baseUrl, ConnectPath, connId)
}

func (u *appURLs) disconnected(connId ConnectionID) string {
	return fmt.Sprintf("%s/ws%s/%s", u.baseUrl, DisonnectedPath, connId)
}

func (u *appURLs) message(connId ConnectionID) string {
	return fmt.Sprintf("%s/ws%s/%s", u.baseUrl, MessagePath, connId)
}

func RequestLogger(unitName string) func(g *gin.Context) {
	return func(g *gin.Context) {
		start := time.Now()

		r := g.Request
		l := logging.Get().With().
			Str("req_xid", xid.New().String()).
			Str("req_method", g.Request.Method).
			Str("req_url", g.Request.URL.RequestURI()).
			Str("req_remote_addr", r.RemoteAddr).
			Logger()
		l.Debug().Str("unit", unitName).
			Str("user_agent", g.Request.UserAgent()).
			Msg("incoming request starting")
		g.Request = r.WithContext(l.WithContext(r.Context()))

		defer func() {
			statusCode := g.Writer.Status()

			panicVal := recover()
			if panicVal != nil {
				statusCode = http.StatusInternalServerError // ensure that the status code is updated
				panic(panicVal)                             // continue panicking
			}

			l.Info().
				Int("status_code", statusCode).
				Dur("elapsed_ms", time.Since(start)).
				Msg("incoming request finished")
		}()

		g.Next()
	}
}
