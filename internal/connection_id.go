package wsgw

import (
	"context"
	"wsgw/internal/contract"

	"github.com/rs/xid"
)

func CreateID(_ context.Context) contract.ConnectionID {
	return contract.ConnectionID(xid.New().String())
}

// runIdSeparator is between the run id and the rest of a connection id. It can't be part of an xid.
const runIdSeparator = "-"

// withRunId returns the connection id that tells which run of which instance has the connection. For the apps, it is as
// opaque as any other.
func withRunId(runId string, connId contract.ConnectionID) contract.ConnectionID {
	return contract.ConnectionID(runId+runIdSeparator) + connId
}
