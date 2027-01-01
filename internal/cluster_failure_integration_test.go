package wsgw_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
	wsgw "wsgw/internal"
	"wsgw/internal/config"
	"wsgw/internal/contract"
	"wsgw/pkgs/logging"
	"wsgw/test/mockapp"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/suite"
)

// failureSettings make the instances notice and correct things quickly. The TTL of the heartbeats is long, so that an
// instance isn't taken for dead when Valkey is unavailable for a few seconds.
var failureSettings = config.ClusterSettings{
	HeartbeatInterval: 100 * time.Millisecond,
	HeartbeatTTL:      time.Minute,
	SweepInterval:     100 * time.Millisecond,
	ReconcileInterval: 500 * time.Millisecond,
}

// mortalHeartbeatTTL is for the instances that a test kills: how long the others need to notice it.
const mortalHeartbeatTTL = time.Second

// recoveryTimeout is how long the cluster may take to get over a failure.
const recoveryTimeout = 15 * time.Second

// clusterFailureTestSuite tests how a cluster gets over failures, with the heartbeats, the sweepers and the reconcilers
// running. Each test has a cluster of its own.
type clusterFailureTestSuite struct {
	*clusterBaseTestSuite
}

func TestClusterFailureTestSuite(t *testing.T) {
	runClusterFailureTestSuite(t, startMiniredis)
}

func TestClusterFailureOnRealValkeyTestSuite(t *testing.T) {
	requireValkeyServer(t)
	runClusterFailureTestSuite(t, startRealValkey)
}

func runClusterFailureTestSuite(t *testing.T, startValkey func() valkeyServer) {
	logger := logging.Get().Level(zerolog.DebugLevel).With().Str("unit", t.Name()).Logger()
	ctx := logger.WithContext(context.Background())
	suite.Run(t, &clusterFailureTestSuite{NewClusterBaseTestSuite(ctx, startValkey, failureSettings)})
}

func (s *clusterFailureTestSuite) SetupSuite()    {}
func (s *clusterFailureTestSuite) TearDownSuite() {}

func (s *clusterFailureTestSuite) SetupTest() {
	s.clusterBaseTestSuite.SetupSuite()
	s.connIdGenerator = func() contract.ConnectionID { return wsgw.CreateID(s.ctx) }
}

func (s *clusterFailureTestSuite) TearDownTest() {
	s.clusterBaseTestSuite.TearDownSuite()
}

// mortalInstance is an instance in a process of its own.
type mortalInstance struct {
	addr    string
	process *exec.Cmd
	stdin   io.Closer // the process ends when it is closed
}

// startMortalInstance adds an instance to the cluster, at the address.
func (s *clusterFailureTestSuite) startMortalInstance(addr string) *mortalInstance {
	return s.startMortalInstanceWithTTL(addr, mortalHeartbeatTTL)
}

// startMortalInstanceWithTTL is for a test that needs more time than mortalHeartbeatTTL until the others notice that the
// instance is dead.
func (s *clusterFailureTestSuite) startMortalInstanceWithTTL(addr string, heartbeatTTL time.Duration) *mortalInstance {
	host, port, err := net.SplitHostPort(addr)
	s.Require().NoError(err)
	process := exec.Command(os.Args[0])
	process.Env = append(os.Environ(),
		wsgw.RunGatewayEnvVar+"=true",
		"WSGW_SERVER_HOST="+host,
		"WSGW_SERVER_PORT="+port,
		"WSGW_INSTANCE_ADDR="+addr,
		"WSGW_APP_BASE_URL=http://"+s.mockApp.GetAppAddress(),
		"WSGW_VALKEY_URL=redis://"+s.valkey.Addr(),
		"WSGW_ACK_NEW_CONN_WITH_CONN_ID=true",
		"WSGW_HEARTBEAT_INTERVAL="+failureSettings.HeartbeatInterval.String(),
		"WSGW_HEARTBEAT_TTL="+heartbeatTTL.String(),
		"WSGW_SWEEP_INTERVAL="+failureSettings.SweepInterval.String(),
		"WSGW_RECONCILE_INTERVAL="+failureSettings.ReconcileInterval.String(),
	)
	process.Stderr = os.Stderr
	stdin, err := process.StdinPipe()
	s.Require().NoError(err)
	s.Require().NoError(process.Start())
	instance := &mortalInstance{addr: addr, process: process, stdin: stdin}
	s.T().Cleanup(instance.kill)

	s.Require().Eventually(func() bool {
		response, err := http.Get(fmt.Sprintf("http://%s/app-info", addr))
		if err != nil {
			return false
		}
		response.Body.Close()
		return response.StatusCode == http.StatusOK
	}, recoveryTimeout, 20*time.Millisecond, "the instance hasn't started")
	return instance
}

