package wsgw

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"wsgw/internal/config"
	"wsgw/internal/contract"
	"wsgw/test/metricstest"

	"github.com/alicebob/miniredis/v2"
	"github.com/rs/xid"
	"github.com/stretchr/testify/require"
)

// newTestCluster returns the cluster support of the instance "me:1", without refreshing the instances.
func newTestCluster(t *testing.T) (*ClusterSupport, *miniredis.Miniredis) {
	store := miniredis.RunT(t)
	return newTestInstance(t, store, "me:1"), store
}

func newTestInstance(t *testing.T, store *miniredis.Miniredis, addr string) *ClusterSupport {
	cluster := NewClusterSupport(config.Config{
		InstanceAddr:    addr,
		ValkeyURL:       "redis://" + store.Addr(),
		MaxIdleAppConns: 1,
		Cluster:         config.DefaultClusterSettings,
	}, time.Second)
	t.Cleanup(cluster.client.Close)
	return cluster
}

// requireForwarded checks how the only push was counted.
func requireForwarded(t *testing.T, metrics metricstest.Metrics, outcome forwardOutcome) {
	t.Helper()
	require.Equal(t, map[string]int64{"/message " + string(outcome): 1}, metrics.ByTag(t, "wsgw.cluster.forwards", "path", "outcome"))
}

// requireLookupFailed checks that the error is neither of those that have a meaning of their own.
func requireLookupFailed(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	require.NotErrorIs(t, err, errOwnerNotFound)
	require.NotErrorIs(t, err, errForwardFailed)
}

// ownerInstanceId is the id of the owner that the tests simulate.
var ownerInstanceId = xid.New().String()

// startPeer simulates another instance, with the given id. It returns the address.
func startPeer(t *testing.T, instanceId string, answer http.HandlerFunc) string {
	return startServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(instanceHeaderKey, instanceId)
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
			owner := startPeer(t, ownerInstanceId, func(w http.ResponseWriter, r *http.Request) {
				if status == http.StatusServiceUnavailable {
					w.Header().Set("Retry-After", "7")
				}
				w.WriteHeader(status)
			})
			metrics := metricstest.Collect(t)
			cluster, store := newTestCluster(t)
			cluster.instances.add(ownerInstanceId, owner)
			store.SetError("down")

			answer, err := cluster.forwardPush(context.Background(), withInstanceId(ownerInstanceId, "c1"), "hello")

			require.NoError(t, err)
			require.Equal(t, status, answer.status)
			if status == http.StatusServiceUnavailable {
				require.Equal(t, "7", answer.retryAfter)
			}
			requireForwarded(t, metrics, forwardAnswered)
		})
	}
}

// Nobody has to be asked about an id that no instance has made. It must not get into a Valkey key, either.
func TestIdWithoutAValidInstanceIdBelongsToNoConnection(t *testing.T) {
	for _, connId := range []string{"c1", ownerInstanceId, "-c1", "instance1-c1", strings.ToUpper(ownerInstanceId) + "-c1", ownerInstanceId + "x-c1", "*-c1"} {
		t.Run(connId, func(t *testing.T) {
			metrics := metricstest.Collect(t)
			cluster, store := newTestCluster(t)
			store.SetError("down")

			_, err := cluster.forwardPush(context.Background(), contract.ConnectionID(connId), "hello")
			require.ErrorIs(t, err, errOwnerNotFound)
			requireForwarded(t, metrics, forwardConnectionGone)
		})
	}
}

// The instance knows its own connections: if one isn't in its registry, it has ended, and nobody has to be asked.
func TestOwnConnectionThatIsNotInTheRegistryHasEnded(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	store.SetError("down")
	unregisteredConnId := cluster.connectionID("c1")

	_, err := cluster.forwardPush(context.Background(), unregisteredConnId, "hello")
	require.ErrorIs(t, err, errOwnerNotFound)
	requireForwarded(t, metrics, forwardConnectionGone)
}

// Otherwise the instance would forward the request to itself, again and again.
func TestConnectionOfAPreviousInstanceAtTheSameAddressHasEnded(t *testing.T) {
	metrics := metricstest.Collect(t)
	myAddr := startServer(t, neverCalled(t))
	cluster := newTestInstance(t, miniredis.RunT(t), myAddr)
	previousInstanceId := xid.New().String()
	cluster.instances.add(previousInstanceId, myAddr) // its heartbeat hasn't expired yet

	_, err := cluster.forwardPush(context.Background(), withInstanceId(previousInstanceId, "c1"), "hello")
	require.ErrorIs(t, err, errOwnerNotFound)
	requireForwarded(t, metrics, forwardConnectionGone)
}

func TestConnectionIsGoneWhenAnotherInstanceAnswers(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, _ := newTestCluster(t)
	cluster.instances.add(ownerInstanceId, startPeer(t, xid.New().String(), answerWith(http.StatusGone)))

	_, err := cluster.forwardPush(context.Background(), withInstanceId(ownerInstanceId, "c1"), "hello")
	require.ErrorIs(t, err, errOwnerNotFound)
	requireForwarded(t, metrics, forwardConnectionGone)
}

