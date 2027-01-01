package wsgw

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"wsgw/internal/config"
	"wsgw/internal/contract"
	"wsgw/test/metricstest"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/gin-gonic/gin"
	"github.com/rs/xid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestCluster returns the cluster support of the instance "me:1", without its heartbeat and sweeper.
func newTestCluster(t *testing.T) (*ClusterSupport, *miniredis.Miniredis) {
	store := miniredis.RunT(t)
	return newTestInstance(t, store, "me:1"), store
}

func newTestInstance(t *testing.T, store *miniredis.Miniredis, addr string) *ClusterSupport {
	cluster := NewClusterSupport(config.Config{
		InstanceAddr:    addr,
		ValkeyURL:       "redis://" + store.Addr(),
		MaxIdleAppConns: 1,
		Push:            testSettings,
		Cluster:         config.DefaultClusterSettings,
	})
	t.Cleanup(cluster.client.Close)
	return cluster
}

// pushThrough pushes to the connection through the instance, as the app would. Cancel ctx to simulate that the app
// gives up. The instance has no connections of its own.
func pushThrough(ctx context.Context, cluster *ClusterSupport, connId string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.POST(fmt.Sprintf("%s/:%s", contract.MessagePath, contract.ConnIdPathParamName), pushHandler(newTestConnections(testSettings), 1024, cluster))
	answer := httptest.NewRecorder()
	engine.ServeHTTP(answer, httptest.NewRequestWithContext(ctx, http.MethodPost, contract.MessagePath+"/"+connId, strings.NewReader("hello")))
	return answer
}

// requireForwarded checks how the only push was counted: as a forwarded request, and among the pushes.
func requireForwarded(t *testing.T, metrics metricstest.Metrics, forward forwardOutcome, push pushOutcome) {
	t.Helper()
	require.Equal(t, map[string]int64{"/message " + string(forward): 1}, metrics.ByTag(t, "wsgw.cluster.forwards", "path", "outcome"))
	require.Equal(t, map[string]int64{string(push): 1}, metrics.ByTag(t, "wsgw.push.attempts", "outcome"))
}

// ownerRunId is the run id of the owner that the tests simulate.
var ownerRunId = xid.New().String()

// startPeer simulates another instance, with the given run id. It returns the address.
func startPeer(t *testing.T, runId string, answer http.HandlerFunc) string {
	return startServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(instanceHeaderKey, runId)
		answer(w, r)
	})
}

// startServer starts a server that doesn't answer as a wsgw instance does. It returns the address.
func startServer(t *testing.T, answer http.HandlerFunc) string {
	server := httptest.NewServer(answer)
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

func answerWith(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
}

func neverCalled(t *testing.T) http.HandlerFunc {
	return func(http.ResponseWriter, *http.Request) { t.Error("the request was forwarded") }
}

// unreachableAddr refuses connections: nothing listens on port 1.
const unreachableAddr = "127.0.0.1:1"

// The app gets the owner's answer as it is, so that it is told to slow down, whichever instance it pushes through.
// Valkey isn't needed if the owner is known.
func TestOwnersAnswerIsPassedOn(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusGone, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			owner := startPeer(t, ownerRunId, func(w http.ResponseWriter, r *http.Request) {
				if status == http.StatusServiceUnavailable {
					w.Header().Set("Retry-After", "7")
				}
				w.WriteHeader(status)
			})
			metrics := metricstest.Collect(t)
			cluster, store := newTestCluster(t)
			cluster.instances.add(ownerRunId, owner)
			store.SetError("down")

			answer := pushThrough(context.Background(), cluster, string(withRunId(ownerRunId, "c1")))

			require.Equal(t, status, answer.Code)
			if status == http.StatusServiceUnavailable {
				require.Equal(t, "7", answer.Header().Get("Retry-After"))
			}
			requireForwarded(t, metrics, forwardAnswered, pushForwarded)
		})
	}
}

// Nobody has to be asked about an id that no instance has made. It must not get into a Valkey key, either.
func TestIdWithoutAValidRunIdBelongsToNoConnection(t *testing.T) {
	for _, connId := range []string{"c1", ownerRunId, "-c1", "run1-c1", strings.ToUpper(ownerRunId) + "-c1", ownerRunId + "x-c1", "*-c1"} {
		t.Run(connId, func(t *testing.T) {
			metrics := metricstest.Collect(t)
			cluster, store := newTestCluster(t)
			store.SetError("down")

			require.Equal(t, http.StatusGone, pushThrough(context.Background(), cluster, connId).Code)
			requireForwarded(t, metrics, forwardConnectionGone, pushConnectionGone)
		})
	}
}

