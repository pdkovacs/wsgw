# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

WSGW is a WebSocket gateway that manages stateful WebSocket connections on behalf of stateless backend applications. It acts as a proxy: clients connect via WebSocket, and backend apps communicate with clients via HTTP POST to the gateway.

## Commands

This project uses [Task](https://taskfile.dev/) (`task` CLI) for automation:

```bash
task build        # Build the Linux amd64 executable
task test-all     # Run all tests: go test -v -race -parallel 1 -timeout 600s ./internal/... ./pkgs/... ./test/...
task check        # What CI runs: gofmt, go vet, and test-all
task test-single  # Run a single suite (default: TestMessagesTestSuite)
task clean        # Clear test cache
task watch        # Watch and rebuild on file changes (requires fswatch)
task image        # Build Docker image
```

Running a specific test suite directly:
```bash
go test -v -parallel 1 -timeout 600s ./internal/ -run '^TestConnectingTestSuite$'
```

Running a specific test within a suite:
```bash
go test -v -parallel 1 -timeout 600s ./internal/ -run '^TestMessagesTestSuite$' -testify.m '^TestPushAMessageToClient$'
```

Tests require a `.test-env` file for environment configuration (see taskfile.yaml for details).

## CI

Both of these run `task check`:

- **GitHub Actions** (`.github/workflows/ci.yaml`): on pull requests, and on pushes to `main`.
- **Local CI** (`scripts/ci`): in the background, after a commit, merge or rebase that changes the code (`WATCH_PATHS` in `scripts/ci/config`).
  - `scripts/ci/install.sh` installs it for all worktrees. It copies the scripts to the shared git directory, so run it again after changing them.
  - `scripts/ci/status.sh` lists the runs, `scripts/ci/status.sh log` shows the latest log. They are kept in `/tmp/wsgw-go-ci`, until the next reboot.
  - It tests the commit, in a worktree of its own: uncommitted changes aren't covered. A quick series of commits gets one run, for the last one.
  - `scripts/ci/run.sh HEAD` tests a commit again, in the foreground.
  - Worktrees in `SKIP_WORKTREES` (`foreign-prs`) don't trigger runs, because other people's code shouldn't be started unasked.

## Architecture

### Endpoints

- `GET /connect` — Client WebSocket connection initiation
- `POST /message/<connectionId>` — Backend sends a message to a specific client
- `GET /app-info` — Version/health info

### Connection Lifecycle

1. Client calls `GET /connect` → gateway relays to backend `GET /ws/connect` for authentication
2. On success, connection is registered locally (in-memory)
3. HTTP is upgraded to WebSocket
4. **Client → Backend**: Messages forwarded via `POST /ws/message`
5. **Backend → Client**: Backend POSTs to `/message/<connectionId>`; gateway delivers via WebSocket
6. On disconnect, backend is notified via `POST /ws/disconnected` and connection deregistered

### Key Internal Packages

- **`internal/ws.go`** — `wsConnections` registry and `connection` struct. A push is written to the client during the app's request, one at a time per connection (`sendLock`); a circuit breaker per connection sheds pushes when too many time out waiting for the lock
- **`internal/relay.go`** — Client → app: each connection's `relay` sends the client's frames to the app in order, from a bounded buffer (`WSGW_APPWARD_DISPATCHER_QUEUE_SIZE`, 1024 by default), and then the disconnect notification. Best-effort: only timeouts are retried, within a retry budget that all connections share
- **`internal/appclient/`** — The gateway's HTTP requests to the app
- **`internal/cluster/`** — Cluster mode: forwards the app's requests to the instance that has the connection, which the connection id tells, and keeps track of the instances through their heartbeats in Valkey. See `doc/design/notes/owner-in-connection-id.md`
- **`internal/contract/`** — What the gateway shares with the apps and the clients: endpoint paths, connection id
- **`internal/config/`** — Environment-based config with `WSGW_` prefix (key vars: `SERVER_HOST`, `SERVER_PORT`, `APP_BASE_URL`)
- **`pkgs/congestion/`** — Congestion control: circuit breaker, latency estimate, retry budget, `OverloadError`
- **`pkgs/logging/`** — Structured logging via zerolog
- **`pkgs/monitoring/`** — OpenTelemetry metrics and traces (OTLP export)

### Test Infrastructure

The unit tests and the integration tests live in `internal/`, the end-to-end tests in `test/e2e/`:

- **Unit tests** are in `package wsgw`, and in the packages below `internal/`.
- **Integration tests** are in `package wsgw_test`, in the files named `*_integration_test.go`. Their helpers are in `integration_*_test.go`. They use testify suites that spin up a real WSGW server instance alongside a mock backend app (`test/mockapp/`). The unexported names they need are exposed in `internal/export_test.go`.

Tests must run with `-parallel 1` for isolation. Suite names: `TestConnectingTestSuite`, `TestMessagesTestSuite`, `TestOpenedTooLateTestSuite`, `TestClusterSupportTestSuite`, `TestClusterFailureTestSuite`.

The two cluster suites run on miniredis, and again on a real Valkey as `TestClusterSupportOnRealValkeyTestSuite` and `TestClusterFailureOnRealValkeyTestSuite`. Those start `valkey-server` themselves, and are skipped if it isn't installed. In the failure suite, the instances that get killed are processes of their own: the test binary, started as a gateway (see `TestMain`).
