package wsgw

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"
	"wsgw/internal/appclient"
	"wsgw/internal/config"
	"wsgw/internal/contract"
	"wsgw/pkgs/congestion"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
)

type wsIOAdapter struct {
	wsConn *websocket.Conn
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

var errAppConnAuthn = errors.New("authnError")
var errAppConnAccepting = errors.New("appError")

// Relays the connection request to the backend's `GET /ws/connect/{connectionId}` endpoint. It returns nil if the app
// accepts the connection.
//
// The app has waitTimeout to answer, establishing the HTTP connection included; appclient.TimeoutError when it doesn't.
func relayConnectToApp(requestCtx context.Context, app *appclient.Client, r *http.Request, connId contract.ConnectionID, waitTimeout time.Duration) error {
	logger := zerolog.Ctx(r.Context()).With().Logger()

	status, err := app.Send(requestCtx, http.MethodGet, app.ConnectURL(connId), nil, r.Header, waitTimeout)
	if err != nil {
		logger.Error().Err(err).AnErr("cause", errors.Unwrap(err)).Msg("failed to send request")
		return err
	}

	if status == http.StatusUnauthorized {
		logger.Info().Msg("Authentication failed")
		return errAppConnAuthn
	}

	if !appclient.IsSuccess(status) {
		logger.Info().Msgf("Received status code %d", status)
		return errAppConnAccepting
	}

	logger.Debug().Msgf("app has accepted: %v", connId)

	return nil
}

// connectHandler calls `authenticateClient` if it is not `nil` to authenticate the client,
// then notifies the application of the new WS connection
func connectHandler(
	app *appclient.Client,
	ws *wsConnections,
	admission *connectAdmission,
	relays *relays,
	loadBalancerAddress string,
	createConnectionId func(ctx context.Context) contract.ConnectionID,
	ackWithNewConnId bool,
	clusterSupport *ClusterSupport,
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
		connId := createConnectionId(requestContext)
		if clusterSupport != nil {
			connId = withRunId(clusterSupport.myRunId, connId)
		}
		zerolog.Ctx(requestContext).Debug().Str(contract.ConnectionIDKey, string(connId)).Msg("connectionId created")
		conn, stoppingErr := ws.register(connId)
		if stoppingErr != nil {
			admitted()
			zerolog.Ctx(requestContext).Info().Err(stoppingErr).Msg("refused a connect")
			g.Header("Retry-After", retryAfterSeconds(0))
			g.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
		defer ws.handlerFinished()
		defer ws.remove(conn)

		if clusterSupport != nil {
			// Before the app learns of the id, too: it may push through any instance. A failure is logged, and leaves the
			// connection reachable through this instance only, until the cluster support makes up for it.
			_ = clusterSupport.registerConnection(requestContext, conn.id)
			defer func() { _ = clusterSupport.deregisterConnection(requestContext, conn.id) }()
		}

		start := time.Now()
		clientConnectErr := relayConnectToApp(requestContext, app, g.Request, conn.id, admission.settings.ConnectWaitTimeout)
		latency := time.Since(start)
		admitted()

		var timeout appclient.TimeoutError
		switch {
		case errors.As(clientConnectErr, &timeout):
			zerolog.Ctx(g.Request.Context()).Info().Str("phase", string(timeout.Phase)).Dur("latency", latency).Msg("the app didn't answer the connect in time")
			admission.timedOut(requestContext, latency, timeout.Phase)
		case errors.Is(clientConnectErr, appclient.ErrUnreachable), errors.Is(clientConnectErr, appclient.ErrInternal):
			// No answer from the app (refused, reset, unresolvable, or nothing sent): not a latency sample.
		default:
			admission.answered(requestContext, latency) // a refusal is an answer, too
		}

		if clientConnectErr != nil {
			switch {
			case errors.Is(clientConnectErr, appclient.ErrTimeout):
				g.AbortWithStatus(http.StatusGatewayTimeout)
			case errors.Is(clientConnectErr, errAppConnAccepting), errors.Is(clientConnectErr, appclient.ErrUnreachable):
				g.AbortWithStatus(http.StatusBadGateway)
			case errors.Is(clientConnectErr, errAppConnAuthn):
				g.AbortWithStatus(http.StatusUnauthorized)
			default:
				g.AbortWithStatus(http.StatusInternalServerError)
			}
			return
		}

		logger := zerolog.Ctx(requestContext).With().Str(contract.ConnectionIDKey, string(conn.id)).Logger()

		// logger = logger.().Str(logging.UnitLogger, "connectHandler").Str(contract.ConnectionIDKey, string(conn.id)).Logger()

		if ackWithNewConnId {
			g.Writer.Header().Set(contract.ConnectionIDHeaderKey, string(conn.id))
		}

		// Relays the client's frames to the app, once the connection is open, and then the end of the connection.
		relay := relays.newRelay(conn.id, g.Request.Header)

		wsConn, subsErr := websocket.Accept(g.Writer, g.Request, &websocket.AcceptOptions{
			OriginPatterns: []string{loadBalancerAddress},
		})
		if subsErr != nil {
			logger.Error().Err(subsErr).Msgf("failed to accept ws connection request")
			_ = g.Error(subsErr)
			// Remove the connection before notifying the app so a push gets 410 right away instead of waiting for it to open.
			ws.remove(conn)
			// The request hasn't been hijacked, so its context is canceled if the client goes away.
			clientDisconnectCtx, clientDisconnectSpan := tracer.Start(context.WithoutCancel(requestContext), "new-ws-disconnect")
			defer clientDisconnectSpan.End()
			relay.finish(clientDisconnectCtx)
			return
		}

		var wsClosedError error
		defer func() {
			clientDisconnectCtx, clientDisconnectSpan := tracer.Start(requestContext, "new-ws-disconnect")
			defer clientDisconnectSpan.End()

			switch {
			case errors.Is(wsClosedError, errOpenedTooLate):
				wsConn.Close(websocket.StatusTryAgainLater, "registration too late")
			case errors.Is(wsClosedError, errGatewayStopping):
				wsConn.Close(websocket.StatusGoingAway, "the gateway is stopping")
			default:
				wsConn.Close(websocket.StatusNormalClosure, "")
			}

			// After the frames that the client sent before the end.
			relay.finish(clientDisconnectCtx)

			switch {
			case wsClosedError == nil,
				errors.Is(wsClosedError, context.Canceled),
				errors.Is(wsClosedError, context.DeadlineExceeded),
				errors.Is(wsClosedError, errOpenedTooLate),
				errors.Is(wsClosedError, errGatewayStopping):
				// An ordinary end
			default:
				logger.Error().Err(wsClosedError).Msg("the connection ended with an error")
			}
		}()

		if wsClosedError = ws.open(requestContext, conn, &wsIOAdapter{wsConn}); wsClosedError != nil {
			logger.Info().Err(wsClosedError).Msg("the connection couldn't be opened")
			return
		}

		logger.Debug().Msg("connection open, websocket message processing about to start...")

		wsClosedError = ws.processMessages(requestContext, conn, relay) // we block here until Error or Done

		logger.Debug().Err(wsClosedError).Msg("websocket message processing finished")
	}
}

func pushHandler(ws *wsConnections, maxPushBytes int, clusterSupport *ClusterSupport) gin.HandlerFunc {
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

		connectionIdStr := g.Param(contract.ConnIdPathParamName)

		logger = logger.With().Str(contract.ConnectionIDKey, connectionIdStr).Logger()

		if connectionIdStr == "" {
			logger.Info().Msgf("Missing path param: %s", contract.ConnIdPathParamName)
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

		if clusterSupport != nil && !ws.has(contract.ConnectionID(connectionIdStr)) {
			span.AddEvent("forwarding")
			answer, errForward := clusterSupport.forwardPush(requestContext, contract.ConnectionID(connectionIdStr), bodyAsString)
			if errors.Is(errForward, errOwnerNotFound) {
				logger.Info().Msg("ws connection not found in cluster")
				ws.countPush(requestContext, pushConnectionGone)
				g.AbortWithStatus(http.StatusGone)
				return
			}
			switch {
			case errForward == nil:
				ws.countPush(requestContext, pushForwarded)
			case requestContext.Err() != nil:
				ws.countPush(requestContext, pushCanceled)
			default:
				ws.countPush(requestContext, pushForwardingFailed)
			}
			answerFromOwner(g, answer, errForward)
			return
		}

		span.AddEvent("pushing")

		errPush := ws.push(requestContext, bodyAsString, contract.ConnectionID(connectionIdStr))
		var oload congestion.OverloadError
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

// answerFromOwner answers the app's request with what the instance that owns the connection answered to it.
func answerFromOwner(g *gin.Context, answer peerAnswer, err error) {
	switch {
	case errors.Is(err, errForwardFailed):
		// The owner is registered, but unreachable. Only the sweeper may declare it dead: the app can try again, and gets
		// 410 once the owner's heartbeat has expired, and its connections are reaped.
		g.AbortWithStatus(http.StatusBadGateway)
	case err != nil:
		g.AbortWithStatus(http.StatusInternalServerError)
	default:
		if answer.retryAfter != "" {
			g.Header("Retry-After", answer.retryAfter)
		}
		g.Status(answer.status)
	}
}

// retryAfterSeconds formats a Retry-After value: whole seconds, rounded up, and at least 1.
func retryAfterSeconds(d time.Duration) string {
	return strconv.Itoa(max(1, int(math.Ceil(d.Seconds()))))
}

// disconnectHandler closes a connection on the app's request. The WebSocket is closed normally, and the app is notified
// at POST /ws/disconnected/{connectionId}, as when the client closes it. The answer is 204 whether the connection was
// found or not: either way, it doesn't exist any more, or won't for long.
func disconnectHandler(ws *wsConnections, clusterSupport *ClusterSupport) gin.HandlerFunc {
	return func(g *gin.Context) {
		connectionIdStr := g.Param(contract.ConnIdPathParamName)
		logger := zerolog.Ctx(g.Request.Context()).With().Str(contract.ConnectionIDKey, connectionIdStr).Logger()

		if connectionIdStr == "" {
			logger.Info().Msgf("Missing path param: %s", contract.ConnIdPathParamName)
			g.AbortWithStatus(http.StatusBadRequest)
			return
		}

		if ws.disconnect(contract.ConnectionID(connectionIdStr)) {
			logger.Debug().Msg("closing the connection on the app's request")
		} else if clusterSupport != nil {
			answer, err := clusterSupport.forwardDisconnect(g.Request.Context(), contract.ConnectionID(connectionIdStr))
			if !errors.Is(err, errOwnerNotFound) {
				answerFromOwner(g, answer, err)
				return
			}
			logger.Info().Msg("the app asked to close a connection that doesn't exist in the cluster")
		} else {
			logger.Info().Msg("the app asked to close a connection that doesn't exist")
		}

		g.Status(http.StatusNoContent)
	}
}
