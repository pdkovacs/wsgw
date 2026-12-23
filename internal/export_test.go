package wsgw

import (
	"context"
	"net/http"
	"wsgw/internal/appclient"
	"wsgw/internal/config"
	"wsgw/internal/contract"
)

// What the integration tests, which are in package wsgw_test, need of the unexported names.

// NewHandler returns the gateway's request handler, without a server. It calls the app with httpClient.
func NewHandler(configuration config.Config, httpClient *http.Client, createConnectionId func(ctx context.Context) contract.ConnectionID) http.Handler {
	handler, _ := createWsgwRequestHandler(configuration, appclient.New(configuration.AppBaseUrl, httpClient), createConnectionId)
	return handler
}

func (s *Server) Stop(ctx context.Context) error { return s.stop(ctx) }
