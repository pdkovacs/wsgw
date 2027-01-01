package wsgw

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"wsgw/internal/config"
	"wsgw/internal/contract"
	"wsgw/pkgs/congestion"
	"wsgw/pkgs/monitoring"

	"github.com/coder/websocket"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type connection struct {
	id contract.ConnectionID

	// wsIo is set by open; read it only once the connection is open.
	wsIo  wsIO
	state *connState

	// sendLock is held by whoever writes to the client: a channel of one, so that waiting for it can time out.
	sendLock chan struct{}
	// sendLockTimeoutBreaker sheds the pushes to this connection when too many of them time out on sendLock.
	sendLockTimeoutBreaker *congestion.CircuitBreaker

	connClosed chan websocket.CloseError
	readErr    chan error
	// closeRequested is closed when the connection is to end: the app asked for it (POST /disconnect/{id}), a write to
	// the client failed, or the gateway is stopping.
	closeRequested chan struct{}
	closeOnce      sync.Once
	// closeReason is set before closeRequested is closed; read it only after that.
	closeReason error
}

func newConnection(connId contract.ConnectionID, breaker *congestion.CircuitBreaker) *connection {
	return &connection{
		id:                     connId,
		state:                  newConnState(),
		sendLock:               make(chan struct{}, 1),
		sendLockTimeoutBreaker: breaker,
		connClosed:             make(chan websocket.CloseError, 1),
		readErr:                make(chan error, 1),
		closeRequested:         make(chan struct{}),
	}
}

// requestClose makes the connection's message loop end with reason, which closes the WebSocket and notifies the app. A
// connection that is still being established ends as soon as its message loop starts. Only the first call counts.
func (conn *connection) requestClose(reason error) {
	conn.closeOnce.Do(func() {
		conn.closeReason = reason
		close(conn.closeRequested)
	})
}

// open makes the connection usable for pushes through wsIo. It is to be called once, while the connection is connecting.
// It returns errOpenedTooLate if a push gave up waiting for it. pushWaited tells whether a push had to wait for the
// connection to open.
func (conn *connection) open(wsIo wsIO) (pushWaited bool, err error) {
	// Before the phase changes: pushes read it without a lock, once the connection is open.
	conn.wsIo = wsIo
	return conn.state.open()
}

