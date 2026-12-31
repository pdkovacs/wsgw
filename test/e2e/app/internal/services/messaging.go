package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"wsgw/internal/contract"
	"wsgw/pkgs/httppool"
	"wsgw/pkgs/monitoring"
	"wsgw/test/e2e/app/internal/config"
	"wsgw/test/e2e/app/pgks/dto"

	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// NewWsgwHttpClient returns an HTTP/1.1 client for sending messages to wsgw. It keeps up to maxIdleConns idle
// connections for reuse, and reports the pool's metrics as e2e.app.wsgw.*. That has to be at least the number of
// pushes that run at once, or closed connections pile up in TIME_WAIT.
func NewWsgwHttpClient(maxIdleConns int) (http.Client, error) {
	client, err := httppool.NewClient(httppool.Options{
		MaxIdleConns: maxIdleConns,
		Timeout:      90 * time.Second,
		MetricPrefix: "e2e.app.wsgw",
		OtelScope:    config.OtelScope,
	})
	if err != nil {
		return http.Client{}, err
	}
	return *client, nil
}

// pushCounter returns the function that counts a push by wsgw's status, or "error" if there was no answer.
var pushCounter = sync.OnceValue(func() func(ctx context.Context, status string) {
	counter := monitoring.CreateCounter(config.OtelScope, "e2e.app.pushes", "Pushes to wsgw, by the status of its answer")
	return func(ctx context.Context, status string) {
		counter.Add(ctx, 1, metric.WithAttributes(attribute.String("status", status)))
	}
})

func PushMessage(ctx context.Context, httpClient http.Client, wsgwUrl string, userId string, message *dto.E2EMessage, wsConnIds []string, discardConnId func(connId string)) error {
	logger0 := zerolog.Ctx(ctx).With().Str("wsgwUrl", wsgwUrl).Logger()
	logger0.Debug().Str("recipient", userId).Any("msg", message).Int("targetConnectionCount", len(wsConnIds)).Msg("message to send...")

	var err error
	countPush := pushCounter()

	tracer := otel.Tracer(config.OtelScope)
	userCtx, userSpan := tracer.Start(
		ctx,
		"send-message",
		trace.WithAttributes(attribute.String("runId", message.TestRunId)),
	)
	defer userSpan.End()

	for _, connId := range wsConnIds {
		url := fmt.Sprintf("%s%s/%s", wsgwUrl, contract.MessagePath, connId)
		logger := logger0.With().Str("url", url).Logger()

		deviceCtx, deviceSpan := tracer.Start(
			userCtx,
			"send-message-to-userdevice",
			trace.WithAttributes(
				attribute.String("runId", message.TestRunId),
				attribute.String("msgId", message.Id),
				attribute.String("destination", message.Destination),
			),
		)

		// "Multiplex" a single message
		message.Destination = connId
		message.SetSentAt()
		message.TraceData = monitoring.InjectTraceData(deviceCtx)

		messageAsString, marshalErr := json.Marshal(message)
		if marshalErr != nil {
			deviceSpan.RecordError(fmt.Errorf("while marshalling message: %w", marshalErr))
			deviceSpan.SetStatus(codes.Error, "failed to marshal message")
			deviceSpan.End()

			logger.Error().Err(marshalErr).Any("messageIn", message).Msg("failed to marshal message")

			continue
		}

		logger.Debug().Msg("address to send to...")
		req, createReqErr := http.NewRequestWithContext(deviceCtx, http.MethodPost, url, strings.NewReader(string(messageAsString)))
		if createReqErr != nil {
			logger.Error().Err(createReqErr).Msg("failed to create request")

			deviceSpan.RecordError(fmt.Errorf("while creating request: %w", createReqErr))
			deviceSpan.SetStatus(codes.Error, "failed to create request")
			deviceSpan.End()

			continue
		}

		monitoring.InjectIntoHeader(deviceCtx, req.Header)

		deviceSpan.AddEvent("sending-request")

		response, sendReqErr := httpClient.Do(req)
		if sendReqErr != nil {
			countPush(deviceCtx, "error")
			logger.Error().Err(sendReqErr).Str("connId", connId).Str("status", "error").Msg("push failed")
			err = errors.Join(err, sendReqErr)

			deviceSpan.RecordError(fmt.Errorf("while sending request: %w", sendReqErr))
			deviceSpan.SetStatus(codes.Error, "failed to send request")
			deviceSpan.End()

			continue
		}
		defer func() {
			_, _ = io.Copy(io.Discard, response.Body)
			response.Body.Close()
		}()

		countPush(deviceCtx, strconv.Itoa(response.StatusCode))
		if response.StatusCode != http.StatusNoContent {
			// 410 from a gateway that follows the backpressure contract, 404 from an older one
			if response.StatusCode == http.StatusGone || response.StatusCode == http.StatusNotFound {
				discardConnId(connId)
				logger.Debug().Str("connId", connId).Int("status", response.StatusCode).Msg("connection gone: discarding ws connection reference")
				deviceSpan.End()

				continue
			}

			logger.Error().Str("connId", connId).Int("status", response.StatusCode).Msg("push failed")
			err = errors.Join(err, fmt.Errorf("sending message to client finished with unexpected HTTP status: %v", response.StatusCode))

			deviceSpan.RecordError(fmt.Errorf("unexpected status: %v", response.StatusCode))
			deviceSpan.SetStatus(codes.Error, "failed to send request")
			deviceSpan.End()

			continue
		}
		deviceSpan.AddEvent("request-sent")

		deviceSpan.SetStatus(codes.Ok, "message sent to wsgw")
		deviceSpan.End()

		logger.Debug().
			Bool("ctxCancelledAfterEnd", deviceCtx.Err() != nil).
			Msg("context status after span end")
	}

	return err
}
