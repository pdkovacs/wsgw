# Tell the owner of a connection from its id

**Decided on 2026-12-31**, not implemented yet: see [Decided](#decided). This is step 1 of [#28](https://github.com/pdkovacs/wsgw/issues/28): any
instance can forward a push without looking up the connection in Valkey. It works behind any load balancer. Step 2, a load
balancer that routes by the id, is out of scope, but must remain possible: see [Step 2 is optional](#step-2-is-optional).

## What happens now

An instance that gets a push for another one's connection reads `wsgw:owner:{connId}` from Valkey, and forwards the push to
the address it finds there (`ClusterSupport.forward` in `internal/cluster.go`). So there is a record per connection, and
most of `cluster.go` keeps those records right: registering, deregistering, the sweeper, and the reconciler.

- While Valkey is down, every push that has to be forwarded gets `500`, although both instances and the connection are fine.
- A missing record looks like a connection that has ended. The app then gets `410`, which is final, for a live connection:
  after Valkey lost its data (#14), or after an outage longer than the heartbeat TTL (#19).

## Proposal

1. The connection id contains the **run id** of the instance that has the connection.
2. Valkey has one record per **instance**, and none per connection: run id → address, with a TTL. It is the heartbeat.
3. Each instance keeps a copy of those records in memory, and forwards by it.

The owner alone decides whether a connection exists. The others only have to know whether the owner does.

### The connection id

```
{runId}-{connection}      e.g. d5a0c2hq7f0c73e8k1mg-d5a0c7pq7f0c73e8k1n0
```

- Both parts are xids, 41 characters in all. The run id is what `ownerId` has after the slash today: new at each start.
- Cluster mode only. `connectHandler` puts the run id before the id that `createConnectionId` returns. A single instance
  keeps its ids as they are.
- For the apps, the id remains opaque, so that it can change again.
- The run id is checked to be an xid before it becomes part of a Valkey key. An id without a valid one belongs to no
  connection.

**The address isn't in the id**, unlike in my recommendation on the issue. Step 1 has no use for it: an address from an id
can't be trusted before it has been compared with the known instances, and those are found by the run id alone. Without it,
a forged id can't direct a request anywhere, and no internal address gets out. Envoy would need it for step 2, which can add
it then.

### In Valkey

```
wsgw:instance:{runId}   STRING host:port (TTL)   the heartbeat, and the address for the peers
wsgw:instances          SET    runId             which instances to read
```

The set is there because listing the instances with `SCAN` would go through all keys of a Valkey that may be shared.

Every `WSGW_HEARTBEAT_INTERVAL` (5 s), each instance

1. renews its own record, and adds itself to the set;
2. reads the set, then the records of its members;
3. updates its copy, and removes members without a record from the set. If one of them is alive after all, it is back at its
   next heartbeat.

The first round happens before the instance accepts connections, and it doesn't start if that fails, as now. On a graceful
stop, it removes its record and its member when its connections have ended.

### The copy in memory

- **Valkey can't be read:** the copy stays as it is.
- **An instance has no record any more:** it stays in the copy until its record has been missing in every successful read for
  a heartbeat TTL. After an outage of Valkey, all records have expired, and this gives the others time to renew theirs.

### Forwarding

`pushHandler` and `disconnectHandler` look in their own registry first, as now. Otherwise, by the id's run id:

| Run id | What is known | Answer |
|---|---|---|
| none, or not valid | | `410` |
| this instance's own | the connection has ended | `410` |
| in the copy | the owner answers | the owner's answer |
| | another run answers at that address | `410` |
| | no connection to it, and no record in Valkey | `410`, and it is removed from the copy |
| | no connection to it, and it has a record, or Valkey can't be asked | `502` |
| | connected, but no answer in time, or one that isn't wsgw's | `502` |
| not in the copy | it has a record | added to the copy, then as above |
| | no record | `410` |
| | Valkey can't be asked | `500` |

`POST /disconnect/{id}` answers `204` where this says `410`, as now.

- **Not in the copy** is normal for an instance that has just started: the app can push to its first connections before the
  others' next round. That is why Valkey is asked before the `410`.
- **Which run has answered:** each instance adds its run id to its answers to `/message` and `/disconnect`, in a header
  (`X-WSGW-INSTANCE`). It tells a restart at the same address, and an address that something else has got since.
- **No circles:** if an instance gets a push for a run that is recorded at its own address, that run is a previous one of its
  own: `410`. The current code has the same rule.

### What goes away

- `registerConnection` and `deregisterConnection`, with two round trips to Valkey per connection, and up to 2 s of waiting in
  each connect while Valkey hangs
- the sweeper and its turns, the reconciler, `myConns`
- the old heartbeat, `wsgw:heartbeat:{ownerId}`: the record per instance takes its place
- `WSGW_SWEEP_INTERVAL`, `WSGW_RECONCILE_INTERVAL`
- the metrics `wsgw_cluster_reaped_*`, `_sweep_duration`, `_reconcile*`, `_registration_failures`, and the outcome `stale`
  of `wsgw_cluster_forwards_total`; their panels in the Grafana dashboard

New metrics: `wsgw_cluster_instances` (how many are in the copy), and `wsgw_cluster_refreshes_total` by `outcome`. In
`wsgw_cluster_forwards_total`, `lookup_failed` then means that the owner wasn't in the copy, and Valkey couldn't be asked.

## What changes for the app

| Situation | Now | Then |
|---|---|---|
| Valkey is down, both instances are up | `500` | delivered |
| Valkey has lost its data (#14) | `410` for live connections, for up to 10 s | delivered |
| Valkey is back after a long outage (#19) | `410` for live connections, for up to 10 s | delivered |
| An instance has crashed | `502` for up to 25 s, then `410` | `502` for up to 15 s, then `410` |
| Restart at the same address | `410` as soon as the new run answers | the same |
| An instance has stopped gracefully | `410` | the same, but the first push may wait up to 2 s to connect |

"Delivered" assumes that the instance has the owner in its copy, i.e. that both were running when Valkey was last available.

The times are for the default settings. The contract stays: `410` is final, `502` isn't.

## What remains

A live connection can still get `410`:

- **An instance alone is cut off from Valkey** for longer than two heartbeat TTLs, so that the others drop it. They could
  ask it before that, as #19 suggests. Left out until it proves necessary: today, one TTL and a sweep are enough.
- **Valkey has just come back without the owner's record, and the called instance doesn't have the owner in its copy.** Only
  possible until the owner's next heartbeat, at most 5 s.
- **The owner can't be reached, just when its record is missing although it is alive**, because Valkey has lost its data, or
  has just come back. The called instance then takes the owner for dead, even if it has it in its copy. This takes two
  failures at once, and is only possible until the owner's next heartbeat, too.

Also, `WSGW_INSTANCE_ADDR` has to be the instance's own address, not that of a service in front of several. That is
so today, but a mistake would now give `410`s.

## Step 2 is optional

A load balancer that sends a push to the owner at once only saves the hop between the instances. wsgw needs no second mode for
it: the owner finds the connection in its own registry, and any other instance forwards the push as above. So a load balancer
that can't route by the id, or is set up wrongly, costs a hop, but no messages.

One that does route by the id has to

- **send a push to any other instance if it doesn't know the owner**, instead of answering `503` itself. Otherwise, the app
  wouldn't get the `410` for the connections of a dead instance;
- **send requests only to known instances**, whatever address an id contains.

Envoy's stateful session filter does both in its non-strict mode, according to its documentation: not tried yet. It would
need the owner's address in the id. A setting could add it, off by default, so that only those who use such routing have
internal addresses in their ids.

## Upgrading

Old and new instances can't work together: an old one answers `410` to a push for a new one's connection, because it finds no
owner record. All instances have to be stopped before the new version starts. `deploy/k8s/wsgw-deployment.yaml` already says
so (`strategy: Recreate`), and the connections of a stopped instance are lost in any case. The old records have no TTL, and
have to be deleted once (`wsgw:owner:*`, `wsgw:connections:*`).

The alternative is a version in between that writes and reads both. I don't think it's worth it at this stage.

## Tests

- **Unit** (`cluster_test.go`): each row of the forwarding table; the copy during an outage, and after it; making and reading
  ids, forged ones included.
- **Failure suite:**
  - forwarding goes on while Valkey is suspended. This reverses `TestForwardingFailsWhileTheOwnerCannotBeLookedUp`;
  - no `410` after `FlushAll`, nor after an outage longer than the TTL, with pushes going on all the time;
  - a killed instance: `502`, then `410`; back at the same address: `410`;
  - an instance that starts and gets a connection is reachable through the others at once.
- The tests of the sweeper and the reconciler go away with them.

## Steps

Each can be a pull request. The first two change nothing for the app.

1. The run id in the connection id.
2. The records per instance, and the copy in memory, next to the current records.
3. Forwarding by the copy, with the failure tests.
4. Remove the records per connection, the sweeper, the reconciler, the old heartbeat, their settings and metrics. README,
   dashboard. Then call the records per instance what they are, heartbeats, in the code and in Valkey:
   `wsgw:heartbeat:{runId}` instead of `wsgw:instance:{runId}`.

   `ownerId` and `myId` go away with the old records. Then, in a commit of its own, the run id becomes the **instance id**,
   in the code and in this note (`runId` → `instanceId`, `myRunId` → `myInstanceId` etc.). An instance is one start of the
   gateway: after a restart, it is a new instance, even at the same address. The name has to be freed first, since it is
   used for telemetry now: `config.GetInstanceId()` → `GetOtlpServiceInstanceId()`, and `instanceId` in the logs →
   `serviceInstanceId`. `Config.OtlpServiceInstanceId` is never read, and goes away.
5. Move the cluster support to a package of its own: [#43](https://github.com/pdkovacs/wsgw/issues/43).

## Decided

1. **The address stays out of the id until step 2?** Yes.
2. **No mixed versions while upgrading?** Yes: all instances are stopped before the new version starts.
3. **Now, or after #17?** Now, for the availability and the simpler code. #17 then tests what is going to stay. Without numbers
   from before, though, we won't know what the lookup cost.