// The instance knows its own connections: if one isn't in its registry, it has ended, and nobody has to be asked.
func TestOwnConnectionThatIsNotInTheRegistryHasEnded(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	store.SetError("down")
	unregisteredConnId := string(withRunId(cluster.myRunId, "c1"))

	require.Equal(t, http.StatusGone, pushThrough(context.Background(), cluster, unregisteredConnId).Code)
	requireForwarded(t, metrics, forwardConnectionGone, pushConnectionGone)
}

// Otherwise the instance would forward the request to itself, again and again.
func TestConnectionOfAPreviousRunAtTheSameAddressHasEnded(t *testing.T) {
	metrics := metricstest.Collect(t)
	myAddr := startServer(t, neverCalled(t))
	cluster := newTestInstance(t, miniredis.RunT(t), myAddr)
	previousRunId := xid.New().String()
	cluster.instances.add(previousRunId, myAddr) // its record hasn't expired yet

	require.Equal(t, http.StatusGone, pushThrough(context.Background(), cluster, string(withRunId(previousRunId, "c1"))).Code)
	requireForwarded(t, metrics, forwardConnectionGone, pushConnectionGone)
}

func TestConnectionIsGoneWhenAnotherRunAnswers(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, _ := newTestCluster(t)
	cluster.instances.add(ownerRunId, startPeer(t, xid.New().String(), answerWith(http.StatusGone)))

	require.Equal(t, http.StatusGone, pushThrough(context.Background(), cluster, string(withRunId(ownerRunId, "c1"))).Code)
	requireForwarded(t, metrics, forwardConnectionGone, pushConnectionGone)
}

// Whatever it is that answers, a proxy for example, it can't tell that the connection is gone.
func TestPushFailsWhenSomethingElseThanAnInstanceAnswers(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusGone, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			metrics := metricstest.Collect(t)
			cluster, _ := newTestCluster(t)
			cluster.instances.add(ownerRunId, startServer(t, answerWith(status)))

			require.Equal(t, http.StatusBadGateway, pushThrough(context.Background(), cluster, string(withRunId(ownerRunId, "c1"))).Code)
			requireForwarded(t, metrics, forwardOwnerUnreachable, pushForwardingFailed)
		})
	}
}

// An owner that can't be reached may be back soon, unless its record has expired, too.
func TestPushWhenTheOwnerIsUnreachable(t *testing.T) {
	type expectation struct {
		status     int
		forward    forwardOutcome
		push       pushOutcome
		staysKnown bool
	}
	mayBeBack := expectation{http.StatusBadGateway, forwardOwnerUnreachable, pushForwardingFailed, true}
	isGone := expectation{http.StatusGone, forwardConnectionGone, pushConnectionGone, false}

	for _, variant := range []struct {
		name    string
		prepare func(store *miniredis.Miniredis)
		expect  expectation
	}{
		{
			name:    "it has a record",
			prepare: func(store *miniredis.Miniredis) { _ = store.Set(keyInstance+ownerRunId, "owner:1") },
			expect:  mayBeBack,
		},
		{
			name:    "its record has expired",
			prepare: func(*miniredis.Miniredis) {},
			expect:  isGone,
		},
		{
			name:    "Valkey is down",
			prepare: func(store *miniredis.Miniredis) { store.SetError("down") },
			expect:  mayBeBack,
		},
	} {
		t.Run(variant.name, func(t *testing.T) {
			metrics := metricstest.Collect(t)
			cluster, store := newTestCluster(t)
			cluster.instances.add(ownerRunId, unreachableAddr)
			variant.prepare(store)

			require.Equal(t, variant.expect.status, pushThrough(context.Background(), cluster, string(withRunId(ownerRunId, "c1"))).Code)

			requireForwarded(t, metrics, variant.expect.forward, variant.expect.push)
			_, known := cluster.instances.addr(ownerRunId)
			require.Equal(t, variant.expect.staysKnown, known)
		})
	}
}

