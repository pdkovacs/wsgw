# e2e app: the workers of a message modify the same message object

Found on 2026-12-20 by reading the code, not yet confirmed with the race detector. It affects the e2e test app
only, not the gateway.

## The problem

To send a message, `sendMessage` (`test/e2e/app/internal/httpadapter/api_handlers.go`) starts up to 4 workers. They
all get the same `*dto.E2EMessage` and modify it without any locking:

- `Recipients`: in the worker itself, set to the one recipient being served;
- `Destination`, `SentAt` and `TraceData`: in `SendMessage` (`test/e2e/app/internal/services/messaging.go`), set
  right before the message is turned into JSON.

One worker can therefore overwrite these fields while another is between setting them and calling `json.Marshal`.

The workers also share `status` and `errs` in `sendMessage`, again without locking.

## What can go wrong

- A recipient gets a message with another recipient's `destination`, `recipients` or trace data. The message still
  reaches the right client, because the URL is built from the worker's own connection id.
- The delivery duration is slightly off, when `sentAt` comes from another worker's push.
- Delivery events in the traces name the wrong destination, or appear under another push's trace.
- Errors of failed sends get lost, so a bulk request can report fewer failures than there were, or none.
- In principle, a string read while it is being written can be corrupt, or crash the app.

The e2e client doesn't notice mixed-up fields: it marks a delivery by the message id and its own user name, and
checks only the message's text.

## Suggested fix

- Give each send its own copy: pass `E2EMessage` by value to `SendMessage` and `sendMessageToUserDevices`, and set
  the fields on the copy. A shallow copy is enough, because `Recipients` and `TraceData` are replaced, not modified
  in place.
- Protect `status` and `errs` with a mutex, or collect the workers' results over a channel.
- Run the app with `-race` under a small load, before the fix to confirm the problem and after it to check the fix.
