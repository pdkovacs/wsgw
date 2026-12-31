package internal

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"wsgw/internal/contract"
	"wsgw/pkgs/monitoring"
	"wsgw/test/e2e/driver/internal/config"

	"github.com/coder/websocket"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type wsClient struct {
	wsgwUri        string
	msgFromAppChan chan string
	// httpClient opens the connections. Nil means http.DefaultClient.
	httpClient *http.Client
	// onEnd is called when a connection has ended, with the reason. Optional.
	onEnd func(reason string)
}

func newWSClient(wsgwUri string) *wsClient {
	return &wsClient{
		wsgwUri:        wsgwUri,
		msgFromAppChan: make(chan string, 1024),
	}
}

func (cli *wsClient) connect(ctx context.Context, runId string, username string, password string) (*http.Response, error) {
	tracer := otel.Tracer(config.OtelScope)
	connectCtx, connectSpan := tracer.Start(
		ctx,
		"new-ws-connection",
		trace.WithAttributes(
			attribute.String("runId", runId),
		),
	)
	defer connectSpan.End()

	logger := zerolog.Ctx(connectCtx).With().Logger()
	dialOptions := createDialOptions(monitoring.InjectIntoHeader(connectCtx, http.Header{}), createBasicAuthnHeader(username, password))
	dialOptions.HTTPClient = cli.httpClient
	conn, httpResponse, err := wsConnect(connectCtx, cli.wsgwUri, dialOptions)
	if err != nil {
		lgr := logger.Error().Err(err).Str("wsgwUri", cli.wsgwUri)
		if httpResponse != nil {
			lgr = lgr.Int("httpStatus", httpResponse.StatusCode)
		}
		lgr.Msg("failed to connect to wsgw")
		return httpResponse, err
	}

	// Cancelling the context of a read makes the library drop the TCP connection without a close frame, which the
	// gateway takes for an error. So the reads go on when the run ends, until the close handshake ends them.
	readCtx := context.WithoutCancel(connectCtx)
	stopClosingAtRunEnd := context.AfterFunc(connectCtx, func() {
		_ = conn.Close(websocket.StatusNormalClosure, "the test run has ended")
	})

	go func() {
		defer stopClosingAtRunEnd()
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "closing connection") }()
		var endReason string
		defer func() {
			if cli.onEnd != nil {
				cli.onEnd(endReason)
			}
		}()
		readFromAppLogger := logger.With().Logger()
		for {
			readFromAppLogger.Debug().Msg("waiting for input on wsconn...")
			msgType, msgFromApp, readErr := conn.Read(readCtx)
			if readErr != nil {
				endReason = readErr.Error()
				var closeError websocket.CloseError
				if errors.As(readErr, &closeError) && closeError.Code == websocket.StatusGoingAway {
					readFromAppLogger.Info().Msg("the gateway closed the connection: it is stopping")
					return
				}
				if errors.As(readErr, &closeError) && closeError.Code == websocket.StatusNormalClosure {
					readFromAppLogger.Debug().Msg("Client closed the connection normally")
					return
				}
				if connectCtx.Err() != nil {
					readFromAppLogger.Debug().Err(readErr).Msg("the connection ended after the test run")
					return
				}
				readFromAppLogger.Error().Err(readErr).Msg("error while reading from websocket")
				return
			}
			if msgType != websocket.MessageText {
				readFromAppLogger.Error().Int("message-type", int(msgType)).Msg("unexpected message-type read from websocket")
				continue
			}
			readFromAppLogger.Debug().Str("msgFromApp", string(msgFromApp)).Msg("writing to msgFromAppChan...")
			if cap(cli.msgFromAppChan) <= len(cli.msgFromAppChan)+1 {
				logger.Warn().Msg("msgFromAppChan at full capacity")
			}
			cli.msgFromAppChan <- string(msgFromApp)
			readFromAppLogger.Debug().Str("msgFromApp", string(msgFromApp)).Msg("msgFromAppChan written to")
		}
	}()

	return httpResponse, nil
}

func createDialOptions(headers ...http.Header) *websocket.DialOptions {
	header := http.Header{}

	for _, hrs := range headers {
		for hn, vals := range hrs {
			header.Add(hn, vals[0])
		}
	}

	return &websocket.DialOptions{
		HTTPHeader: header,
	}
}

func createBasicAuthnHeader(username string, password string) http.Header {
	auth := username + ":" + password
	return http.Header{
		"Authorization": []string{"Basic " + base64.StdEncoding.EncodeToString([]byte(auth))},
	}
}

func wsConnect(ctx context.Context, wsgwUri string, connectOptions *websocket.DialOptions) (*websocket.Conn, *http.Response, error) {
	endpoint := fmt.Sprintf("ws://%s%s", wsgwUri, contract.ConnectPath)
	conn, response, err := websocket.Dial(ctx, endpoint, connectOptions)
	if err != nil {
		return nil, response, fmt.Errorf("failed to dial %s: %w", endpoint, err)
	}
	return conn, response, err
}
