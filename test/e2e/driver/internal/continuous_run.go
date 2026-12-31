package internal

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	math_rand "math/rand"
	"net"
	"net/http"
	"sync"
	"time"
	"wsgw/internal/contract"
	"wsgw/test/e2e/app/pgks/dto"
	"wsgw/test/e2e/app/pgks/security"
	"wsgw/test/e2e/driver/internal/config"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

const (
	// The wait before an attempt to connect again is random, up to a limit that doubles from the first to the last of these.
	minReconnectBackoff = 100 * time.Millisecond
	maxReconnectBackoff = 2 * time.Second
	// lastDeliveriesWait is how long a continuous run waits for deliveries after it has sent its last message.
	lastDeliveriesWait = 5 * time.Second
)

// connectionRecord is what became of a client's connection, for the run's report.
type connectionRecord struct {
	User         string    `json:"user"`
	ConnectionId string    `json:"connectionId"`
	OpenedAt     time.Time `json:"openedAt"`
	// FailedAttempts is how many attempts to connect failed right before this one succeeded.
	FailedAttempts int `json:"failedAttempts"`
	// EndedAt is null if the connection was open until the end of the run.
	EndedAt   *time.Time `json:"endedAt"`
	EndReason string     `json:"endReason,omitempty"`
}

// messageRecord is what became of a message, for the run's report. Each message has one recipient.
type messageRecord struct {
	Id     string    `json:"id"`
	User   string    `json:"user"`
	SentAt time.Time `json:"sentAt"`
	// DeliveredAt is null if the message didn't arrive.
	DeliveredAt *time.Time `json:"deliveredAt"`
	// Deliveries is more than 1 if the message arrived repeatedly.
	Deliveries int `json:"deliveries"`
	// SendError is what went wrong when the driver asked the app to send the message. The message may arrive nevertheless.
	SendError string `json:"sendError,omitempty"`
}

type continuousRunReport struct {
	RunId       string              `json:"id"`
	StartedAt   time.Time           `json:"startedAt"`
	EndedAt     time.Time           `json:"endedAt"`
	Connections []*connectionRecord `json:"connections"`
	Messages    []*messageRecord    `json:"messages"`
}

// continuousRun sends every user a message in each interval, and connects the clients again whose connections end. It
// reports what became of each connection and of each message. It is for watching how failures affect the clients, and
// doesn't measure the performance.
type continuousRun struct {
	conf       config.Config
	users      []security.PasswordCredentials
	duration   time.Duration
	interval   time.Duration
	httpClient *http.Client
	// connectClient is for opening the WebSockets. It gives up early, as an instance that is gone may not answer at all.
	connectClient *http.Client

	mux         sync.Mutex
	report      continuousRunReport
	messageById map[string]*messageRecord
}

func newContinuousRun(conf config.Config, userCount int, duration time.Duration, interval time.Duration) *continuousRun {
	return &continuousRun{
		conf:       conf,
		users:      conf.PasswordCredentials[:min(userCount, len(conf.PasswordCredentials))],
		duration:   duration,
		interval:   interval,
		httpClient: newHTTPClient(),
		connectClient: &http.Client{Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
			ResponseHeaderTimeout: 5 * time.Second,
		}},
		report:      continuousRunReport{RunId: uuid.NewString(), Connections: []*connectionRecord{}, Messages: []*messageRecord{}},
		messageById: map[string]*messageRecord{},
	}
}

// run returns when the duration has passed, and the last messages had time to arrive. It fails if one of the clients can't
// connect at the start.
func (r *continuousRun) run(ctx context.Context) (continuousRunReport, error) {
	clientsCtx, stopClients := context.WithCancel(ctx)
	defer stopClients()

	r.report.StartedAt = time.Now()
	firstConnects := make(chan error, len(r.users))
	var clients sync.WaitGroup
	for _, user := range r.users {
		clients.Go(func() { r.keepConnected(clientsCtx, user, firstConnects) })
	}
	var connectErrs []error
	for range r.users {
		connectErrs = append(connectErrs, <-firstConnects)
	}
	if err := errors.Join(connectErrs...); err != nil {
		stopClients()
		clients.Wait()
		return continuousRunReport{}, err
	}

	r.sendMessages(ctx)
	sleep(ctx, lastDeliveriesWait)
	stopClients()
	clients.Wait()

	r.mux.Lock()
	defer r.mux.Unlock()
	r.report.EndedAt = time.Now()
	return r.report, ctx.Err()
}

