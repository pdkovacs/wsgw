package wsgw

import "context"

// Stop is for the integration tests, which are in package wsgw_test.
func (s *Server) Stop(ctx context.Context) error { return s.stop(ctx) }
