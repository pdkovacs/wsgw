// Package appclient sends the gateway's HTTP requests to the app.
package appclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"
	"wsgw/internal/config"
	"wsgw/internal/contract"
	"wsgw/pkgs/httppool"
	"wsgw/pkgs/monitoring"

	"github.com/rs/zerolog"
)

// requestTimeout is the upper limit for a whole request, whatever timeout Send is called with.
const requestTimeout = 15 * time.Second

var ErrInternal = errors.New("internalError")
var ErrUnreachable = errors.New("appUnreachable")
var ErrTimeout = errors.New("appTimeout")

// UnreachableError is ErrUnreachable, with what made the app unreachable. Its text is ErrUnreachable's alone.
type UnreachableError struct{ cause error }

func (e UnreachableError) Error() string        { return ErrUnreachable.Error() }
func (e UnreachableError) Is(target error) bool { return target == ErrUnreachable }
func (e UnreachableError) Unwrap() error        { return e.cause }

// Phase is the phase of an exchange with the app that a timeout ended in.
type Phase string

const (
	// PhaseConnect: the HTTP connection to the app was not established in time, so the app wasn't reached at all.
	PhaseConnect Phase = "connect"
	// PhaseResponse: the app was reached, and didn't answer in time.
	PhaseResponse Phase = "response"
)

// TimeoutError is ErrTimeout, with the phase of the exchange that the timeout ended in.
type TimeoutError struct{ Phase Phase }

func (e TimeoutError) Error() string        { return ErrTimeout.Error() }
func (e TimeoutError) Is(target error) bool { return target == ErrTimeout }

// Client sends requests to the app.
type Client struct {
	baseUrl    string
	httpClient *http.Client
}

// New returns a client for the app at baseUrl. It sends its requests with httpClient.
func New(baseUrl string, httpClient *http.Client) *Client {
	return &Client{baseUrl: baseUrl, httpClient: httpClient}
}

// NewPooled returns a client for the app at baseUrl. It keeps up to maxIdleConns idle HTTP/1.1 connections for reuse, and reports the pool's
// metrics as wsgw.app.*.
func NewPooled(baseUrl string, maxIdleConns int) (*Client, error) {
	httpClient, err := httppool.NewClient(httppool.Options{
		MaxIdleConns: maxIdleConns,
		Timeout:      requestTimeout,
		MetricPrefix: "wsgw.app",
		OtelScope:    config.OtelScope,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create the HTTP client for the app: %w", err)
	}
	return New(baseUrl, httpClient), nil
}

// ConnectURL is where the app is asked to accept the connection.
func (c *Client) ConnectURL(connId contract.ConnectionID) string {
	return c.url(contract.ConnectPath, connId)
}

// MessageURL is where the app gets the messages of the connection's client.
func (c *Client) MessageURL(connId contract.ConnectionID) string {
	return c.url(contract.MessagePath, connId)
}

// DisconnectedURL is where the app is told that the connection has ended.
func (c *Client) DisconnectedURL(connId contract.ConnectionID) string {
	return c.url(contract.DisconnectedPath, connId)
}

func (c *Client) url(path string, connId contract.ConnectionID) string {
	return fmt.Sprintf("%s/ws%s/%s", c.baseUrl, path, connId)
}

// Send sends a request to the app with the client's headers, and returns the status of the answer. The app has timeout
// to answer, establishing the HTTP connection included. The error is:
//   - a TimeoutError if it doesn't;
//   - an UnreachableError if there was no answer for any other reason, requestCtx being canceled included;
//   - ErrInternal if there was nothing to send.
func (c *Client) Send(requestCtx context.Context, method string, url string, body *string, clientHeader http.Header, timeout time.Duration) (status int, err error) {
	ctx, cancel := context.WithTimeout(requestCtx, timeout)
	defer cancel()
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})

	var bodyReader io.Reader
	if body != nil {
		bodyReader = strings.NewReader(*body)
	}

	request, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		zerolog.Ctx(requestCtx).Error().Err(err).Msg("failed to create request object")
		return 0, ErrInternal
	}
	request.Header = stripWSUpgradeHeaders(clientHeader)

	monitoring.InjectIntoHeader(ctx, request.Header)

	response, err := c.httpClient.Do(request)
	if err != nil {
		// Not when the caller gave up: that is no timeout of the app's.
		if isTimeout(err) && requestCtx.Err() == nil {
			if connected.Load() {
				return 0, TimeoutError{PhaseResponse}
			}
			return 0, TimeoutError{PhaseConnect}
		}
		return 0, UnreachableError{err}
	}
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	return response.StatusCode, nil
}

// IsSuccess tells whether the app's answer means success: any 2xx does, so that the app can answer 204 when it has
// nothing to return, or 200, as it likes.
func IsSuccess(statusCode int) bool {
	return statusCode >= 200 && statusCode < 300
}

// isTimeout tells whether the request to the app failed because its time ran out.
func isTimeout(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
}

// stripWSUpgradeHeaders clones the client's headers and removes the hop-by-hop
// WS upgrade headers, so that they aren't relayed to the backend: the WS upgrade
// happens between the client and wsgw, not on the wsgw→backend leg, and a
// backend reached over HTTPS may negotiate HTTP/2, which forbids them
// (RFC 9113 §8.2.2).
func stripWSUpgradeHeaders(h http.Header) http.Header {
	cleaned := h.Clone()
	for _, name := range []string{"Upgrade", "Connection", "Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Extensions", "Sec-Websocket-Protocol"} {
		cleaned.Del(name)
	}
	return cleaned
}