// The owner may have delivered the push: whether it has a record doesn't matter.
func TestPushFailsWhenTheOwnerDoesNotAnswer(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{
		"in time": func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body) // only after this does the server notice that the forwarder hangs up
			<-r.Context().Done()
		},
		"but hangs up": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
	} {
		t.Run(name, func(t *testing.T) {
			metrics := metricstest.Collect(t)
			cluster, _ := newTestCluster(t)
			cluster.peerAnswerTimeout = 200 * time.Millisecond
			cluster.instances.add(ownerRunId, startPeer(t, ownerRunId, answer))

			require.Equal(t, http.StatusBadGateway, pushThrough(context.Background(), cluster, string(withRunId(ownerRunId, "c1"))).Code)

			requireForwarded(t, metrics, forwardOwnerUnreachable, pushForwardingFailed)
			_, known := cluster.instances.addr(ownerRunId)
			require.True(t, known)
		})
	}
}

// The app can push to the first connections of an instance before the others have read its record.
func TestOwnerThatIsNotKnownYetIsLookedUp(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	owner := startPeer(t, ownerRunId, answerWith(http.StatusNoContent))
	require.NoError(t, store.Set(keyInstance+ownerRunId, owner))
	connId := string(withRunId(ownerRunId, "c1"))
	_, known := cluster.instances.addr(ownerRunId)
	require.False(t, known)

	require.Equal(t, http.StatusNoContent, pushThrough(context.Background(), cluster, connId).Code, "the address is looked up in Valkey")
	requireForwarded(t, metrics, forwardAnswered, pushForwarded)

	store.SetError("down")
	require.Equal(t, http.StatusNoContent, pushThrough(context.Background(), cluster, connId).Code, "the owner is known from now on")
}

func TestConnectionOfAnUnknownInstanceWithoutARecordIsGone(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, _ := newTestCluster(t)

	require.Equal(t, http.StatusGone, pushThrough(context.Background(), cluster, string(withRunId(ownerRunId, "c1"))).Code)
	requireForwarded(t, metrics, forwardConnectionGone, pushConnectionGone)
}

func TestPushFailsWhenAnUnknownOwnerCannotBeLookedUp(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	store.SetError("down")

	require.Equal(t, http.StatusInternalServerError, pushThrough(context.Background(), cluster, string(withRunId(ownerRunId, "c1"))).Code)
	requireForwarded(t, metrics, forwardOwnerLookupFailed, pushForwardingFailed)
}

// Only the run id of a connection id is checked. The rest must not change where the request goes.
func TestForwardedIdIsEscaped(t *testing.T) {
	cluster, _ := newTestCluster(t)
	connId := withRunId(ownerRunId, "../c1?x=y")
	cluster.instances.add(ownerRunId, startPeer(t, ownerRunId, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != contract.MessagePath+"/"+string(connId) || r.URL.RawQuery != "" {
			t.Errorf("unexpected URL: %s", r.URL)
		}
		w.WriteHeader(http.StatusGone)
	}))

	answer, err := cluster.forwardPush(context.Background(), connId, "hello")

	require.NoError(t, err)
	require.Equal(t, http.StatusGone, answer.status)
}

// The app that stops waiting is no sign of a problem with the owner.
func TestForwardedPushIsCountedAsCanceledWhenTheAppGivesUp(t *testing.T) {
	pushArrived := make(chan struct{})
	owner := startPeer(t, ownerRunId, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // only after this does the server notice that the forwarder hangs up
		close(pushArrived)
		<-r.Context().Done() // never answers
	})
	metrics := metricstest.Collect(t)
	cluster, _ := newTestCluster(t)
	cluster.instances.add(ownerRunId, owner)

	// The app pushes, and gives up while the owner is still busy with the push.
	appCtx, appGivesUp := context.WithCancel(context.Background())
	defer appGivesUp()
	go func() {
		<-pushArrived
		appGivesUp()
	}()
	pushThrough(appCtx, cluster, string(withRunId(ownerRunId, "c1")))

	_, known := cluster.instances.addr(ownerRunId)
	require.True(t, known)
	requireForwarded(t, metrics, forwardCanceled, pushCanceled)
}

// registerFor writes the Valkey entries of a connection that ownerId has, without a running instance of that owner.
func registerFor(t *testing.T, store *miniredis.Miniredis, ownerId string, connId string) {
	t.Helper()
	require.NoError(t, store.Set(keyOwner+connId, ownerId))
	_, err := store.SAdd(keyConnsByOwner+ownerId, connId)
	require.NoError(t, err)
}

