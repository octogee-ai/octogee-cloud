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
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/server"
)

type Options struct {
	Getenv                func(string) string
	ListenFn              func(network, address string) (net.Listener, error)
	Logger                *logging.Logger
	Ready                 chan<- struct{}
	DisableBackgroundBoot bool
}

func resolveEnvName(getenv func(string) string) string {
	if ns := strings.TrimSpace(getenv("K8S_NAMESPACE")); ns != "" {
		return ns
	}
	if ne := strings.TrimSpace(getenv("NODE_ENV")); ne != "" {
		return ne
	}
	return "development"
}

func Run(ctx context.Context, opts Options) error {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	logger := opts.Logger
	if logger == nil {
		logger = logging.NewServiceLogger("gateway-edge")
	}
	listenFn := opts.ListenFn
	if listenFn == nil {
		listenFn = net.Listen
	}

	envName := resolveEnvName(getenv)
	isProd := envName != "development" && envName != "local" && envName != "test"
	if missing := server.ValidateRequiredEnv(getenv, isProd); len(missing) > 0 {
		msg := fmt.Sprintf("FATAL: required gateway-edge env unset: %s", strings.Join(missing, ", "))
		logger.Error(msg, map[string]any{"missing": missing})
		return errors.New(msg)
	}

	port := 3001
	if rawPort := strings.TrimSpace(getenv("PORT")); rawPort != "" {
		p, err := strconv.Atoi(rawPort)
		if err != nil || p <= 0 || p > 65535 {
			return fmt.Errorf("invalid PORT %q", rawPort)
		}
		port = p
	}

	srv, err := server.New(server.Config{
		Getenv:                getenv,
		Logger:                logger,
		DisableBackgroundBoot: opts.DisableBackgroundBoot,
	})
	if err != nil {
		return err
	}
	defer srv.Close()

	ln, err := listenFn("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return err
	}

	srv.StartBackground(ctx)

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 30 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		err := httpSrv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			errCh <- nil
			return
		}
		errCh <- err
	}()

	buildSHA := getenv("BUILD_SHA")
	if buildSHA == "" {
		buildSHA = "unknown"
	}
	ocVer := getenv("OPENCLAW_VERSION")
	if ocVer == "" {
		ocVer = "n/a"
	}
	ocFork := getenv("OPENCLAW_FORK_SHA")
	if ocFork == "" {
		ocFork = "n/a"
	}
	logger.Info(fmt.Sprintf("gateway-edge boot - listening on port %d", port), map[string]any{
		"port": port,
		"env":  envName,
		"sha":  buildSHA,
		"oc":   ocVer,
		"fork": ocFork,
		"go":   runtime.Version(),
	})

	if opts.Ready != nil {
		close(opts.Ready)
	}

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		<-errCh
		return nil
	}
}

func isSupportedGatewayEdgeInvocation(args []string) bool {
	if len(args) <= 1 {
		return true
	}
	base := filepath.Base(args[0])
	rest := args[1:]
	if (base == "node" || base == "docker-entrypoint.sh") && len(rest) == 1 && (rest[0] == "dist/gateway-edge/src/main.js" || strings.HasSuffix(rest[0], "/dist/gateway-edge/src/main.js")) {
		return true
	}
	if len(rest) == 1 && (rest[0] == "gateway-edge" || rest[0] == "dist/gateway-edge/src/main.js" || strings.HasSuffix(rest[0], "/dist/gateway-edge/src/main.js")) {
		return true
	}
	if len(rest) >= 1 && filepath.Base(rest[0]) == "docker-entrypoint.sh" {
		rest = rest[1:]
		if len(rest) == 0 {
			return true
		}
	}
	if len(rest) == 2 && filepath.Base(rest[0]) == "node" && (rest[1] == "dist/gateway-edge/src/main.js" || strings.HasSuffix(rest[1], "/dist/gateway-edge/src/main.js")) {
		return true
	}
	return false
}

func main() {
	if !isSupportedGatewayEdgeInvocation(os.Args) {
		fmt.Fprintf(os.Stderr, "unsupported gateway-edge arguments: %v\n", os.Args[1:])
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := Run(ctx, Options{}); err != nil {
		os.Exit(1)
	}
}
