package main

import (
	"context"
	"github.com/jackc/pgx/v5"
	"os"
	"path/filepath"
	"testing"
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