// The sweeper removes the entries of an instance without a heartbeat, and leaves the others alone.
func TestSweeperReapsDeadOwners(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	registerFor(t, store, "dead:1/run1", "c1")
	registerFor(t, store, "alive:1/run1", "c2")
	require.NoError(t, store.Set(keyHeartbeat+"alive:1/run1", "0"))

	cluster.sweepOnce(context.Background())

	require.False(t, store.Exists(keyOwner+"c1"))
	require.False(t, store.Exists(keyConnsByOwner+"dead:1/run1"))
	require.True(t, store.Exists(keyOwner+"c2"))
	require.True(t, store.Exists(keyConnsByOwner+"alive:1/run1"))
	require.Equal(t, int64(1), metrics.Count(t, "wsgw.cluster.reaped_owners"))
	require.Equal(t, int64(1), metrics.Count(t, "wsgw.cluster.reaped_connections"))
	require.Equal(t, map[string]int64{"ok": 1}, metrics.ByTag(t, "wsgw.cluster.sweep.duration", "outcome"))
}

// If looking up the connections of a dead owner fails, the other dead owners are reaped all the same, and this one in
// the next sweep.
func TestSweeperReapsTheOthersWhenOneDeadOwnerFails(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	registerFor(t, store, "dead:1/run1", "c1")
	registerFor(t, store, "dead:2/run1", "c2")
	store.Server().SetPreHook(func(peer *server.Peer, cmd string, args ...string) bool {
		if cmd == "SMEMBERS" && args[0] == keyConnsByOwner+"dead:1/run1" {
			peer.WriteError("temporary failure")
			return true
		}
		return false
	})

	cluster.sweepOnce(context.Background())

	require.True(t, store.Exists(keyOwner+"c1"))
	require.False(t, store.Exists(keyOwner+"c2"))
	require.Equal(t, int64(1), metrics.Count(t, "wsgw.cluster.reaped_owners"))
	require.Equal(t, int64(1), metrics.Count(t, "wsgw.cluster.reaped_connections"))
	require.Equal(t, map[string]int64{"error": 1}, metrics.ByTag(t, "wsgw.cluster.sweep.duration", "outcome"))

	store.Server().SetPreHook(nil)
	store.FastForward(cluster.sweepTurnDuration())
	cluster.sweepOnce(context.Background())

	require.False(t, store.Exists(keyOwner+"c1"))
	require.Equal(t, int64(2), metrics.Count(t, "wsgw.cluster.reaped_owners"))
	require.Equal(t, int64(2), metrics.Count(t, "wsgw.cluster.reaped_connections"))
	require.Equal(t, map[string]int64{"error": 1, "ok": 1}, metrics.ByTag(t, "wsgw.cluster.sweep.duration", "outcome"))
}

// Every live instance has a sweeper, but they take turns.
func TestOnlyOneOfSeveralInstancesSweepsInATurn(t *testing.T) {
	metrics := metricstest.Collect(t)
	store := miniredis.RunT(t)
	const connections = valkeyBatchSize + 1
	for i := range connections {
		registerFor(t, store, "dead:1/run1", fmt.Sprintf("c%d", i))
	}

	var sweepers sync.WaitGroup
	start := make(chan struct{})
	for i := range 5 {
		instance := newTestInstance(t, store, fmt.Sprintf("alive:%d", i))
		sweepers.Go(func() {
			<-start
			instance.sweepOnce(context.Background())
		})
	}
	close(start)
	sweepers.Wait()

	require.Equal(t, []string{keySweepTurn}, store.Keys(), "only the turn is left")
	require.Equal(t, int64(1), metrics.Count(t, "wsgw.cluster.reaped_owners"))
	require.Equal(t, int64(connections), metrics.Count(t, "wsgw.cluster.reaped_connections"))
	require.Equal(t, map[string]int64{"ok": 1}, metrics.ByTag(t, "wsgw.cluster.sweep.duration", "outcome"))
}

// Nobody gives a turn back: it has to expire.
func TestSweepTurnExpiresBeforeTheNextInterval(t *testing.T) {
	cluster, store := newTestCluster(t)

	cluster.sweepOnce(context.Background())

	turn := store.TTL(keySweepTurn)
	// If the turn didn't expire at all, nobody would ever sweep again.
	require.Positive(t, turn)
	// If it lasted until the next tick, the instance that took it would skip every other sweep.
	require.Less(t, turn, cluster.settings.SweepInterval)
}

