package exporter

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

type Options struct {
	Port               int
	Dir                string
	OpenClawDir        string
	Now                func() int64
	ReadHeartbeats     func(string) []heartbeat.RunnerHeartbeat
	RenderHeartbeats   func([]heartbeat.RunnerHeartbeat, int64) string
	ReadSystemConfig   func(string) sysconfig.ObservedStatus
	RenderSystemConfig func(sysconfig.ObservedStatus, int64) string
	Warn               func(string)
}

func NewHandler(opts Options) http.Handler {
	dir := opts.Dir
	if dir == "" {
		dir = heartbeat.DefaultHeartbeatDir(os.LookupEnv)
	}
	now := opts.Now
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	readHB := opts.ReadHeartbeats
	if readHB == nil {
		readHB = heartbeat.ReadHeartbeats
	}
	renderHB := opts.RenderHeartbeats
	if renderHB == nil {
		renderHB = func(hbs []heartbeat.RunnerHeartbeat, ts int64) string {
			return heartbeat.RenderPrometheus(hbs, ts, heartbeat.DefaultStaleMs)
		}
	}
	readSC := opts.ReadSystemConfig
	if readSC == nil {
		readSC = sysconfig.ReadStatus
	}
	renderSC := opts.RenderSystemConfig
	if renderSC == nil {
		renderSC = sysconfig.RenderMetrics
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqURL := r.URL.Path
		if r.URL.RawQuery != "" {
			reqURL += "?" + r.URL.RawQuery
		}
		if reqURL == "/healthz" {
			w.Header().Set("content-type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
			return
		}
		if reqURL == "/metrics" {
			observedAt := now()
			configDir := opts.OpenClawDir
			if configDir == "" {
				configDir = sysconfig.OpenClawDir(os.Getenv)
			}
			status := readSC(configDir)
			body := renderHB(readHB(dir), observedAt) + renderSC(status, observedAt)
			w.Header().Set("content-type", "text/plain; version=0.0.4")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(body))
			return
		}
		w.Header().Set("content-type", "text/plain")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("not found"))
	})
}

func Run(_ []string) int {
	port := 9092
	if raw, ok := os.LookupEnv("OCTOGEE_RUNNER_METRICS_PORT"); ok {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[runner-metrics-exporter] invalid port %q: %v\n", raw, err)
			return 1
		}
		port = parsed
	}
	dir := heartbeat.DefaultHeartbeatDir(os.LookupEnv)
	logger := servicelogger.New("runner-metrics-exporter")

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		fmt.Fprintf(os.Stderr, "[runner-metrics-exporter] listen failed: %v\n", err)
		return 1
	}

	logger.Warn(fmt.Sprintf("[runner-metrics-exporter] listening on :%d (heartbeats: %s)", port, dir))

	srv := &http.Server{
		Handler:           NewHandler(Options{Dir: dir}),
		ReadHeaderTimeout: 10 * time.Second,
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()

	select {
	case <-sigCh:
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		return 0
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return 0
		}
		fmt.Fprintf(os.Stderr, "[runner-metrics-exporter] server error: %v\n", err)
		return 1
	}
}
