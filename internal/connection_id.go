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

// instanceIdSeparator is between the instance id and the rest of a connection id. It can't be part of an xid.
const instanceIdSeparator = "-"

// withInstanceId returns the connection id that tells which instance has the connection. For the apps, it is as opaque as
// any other.
func withInstanceId(instanceId string, connId contract.ConnectionID) contract.ConnectionID {
	return contract.ConnectionID(instanceId+instanceIdSeparator) + connId
}

// instanceIdOf returns the instance id in the connection id. It returns false if there is no valid one: no instance has
// made the id.
func instanceIdOf(connId contract.ConnectionID) (string, bool) {
	instanceId, _, found := strings.Cut(string(connId), instanceIdSeparator)
	return instanceId, found && isInstanceId(instanceId)
}

func isInstanceId(s string) bool {
	_, err := xid.FromString(s)
	return err == nil
}
