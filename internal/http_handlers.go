package wsgw

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"wsgw/internal/config"
	"wsgw/pkgs/httppool"
	loadmanagement "wsgw/pkgs/loadmanegement"
	"wsgw/pkgs/monitoring"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
)

// TODO: make this configurable?
const (
	ConnectionIDHeaderKey = "X-WSGW-CONNECTION-ID"
	ConnIdPathParamName   = ConnectionIDKey
	connIdPathParamName   = ConnIdPathParamName
)

type wsIOAdapter struct {
	wsConn *websocket.Conn
}

func (wsIo *wsIOAdapter) CloseRead(ctx context.Context) context.Context {
	return wsIo.wsConn.CloseRead(ctx)
}

func (wsIo *wsIOAdapter) Close() error {
	return wsIo.wsConn.Close(websocket.StatusPolicyViolation, "connection too slow to keep up with messages")
}

func (wsIo *wsIOAdapter) Write(ctx context.Context, msg string) error {
	return wsIo.wsConn.Write(ctx, websocket.MessageText, []byte(msg))
}

func (wsIo *wsIOAdapter) Read(ctx context.Context) (string, error) {
	msgType, msg, err := wsIo.wsConn.Read(ctx)
	if err != nil {
		return "", err
	}
	if msgType != websocket.MessageText {
		return "", errors.New("unexpected message type")
	}
	return string(msg), nil
}

type applicationURLs interface {
	connecting(connId ConnectionID) string
	disconnected(connId ConnectionID) string
	message(connId ConnectionID) string
}

const appRequestTimeout = 15 * time.Second

var httpClient http.Client = http.Client{
	Timeout: appRequestTimeout,
}

// configureAppHTTPClient sets up the client for the calls to the backend. It keeps up to maxIdleConns idle HTTP/1.1
// connections for reuse, and reports the pool's metrics as wsgw.app.*.
func configureAppHTTPClient(maxIdleConns int) {
	client, err := httppool.NewClient(httppool.Options{
		MaxIdleConns: maxIdleConns,
		Timeout:      appRequestTimeout,
		MetricPrefix: "wsgw.app",
		OtelScope:    config.OtelScope,
	})
	if err != nil {
		panic(fmt.Sprintf("failed to create the HTTP client for the backend: %v", err))
	}
	httpClient = *client
}

// stripWSUpgradeHeaders clones the client's headers and removes the hop-by-hop
// WS upgrade headers, so that they aren't relayed to the backend: the WS upgrade
// happens between the client and wsgw, not on the wsgw→backend leg, and a
// backend reached over HTTPS may negotiate HTTP/2, which forbids them
// (RFC 9113 §8.2.2).
func stripWSUpgradeHeaders(h http.Header) http.Header {
	cleaned := h.Clone()
	for _, name := range []string{"Upgrade", "Connection", "Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Extensions", "Sec-Websocket-Protocol"} {
		cleaned.Del(name)
	}
	return cleaned
}

type appConnection struct {
	id         ConnectionID
	httpClient http.Client
}

var errAppConnInternal = errors.New("internalError")
var errAppUnreachable = errors.New("appUnreachable")
var errAppTimeout = errors.New("appTimeout")
var errAppConnAuthn = errors.New("authnError")
var errAppConnAccepting = errors.New("appError")

// appUnreachableError is errAppUnreachable, with what made the app unreachable. Its text is errAppUnreachable's alone,
// as it may go back to the client.
type appUnreachableError struct{ cause error }

func (e appUnreachableError) Error() string        { return errAppUnreachable.Error() }
func (e appUnreachableError) Is(target error) bool { return target == errAppUnreachable }
func (e appUnreachableError) Unwrap() error        { return e.cause }

// appTimeoutError is errAppTimeout, with the phase of the exchange that the timeout ended in.
type appTimeoutError struct{ phase timeoutPhase }

func (e appTimeoutError) Error() string        { return errAppTimeout.Error() }
func (e appTimeoutError) Is(target error) bool { return target == errAppTimeout }

// isTimeout tells whether the request to the app failed because its time ran out.
func isTimeout(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
}

// isSuccess tells whether the app's answer means success: any 2xx does, so that the app can answer 204 when it has
// nothing to return, or 200, as it likes.
func isSuccess(statusCode int) bool {
	return statusCode >= 200 && statusCode < 300
}

