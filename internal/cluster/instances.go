package cluster

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/valkey-io/valkey-go"
)

// The instances of the cluster: their heartbeats in Valkey, and each instance's copy of them in memory.
// See doc/design/notes/owner-in-connection-id.md.

const (
	keyHeartbeat = keyPrefix + "heartbeat:"
	keyInstances = keyPrefix + "instances"
)

// knownInstances is an instance's copy of the heartbeats of all instances, its own included.
type knownInstances struct {
	mux sync.Mutex
	// byId has the instances by their ids.
	byId map[string]knownInstance
	// forgetAfter is how long an instance's heartbeat has to be missing before the instance is removed.
	forgetAfter time.Duration
}

type knownInstance struct {
	// addr is where the peers reach the instance: host:port.
	addr string
	// missingSince is when the instance's heartbeat was first found missing. It is zero if the last read found the
	// heartbeat.
	missingSince time.Time
}

func newKnownInstances(forgetAfter time.Duration) *knownInstances {
	return &knownInstances{byId: map[string]knownInstance{}, forgetAfter: forgetAfter}
}

// update takes over the heartbeats (instance id → address) that have been read from Valkey at the time now. An instance
// without a heartbeat stays until its heartbeat has been missing for forgetAfter: if Valkey lost the heartbeats, or
// they expired while it was unavailable, this gives the instances time to renew them.
func (k *knownInstances) update(heartbeats map[string]string, now time.Time) {
	k.mux.Lock()
	defer k.mux.Unlock()
	for instanceId, instance := range k.byId {
		if _, ok := heartbeats[instanceId]; ok {
			continue
		}
		if instance.missingSince.IsZero() {
			instance.missingSince = now
			k.byId[instanceId] = instance
		} else if now.Sub(instance.missingSince) >= k.forgetAfter {
			delete(k.byId, instanceId)
		}
	}
	for instanceId, addr := range heartbeats {
		k.byId[instanceId] = knownInstance{addr: addr}
	}
}

// readFailed keeps the copy as it is. How long a heartbeat has been missing is counted from the next read on: while
// Valkey is unavailable, no instance can renew its heartbeat.
func (k *knownInstances) readFailed() {
	k.mux.Lock()
	defer k.mux.Unlock()
	for instanceId, instance := range k.byId {
		instance.missingSince = time.Time{}
		k.byId[instanceId] = instance
	}
}

// addr returns the instance's address, and whether the instance is known.
func (k *knownInstances) addr(instanceId string) (string, bool) {
	k.mux.Lock()
	defer k.mux.Unlock()
	instance, ok := k.byId[instanceId]
	return instance.addr, ok
}

func (k *knownInstances) add(instanceId string, addr string) {
	k.mux.Lock()
	defer k.mux.Unlock()
	k.byId[instanceId] = knownInstance{addr: addr}
}

func (k *knownInstances) remove(instanceId string) {
	k.mux.Lock()
	defer k.mux.Unlock()
	delete(k.byId, instanceId)
}

// addrs returns the addresses of the instances by their ids.
func (k *knownInstances) addrs() map[string]string {
	k.mux.Lock()
	defer k.mux.Unlock()
	addrs := make(map[string]string, len(k.byId))
	for instanceId, instance := range k.byId {
		addrs[instanceId] = instance.addr
	}
	return addrs
}

// KnownInstances returns the addresses of the instances that this one knows, its own included, by their ids.
func (c *Member) KnownInstances() map[string]string {
	return c.instances.addrs()
}

// addrOf returns the address of the instance. It only asks Valkey if the instance isn't known: that is normal for one that
// has just started, since the app can push to its first connections before the next refresh. The error is ErrOwnerNotFound
// if there is no such instance, and another one if Valkey couldn't be asked.
func (c *Member) addrOf(ctx context.Context, instanceId string) (string, error) {
	if addr, ok := c.instances.addr(instanceId); ok {
		return addr, nil
	}
	addr, err := c.readHeartbeat(ctx, instanceId)
	if valkey.IsValkeyNil(err) {
		return "", ErrOwnerNotFound
	}
	if err != nil {
		return "", fmt.Errorf("read the heartbeat of instance %s: %w", instanceId, err)
	}
	c.instances.add(instanceId, addr)
	return addr, nil
}

// forgetIfGone is for an instance that can't be reached. It returns true if the instance has no heartbeat any more,
// either: it is gone, and isn't known from then on. If Valkey can't be asked, the instance may still be there.
func (c *Member) forgetIfGone(ctx context.Context, instanceId string) bool {
	_, err := c.readHeartbeat(ctx, instanceId)
	switch {
	case err == nil:
		return false
	case valkey.IsValkeyNil(err):
		c.instances.remove(instanceId)
		return true
	default:
		if ctx.Err() == nil { // otherwise, it is the app that has given up
			zerolog.Ctx(ctx).Warn().Err(err).Str("instanceId", instanceId).Msg("can't tell whether the unreachable instance is gone")
		}
		return false
	}
}

