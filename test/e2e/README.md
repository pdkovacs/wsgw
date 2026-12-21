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
time curl -i -u 'user1:crixcrax1' -X POST 'http://wsgw-e2e-client.internal/run?timeout=5m&user-count=128'
```

`user-count` is the number of users (and messages) to run with; see `doc/DONE.md` for timings with larger values.

## Connection pool to wsgw

The test app sends its pushes to wsgw over HTTP/1.1, and keeps up to `E2EAPP_MAX_IDLE_WSGW_CONNS` idle connections for reuse (1024 by default). It runs 4 pushes at a time for each message, and all messages at once, so it needs about 4 × users / app replicas connections. 1024 is enough for 256 users with one replica.

Its pool reports the same metrics as wsgw's pool towards the backend, under `e2e_app_wsgw_` instead of `wsgw_app_`. See [Tuning](../../README.md#tuning) for what they tell.
