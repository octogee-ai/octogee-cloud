package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	serviceName     = "mattermost-callback-router"
	defaultPort     = 3001
	shutdownTimeout = 10 * time.Second
)

func envMapFromOS() map[string]string {
	environ := os.Environ()
	env := make(map[string]string, len(environ))
	for _, entry := range environ {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			env[key] = value
		}
	}
	return env
}

func parsePort(raw string, present bool) (int, error) {
	if !present {
		return defaultPort, nil
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port < 0 || port > 65535 {
		return 0, fmt.Errorf("invalid PORT %q", raw)
	}
	return port, nil
}

func run(ctx context.Context, env map[string]string, stdout, stderr io.Writer, onReady func(net.Addr)) error {
	logger, err := newServiceLogger(serviceName, env, stdout, stderr)
	if err != nil {
		return err
	}
	rawPort, hasPort := env["PORT"]
	port, err := parsePort(rawPort, hasPort)
	if err != nil {
		return err
	}
	handler, err := newMattermostCallbackRouterHandler(serverOptions{
		ctx:  ctx,
		env:  env,
		log:  logger.Error,
		warn: logger.Warn,
		info: logger.Info,
	})
	if err != nil {
		return err
	}
	if closer, ok := handler.(interface{ Close() }); ok {
		defer closer.Close()
	}

	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return err
	}

	namespace := env["K8S_NAMESPACE"]
	if namespace == "" {
		namespace = "default"
	}
	buildSHA := env["BUILD_SHA"]
	if buildSHA == "" {
		buildSHA = "unknown"
	}
	logger.Info(fmt.Sprintf("mattermost-callback-router boot — listening on port %d", port), map[string]any{
		"port":      port,
		"namespace": namespace,
		"sha":       buildSHA,
	})
	if onReady != nil {
		onReady(listener.Addr())
	}

	srv := newHTTPServer(listener.Addr().String(), handler)
	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	select {
	case serveErr := <-errCh:
		return serveErr
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if shutdownErr := srv.Shutdown(shutdownCtx); shutdownErr != nil {
			return shutdownErr
		}
		return <-errCh
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, envMapFromOS(), os.Stdout, os.Stderr, nil); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
