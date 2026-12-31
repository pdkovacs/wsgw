package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"wsgw/pkgs/monitoring"
	"wsgw/test/e2e/app/pgks/dto"
	"wsgw/test/e2e/app/pgks/security"
	"wsgw/test/e2e/driver/internal/config"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	numCoroutines int = 16
)

func newHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConnsPerHost:   numCoroutines,
			ResponseHeaderTimeout: 90 * time.Second,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 10 * time.Second,
		},
		Timeout: 90 * time.Second,
	}
}

type testRun struct {
	userCount         int
	testDataChunkSize int
	runId             string
	dlvrTracker       *deliveryTracker
	dlvrTimes         *deliveryTimes
	monitoring        *clientMonitoring
	clients           []*client
	notifyCompleted   func()
	httpClient        *http.Client
}

func newTestRun(userCount int, testDataPartionCount int, notifyCompleted func()) *testRun {
	runId := uuid.NewString()
	monitoring := createMetrics(runId)

	return &testRun{
		userCount:         userCount,
		testDataChunkSize: testDataPartionCount,
		runId:             runId,
		dlvrTracker:       newDeliveryTracker(),
		dlvrTimes:         &deliveryTimes{},
		monitoring:        monitoring,
		notifyCompleted:   notifyCompleted,
		httpClient:        newHTTPClient(),
	}
}

func (r *testRun) createConnectRunClients(ctx context.Context, conf config.Config) error {
	testUsers := conf.PasswordCredentials
	if r.userCount > 0 {
		testUsers = conf.PasswordCredentials[:r.userCount]
	}

	logger := zerolog.Ctx(ctx).With().Logger()

	clients := []*client{}

	allUserNames := []string{}
	wg := sync.WaitGroup{}
	mux := sync.RWMutex{}
	var errs []error
	for _, credentials := range testUsers {
		wg.Go(func() {
			cli := newClient(credentials, conf.WsgwUri, r.dlvrTracker, r.dlvrTimes, r.monitoring, r.runId)
			clientContext := zerolog.Ctx(ctx).With().Str("clientUser", credentials.Username).Logger().WithContext(ctx)
			if connErr := cli.connectAndListen(clientContext); connErr != nil {
				logger.Error().Stack().Err(connErr).Msg("connectAndListen")
				mux.Lock()
				errs = append(errs, connErr)
				mux.Unlock()
				return
			}

			mux.Lock()
			defer mux.Unlock()
			clients = append(clients, cli)
			allUserNames = append(allUserNames, credentials.Username)
		})
	}
	wg.Wait()

	if err := errors.Join(errs...); err != nil {
		return err
	}

	tracer := otel.Tracer(config.OtelScope)
	for _, cli := range clients {
		msg := cli.createMessage(ctx, allUserNames)
		// Span is created here — before the message enters pendingDeliveries and before
		// any HTTP request is sent — so processMsgFromApp can safely call span.AddEvent
		// without a data race on msg.span.
		msgTraceCtx, msgSpan := tracer.Start(
			ctx,
			"request-sending-message",
			trace.WithNewRoot(),
			trace.WithAttributes(attribute.String("runId", r.runId)),
		)
		msg.span = msgSpan
		msg.traceData = monitoring.InjectTraceData(msgTraceCtx)
		r.dlvrTracker.pendingDeliveries[msg.id] = msg
	}

	testData := r.dlvrTracker.pendingDeliveries
	r.sendTestData(ctx, testData, bulkEndpoint(conf), conf.PasswordCredentials[0])
	logger.Debug().Msg("test for all clients started")

	r.dlvrTracker.watchDraining(r.notifyCompleted)

	r.clients = clients

	return nil
}

// bulkEndpoint is where the app takes messages to send.
func bulkEndpoint(conf config.Config) string {
	return conf.AppServiceUrl + "/api/messages-in-bulk"
}

func (r *testRun) sendTestData(ctx context.Context, allMessages map[string]*message, endpoint string, epCredentials security.PasswordCredentials) error {
	logger := zerolog.Ctx(ctx).With().Str("endpoint", endpoint).Logger()

	logger.Debug().Msg("BEGIN")

	messagesToSend := []dto.E2EMessage{}

	logger.Debug().Int("msgCount", len(allMessages)).Msg("sending messages in bulk")
	for _, msg := range allMessages {
		recips := []string{}
		for _, recip := range msg.recipients {
			recips = append(recips, string(recip))
		}

		msgDto := dto.E2EMessage{
			TestRunId:  msg.testRunId,
			Id:         msg.id,
			Sender:     msg.sender.Username,
			Recipients: recips,
			Data:       msg.text,
			TraceData:  msg.traceData,
		}
		if len(msgDto.TraceData) == 0 {
			msgDto.TraceData = monitoring.InjectTraceData(ctx)
		}
		msgDto.SetSentAt()

		messagesToSend = append(messagesToSend, msgDto)
	}

	var errs error
	var errsMux sync.Mutex

	var wg sync.WaitGroup
	for c := range slices.Chunk(messagesToSend, r.testDataChunkSize) {
		wg.Go(func() {
			if err := sendInBulk(ctx, r.httpClient, c, endpoint, epCredentials); err != nil {
				errsMux.Lock()
				defer errsMux.Unlock()
				errs = errors.Join(errs, err)
			}
		})
	}
	wg.Wait()

	logger.Debug().Msg("END")
	return errs
}

func sendInBulk(ctx context.Context, httpClient *http.Client, messages []dto.E2EMessage, endpoint string, epCredentials security.PasswordCredentials) error {
	logger := zerolog.Ctx(ctx).With().Str("endpoint", endpoint).Logger()
	message, marshalErr := json.Marshal(messages)
	if marshalErr != nil {
		logger.Error().Err(marshalErr).Msg("failed to marshal message")
	}

	req, createReqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(message)))
	if createReqErr != nil {
		logger.Error().Err(createReqErr).Msg("failed to create request")
		return createReqErr
	}
	req.Header = createBasicAuthnHeader(epCredentials.Username, epCredentials.Password)
	req.Header.Set("Content-Type", "application/json")

	monitoring.InjectIntoHeader(ctx, req.Header)

	response, sendReqErr := httpClient.Do(req)
	if sendReqErr != nil {
		logger.Error().Err(sendReqErr).Msgf("failed to send request: %#v", sendReqErr)
		return sendReqErr
	}
	defer func() {
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
	}()

	if response.StatusCode != http.StatusNoContent {
		logger.Error().Str("endpoint", endpoint).Int("statusCode", response.StatusCode).Msg("failed to send request")
		return fmt.Errorf("sending message to client finished with unexpected HTTP status: %v", response.StatusCode)
	}

	return nil
}

func (r *testRun) recordDeliverySummary(ctx context.Context) {
	if summary, delivered := r.dlvrTimes.summarize(); delivered {
		r.monitoring.recordDeliverySummary(ctx, summary)
	}
}

func (r *testRun) forceEndOutstandingMessageSpans(reason string) int {
	outstanding := r.dlvrTracker.drainPending()
	for _, msg := range outstanding {
		msg.span.SetStatus(codes.Error, reason)
		msg.span.AddEvent(
			"forced-end",
			trace.WithAttributes(attribute.String("reason", reason)),
		)
		msg.span.End()
	}
	return len(outstanding)
}