// kill ends the instance as a crash does: it can't say goodbye to anybody.
func (i *mortalInstance) kill() {
	_ = i.process.Process.Kill()
	_ = i.process.Wait()
	_ = i.stdin.Close()
}

func (s *clusterFailureTestSuite) connectTo(addr string) *Client {
	client := NewClient(addr, make(chan string, 10))
	_, err := client.connect(s.ctx)
	s.Require().NoError(err)
	s.mockApp.On(mockapp.MockMethodDisconnected, client.connectionId)
	return client
}

// push pushes to the client through the instance, and returns the status of the answer.
func (s *clusterFailureTestSuite) push(addr string, client *Client) int {
	return s.postTo(s.ctx, "http://"+addr, contract.MessagePath, client.connectionId)
}

func (s *clusterFailureTestSuite) eventually(condition func() bool, message string) {
	s.T().Helper()
	s.Require().Eventually(condition, recoveryTimeout, 20*time.Millisecond, message)
}

func ownerKey(client *Client) string { return "wsgw:owner:" + string(client.connectionId) }

// timesNotified tells how many times the app has been notified that the client's connection ended.
func (s *clusterFailureTestSuite) timesNotified(client *Client) int {
	return len(s.mockApp.GetCalls(client.connectionId))
}

// requireReaped waits until the entries of a dead instance's connections have been removed, and checks what the app sees
// from then on: a push to one of these connections through the instance at liveAddr gets 410, and there is no
// notification. The clients are the ones that had the connections.
func (s *clusterFailureTestSuite) requireReaped(ownerId string, liveAddr string, clients ...*Client) {
	s.eventually(func() bool { return !s.valkey.Exists("wsgw:connections:" + ownerId) }, "the dead instance hasn't been reaped")
	for _, client := range clients {
		s.False(s.valkey.Exists(ownerKey(client)))
		s.Equal(http.StatusGone, s.push(liveAddr, client))
		s.Zero(s.timesNotified(client), "a dead instance's connections end without a notification")
	}
}

func (s *clusterFailureTestSuite) TestConnectionsOfADeadInstanceAreReaped() {
	dying := s.startMortalInstance(fmt.Sprintf("127.0.0.1:%d", freePort()))
	survivor := s.instanceAddrs[0]
	var lost []*Client
	for range 5 {
		lost = append(lost, s.connectTo(dying.addr))
	}
	staying := s.connectTo(survivor)
	ownerId, err := s.valkey.Get(ownerKey(lost[0]))
	s.Require().NoError(err)
	s.Equal(http.StatusNoContent, s.push(survivor, lost[0]))
	newReapedOwners := s.countNew("wsgw.cluster.reaped_owners")
	newReaped := s.countNew("wsgw.cluster.reaped_connections")

	dying.kill()

	s.requireReaped(ownerId, survivor, lost...)
	s.eventually(func() bool { return newReapedOwners()[""] == 1 }, "the dead instance hasn't been counted")
	s.eventually(func() bool { return newReaped()[""] == 5 }, "the reaped connections haven't been counted")
	s.Zero(s.timesNotified(staying))
	s.Equal(http.StatusNoContent, s.push(s.instanceAddrs[1], staying))
}

// The heartbeat of the new run must not keep the connections of the crashed one alive.
func (s *clusterFailureTestSuite) TestConnectionsOfACrashedInstanceAreReapedWhenItIsBackAtTheSameAddress() {
	crashing := s.startMortalInstance(fmt.Sprintf("127.0.0.1:%d", freePort()))
	lost := s.connectTo(crashing.addr)
	ownerId, err := s.valkey.Get(ownerKey(lost))
	s.Require().NoError(err)

	crashing.kill()
	restarted := s.startMortalInstance(crashing.addr)
	client := s.connectTo(restarted.addr)

	s.requireReaped(ownerId, restarted.addr, lost)
	newOwnerId, err := s.valkey.Get(ownerKey(client))
	s.Require().NoError(err)
	s.NotEqual(ownerId, newOwnerId)
	s.True(strings.HasPrefix(newOwnerId, restarted.addr+"/"))
	s.Equal(http.StatusNoContent, s.push(s.instanceAddrs[0], client))
	s.Zero(s.timesNotified(client))
}

