# Port the backpressure handling from wsgw-jakarta

**Done on 2026-12-22**: all four stages (see [Progress](#progress)), with the decisions taken on 2026-12-21 (see
[Decisions](#decisions)). Drafted on 2026-12-20 for a new session, from a comparison of the two gateways made while
working on `wsgw-jakarta`. What is left over, the [cross test](#afterwards-the-cross-test) included, is listed in
[the index](../README.md).

## Why

- **The Java version is ahead now.** It handles congestion on every hop, and its behaviour is specified in
  `wsgw-jakarta/docs/backpressure.md`. Sections 1-4 of that document are the contract, and say little about Java.
  Section 5 is the Java implementation, with a table that maps each part of the contract to its code (5.6). The Java
  tests describe the behaviour to reproduce.
- **A cross test needs the same contract:** the Go gateway with the Java e2e test, and the Java gateway with the Go one.
  Today every connection would fail, in both directions (see "Decide first").
- **It makes the performance comparison fair.** The Java gateway does more for each push than the Go one: a send lock
  with a time limit, a circuit breaker, meters. In the e2e test it is faster all the same, but the two should do the same
  work before they are compared.

## Where Go stands

For load, Go has one thing: each connection's queue of pushes (`fromApp` in `internal/ws.go`). When the queue is full, a
push gets a 503, without `Retry-After`, which the contract requires for every 503.

(Found in stage 1: it got a 500, in fact. `push` returned `OverloadError` by value, and `pushHandler` looked for a
pointer with `errors.As`, so the 503 branch was never taken.)

The other differences that matter here:

| | Go | Java |
|---|---|---|
| App's answer to accept a connection | 200 | 204 |
| Gateway's answer to a successful push | 204, once the push is queued | 200 (no status is set, so Tomcat's default goes out), once it is written to the socket |
| Push to an unknown connection | 404 at once | waits for the connection to be registered, then 410 |
| Client can't keep up | 503 | 429 (send lock), or 503 with `Retry-After` (breaker) |
| Push too large | no limit | 413 |
| App closes a connection | no endpoint | `POST /disconnect/{id}` |
| App refuses a client frame | the app's answer is sent back to the client over the WebSocket | counted as a failure, nothing goes back |

## Decisions

Taken on 2026-12-21:

1. **Any 2xx**, in both gateways. Done in Go for all three requests to the app (connect, relayed frame, disconnect
   notification), in stage 1. Done in Java too (`f8b35c4` there).
2. **204**, and change the Java gateway: done in Java too (`aa08f57` there).
3. **The Java way**: a push is written to the socket during the request, under a send lock with a time limit. See
   stage 2.
4. and 5. Settled. As for 5, both issues are fixed in wsgw-jakarta (`2d8f94d`, `7a03cc3`), so there is nothing to
   inherit. As for 4, how it maps onto Go is in stage 2.

The original questions:

1. **The connect answer: 200 or 204?** Each gateway accepts only its own, and each e2e app sends what its own gateway
   wants. A comment next to Java's check of the 204 claims parity with Go (`ConnectionRequest`). Recommendation: accept
   any 2xx in both gateways, as proposed for relayed frames in `wsgw-jakarta/docs/issues/relay-warns-about-204.md`.
2. **The push answer: 204 or 200?** The Go app accepts nothing but 204 (`test/e2e/app/internal/services/messaging.go`), so
   with the Java gateway every push would count as failed. Recommendation: 204, and change the Java gateway. Its 200
   is not documented in its README, but its tests expect it (`MessageIT`).
3. **When a push counts as done.** Go answers once the push is queued, and a goroutine writes it later. Java answers
   once it is written to the socket, under a send lock with a time limit. The PUSH part of the contract (429 when the
   send lock times out, a breaker per connection) assumes Java's way. Either Go switches to writing during the request,
   or the contract is mapped onto the queue (a full queue, or one that drains too slowly). This decides most of stage 2.
4. **The registration gate.** Section 2.2 explains it with Jakarta's asynchronous callback, but Go has a similar
   window: the app learns of the connection at `GET /ws/connect/{id}`, the client gets its WebSocket from `Accept`, and
   only then does `processMessages` call `addConnection`. A push in between gets a 404, and the Go app then forgets
   the connection. Either port the gate (wait, then 410), or close the window by registering the connection before
   `Accept`.
5. **Two open issues in wsgw-jakarta**, which Go should not inherit unexamined:
   `docs/issues/relay-buffer-default-dropped-to-20.md` (stage 4), and
   `docs/issues/admission-retry-after-ignores-latency.md` (stage 3).

## Stages

Each stage in its own commits, with tests. Use the same environment variables (`WSGW_*`) and the same metric names as
Java, so that a deployment can swap one gateway's image for the other, and the dashboards work for both. Port only what
section 5.6 marks as implemented: the parts marked partial or planned are not settled in Java either.

### 1. The contract's basics
Decisions 1 and 2, `Retry-After` on the existing 503, the size limit (413, `WSGW_MAX_PUSH_BYTES`, 256 KB by default),
and `POST /disconnect/{id}`. From here on the cross test can run, once the Java gateway answers pushes with 204.

Java tests: `MessageIT` (delivery unchanged, charset, size limit), `PushSizeLimitTest`, `DisconnectIT`, and the
status cases in `ConnectIT`.

| Item | Path |
|---|---|
| Any 2xx from the app is success | connect, relay, disconnect notification |
| 502 when the app is unreachable or refuses (other than 401) | connect |
| `Retry-After` on the queue-full 503 | push |
| 413 size limit | push |
| `POST /disconnect/{id}` | new endpoint |

### 2. PUSH (sections 2.2 and 2.3)
Decisions 3 and 4. The send lock's time limit (`sendLockTimeout`) with 429, the breaker per connection
(`sendLockTimeoutCountWindow`, `sendLockTimeoutsPreemptThreshold`, `sendLockTimeoutPreemptHoldDown`) with 503 and
`Retry-After`, and 410 for a connection that is gone. Metrics: `wsgw.push.duration`, `wsgw.push.inflight`,
`wsgw.send_lock.wait`, `wsgw.send_lock.timeouts`, and the `wsgw.registration.*` ones if the gate is ported.

Java tests: `PushTest`, `PushMetersTest`, `CircuitBreakerTest`, `MessageIT`, `MessageStressIT`.

| Item | Path |
|---|---|
| Registration gate: connection registered before the app hears of it | connect |
| Push waits for a pending connection; 410 if it's gone or never arrives | push |
| Connection closed with 1013 after a registration timeout | connect |
| Send lock: write during the request, 429 on lock timeout, 502 on write failure | push |
| Per-connection breaker: 503 with jittered `Retry-After` | push |
| Error text for a refused frame takes the send lock | relay |

### 3. CONNECT (section 2.4)
Admission: `maxInFlightConnects` with 503 and a jittered `Retry-After` (`defaultAdmissionHoldDown`), and the failure
breaker (`connectFailureCountWindow`, `connectFailurePreemptThreshold`, `connectPreemptHoldDown`). The app's time limit,
`connectWaitTimeout`, with 504. Metrics: `wsgw.connect.inflight`, `wsgw.connect.latency`, `wsgw.connect.timeouts`.

Java tests: `ConnectTest`, `ConnectIT`, `ConnectPhaseTimeoutTest`, `CircuitBreakerTest`.

| Item | Path |
|---|---|
| Admission limit: 503 with jittered `Retry-After` | connect |
| Failure breaker: 503 with jittered `Retry-After`, fed by connect and registration timeouts | connect |
| App time limit: 504 | connect |

### 4. RELAY (section 2.5)
Today Go relays a client's frame from the connection's own loop. Java gives each connection a queue
(`appwardDispatcherQueueSize`): when it is full, the gateway stops reading from the client, and drops the frame after
`relayEnqueueTimeout`. Then `relayResponseTimeout`, retries (`maxRelayRetries`, `relayRetryInterval`) within a budget
(`relayRetryBudget`, `relayRetryBudgetWindow`), and failures counted by reason. Decide whether the app's refusal still
goes back to the client: Java doesn't do that. Metrics: `wsgw.relay.*`.

Java tests: `RelayIT`, `RetryBudgetTest`, `ConnectPhaseTimeoutTest`.

| Item | Path |
|---|---|
| Per-connection queue; stop reading when full, then drop the frame | relay, client to gateway |
| Response timeout, retries and retry budget | relay, gateway to app |
| Failures counted by reason | relay, gateway to app |
| Decide whether the app's refusal still reaches the client | relay, gateway to client |

## Progress

### Stage 1: done on 2026-12-21

- **Any 2xx from the app** (`IsSuccess` in `internal/appclient/client.go`), on all three legs. A 204 to a relayed frame no
  longer sends an error text to the client.
- **The connect's failures, as in Java**: 502 when the app can't be reached or answers neither a 2xx nor a 401 (before,
  an unreachable app gave 500, and any other answer gave nothing at all: gin's default 200, without the upgrade).
  500 is left for the gateway's own errors.
- **503 with `Retry-After: 1`** on a full queue, and the `errors.As` bug fixed. The value is fixed: stage 2 replaces
  the queue.
- **413** above `WSGW_MAX_PUSH_BYTES` (256 KiB), with the length announced or not (`http.MaxBytesReader`).
- **`POST /disconnect/{id}`**: ends the connection's loop, so the WebSocket is closed with 1000, and the app gets
  `POST /ws/disconnected/{id}`, as when the client closes it. Answers **204**, not Java's 200, as for a push: there is
  nothing to return. Also 204 for an unknown connection, as Java (200) does.
- **A goroutine leak fixed on the way**: the reader goroutine of a connection blocked forever on its unbuffered
  channels once the loop had ended without the client closing first. That path is now normal: the app's disconnect.
- **Tests**: `internal/ws_test.go` (503 with `Retry-After`, 404, disconnect ends the loop), and in the integration
  suites `TestAppMayAnswerWith204`, `TestConnectRefusedByTheApp`, `TestAppClosesTheConnection`,
  `TestAppClosesAnUnknownConnection`, `TestPushAtTheSizeLimit`, `TestPushAboveTheSizeLimit`. The mock app's calls are
  now read under a lock: polling them raced with the handlers.

### Stage 2: done on 2026-12-21

As sketched, with the 404-or-410 question answered 410 at once:

- **The registration gate, the Go way**: `connectHandler` puts the connection in the registry (`register`) before it
  calls the app's `GET /ws/connect/{id}`, and opens it (`open`) once `Accept` has returned. A push in
  between waits for it, up to `WSGW_REGISTRATION_WAIT_TIMEOUT`. If the app refuses, or `Accept` fails, the connection
  is removed and the waiting pushes get 410. If the wait times out, the connection is flagged, and closed with 1013
  once it is accepted. As the app can't know an id that isn't in the registry, an unknown id is gone for good: 410 at
  once, without waiting. In the code, a connection is *connecting*, then *open*, where Java says *awaiting
  registration* and *registered*: in Go it is in the registry from the start. The setting and the metrics keep Java's
  names.
- **The send lock**: a channel of one per connection. A push is written during the request, and answered 204 once it
  is written. 429 after `WSGW_SEND_LOCK_TIMEOUT`; 502 if the write fails, and the connection is closed.
- **The breaker per connection** (`internal/circuit_breaker.go`, a port of Java's), consulted first: 503 with the
  jittered remaining hold-down as `Retry-After`.
- **The queue (`fromApp`) is gone**, and with it `outcome="overload"`. The error text for a refused frame takes the
  send lock too, and is dropped if it times out (stage 4 decides whether it stays at all).
- **Settings** with Java's names and defaults, in `config.PushSettings`. Durations are read as ISO-8601, as Java does
  (`PT10S`), or in Go's format (`10s`).
- **Metrics** with Java's names, units and buckets: `wsgw.push.duration` (by `status`), `wsgw.push.inflight`,
  `wsgw.send_lock.wait`, `wsgw.send_lock.timeouts` (`flow=push`, `site=gw_to_client`), `wsgw.registration.waits` and
  `wsgw.registration.timeouts` (`flow=connect`, `site=registration`). `wsgw.push.attempts` stays, with the outcomes
  `delivered`, `gone`, `shed`, `send_lock_timeout`, `write_error` and `canceled`.
- **The Go e2e app** forgets a connection on 410, as on 404.

Where Go differs from Java, on purpose:

- **The write has a time limit, 20 s** (`defaultClientWriteTimeout`): Tomcat's default for a blocking send, which Java
  has without setting it. It was 5 s, which is shorter than the send-lock timeout: a stalled client would have been
  disconnected before any push got a 429. A push's write isn't canceled with its request either: coder/websocket
  closes the connection when a write is canceled.
- **`Retry-After` is rounded up, and at least 1.** Java truncates to whole seconds, so it can send 0.
- **Waits are counted when the connection opens**, once per connection that a push waited for. Java counts them after the
  push that waited is written.

Not ported: the `wsgw.connections{state}` gauge (Go has `wsgw.active_connections`), and `Retry-After` on 429, which
Java doesn't send either (marked partial there).

Noticed, not changed: when `Accept` fails, the app isn't sent `POST /ws/disconnected/{id}` for the connection it
accepted.

Tests: `internal/ws_test.go` (written before the answer; 429; the breaker's 503 and `Retry-After`, per connection; the
gate's wait, timeout, removal; unknown id; write error; disconnect), `internal/circuit_breaker_test.go`,
`internal/config/config_test.go`, and `TestPushBeforeTheWebSocketIsAccepted` in the integration suite, where the mock
app pushes before it answers the connect.

### Stage 3: done on 2026-12-21

- **The connect's time limit**: the app has `WSGW_CONNECT_WAIT_TIMEOUT` (10 s) to answer `GET /ws/connect/{id}`,
  establishing the HTTP connection included, or the client gets **504**. The phase of the timeout (`connect` or
  `response`) is told apart with an `httptrace` hook on `GotConn`, where Java reads it off the exception type. A
  client that gives up is no timeout. The global client timeout to the app, 15 s (`appRequestTimeout`), still caps the
  setting.
- **The failure breaker**, shared by all connects (`connectAdmission.breaker`): connect timeouts and registration
  timeouts (stage 2's flagging, through `wsConnections.onRegistrationTimeout`) feed it. Above the threshold, 503 with
  the jittered remaining hold-down, before anything else, without asking the app.
- **The in-flight bound** (`WSGW_MAX_IN_FLIGHT_CONNECTS`): 503, with `Retry-After` the jittered 0.9 quantile of the
  recent connect latency, or `WSGW_DEFAULT_ADMISSION_HOLD_DOWN` without any. The quantile is read from
  `latencyEstimate`: a histogram with 2% buckets in 3 rotating slots over 2 minutes, as Micrometer's percentiles,
  which Java reads, work. Like Java, it is kept apart from the exported histogram.
- **An unreachable app** still gives 502 at once, and is neither a latency sample nor a failure.
- **Metrics**: `wsgw.connect.inflight`, `wsgw.connect.latency`, `wsgw.connect.timeouts` (by `phase`), all with
  `flow=connect`, `site=gw_to_app`.
- **Tests**: `internal/connect_integration_test.go`, over real HTTP: 504 in each phase (the metric read back), shedding after the
  threshold without reaching the app, 502 for an unreachable app with nothing counted, the in-flight bound and its
  `Retry-After`, and registration timeouts shedding new connections. `internal/latency_estimate_test.go` for the
  estimate.

Not ported: the gateway's own `WWW-Authenticate: Basic realm="wsgw"` on a 401 (section 2.4.1's signal table). It isn't
backpressure, and a Basic challenge could be wrong for backends with other schemes. To be decided on its own.

As in Java, the app's own 429 or 503 to a connect becomes a 502, and its `Retry-After` is lost.

### Stage 4: done on 2026-12-22

- **The relay of a connection** (`internal/relay.go`): a queue of `WSGW_APPWARD_DISPATCHER_QUEUE_SIZE` frames, and a
  goroutine that sends them to the app one at a time. The connection's reader puts the frames in the queue itself, so
  while one waits for space, nothing is read from the client. After `WSGW_RELAY_ENQUEUE_TIMEOUT` the frame is dropped.
- **Decided: the app's refusal no longer reaches the client**, as in Java. The contract has no signal on this hop: a
  refusal is logged and counted. `writeAppRefusal` is gone, so only pushes take the send lock.
- **Timeouts and retries**: `WSGW_RELAY_RESPONSE_TIMEOUT` per attempt, `WSGW_MAX_RELAY_RETRIES`,
  `WSGW_RELAY_RETRY_INTERVAL`, and one budget for the gateway (`internal/retry_budget.go`, a port of Java's). Only
  timeouts are retried, those in the connect phase included. The global client timeout to the app, 15 s, caps the
  response timeout, as it does for connects. `sendRequestToApp` now has the time limit and tells the phase, for both
  connects and relays.
- **The disconnect notification** goes through the same retries, after the frames still in the queue, as in Java. The
  WebSocket is closed, and the connection is out of the registry, before that.
- **The app's `POST /disconnect/{id}` takes effect at once**, also while the app is slow to accept a frame: the
  connection's loop doesn't call the app any more.
- **Settings** with Java's names and defaults, in `config.RelaySettings`. The budget must be from 0 to 1, or the gateway
  doesn't start: Java doesn't check it.
- **Metrics** with Java's names and tags: `wsgw.relay.buffer.connections`, `wsgw.relay.enqueue.wait`,
  `wsgw.relay.enqueue.drops`, `wsgw.relay.latency`, `wsgw.relay.attempts`, `wsgw.relay.retries`,
  `wsgw.relay.retry.exhaustions`, `wsgw.relay.retry.budget.drops`, `wsgw.relay.failures`.
- **Tests**: `internal/relay_integration_test.go`, over real HTTP and WebSockets, with the metrics read back;
  `internal/retry_budget_test.go`; `TestRelaySettings` in `internal/config/config_test.go`.

Where Go differs from Java: the queue is a Go channel, which allocates all its places in advance, 16 KiB per connection
with the default size. Java's queue allocates nothing until frames wait.

Not ported: the relay timeout header, which Java only plans.

## Afterwards: the cross test

Both gateways read `WSGW_SERVER_PORT` and `WSGW_APP_BASE_URL`, and both e2e setups find their gateway as the service
`wsgw` in their own namespace (`wsgw-e2e`, `wsgw-jakarta`). Swapping the image of the deployment `wsgw` should be enough.
Then the same rounds as before: seven runs at 128 users, four at 256.

In the load tests so far, nothing was overloaded (no 429, no retries), so the cross test measures the cost of a push,
not the handling of overload.
