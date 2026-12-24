package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"
	wsgw "wsgw/internal"
	"wsgw/internal/config"
	"wsgw/internal/contract"
	"wsgw/pkgs/logging"
	"wsgw/pkgs/monitoring"
)

// otelShutdownTimeout is how long sending the last metrics and traces may take.
const otelShutdownTimeout = 5 * time.Second

func main() {
	// First, so that it stops last: the lines logged during the shutdown are written, too.
	defer logging.WriteInBackground()()

	// Only tells when to stop: the requests in progress don't depend on it.
	signalCtx, unsubscribe := signal.NotifyContext(
		context.Background(),
		syscall.SIGHUP,
		syscall.SIGINT,
		syscall.SIGTERM,
		syscall.SIGQUIT,
	)
	defer unsubscribe()

	logger := logging.Get().With().Logger()
	ctx := logger.WithContext(context.Background())

	var serverWanted bool = true

	for _, value := range os.Args {
		if value == "-v" || value == "--version" {
			fmt.Print(config.GetVersionData())
			serverWanted = false
		}
	}

	if serverWanted {
		conf := config.GetConfig(os.Args)

		shutdownOtel := monitoring.InitOtel(ctx, monitoring.OtelConfig{
			OtlpEndpoint:         conf.OtlpEndpoint,
			OtlpServiceNamespace: conf.OtlpServiceNamespace,
			OtlpServiceName:      conf.OtlpServiceName,
			OtlpTraceSampleAll:   conf.OtlpTraceSampleAll,
		}, config.OtelScope)
		defer func() {
			otelCtx, cancel := context.WithTimeout(ctx, otelShutdownTimeout)
			defer cancel()
			if err := shutdownOtel(otelCtx); err != nil {
				logger.Error().Err(err).Msg("failed to send the last metrics and traces")
			}
		}()

		srvErrChan := make(chan error, 1)
		stopFuncChan := make(chan func(context.Context) error, 1)
		ready := func(_ context.Context, _ int, stop func(stopCtx context.Context) error) {
			stopFuncChan <- stop
		}

		app := wsgw.NewServer(
			conf,
			func(creConnIdCtx context.Context) contract.ConnectionID {
				return wsgw.CreateID(creConnIdCtx)
			},
		)
		go func() {
			errAppStart := app.SetupAndStart(ctx, conf, ready)
			srvErrChan <- errAppStart
		}()

		select {
		case <-signalCtx.Done():
		case srvErr := <-srvErrChan:
			logger.Error().Err(srvErr).Msg("the server ended by itself")
			return
		}
		logger.Info().Dur("timeout", conf.ShutdownTimeout).Msg("signal received, shutting down")
		// From now on, a signal ends the process at once.
		unsubscribe()

		// The server hands over its stop function when it has started. This waits only if the signal came before that.
		stop := <-stopFuncChan
		stopCtx, cancel := context.WithTimeout(ctx, conf.ShutdownTimeout)
		defer cancel()
		shutdownErr := stop(stopCtx)
		logger.Info().AnErr("shutdownError", shutdownErr).AnErr("serverError", <-srvErrChan).Msg("server shut down")

		logger.Info().Msg("Exiting...")
	}
}
