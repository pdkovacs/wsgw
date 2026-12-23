# Shut the gateway down gracefully

**Done on 2026-12-23**, as proposed, with the decisions under [Decided](#decided). The behaviour is described in the
[README](../../../README.md#stopping-the-gateway), and specified in `internal/shutdown_integration_test.go`. The findings
under [Also open](#also-open) are still open.

## What happened before

On SIGTERM, `cmd/main.go` cancels the context that everything depends on, and only then calls the server's `stop`. The
context comes from `signal.NotifyContext`, so the signal itself cancels it. It is the `BaseContext` of all requests
(`Server.start` in `internal/server.go`), those that became WebSockets included. So, right away:

- **The apps aren't told that their connections have ended.** `connectHandler` does call `relay.finish`, but with a
  context derived from the canceled one, so `sendToApp` gives the disconnect notification up ("gave up a relayed
  request: the gateway is stopping"). After each deployment, the apps are left with connections that don't exist any
  more, until a push to them gets 410.
- **The clients get no close frame**, only a dropped connection: canceling the context of a read closes the socket.
- **The frames in the relay buffers are thrown away** (`relay.start`: "the gateway is stopping: only empty the buffer").
- **The pushes and connects in progress are aborted.** `stop` gets the canceled context too, so `http.Server.Shutdown`
  has no time to wait for them.

The first two are confirmed with a throwaway test: a gateway, an app and one WebSocket, then the same steps as in
`cmd/main.go`. The client got an EOF, and the app no `POST /ws/disconnected/{id}` within 8 s. The other two are from
reading the code.

`stop` itself works since 2026-12-23: before, it shut down an `http.Server` that was never started.

## What the Java gateway does

`Wsgw.stop` stops Tomcat, which closes the WebSockets, and then waits for the relays (`Relays.stop`): up to 5 s for each,
one after the other. `ShutdownIT` specifies the result:

- `shutdownClosesSessionsAndDisconnectsAtApp`: all clients are disconnected, and the app is notified for each.
- `shutdownDisconnectsAtAppBehindStalledRelay`: so it is when the app is still holding a relayed message. The app gets
  that message first, then the notification.

## Proposal

1. On the signal, take no new connections, but cancel nothing yet.
2. Close all WebSockets with 1001 (going away), so that the clients know to connect again.
3. Wait for the pushes in progress, the frames in the relay buffers, and the disconnect notifications.
4. After a time limit, cancel what is left, and exit.

The limit is a new setting, `WSGW_SHUTDOWN_TIMEOUT`.

## Decided

1. **Are these the right steps?** Yes.
2. **The close status: 1001, or 1000 as now for every other end?** 1001. The web client of the Go e2e test
   didn't connect again after 1001, and now does. The Go client logged 1001 as an error, and now takes it as an ordinary
   end. The clients of the Java e2e test haven't been checked.
3. **The default limit.** 20 s. Kubernetes kills the process 30 s after the signal by default, and the
   last metrics and traces are still to be sent after the shutdown (`shutdownOtel`).

A slow app can miss its notification whatever the limit is, within reason: with the default settings, one relayed
message can take 31 s (3 x 10 s + 2 x 0.5 s), and the notification comes after all the buffered ones.

## Things to watch

- **`http.Server.Shutdown` doesn't know about WebSockets.** It neither closes nor waits for them, so the gateway has to
  keep count of the running connect handlers itself. `startGateway` in `internal/integration_setup_test.go` does so for
  the tests, with a `sync.WaitGroup`.
- **Closing the connections:** `connection.requestClose` in `internal/ws.go` ends a connection's message loop, as
  `POST /disconnect/{id}` does. The handler then closes the WebSocket with 1000, so it has to learn the reason.
- **Connections that are still being established** when the signal comes are in the registry, but have no WebSocket yet.
  They must not be missed: either refuse them, or close them as soon as they open.
- **All connections close at once.** `websocket.Conn.Close` waits for the client's answer for up to 5 s, so they have
  to be closed in parallel. The apps get all the notifications at the same time, too.
- **`cmd/main.go` needs two contexts:** one that ends with the signal, and one for the requests, canceled only when the
  time is up. It also waits 20 s for the server to end after the shutdown, which has to fit in with the new limit.
- **SIGHUP is listed twice** in `cmd/main.go`.

## Tests

In `package wsgw_test`, modelled on `ShutdownIT`. `TestStopEndsTheServer` (`internal/server_integration_test.go`) shows
how to start and stop a real server.

- The client gets 1001, and the app the notification.
- With a stalled app: the relayed message arrives first, then the notification.
- A push in progress is answered.
- An app that never answers: the shutdown ends at the time limit.
- A connect in progress when the shutdown starts doesn't leave a connection behind.

## Also open

Found along the way, and independent of the shutdown:

- **A fixed limit of 15 s on requests to the app** (`requestTimeout` in `internal/appclient/client.go`). It overrides a
  longer `WSGW_CONNECT_WAIT_TIMEOUT` or `WSGW_RELAY_RESPONSE_TIMEOUT` without a warning. `Send` always gets a timeout of
  its own, so the fixed one could go.
- **The overload tools could be a package of their own:** `circuitBreaker`, `latencyEstimate` and `retryBudget` know
  nothing about the gateway. They could join `OverloadError` in `pkgs/loadmanegement`, whose name is misspelt.
- **`internal/app_errors` is used only by the e2e app**, so it belongs in `test/e2e/app/internal/`.
- **`wsIOAdapter.CloseRead`** (`internal/http_handlers.go`) isn't used.
- **`CLAUDE.md` describes `internal/cluster.go`**, which doesn't exist.