func (s *clusterFailureTestSuite) TestConnectionMadeWhileValkeyIsDownIsReachableThroughAllInstances() {
	s.awaitAcquaintance()

	s.valkey.Suspend()
	client := s.connectTo(s.instanceAddrs[0])

	for _, addr := range s.instanceAddrs {
		s.Equal(http.StatusNoContent, s.push(addr, client))
	}
	s.valkey.Resume()
	s.eventually(func() bool { return s.valkey.Exists(ownerKey(client)) }, "the connection hasn't been registered")
	s.Zero(s.timesNotified(client))
}

func (s *clusterFailureTestSuite) TestEntriesAreRemovedLaterIfTheConnectionCannotBeDeregistered() {
	client := s.connectTo(s.instanceAddrs[0])
	s.Require().True(s.valkey.Exists(ownerKey(client)))
	newFailures := s.countNew("wsgw.cluster.registration_failures", "operation")

	s.valkey.Suspend()
	_ = client.disconnect(s.ctx)
	s.eventually(func() bool { return newFailures()["deregister"] == 1 }, "the deregistration hasn't failed")
	s.Equal(1, s.timesNotified(client), "the app is notified, whether Valkey is available or not")

	s.valkey.Resume()
	s.eventually(func() bool { return !s.valkey.Exists(ownerKey(client)) }, "the entry is still there")
	s.Equal(http.StatusGone, s.push(s.instanceAddrs[1], client))
	s.Equal(1, s.timesNotified(client), "the app isn't notified again")
}

func (s *clusterFailureTestSuite) TestForwardingGoesOnWhileValkeyIsDown() {
	owner, peer := s.instanceAddrs[0], s.instanceAddrs[1]
	client := s.connectTo(owner)
	s.awaitAcquaintance()
	newForwards := s.countNew("wsgw.cluster.forwards", "path", "outcome")

	s.valkey.Suspend()

	s.Equal(http.StatusNoContent, s.push(peer, client))
	s.Equal(http.StatusNoContent, s.postTo(s.ctx, "http://"+peer, contract.DisconnectPath, client.connectionId))
	s.Equal(map[string]int64{"/message answered": 1, "/disconnect answered": 1}, newForwards())

	s.eventually(func() bool { return s.timesNotified(client) == 1 }, "the connection hasn't been closed")
	s.eventually(func() bool { return s.push(peer, client) == http.StatusGone }, "the owner still has the connection")
	s.valkey.Resume()
}

func (s *clusterFailureTestSuite) TestConnectionsAreRegisteredAgainAfterValkeyLostItsData() {
	var clients []*Client
	for _, addr := range s.instanceAddrs {
		clients = append(clients, s.connectTo(addr))
	}

	s.valkey.FlushAll()

	for _, client := range clients {
		s.eventually(func() bool { return s.valkey.Exists(ownerKey(client)) }, "the connection hasn't been registered again")
	}
	for _, client := range clients {
		s.Zero(s.timesNotified(client), "no live instance is to be taken for dead")
	}
}

// awaitAcquaintance waits until the instances know each other.
func (s *clusterFailureTestSuite) awaitAcquaintance() {
	for i := range s.wsGateways {
		s.eventually(func() bool { return len(s.knownBy(i)) == numClusterInstances }, "an instance isn't known")
	}
}

// requireDelivered pushes to the client through the instance for the duration. Each push has to be delivered.
func (s *clusterFailureTestSuite) requireDelivered(addr string, client *Client, duration time.Duration) {
	s.T().Helper()
	for start := time.Now(); time.Since(start) < duration; time.Sleep(10 * time.Millisecond) {
		s.Require().Equal(http.StatusNoContent, s.push(addr, client), "after %s", time.Since(start))
		<-client.msgFromAppChan
	}
}

