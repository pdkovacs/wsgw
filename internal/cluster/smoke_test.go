package cluster

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/valkey-io/valkey-go"
)

// Sanity-check that miniredis answers the commands cluster.go relies on.
// If this fails the whole cluster integration suite is dead in the water.
func TestMiniredisAcceptsClusterCommands(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	defer mr.Close()

	c, err := valkey.NewClient(valkey.ClientOption{
		InitAddress:       []string{mr.Addr()},
		DisableCache:      true,
		ForceSingleClient: true,
	})
	if err != nil {
		t.Fatalf("valkey client: %v", err)
	}
	defer c.Close()

	ctx := context.Background()

	// Plain SET/GET.
	if err := c.Do(ctx, c.B().Set().Key("k").Value("v").Build()).Error(); err != nil {
		t.Fatalf("SET: %v", err)
	}
	if v, err := c.Do(ctx, c.B().Get().Key("k").Build()).ToString(); err != nil || v != "v" {
		t.Fatalf("GET: %q, %v", v, err)
	}

	// SET with a TTL and SADD like exchangeHeartbeats.
	cmds := valkey.Commands{
		c.B().Set().Key("heartbeat:instance1").Value("1.2.3.4:8080").PxMilliseconds(15000).Build(),
		c.B().Sadd().Key("instances").Member("instance1").Build(),
	}
	for i, resp := range c.DoMulti(ctx, cmds...) {
		if err := resp.Error(); err != nil {
			t.Fatalf("DoMulti cmd %d: %v", i, err)
		}
	}

	// SMEMBERS and MGET like exchangeHeartbeats. A missing heartbeat is null.
	if members, err := c.Do(ctx, c.B().Smembers().Key("instances").Build()).AsStrSlice(); err != nil || len(members) != 1 {
		t.Fatalf("SMEMBERS: %v, %v", members, err)
	}
	if values, err := c.Do(ctx, c.B().Mget().Key("heartbeat:instance1", "heartbeat:instance2").Build()).ToArray(); err != nil || len(values) != 2 || !values[1].IsNil() {
		t.Fatalf("MGET: %v, %v", values, err)
	}

	// SREM like exchangeHeartbeats and removeHeartbeat.
	if err := c.Do(ctx, c.B().Srem().Key("instances").Member("instance1").Build()).Error(); err != nil {
		t.Fatalf("SREM: %v", err)
	}
}
