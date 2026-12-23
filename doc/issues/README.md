# Issues: known bugs and planned work

Open, in order of priority.

1. The app isn't told when a connection it has accepted fails to open: `connectHandler` returns without
   `POST /ws/disconnected/{id}` when `websocket.Accept` fails. Open; found while porting the backpressure handling.
2. [e2e app: the workers of a message modify the same message object](e2e-app-shared-message-race.md). Open; found by
   reading the code, not yet confirmed with the race detector.
3. [The cross test](fixed/port-backpressure-from-jakarta.md#afterwards-the-cross-test): the Go gateway with the Java e2e
   test, and the Java gateway with the Go one. Not run yet.
4. Should the gateway answer a 401 with a `WWW-Authenticate` header of its own, as the Java one does? To be decided. A
   Basic challenge could be wrong for backends with other schemes.
5. [Small findings](fixed/graceful-shutdown.md#also-open) made while working on the graceful shutdown, such as the fixed
   limit of 15 s on requests to the app.

Fixed:

- [Shut the gateway down gracefully](fixed/graceful-shutdown.md). Done on 2026-12-23.
- [Port the backpressure handling from wsgw-jakarta](fixed/port-backpressure-from-jakarta.md). Done on 2026-12-22.
- [Drop HTTP/2, and use large enough connection pools instead](fixed/drop-http2.md). Done on 2026-12-21.
- [e2e app: the small HTTP/1.1 connection pool causes the TIME_WAIT sockets](fixed/e2e-app-small-connection-pool.md).
  Fixed on 2026-12-21.
