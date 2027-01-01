// Package cluster lets several instances of the gateway work together: each of them forwards the app's requests for the
// connections of the others. Valkey tells the instances where the others are.
package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"wsgw/internal/config"
	"wsgw/internal/contract"
	"wsgw/pkgs/httppool"
	"wsgw/pkgs/monitoring"

	"github.com/rs/xid"
	"github.com/rs/zerolog"
	"github.com/valkey-io/valkey-go"
	"github.com/valkey-io/valkey-go/valkeyotel"
)

// Valkey key layout
//
//   wsgw:heartbeat:{instanceId}   STRING host:port (TTL)   — an instance's address, and its liveness
//   wsgw:instances                SET    instanceId        — which instances to read
//
// There is nothing about the connections: a connection's id tells which instance has it. See instances.go.
//
// "host:port" is the address peers use to reach the instance over HTTP: the full address (rather than just IP), so
// multiple instances can coexist on one host (the integration tests do this). An instance is one start of the gateway,
// with an id of its own. What is back at the same address after a crash (on Kubernetes: the container restarted, the pod
// kept its IP) is thus another instance, and the connections of the previous one are gone.

const keyPrefix = "wsgw:"

// How often the instances renew their heartbeats is a setting: see config.ClusterSettings.
const (
	// valkeyTimeout bounds the Valkey commands that the app waits for, and a round of refreshing the instances.
	valkeyTimeout = 2 * time.Second
	// peerConnectTimeout is how long reaching the owner may take: a dead one is to be noticed quickly.
	peerConnectTimeout = 2 * time.Second
	// peerAnswerMargin is what the owner gets to answer a push, on top of the longest that the push may wait there.
	peerAnswerMargin = 5 * time.Second
)

// instanceHeaderKey is the header that tells which instance has answered a push or a disconnect request. The
// instance that forwarded the request learns from it whether the owner has answered. It is only meant for the instances:
// the apps get it as well, because they use the same endpoints, but should ignore it.
const instanceHeaderKey = "X-WSGW-INSTANCE"

// ErrOwnerNotFound means that the connection doesn't exist: no instance has it.
var ErrOwnerNotFound = errors.New("connection owner not found")

// ErrForwardFailed means that the instance that has the connection can't be reached or doesn't answer, but may still be
// there.
var ErrForwardFailed = errors.New("failed to forward to connection owner")

// Member is this instance as a member of the cluster. When the configured Valkey URL is empty, NewMember returns nil: the
// instance isn't a member of any cluster, and the surrounding code falls back to single-instance behaviour. Otherwise,
// Start launches the goroutine that refreshes the instances; Stop tears it down and removes this instance's heartbeat.
type Member struct {
	client valkey.Client
	// myInstanceId is new each time the gateway starts. It is part of the ids of the connections.
	myInstanceId string
	// myAddr is where the peers reach this instance: host:port.
	myAddr     string
	httpScheme string
	// peerClient sends the requests to the other instances.
	peerClient *http.Client
	// peerAnswerTimeout is how long the owner has to answer a forwarded request.
	peerAnswerTimeout time.Duration
	settings          config.ClusterSettings
	metrics           metrics
	// instances are the instances of the cluster, as last read from Valkey.
	instances *knownInstances

	stopRefreshing context.CancelFunc
	wg             sync.WaitGroup
}

