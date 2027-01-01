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

// failureSettings make the instances notice things quickly. The TTL of the heartbeats is long, so that an instance
// isn't taken for dead when Valkey is unavailable for a few seconds.
var failureSettings = config.ClusterSettings{
	HeartbeatInterval: 100 * time.Millisecond,
	HeartbeatTTL:      time.Minute,
}

// mortalHeartbeatTTL is for the instances that a test kills: how long the others need to notice it.
const mortalHeartbeatTTL = time.Second

// recoveryTimeout is how long the cluster may take to get over a failure.
const recoveryTimeout = 15 * time.Second

// clusterFailureTestSuite tests how a cluster gets over failures. Each test has a cluster of its own.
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

// timesNotified tells how many times the app has been notified that the client's connection ended.
func (s *clusterFailureTestSuite) timesNotified(client *Client) int {
	return len(s.mockApp.GetCalls(client.connectionId))
}

func (s *clusterFailureTestSuite) TestConnectionMadeWhileValkeyIsDownIsReachableThroughAllInstances() {
	s.awaitAcquaintance()

	s.valkey.Suspend()
	client := s.connectTo(s.instanceAddrs[0])

	for _, addr := range s.instanceAddrs {
		s.Equal(http.StatusNoContent, s.push(addr, client))
	}
	s.valkey.Resume()
	s.Zero(s.timesNotified(client))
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

// During the outage, the heartbeats of both instances expire. Afterwards, the one that is called must not take the
// other one for dead, before that has renewed its heartbeat.
func (s *clusterFailureTestSuite) TestPushesAreDeliveredDuringAndAfterALongOutageOfValkey() {
	owner := s.startMortalInstance(fmt.Sprintf("127.0.0.1:%d", freePort()))
	peer := s.startMortalInstance(fmt.Sprintf("127.0.0.1:%d", freePort()))
	client := s.connectTo(owner.addr) // the peer knows the owner, because it has started after it

	s.valkey.Suspend()
	s.requireDelivered(peer.addr, client, 3*mortalHeartbeatTTL)
	s.valkey.Resume()
	s.requireDelivered(peer.addr, client, 3*mortalHeartbeatTTL)
}

func (s *clusterFailureTestSuite) TestPushesToADeadInstanceFailUntilItsHeartbeatExpires() {
	// Long enough for the first push after the kill to find the heartbeat.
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
	s.Zero(s.timesNotified(client), "a dead instance's connections end without a notification")
}

// The app needn't wait for the heartbeat of the crashed instance to expire.
func (s *clusterFailureTestSuite) TestConnectionsOfACrashedInstanceAreGoneAsSoonAsItIsBack() {
	crashing := s.startMortalInstance(fmt.Sprintf("127.0.0.1:%d", freePort()))
	peer := s.instanceAddrs[0]
	client := s.connectTo(crashing.addr)
	s.Require().Equal(http.StatusNoContent, s.push(peer, client))

	crashing.kill()
	restarted := s.startMortalInstance(crashing.addr)

	s.Equal(http.StatusGone, s.push(peer, client))
	s.Equal(http.StatusGone, s.push(restarted.addr, client))
	s.Equal(http.StatusNoContent, s.push(peer, s.connectTo(restarted.addr)), "the new instance is reachable at once")
}

// knownBy returns the addresses of the instances that the i-th instance knows.
func (s *clusterFailureTestSuite) knownBy(i int) map[string]string {
	return s.wsGateways[i].KnownInstances()
}

func (s *clusterFailureTestSuite) TestInstancesKnowEachOther() {
	mortal := s.startMortalInstance(fmt.Sprintf("127.0.0.1:%d", freePort()))
	client := s.connectTo(mortal.addr)
	instanceId, _, _ := strings.Cut(string(client.connectionId), wsgw.InstanceIdSeparator)

	for i := range s.wsGateways {
		s.eventually(func() bool { return len(s.knownBy(i)) == numClusterInstances+1 }, "an instance isn't known")
		s.Equal(mortal.addr, s.knownBy(i)[instanceId])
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
	for instanceId := range before {
		s.eventually(func() bool { return s.valkey.Exists("wsgw:heartbeat:" + instanceId) }, "the heartbeat hasn't been renewed")
	}
	for i := range s.wsGateways {
		s.Equal(before, s.knownBy(i))
	}
}