// Relays the connection request to the backend's `GET /ws/connect/{connectionId}` endpoint.
//
// The app has waitTimeout to answer, establishing the HTTP connection included; appTimeoutError when it doesn't.
func relayConnectToApp(requestCtx context.Context, r *http.Request, connId ConnectionID, appUrls applicationURLs, waitTimeout time.Duration) (*appConnection, error) {
	logger := zerolog.Ctx(r.Context()).With().Logger()

	urlPath := appUrls.connecting(connId)

	appCtx, cancel := context.WithTimeout(requestCtx, waitTimeout)
	defer cancel()
	var connected atomic.Bool
	appCtx = httptrace.WithClientTrace(appCtx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})

	response, result, err := sendRequestToApp(appCtx, http.MethodGet, urlPath, nil, r)
	if err != nil {
		// Not when the client gave up: that is no timeout of the app's.
		if isTimeout(err) && requestCtx.Err() == nil {
			phase := phaseResponse
			if !connected.Load() {
				phase = phaseConnect
			}
			return nil, appTimeoutError{phase}
		}
		return result, err
	}

	if response.StatusCode == http.StatusUnauthorized {
		logger.Info().Msg("Authentication failed")
		return nil, errAppConnAuthn
	}

	if !isSuccess(response.StatusCode) {
		logger.Info().Msgf("Received status code %d", response.StatusCode)
		return nil, errAppConnAccepting
	}

	logger.Debug().Msgf("app has accepted: %v", connId)

	return &appConnection{connId, httpClient}, nil
}

func sendRequestToApp(requestCtx context.Context, method string, urlPath string, body *string, r *http.Request) (*http.Response, *appConnection, error) {
	logger := zerolog.Ctx(r.Context()).With().Logger()

	var bodyReader io.Reader
	if body != nil {
		bodyReader = strings.NewReader(*body)
	}

	request, err := http.NewRequestWithContext(requestCtx, method, urlPath, bodyReader)
	if err != nil {
		logger.Error().Err(err).Msgf("failed to create request object")
		return nil, nil, errAppConnInternal
	}
	request.Header = stripWSUpgradeHeaders(r.Header)

	monitoring.InjectIntoHeader(requestCtx, request.Header)

	response, requestErr := httpClient.Do(request)
	if requestErr != nil {
		logger.Error().Err(requestErr).Msgf("failed to send request")
		return nil, nil, appUnreachableError{requestErr}
	}
	defer cleanupResponse(response)
	return response, nil, nil
}

func notifyAppOfDisconnect(ctx context.Context, appUrls applicationURLs, connReqHeader http.Header, appConn *appConnection, logger zerolog.Logger) {
	urlPath := appUrls.disconnected(appConn.id)
	logger = logger.With().Str("appUrl", urlPath).Str(ConnectionIDKey, string(appConn.id)).Logger()

	logger.Debug().Msg("BEGIN")

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, urlPath, nil)
	if err != nil {
		logger.Error().Err(err).Msgf("failed to create request object")
		return
	}
	request.Header = connReqHeader

	monitoring.InjectIntoHeader(ctx, request.Header)

	response, requestErr := appConn.httpClient.Do(request)
	if requestErr != nil {
		logger.Error().Err(requestErr).Msgf("failed to send request")
		return
	}
	defer cleanupResponse(response)

	if !isSuccess(response.StatusCode) {
		logger.Info().Msgf("Received status code %d", response.StatusCode)
		return
	}

	logger.Debug().Msg("END")
}

// Calls the `POST /ws/message/{connectionId}` endpoint on the backend with "msg" as the body.
func handleClientMessage(g *gin.Context, appConn *appConnection, messageUrl string) func(c context.Context, msg string) error {
	return func(c context.Context, msg string) error {
		logger := zerolog.Ctx(c).With().Str(ConnectionIDKey, string(appConn.id)).Str("func", "handleClientMessage").Logger()
		logger.Debug().Str("msg", msg).Send()

		response, _, requestErr := sendRequestToApp(c, http.MethodPost, messageUrl, &msg, g.Request)
		if requestErr != nil {
			return requestErr
		}
		defer cleanupResponse(response)

		if !isSuccess(response.StatusCode) {
			logger.Info().Msgf("Received status code %d", response.StatusCode)
			return fmt.Errorf("probelm while sending message to application")
		}

		return nil
	}
}

