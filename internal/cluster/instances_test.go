package cluster

import (
	"context"
	"testing"
	"time"
	"wsgw/internal/config"
	"wsgw/test/metricstest"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/stretchr/testify/require"
)

const testForgetAfter = 15 * time.Second

func TestInstanceIsForgottenOnceItsHeartbeatHasBeenMissingForLongEnough(t *testing.T) {
	start := time.Now()
	known := newKnownInstances(testForgetAfter)
	known.update(map[string]string{"instance1": "a:1", "instance2": "b:1"}, start)

	onlyInstance1 := map[string]string{"instance1": "a:1"}
	firstMissing := start.Add(time.Hour) // what counts is when the heartbeat was found missing, not when it was last there
	known.update(onlyInstance1, firstMissing)
	known.update(onlyInstance1, firstMissing.Add(testForgetAfter-1))
	require.Equal(t, map[string]string{"instance1": "a:1", "instance2": "b:1"}, known.addrs())

	known.update(onlyInstance1, firstMissing.Add(testForgetAfter))
	require.Equal(t, onlyInstance1, known.addrs())
}

// Only the time since the heartbeat was last there counts, not an earlier time when it was missing.
func TestMissingTimeIsCountedAnewOnceTheHeartbeatHasBeenBack(t *testing.T) {
	start := time.Now()
	known := newKnownInstances(testForgetAfter)
	all := map[string]string{"instance1": "a:1"}
	known.update(all, start)

	known.update(nil, start)
	known.update(all, start.Add(testForgetAfter-1))
	require.Equal(t, all, known.addrs())

	known.update(nil, start.Add(testForgetAfter))
	require.Equal(t, all, known.addrs(), "it has only just gone missing again")
}

// During an outage of Valkey, the heartbeats expire, and nobody can renew them. The time of the outage doesn't count.
func TestInstancesAreNotForgottenRightAfterAnOutage(t *testing.T) {
	start := time.Now()
	known := newKnownInstances(testForgetAfter)
	all := map[string]string{"instance1": "a:1"}
	known.update(all, start)
	known.update(nil, start) // missing already before the outage
	known.readFailed()
	require.Equal(t, all, known.addrs())

	afterOutage := start.Add(time.Hour)
	known.update(nil, afterOutage)
	require.Equal(t, all, known.addrs())

	known.update(nil, afterOutage.Add(testForgetAfter))
	require.Empty(t, known.addrs())
}

func TestInstancesGetToKnowEachOther(t *testing.T) {
	ctx := context.Background()
	metrics := metricstest.Collect(t)
	store := miniredis.RunT(t)
	first := newTestInstance(t, store, "a:1")
	second := newTestInstance(t, store, "b:1")

	require.NoError(t, first.refreshInstances(ctx))
	require.Equal(t, map[string]string{first.myInstanceId: "a:1"}, first.instances.addrs())
	require.Equal(t, config.DefaultClusterSettings.HeartbeatTTL, store.TTL(keyHeartbeat+first.myInstanceId))

	require.NoError(t, second.refreshInstances(ctx))
	require.NoError(t, first.refreshInstances(ctx))

	both := map[string]string{first.myInstanceId: "a:1", second.myInstanceId: "b:1"}
	require.Equal(t, both, first.instances.addrs())
	require.Equal(t, both, second.instances.addrs())
	require.Equal(t, int64(2), metrics.Count(t, "wsgw.cluster.instances"))
	require.Equal(t, map[string]int64{"ok": 3}, metrics.ByTag(t, "wsgw.cluster.refreshes", "outcome"))
}

// An instance that is back at the same address is another one. The peers know both, until the heartbeat of the previous
// one has been missing for long enough.
func TestRestartedInstanceIsAnotherOne(t *testing.T) {
	ctx := context.Background()
	store := miniredis.RunT(t)
	previous := newTestInstance(t, store, "a:1")
	require.NoError(t, previous.refreshInstances(ctx))
	restarted := newTestInstance(t, store, "a:1")

	require.NoError(t, restarted.refreshInstances(ctx))

	require.Equal(t, map[string]string{previous.myInstanceId: "a:1", restarted.myInstanceId: "a:1"}, restarted.instances.addrs())
}

func TestInstanceWithoutAHeartbeatIsRemovedFromTheSetUntilItIsBack(t *testing.T) {
	ctx := context.Background()
	store := miniredis.RunT(t)
	silent := newTestInstance(t, store, "a:1")
	other := newTestInstance(t, store, "b:1")
	require.NoError(t, silent.refreshInstances(ctx))
	store.FastForward(config.DefaultClusterSettings.HeartbeatTTL)

	require.NoError(t, other.refreshInstances(ctx))
	requireMembers(t, store, other.myInstanceId)

	require.NoError(t, silent.refreshInstances(ctx))
	requireMembers(t, store, silent.myInstanceId, other.myInstanceId)
}

func requireMembers(t *testing.T, store *miniredis.Miniredis, instanceIds ...string) {
	t.Helper()
	members, err := store.SMembers(keyInstances)
	require.NoError(t, err)
	require.ElementsMatch(t, instanceIds, members)
}

// Whichever command fails, the refresh reports it, and the copy stays as it is.
func TestRefreshFailsIfAnyCommandFails(t *testing.T) {
	for _, failing := range []string{"SET", "SADD", "SMEMBERS", "MGET"} {
		t.Run(failing, func(t *testing.T) {
			ctx := context.Background()
			metrics := metricstest.Collect(t)
			cluster, store := newTestCluster(t)
			require.NoError(t, cluster.refreshInstances(ctx))
			store.Server().SetPreHook(func(peer *server.Peer, cmd string, _ ...string) bool {
				if cmd == failing {
					peer.WriteError("temporary failure")
					return true
				}
				return false
			})

			require.Error(t, cluster.refreshInstances(ctx))

			require.Equal(t, map[string]string{cluster.myInstanceId: "me:1"}, cluster.instances.addrs())
			require.Equal(t, int64(1), metrics.Count(t, "wsgw.cluster.instances"))
			require.Equal(t, map[string]int64{"ok": 1, "error": 1}, metrics.ByTag(t, "wsgw.cluster.refreshes", "outcome"))
		})
	}
}

// The instance is in the cluster from before it accepts connections until its connections have ended.
func TestInstanceHasAHeartbeatFromStartToStop(t *testing.T) {
	ctx := context.Background()
	store := miniredis.RunT(t)
	peer := newTestInstance(t, store, "b:1")
	require.NoError(t, peer.refreshInstances(ctx))
	cluster := newTestInstance(t, store, "a:1")

	require.NoError(t, cluster.Start(ctx))
	require.Equal(t, map[string]string{cluster.myInstanceId: "a:1", peer.myInstanceId: "b:1"}, cluster.instances.addrs())
	requireMembers(t, store, cluster.myInstanceId, peer.myInstanceId)

	cluster.Stop(ctx)
	require.False(t, store.Exists(keyHeartbeat+cluster.myInstanceId))
	requireMembers(t, store, peer.myInstanceId)
}

func TestInstanceDoesNotStartWithoutItsHeartbeat(t *testing.T) {
	cluster, store := newTestCluster(t)
	store.Server().SetPreHook(func(peer *server.Peer, cmd string, _ ...string) bool {
		if cmd == "SADD" {
			peer.WriteError("temporary failure")
			return true
		}
		return false
	})

	require.Error(t, cluster.Start(context.Background()))
}
