package wsgw

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/valkey-io/valkey-go"
)

// The instances of the cluster: their records in Valkey, and each instance's copy of them in memory.
// See doc/design/notes/owner-in-connection-id.md.

const (
	keyInstance  = keyPrefix + "instance:"
	keyInstances = keyPrefix + "instances"
)

// knownInstances is an instance's copy of the records of all instances, its own included.
type knownInstances struct {
	mux sync.Mutex
	// byRunId has the instances by the ids of their runs.
	byRunId map[string]knownInstance
	// forgetAfter is how long an instance's record has to be missing before the instance is removed.
	forgetAfter time.Duration
}

type knownInstance struct {
	// addr is where the peers reach the instance: host:port.
	addr string
	// missingSince is when the instance's record was first found missing. It is zero if the last read found the record.
	missingSince time.Time
}

func newKnownInstances(forgetAfter time.Duration) *knownInstances {
	return &knownInstances{byRunId: map[string]knownInstance{}, forgetAfter: forgetAfter}
}

// update takes over the records (run id → address) that have been read from Valkey at the time now. An instance without
// a record stays until its record has been missing for forgetAfter: if Valkey lost the records, or they expired while it
// was unavailable, this gives the instances time to renew them.
func (k *knownInstances) update(records map[string]string, now time.Time) {
	k.mux.Lock()
	defer k.mux.Unlock()
	for runId, instance := range k.byRunId {
		if _, ok := records[runId]; ok {
			continue
		}
		if instance.missingSince.IsZero() {
			instance.missingSince = now
			k.byRunId[runId] = instance
		} else if now.Sub(instance.missingSince) >= k.forgetAfter {
			delete(k.byRunId, runId)
		}
	}
	for runId, addr := range records {
		k.byRunId[runId] = knownInstance{addr: addr}
	}
}

// readFailed keeps the copy as it is. How long a record has been missing is counted from the next read on: while Valkey
// is unavailable, no instance can renew its record.
func (k *knownInstances) readFailed() {
	k.mux.Lock()
	defer k.mux.Unlock()
	for runId, instance := range k.byRunId {
		instance.missingSince = time.Time{}
		k.byRunId[runId] = instance
	}
}

// addr returns the instance's address, and whether the instance is known.
func (k *knownInstances) addr(runId string) (string, bool) {
	k.mux.Lock()
	defer k.mux.Unlock()
	instance, ok := k.byRunId[runId]
	return instance.addr, ok
}

func (k *knownInstances) add(runId string, addr string) {
	k.mux.Lock()
	defer k.mux.Unlock()
	k.byRunId[runId] = knownInstance{addr: addr}
}

func (k *knownInstances) remove(runId string) {
	k.mux.Lock()
	defer k.mux.Unlock()
	delete(k.byRunId, runId)
}

// addrs returns the addresses of the instances by their run ids.
func (k *knownInstances) addrs() map[string]string {
	k.mux.Lock()
	defer k.mux.Unlock()
	addrs := make(map[string]string, len(k.byRunId))
	for runId, instance := range k.byRunId {
		addrs[runId] = instance.addr
	}
	return addrs
}

// addrOf returns the address of the instance. It only asks Valkey if the instance isn't known: that is normal for one that
// has just started, since the app can push to its first connections before the next refresh. The error is errOwnerNotFound
// if there is no such instance, and another one if Valkey couldn't be asked.
func (c *ClusterSupport) addrOf(ctx context.Context, runId string) (string, error) {
	if addr, ok := c.instances.addr(runId); ok {
		return addr, nil
	}
	addr, err := c.readRecord(ctx, runId)
	if valkey.IsValkeyNil(err) {
		return "", errOwnerNotFound
	}
	if err != nil {
		return "", fmt.Errorf("read the record of instance %s: %w", runId, err)
	}
	c.instances.add(runId, addr)
	return addr, nil
}