// NewMember returns nil if cluster mode is disabled. ownerTimeout is the longest that a push can take at the instance
// that has the connection.
func NewMember(conf config.Config, ownerTimeout time.Duration) *Member {
	if len(conf.ValkeyURL) == 0 {
		return nil
	}

	myAddr := conf.InstanceAddr
	if len(myAddr) == 0 {
		ip := os.Getenv("WSGW_INSTANCE_IPADDRESS")
		if len(ip) == 0 {
			// We can't operate in cluster mode without a routable address for ourselves.
			// Treat as misconfiguration and fail loudly at startup.
			panic("WSGW_INSTANCE_ADDR (or WSGW_INSTANCE_IPADDRESS + WSGW_SERVER_PORT) must be set when cluster mode is enabled")
		}
		myAddr = fmt.Sprintf("%s:%d", ip, conf.ServerPort)
	}

	scheme := os.Getenv("WSGW_INSTANCE_PROTOCOL")
	if len(scheme) == 0 {
		scheme = "http"
	}

	parsedURL, err := url.Parse(conf.ValkeyURL)
	if err != nil {
		panic(fmt.Sprintf("invalid WSGW_VALKEY_URL %q: %v", conf.ValkeyURL, err))
	}
	client, err := valkeyotel.NewClient(valkey.ClientOption{
		InitAddress: []string{parsedURL.Host},
		// We use Valkey for cluster coordination state (the instances' heartbeats),
		// not as a cache. Client-side caching adds CLIENT TRACKING traffic for no
		// payoff and complicates testing against alternative servers (e.g. miniredis).
		DisableCache: true,
		// We talk to a single Valkey instance, not a Redis Cluster. Disabling cluster
		// autodetection matches the current single-Valkey deployment in
		// deploy/k8s/valkey-deployment.yaml. One MGET reads the heartbeats of all instances,
		// which would be in different slots of a cluster.
		ForceSingleClient: true,
	})
	if err != nil {
		panic(fmt.Sprintf("failed to create valkey client for %s: %v", conf.ValkeyURL, err))
	}

	peerClient, err := httppool.NewClient(httppool.Options{
		MaxIdleConns: conf.MaxIdleAppConns,
		MetricPrefix: "wsgw.peer",
		OtelScope:    config.OtelScope,
	})
	if err != nil {
		panic(fmt.Sprintf("failed to create the HTTP client for the other instances: %v", err))
	}

	return &Member{
		client:       client,
		myInstanceId: xid.New().String(),
		myAddr:       myAddr,
		httpScheme:   scheme,
		peerClient:   peerClient,
		// Not shorter than what a push can take at the owner. Otherwise, the app could be told that a push failed, which
		// is delivered later.
		peerAnswerTimeout: ownerTimeout + peerAnswerMargin,
		settings:          conf.Cluster,
		metrics:           newMetrics(),
		instances:         newKnownInstances(conf.Cluster.HeartbeatTTL),
		stopRefreshing:    func() {},
	}
}

// Start launches the goroutine that refreshes the instances. It also refreshes them once synchronously: this instance is
// known, and knows the others, before it accepts connections.
func (m *Member) Start(ctx context.Context) error {
	logger := zerolog.Ctx(ctx).With().Str("unit", "cluster").Str("myInstanceId", m.myInstanceId).Str("myAddr", m.myAddr).Logger()

	if err := m.refreshInstances(ctx); err != nil {
		logger.Error().Err(err).Msg("initial refresh of the instances failed")
		m.client.Close()
		return err
	}

	refreshCtx, stopRefreshing := context.WithCancel(ctx)
	m.stopRefreshing = stopRefreshing
	m.wg.Go(func() { m.refreshLoop(refreshCtx) })
	logger.Info().Msg("cluster support started")
	return nil
}

// Stop ends the refreshing of the instances, removes this instance's heartbeat (so that a peer that can't reach us
// knows that we are gone), and closes the Valkey client. To be called when the connections have ended: until then, the
// peers need the heartbeat.
func (m *Member) Stop(ctx context.Context) {
	m.stopRefreshing()
	m.wg.Wait()

	// Best-effort: announce departure. If Valkey is already unreachable on shutdown, the
	// TTL will clear the heartbeat on its own, and a peer the member.
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), valkeyTimeout)
	defer cancel()
	m.removeHeartbeat(delCtx)

	m.client.Close()
}

// ConnectionID returns the id of a connection of this instance. It tells the other instances where to forward the
// requests for the connection. connId is unique among the connections of this instance.
func (m *Member) ConnectionID(connId contract.ConnectionID) contract.ConnectionID {
	return withInstanceId(m.myInstanceId, connId)
}

// TellInstance adds the id of this instance to the header of an answer. See instanceHeaderKey.
func (m *Member) TellInstance(header http.Header) {
	header.Set(instanceHeaderKey, m.myInstanceId)
}

// Answer is what the owner answered to a forwarded request.
type Answer struct {
	Status     int
	RetryAfter string
}

// ForwardPush forwards a push to the instance that owns the connection. See forward.
func (m *Member) ForwardPush(ctx context.Context, connId contract.ConnectionID, message string) (Answer, error) {
	return m.forward(ctx, contract.MessagePath, connId, message)
}

// ForwardDisconnect forwards the app's request to close a connection to the instance that owns it. See forward.
func (m *Member) ForwardDisconnect(ctx context.Context, connId contract.ConnectionID) (Answer, error) {
	return m.forward(ctx, contract.DisconnectPath, connId, "")
}

