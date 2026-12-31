package wsgw_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	wsgw "wsgw/internal"
	"wsgw/internal/config"
	"wsgw/internal/contract"
	"wsgw/pkgs/logging"
	"wsgw/test/mockapp"

	"github.com/rs/xid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/suite"
)

// nrClients is the per-test client fan-out for the multi-client cluster cases.
const nrClients = 50

type clusterSupportTestSuite struct {
	*clusterBaseTestSuite
}

func TestClusterSupportTestSuite(t *testing.T) {
	runClusterSupportTestSuite(t, startMiniredis)
}

func TestClusterSupportOnRealValkeyTestSuite(t *testing.T) {
	requireValkeyServer(t)
	runClusterSupportTestSuite(t, startRealValkey)
}

func runClusterSupportTestSuite(t *testing.T, startValkey func() valkeyServer) {
	logger := logging.Get().Level(zerolog.DebugLevel).With().Str("unit", t.Name()).Logger()
	ctx := logger.WithContext(context.Background())
	suite.Run(
		t,
		&clusterSupportTestSuite{
			clusterBaseTestSuite: NewClusterBaseTestSuite(ctx, startValkey, config.DefaultClusterSettings),
		},
	)
}

// TestRelayAMessageToApp: a client connected to one instance can send a message that
// reaches the backend. Each instance's connection-handling path is the local one
// (no forwarding between instances on this leg), but spreading clients across instances proves
// every instance can independently host owners.
func (s *clusterSupportTestSuite) TestRelayAMessageToApp() {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	logger := zerolog.Ctx(ctx).With().Str("testCase", "TestRelayAMessageToApp").Logger()

	s.connIdGenerator = func() contract.ConnectionID {
		return wsgw.CreateID(ctx)
	}

	wg := sync.WaitGroup{}
	for index := 0; index < nrClients; index++ {
		index := index
		wg.Add(1)
		go func() {
			defer wg.Done()
			ownerIdx := index % numClusterInstances
			client := NewClient(s.instanceAddrs[ownerIdx], nil)
			_, err := client.connect(ctx)
			s.NoError(err)

			connId := client.connectionId
			message := "message_" + xid.New().String()

			s.mockApp.On(mockapp.MockMethodMessageReceived, connId, toWsMessage(message))
			s.mockApp.On(mockapp.MockMethodDisconnected, connId)

			s.Len(s.mockApp.GetCalls(connId), 0)

			s.NoError(client.writeMessage(ctx, toWsMessage(message)))

			_ = client.disconnect(ctx)
			<-s.mockApp.OnDisconnect(connId)

			s.Len(s.mockApp.GetCalls(connId), 2)

			call := s.getCall(connId, 0)
			s.Equal(mockapp.MockMethodMessageReceived, call.Method)
			s.assertArguments(&call, toWsMessage(message))

			call = s.getCall(connId, 1)
			s.Equal(mockapp.MockMethodDisconnected, call.Method)
			logger.Info().Int("client", index).Int("ownerIdx", ownerIdx).Msg("client finished")
		}()
	}
	wg.Wait()
}

// TestConnectionIdTellsTheOwner: a connection's id starts with the run id of the instance that has it, the same that the
// owner record in Valkey ends with.
func (s *clusterSupportTestSuite) TestConnectionIdTellsTheOwner() {
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	createdId := wsgw.CreateID(ctx)
	s.connIdGenerator = func() contract.ConnectionID { return createdId }

	runIds := map[string]struct{}{}
	for _, addr := range s.instanceAddrs {
		client := NewClient(addr, nil)
		_, err := client.connect(ctx)
		s.Require().NoError(err)
		s.mockApp.On(mockapp.MockMethodDisconnected, client.connectionId)

		runId, rest, _ := strings.Cut(string(client.connectionId), wsgw.RunIdSeparator)
		s.Equal(string(createdId), rest)
		_, err = xid.FromString(runId)
		s.NoError(err)
		owner, err := s.valkey.Get(ownerKey(client))
		s.NoError(err)
		s.Equal(addr+"/"+runId, owner)
		runIds[runId] = struct{}{}

		_ = client.disconnect(ctx)
		<-s.mockApp.OnDisconnect(client.connectionId)
	}
	s.Len(runIds, numClusterInstances, "each instance has a run id of its own")
}

