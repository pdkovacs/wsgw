# Port the backpressure handling from wsgw-jakarta

Plan, 2026-12-20. Written for a new session, from a comparison of the two gateways made while working on
`wsgw-jakarta`. **In progress**: decisions taken on 2026-12-21 (see [Decisions](#decisions)), stage 1 done (see
[Progress](#progress)).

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
   notification), in stage 1. In Java, still open: see `wsgw-jakarta/docs/issues/relay-warns-about-204.md`, and the
   204 check in `ConnectionRequest`.
2. **204**, and change the Java gateway: not done yet, it is in the other repository (`MessageRequest`, `MessageIT`).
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

- **Any 2xx from the app** (`isSuccess` in `internal/http_handlers.go`), on all three legs. A 204 to a relayed frame no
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

### Stage 2: how decisions 3 and 4 map onto Go

A sketch, to be checked before the code:

- **The send lock**: a channel of capacity 1 per connection, so that taking it can time out (`select` with a timer).
  A push takes it, writes during the request (with the write timeout the loop uses now, 5 s), and answers 204 when the
  frame is written. `sendLockTimeout` (`WSGW_SEND_LOCK_TIMEOUT`, 10 s) expired → 429. Write error → 502, and the
  connection is closed, as now.
- **The queue (`fromApp`) goes away**, with its 503 and the `outcome="overload"` of `wsgw.push.attempts`. The loop's
  other writer, the error text for a refused frame, takes the same lock (stage 4 decides whether it stays at all).
- **The breaker per connection**, checked first: 3 timeouts within 30 s → 503 for 30 s, `Retry-After` the jittered
  remaining time. Dies with the connection.
- **The registration gate (decision 4)**, done the Go way: put the connection in the map *before* calling the app's
  `GET /ws/connect/{id}`, in a pending state, and mark it ready after `Accept`. A push to a pending connection waits
  for it, up to `registrationWaitTimeout` (10 s), and is counted in `wsgw.registration.waits`. The app can't know an
  id that isn't in the map yet, so the window is closed and the gate is only the wait. If the app refuses, or `Accept`
  fails, the connection leaves the map, and the waiting push gets 410. If the wait times out (a client that doesn't
  read the 101), the connection is flagged, counted in `wsgw.registration.timeouts`, and closed with 1013 when
  `Accept` returns.
- **Unknown connection: 404 or 410?** The contract says 410 when the addressed connection no longer exists. Go
  answers 404 for any unknown id, and the Go e2e app forgets a connection on 404 only. Java waits for an unknown id,
  because it can't tell "not yet" from "never"; with the connection registered before the app hears of it, Go can, at
  once. Proposal: 410 for an unknown id, without waiting, and the Go e2e app forgets the connection on 404 or 410.
- **Metrics**, with Java's names: `wsgw.push.duration` (by `status`), `wsgw.push.inflight`, `wsgw.send_lock.wait`,
  `wsgw.send_lock.timeouts`, `wsgw.registration.waits`, `wsgw.registration.timeouts`.

## Afterwards: the cross test

Both gateways read `WSGW_SERVER_PORT` and `WSGW_APP_BASE_URL`, and both e2e setups find their gateway as the service
`wsgw` in their own namespace (`wsgw-e2e`, `wsgw-jakarta`). Swapping the image of the deployment `wsgw` should be enough.
Then the same rounds as before: seven runs at 128 users, four at 256.

In the load tests so far, nothing was overloaded (no 429, no retries), so the cross test measures the cost of a push,
not the handling of overload.
