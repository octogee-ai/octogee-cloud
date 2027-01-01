package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	service "github.com/octogee-ai/octogee-cloud/core/go/openshellservice"
	worker "github.com/octogee-ai/octogee-cloud/core/go/openshellworker"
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

func ownershipFixture(t *testing.T) (*pgxpool.Config, *pgx.Conn) {
	t.Helper()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	opts, err := pgxpool.ParseConfig(dsn)
	requireOK(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	admin, err := pgx.ConnectConfig(ctx, opts.ConnConfig.Copy())
	requireOK(t, err)
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	// The controller's own locks and schema are shared by the whole database.
	_, err = admin.Exec(ctx, "SELECT pg_advisory_lock(1629,1630)")
	requireOK(t, err)
	_, err = admin.Exec(ctx, "CREATE SCHEMA openshell_test")
	requireOK(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP SCHEMA openshell_test CASCADE"); err != nil {
			t.Error(err)
		}
	})
	return opts, admin
}

func TestControllerOwnershipThroughDrain(t *testing.T) {
	opts, _ := ownershipFixture(t)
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
	opts, admin := ownershipFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	opts.ConnConfig.RuntimeParams["application_name"] = "ownership-" + time.Now().Format("150405.000000000")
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
		requireOK(t, admin.QueryRow(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name=$1 AND datname=current_database() AND usename=current_user", opts.ConnConfig.RuntimeParams["application_name"]).Scan(&ok))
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

func TestTakeoverBeforeHeartbeatFencesOldController(t *testing.T) {
	opts, admin := ownershipFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	next := opts.Copy()
	owner, release, err := ownControllerWithHeartbeat(ctx, ctx, opts, time.Hour)
	requireOK(t, err)
	defer release()
	// Observe both the queue claim and the periodic sweep without sleeping
	// through a polling interval.
	type dispatchKey struct{}
	rejected := make(chan struct{}, 2)
	check := opts.PrepareConn
	opts.PrepareConn = func(ctx context.Context, conn *pgx.Conn) (bool, error) {
		ok, err := check(ctx, conn)
		if ctx.Value(dispatchKey{}) != nil && errors.Is(err, errOwnershipLost) {
			select {
			case rejected <- struct{}{}:
			default:
			}
		}
		return ok, err
	}
	db, err := pgxpool.NewWithConfig(ctx, opts)
	requireOK(t, err)
	defer db.Close()
	routes := map[string]worker.Config{"node": {Realm: "realm", Binary: "/bin/false", Gateway: "openshell", Endpoint: "https://worker.invalid:17670", ClientTLSDir: "/unused", AdminSubject: "admin", AdminRole: "admin", IdentityProvider: "mtls", SentinelName: "inventory-sentinel", SentinelID: "marker"}}
	old, err := service.New(ctx, db, routes)
	requireOK(t, err)
	slot := pool.Resources{MilliCPU: 500, MemoryMiB: 1024, Tasks: 512, Slots: 1, DiskMiB: 512, Inodes: 5000}
	for _, cmd := range []pool.Command{
		{Op: "configure", Resources: slot},
		{Op: "register", WorkerID: "node", Realm: "realm", Region: "test", Resources: slot},
		{Op: "reserve", PlacementID: "p0", TenantID: "owner", BuilderID: "builder", AgentID: "agent", GatewayID: "shared-a", Epoch: 1, Region: "test", Resources: slot},
	} {
		_, err := old.Command(ctx, cmd)
		requireOK(t, err)
	}
	// Hold an in-flight operation while only the ownership session dies.
	tx, err := db.Begin(ctx)
	requireOK(t, err)
	defer tx.Rollback(context.Background())
	var killed, free bool
	requireOK(t, admin.QueryRow(ctx, "SELECT pg_terminate_backend(pid,3000) FROM openshell_test.controller_owner").Scan(&killed))
	requireOK(t, admin.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(1627,3)").Scan(&free))
	if !killed || free {
		t.Fatal("operation did not retain ownership through commit")
	}
	if err := db.Ping(ctx); !errors.Is(err, errOwnershipLost) {
		t.Fatal("ready without live owner", err)
	}
	requireOK(t, tx.Commit(ctx))
	_, releaseNext, err := ownController(ctx, ctx, next)
	requireOK(t, err)
	defer releaseNext()
	replacement, err := pgxpool.NewWithConfig(ctx, next)
	requireOK(t, err)
	defer replacement.Close()
	requireOK(t, replacement.Ping(ctx))
	if owner.Err() != nil {
		t.Fatal("heartbeat already observed loss")
	}
	if _, err := old.Command(owner, pool.Command{Op: "drain", WorkerID: "node", Realm: "realm"}); !errors.Is(err, errOwnershipLost) {
		t.Fatal("stale command", err)
	}
	if err := old.Reconcile(owner, "p0"); !errors.Is(err, errOwnershipLost) {
		t.Fatal("stale provider admission", err)
	}
	if _, err := old.Inspect(owner, "p0"); !errors.Is(err, errOwnershipLost) {
		t.Fatal("stale read", err)
	}
	dispatch, halt := context.WithCancel(context.WithValue(owner, dispatchKey{}, true))
	stopped := make(chan struct{})
	go func() { defer close(stopped); old.RunOwned(dispatch, ownership(owner)) }()
	defer func() { halt(); <-stopped }()
	for range 2 {
		select {
		case <-rejected:
		case <-ctx.Done():
			t.Fatal("stale dispatcher was not fenced")
		}
	}
	var untouched bool
	requireOK(t, replacement.QueryRow(ctx, `SELECT body->>'phase'='reserved' AND retry_after='-infinity'
 AND NOT EXISTS(SELECT FROM openshell_test.provider_writes)
 FROM openshell_test.placements WHERE id='p0'`).Scan(&untouched))
	if !untouched {
		t.Fatal("stale dispatcher changed placement")
	}

}
