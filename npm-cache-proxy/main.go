package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

func envOrDefault(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

func resolvePort(raw string) (int, error) {
	port, err := strconv.Atoi(raw)
	if err != nil || port <= 0 || port > 65535 {
		return 0, fmt.Errorf("invalid PORT: %s", raw)
	}
	return port, nil
}

func main() {
	logger := NewServiceLogger("npm-cache-proxy", os.Stdout, os.Stderr)

	port, err := resolvePort(envOrDefault("PORT", "3005"))
	if err != nil {
		logger.Fatal(err.Error(), nil)
		os.Exit(1)
	}
	namespace := envOrDefault("K8S_NAMESPACE", "octogee")
	apiURL := envOrDefault("OCTOGEE_API_URL", fmt.Sprintf("http://octogee-api.%s.svc.cluster.local:3001", namespace))
	upstreamRegistryURL := os.Getenv("NPM_CACHE_UPSTREAM_REGISTRY_URL")
	if upstreamRegistryURL == "" {
		logger.Fatal("NPM_CACHE_UPSTREAM_REGISTRY_URL is required", nil)
		os.Exit(1)
	}

	sharedTransport := http.DefaultTransport.(*http.Transport).Clone()
	sharedTransport.MaxIdleConns = 256
	sharedTransport.MaxIdleConnsPerHost = 128
	sharedTransport.IdleConnTimeout = 90 * time.Second
	sharedTransport.ResponseHeaderTimeout = 30 * time.Second
	sharedClient := &http.Client{Transport: sharedTransport}
	authorizer := NewCapabilityAuthorizer(apiURL, os.Getenv("OCTOGEE_API_SA_TOKEN_PATH"), sharedClient)
	tokenProvider := NewArtifactTokenProvider(sharedClient)

	handler, err := NewNpmCacheProxyHandler(ProxyConfig{
		AuthorizeCapability:         authorizer.Authorize,
		ArtifactRegistryAccessToken: tokenProvider.Token,
		UpstreamRegistryURL:         upstreamRegistryURL,
		UpstreamDo:                  sharedClient.Do,
		ReportEvent: func(event NpmCacheProxyEvent) {
			logger.Info("npm-cache-proxy request", event.fields())
		},
	})
	if err != nil {
		logger.Fatal(err.Error(), nil)
		os.Exit(1)
	}

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", port),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       75 * time.Second,
	}

	logger.Info("npm-cache-proxy boot", map[string]any{
		"port":      port,
		"namespace": namespace,
		"sha":       envOrDefault("BUILD_SHA", "unknown"),
	})

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		if err != nil {
			logger.Fatal("npm-cache-proxy server error", map[string]any{"error": err.Error()})
			os.Exit(1)
		}
	case <-sigCh:
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
}