// TestForwardAPush: this is the test that actually exercises cluster mode.
// Each client connects to one instance (the owner) but the backend POSTs the message
// to a *different* instance, forcing it to forward the message to the owner, which the connection id tells.
func (s *clusterSupportTestSuite) TestForwardAPush() {
	ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
	defer cancel()

	logger := zerolog.Ctx(ctx).With().Str("testCase", "TestForwardAPush").Logger()

	s.connIdGenerator = func() contract.ConnectionID {
		return wsgw.CreateID(ctx)
	}

	newForwards := s.countNew("wsgw.cluster.forwards", "path", "outcome")
	newPushes := s.countNew("wsgw.push.attempts", "outcome")

	wg := sync.WaitGroup{}
	var forwarded atomic.Int64
	for index := 0; index < nrClients; index++ {
		index := index
		wg.Add(1)
		go func() {
			defer wg.Done()
			ownerIdx := index % numClusterInstances
			forwarderIdx := s.pickPeer(ownerIdx, index/numClusterInstances)
			s.NotEqual(ownerIdx, forwarderIdx, "test setup error: forwarder must differ from owner")

			msgFromAppChan := make(chan string, 1)
			client := NewClient(s.instanceAddrs[ownerIdx], msgFromAppChan)
			_, err := client.connect(ctx)
			s.NoError(err)

			connId := client.connectionId
			msgToPush := "message_" + xid.New().String()

			s.mockApp.On(mockapp.MockMethodDisconnected, connId)
			s.Len(s.mockApp.GetCalls(connId), 0)

			s.NoError(s.mockApp.PushToClientVia(ctx, s.instanceUrl(forwarderIdx), connId, toWsMessage(msgToPush)))
			forwarded.Add(1)

			s.Equal(msgToPush, <-msgFromAppChan)

			_ = client.disconnect(ctx)
			<-s.mockApp.OnDisconnect(connId)

			s.Len(s.mockApp.GetCalls(connId), 1)
			s.Equal(mockapp.MockMethodDisconnected, s.getCall(connId, 0).Method)
		}()
	}
	wg.Wait()
	logger.Info().Int64("forwarded", forwarded.Load()).Msg("forwarding test finished")

	s.Equal(map[string]int64{"/message answered": nrClients}, newForwards())
	s.Equal(map[string]int64{"forwarded": nrClients, "delivered": nrClients}, newPushes(), "once by the forwarder, and once by the owner")
}

// TestOwnerKeyRemovedAfterDisconnect: closes the loop on cleanup. The owner key in
// Valkey must be gone after the client disconnects; otherwise we'd accumulate stale
// entries that would only get reaped via the heartbeat-TTL sweep.
func (s *clusterSupportTestSuite) TestOwnerKeyRemovedAfterDisconnect() {
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()

	s.connIdGenerator = func() contract.ConnectionID { return wsgw.CreateID(ctx) }

	client := NewClient(s.instanceAddrs[0], nil)
	_, err := client.connect(ctx)
	s.NoError(err)
	connId := client.connectionId

	s.mockApp.On(mockapp.MockMethodDisconnected, connId)

	ownerKey := "wsgw:owner:" + string(connId)
	owner, getErr := s.valkey.Get(ownerKey)
	s.NoError(getErr)
	s.True(strings.HasPrefix(owner, s.instanceAddrs[0]+"/"), "owner record must point to the connecting instance")

	_ = client.disconnect(ctx)
	<-s.mockApp.OnDisconnect(connId)

	// Deregistration runs in the disconnect path; give it a moment to land in Valkey.
	s.Eventually(func() bool { return !s.valkey.Exists(ownerKey) },
		2*time.Second, 20*time.Millisecond, "key %s still present", ownerKey)
}

// TestForwardPushAndRelayMixed combines forwarded pushes with client→app relays, with many clients in parallel. Each
// client connects to one instance (ownerIdx), while the app pushes to it through another one (forwarderIdx), which has
// to forward the pushes to the owner. The client's own messages go from the owner directly to the app. The pair of
// instances varies from client to client.
func (s *clusterSupportTestSuite) TestForwardPushAndRelayMixed() {
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
	defer cancel()

	logger := zerolog.Ctx(s.ctx).With().Logger()

	s.connIdGenerator = func() contract.ConnectionID {
		return wsgw.CreateID(ctx)
	}

	const nrMessagesPerDirection = 25

	wg := sync.WaitGroup{}
	wg.Add(nrClients)
	for run := 0; run < nrClients; run++ {
		run := run
		go func() {
			defer wg.Done()
			start := time.Now()
			ownerIdx := run % numClusterInstances
			forwarderIdx := s.pickPeer(ownerIdx, run/numClusterInstances)
			s.runForwardPushAndRelay(ctx, ownerIdx, forwarderIdx, nrMessagesPerDirection)
			logger.Info().Int("run", run).Dur("timeTaken", time.Since(start)).Msg("run finished")
		}()
	}
	wg.Wait()
}

