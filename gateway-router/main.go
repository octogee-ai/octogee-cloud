package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func parsePreStopSleepCommand(args []string) (string, bool) {
	if len(args) != 2 || args[0] != "-c" {
		return "", false
	}
	if strings.ContainsAny(args[1], ";|&$`<>()\\") {
		return "", false
	}
	fields := strings.Fields(args[1])
	if len(fields) != 2 || fields[0] != "sleep" {
		return "", false
	}
	return fields[1], true
}

func runSleep(args []string) int {
	d, err := time.ParseDuration(args[0])
	if err != nil {
		seconds, numErr := strconv.Atoi(args[0])
		if numErr != nil || seconds < 0 {
			fmt.Fprintf(os.Stderr, "invalid sleep duration %q\n", args[0])
			return 2
		}
		d = time.Duration(seconds) * time.Second
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return 0
	case <-ctx.Done():
		return 0
	}
}

func run(ctx context.Context, getenv func(string) string, logger *Logger, onListen func(net.Addr)) error {
	portStr := getenv("PORT")
	if portStr == "" {
		portStr = "3001"
	}
	namespace := getenv("K8S_NAMESPACE")
	if namespace == "" {
		namespace = "default"
	}
	buildSHA := getenv("BUILD_SHA")
	if buildSHA == "" {
		buildSHA = "unknown"
	}

	router := NewServer(ServerOptions{
		Context: ctx,
		Getenv:  getenv,
		Log:     logger.Error,
		Warn:    logger.Warn,
		Info:    logger.Info,
	})
	defer router.Close()

	ln, err := net.Listen("tcp", ":"+portStr)
	if err != nil {
		return err
	}
	actualPort := ln.Addr().(*net.TCPAddr).Port
	logger.Info(fmt.Sprintf("gateway-router boot — listening on port %d", actualPort), map[string]any{
		"port":      actualPort,
		"namespace": namespace,
		"sha":       buildSHA,
	})
	if onListen != nil {
		onListen(ln.Addr())
	}

	srv := NewHTTPServer(router)
	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		drainTimeout := 15 * time.Second
		if raw := strings.TrimSpace(getenv("SHUTDOWN_DRAIN_TIMEOUT_SECONDS")); raw != "" {
			if secs, parseErr := strconv.Atoi(raw); parseErr == nil && secs > 0 && secs <= 60 {
				drainTimeout = time.Duration(secs) * time.Second
			}
		}
		router.BeginDrain()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
		defer cancel()
		wsDone := make(chan struct{})
		go func() {
			router.Drain(shutdownCtx)
			close(wsDone)
		}()
		_ = srv.Shutdown(shutdownCtx)
		<-wsDone
		return <-errCh
	}
}

func main() {
	if filepath.Base(os.Args[0]) == "sh" {
		dur, ok := parsePreStopSleepCommand(os.Args[1:])
		if !ok {
			fmt.Fprintln(os.Stderr, "preStop shim accepts only: -c 'sleep <duration>'")
			os.Exit(2)
		}
		os.Exit(runSleep([]string{dur}))
	}
	if len(os.Args) >= 3 && os.Args[1] == "sleep" {
		os.Exit(runSleep(os.Args[2:]))
	}
	logger, err := NewLogger("gateway-router", os.Getenv, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, os.Getenv, logger, nil); err != nil {
		logger.Fatal("gateway-router exited with error", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
}