// forward POSTs body to the same endpoint of the instance that owns the connection, which the connection id tells. The
// owner's answer is the app's to see, whatever it is: 429 and 503 are how the owner tells the app to slow down. The error
// is:
//   - ErrOwnerNotFound, if the connection doesn't exist: no instance has made the id, or the one that made it is gone;
//   - ErrForwardFailed, if the owner can't be reached or doesn't answer, but may still be there;
//   - another one, if this instance doesn't know the owner, and Valkey couldn't be asked.
//
// The caller has looked for the connection locally. If it is one of this instance's own, it has therefore ended. The same
// goes for the connections of a previous instance at the address of this one. That also keeps requests from being
// forwarded in circles.
func (m *Member) forward(ctx context.Context, path string, connId contract.ConnectionID, body string) (Answer, error) {
	logger := zerolog.Ctx(ctx).With().Str("unit", "cluster").Str(contract.ConnectionIDKey, string(connId)).Logger()

	outcome := forwardRequestInvalid
	defer func() { m.metrics.countForward(ctx, path, outcome) }()
	// failedWith is for the failures that are also what the app's giving up looks like.
	failedWith := func(failure forwardOutcome) forwardOutcome {
		if ctx.Err() != nil {
			return forwardCanceled
		}
		return failure
	}

	instanceId, ok := InstanceIdOf(connId)
	if !ok || instanceId == m.myInstanceId {
		outcome = forwardConnectionGone
		return Answer{}, ErrOwnerNotFound
	}

	ownerAddr, err := m.addrOf(ctx, instanceId)
	if errors.Is(err, ErrOwnerNotFound) {
		outcome = forwardConnectionGone
		return Answer{}, ErrOwnerNotFound
	}
	if err != nil {
		outcome = failedWith(forwardOwnerLookupFailed)
		logger.Error().Err(err).Msg("owner lookup failed")
		return Answer{}, fmt.Errorf("owner lookup: %w", err)
	}
	if ownerAddr == m.myAddr {
		outcome = forwardConnectionGone
		logger.Info().Msg("the connection belonged to a previous instance at this address")
		return Answer{}, ErrOwnerNotFound
	}
	logger = logger.With().Str("ownerAddr", ownerAddr).Logger()

	// The id comes from the app: only its instance id has been checked.
	peerUrl := fmt.Sprintf("%s://%s%s/%s", m.httpScheme, ownerAddr, path, url.PathEscape(string(connId)))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peerUrl, strings.NewReader(body))
	if err != nil {
		logger.Error().Err(err).Msg("failed to build the forwarded request")
		return Answer{}, fmt.Errorf("forwarded request build: %w", err)
	}
	monitoring.InjectIntoHeader(ctx, req.Header)

	resp, connected, err := m.sendToPeer(req)
	if err != nil {
		if !connected && ctx.Err() == nil && m.forgetIfGone(ctx, instanceId) {
			outcome = forwardConnectionGone
			logger.Info().Err(err).Msg("the instance that had the connection is gone")
			return Answer{}, ErrOwnerNotFound
		}
		outcome = failedWith(forwardOwnerUnreachable)
		logger.Error().Err(err).Bool("connected", connected).Msg("forwarding HTTP call failed")
		return Answer{}, ErrForwardFailed
	}

	switch answeredBy := resp.Header.Get(instanceHeaderKey); {
	case answeredBy == instanceId:
		outcome = forwardAnswered
		return Answer{Status: resp.StatusCode, RetryAfter: resp.Header.Get("Retry-After")}, nil
	case isInstanceId(answeredBy):
		outcome = forwardConnectionGone
		logger.Info().Str("answeredBy", answeredBy).Msg("another instance has the address of the one that had the connection")
		return Answer{}, ErrOwnerNotFound
	default:
		outcome = forwardOwnerUnreachable
		logger.Error().Int("status", resp.StatusCode).Msg("the answer to the forwarded request isn't from a wsgw instance")
		return Answer{}, ErrForwardFailed
	}
}

// sendToPeer sends the request to another instance. The body of the answer has been read. If there is an error, connected
// tells whether there was a connection to the peer: if so, the request may have arrived.
func (m *Member) sendToPeer(req *http.Request) (resp *http.Response, connected bool, err error) {
	ctx, cancel := context.WithTimeout(req.Context(), m.peerAnswerTimeout)
	defer cancel()
	connectTimer := time.AfterFunc(peerConnectTimeout, cancel)
	defer connectTimer.Stop()
	// http.Client tries again with another connection if the peer has closed the one from the pool.
	var hasConn atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) {
			hasConn.Store(false)
			connectTimer.Reset(peerConnectTimeout)
		},
		GotConn: func(httptrace.GotConnInfo) {
			connectTimer.Stop()
			hasConn.Store(true)
		},
	})

	resp, err = m.peerClient.Do(req.WithContext(ctx))
	if err != nil {
		return nil, hasConn.Load(), err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp, true, nil
}