func (s *clusterFailureTestSuite) TestPushesAreDeliveredWhenValkeyLosesItsData() {
	client := s.connectTo(s.instanceAddrs[0])
	s.awaitAcquaintance()

	s.valkey.FlushAll()

	s.requireDelivered(s.instanceAddrs[1], client, time.Second)
}

// During the outage, the records of both instances expire. Afterwards, the one that is called must not take the other one
// for dead, before that has renewed its record.
func (s *clusterFailureTestSuite) TestPushesAreDeliveredDuringAndAfterALongOutageOfValkey() {
	owner := s.startMortalInstance(fmt.Sprintf("127.0.0.1:%d", freePort()))
	peer := s.startMortalInstance(fmt.Sprintf("127.0.0.1:%d", freePort()))
	client := s.connectTo(owner.addr) // the peer knows the owner, because it has started after it

	s.valkey.Suspend()
	s.requireDelivered(peer.addr, client, 3*mortalHeartbeatTTL)
	s.valkey.Resume()
	s.requireDelivered(peer.addr, client, 3*mortalHeartbeatTTL)
}

func (s *clusterFailureTestSuite) TestPushesToADeadInstanceFailUntilItsRecordExpires() {
	// Long enough for the first push after the kill to find the record.
	const heartbeatTTL = 5 * time.Second
	dying := s.startMortalInstanceWithTTL(fmt.Sprintf("127.0.0.1:%d", freePort()), heartbeatTTL)
	peer := s.instanceAddrs[0]
	client := s.connectTo(dying.addr)
	s.Require().Equal(http.StatusNoContent, s.push(peer, client))

	dying.kill()

	s.Equal(http.StatusBadGateway, s.push(peer, client))
	s.eventually(func() bool {
		status := s.push(peer, client)
		s.Contains([]int{http.StatusBadGateway, http.StatusGone}, status)
		return status == http.StatusGone
	}, "the app hasn't been told that the connection is gone")
	s.Equal(http.StatusGone, s.push(peer, client), "410 is final")
}

// The app needn't wait for the record of the crashed run to expire.
func (s *clusterFailureTestSuite) TestConnectionsOfACrashedInstanceAreGoneAsSoonAsItIsBack() {
	crashing := s.startMortalInstance(fmt.Sprintf("127.0.0.1:%d", freePort()))
	peer := s.instanceAddrs[0]
	client := s.connectTo(crashing.addr)
	s.Require().Equal(http.StatusNoContent, s.push(peer, client))

	crashing.kill()
	restarted := s.startMortalInstance(crashing.addr)

	s.Equal(http.StatusGone, s.push(peer, client))
	s.Equal(http.StatusGone, s.push(restarted.addr, client))
	s.Equal(http.StatusNoContent, s.push(peer, s.connectTo(restarted.addr)), "the new run is reachable at once")
}

// knownBy returns the run ids of the instances that the i-th instance knows.
func (s *clusterFailureTestSuite) knownBy(i int) map[string]string {
	return s.wsGateways[i].KnownInstances()
}

func (s *clusterFailureTestSuite) TestInstancesKnowEachOther() {
	mortal := s.startMortalInstance(fmt.Sprintf("127.0.0.1:%d", freePort()))
	client := s.connectTo(mortal.addr)
	runId, _, _ := strings.Cut(string(client.connectionId), wsgw.RunIdSeparator)

	for i := range s.wsGateways {
		s.eventually(func() bool { return len(s.knownBy(i)) == numClusterInstances+1 }, "an instance isn't known")
		s.Equal(mortal.addr, s.knownBy(i)[runId])
	}
}

func (s *clusterFailureTestSuite) TestInstancesStayKnownWhenValkeyFailsOrLosesItsData() {
	s.awaitAcquaintance()
	before := s.knownBy(0)
	newRefreshes := s.countNew("wsgw.cluster.refreshes", "outcome")

	s.valkey.Suspend()
	s.eventually(func() bool { return newRefreshes()["error"] >= numClusterInstances }, "the refreshes haven't failed")
	s.Equal(before, s.knownBy(0))

	s.valkey.Resume()
	s.valkey.FlushAll()
	for runId := range before {
		s.eventually(func() bool { return s.valkey.Exists("wsgw:instance:" + runId) }, "the record hasn't been renewed")
	}
	for i := range s.wsGateways {
		s.Equal(before, s.knownBy(i))
	}
}
