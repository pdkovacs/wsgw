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
	"github.com/gin-gonic/gin"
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

			answer := pushThrough(context.Background(), cluster, string(withInstanceId(ownerInstanceId, "c1")))

			require.Equal(t, status, answer.Code)
			if status == http.StatusServiceUnavailable {
				require.Equal(t, "7", answer.Header().Get("Retry-After"))
			}
			requireForwarded(t, metrics, forwardAnswered, pushForwarded)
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
	unregisteredConnId := string(withInstanceId(cluster.myInstanceId, "c1"))

	require.Equal(t, http.StatusGone, pushThrough(context.Background(), cluster, unregisteredConnId).Code)
	requireForwarded(t, metrics, forwardConnectionGone, pushConnectionGone)
}

// Otherwise the instance would forward the request to itself, again and again.
func TestConnectionOfAPreviousInstanceAtTheSameAddressHasEnded(t *testing.T) {
	metrics := metricstest.Collect(t)
	myAddr := startServer(t, neverCalled(t))
	cluster := newTestInstance(t, miniredis.RunT(t), myAddr)
	previousInstanceId := xid.New().String()
	cluster.instances.add(previousInstanceId, myAddr) // its heartbeat hasn't expired yet

	require.Equal(t, http.StatusGone, pushThrough(context.Background(), cluster, string(withInstanceId(previousInstanceId, "c1"))).Code)
	requireForwarded(t, metrics, forwardConnectionGone, pushConnectionGone)
}

func TestConnectionIsGoneWhenAnotherInstanceAnswers(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, _ := newTestCluster(t)
	cluster.instances.add(ownerInstanceId, startPeer(t, xid.New().String(), answerWith(http.StatusGone)))

	require.Equal(t, http.StatusGone, pushThrough(context.Background(), cluster, string(withInstanceId(ownerInstanceId, "c1"))).Code)
	requireForwarded(t, metrics, forwardConnectionGone, pushConnectionGone)
}

// Whatever it is that answers, a proxy for example, it can't tell that the connection is gone.
func TestPushFailsWhenSomethingElseThanAnInstanceAnswers(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusGone, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			metrics := metricstest.Collect(t)
			cluster, _ := newTestCluster(t)
			cluster.instances.add(ownerInstanceId, startServer(t, answerWith(status)))

			require.Equal(t, http.StatusBadGateway, pushThrough(context.Background(), cluster, string(withInstanceId(ownerInstanceId, "c1"))).Code)
			requireForwarded(t, metrics, forwardOwnerUnreachable, pushForwardingFailed)
		})
	}
}

// An owner that can't be reached may be back soon, unless its heartbeat has expired, too.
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

			require.Equal(t, variant.expect.status, pushThrough(context.Background(), cluster, string(withInstanceId(ownerInstanceId, "c1"))).Code)

			requireForwarded(t, metrics, variant.expect.forward, variant.expect.push)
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

			require.Equal(t, http.StatusBadGateway, pushThrough(context.Background(), cluster, string(withInstanceId(ownerInstanceId, "c1"))).Code)

			requireForwarded(t, metrics, forwardOwnerUnreachable, pushForwardingFailed)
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
	connId := string(withInstanceId(ownerInstanceId, "c1"))
	_, known := cluster.instances.addr(ownerInstanceId)
	require.False(t, known)

	require.Equal(t, http.StatusNoContent, pushThrough(context.Background(), cluster, connId).Code, "the address is looked up in Valkey")
	requireForwarded(t, metrics, forwardAnswered, pushForwarded)

	store.SetError("down")
	require.Equal(t, http.StatusNoContent, pushThrough(context.Background(), cluster, connId).Code, "the owner is known from now on")
}

func TestConnectionOfAnUnknownInstanceWithoutAHeartbeatIsGone(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, _ := newTestCluster(t)

	require.Equal(t, http.StatusGone, pushThrough(context.Background(), cluster, string(withInstanceId(ownerInstanceId, "c1"))).Code)
	requireForwarded(t, metrics, forwardConnectionGone, pushConnectionGone)
}

func TestPushFailsWhenAnUnknownOwnerCannotBeLookedUp(t *testing.T) {
	metrics := metricstest.Collect(t)
	cluster, store := newTestCluster(t)
	store.SetError("down")

	require.Equal(t, http.StatusInternalServerError, pushThrough(context.Background(), cluster, string(withInstanceId(ownerInstanceId, "c1"))).Code)
	requireForwarded(t, metrics, forwardOwnerLookupFailed, pushForwardingFailed)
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
	pushThrough(appCtx, cluster, string(withInstanceId(ownerInstanceId, "c1")))

	_, known := cluster.instances.addr(ownerInstanceId)
	require.True(t, known)
	requireForwarded(t, metrics, forwardCanceled, pushCanceled)
}
