package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"
	"wsgw/pkgs/logging"
	"wsgw/pkgs/monitoring"
	app "wsgw/test/e2e/app/internal"
	"wsgw/test/e2e/app/internal/config"

	"github.com/rs/zerolog"
)

const (
	WSGW_ENVVAR_NAME = "WSGW"
)

func main() {
	// First, so that it stops last: the lines logged during the shutdown are written, too.
	defer logging.WriteInBackground()()

	ctx, cancelRequests := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGHUP,
		syscall.SIGINT,
		syscall.SIGTERM,
		syscall.SIGQUIT,
	)
	defer cancelRequests()

	logger := logging.Get().Level(zerolog.GlobalLevel()).With().Logger()
	logger.Info().Msg("Test application instance starting...")
	ctx = logger.WithContext(ctx)

	conf, configErr := config.GetConfig(os.Args)
	if configErr != nil {
		logger.Fatal().Err(configErr).Msg("configuration error")
	}

	logger.Info().Any("parsed config", conf).Send()

	shutdownOtel := monitoring.InitOtel(ctx, monitoring.OtelConfig{
		OtlpEndpoint:         conf.OtlpEndpoint,
		OtlpServiceNamespace: conf.OtlpServiceNamespace,
		OtlpServiceName:      conf.OtlpServiceName,
	}, config.OtelScope)
	defer shutdownOtel(context.Background())

	var shutdownServer func() error

	srvErrChan := make(chan error, 1)
	ready := func(port int, stop func() error) {
		shutdownServer = func() error {
			cancelRequests()
			return stop()
		}
	}
	go func() {
		srvErr := app.Start(ctx, conf, getWsgw, ready)
		logger.Info().Msgf("server returned with %v\n", srvErr)
		srvErrChan <- srvErr
	}()

	<-ctx.Done()
	logger.Info().Msg("server context canceled")

	shutdownErr := shutdownServer()
	logger.Info().Msgf("server shut down with %v\n", shutdownErr)

	select {
	case srvErr := <-srvErrChan:
		logger.Info().Msgf("server exited with error: %v\n", srvErr)
	case <-time.After(time.Second * 20):
		logger.Info().Msgf("server didn't shutdown within 20 seconds\n")
	}

	logger.Info().Msg("Exiting...")
}

var getWsgw = func() string {
	wsgw := os.Getenv(WSGW_ENVVAR_NAME)
	if len(wsgw) == 0 {
		panic(fmt.Sprintf("Environment variable %s must be set", WSGW_ENVVAR_NAME))
	}
	return wsgw
}
