package exporter

import (
	"net/http"
	"os"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/heartbeat"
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
