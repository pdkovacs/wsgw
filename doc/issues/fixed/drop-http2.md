# Drop HTTP/2, and use large enough connection pools instead

**Done on 2026-12-21**: all five steps of [the plan](#plan) at the end. Drafted on 2026-12-20 for a new session, from
the measurements made while working on `wsgw-jakarta`, where HTTP/2 is already gone (`ef06c6e`).

## Why

HTTP/2 (h2c) was added because of the many sockets in TIME_WAIT. The measurements show that the cause was a small
connection pool, not HTTP/1.1: see [the small pool in the e2e app](e2e-app-small-connection-pool.md). With a pool of
1024, HTTP/1.1 was at least as fast as HTTP/2 at 128 and 256 users, with 270 sockets in TIME_WAIT instead of 26,494.

Not tested: more than 256 users per app replica, a real network, TLS.

## Decide first: the gateway's `WSGW_HTTP2`

This is not only a test setting. It is documented in the main `README.md`, and it makes the gateway call the backend
over HTTP/2, without falling back to HTTP/1.1. `9b207dc` added that for Node/Fastify backends with `http2: true`.
Without TLS, such a backend understands only HTTP/2, so **dropping the setting would break it**.

- **Nobody runs such a backend:** remove HTTP/2 everywhere, as in `wsgw-jakarta`.
- **Somebody does, or may:** remove it from the e2e app and client only, and keep it in the gateway.

## The connections involved

| From, to | Client | Idle connections kept (HTTP/1.1) |
|---|---|---|
| e2e app to gateway | `NewWsgwHttpClient`, `test/e2e/app/internal/services/messaging.go` | 16, and 100 in total |
| **gateway to backend** | `httpClient`, `internal/http_handlers.go` | **2**, Go's default |
| e2e client to e2e app | `newHTTPClient`, `test/e2e/client/internal/test_run.go` | 16, and 100 in total |

**The gateway's own pool is easy to miss, and it is the production code.** Over HTTP/1.1 it hardly reuses its
connections to the backend: about 2 new ones per user in each run (253 at 128 users, 506 at 256), against 1 in total
over HTTP/2. This matches one call when a user connects and one when they disconnect. Messages from the clients take
the same way, but the load test doesn't send any. Many users connecting or chatting at once could pile up TIME_WAIT
sockets in the gateway, as the pushes did in the app.

The third one was not measured.

## Suggested order

1. **Pools first, while the `HTTP2` switch still exists,** so that both can be compared.
   - Give the gateway's client its own `http.Transport` (clone `http.DefaultTransport`) with a larger
     `MaxIdleConnsPerHost`. Raise `MaxIdleConns` too: it is 100 by default, and limits all hosts together.
   - The same for the e2e app and the e2e client.
   - Make the sizes configurable, for example `WSGW_MAX_IDLE_APP_CONNS` and `E2EAPP_MAX_IDLE_WSGW_CONNS`. Suggested
     default: 1024. Names and default are proposals, not decided.
   - The e2e app needs 4 connections x users / app replicas.
2. **Measure** (see below).
3. **Remove HTTP/2**, according to the decision above.

In the Go code, `MaxIdleConnsPerHost: 0` means 2, but `MaxIdleConns: 0` means no limit.

**Check the idle timeouts as well.** Clients and servers all use 90 s. If the server closes an idle connection just
when the client reuses it, the request can fail. A larger pool has more idle connections, so it makes this more
likely. A shorter `IdleConnTimeout` in the clients, such as 60 s, avoids it. This comes from reading the code; it
never happened in the measurements.

## What to remove

- **Gateway:** `configureAppHTTPClient`, the `h2c` handler in `internal/server.go`, `Http2` in
  `internal/config/config.go`, the row in `README.md`.
- **e2e app:** the HTTP/2 branch of `NewWsgwHttpClient` and its comment, the `h2c` handler in
  `httpadapter/server.go`, the parameter in `api_handlers.go`, `Http2` in the config.
- **e2e client:** the HTTP/2 branch of `newHTTPClient`, the parameters in `test_run.go` and `server.go`, `Http2` in
  the config.
- **Deployment:** `HTTP2` in `taskfile.yaml`, `deploy/k8s/`, `test/e2e/app/taskfile.yaml` and `test/e2e/deploy/k8s/`
  (config maps and environment variables), and in the `.env.h1-*` and `.env.h2-*` files. Those would then need new
  names, and the two `valkey` ones become the same.
- **Dependencies:** `golang.org/x/net` is used directly only for HTTP/2. Run `go mod tidy`.

Keep:

- **`stripWSUpgradeHeaders`:** its comment only mentions HTTP/2, but these headers must not be passed on over
  HTTP/1.1 either. Only the comment needs changing.
- **`test/e2e/doc/DONE.md`:** it records what was measured at the time.

## How to check the result

Averages per run on minikube, with one app replica, Valkey and no errors. The first run of each round is left out.

| | HTTP/2 | HTTP/1.1, pool of 1024 |
|---|---|---|
| **128 users**: pushes/s | 15,878 | 16,285 |
| New connections: app, gateway | 1, 1 | 514, 253 |
| **256 users**: pushes/s | 18,028 | 19,448 |
| New connections: app, gateway | 1, 1 | 1,029, 509 |

After the change, the app's numbers should stay about the same, and the gateway's new connections should drop. 256 is
the least to expect at 256 users, if they all connect at once.

- **Recording script**, outside the repos: `~/claude-conversations/wsgw-jakarta/rounds/round.sh go <label> <users> 4`.
  It starts the runs, and records pushes, new connections and TIME_WAIT sockets. `summary.py` in the same folder
  doesn't print the gateway's new connections: they are the third column of `sockets-gateway.txt`. Compare with the
  folders `*-go-http2-*` and `*-go-http1pool-*`.
- **One app replica**, and the Java version scaled to 0: both run on the same cluster.
- The delivery duration (P99) is comparable between Go versions, but not with Java's.

## State on 2026-12-20

- The Go version is scaled to 0 in the namespace `wsgw-e2e`, with `HTTP2=false`. Its e2e app image was built from the
  throwaway branch `larger-pool` (`fa4b696`), so it has to be rebuilt.
- `larger-pool` only has the two limits in `messaging.go` fixed at 1024. It can go once the setting exists.
- `test/e2e/README.md` has an uncommitted change that doesn't belong to this.
- [The shared message race](../e2e-app-shared-message-race.md) is in the same file, `messaging.go`. Fix it separately.
- What Java needed, and Go didn't in these runs: a longer accept queue (1024). Go uses the system's limit, 4096 here,
  and had no overflows with up to 1,029 new connections per run.

## Plan

Decided on 2026-12-20: nobody runs a backend that needs HTTP/2, so it goes everywhere. Pools, metrics and tuning hints
come first, so that they can be measured while the `HTTP2` switch still exists.

### 1. Pools

- **Gateway** (`internal/http_handlers.go`): `httpClient` gets a clone of `http.DefaultTransport`, with
  `MaxIdleConnsPerHost` and `MaxIdleConns` both set from `WSGW_MAX_IDLE_APP_CONNS`, 1024 by default. Today it keeps 2.
- **e2e app** (`messaging.go`): the same, from `E2EAPP_MAX_IDLE_WSGW_CONNS`, 1024 by default. The comment that says the
  pool matches the worker count is corrected.
- **Idle timeout**: 60 s in both clients, below the servers' 90 s, so that a client doesn't reuse a connection that the
  server is closing.
- **e2e client: its pool stays as it is**, unlike the suggestion above. It builds a new HTTP client for each run, and by
  default sends all its requests at once, so a larger pool would reuse almost nothing.
- **Integration test**: N clients connect, then all disconnect, and the mock backend must see at most N new
  connections. With the old pool of 2 it should fail.

### 2. Metrics for sizing the pools

No metric showed connection reuse so far. One small shared helper in `pkgs/` adds these, as `wsgw.app.*` in the
gateway and `e2e.app.wsgw.*` in the e2e app:

- **`connections.opened`** (counter) and **`connections.open`** (current number), counted where the client dials and
  closes.
- **`peak_in_flight_requests`**: the highest number of simultaneous requests since the last export. This is the number
  to compare with the setting. A plain gauge, exported every 5 s, would miss the bursts: a whole test run takes 3 s.
- **`requests`** (counter), by `reused` and `outcome` (`ok` or `error`). Errors on reused connections point to an idle
  timeout problem.
- A test checks the values against the connections that a test server sees.

`wsgw-jakarta` has nothing to match: the JDK `HttpClient` has no pool limit and no pool metrics.

### 3. Tuning hints in the documentation

A "Tuning" section in the main `README.md`, linked from the settings table, with example queries, and a short version
for the e2e app in `test/e2e/README.md`. For each setting: what to watch, what it means, what to change.

- **`WSGW_MAX_IDLE_APP_CONNS` too small**: the peak in flight is above the setting, and connections keep being opened
  under steady load. Sockets in TIME_WAIT pile up in the pod. Raise it to at least the peak.
- **Too large**: costs nothing until it is needed, because the pool only keeps the connections that a burst opened,
  and closes them after 60 s without use. Lower it only if the backend can't hold that many connections from every
  gateway instance.
- **Not a pool problem**: the peak is below the setting, but connections are still opened. They expired after 60 s
  without use, or the backend closed them.
- **The backend's keep-alive timeout** must be longer than 60 s. The sign is errors on reused connections. The 60 s
  stay fixed, without a setting.
- **The backend's own pool towards the gateway**: the same rules, in the busiest direction. Backend authors watch it on
  their side, as the e2e app does.
- **A fixed limit worth watching**: `wsgw.push.attempts` with `outcome=overload` means that a client's buffer of 1024
  messages is full. There is no setting for it: the client or its network is too slow.

### 4. Measure on minikube

Only once the tests in progress on the cluster are finished, and the cluster is free to use.

- Scale `wsgw-jakarta` to 0, then build and deploy the Go version to `wsgw-e2e` with one app replica. Restore the
  previous scales afterwards.
- `round.sh go` with 128 and 256 users, 4 runs each, plus one round at 256 users with `WSGW_MAX_IDLE_APP_CONNS=2`:
  about 25 minutes in all.
- Expected: pushes/s and the app's new connections stay about the same, and the gateway's new connections drop from
  253 to about 128, and from 509 to about 256.
- The new metrics must agree with the socket counts that the script records, and the round at 2 must show the "too
  small" signs. If not, the hints get corrected.
- If the pools don't help as expected, stop before removing anything.

**Done on 2026-12-21**, from `eaf9e70`. The pools help as expected. Averages of runs 2 to 4, no errors, failed
connections or listen overflows in any of the 12 runs:

| | HTTP/2 | HTTP/1.1, app pool 1024 | Both pools 1024 | Gateway pool 2 |
|---|---|---|---|---|
| **128 users**: pushes/s | 15,878 | 16,285 | 16,642 | |
| New connections: app, gateway | 1, 1 | 514, 253 | 526, 129 | |
| **256 users**: pushes/s | 18,028 | 19,448 | 18,864 | 18,860 |
| New connections: app, gateway | 1, 1 | 1,029, 509 | 1,029, 257 | 1,029, 508 |

- The gateway opens one connection per user and run. Not fewer, because the 120 s between runs exceed the 60 s idle
  timeout.
- The 3 % fewer pushes/s at 256 users are noise: the round at 2 has the same, and the gateway's pool isn't on the push
  path.
- `connections.opened` agrees with the sockets in both pods, within 2. `peak_in_flight_requests` was 128 and 256 in the
  gateway, 512 and 1,024 in the app: 4 × users, as expected.
- The round at 2 shows the "too small" signs: a peak of about 255, about 505 connections opened per run, and
  `connections.open` at 2.
- **Corrected in the hints: `reused` overstates reuse.** At 128 users, run 1 opened 127 connections, but only 51
  requests had `reused=false`; at 2, 507 of 512 requests needed a new connection, and 7 to 26 % were still counted as
  reused. Go marks a connection as reused when it goes into the pool. A request waiting for its own new connection
  takes one that another request has just returned, and the new one goes into the pool without having carried a
  request. The hints now use `connections.opened` / `requests` for the share of new connections. The other tests
  in `httppool_test.go` don't see this, because their server holds the requests until all have arrived, so
  `TestAConnectionDialedButNotNeededCountsAsReusedOnItsFirstRequest` recreates it.
- **Also added to the hints: TIME_WAIT is a sign only compared with the connections opened.** The clients now close
  idle connections at 60 s, before the servers at 90 s, so the sockets in TIME_WAIT moved to the client side: in the
  app from about 270 to about 1,035 at 256 users, in the gateway as many as it opened.
- Recorded in `~/claude-conversations/wsgw-jakarta/rounds/1221-1107-go-pool-128`, `1221-1115-go-pool-256` and
  `1221-1124-go-pool2-256`. The metrics come from Prometheus, filtered by the pod: the series of a replaced pod stays in
  a `sum` for 5 minutes.

### 5. Remove HTTP/2

- **Go code**: the `http2.Transport` branches, both `h2c` handlers, the `Http2` config fields and the parameters that
  carry them. Then `go mod tidy`.
- **Deployment**: `HTTP2` in the four taskfiles and three manifests. `wsgw-config` and `wsgw-e2e-client-config` hold
  nothing else, so they go too.
- **Env files**: renamed to `.env.valkey-app3`, `.env.dyndb-app3` and `.env.postgres-app3`; the duplicate valkey one is
  deleted.
- **Docs**: the `WSGW_HTTP2` row goes, the comment on `stripWSUpgradeHeaders` is reworded (the function stays), and
  this file and [the small pool](e2e-app-small-connection-pool.md) are marked done. `DONE.md` stays as it is.
- **Check**: build, vet, `task test-all`, a search for leftover `http2` and `h2c`, and one more round at 256 users.

**Done on 2026-12-21.** Build, vet and `task test-all` pass. The search finds two mentions, both on purpose: the new
comment on `stripWSUpgradeHeaders`, and a TODO about HTTP/2 towards AWS in the e2e app's DynamoDB client.
`golang.org/x/net` stays in `go.mod` as an indirect dependency: gin imports it. The old config maps stay in the
cluster's `wsgw-e2e` namespace, unused.

The round at 256 users (`1221-1426-go-no-http2-256`) matches the one with both pools at 1024 (runs 2 to 4, no errors,
failed connections or listen overflows):

| | Both pools 1024 | HTTP/2 removed |
|---|---|---|
| Pushes/s | 18,864 | 18,871 |
| New connections: app, gateway | 1,029, 257 | 1,027, 256 |

**Deploy with `NAMESPACE=wsgw-e2e` on the command line**, as in `task e2e:k8s-impl:app NAMESPACE=wsgw-e2e`. Without
it, Task 3.55 picks either taskfile's default at random, `default` from `deploy/k8s` or `wsgw-e2e` from
`test/e2e/deploy/k8s`, for any of the three deploy tasks: 10 to 30 % of dry runs went to `default`, already before
this change.

### Not part of this

- An `https://` backend can still negotiate HTTP/2, with fallback to HTTP/1.1. That is Go's default, and already
  happens today.
- The README describes a rate limit of 1 message per 100 ms, which the code doesn't apply: the limiter is created, but
  its only call is commented out (`internal/ws.go`). It stays out of the tuning hints, for a separate issue.
- `wsgw-node-ref` had its own `E2EAPP_HTTP2` switch. It was removed there too on 2026-12-21, in a separate commit
  of that repo (`beef210`), and its env files are now `.env.dyndb` and `.env.dyndb-app3`.
