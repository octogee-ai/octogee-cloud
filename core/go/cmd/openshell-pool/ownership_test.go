package main

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSharedVolumeCannotRemoveActiveSnapshots(t *testing.T) {
	tmp := t.TempDir()
	owner, err := ownSnapshots(tmp)
	requireOK(t, err)
	defer owner.Close()
	root, err := freshSnapshots(tmp)
	requireOK(t, err)
	path := filepath.Join(root, "tls.key")
	requireOK(t, os.WriteFile(path, []byte("fixture"), 0600))
	t.Setenv("POD_IP", "10.117.1.5")
	if err := runController(t.Context(), "missing", tmp); err == nil {
		t.Fatal("accepted invalid configuration")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "fixture" {
		t.Fatal("removed active snapshot", err)
	}
}

func TestControllerOwnershipThroughDrain(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	opts, err := pgx.ParseConfig(dsn)
	requireOK(t, err)
	delete(opts.RuntimeParams, "pool_max_conns")
	ctx := t.Context()
	parent, stop := context.WithCancel(ctx)
	defer stop()
	dispatch, release, err := ownController(ctx, parent, opts)
	requireOK(t, err)
	defer release()
	started := make(chan struct{})
	finish := make(chan struct{})
	done := make(chan struct{})
	go func() { defer close(done); close(started); <-dispatch.Done(); <-finish }()
	<-started
	stop()
	<-dispatch.Done()
	_, other, err := ownController(ctx, ctx, opts)
	close(finish)
	<-done
	if err == nil {
		other()
		t.Fatal("another controller acquired ownership while draining")
	}
	release()
	_, other, err = ownController(ctx, ctx, opts)
	requireOK(t, err)
	other()
}

func TestOwnershipLossStopsController(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	opts, err := pgx.ParseConfig(dsn)
	requireOK(t, err)
	delete(opts.RuntimeParams, "pool_max_conns")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	admin, err := pgx.ConnectConfig(ctx, opts.Copy())
	requireOK(t, err)
	defer admin.Close(context.Background())
	opts.RuntimeParams["application_name"] = "ownership-" + time.Now().Format("150405.000000000")
	for _, drain := range []bool{false, true} {
		parent, stop := context.WithCancel(ctx)
		defer stop()
		owner, release, err := ownController(ctx, parent, opts)
		requireOK(t, err)
		defer release()
		init, finish := context.WithCancel(owner)
		defer finish()
		certs := httptest.NewTLSServer(nil)
		defer certs.Close()
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		requireOK(t, err)
		defer listener.Close()
		started, cleaned := make(chan struct{}), make(chan struct{})
		server := &http.Server{TLSConfig: certs.TLS.Clone(), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			close(cleaned)
		})}
		done := make(chan error, 1)
		go func() {
			done <- serve(owner, server, listener, func(c context.Context) { <-c.Done() }, 6*time.Second, nil, nil)
		}()
		go func() {
			if res, e := certs.Client().Get("https://" + listener.Addr().String()); e == nil {
				res.Body.Close()
			}
		}()
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if drain {
			stop()
			<-owner.Done()
		}
		var ok bool
		requireOK(t, admin.QueryRow(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name=$1 AND datname=current_database() AND usename=current_user", opts.RuntimeParams["application_name"]).Scan(&ok))
		if !ok {
			t.Fatal("session stayed alive")
		}
		select {
		case <-cleaned:
		case <-time.After(4 * time.Second):
			t.Fatal("handler continued after ownership loss")
		}
		if !errors.Is(context.Cause(ownership(owner)), errOwnershipLost) {
			t.Fatal("unexpected handler cancellation")
		}
		_, other, e := ownController(ctx, ctx, opts)
		requireOK(t, e)
		other()
		select {
		case e := <-done:
			if !errors.Is(e, errOwnershipLost) {
				t.Fatal(e)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if e := serve(owner, nil, nil, nil, time.Second, nil, nil); !errors.Is(e, errOwnershipLost) {
			t.Fatal(e)
		}
		if !drain && !errors.Is(context.Cause(init), errOwnershipLost) {
			t.Fatal("startup missed ownership loss")
		}
	}
}
