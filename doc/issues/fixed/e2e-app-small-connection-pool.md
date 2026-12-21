# e2e app: the small HTTP/1.1 connection pool causes the TIME_WAIT sockets

**Fixed on 2026-12-21**: the e2e app keeps up to `E2EAPP_MAX_IDLE_WSGW_CONNS` idle connections to wsgw, 1024 by
default, and HTTP/2 is gone. See [Drop HTTP/2](drop-http2.md).

Measured on 2026-12-20. It affects the e2e test app only, and only with `HTTP2=false`.

## The problem

With HTTP/1.1, the e2e app keeps at most 16 idle connections to wsgw (`MaxIdleConnsPerHost` in `NewWsgwHttpClient`,
`test/e2e/app/internal/services/messaging.go`). But it sends 4 pushes at a time for every message, and all messages
at once: up to 512 pushes with 128 users and one app replica, 1024 with 256 users.

Whenever more than 16 connections are idle, the app closes the extra ones, and opens new ones for the next pushes.
Each closed connection leaves a socket in TIME_WAIT for a minute. With enough of them, the pod runs out of outgoing
ports: there are 28,232.

This is the problem that HTTP/2 was introduced to solve.

## Measurements

minikube on one laptop, one app replica, Valkey. Averages per run, without each round's first run. The TIME_WAIT
figures are the highest peak in the app's pod.

| | HTTP/2 | HTTP/1.1, pool of 16 (now) | HTTP/1.1, pool of 1024 |
|---|---|---|---|
| **128 users**: pushes/s | 15,878 | 14,684 | 16,285 |
| New connections per run | 1 | 5,932 | 514 |
| Sockets in TIME_WAIT | 0 | 6,050 | 176 |
| **256 users**: pushes/s | 18,028 | 11,502 | 19,448 |
| New connections per run | 1 | 25,313 | 1,029 |
| Sockets in TIME_WAIT | 0 | 26,494 | 270 |

No pushes failed in any of these runs, but at 256 users the app came close to running out of ports, and was 36%
slower than over HTTP/2. With the larger pool, HTTP/1.1 is at least as fast as HTTP/2.

## Suggested fix

- Raise `MaxIdleConnsPerHost` to at least the number of pushes that can run at once: 4 x users / app replicas.
  1024 is enough for 256 users on one replica, or for 1024 users on four.
- Raise `MaxIdleConns` as well. It is 100 now, and limits the idle connections to all hosts together.
- Correct the comment on `NewWsgwHttpClient`: it says the pool is sized to the worker concurrency. That is 4 per
  message, not 16 for the whole app.

The local throwaway branch `larger-pool` (`fa4b696`) has the two values at 1024.

HTTP/2 remains a good alternative: one connection is enough, whatever the load, so there is nothing to size.
