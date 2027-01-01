package wsgw

import (
	"context"
	"errors"
	"wsgw/internal/cluster"
	"wsgw/internal/config"
	"wsgw/pkgs/congestion"
	"wsgw/pkgs/monitoring"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// pushOutcome is how a push of the app ended at this instance.
type pushOutcome string

const (
	pushDelivered          pushOutcome = "delivered"         // written to the client
	pushConnectionGone     pushOutcome = "gone"              // the connection doesn't exist or has ended
	pushShed               pushOutcome = "shed"              // refused by the connection's circuit breaker
	pushTimedOutOnSendLock pushOutcome = "send_lock_timeout" // earlier pushes to the client took too long
	pushWriteFailed        pushOutcome = "write_error"       // writing to the client failed
	pushCanceled           pushOutcome = "canceled"          // the app stopped waiting
	pushForwarded          pushOutcome = "forwarded"         // the owner answered, whatever its answer was
	pushForwardingFailed   pushOutcome = "forward_failed"    // the owner couldn't be looked up, reached or asked
)

// localPushOutcome tells how a push to a connection of this instance ended, by what wsConnections.push returned.
func localPushOutcome(err error) pushOutcome {
	var overload congestion.OverloadError
	switch {
	case err == nil:
		return pushDelivered
	case errors.Is(err, errConnectionGone):
		return pushConnectionGone
	case errors.As(err, &overload):
		return pushShed
	case errors.Is(err, errSendLockTimeout):
		return pushTimedOutOnSendLock
	case errors.Is(err, errClientWrite):
		return pushWriteFailed
	default: // the only other error is that of the request's context
		return pushCanceled
	}
}

// forwardedPushOutcome tells how a push to a connection of another instance ended, by what cluster.Member.ForwardPush
// returned. ctx is the context of the app's request.
func forwardedPushOutcome(ctx context.Context, err error) pushOutcome {
	switch {
	case err == nil:
		return pushForwarded
	case errors.Is(err, cluster.ErrOwnerNotFound):
		return pushConnectionGone
	case ctx.Err() != nil:
		return pushCanceled
	default:
		return pushForwardingFailed
	}
}

// pushCounter counts the pushes by their outcomes.
type pushCounter struct{ attempts metric.Int64Counter }

func newPushCounter() pushCounter {
	return pushCounter{monitoring.CreateCounter(config.OtelScope, "wsgw.push.attempts", "Push attempts, by outcome")}
}

func (c pushCounter) count(ctx context.Context, outcome pushOutcome) {
	c.attempts.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", string(outcome))))
}