// readHeartbeat returns the address in the instance's heartbeat. The error is Valkey's null if there is no heartbeat.
func (c *Member) readHeartbeat(ctx context.Context, instanceId string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, valkeyTimeout)
	defer cancel()
	return c.client.Do(ctx, c.client.B().Get().Key(keyHeartbeat+instanceId).Build()).ToString()
}

func (c *Member) refreshLoop(ctx context.Context) {
	logger := zerolog.Ctx(ctx).With().Str("unit", "cluster.instances").Logger()

	t := time.NewTicker(c.settings.HeartbeatInterval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := c.refreshInstances(ctx); err != nil && ctx.Err() == nil {
				logger.Warn().Err(err).Msg("refreshing the instances failed")
			}
		}
	}
}

// refreshInstances renews the heartbeat of this instance, and updates the copy of all instances' heartbeats. If it
// fails, the copy stays as it is.
func (c *Member) refreshInstances(ctx context.Context) error {
	heartbeats, err := c.exchangeHeartbeats(ctx)
	if ctx.Err() != nil {
		return ctx.Err() // a round cut short by Stop says nothing about Valkey
	}
	if err != nil {
		c.instances.readFailed()
	} else {
		c.instances.update(heartbeats, time.Now())
	}
	c.metrics.instancesRefreshed(ctx, len(c.instances.addrs()), err)
	return err
}

// exchangeHeartbeats renews the heartbeat of this instance, and returns the heartbeats of all instances: instance id →
// address.
func (c *Member) exchangeHeartbeats(ctx context.Context) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, valkeyTimeout)
	defer cancel()

	// The heartbeat first, so that no peer finds this instance in the set without its heartbeat, and removes it.
	for _, resp := range c.client.DoMulti(ctx,
		c.client.B().Set().Key(keyHeartbeat+c.myInstanceId).Value(c.myAddr).PxMilliseconds(c.settings.HeartbeatTTL.Milliseconds()).Build(),
		c.client.B().Sadd().Key(keyInstances).Member(c.myInstanceId).Build(),
	) {
		if err := resp.Error(); err != nil {
			return nil, fmt.Errorf("renew the instance's heartbeat: %w", err)
		}
	}

	instanceIds, err := c.client.Do(ctx, c.client.B().Smembers().Key(keyInstances).Build()).AsStrSlice()
	if err != nil {
		return nil, fmt.Errorf("list the instances: %w", err)
	}
	if len(instanceIds) == 0 {
		return nil, nil // Valkey has just lost its data
	}
	keys := make([]string, len(instanceIds))
	for i, instanceId := range instanceIds {
		keys[i] = keyHeartbeat + instanceId
	}
	values, err := c.client.Do(ctx, c.client.B().Mget().Key(keys...).Build()).ToArray()
	if err != nil {
		return nil, fmt.Errorf("read the instances' heartbeats: %w", err)
	}

	heartbeats := make(map[string]string, len(instanceIds))
	var withoutHeartbeat []string
	for i, value := range values {
		if value.IsNil() {
			withoutHeartbeat = append(withoutHeartbeat, instanceIds[i])
			continue
		}
		addr, err := value.ToString()
		if err != nil {
			return nil, fmt.Errorf("read the heartbeat of instance %s: %w", instanceIds[i], err)
		}
		heartbeats[instanceIds[i]] = addr
	}

	if len(withoutHeartbeat) > 0 {
		// One of them may be alive after all, and renew its heartbeat between our reading it and this command. It is
		// then missing from the set until it renews its heartbeat again. That does no harm: the instances that know it
		// keep it for longer than that.
		if err := c.client.Do(ctx, c.client.B().Srem().Key(keyInstances).Member(withoutHeartbeat...).Build()).Error(); err != nil {
			// The heartbeats have been read all the same, and the next round tries again.
			logger := zerolog.Ctx(ctx).With().Str("unit", "cluster.instances").Logger()
			logger.Warn().Err(err).Msg("removing the instances without a heartbeat failed")
		}
	}
	return heartbeats, nil
}

// removeHeartbeat removes the heartbeat of this instance, and its member of the set. It is best-effort: if it fails,
// the heartbeat expires, and a peer removes the member. To be called when refreshLoop has ended, which would write them
// again.
func (c *Member) removeHeartbeat(ctx context.Context) {
	c.client.DoMulti(ctx,
		c.client.B().Del().Key(keyHeartbeat+c.myInstanceId).Build(),
		c.client.B().Srem().Key(keyInstances).Member(c.myInstanceId).Build(),
	)
}
