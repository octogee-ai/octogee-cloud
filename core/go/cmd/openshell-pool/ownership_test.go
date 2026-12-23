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
	owner, release, err := ownController(ctx, ctx, opts)
	requireOK(t, err)
	defer release()
	init, stop := context.WithTimeout(owner, time.Minute)
	defer stop()
	certs := httptest.NewTLSServer(nil)
	defer certs.Close()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	requireOK(t, err)
	defer listener.Close()
	drained := make(chan struct{})
	killed := make(chan error, 1)
	err = serve(owner, &http.Server{TLSConfig: certs.TLS.Clone()}, listener, func(work context.Context) {
		var ok bool
		killErr := admin.QueryRow(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name=$1 AND datname=current_database() AND usename=current_user", opts.RuntimeParams["application_name"]).Scan(&ok)
		if killErr == nil && !ok {
			killErr = errors.New("session stayed alive")
		}
		killed <- killErr
		<-work.Done()
		close(drained)
	}, time.Second, nil, nil)
	requireOK(t, <-killed)
	select {
	case <-drained:
	default:
		t.Fatal("still dispatching")
	}
	if !errors.Is(err, errOwnershipLost) || !errors.Is(context.Cause(init), errOwnershipLost) {
		t.Fatalf("serve %v init %v", err, context.Cause(init))
	}
	if err := serve(owner, nil, nil, nil, time.Second, nil, nil); !errors.Is(err, errOwnershipLost) {
		t.Fatal(err)
	}
}
