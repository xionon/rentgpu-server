package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	logger := log.New(os.Stderr, "rentgpu-supervisor: ", log.LstdFlags|log.LUTC)
	config, err := configFromEnvironment(os.Args[1:])
	if err != nil {
		logger.Print("invalid runtime configuration")
		os.Exit(2)
	}

	tailnet, err := newTailnetNode(config)
	if err != nil {
		logger.Print("failed to initialize tailnet listener")
		os.Exit(1)
	}
	defer tailnet.Close()

	listener, err := tailnet.Listen("tcp", config.listenAddr)
	if err != nil {
		logger.Print("failed to join tailnet or open listener")
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	state := newRuntimeState(time.Now())
	backendURL := &url.URL{Scheme: "http", Host: config.childAddr}
	server := &http.Server{
		Handler:  newSupervisor(state, backendURL),
		ErrorLog: log.New(io.Discard, "", 0),
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	_ = newChildProcess(config, state, logger).start(ctx)
	go monitorIdle(ctx, config, state, logger, deleteCurrentPod)
	logger.Printf("supervisor listening on tailnet as %s", config.tailnetHostname)
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Print("supervisor stopped unexpectedly")
		os.Exit(1)
	}
}