func (s *clusterSupportTestSuite) runForwardPushAndRelay(ctx context.Context, ownerIdx, forwarderIdx, nrOneWayMessages int) {
	msgFromAppChan := make(chan string, nrOneWayMessages)

	client := NewClient(s.instanceAddrs[ownerIdx], msgFromAppChan)
	_, err := client.connect(ctx)
	s.NoError(err)

	connId := client.connectionId
	s.mockApp.On(mockapp.MockMethodDisconnected, connId)
	s.Len(s.mockApp.GetCalls(connId), 0)

	msgsToRelay := generateMessages(nrOneWayMessages)
	msgsToPush := generateMessages(nrOneWayMessages)

	wg := sync.WaitGroup{}
	wg.Add(3 * nrOneWayMessages)

	go func() {
		for msg := range msgsToPush {
			s.NoError(s.mockApp.PushToClientVia(ctx, s.instanceUrl(forwarderIdx), connId, toWsMessage(msg)))
			wg.Done()
		}
	}()

	go func() {
		for msg := range msgsToRelay {
			jsonMsg := toWsMessage(msg)
			s.mockApp.On(mockapp.MockMethodMessageReceived, connId, jsonMsg)
			s.NoError(client.writeMessage(ctx, jsonMsg))
			wg.Done()
		}
	}()

	msgsPushed := map[string]struct{}{}
	go func() {
		for {
			msg := <-msgFromAppChan
			msgsPushed[msg] = struct{}{}
			wg.Done()
		}
	}()

	wg.Wait()

	_ = client.disconnect(ctx)
	<-s.mockApp.OnDisconnect(connId)

	s.Equal(msgsToPush, msgsPushed)

	msgsRelayed := map[string]struct{}{}
	calls := s.mockApp.GetCalls(connId)
	for _, call := range calls {
		if call.Method == mockapp.MockMethodMessageReceived {
			msg, ok := call.Arguments[0].(mockapp.MessageJSON)
			if !ok {
				panic(fmt.Sprintf("%v (%T) is not a MessageJSON", call.Arguments[0], call.Arguments[0]))
			}
			msgsRelayed[msg["message"]] = struct{}{}
		}
	}
	s.Equal(msgsToRelay, msgsRelayed)
}

// TestDisconnectViaPeer: the app may ask any instance to close a connection.
func (s *clusterSupportTestSuite) TestDisconnectViaPeer() {
	const ownerIdx, forwarderIdx = 0, 1
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	s.connIdGenerator = func() contract.ConnectionID { return wsgw.CreateID(ctx) }

	client := NewClient(s.instanceAddrs[ownerIdx], nil)
	_, err := client.connect(ctx)
	s.Require().NoError(err)
	s.mockApp.On(mockapp.MockMethodDisconnected, client.connectionId)
	newForwards := s.countNew("wsgw.cluster.forwards", "path", "outcome")

	s.Equal(http.StatusNoContent, s.postTo(ctx, s.instanceUrl(forwarderIdx), contract.DisconnectPath, client.connectionId))
	s.Equal(map[string]int64{"/disconnect answered": 1}, newForwards())

	select {
	case <-s.mockApp.OnDisconnect(client.connectionId):
	case <-ctx.Done():
		s.Fail("the connection wasn't closed")
	}
}

// TestUnknownConnection: the answers for a connection that no instance has are those of a single gateway.
func (s *clusterSupportTestSuite) TestUnknownConnection() {
	newForwards := s.countNew("wsgw.cluster.forwards", "path", "outcome")

	s.Equal(http.StatusGone, s.postTo(s.ctx, s.instanceUrl(0), contract.MessagePath, "unknown"))
	s.Equal(http.StatusNoContent, s.postTo(s.ctx, s.instanceUrl(0), contract.DisconnectPath, "unknown"))
	s.Equal(map[string]int64{"/message gone": 1, "/disconnect gone": 1}, newForwards())
}

// TestPushViaPeerBeforeTheWebSocketIsAccepted: the app may push through any instance as soon as it learns of the
// connection's id. The push waits at the owner.
func (s *clusterSupportTestSuite) TestPushViaPeerBeforeTheWebSocketIsAccepted() {
	const ownerIdx, forwarderIdx = 0, 1
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	createdId := wsgw.CreateID(ctx)
	s.connIdGenerator = func() contract.ConnectionID { return createdId }
	connId := s.wsGateways[ownerIdx].WithRunId(createdId)

	pushed := make(chan error, 1)
	s.mockApp.BeforeAccepting(connId, func() {
		go func() {
			pushed <- s.mockApp.PushToClientVia(ctx, s.instanceUrl(forwarderIdx), connId, toWsMessage("early"))
		}()
		time.Sleep(50 * time.Millisecond) // let the push reach the owner first
	})
	msgFromAppChan := make(chan string, 1)
	client := NewClient(s.instanceAddrs[ownerIdx], msgFromAppChan)
	_, err := client.connect(ctx)
	s.Require().NoError(err)
	s.mockApp.On(mockapp.MockMethodDisconnected, connId)

	s.NoError(<-pushed)
	s.Equal("early", <-msgFromAppChan)

	_ = client.disconnect(ctx)
	<-s.mockApp.OnDisconnect(connId)
}
