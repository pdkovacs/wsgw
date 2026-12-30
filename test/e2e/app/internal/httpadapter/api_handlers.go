package httpadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"sync"
	"wsgw/pkgs/monitoring"
	"wsgw/test/e2e/app/internal/app_errors"
	"wsgw/test/e2e/app/internal/config"
	"wsgw/test/e2e/app/internal/conntrack"
	"wsgw/test/e2e/app/internal/services"
	"wsgw/test/e2e/app/pgks/dto"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type APIHandler struct {
	wsgwUrl       string
	wsConnections conntrack.WsConnections
	metrics       *apiHandlerMetrics
	httpClient    http.Client
}

func newAPIHandler(
	wsgwUrl string,
	wsConnections conntrack.WsConnections,
	maxIdleWsgwConns int,
) *APIHandler {
	httpClient, err := services.NewWsgwHttpClient(maxIdleWsgwConns)
	if err != nil {
		panic(fmt.Sprintf("failed to create the HTTP client for wsgw: %v", err))
	}
	return &APIHandler{
		wsgwUrl:       wsgwUrl,
		wsConnections: wsConnections,
		metrics:       newAPIHandlerMetrics(),
		httpClient:    httpClient,
	}
}

func (h *APIHandler) messageHandler() func(g *gin.Context) {
	return func(g *gin.Context) {
		// TODO: Maybe use some concurrency budget
		// TODO: establish the request's own timeout from a query parameter
		requestCtx := context.WithoutCancel(g.Request.Context())
		h.metrics.messageRequestCounter.Add(requestCtx, 1)

		logger := zerolog.Ctx(requestCtx).With().Logger()
		context.AfterFunc(requestCtx, func() {
			logger.Debug().Err(context.Cause(requestCtx)).Str("stack", string(debug.Stack())).Msg("requestCtx canceled")
		})

		body, errReadBody := io.ReadAll(g.Request.Body)
		if errReadBody != nil {
			logger.Error().Err(errReadBody).Msg("failed to read request body")
			g.AbortWithStatus(http.StatusBadRequest)
			return
		}
		var messageIn dto.E2EMessage
		errMessageUnmarshal := json.Unmarshal(body, &messageIn)
		if errMessageUnmarshal != nil {
			logger.Error().Err(errMessageUnmarshal).Msg("failed to unmarshal request body into dto.E2EMessage")
			g.AbortWithStatus(http.StatusBadRequest)
			return
		}

		ctx := requestCtx
		if len(messageIn.TraceData) > 0 {
			ctx = monitoring.ExtractTraceData(ctx, messageIn.TraceData)
		}

		tracer := otel.Tracer(config.OtelScope)
		tmpCtx, handleMsgReqSpan := tracer.Start(ctx, "handle-send-message-request")
		defer handleMsgReqSpan.End()
		ctx = tmpCtx

		//-- A super rudimentary aggregation of the potentially many requests that will be issued here:
		status := http.StatusNoContent
		var errs error

		status, errs = h.pushMessage(ctx, messageIn)

		if errs == nil {
			g.Status(status)
			return
		}

		logger.Error().Err(errs).Msg("failed to send message")
		g.AbortWithStatusJSON(status, errs.Error())
	}
}

func (h *APIHandler) pushInBulk() func(g *gin.Context) {
	return func(g *gin.Context) {
		requestCtx := context.WithoutCancel(g.Request.Context())

		logger := zerolog.Ctx(requestCtx).With().Logger()
		context.AfterFunc(requestCtx, func() {
			logger.Debug().Err(context.Cause(requestCtx)).Str("stack", string(debug.Stack())).Msg("requestCtx canceled")
		})

		body, errReadBody := io.ReadAll(g.Request.Body)
		if errReadBody != nil {
			logger.Error().Err(errReadBody).Msg("failed to read request body")
			g.AbortWithStatus(http.StatusBadRequest)
			return
		}
		var allMessages []dto.E2EMessage
		errMessageUnmarshal := json.Unmarshal(body, &allMessages)
		if errMessageUnmarshal != nil {
			logger.Error().Err(errMessageUnmarshal).Msg("failed to unmarshal request body into dto.E2EMessage")
			g.AbortWithStatus(http.StatusBadRequest)
			return
		}

		//-- A super rudimentary aggregation of the potentially many requests that will be issued here:
		status := http.StatusNoContent

		if len(allMessages) == 0 {
			g.Status(status)
			return
		}
		h.metrics.messageRequestCounter.Add(requestCtx, int64(len(allMessages)), metric.WithAttributes(attribute.String("runId", allMessages[0].TestRunId)))

		var errs error

		logger.Debug().Int("msgCount", len(allMessages)).Msg("sending messages")
		for _, messageIn := range allMessages {
			msgCtx := requestCtx
			if len(messageIn.TraceData) > 0 {
				msgCtx = monitoring.ExtractTraceData(msgCtx, messageIn.TraceData)
			}
			pushStatus, pushErrs := h.pushMessage(msgCtx, messageIn)
			if pushStatus != http.StatusNoContent {
				status = pushStatus
			}
			errs = errors.Join(errs, pushErrs)
		}

		if errs == nil {
			g.Status(status)
			return
		}

		g.AbortWithStatusJSON(status, errs.Error())
	}
}