// connectHandler calls `authenticateClient` if it is not `nil` to authenticate the client,
// then notifies the application of the new WS connection
func connectHandler(
	appUrls applicationURLs,
	ws *wsConnections,
	admission *connectAdmission,
	loadBalancerAddress string,
	createConnectionId func(ctx context.Context) ConnectionID,
	ackWithNewConnId bool,
) gin.HandlerFunc {
	return func(g *gin.Context) {
		requestContext := g.Request.Context()
		tracer := otel.Tracer(config.OtelScope)
		requestContext, span := tracer.Start(requestContext, "new-ws-connection")
		defer span.End()

		admitted, refusal := admission.admit()
		if refusal != nil {
			zerolog.Ctx(requestContext).Info().Str("retryAfter", refusal.retryAfter).Msgf("refused a connect: %s", refusal.reason)
			g.Header("Retry-After", refusal.retryAfter)
			g.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}

		// In the registry before the app learns of the id, so that a push for it waits for the WebSocket instead of
		// finding nothing.
		conn := ws.register(createConnectionId(requestContext))
		defer ws.remove(conn)

		start := time.Now()
		appConn, clientConnectErr := relayConnectToApp(requestContext, g.Request, conn.id, appUrls, admission.settings.ConnectWaitTimeout)
		latency := time.Since(start)
		admitted()

		var timeout appTimeoutError
		switch {
		case errors.As(clientConnectErr, &timeout):
			zerolog.Ctx(g.Request.Context()).Info().Str("phase", string(timeout.phase)).Dur("latency", latency).Msg("the app didn't answer the connect in time")
			admission.timedOut(requestContext, latency, timeout.phase)
		case errors.Is(clientConnectErr, errAppUnreachable), errors.Is(clientConnectErr, errAppConnInternal):
			// No answer from the app (refused, reset, unresolvable, or nothing sent): not a latency sample.
		default:
			admission.answered(requestContext, latency) // a refusal is an answer, too
		}

		if clientConnectErr != nil {
			switch {
			case errors.Is(clientConnectErr, errAppTimeout):
				g.AbortWithStatus(http.StatusGatewayTimeout)
			case errors.Is(clientConnectErr, errAppConnAccepting), errors.Is(clientConnectErr, errAppUnreachable):
				g.AbortWithStatus(http.StatusBadGateway)
			case errors.Is(clientConnectErr, errAppConnAuthn):
				g.AbortWithStatus(http.StatusUnauthorized)
			default:
				g.AbortWithStatus(http.StatusInternalServerError)
			}
			return
		}

		logger := zerolog.Ctx(requestContext).With().Str(ConnectionIDKey, string(appConn.id)).Logger()

		// logger = logger.().Str(logging.UnitLogger, "connectHandler").Str(ConnectionIDKey, string(appConn.id)).Logger()

		if ackWithNewConnId {
			g.Writer.Header().Set(ConnectionIDHeaderKey, string(appConn.id))
		}

		wsConn, subsErr := websocket.Accept(g.Writer, g.Request, &websocket.AcceptOptions{
			OriginPatterns: []string{loadBalancerAddress},
		})
		if subsErr != nil {
			logger.Error().Err(subsErr).Msgf("failed to accept ws connection request")
			_ = g.Error(subsErr)
			return
		}

		var wsClosedError error
		defer func() {
			clientDisconnectCtx, clientDisconnectSpan := tracer.Start(requestContext, "new-ws-disconnect")
			defer clientDisconnectSpan.End()

			if errors.Is(wsClosedError, errOpenedTooLate) {
				wsConn.Close(websocket.StatusTryAgainLater, "registration too late")
			} else {
				wsConn.Close(websocket.StatusNormalClosure, "")
			}

			notifyAppOfDisconnect(clientDisconnectCtx, appUrls, stripWSUpgradeHeaders(g.Request.Header), appConn, logger)

			if wsClosedError != nil {
				if errors.Is(wsClosedError, context.Canceled) || errors.Is(wsClosedError, errOpenedTooLate) {
					return // Done
				}

				if websocket.CloseStatus(wsClosedError) == websocket.StatusNormalClosure ||
					websocket.CloseStatus(wsClosedError) == websocket.StatusGoingAway {
					return
				}

				logger.Error().Err(wsClosedError).Send()
			}
		}()

		if wsClosedError = ws.open(requestContext, conn, &wsIOAdapter{wsConn}); wsClosedError != nil {
			logger.Info().Err(wsClosedError).Msg("the connection couldn't be opened")
			return
		}

		logger.Debug().Msg("connection open, websocket message processing about to start...")

		wsClosedError = ws.processMessages(requestContext, conn, handleClientMessage(g, appConn, appUrls.message(appConn.id))) // we block here until Error or Done

		logger.Debug().Msgf("websocket message processing finished with %v", wsClosedError)
	}
}

