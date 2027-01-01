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
	handler, _ := createWsgwRequestHandler(configuration, appclient.New(configuration.AppBaseUrl, httpClient), nil, createConnectionId)
	return handler
}

// RunGatewayEnvVar is for starting the test binary as a gateway. See TestMain.
const RunGatewayEnvVar = runGatewayEnvVar

// InstanceIdSeparator is between the instance id and the rest of a connection id.
const InstanceIdSeparator = instanceIdSeparator

// WithInstanceId returns the id of the connection for which createConnectionId returns connId. The server is in
// cluster mode.
func (s *Server) WithInstanceId(connId contract.ConnectionID) contract.ConnectionID {
	return withInstanceId(s.clusterSupport.myInstanceId, connId)
}

// KnownInstances returns the addresses of the instances that the server knows, by their ids. The server is in cluster
// mode.
func (s *Server) KnownInstances() map[string]string { return s.clusterSupport.instances.addrs() }

func (s *Server) Stop(ctx context.Context) error { return s.stop(ctx) }