func (h *APIHandler) pushMessage(ctx context.Context, messageIn dto.E2EMessage) (int, error) {
	logger := zerolog.Ctx(ctx).With().Str("testRunId", messageIn.TestRunId).Logger()

	//////////////////////////////////////////////////////////////////////
	//-- Process by workers
	//--------------------------------------------------------------------
	userIdQueue := make(chan string, 1000)
	maxNumWorkers := 4
	numWorkers := min(len(messageIn.Recipients), maxNumWorkers)

	wgWorkUnits := sync.WaitGroup{}
	wgWorkUnits.Add(len(messageIn.Recipients))

	// The workers' results together
	status := http.StatusNoContent
	var errs error
	var resultMux sync.Mutex

	worker := func(id int) {
		workerLogger := logger.With().Str("worker", fmt.Sprintf("messageHandlerWorker-%d", id)).Logger()
		workerCtx := workerLogger.WithContext(ctx)
		context.AfterFunc(ctx, func() {
			workerLogger.Debug().Str("stack", string(debug.Stack())).Msg("worker context canceled")
		})
		keepOn := true

		for keepOn {
			select {
			case userId, ok := <-userIdQueue:
				if !ok {
					workerLogger.Debug().Msg("no more work")
					keepOn = false
					break
				}
				workerLogger.Debug().Msg("working")

				// A copy, because the other workers are sending the same message
				message := messageIn
				// We don't want this metainfo to be a potentially huge payload, since we don't think push-messages
				// should have huge payloads.
				message.Recipients = []string{userId}

				// Skip error logging, callees did it with enough detail already
				pushStatus, pushErrors := h.pushMessageToUserDevices(workerCtx, message, userId)
				resultMux.Lock()
				if pushStatus != http.StatusNoContent {
					status = pushStatus
				}
				errs = errors.Join(errs, pushErrors)
				resultMux.Unlock()
				wgWorkUnits.Done()
			case <-workerCtx.Done():
				workerLogger.Debug().Msg("ctx done")
				keepOn = false
			}
		}
		workerLogger.Debug().Msg("worker exiting")
	}
	for i := range numWorkers {
		go worker(i)
	}

	logger.Debug().Int("numRecipients", len(messageIn.Recipients)).Int("numWorkers", numWorkers).Msg("feeding workers")
	for _, userId := range messageIn.Recipients {
		if cap(userIdQueue) <= len(userIdQueue)+1 {
			logger.Warn().Msg("userIdQueue at full capacity")
		}
		userIdQueue <- string(userId)
	}
	logger.Debug().Msg("waiting for all recipients to be processed...")
	wgWorkUnits.Wait()
	logger.Debug().Msg("all recipients have been processed")
	close(userIdQueue)
	//////////////////////////////////////////////////////////////////////

	if errs != nil {
		logger.Error().Err(errs).Msg("failed to send message")
	}

	return status, errs
}

func (h *APIHandler) pushMessageToUserDevices(ctx context.Context, message dto.E2EMessage, userId string) (int, error) {
	logger := zerolog.Ctx(ctx).With().Str("userId", userId).Logger()

	status := http.StatusNoContent

	tracer := otel.Tracer(config.OtelScope)
	tmpCtx, findDevicesSpan := tracer.Start(ctx, "find-user-devices")
	ctx = tmpCtx

	wsConnIds, err := h.wsConnections.GetConnections(ctx, userId)
	if err != nil {
		logger.Error().Err(err).Msg("failed to get wsgw connection-ids for user")
		status = http.StatusInternalServerError

		findDevicesSpan.End()
		return status, errors.Join(nil, err)
	}

	if wsConnIds == nil {
		logger.Info().Msg("user has no wsgw connection open")
		status = http.StatusNotFound

		findDevicesSpan.End()
		return status, err
	}

	deleteConnId := func(connId string) {
		h.wsConnections.RemoveConnection(ctx, userId, connId)
		h.metrics.staleWsConnIdCounter.Add(ctx, 1)
	}

	findDevicesSpan.End()

	errProcessMessage := services.PushMessage(ctx, h.httpClient, h.wsgwUrl, userId, message, wsConnIds, deleteConnId)

	if errProcessMessage != nil {
		var badRequest *app_errors.BadRequest
		if errors.As(errProcessMessage, &badRequest) {
			status = http.StatusBadRequest
			err = badRequest
			return status, err
		}
		status = http.StatusInternalServerError
		return status, errProcessMessage
	}

	return status, err
}