// Whatever it is that answers, a proxy for example, it can't tell that the connection is gone.
func TestPushFailsWhenSomethingElseThanAnInstanceAnswers(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusGone, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			metrics := metricstest.Collect(t)
			cluster, _ := newTestCluster(t)
			cluster.instances.add(ownerInstanceId, startServer(t, answerWith(status)))

			_, err := cluster.forwardPush(context.Background(), withInstanceId(ownerInstanceId, "c1"), "hello")
			require.ErrorIs(t, err, errForwardFailed)
			requireForwarded(t, metrics, forwardOwnerUnreachable)
		})
	}
}

// An owner that can't be reached may be back soon, unless its heartbeat has expired, too.
func TestPushWhenTheOwnerIsUnreachable(t *testing.T) {
	type expectation struct {
		err        error
		outcome    forwardOutcome
		staysKnown bool
	}
	mayBeBack := expectation{errForwardFailed, forwardOwnerUnreachable, true}
	isGone := expectation{errOwnerNotFound, forwardConnectionGone, false}

	for _, variant := range []struct {
		name    string
		prepare func(store *miniredis.Miniredis)
		expect  expectation
	}{
		{
			name:    "it has a heartbeat",
			prepare: func(store *miniredis.Miniredis) { _ = store.Set(keyHeartbeat+ownerInstanceId, "owner:1") },
			expect:  mayBeBack,
		},
		{
			name:    "its heartbeat has expired",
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
			cluster.instances.add(ownerInstanceId, unreachableAddr)
			variant.prepare(store)

			_, err := cluster.forwardPush(context.Background(), withInstanceId(ownerInstanceId, "c1"), "hello")

			require.ErrorIs(t, err, variant.expect.err)
			requireForwarded(t, metrics, variant.expect.outcome)
			_, known := cluster.instances.addr(ownerInstanceId)
			require.Equal(t, variant.expect.staysKnown, known)
		})
	}
}

// The owner may have delivered the push: whether it has a heartbeat doesn't matter.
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
			cluster.instances.add(ownerInstanceId, startPeer(t, ownerInstanceId, answer))

			_, err := cluster.forwardPush(context.Background(), withInstanceId(ownerInstanceId, "c1"), "hello")
			require.ErrorIs(t, err, errForwardFailed)

			requireForwarded(t, metrics, forwardOwnerUnreachable)
			_, known := cluster.instances.addr(ownerInstanceId)
			require.True(t, known)
		})
	}
}

// The app can push to the first connections of an instance before the others have read its heartbeat.
func TestOwnerThatIsNotKnownYetIsLookedUp(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	owner := startPeer(t, ownerInstanceId, answerWith(http.StatusNoContent))
	require.NoError(t, store.Set(keyHeartbeat+ownerInstanceId, owner))
	connId := withInstanceId(ownerInstanceId, "c1")
	_, known := cluster.instances.addr(ownerInstanceId)
	require.False(t, known)

	answer, err := cluster.forwardPush(context.Background(), connId, "hello")
	require.NoError(t, err, "the address is looked up in Valkey")
	require.Equal(t, http.StatusNoContent, answer.status)
	requireForwarded(t, metrics, forwardAnswered)

	store.SetError("down")
	_, err = cluster.forwardPush(context.Background(), connId, "hello")
	require.NoError(t, err, "the owner is known from now on")
}

func TestConnectionOfAnUnknownInstanceWithoutAHeartbeatIsGone(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, _ := newTestCluster(t)

	_, err := cluster.forwardPush(context.Background(), withInstanceId(ownerInstanceId, "c1"), "hello")
	require.ErrorIs(t, err, errOwnerNotFound)
	requireForwarded(t, metrics, forwardConnectionGone)
}

func TestPushFailsWhenAnUnknownOwnerCannotBeLookedUp(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	store.SetError("down")

	_, err := cluster.forwardPush(context.Background(), withInstanceId(ownerInstanceId, "c1"), "hello")
	requireLookupFailed(t, err)
	requireForwarded(t, metrics, forwardOwnerLookupFailed)
}

// Only the instance id of a connection id is checked. The rest must not change where the request goes.
func TestForwardedIdIsEscaped(t *testing.T) {
	cluster, _ := newTestCluster(t)
	connId := withInstanceId(ownerInstanceId, "../c1?x=y")
	cluster.instances.add(ownerInstanceId, startPeer(t, ownerInstanceId, func(w http.ResponseWriter, r *http.Request) {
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
	owner := startPeer(t, ownerInstanceId, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // only after this does the server notice that the forwarder hangs up
		close(pushArrived)
		<-r.Context().Done() // never answers
	})
	metrics := metricstest.Collect(t)
	cluster, _ := newTestCluster(t)
	cluster.instances.add(ownerInstanceId, owner)

	// The app pushes, and gives up while the owner is still busy with the push.
	appCtx, appGivesUp := context.WithCancel(context.Background())
	defer appGivesUp()
	go func() {
		<-pushArrived
		appGivesUp()
	}()
	_, err := cluster.forwardPush(appCtx, withInstanceId(ownerInstanceId, "c1"), "hello")

	require.Error(t, err)

	_, known := cluster.instances.addr(ownerInstanceId)
	require.True(t, known)
	requireForwarded(t, metrics, forwardCanceled)
}
