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
	"wsgw/internal/cluster"
	"wsgw/internal/config"
	"wsgw/internal/contract"
	"wsgw/test/metricstest"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/rs/xid"
	"github.com/stretchr/testify/require"
)

// What the app gets to see of a push that is forwarded to another instance, and how the push is counted. When forwarding
// succeeds or fails is the subject of the cluster support's own tests.
func TestAppLearnsHowForwardingItsPushEnded(t *testing.T) {
	ownerId := xid.New().String()
	ownerAnswers := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-WSGW-INSTANCE", ownerId)
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	somethingElseAnswers := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }

	type expectation struct {
		status     int
		retryAfter string
		outcome    pushOutcome
	}
	for _, variant := range []struct {
		name string
		// atOwnersAddress is what answers there. If it is nil, the owner has no heartbeat.
		atOwnersAddress http.HandlerFunc
		valkeyIsDown    bool
		expect          expectation
	}{
		{
			name:            "the owner answers",
			atOwnersAddress: ownerAnswers,
			expect:          expectation{http.StatusServiceUnavailable, "7", pushForwarded},
		},
		{
			name:   "the owner is gone",
			expect: expectation{http.StatusGone, "", pushConnectionGone},
		},
		{
			name:            "the owner can't be reached",
			atOwnersAddress: somethingElseAnswers,
			expect:          expectation{http.StatusBadGateway, "", pushForwardingFailed},
		},
		{
			name:         "the owner can't be looked up",
			valkeyIsDown: true,
			expect:       expectation{http.StatusInternalServerError, "", pushForwardingFailed},
		},
	} {
		t.Run(variant.name, func(t *testing.T) {
			metrics := metricstest.Collect(t)
			store := miniredis.RunT(t)
			clusterMember := newClusterMember(t, store)
			if variant.atOwnersAddress != nil {
				registerInstance(t, store, ownerId, variant.atOwnersAddress)
			}
			if variant.valkeyIsDown {
				store.SetError("down")
			}

			answer := pushThrough(context.Background(), clusterMember, ownerId)

			require.Equal(t, variant.expect.status, answer.Code)
			require.Equal(t, variant.expect.retryAfter, answer.Header().Get("Retry-After"))
			requirePushCounted(t, metrics, variant.expect.outcome)
		})
	}
}

// It is no failure to forward the push if the app doesn't wait for the answer.
func TestPushIsCountedAsCanceledWhenTheAppGivesUpDuringForwarding(t *testing.T) {
	metrics := metricstest.Collect(t)
	store := miniredis.RunT(t)
	clusterMember := newClusterMember(t, store)
	ownerId := xid.New().String()
	pushArrived := make(chan struct{})
	registerInstance(t, store, ownerId, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // only after this does the server notice that the forwarder hangs up
		close(pushArrived)
		<-r.Context().Done() // never answers
	})

	// The app pushes, and gives up while the owner is still busy with the push.
	appCtx, appGivesUp := context.WithCancel(context.Background())
	defer appGivesUp()
	go func() {
		<-pushArrived
		appGivesUp()
	}()
	pushThrough(appCtx, clusterMember, ownerId)

	requirePushCounted(t, metrics, pushCanceled)
}

// registerInstance makes the instances find another one in Valkey, at whose address there is the handler.
func registerInstance(t *testing.T, store *miniredis.Miniredis, instanceId string, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	require.NoError(t, store.Set("wsgw:heartbeat:"+instanceId, strings.TrimPrefix(server.URL, "http://")))
}

// newClusterMember returns an instance, as a member of the cluster, that knows no others yet.
func newClusterMember(t *testing.T, store *miniredis.Miniredis) *cluster.Member {
	clusterMember := cluster.NewMember(config.Config{
		InstanceAddr:    "me:1",
		ValkeyURL:       "redis://" + store.Addr(),
		MaxIdleAppConns: 1,
		Cluster:         config.DefaultClusterSettings,
	}, time.Second)
	t.Cleanup(func() { clusterMember.Stop(context.Background()) })
	return clusterMember
}

// pushThrough pushes to a connection of the owner through another instance, as the app would. Cancel ctx to simulate that
// the app gives up.
func pushThrough(ctx context.Context, clusterMember *cluster.Member, ownerId string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.POST(fmt.Sprintf("%s/:%s", contract.MessagePath, contract.ConnIdPathParamName), pushHandler(newTestConnections(testSettings), 1024, clusterMember))
	answer := httptest.NewRecorder()
	engine.ServeHTTP(answer, httptest.NewRequestWithContext(ctx, http.MethodPost, contract.MessagePath+"/"+ownerId+"-c1", strings.NewReader("hello")))
	return answer
}

func requirePushCounted(t *testing.T, metrics metricstest.Metrics, outcome pushOutcome) {
	t.Helper()
	require.Equal(t, map[string]int64{string(outcome): 1}, metrics.ByTag(t, "wsgw.push.attempts", "outcome"))
}
