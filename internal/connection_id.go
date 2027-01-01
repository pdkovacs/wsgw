package wsgw

import (
	"context"
	"strings"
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

// runIdOf returns the run id in the connection id. It returns false if there is no valid one: no instance has made the id.
func runIdOf(connId contract.ConnectionID) (string, bool) {
	runId, _, found := strings.Cut(string(connId), runIdSeparator)
	return runId, found && isRunId(runId)
}

func isRunId(s string) bool {
	_, err := xid.FromString(s)
	return err == nil
}