// keepConnected connects the user, and connects them again whenever the connection ends, until ctx is done. It sends how
// the first attempt went to firstConnect, and gives up if that failed.
func (r *continuousRun) keepConnected(ctx context.Context, user security.PasswordCredentials, firstConnect chan<- error) {
	logger := zerolog.Ctx(ctx).With().Str("clientUser", user.Username).Logger()
	ctx = logger.WithContext(ctx)

	ws := newWSClient(r.conf.WsgwUri)
	ws.httpClient = r.connectClient
	ended := make(chan string, 1)
	ws.onEnd = func(reason string) { ended <- reason }

	var receiving sync.WaitGroup
	defer receiving.Wait()
	receiving.Go(func() {
		for {
			select {
			case msg := <-ws.msgFromAppChan:
				r.recordDelivery(ctx, user.Username, msg)
			case <-ctx.Done():
				return
			}
		}
	})

	backoff := minReconnectBackoff
	failedAttempts := 0
	for first := true; ctx.Err() == nil; {
		response, err := ws.connect(ctx, r.report.RunId, user.Username, user.Password)
		if first {
			firstConnect <- err
			if err != nil {
				return
			}
			first = false
		}
		if err != nil {
			failedAttempts++
			sleep(ctx, time.Duration(math_rand.Int63n(int64(backoff))))
			backoff = min(2*backoff, maxReconnectBackoff)
			continue
		}

		connection := r.recordOpened(user.Username, response.Header.Get(contract.ConnectionIDHeaderKey), failedAttempts)
		backoff = minReconnectBackoff
		failedAttempts = 0

		reason := <-ended
		if ctx.Err() != nil {
			return // It was open until the end of the run
		}
		logger.Info().Str(contract.ConnectionIDKey, connection.ConnectionId).Str("reason", reason).Msg("the connection has ended, connecting again")
		r.recordEnded(connection, reason)
		// Clients that lose their connections at the same time shouldn't come back at the same time
		sleep(ctx, time.Duration(math_rand.Int63n(int64(backoff))))
	}
}

func (r *continuousRun) recordOpened(user string, connId string, failedAttempts int) *connectionRecord {
	r.mux.Lock()
	defer r.mux.Unlock()
	connection := &connectionRecord{User: user, ConnectionId: connId, OpenedAt: time.Now(), FailedAttempts: failedAttempts}
	r.report.Connections = append(r.report.Connections, connection)
	return connection
}

func (r *continuousRun) recordEnded(connection *connectionRecord, reason string) {
	now := time.Now()
	r.mux.Lock()
	defer r.mux.Unlock()
	connection.EndedAt = &now
	connection.EndReason = reason
}

func (r *continuousRun) recordDelivery(ctx context.Context, user string, msg string) {
	now := time.Now()
	logger := zerolog.Ctx(ctx)
	parsed, err := parseMsg(msg)
	if err != nil {
		logger.Error().Err(err).Str("msgFromApp", msg).Msg("failed to parse message")
		return
	}

	r.mux.Lock()
	defer r.mux.Unlock()
	message, known := r.messageById[parsed.Id]
	if !known || message.User != user {
		logger.Error().Str("msgId", parsed.Id).Msg("received a message that wasn't for this client")
		return
	}
	message.Deliveries++
	if message.DeliveredAt == nil {
		message.DeliveredAt = &now
	}
}

// sendMessages returns when the app has answered all requests.
func (r *continuousRun) sendMessages(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, r.duration)
	defer cancel()

	var requests sync.WaitGroup
	defer requests.Wait()
	// A request may take longer than the run goes on
	requestCtx := context.WithoutCancel(ctx)

	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		for _, user := range r.users {
			requests.Go(func() { r.sendMessage(requestCtx, user.Username) })
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
		}
	}
}

func (r *continuousRun) sendMessage(ctx context.Context, recipient string) {
	sender := r.conf.PasswordCredentials[0]
	record := &messageRecord{Id: rand.Text(), User: recipient, SentAt: time.Now()}
	r.mux.Lock()
	r.report.Messages = append(r.report.Messages, record)
	r.messageById[record.Id] = record
	r.mux.Unlock()

	message := dto.E2EMessage{
		TestRunId:  r.report.RunId,
		Id:         record.Id,
		Sender:     sender.Username,
		Recipients: []string{recipient},
		Data:       fmt.Sprintf("[%s] %s", record.Id, "a test message"),
	}
	message.SetSentAt()

	if err := sendInBulk(ctx, r.httpClient, []dto.E2EMessage{message}, bulkEndpoint(r.conf), sender); err != nil {
		r.mux.Lock()
		record.SendError = err.Error()
		r.mux.Unlock()
	}
}

func sleep(ctx context.Context, duration time.Duration) {
	select {
	case <-time.After(duration):
	case <-ctx.Done():
	}
}
