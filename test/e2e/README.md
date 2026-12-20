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
