# End to end tests

## Test application

### Message types accepted by the test application

* `generateMessageToRandomClients`
    
    data:
    
    ```
    { numberOfTargetClients: number }
    ```
    the number of clients to generate message to. The test application figures out the details and sends them to the client in an `expectMessages` type message.

### Message types sent by the test application

* `expectMessages`

    ```
    { clientIds: string[]; messageCommonPart: string }
    ```
    the app is going to send a message
    with the content of `${connectionId}-${messageCommonPart}-${clientId}` to the clients
    in the `clientIds` list.

## Sample test run

```
time curl -i -u 'user1:crixcrax1' -X POST 'http://wsgw-e2e-driver.internal/run?timeout=5m&user-count=128'
```

`user-count` is the number of users (and messages) to run with; see `doc/DONE.md` for timings with larger values.

By default, the driver sends one burst of messages, and the run is over when they have arrived. With `duration`, it sends every user a message in each `interval` (500 ms by default) for that long, and connects clients again that lose their connection:

```
curl -u 'user1:crixcrax1' -X POST 'http://wsgw-e2e-driver.internal/run?user-count=48&duration=30s&interval=500ms'
```

The answer comes at the end: a JSON report of what became of each connection and of each message. This is for testing failures, see below, not for measuring the performance: it isn't in the metrics.

## App instances

`task e2e:k8s-impl:app` deploys 3 instances of the test app, with Envoy in front of them. Set another number of instances with `E2EAPP_SCALE`:

```
task e2e:k8s-impl:app NAMESPACE=wsgw-e2e E2EAPP_SCALE=1
```

* The instances share their connection tracking (`CONNECTION_TRACKING`, `valkey` by default, or `dynamodb` or `postgres`). `in-memory` works with one instance only, so the task refuses it with more.
* wsgw and the test driver send to `wsgw-e2e-app`, which is Envoy (`deploy/k8s/app/app-proxy.yaml`). Envoy balances per request, round-robin, over the instances behind the headless service `wsgw-e2e-app-pods`. A plain Kubernetes service would balance per TCP connection, and both callers keep theirs open.
* Envoy is set up to stay out of the way (`deploy/k8s/app/envoy.yaml`): no request timeout of its own, no retries, and circuit breakers far above any load test. It logs only the responses it made itself, such as a 503 for an instance it couldn't reach; their `response_flags` say why. `task e2e:k8s-impl:app-proxy` redeploys it after a change to its config.
* Requests per instance, from Envoy's admin interface:
  ```
  kubectl -n wsgw-e2e port-forward deployment/wsgw-e2e-app-proxy 9901 &
  curl -s localhost:9901/clusters | grep rq_total
  ```
* `kubectl -n wsgw-e2e scale deployment/wsgw-e2e-app --replicas=N` changes the number until the next `task e2e:k8s-impl:app`. Envoy finds the new instances within seconds.

## wsgw instances

By default, there is one instance of wsgw, without cluster mode. To run several:

```
task k8s-all NAMESPACE=wsgw-e2e CLUSTER_MODE=on GATEWAY_INSTANCES=3
```

* `CLUSTER_MODE=on` sets `WSGW_VALKEY_URL`, and puts Envoy (`wsgw-proxy`) in front of wsgw for the app's pushes, also with one instance. It balances per request: the app keeps its connections open, so a plain service would spread the pushes unevenly. The instances use the same Valkey as the app's connection tracking.
* The clients connect to the service `wsgw`, not to Envoy. Each opens a connection of its own, so they spread anyway.
* The setting is in the config map `wsgw-cluster-mode`, which wsgw and the app read when they start. After changing it with `task k8s`, run `task e2e:k8s-impl:app`, too. `k8s-all` does both.
* To check the spread, see how many pushes Envoy sent to each instance, and how many connections each has, while a run is going on:
  ```
  kubectl -n wsgw-e2e port-forward deployment/wsgw-proxy 9901 &
  curl -s localhost:9901/clusters | grep rq_total
  kubectl -n wsgw-e2e exec deployment/valkey -- sh -c \
    'for key in $(valkey-cli --scan --pattern "wsgw:connections:*"); do echo $key $(valkey-cli scard $key); done'
  ```
  With N instances, about (N-1)/N of the pushes are forwarded: `wsgw_cluster_forwards_total` in Prometheus.
* The [rounds](rounds/README.md) don't know cluster mode yet.
* To see what happens when an instance or Valkey fails: [Testing failures](rounds/README.md#testing-failures).

## Traces

The three deploy tasks (`k8s-impl:gateway`, `e2e:k8s-impl:app`, `e2e:k8s-impl:driver`) switch traces off. wsgw, the test app and the test driver would otherwise record spans for every push, which takes about a quarter of the throughput. Switch them on with `TRACES=on`, in all three tasks, or the traces will have gaps:

```
task k8s-all NAMESPACE=wsgw-e2e TRACES=on
```

Metrics don't depend on this setting.

## Logs

wsgw and the test app write their logs from a background goroutine. `LOG_IN_BACKGROUND=off` makes them write each line directly, in the tasks `k8s-impl:gateway` and `e2e:k8s-impl:app`:

```
task k8s-all NAMESPACE=wsgw-e2e LOG_IN_BACKGROUND=off
```

The test driver always writes directly.

## Connection pool to wsgw

The test app sends its pushes to wsgw over HTTP/1.1, and keeps up to `E2EAPP_MAX_IDLE_WSGW_CONNS` idle connections for reuse (1024 by default). It runs 4 pushes at a time for each message, and all messages at once, so it needs about 4 × users / app replicas connections. 1024 is enough for 256 users with one replica.

Its pool reports the same metrics as wsgw's pool towards the backend, under `e2e_app_wsgw_` instead of `wsgw_app_`. See [Tuning](../../README.md#tuning) for what they tell.
