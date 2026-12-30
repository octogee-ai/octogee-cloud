package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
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
	StandbyReady          chan<- struct{}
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
	syncProcessEnv := opts.Getenv == nil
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

	port := 3001
	if rawPort := strings.TrimSpace(getenv("PORT")); rawPort != "" {
		p, err := strconv.Atoi(rawPort)
		if err != nil || p <= 0 || p > 65535 {
			return fmt.Errorf("invalid PORT %q", rawPort)
		}
		port = p
	}

	if strings.EqualFold(strings.TrimSpace(getenv("OCTOGEE_WARM_STANDBY")), "true") {
		claimStatePath := resolveEdgeClaimStatePath(getenv)
		persisted, err := loadPersistedEdgeClaim(claimStatePath)
		if err != nil {
			logger.Error(fmt.Sprintf("FATAL: %s", err.Error()), map[string]any{"path": claimStatePath})
			return err
		}
		var claimReq *ClaimEdgeRequest
		if persisted != nil {
			logger.Info("resuming gateway-edge from persisted standby claim", map[string]any{
				"gatewayId":  persisted.GatewayID,
				"revisionId": persisted.RevisionID,
			})
			claimReq = persisted
		} else {
			var claimed bool
			claimReq, claimed, err = runEdgeStandby(ctx, port, getenv, listenFn, logger, opts.StandbyReady, claimStatePath)
			if err != nil {
				return err
			}
			if !claimed {
				return nil
			}
		}
		getenv = overlayClaimedEdgeEnv(getenv, claimReq, syncProcessEnv)
	}

	envName := resolveEnvName(getenv)
	isProd := envName != "development" && envName != "local" && envName != "test"
	if missing := server.ValidateRequiredEnv(getenv, isProd); len(missing) > 0 {
		msg := fmt.Sprintf("FATAL: required gateway-edge env unset: %s", strings.Join(missing, ", "))
		logger.Error(msg, map[string]any{"missing": missing})
		return errors.New(msg)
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
		ReadTimeout:       300 * time.Second,
		IdleTimeout:       75 * time.Second,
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
		drainTimeout := 15 * time.Second
		if raw := strings.TrimSpace(getenv("SHUTDOWN_DRAIN_TIMEOUT_SECONDS")); raw != "" {
			if secs, parseErr := strconv.Atoi(raw); parseErr == nil && secs > 0 && secs <= 60 {
				drainTimeout = time.Duration(secs) * time.Second
			}
		}
		srv.BeginDrain()
		shutCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
		defer cancel()
		wsDone := make(chan struct{})
		go func() {
			srv.Drain(shutCtx)
			close(wsDone)
		}()
		_ = httpSrv.Shutdown(shutCtx)
		<-wsDone
		<-errCh
		return nil
	}
}

func main() {
	if len(os.Args) > 1 {
		fmt.Fprintf(os.Stderr, "unsupported gateway-edge arguments: %v\n", os.Args[1:])
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := Run(ctx, Options{}); err != nil {
		os.Exit(1)
	}
}
