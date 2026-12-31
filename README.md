# wsgw — WebSocket gateway

Stateful WebSocket connections don't compose well with stateless backends — they pin clients to specific instances and turn horizontal scaling into a routing problem. **wsgw** lifts that one concern out of the application: it owns the WebSocket connections so the backend can stay stateless, and it speaks plain HTTP to the backend in both directions.

It's a small, focused service for low- to medium-workload deployments that want to scale the application horizontally without taking on the operational weight of a heavyweight gateway.

## How it works

```
Client                  wsgw                              Backend
  |                      |                                   |
  |--- GET /connect ---->|--- GET /ws/connect/{id} -------->|
  |                      |<------------ 2xx -----------------|
  |<-- 101 + header id --|                                   |
  |                      |                                   |
  |---- WS frame ------->|--- POST /ws/message/{id} ------->|
  |                      |<------------ 2xx -----------------|
  |                      |                                   |
  |                      |<-- POST /message/{id} ------------|
  |<--- WS frame --------|------------- 204 ----------------->|
  |                      |                                   |
  |--- WS close -------->|--- POST /ws/disconnected/{id} -->|
```

1. Client opens a WebSocket: `GET /connect`.
2. wsgw generates a connection ID and forwards the request as a regular HTTP `GET` to the backend's `/ws/connect/{id}` for authentication.
3. Backend returns a `2xx` → wsgw upgrades the HTTP connection to a WebSocket and (optionally) returns the assigned connection ID in a response header.
4. **Client → backend:** wsgw forwards each WS frame to the backend as `POST /ws/message/{id}`.
5. **Backend → client:** backend `POST`s to wsgw's `/message/{id}`; wsgw forwards the body over the WebSocket.
6. The client closes the WS, or the backend asks wsgw to with `POST /disconnect/{id}` → wsgw notifies the backend via `POST /ws/disconnected/{id}` (best-effort).

## Quick start

```bash
task build           # build ./cmd/wsgw
task test-all        # run the unit tests and the integration suites
task watch           # rebuild + restart on file changes (needs fswatch)
```

To run a single instance against a local backend listening on `:45678`:

```bash
export WSGW_SERVER_PORT=45679
export WSGW_APP_BASE_URL=http://localhost:45678
export WSGW_ACK_NEW_CONN_WITH_CONN_ID=true
./cmd/wsgw
```

