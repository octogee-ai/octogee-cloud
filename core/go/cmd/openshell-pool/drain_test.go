package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestShutdownDrainsInFlightHandler(t *testing.T) {
	// Use the test TLS root and client on a listener owned by the controller.
	certs := httptest.NewTLSServer(nil)
	defer certs.Close()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	started := make(chan struct{})
	queueStopped := make(chan struct{})
	draining := make(chan struct{})
	server := &http.Server{TLSConfig: certs.TLS.Clone(), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-draining
		select {
		case <-queueStopped:
		case <-time.After(time.Second):
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		if r.Context().Err() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	server.RegisterOnShutdown(func() { close(draining) })
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, server, listener, func(work context.Context) { <-work.Done(); close(queueStopped) }, nil, nil)
	}()
	status := make(chan int, 1)
	client := certs.Client()
	client.Timeout = 5 * time.Second
	go func() {
		res, e := client.Get("https://" + listener.Addr().String())
		if e != nil {
			status <- 0
			return
		}
		res.Body.Close()
		status <- res.StatusCode
	}()
	select {
	case <-started:
	case code := <-status:
		t.Fatalf("request failed before drain: %d", code)
	}
	stop()
	if code := <-status; code != http.StatusNoContent {
		t.Errorf("active request cancelled during drain: %d", code)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