func TestSweepFailsWhenItsTurnIsOver(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	cluster.settings.SweepInterval = 100 * time.Millisecond
	registerFor(t, store, "dead:1/run1", "c1")
	valkeyRecovers := make(chan struct{})
	t.Cleanup(func() { close(valkeyRecovers) })
	store.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool {
		if cmd == "SCAN" {
			<-valkeyRecovers
		}
		return false
	})

	cluster.sweepOnce(context.Background()) // would hang without a time limit

	require.True(t, store.Exists(keyOwner+"c1"))
	require.Equal(t, map[string]int64{"error": 1}, metrics.ByTag(t, "wsgw.cluster.sweep.duration", "outcome"))
}

func TestSweepFailsWhenTheTurnCannotBeTaken(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	registerFor(t, store, "dead:1/run1", "c1")
	store.Server().SetPreHook(func(peer *server.Peer, cmd string, _ ...string) bool {
		if cmd == "SET" {
			peer.WriteError("temporary failure")
			return true
		}
		return false
	})

	cluster.sweepOnce(context.Background())

	require.True(t, store.Exists(keyOwner+"c1"))
	require.Equal(t, map[string]int64{"error": 1}, metrics.ByTag(t, "wsgw.cluster.sweep.duration", "outcome"))
}

// Otherwise nothing would lead the next sweep to the owner keys that are left, and pushes would get 502 forever.
func TestSweeperKeepsTheOwnersConnectionsUntilTheOwnerKeysAreDeleted(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	registerFor(t, store, "dead:1/run1", "c1")
	store.Server().SetPreHook(func(peer *server.Peer, cmd string, args ...string) bool {
		if cmd == "DEL" && args[0] == keyOwner+"c1" {
			peer.WriteError("temporary failure")
			return true
		}
		return false
	})

	cluster.sweepOnce(context.Background())

	require.True(t, store.Exists(keyConnsByOwner+"dead:1/run1"))
	require.Zero(t, metrics.Count(t, "wsgw.cluster.reaped_owners"))
	require.Equal(t, map[string]int64{"error": 1}, metrics.ByTag(t, "wsgw.cluster.sweep.duration", "outcome"))

	store.Server().SetPreHook(nil)
	store.FastForward(cluster.sweepTurnDuration())
	cluster.sweepOnce(context.Background())

	require.False(t, store.Exists(keyOwner+"c1"))
	require.False(t, store.Exists(keyConnsByOwner+"dead:1/run1"))
	require.Equal(t, int64(1), metrics.Count(t, "wsgw.cluster.reaped_owners"))
}

// A crashed instance that is back at the same address is another owner: its heartbeat doesn't keep the connections of
// the previous run alive.
func TestSweeperReapsThePreviousRun(t *testing.T) {
	ctx := context.Background()
	store := miniredis.RunT(t)
	previous := newTestInstance(t, store, "me:1")
	require.NoError(t, previous.writeHeartbeat(ctx))
	require.NoError(t, previous.registerConnection(ctx, "c1"))

	restarted := newTestInstance(t, store, "me:1")
	store.FastForward(config.DefaultClusterSettings.HeartbeatTTL)
	require.NoError(t, restarted.writeHeartbeat(ctx))
	require.NoError(t, restarted.registerConnection(ctx, "c2"))

	restarted.sweepOnce(ctx)

	require.False(t, store.Exists(keyOwner+"c1"))
	require.True(t, store.Exists(keyOwner+"c2"))
}

// requireRegistered checks that exactly these connections are registered for the instance.
func requireRegistered(t *testing.T, cluster *ClusterSupport, store *miniredis.Miniredis, connIds ...string) {
	t.Helper()
	var persisted []string
	if store.Exists(keyConnsByOwner + cluster.myId) {
		var err error
		persisted, err = store.SMembers(keyConnsByOwner + cluster.myId)
		require.NoError(t, err)
	}
	require.ElementsMatch(t, connIds, persisted)

	var owned []string
	for _, key := range store.Keys() {
		if connId, ok := strings.CutPrefix(key, keyOwner); ok {
			owner, err := store.Get(key)
			require.NoError(t, err)
			if owner == cluster.myId {
				owned = append(owned, connId)
			}
		}
	}
	require.ElementsMatch(t, connIds, owned)
}