// forgetIfGone is for an instance that can't be reached. It returns true if the instance has no record any more, either:
// it is gone, and isn't known from then on. If Valkey can't be asked, the instance may still be there.
func (c *ClusterSupport) forgetIfGone(ctx context.Context, runId string) bool {
	_, err := c.readRecord(ctx, runId)
	switch {
	case err == nil:
		return false
	case valkey.IsValkeyNil(err):
		c.instances.remove(runId)
		return true
	default:
		if ctx.Err() == nil { // otherwise, it is the app that has given up
			zerolog.Ctx(ctx).Warn().Err(err).Str("runId", runId).Msg("can't tell whether the unreachable instance is gone")
		}
		return false
	}
}

// readRecord returns the address in the instance's record. The error is Valkey's null if there is no record.
func (c *ClusterSupport) readRecord(ctx context.Context, runId string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, valkeyTimeout)
	defer cancel()
	return c.client.Do(ctx, c.client.B().Get().Key(keyInstance+runId).Build()).ToString()
}

func (c *ClusterSupport) refreshLoop(ctx context.Context) {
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

// refreshInstances renews the record of this instance, and updates the copy of all instances' records. If it fails, the
// copy stays as it is.
func (c *ClusterSupport) refreshInstances(ctx context.Context) error {
	records, err := c.exchangeRecords(ctx)
	if ctx.Err() != nil {
		return ctx.Err() // a round cut short by Stop says nothing about Valkey
	}
	if err != nil {
		c.instances.readFailed()
	} else {
		c.instances.update(records, time.Now())
	}
	c.metrics.instancesRefreshed(ctx, len(c.instances.addrs()), err)
	return err
}

// exchangeRecords renews the record of this instance, and returns the records of all instances: run id → address.
func (c *ClusterSupport) exchangeRecords(ctx context.Context) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, valkeyTimeout)
	defer cancel()

	// The record first, so that no peer finds this instance in the set without its record, and removes it.
	for _, resp := range c.client.DoMulti(ctx,
		c.client.B().Set().Key(keyInstance+c.myRunId).Value(addrOfOwner(c.myId)).PxMilliseconds(c.settings.HeartbeatTTL.Milliseconds()).Build(),
		c.client.B().Sadd().Key(keyInstances).Member(c.myRunId).Build(),
	) {
		if err := resp.Error(); err != nil {
			return nil, fmt.Errorf("renew the instance's record: %w", err)
		}
	}

	runIds, err := c.client.Do(ctx, c.client.B().Smembers().Key(keyInstances).Build()).AsStrSlice()
	if err != nil {
		return nil, fmt.Errorf("list the instances: %w", err)
	}
	if len(runIds) == 0 {
		return nil, nil // Valkey has just lost its data
	}
	keys := make([]string, len(runIds))
	for i, runId := range runIds {
		keys[i] = keyInstance + runId
	}
	values, err := c.client.Do(ctx, c.client.B().Mget().Key(keys...).Build()).ToArray()
	if err != nil {
		return nil, fmt.Errorf("read the instances' records: %w", err)
	}

	records := make(map[string]string, len(runIds))
	var withoutRecord []string
	for i, value := range values {
		if value.IsNil() {
			withoutRecord = append(withoutRecord, runIds[i])
			continue
		}
		addr, err := value.ToString()
		if err != nil {
			return nil, fmt.Errorf("read the record of instance %s: %w", runIds[i], err)
		}
		records[runIds[i]] = addr
	}

	if len(withoutRecord) > 0 {
		// One of them may be alive after all, and renew its record between our reading it and this command. It is then
		// missing from the set until it renews its record again. That does no harm: the instances that know it keep it for
		// longer than that.
		if err := c.client.Do(ctx, c.client.B().Srem().Key(keyInstances).Member(withoutRecord...).Build()).Error(); err != nil {
			// The records have been read all the same, and the next round tries again.
			logger := zerolog.Ctx(ctx).With().Str("unit", "cluster.instances").Logger()
			logger.Warn().Err(err).Msg("removing the instances without a record failed")
		}
	}
	return records, nil
}

// removeRecord removes the record of this instance, and its member of the set. It is best-effort: if it fails, the record
// expires, and a peer removes the member. To be called when refreshLoop has ended, which would write them again.
func (c *ClusterSupport) removeRecord(ctx context.Context) {
	c.client.DoMulti(ctx,
		c.client.B().Del().Key(keyInstance+c.myRunId).Build(),
		c.client.B().Srem().Key(keyInstances).Member(c.myRunId).Build(),
	)
}
