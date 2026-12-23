package wsgw

import "context"

// What the integration tests, which are in package wsgw_test, need of the unexported names.

const (
	ConnectionIDHeaderKey = connectionIDHeaderKey
	DisconnectPath        = disconnectPath
)

func (s *Server) Stop(ctx context.Context) error { return s.stop(ctx) }