func TestReconcileRemovesWhatAFailedDeregistrationLeft(t *testing.T) {
	ctx := context.Background()
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	require.NoError(t, cluster.registerConnection(ctx, "c1"))
	require.NoError(t, cluster.registerConnection(ctx, "c2"))
	store.SetError("down")
	require.Error(t, cluster.deregisterConnection(ctx, "c1"))
	cluster.reconcileOnce(ctx)
	store.SetError("")
	requireRegistered(t, cluster, store, "c1", "c2")
	require.Equal(t, map[string]int64{"deregister": 1}, metrics.ByTag(t, "wsgw.cluster.registration_failures", "operation"))
	require.Equal(t, map[string]int64{"error": 1}, metrics.ByTag(t, "wsgw.cluster.reconcile.duration", "outcome"))
	require.Empty(t, metrics.ByTag(t, "wsgw.cluster.reconciled_connections", "correction"))

	cluster.reconcileOnce(ctx)

	requireRegistered(t, cluster, store, "c2")
	require.Equal(t, map[string]int64{"error": 1, "ok": 1}, metrics.ByTag(t, "wsgw.cluster.reconcile.duration", "outcome"))
	require.Equal(t, map[string]int64{"removed": 1}, metrics.ByTag(t, "wsgw.cluster.reconciled_connections", "correction"))
}

func TestReconcileMakesUpForAFailedRegistration(t *testing.T) {
	ctx := context.Background()
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	store.SetError("down")
	require.Error(t, cluster.registerConnection(ctx, "c1"))
	store.SetError("")

	require.NoError(t, cluster.reconcile(ctx))

	requireRegistered(t, cluster, store, "c1")
	require.Equal(t, map[string]int64{"register": 1}, metrics.ByTag(t, "wsgw.cluster.registration_failures", "operation"))
	require.Equal(t, map[string]int64{"registered": 1}, metrics.ByTag(t, "wsgw.cluster.reconciled_connections", "correction"))
}

// The heartbeat has to be back, too: otherwise, a sweeper would reap the connections.
func TestReconcileRestoresEverythingAfterValkeyLostItsData(t *testing.T) {
	ctx := context.Background()
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	var connIds []string
	for i := range 2*valkeyBatchSize + 1 {
		connId := fmt.Sprintf("c%d", i)
		connIds = append(connIds, connId)
		require.NoError(t, cluster.registerConnection(ctx, contract.ConnectionID(connId)))
	}
	store.FlushAll()

	require.NoError(t, cluster.reconcile(ctx))

	requireRegistered(t, cluster, store, connIds...)
	require.True(t, store.Exists(keyHeartbeat+cluster.myId))
	require.Equal(t, map[string]int64{"registered": int64(len(connIds))}, metrics.ByTag(t, "wsgw.cluster.reconciled_connections", "correction"))
}

func TestReconcileRestoresAMissingOwnerKey(t *testing.T) {
	ctx := context.Background()
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	require.NoError(t, cluster.registerConnection(ctx, "c1"))
	require.NoError(t, cluster.registerConnection(ctx, "c2"))
	store.Del(keyOwner + "c1")

	require.NoError(t, cluster.reconcile(ctx))

	requireRegistered(t, cluster, store, "c1", "c2")
	require.Equal(t, map[string]int64{"registered": 1}, metrics.ByTag(t, "wsgw.cluster.reconciled_connections", "correction"))
}

// While the entries are being reconciled, some connections come and go, and others stay. Only the latter end up registered.
func TestReconcileKeepsOnlyLiveConnectionsWhileOthersComeAndGo(t *testing.T) {
	ctx := context.Background()
	cluster, store := newTestCluster(t)
	var workers sync.WaitGroup
	var staying []string
	for worker := range 8 {
		stays := fmt.Sprintf("stays-%d", worker)
		staying = append(staying, stays)
		workers.Go(func() {
			assert.NoError(t, cluster.registerConnection(ctx, contract.ConnectionID(stays)))
			for i := range 50 {
				goes := contract.ConnectionID(fmt.Sprintf("goes-%d-%d", worker, i))
				assert.NoError(t, cluster.registerConnection(ctx, goes))
				assert.NoError(t, cluster.deregisterConnection(ctx, goes))
			}
		})
	}
	working, workersDone := context.WithCancel(ctx)
	go func() {
		workers.Wait()
		workersDone()
	}()
	for working.Err() == nil {
		store.FlushAll()
		require.NoError(t, cluster.reconcile(ctx))
	}

	require.NoError(t, cluster.reconcile(ctx))

	requireRegistered(t, cluster, store, staying...)
}
