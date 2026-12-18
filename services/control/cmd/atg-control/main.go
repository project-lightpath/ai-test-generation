package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/httpapi"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "render-preparation-job" {
		if err := renderPreparationJob(os.Stdin, os.Stdout, os.Getenv); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		return
	}
	os.Exit(run())
}

// run executes the control service and returns the process exit code so the
// deferred driver drain and Close run on every exit path; os.Exit inside the
// body would skip them.
func run() int {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	handler, addr, err := serverConfiguration(os.Getenv("ATG_MODE"), os.Getenv("ATG_LISTEN_ADDR"))
	if err != nil {
		logger.Error("invalid control service configuration", "error", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var local *localRuntime
	if os.Getenv("ATG_MODE") == "local-development" {
		startupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		local, err = newLocalRuntime(startupCtx, os.Getenv, logger)
		cancel()
		if err != nil {
			logger.Error("local development startup failed", "error", err)
			return 2
		}
		handler = local.service.Handler()
		driverCtx, cancelDriver := context.WithCancel(ctx)
		driverDone := make(chan struct{})
		go func() {
			defer close(driverDone)
			if err := local.service.Run(driverCtx); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("local execution driver stopped", "error", err)
			}
		}()
		defer func() { cancelDriver(); <-driverDone; local.Close() }()
	} else if os.Getenv("ATG_MODE") == "openshift-lab" || os.Getenv("ATG_MODE") == "production" {
		startupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		production, productionErr := newProductionRuntime(startupCtx, os.Getenv, logger)
		cancel()
		if productionErr != nil {
			logger.Error("OpenShift lab startup failed", "error", productionErr)
			return 2
		}
		handler = production.handler
		driverCtx, cancelDriver := context.WithCancel(ctx)
		driverDone := make(chan struct{})
		go func() {
			defer close(driverDone)
			if err := production.Run(driverCtx); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("execution driver stopped", "error", err)
			}
		}()
		defer func() { cancelDriver(); <-driverDone; _ = production.Close() }()
	}

	server := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("control service listening", "address", addr)
		serveErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("control service stopped", "error", err)
			return 1
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown failed", "error", err)
			return 1
		}
	}
	return 0
}

func serverConfiguration(mode, configuredAddress string) (http.Handler, string, error) {
	if mode == "" {
		address := configuredAddress
		if address == "" {
			address = ":8080"
		}
		return httpapi.NewHandler(httpapi.Dependencies{}), address, nil
	}
	if mode == "openshift-lab" || mode == "production" {
		address := configuredAddress
		if address == "" {
			address = ":8080"
		}
		return httpapi.NewHandler(httpapi.Dependencies{}), address, nil
	}
	if mode != "offline-simulation" && mode != "local-development" {
		return nil, "", errors.New("ATG_MODE must be empty, offline-simulation, local-development, openshift-lab, or production")
	}
	address := configuredAddress
	if address == "" {
		address = "127.0.0.1:8080"
	}
	if !loopbackAddress(address) {
		return nil, "", errors.New("development modes require ATG_LISTEN_ADDR to use a loopback IP address")
	}
	if mode == "local-development" {
		return httpapi.NewHandler(httpapi.Dependencies{}), address, nil
	}
	mux := http.NewServeMux()
	mux.Handle("/", httpapi.NewHandler(httpapi.Dependencies{}))
	mux.Handle("POST /development/simulations/test-generation", httpapi.NewTestGenerationSimulationHandler())
	return mux, address, nil
}

func loopbackAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	portNumber, err := strconv.Atoi(port)
	return ip != nil && ip.IsLoopback() && err == nil && portNumber > 0 && portNumber <= 65535
}
