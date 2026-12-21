# Issues: known bugs and planned work

Open, in order of priority.

1. [Port the backpressure handling from wsgw-jakarta](port-backpressure-from-jakarta.md). In progress.
2. [e2e app: the workers of a message modify the same message object](e2e-app-shared-message-race.md). Open; found by
   reading the code, not yet confirmed with the race detector.

Fixed:

- [Drop HTTP/2, and use large enough connection pools instead](fixed/drop-http2.md). Done on 2026-12-21.
- [e2e app: the small HTTP/1.1 connection pool causes the TIME_WAIT sockets](fixed/e2e-app-small-connection-pool.md).
  Fixed on 2026-12-21.