// acquireSendLock waits for the send lock, for at most timeout. It reports whether it got the lock.
func (conn *connection) acquireSendLock(ctx context.Context, timeout time.Duration) (bool, error) {
	select {
	case conn.sendLock <- struct{}{}:
		return true, nil
	default:
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case conn.sendLock <- struct{}{}:
		return true, nil
	case <-timer.C:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (conn *connection) releaseSendLock() {
	<-conn.sendLock
}

// Pushes are tagged with flow and site, as in wsgw-jakarta: the PUSH flow's outbound hop.
var pushOutboundHop = metric.WithAttributes(attribute.String("flow", "push"), attribute.String("site", "gw_to_client"))

// The registration gate is not a hop: these meters count establishments that didn't complete, so they are tagged with
// the CONNECT flow, as in wsgw-jakarta.
var registrationGate = metric.WithAttributes(attribute.String("flow", "connect"), attribute.String("site", "registration"))

// From 50 µs to 10 s, the default send-lock timeout, as in wsgw-jakarta.
var pushDurationBuckets = []float64{
	0.00005, 0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10,
}

var pushInFlightBuckets = []float64{1, 2, 4, 8, 16, 32, 64, 128, 256, 512, 1024, 2048, 4096}

type wsMetrics struct {
	pushes               metric.Int64Counter
	pushDuration         metric.Float64Histogram
	pushInFlight         metric.Int64Histogram
	sendLockWait         metric.Float64Histogram
	sendLockTimeouts     metric.Int64Counter
	registrationWaits    metric.Int64Counter
	registrationTimeouts metric.Int64Counter
	deliveries           metric.Int64Counter
	writeErrors          metric.Int64Counter
	readErrors           metric.Int64Counter
	activeConnections    metric.Int64UpDownCounter
}

func newWsMetrics() wsMetrics {
	// Not with monitoring.CreateHistogram: it gives every histogram the unit {call}.
	meter := otel.Meter(config.OtelScope)
	pushDuration, err := meter.Float64Histogram("wsgw.push.duration",
		metric.WithDescription("Time the gateway takes to handle a push, by the HTTP status it answers with"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(pushDurationBuckets...))
	if err != nil {
		panic(err)
	}
	// A distribution rather than a gauge: a gauge is read once per export, and would miss a burst of pushes that is
	// over between two exports.
	pushInFlight, err := meter.Int64Histogram("wsgw.push.inflight",
		metric.WithDescription("Pushes being handled by the gateway, as seen by each push when it starts"),
		metric.WithUnit("{call}"),
		metric.WithExplicitBucketBoundaries(pushInFlightBuckets...))
	if err != nil {
		panic(err)
	}
	sendLockWait, err := meter.Float64Histogram("wsgw.send_lock.wait",
		metric.WithDescription("How long pushes wait for the connection's send path to free up, timeouts included"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(pushDurationBuckets...))
	if err != nil {
		panic(err)
	}

	return wsMetrics{
		pushes:               monitoring.CreateCounter(config.OtelScope, "wsgw.push.attempts", "Push attempts, by outcome"),
		pushDuration:         pushDuration,
		pushInFlight:         pushInFlight,
		sendLockWait:         sendLockWait,
		sendLockTimeouts:     monitoring.CreateCounter(config.OtelScope, "wsgw.send_lock.timeouts", "Pushes refused with 429, because the connection's send path didn't free up in time"),
		registrationWaits:    monitoring.CreateCounter(config.OtelScope, "wsgw.registration.waits", "Connections a push had to wait for, before they finished establishing: a benign race"),
		registrationTimeouts: monitoring.CreateCounter(config.OtelScope, "wsgw.registration.timeouts", "Connections flagged for termination, because a push gave up waiting for them to finish establishing"),
		deliveries:           monitoring.CreateCounter(config.OtelScope, "wsgw.deliveries", "Messages successfully written to the client WebSocket"),
		writeErrors:          monitoring.CreateCounter(config.OtelScope, "wsgw.write_errors", "Failed WebSocket writes to client"),
		readErrors:           monitoring.CreateCounter(config.OtelScope, "wsgw.read_errors", "Unexpected (non-close) WebSocket read errors"),
		activeConnections:    monitoring.CreateUpDownCounter(config.OtelScope, "wsgw.active_connections", "Active WebSocket connections", "{connection}"),
	}
}

// defaultClientWriteTimeout is how long a write to a client may take before the connection is given up. Longer than
// the default send-lock timeout, so that a client that doesn't keep up makes the pushes queued behind a write fail with
// 429 first. 20 s is also Tomcat's default for a blocking send, which wsgw-jakarta uses.
const defaultClientWriteTimeout = 20 * time.Second

// longestPush is how long a push can take at most, from when the gateway starts to handle it.
func longestPush(settings config.PushSettings) time.Duration {
	return settings.RegistrationWaitTimeout + settings.SendLockTimeout + defaultClientWriteTimeout
}

type wsConnections struct {
	settings           config.PushSettings
	clientWriteTimeout time.Duration
	// onRegistrationTimeout is called once per connection flagged for termination: an establishment that failed.
	onRegistrationTimeout func()

	wsMapMux sync.Mutex
	wsMap    map[contract.ConnectionID]*connection
	// stopping is set when the gateway stops: no connection is registered after that.
	stopping bool
	// handlers counts the connect handlers that have registered a connection, until they finish.
	handlers sync.WaitGroup

	pushesInFlight atomic.Int64
	metrics        wsMetrics
}

var errConnectionGone = errors.New("connection gone")
var errSendLockTimeout = errors.New("send lock timeout")
var errClientWrite = errors.New("failed to write to the client")
var errOpenedTooLate = errors.New("opened too late: a push gave up waiting for it")
var errGatewayStopping = errors.New("the gateway is stopping")

func newWsConnections(settings config.PushSettings) *wsConnections {
	return &wsConnections{
		settings:              settings,
		clientWriteTimeout:    defaultClientWriteTimeout,
		onRegistrationTimeout: func() {},
		wsMap:                 make(map[contract.ConnectionID]*connection),
		metrics:               newWsMetrics(),
	}
}

type wsIO interface {
	Close() error
	Write(ctx context.Context, msg string) error
	Read(ctx context.Context) (string, error)
}

// register puts a new connection in the registry, before it has its WebSocket. It is called before the app learns of the
// connection's id, so that a push the app sends for it always finds it. It returns errGatewayStopping after closeAll.
// Otherwise, the caller is to call handlerFinished when it is done with the connection.
func (wsconns *wsConnections) register(connId contract.ConnectionID) (*connection, error) {
	conn := newConnection(connId, congestion.NewCircuitBreaker(
		wsconns.settings.SendLockTimeoutCountWindow,
		wsconns.settings.SendLockTimeoutsPreemptThreshold,
		wsconns.settings.SendLockTimeoutPreemptHoldDown,
	))
	if err := wsconns.addConnection(conn); err != nil {
		return nil, err
	}
	return conn, nil
}

// addConnection puts the connection in the registry, in place of any other with the same id.
func (wsconns *wsConnections) addConnection(conn *connection) error {
	wsconns.wsMapMux.Lock()
	defer wsconns.wsMapMux.Unlock()
	if wsconns.stopping {
		return errGatewayStopping
	}
	wsconns.wsMap[conn.id] = conn
	// Under the lock, so that nothing is added once closeAll has returned, and awaitHandlers may wait.
	wsconns.handlers.Add(1)
	return nil
}

// handlerFinished tells that the caller of register is done with the connection: its WebSocket is closed, if there was
// one, and the app is notified.
func (wsconns *wsConnections) handlerFinished() {
	wsconns.handlers.Done()
}

// closeAll makes all connections end with errGatewayStopping, those still being established included, and lets no new
// ones be registered. It doesn't wait for them to end: awaitHandlers does.
func (wsconns *wsConnections) closeAll() {
	wsconns.wsMapMux.Lock()
	defer wsconns.wsMapMux.Unlock()
	wsconns.stopping = true
	for _, conn := range wsconns.wsMap {
		conn.requestClose(errGatewayStopping)
	}
}

// awaitHandlers waits until the handlers of all connections have finished, or ctx is done. To be called after closeAll.
func (wsconns *wsConnections) awaitHandlers(ctx context.Context) error {
	finished := make(chan struct{})
	go func() {
		wsconns.handlers.Wait()
		close(finished)
	}()
	select {
	case <-finished:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// open makes the connection usable for pushes through wsIo. It returns errOpenedTooLate if a push gave up waiting for
// it: the caller is then to close the WebSocket with 1013.
func (wsconns *wsConnections) open(ctx context.Context, conn *connection, wsIo wsIO) error {
	pushWaited, err := conn.open(wsIo)
	if err != nil {
		return err
	}
	if pushWaited {
		wsconns.metrics.registrationWaits.Add(ctx, 1, registrationGate)
	}
	return nil
}

// remove ends the connection, whether it ever opened or not, and takes it out of the registry. The pushes waiting for it
// get 410. Removing it again does nothing.
func (wsconns *wsConnections) remove(conn *connection) {
	conn.state.end()
	wsconns.deleteConnection(conn)
}

// processMessages handles the traffic of an open connection until it ends, and then removes the connection. It starts
// the relay, and puts the client's frames in its buffer. That goes on until the WebSocket is closed, which is up to the
// caller: the relay ends after that.
func (wsconns *wsConnections) processMessages(
	ctx context.Context,
	conn *connection,
	relay *relay,
) error {
	logger := zerolog.Ctx(ctx).With().Str("unit", "wsConnections.processMessages").Str(contract.ConnectionIDKey, string(conn.id)).Logger()

	defer func() {
		// Before the caller closes the WebSocket, so that late pushes get 410 instead of a failed write.
		wsconns.remove(conn)
		logger.Debug().Msg("connection removed")
	}()

	wsconns.metrics.activeConnections.Add(ctx, 1)
	defer wsconns.metrics.activeConnections.Add(ctx, -1)

	relay.start(ctx)
	go func() {
		defer relay.noMoreFrames()
		for {
			msgRead, errRead := conn.wsIo.Read(ctx)
			if errRead != nil {
				var closeError websocket.CloseError
				if errors.As(errRead, &closeError) {
					logger.Debug().Interface("closeError", closeError).Msg("WS connection closing...")
					conn.connClosed <- closeError
					return
				}
				conn.wsIo.Close()
				if !errors.Is(errRead, context.Canceled) && !errors.Is(errRead, context.DeadlineExceeded) {
					logger.Debug().Err(errRead).Msg("read-error, closing...")
					wsconns.metrics.readErrors.Add(ctx, 1)
				} else {
					logger.Debug().Err(errRead).Msg("read: context done, closing...")
				}
				conn.readErr <- errRead
				return
			}
			relay.enqueue(ctx, msgRead)
		}
	}()

	select {
	case closeError := <-conn.connClosed:
		if closeError.Code == websocket.StatusNormalClosure {
			logger.Debug().Msg("select: StatusNormalClosure")
			return nil
		}
		if closeError.Code == websocket.StatusGoingAway {
			logger.Debug().Msg("select: socket closed with StatusGoingAway")
			return nil
		}
		logger.Debug().Err(closeError).Msg("select: socket closed abnormaly")
		return fmt.Errorf("select: socket closed abnormaly: %w", closeError)
	case <-conn.closeRequested:
		logger.Debug().AnErr("reason", conn.closeReason).Msg("select: the connection is to be closed")
		return conn.closeReason
	case err := <-conn.readErr:
		logger.Debug().Err(err).Msg("select: read error, closing")
		return err
	case <-ctx.Done():
		logger.Debug().Msg("select: context is done")
		return ctx.Err()
	}
}

// deleteConnection removes the connection from the registry, unless another connection has its id by now.
func (wsconns *wsConnections) deleteConnection(conn *connection) {
	wsconns.wsMapMux.Lock()
	defer wsconns.wsMapMux.Unlock()
	if wsconns.wsMap[conn.id] == conn {
		delete(wsconns.wsMap, conn.id)
	}
}

// push writes the message to the connection's client, during the request (docs/backpressure.md 2.3 in wsgw-jakarta).
// It returns:
//   - an OverloadError, carrying the Retry-After, while the connection's breaker sheds pushes (503);
//   - errConnectionGone, if the connection doesn't exist, or ended, or didn't finish establishing in time (410);
//   - errSendLockTimeout, if the send path didn't free up within the send-lock timeout (429);
//   - an error wrapping errClientWrite, if the write failed (502). The connection is then closed.
func (wsconns *wsConnections) push(ctx context.Context, msg string, connId contract.ConnectionID) error {
	conn, found := wsconns.getConnection(connId)
	if !found {
		wsconns.countPush(ctx, pushConnectionGone)
		return errConnectionGone
	}

	// The breaker is consulted first: a shed push neither waits at the registration gate, nor for the send lock.
	if retryAfter, shedding := conn.sendLockTimeoutBreaker.JitteredRemaining(); shedding {
		wsconns.countPush(ctx, pushShed)
		return congestion.OverloadError{RetryAfter: retryAfter, Reason: "client overloaded"}
	}

	if err := wsconns.awaitOpen(ctx, conn); err != nil {
		wsconns.countPush(ctx, pushConnectionGone)
		return err
	}

	waitStart := time.Now()
	acquired, err := conn.acquireSendLock(ctx, wsconns.settings.SendLockTimeout)
	wsconns.metrics.sendLockWait.Record(ctx, time.Since(waitStart).Seconds(), pushOutboundHop)
	if err != nil {
		wsconns.countPush(ctx, pushCanceled)
		return err
	}
	if !acquired {
		wsconns.metrics.sendLockTimeouts.Add(ctx, 1, pushOutboundHop)
		conn.sendLockTimeoutBreaker.Increment()
		wsconns.countPush(ctx, pushTimedOutOnSendLock)
		return errSendLockTimeout
	}
	defer conn.releaseSendLock()

	if conn.state.current() != phaseOpen {
		wsconns.countPush(ctx, pushConnectionGone)
		return errConnectionGone
	}

	// Not canceled with the request: coder/websocket closes the connection when a write is canceled, and an app that
	// stops waiting for its push is no reason to close the client's connection.
	if err := writeWithTimeout(context.WithoutCancel(ctx), wsconns.clientWriteTimeout, conn.wsIo, msg); err != nil {
		wsconns.metrics.writeErrors.Add(ctx, 1)
		wsconns.countPush(ctx, pushWriteFailed)
		conn.requestClose(nil)
		return fmt.Errorf("%w: %w", errClientWrite, err)
	}
	wsconns.metrics.deliveries.Add(ctx, 1)
	wsconns.countPush(ctx, pushDelivered)
	return nil
}

// awaitOpen waits for the connection to open, for at most the registration-wait timeout. If it
// times out, the connection is flagged for termination: it is closed with 1013 when its WebSocket is accepted.
func (wsconns *wsConnections) awaitOpen(ctx context.Context, conn *connection) error {
	phase, gaveUp, err := conn.state.awaitOpen(ctx, wsconns.settings.RegistrationWaitTimeout)
	if err != nil {
		return err
	}
	if gaveUp {
		// Counted once per flagged connection: the pushes that come later find it flagged already.
		wsconns.metrics.registrationTimeouts.Add(ctx, 1, registrationGate)
		wsconns.onRegistrationTimeout()
	}
	if phase != phaseOpen {
		return errConnectionGone
	}
	return nil
}

// pushStarted records that the gateway has started to handle a push. The caller is to call the returned function when it
// has finished, with the HTTP status it answers with.
func (wsconns *wsConnections) pushStarted(ctx context.Context) (finished func(status int)) {
	start := time.Now()
	wsconns.metrics.pushInFlight.Record(ctx, wsconns.pushesInFlight.Add(1))
	return func(status int) {
		wsconns.pushesInFlight.Add(-1)
		wsconns.metrics.pushDuration.Record(ctx, time.Since(start).Seconds(),
			metric.WithAttributes(attribute.String("status", strconv.Itoa(status))))
	}
}

// pushOutcome is how a push of the app ended at this instance.
type pushOutcome string

const (
	pushDelivered          pushOutcome = "delivered"         // written to the client
	pushConnectionGone     pushOutcome = "gone"              // the connection doesn't exist or has ended
	pushShed               pushOutcome = "shed"              // refused by the connection's circuit breaker
	pushTimedOutOnSendLock pushOutcome = "send_lock_timeout" // earlier pushes to the client took too long
	pushWriteFailed        pushOutcome = "write_error"       // writing to the client failed
	pushCanceled           pushOutcome = "canceled"          // the app stopped waiting
	pushForwarded          pushOutcome = "forwarded"         // the owner answered, whatever its answer was
	pushForwardingFailed   pushOutcome = "forward_failed"    // the owner couldn't be looked up, reached or asked
)

func (wsconns *wsConnections) countPush(ctx context.Context, outcome pushOutcome) {
	wsconns.metrics.pushes.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", string(outcome))))
}

// disconnect closes the connection on the app's request. It reports whether the connection was found.
func (wsconns *wsConnections) disconnect(connId contract.ConnectionID) bool {
	conn, found := wsconns.getConnection(connId)
	if !found {
		return false
	}
	conn.requestClose(nil)
	return true
}

// has tells whether the connection is in this instance's registry.
func (wsconns *wsConnections) has(connId contract.ConnectionID) bool {
	_, found := wsconns.getConnection(connId)
	return found
}

func (wsconns *wsConnections) getConnection(connId contract.ConnectionID) (*connection, bool) {
	wsconns.wsMapMux.Lock()
	defer wsconns.wsMapMux.Unlock()
	conn, ok := wsconns.wsMap[connId]
	return conn, ok
}

func writeWithTimeout(ctx context.Context, timeout time.Duration, sIo wsIO, msg string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	return sIo.Write(ctx, msg)
}
