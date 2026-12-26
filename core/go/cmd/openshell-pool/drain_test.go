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
	requireOK(t, err)
	defer listener.Close()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	started := make(chan struct{})
	queueStopped := make(chan struct{})
	draining := make(chan struct{})
	server := &http.Server{TLSConfig: certs.TLS.Clone(), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-draining:
		case <-time.After(2 * time.Second):
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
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
		done <- serve(ctx, server, listener, func(work context.Context) { <-work.Done(); close(queueStopped) }, time.Second, nil, nil)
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
	select {
	case err := <-done:
		requireOK(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("server did not finish draining")
	}
}

type stallCloseListener struct {
	net.Listener
	release <-chan struct{}
	closing chan struct{}
}
type stallCloseConn struct {
	net.Conn
	owner stallCloseListener
}

func (l stallCloseListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return stallCloseConn{c, l}, nil
}
func (c stallCloseConn) Close() error {
	select {
	case c.owner.closing <- struct{}{}:
	default:
	}
	<-c.owner.release
	return c.Conn.Close()
}

func TestForcedShutdownWaitsForHandlerCleanup(t *testing.T) {
	forcedShutdown(t, false, nil)
}

func TestIdleTLSCloseCannotDelayActiveCancellation(t *testing.T) {
	forcedShutdown(t, true, nil)
}

func forcedShutdown(t *testing.T, idle bool, guard func(*http.Server) func()) error {
	t.Helper()
	certs := httptest.NewTLSServer(nil)
	defer certs.Close()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	requireOK(t, err)
	defer listener.Close()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	started := make(chan struct{})
	unstall := make(chan struct{})
	defer func() {
		select {
		case <-unstall:
		default:
			close(unstall)
		}
	}()
	closing := make(chan struct{}, 1)
	listener = stallCloseListener{listener, unstall, closing}
	cleaning := make(chan struct{})
	release := make(chan struct{})
	server := &http.Server{TLSConfig: certs.TLS.Clone(), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/idle" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		close(started)
		<-r.Context().Done()
		close(cleaning)
		<-release
	})}
	if guard != nil {
		defer guard(server)()
	}
	ready := make(chan struct{}, 1)
	server.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateIdle {
			select {
			case ready <- struct{}{}:
			default:
			}
		}
	}
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, server, listener, func(work context.Context) { <-work.Done() }, 50*time.Millisecond, nil, nil)
	}()
	client := certs.Client()
	client.Timeout = 5 * time.Second
	go func() {
		res, err := client.Get("https://" + listener.Addr().String())
		if err == nil {
			res.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("handler did not start")
	}
	if idle {
		// The first HTTP/1 request is still active, so this second TLS
		// connection is idle when Shutdown enters closeIdleConns.
		res, err := client.Get("https://" + listener.Addr().String() + "/idle")
		if err != nil {
			close(release)
			t.Fatal(err)
		}
		res.Body.Close()
		select {
		case <-ready:
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatal("connection never became idle")
		}
	}
	stop()
	select {
	case <-cleaning:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("handler did not receive cancellation")
	}
	select {
	case <-closing:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("transport close was not exercised")
	}
	close(unstall)
	select {
	case <-done:
		close(release)
		t.Fatal("server returned during active cleanup")
	case <-time.After(80 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("missing forced drain error")
		}
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown failed to finish")
		return nil
	}
}