A working backend implementation suitable for poking at locally lives in [`test/mockapp/`](test/mockapp/) (Go) and the [`pdkovacs/wsgw-node-ref`](https://github.com/pdkovacs/wsgw-node-ref) companion repository (Node.js).

## Endpoint reference

### Provided to clients and backends

| Method | Path | Purpose |
|---|---|---|
| `GET`  | `/connect` | Client opens a WebSocket. Returns `101` on success, `401` if the backend rejects auth, `502` if the backend can't be reached or answers anything else, `504` if it doesn't answer within `WSGW_CONNECT_WAIT_TIMEOUT`, `503` with `Retry-After` while wsgw refuses new connections (see [Backpressure on connects](#backpressure-on-connects)) or is [stopping](#stopping-the-gateway), `500` on internal errors. The `X-WSGW-CONNECTION-ID` response header carries the connect-ack (see below) when `WSGW_ACK_NEW_CONN_WITH_CONN_ID=true`. |
| `POST` | `/message/{connectionId}` | Backend sends a message to a specific client. Body is opaque (delivered to the WebSocket as-is). Returns `204` once the message is written to the client's WebSocket. Otherwise: `410` if the connection doesn't exist, or doesn't any more, or didn't finish establishing within `WSGW_REGISTRATION_WAIT_TIMEOUT`; `413` if the body is larger than `WSGW_MAX_PUSH_BYTES`; `429` if the connection's send path didn't free up within `WSGW_SEND_LOCK_TIMEOUT`; `503` with `Retry-After` while wsgw sheds the pushes to a connection that had too many `429`s; `502` if the write to the client failed, and the connection is then closed; `400`/`500` on input/internal errors. See [Backpressure on pushes](#backpressure-on-pushes). |
| `POST` | `/disconnect/{connectionId}` | Backend closes a client's connection. The WebSocket is closed normally, and the backend then gets `POST /ws/disconnected/{id}` as when the client closes it. Returns `204`, also when the connection doesn't exist. |
| `GET`  | `/app-info` | Build/version info. |

### Expected from the backend

The backend must serve three endpoints under whatever base URL is configured via `WSGW_APP_BASE_URL`:

| Method | Path | Purpose |
|---|---|---|
| `GET`  | `/ws/connect/{connectionId}` | Authenticate a new connection. Return any `2xx` to accept, `401` to reject. Anything else makes wsgw answer the client with `502`. The original client headers (including `Authorization`) are passed through. |
| `POST` | `/ws/message/{connectionId}` | Receive a frame the client sent. Return any `2xx` to acknowledge. Anything else is logged and counted, and the frame is lost: the client isn't told. If there is no answer within `WSGW_RELAY_RESPONSE_TIMEOUT`, wsgw sends the frame again, so the backend must tolerate duplicates. See [Backpressure on client frames](#backpressure-on-client-frames). |
| `POST` | `/ws/disconnected/{connectionId}` | Notification that a client disconnected. It comes after the frames that the client sent before. Best-effort: it is sent again after a timeout, as a frame is, so it can arrive twice, or not at all, e.g. because wsgw crashed: see [Lost connections](#lost-connections). A status other than `2xx` is logged and counted, but not acted on. |

### Headers and protocol notes

- **Connection ID** — a path parameter on every wsgw↔backend leg (`/ws/connect/{id}`, `/ws/message/{id}`, `/ws/disconnected/{id}`), just as on the backend→wsgw leg (`/message/{id}`). It is never carried in a header on these legs.
- **`Authorization`** — passed through from the client's `GET /connect` to the backend's `GET /ws/connect/{id}` unchanged. wsgw does no auth itself.
- **`X-WSGW-CONNECTION-ID`** — set by wsgw only on the `GET /connect` response to the client (the 101 handshake), when `WSGW_ACK_NEW_CONN_WITH_CONN_ID=true`. Carries the gateway-assigned connection ID for clients that need it for out-of-band correlation. Note that browsers cannot read headers on the 101 handshake response; this is intended for native/non-browser clients.
- **A push for a connection that is still being established** — the backend learns of a connection at `GET /ws/connect/{id}`, before the client has its WebSocket. A push it sends in between waits for the WebSocket, for at most `WSGW_REGISTRATION_WAIT_TIMEOUT`, and is then delivered. If that time runs out, the push gets `410`, and the connection is closed with `1013` (try again later) as soon as its WebSocket is accepted.

## Configuration

All configuration is via environment variables, prefixed `WSGW_`.

| Variable | Default | Description |
|---|---|---|
| `WSGW_SERVER_HOST` | `""` (all interfaces) | Bind address. |
| `WSGW_SERVER_PORT` | — | Listening port. **Required.** |
| `WSGW_APP_BASE_URL` | — | Base URL of the backend (e.g. `http://app:8080`). **Required.** |
| `WSGW_MAX_IDLE_APP_CONNS` | `1024` | Idle HTTP/1.1 connections to the backend kept for reuse, per wsgw instance. See [Tuning](#tuning). |
| `WSGW_MAX_PUSH_BYTES` | `262144` (256 KiB) | Largest body accepted on `POST /message/{id}`. A larger one is refused with `413`. |
| `WSGW_SHUTDOWN_TIMEOUT` | `PT20S` | How long the connections have to end after the signal to stop. See [Stopping the gateway](#stopping-the-gateway). |
| `WSGW_CONNECT_WAIT_TIMEOUT` | `PT10S` | How long the backend has to answer `GET /ws/connect/{id}`, before the client gets `504`. Keep it below 90 seconds, wsgw's limit for answering any HTTP request: after that, the client can't get the `504`. |
| `WSGW_MAX_IN_FLIGHT_CONNECTS` | `10000` | Connects awaiting the backend's answer at once. Above it, a connect gets `503`. |
| `WSGW_DEFAULT_ADMISSION_HOLD_DOWN` | `PT10S` | The `Retry-After` of that `503` when there is no recent connect latency to estimate it from. |
| `WSGW_CONNECT_FAILURE_COUNT_WINDOW` | `PT30S` | Failed connection establishments are counted in consecutive windows of this length. |
| `WSGW_CONNECT_FAILURE_PREEMPT_THRESHOLD` | `30` | More failed establishments than this in one window make wsgw refuse new connections with `503`... |
| `WSGW_CONNECT_PREEMPT_HOLD_DOWN` | `PT30S` | ...for this long. |
| `WSGW_REGISTRATION_WAIT_TIMEOUT` | `PT10S` | How long a push waits for its connection to finish establishing. |
| `WSGW_SEND_LOCK_TIMEOUT` | `PT10S` | How long a push waits for the connection's send path to free up, before it gets `429`. |
| `WSGW_SEND_LOCK_TIMEOUT_COUNT_WINDOW` | `PT30S` | Send-lock timeouts are counted per connection, in consecutive windows of this length. |
| `WSGW_SEND_LOCK_TIMEOUTS_PREEMPT_THRESHOLD` | `3` | More send-lock timeouts than this in one window make wsgw shed the pushes to the connection with `503`... |
| `WSGW_SEND_LOCK_TIMEOUT_PREEMPT_HOLD_DOWN` | `PT30S` | ...for this long. `Retry-After` is the time left, jittered down to as little as half of it. |
| `WSGW_APPWARD_DISPATCHER_QUEUE_SIZE` | `1024` | Frames from one client that can wait to be relayed to the backend. When they are as many, wsgw stops reading from the client. |
| `WSGW_RELAY_ENQUEUE_TIMEOUT` | `PT40S` | How long the next frame waits for space then, before it is dropped. |
| `WSGW_RELAY_RESPONSE_TIMEOUT` | `PT10S` | How long the backend has to answer `POST /ws/message/{id}` or `POST /ws/disconnected/{id}`, before wsgw tries again. |
| `WSGW_MAX_RELAY_RETRIES` | `2` | How many times such a call is retried after a timeout, before it is given up. Can be `0`. |
| `WSGW_RELAY_RETRY_INTERVAL` | `PT0.5S` | The wait before each retry. |
| `WSGW_RELAY_RETRY_BUDGET` | `0.1` | The share of these calls that may be retries, from `0` to `1`, over all connections of a wsgw instance. |
| `WSGW_RELAY_RETRY_BUDGET_WINDOW` | `PT30S` | The share is counted in consecutive windows of this length. The first retry in each is always allowed. |
| `WSGW_ACK_NEW_CONN_WITH_CONN_ID` | `false` | Return the connection ID as the `X-WSGW-CONNECTION-ID` header on the `GET /connect` response. |
| `WSGW_LOAD_BALANCER_ADDRESS` | `""` | Allowed `Origin` for the WS handshake. *Slated for removal.* |
| `WSGW_VALKEY_URL` | `""` | Valkey for [running several instances](#running-several-instances), e.g. `redis://valkey:6379`. Empty: wsgw runs as a single instance. |
| `WSGW_INSTANCE_ADDR` | `WSGW_INSTANCE_IPADDRESS`:`WSGW_SERVER_PORT` | `host:port` where the other instances reach this one. Either this or `WSGW_INSTANCE_IPADDRESS` is required with `WSGW_VALKEY_URL`. |
| `WSGW_INSTANCE_PROTOCOL` | `http` | The protocol the instances use between them. |
| `WSGW_HEARTBEAT_INTERVAL` | `PT5S` | How often an instance renews its heartbeat in Valkey. |
| `WSGW_HEARTBEAT_TTL` | `PT15S` | How long after its last heartbeat an instance is taken for dead. Must be longer than `WSGW_HEARTBEAT_INTERVAL`: make it several times as long, so that a missed heartbeat doesn't matter. |
| `WSGW_SWEEP_INTERVAL` | `PT10S` | How often the instances look for dead ones. They take turns: one of them does it per interval. |
| `WSGW_RECONCILE_INTERVAL` | `PT10S` | How often an instance checks its records in Valkey. |
| `WSGW_OTLP_ENDPOINT` | `""` | OTLP/HTTP exporter endpoint for traces & metrics. Empty disables OTel export. |
| `WSGW_OTLP_SERVICE_NAMESPACE` | `""` | OTel `service.namespace` resource attribute. |
| `WSGW_OTLP_SERVICE_NAME` | `wsgw` | OTel `service.name` resource attribute. |
| `WSGW_OTLP_SERVICE_INSTANCE_ID` | hostname | OTel `service.instance.id` resource attribute. |
| `WSGW_OTLP_TRACE_SAMPLE_ALL` | `false` | Sample every trace (otherwise the SDK default). |

## Tuning

The metrics below are named as Prometheus shows them when they arrive over OTLP: dots become underscores, and counters get `_total`. wsgw exports them every 5 seconds.

### `WSGW_MAX_IDLE_APP_CONNS`

wsgw calls the backend over HTTP/1.1: when a client connects, when it disconnects, and for each frame a client sends. A connection carries one call at a time. After the call, it waits in a pool for the next one, for at most 60 seconds. The pool keeps up to `WSGW_MAX_IDLE_APP_CONNS` idle connections, and closes the others.

Each closed connection leaves a socket in TIME_WAIT on wsgw's side for a minute, and the next call needs a new connection. When many clients connect at once, after a restart for example, a pool that is too small turns most calls into new connections. Linux has 28,232 local ports for connections to one backend address by default, so about 470 new connections per second, sustained for a minute, use them all up.

The metrics:

- `wsgw_app_peak_in_flight_requests`: the most calls in progress at once since the previous export. This is how many connections the pool needs.
- `wsgw_app_connections_opened_total` and `wsgw_app_connections_open`: connections opened, and open now (in use or idle).
- `wsgw_app_requests_total`: calls, by `reused` (`true` if the call took its connection from the pool) and `outcome` (`ok` or `error`). A connection in the pool hasn't necessarily carried a call before: when a call waiting for a new connection gets one that another call has just returned, Go puts the new one in the pool. So `reused="false"` counts fewer calls than there are new connections. To know how many calls needed a new connection, use `wsgw_app_connections_opened_total`.

What they tell:

- **The pool is too small** if the peak exceeds the setting, and connections keep being opened while the load is steady. `wsgw_app_connections_open` then stays at about the setting, far below the peak. Raise the setting to at least the highest peak:

  ```
  max_over_time(wsgw_app_peak_in_flight_requests[1d])
  sum(rate(wsgw_app_connections_opened_total[5m])) / sum(rate(wsgw_app_requests_total[5m]))
  ```

  The second query is the share of calls that needed a new connection. To see the sockets in TIME_WAIT: `kubectl exec deploy/wsgw -- cat /proc/net/sockstat`, the number after `tw` on the `TCP:` line. Compare it with the connections opened in the last minute, not with zero: each connection that the pool closes after 60 seconds without use also leaves one, so after a burst there are about as many as the burst opened, even with a pool that is large enough.
- **Connections are opened, but the peak is below the setting**: then the pool isn't the cause. Either the connections had no call for 60 seconds, which is normal when the load comes in bursts, or the backend closed them. Backends close connections after their own idle timeout (5 seconds by default in Node's `http` server), or after a number of requests (100 by default in Tomcat's `maxKeepAliveRequests`).
- **Calls fail on reused connections** (`wsgw_app_requests_total{reused="true", outcome="error"}`): the backend probably closed the connection just when wsgw reused it. Make the backend's idle timeout longer than wsgw's 60 seconds.
- **A larger setting costs nothing until it is needed.** The pool only keeps connections that a burst opened, and closes them after 60 seconds without use. Lower the setting only if the backend can't hold that many connections from every wsgw instance at once.

### The backend's pool towards wsgw

The pushes (`POST /message/{connectionId}`) are usually the busiest direction, and the same holds for the backend's HTTP client. It needs at least as many idle connections to wsgw as it sends pushes at once, and an idle timeout shorter than wsgw's 90 seconds. wsgw can't see that pool. The backend has to watch it, as the [e2e test app](test/e2e/README.md#connection-pool-to-wsgw) does with the same metrics.

### Backpressure on connects

wsgw asks the backend about each new connection (`GET /ws/connect/{id}`), and refuses new connections while the backend can't keep up. The settings and metrics have the names of the [Java version](https://github.com/pdkovacs/wsgw-jakarta), whose `docs/backpressure.md` specifies them.

- A backend that doesn't answer within `WSGW_CONNECT_WAIT_TIMEOUT` makes the client get `504`.
- Those timeouts, and the connections given up on while being established (`wsgw_registration_timeouts_total`, see [pushes](#backpressure-on-pushes)), are failed establishments. More than `WSGW_CONNECT_FAILURE_PREEMPT_THRESHOLD` of them within `WSGW_CONNECT_FAILURE_COUNT_WINDOW` make wsgw refuse every new connection with `503` for `WSGW_CONNECT_PREEMPT_HOLD_DOWN`, without asking the backend. `Retry-After` is the time left, jittered down to as little as half of it, so that the clients don't all come back at once.
- More than `WSGW_MAX_IN_FLIGHT_CONNECTS` connects awaiting the backend at once make wsgw refuse the next ones with `503`. `Retry-After` is how long the backend takes to answer a connect now (the 0.9 quantile of the last two minutes), jittered the same way, or `WSGW_DEFAULT_ADMISSION_HOLD_DOWN` when there were no connects lately.
- A backend that can't be reached at all (refused, reset, unknown host) gives `502` at once. That isn't counted as a failed establishment.

To watch:

- `wsgw_connect_latency_seconds`: how long the backend takes to answer a connect, timeouts included.
- `wsgw_connect_inflight`: connects awaiting the backend.
- `wsgw_connect_timeouts_total`, by `phase`: `connect` when the HTTP connection to the backend wasn't even established (a network problem, or a backend that is down), `response` when the backend was reached but was too slow.

### Backpressure on pushes

wsgw writes a push to the client's WebSocket while the backend waits for the answer, one push at a time per connection. A client that doesn't keep up, or its network, makes the pushes to it wait. The settings and metrics have the names of the [Java version](https://github.com/pdkovacs/wsgw-jakarta), whose `docs/backpressure.md` specifies them.

- A push that waits more than `WSGW_SEND_LOCK_TIMEOUT` for the pushes ahead of it gets `429`. The backend can send it again later.
- More than `WSGW_SEND_LOCK_TIMEOUTS_PREEMPT_THRESHOLD` of those within `WSGW_SEND_LOCK_TIMEOUT_COUNT_WINDOW` make wsgw refuse the pushes to that connection with `503` and `Retry-After`, at once, for `WSGW_SEND_LOCK_TIMEOUT_PREEMPT_HOLD_DOWN`. This gives the client time to catch up, and costs only the pushes addressed to it.
- A write that takes more than 20 seconds fails: the push gets `502`, and the connection is closed.

Durations are ISO-8601, as Java reads them (`PT10S`, `PT0.5S`), or in Go's format (`10s`, `500ms`).

To watch:

- `wsgw_push_duration_seconds`: how long wsgw takes to answer a push, by `status`.
- `wsgw_send_lock_wait_seconds`: how long pushes wait for the ones ahead of them. It grows before the `429`s start.
- `wsgw_send_lock_timeouts_total`: the `429`s.
- `wsgw_push_attempts_total`, by `outcome`: `delivered`, `gone`, `send_lock_timeout`, `shed` (the `503`s), `write_error`, and `canceled` when the backend stopped waiting. With [several instances](#running-several-instances), also `forwarded` when the instance with the connection answered, whatever its answer was, and `forward_failed` when it couldn't be determined or reached.
- `wsgw_registration_waits_total`: connections a push had to wait for. A benign race. `wsgw_registration_timeouts_total`: connections given up on, because they took too long to establish.

### Backpressure on client frames

wsgw relays the frames of a client to the backend one at a time and in order (`POST /ws/message/{id}`). Those that the client sends in the meantime wait in a queue, one per connection. The settings and metrics have the names of the [Java version](https://github.com/pdkovacs/wsgw-jakarta), whose `docs/backpressure.md` specifies them.

- When `WSGW_APPWARD_DISPATCHER_QUEUE_SIZE` frames are waiting, wsgw stops reading from the client, so that TCP holds the client back. If there is still no space after `WSGW_RELAY_ENQUEUE_TIMEOUT`, the frame that wsgw read last is dropped, and reading goes on. The connection is never closed for this.
- A frame that the backend doesn't answer within `WSGW_RELAY_RESPONSE_TIMEOUT` is sent again, up to `WSGW_MAX_RELAY_RETRIES` times, and then dropped. The backend may have processed it all the same.
- When most calls time out, retries only add to the load. Once they reach `WSGW_RELAY_RETRY_BUDGET` of the calls, frames are dropped without a retry.
- A frame that the backend refuses (not `2xx`), or that doesn't reach it (refused, reset, unknown host), is dropped without a retry.
- One slow frame can hold up the ones behind it for `(retries + 1) × response timeout + retries × interval`: 31 seconds by default. Keep `WSGW_RELAY_ENQUEUE_TIMEOUT` longer than that, or one slow frame on a busy connection makes others drop.

The client doesn't hear of any of this, so watch the metrics:

- `wsgw_relay_buffer_connections`, by `fill`: connections whose queue is `empty`, `low` (up to half full), `high` or `full`. A growing share of `high` and `full` is the early warning.
- `wsgw_relay_enqueue_wait_seconds` and `wsgw_relay_enqueue_drops_total`: how long frames waited for space in a full queue, and those dropped.
- `wsgw_relay_latency_seconds`, by `phase` as for connects: how long the backend takes to accept a frame, timeouts included.
- `wsgw_relay_attempts_total` and `wsgw_relay_retries_total`: all calls, and the retries among them.
- `wsgw_relay_retry_exhaustions_total` and `wsgw_relay_retry_budget_drops_total`: frames dropped because their retries ran out, or because the budget was spent.
- `wsgw_relay_failures_total`, by `reason`: `4xx`, `5xx` and `other` answers, and `unreachable`.

These count the disconnect notifications, too.

## Observability

wsgw is instrumented with OpenTelemetry traces and metrics, exported via OTLP/HTTP (set `WSGW_OTLP_ENDPOINT`). Notable metrics include active connections, deliveries, read/write errors, per-connection backpressure, and the connection pool to the backend (see [Tuning](#tuning)). Traces cover the connect, push, and disconnect paths.

Logs are structured JSON via zerolog, on stdout. One goroutine writes them in the background, so that requests don't wait for each other at stdout. At a normal shutdown, wsgw writes out all lines; a crash can lose the last ones (up to 8192). If stdout isn't read fast enough and that many lines are waiting, logging waits, too, and no line is dropped. With `LOG_IN_BACKGROUND=off` (the default is `on`), each line is written directly instead: a crash loses none, but under load at debug level, wsgw is noticeably slower.

A LogQL example for the [`test/e2e/`](test/e2e/) harness:

```
{filename="/mnt/workspace/logs/e2e-app"} | json | line_format `{{.time}} [{{.method}}] {{.message}} {{.req_url}}`
```

## Deployment

Reference Kubernetes manifests live in [`deploy/k8s/`](deploy/k8s/). The `image` and `k8s` tasks in [`taskfile.yaml`](taskfile.yaml) build the container image and apply the manifests against a local cluster (minikube friendly). `CLUSTER_MODE=on GATEWAY_INSTANCES=3` deploys [several instances](#running-several-instances), with Envoy in front of them for the backend's pushes.

### Stopping the gateway

On SIGTERM (or SIGINT, SIGHUP, SIGQUIT), wsgw takes no new connections, and closes all WebSockets with `1001` (going away): **clients should connect again**. It then waits until the pushes in progress are answered, the frames received from the clients are relayed, and the backend has got `POST /ws/disconnected/{id}` for each connection. After `WSGW_SHUTDOWN_TIMEOUT`, it gives up what is left. A second signal ends it at once.

- **The notifications can still get lost**, if the backend is too slow for the time limit: with the default settings, relaying one frame can take 31 seconds.
- **A client that has stopped reading** may not get the `1001`. If a message is still being written to it, wsgw waits 5 seconds, and then drops the connection. The push gets `502`.
- **Kubernetes** kills the process 30 seconds after the signal by default. wsgw needs up to about 6 seconds on top of `WSGW_SHUTDOWN_TIMEOUT`, mostly to send the last metrics and traces. If you raise the setting, raise `terminationGracePeriodSeconds`, too.

### Lost connections

`POST /ws/disconnected/{id}` tells the backend that a connection has ended, but the backend can't rely on it alone. **When a wsgw instance crashes, nobody sends the notifications for its connections**, whether other instances are running or not. The backend learns about them from the answers to its pushes:

- **`410` is final:** the backend should forget the connection. Sending the push again can't help. The client gets a new connection id when it connects again.
- **`502` isn't:** the message wasn't confirmed, and may or may not have arrived. The backend should keep the connection, and may push again. If the connection is really gone, a later push gets `410`.
- **If the backend couldn't connect to wsgw at all**, the message hasn't been delivered: pushing again can't make it arrive twice.

A backend that has to know about lost connections without pushing to them, e.g. to show who is online, needs a mechanism of its own, such as an expiry that the client's messages renew.

### Running several instances

With `WSGW_VALKEY_URL` set, several wsgw instances can serve one backend, and the backend can call any of them:

- Each instance records in Valkey which connections it has. An instance that gets a `POST /message/{id}` or `POST /disconnect/{id}` for another one's connection forwards it there, and passes on the answer.
- `502` can then also mean that the instance with the connection couldn't be reached. `500` can mean that Valkey couldn't.
- Each instance renews a heartbeat in Valkey. When one dies, another notices within about 25 seconds (`WSGW_HEARTBEAT_TTL` + `WSGW_SWEEP_INTERVAL`), and removes the records of its connections. Until then, a call for one of them gets `502`, and from then on `410`. The backend isn't notified: see [Lost connections](#lost-connections).
- Each instance checks its records in Valkey every 10 seconds (`WSGW_RECONCILE_INTERVAL`), and corrects them if necessary. If Valkey loses its data, a call through another instance can get `410` for a live connection until then.
- A load balancer in front of the instances should try another one if it can't connect to the one it picked: an instance that has just stopped or died can still be on its list. It shouldn't do so after other errors, since the message may have arrived. `deploy/k8s/wsgw-envoy.yaml` shows this for Envoy.
- Settings and limits apply per instance.

To watch:

- `wsgw_cluster_reaped_owners_total` and `wsgw_cluster_reaped_connections_total`: dead instances whose records have been removed, and the connections they had.
- `wsgw_cluster_sweep_duration_seconds`, by `outcome` (`ok` or `error`): how long a sweep takes, i.e. looking for dead instances and removing their records. The instances take turns: one of them sweeps per `WSGW_SWEEP_INTERVAL`, and gives up a sweep that takes longer than 90% of that. The sum of `wsgw_cluster_sweep_duration_seconds_count` over all instances must therefore keep growing, but that of a single instance needn't. While Valkey is unavailable, each instance counts an `error` per interval.
- `wsgw_cluster_forwards_total`, by `path` (`/message` or `/disconnect`) and `outcome`: calls for connections that the called instance doesn't have.
  - `answered`: the instance with the connection answered, whatever its answer was.
  - `gone`: no instance has the connection.
  - `stale`: the same, but the called instance was still registered as the one that has it. The record is removed.
  - `lookup_failed`: Valkey couldn't be asked.
  - `unreachable`: the instance with the connection couldn't be reached, or didn't answer in time.
  - `canceled`: the backend stopped waiting.
  - `error`: the call to the other instance couldn't be created.
- `wsgw_cluster_registration_failures_total`, by `operation` (`register` or `deregister`): connections whose record in Valkey couldn't be written or removed at once.
- `wsgw_cluster_reconciled_connections_total`, by `correction`: records that the regular check found wrong, and corrected. `registered` when a connection's record was missing or incomplete, `removed` when the connection had already ended. They make up for the failures above. Many `registered` ones without such failures mean that Valkey lost data, or that another instance took this one for dead.
- `wsgw_cluster_reconcile_duration_seconds`, by `outcome` (`ok` or `error`): how long that check takes. It is given up after `WSGW_RECONCILE_INTERVAL`.
- `wsgw_peer_*`: the connection pool to the other instances, with the same metrics as the [pool to the backend](#wsgw_max_idle_app_conns).
- `valkey_command_duration_seconds` and `valkey_command_errors_total`, and `valkey_dial_*`: the Valkey client.

## Reference implementations

Two working backends demonstrate the contract end-to-end:

- [`test/mockapp/`](test/mockapp/) — Go, used by the integration suite. Useful as a precise spec.
- [`pdkovacs/wsgw-node-ref`](https://github.com/pdkovacs/wsgw-node-ref) — Node.js companion repo. More accessible if you're not coming from Go.

## Non-goals

- **Authentication.** Delegated entirely to the backend's `/ws/connect`.
- **TLS termination.** Expected to be handled by a load balancer or sidecar.
- **Message persistence or delivery guarantees.** Frames not delivered to the WebSocket (closed connection, overloaded buffer) surface as HTTP errors to the backend; retry/durability is the backend's concern.

## Status

Early-stage. The wire contract is stable enough for the integration and e2e suites; expect breaking changes elsewhere. Built with Go 1.25. Released under the MIT License — see [LICENSE](LICENSE).