func pushHandler(ws *wsConnections, maxPushBytes int) gin.HandlerFunc {
	return func(g *gin.Context) {
		logger := zerolog.Ctx(g.Request.Context()).With().Logger()
		logger.Debug().Msg("BEGIN")

		pushFinished := ws.pushStarted(g.Request.Context())
		defer func() { pushFinished(g.Writer.Status()) }()

		requestContext := g.Request.Context()
		tracer := otel.Tracer(config.OtelScope)
		tmpCtx, span := tracer.Start(requestContext, "push-message")
		defer span.End()
		span.AddEvent("push-request-received")
		requestContext = tmpCtx

		connectionIdStr := g.Param(connIdPathParamName)

		logger = logger.With().Str(ConnectionIDKey, connectionIdStr).Logger()

		if connectionIdStr == "" {
			logger.Info().Msgf("Missing path param: %s", connIdPathParamName)
			g.AbortWithStatus(http.StatusBadRequest)
			return
		}

		if g.Request.ContentLength > int64(maxPushBytes) {
			logger.Warn().Int64("contentLength", g.Request.ContentLength).Msgf("Refused a push of more than %d bytes", maxPushBytes)
			g.AbortWithStatus(http.StatusRequestEntityTooLarge)
			return
		}

		logger.Debug().Msg("waiting for input on wsconn...")
		requestBody, errReadRequest := io.ReadAll(http.MaxBytesReader(g.Writer, g.Request.Body, int64(maxPushBytes)))
		g.Request.Body.Close()
		var tooLarge *http.MaxBytesError
		if errors.As(errReadRequest, &tooLarge) {
			logger.Warn().Msgf("Refused a push of more than %d bytes", maxPushBytes)
			g.AbortWithStatus(http.StatusRequestEntityTooLarge)
			return
		}
		if errReadRequest != nil {
			logger.Error().Err(errReadRequest).Msgf("failed to read request body %T", g.Request.Body)
			g.JSON(http.StatusInternalServerError, nil)
			return
		}
		logger.Debug().Msg("ws message received")

		bodyAsString := string(requestBody)

		span.AddEvent("pushing")

		errPush := ws.push(requestContext, bodyAsString, ConnectionID(connectionIdStr))
		var oload loadmanagement.OverloadError
		if errors.As(errPush, &oload) {
			logger.Info().Err(errPush).Msg("shedding the pushes to the connection")
			g.Header("Retry-After", retryAfterSeconds(oload.RetryAfter))
			g.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
		if errors.Is(errPush, errConnectionGone) {
			logger.Info().Msg("ws connection gone")
			g.AbortWithStatus(http.StatusGone)
			return
		}
		if errors.Is(errPush, errSendLockTimeout) {
			logger.Info().Msg("the connection's send path didn't free up in time")
			g.AbortWithStatus(http.StatusTooManyRequests)
			return
		}
		if errors.Is(errPush, errClientWrite) {
			logger.Error().Err(errPush).Msg("failed to write to the client")
			g.AbortWithStatus(http.StatusBadGateway)
			return
		}
		if errPush != nil {
			logger.Error().Err(errPush).Str("connectionIdStr", connectionIdStr).Msgf("failed to push to connection")
			g.AbortWithStatus(http.StatusInternalServerError)
			return
		}

		span.AddEvent("pushed")

		g.Status(http.StatusNoContent)

		logger.Debug().Msg("END")
	}
}

// retryAfterSeconds formats a Retry-After value: whole seconds, rounded up, and at least 1.
func retryAfterSeconds(d time.Duration) string {
	return strconv.Itoa(max(1, int(math.Ceil(d.Seconds()))))
}

// disconnectHandler closes a connection on the app's request. The WebSocket is closed normally, and the app is notified
// at POST /ws/disconnected/{connectionId}, as when the client closes it. The answer is 204 whether the connection was
// found or not: either way, it doesn't exist any more, or won't for long.
func disconnectHandler(ws *wsConnections) gin.HandlerFunc {
	return func(g *gin.Context) {
		connectionIdStr := g.Param(connIdPathParamName)
		logger := zerolog.Ctx(g.Request.Context()).With().Str(ConnectionIDKey, connectionIdStr).Logger()

		if connectionIdStr == "" {
			logger.Info().Msgf("Missing path param: %s", connIdPathParamName)
			g.AbortWithStatus(http.StatusBadRequest)
			return
		}

		if ws.disconnect(ConnectionID(connectionIdStr)) {
			logger.Debug().Msg("closing the connection on the app's request")
		} else {
			logger.Info().Msg("the app asked to close a connection that doesn't exist")
		}

		g.Status(http.StatusNoContent)
	}
}

func cleanupResponse(response *http.Response) {
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
}
