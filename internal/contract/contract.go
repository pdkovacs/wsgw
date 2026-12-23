// Package contract has what the gateway shares with the apps behind it and with the clients: the endpoints' paths, and
// how a connection is identified.
package contract

// ConnectionID identifies a WebSocket connection. The gateway assigns it.
type ConnectionID string

const (
	// ConnectionIDKey is the connection id's name in the logs.
	ConnectionIDKey = "connectionId"
	// ConnIdPathParamName is the connection id's name as a path parameter.
	ConnIdPathParamName = ConnectionIDKey
	// ConnectionIDHeaderKey is the header that tells the client its connection id, in the answer to its connect.
	ConnectionIDHeaderKey = "X-WSGW-CONNECTION-ID"
)

// The endpoints' paths. The app's endpoints have /ws before them.
const (
	// ConnectPath: a client connects to the gateway, and the gateway asks the app to accept the connection.
	ConnectPath = "/connect"
	// MessagePath: the app pushes a message to a client, and the gateway relays one from the client to the app.
	MessagePath = "/message"
	// DisconnectPath: the app asks the gateway to close a connection.
	DisconnectPath = "/disconnect"
	// DisconnectedPath: the gateway tells the app that a connection has ended. The gateway has no such endpoint.
	DisconnectedPath = "/disconnected"
)
