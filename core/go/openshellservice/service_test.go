package openshellservice

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
	worker "github.com/octogee-ai/octogee-cloud/core/go/openshellworker"
)

func (s *Service) mustCommand(t testing.TB, ctx context.Context, c pool.Command) {
	t.Helper()
	_, err := s.Command(ctx, c)
	requireOK(t, err)
}

func (s *Service) mustExec(t testing.TB, ctx context.Context, sql string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}

// A server allows 100 connections by default, and each test uses several.
func TestMain(m *testing.M) {
	flag.Parse()
	parallel := flag.Lookup("test.parallel").Value
	if n, err := strconv.Atoi(parallel.String()); err == nil && n > 8 {
		if err := parallel.Set("8"); err != nil {
			panic(err)
		}
	}
	m.Run()
}

// Production SQL names the schema openshell_test and takes advisory locks that
// span the database. fixtureWriter sends both to one test's own schema, in the
// two messages that carry SQL. Each replacement keeps its length, so messages
// keep their framing. An incomplete message waits for the rest of it.
type fixtureWriter struct {
	io.Writer
	schema  string
	pending []byte
}

func (w *fixtureWriter) Write(b []byte) (int, error) {
	w.pending = append(w.pending, b...)
	var ready []byte
	for {
		// Startup messages have no type byte. They begin with their length,
		// whose first byte is zero.
		header := 1
		if len(w.pending) > 0 && w.pending[0] == 0 {
			header = 0
		}
		if len(w.pending) < header+4 {
			break
		}
		size := header + int(binary.BigEndian.Uint32(w.pending[header:]))
		if len(w.pending) < size {
			break
		}
		message := w.pending[:size]
		if kind := message[0]; kind == 'Q' || kind == 'P' {
			message = bytes.ReplaceAll(message, []byte("openshell_test"), []byte(w.schema))
			message = bytes.ReplaceAll(message, []byte("hashtextextended("), []byte(w.schema+".h("))
		}
		ready = append(ready, message...)
		w.pending = w.pending[size:]
	}
	if len(ready) > 0 {
		if _, err := w.Writer.Write(ready); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

func TestFixtureWriterRewritesOnlySQL(t *testing.T) {
	const schema, text = "os_abcdefghijk", "hashtextextended('openshell_test')"
	const rewritten = schema + ".h('" + schema + "')"
	messages := func(sql string) []byte {
		var out []byte
		for _, m := range []pgproto3.FrontendMessage{
			&pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersion30, Parameters: map[string]string{"database": text}},
			&pgproto3.Query{String: sql},
			&pgproto3.Parse{Name: "s", Query: sql},
			&pgproto3.Bind{PreparedStatement: "s", Parameters: [][]byte{[]byte(text)}},
			&pgproto3.Sync{},
		} {
			var err error
			out, err = m.Encode(out)
			requireOK(t, err)
		}
		return out
	}
	sent, want := messages(text), messages(rewritten)
	for _, size := range []int{1, 7, len(sent)} {
		var got bytes.Buffer
		w := &fixtureWriter{Writer: &got, schema: schema}
		for part := range slices.Chunk(sent, size) {
			if n, err := w.Write(part); n != len(part) || err != nil {
				t.Fatal(n, err)
			}
		}
		if !bytes.Equal(got.Bytes(), want) {
			t.Errorf("writes of %d bytes sent %q, want %q", size, got.Bytes(), want)
		}
	}
}

// fixture gives a test its own schema on a disposable database. Core CI uses
// an unprivileged owner without CREATEDB. Pools made from the service's
// configuration reach the same schema.
func fixture(t testing.TB) *Service {
	t.Helper()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set OCTOGEE_TEST_POSTGRES_DSN to a disposable Postgres database")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dsn)
	requireOK(t, err)
	cfg.MaxConns = 4
	schema := "os_" + strings.ToLower(rand.Text()[:11])
	cfg.ConnConfig.BuildFrontend = func(r io.Reader, w io.Writer) *pgproto3.Frontend {
		return pgproto3.NewFrontend(r, &fixtureWriter{Writer: w, schema: schema})
	}
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	requireOK(t, err)
	t.Cleanup(db.Close)
	if _, err = db.Exec(ctx, `CREATE SCHEMA openshell_test;
 CREATE FUNCTION openshell_test.h(text, bigint) RETURNS bigint LANGUAGE sql IMMUTABLE
 AS $$ SELECT pg_catalog.hashtextextended ('openshell_test' || $1, $2) & 9223372036854775807 $$`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(ctx, "DROP SCHEMA openshell_test CASCADE"); err != nil {
			t.Error(err)
		}
	})
	s, err := New(ctx, db, testRoutes())
	requireOK(t, err)
	return s
}

func testRoutes() map[string]worker.Config {
	return map[string]worker.Config{"node": {Realm: "realm", Binary: "/bin/false", Gateway: "openshell", Endpoint: "https://worker.invalid:17670", ClientTLSDir: "/unused", AdminSubject: "admin", AdminRole: "admin", IdentityProvider: "mtls", SentinelName: "inventory-sentinel", SentinelID: "marker"}}
}

var slot = pool.Resources{MilliCPU: 500, MemoryMiB: 1024, Tasks: 512, Slots: 1, DiskMiB: 512, Inodes: 5000}

func request(i int) pool.Command {
	id := fmt.Sprintf("p%d", i)
	return pool.Command{Op: "reserve", PlacementID: id, TenantID: "owner", BuilderID: "builder", AgentID: "agent-" + id, GatewayID: "shared-a", Epoch: 1, Region: "test", Resources: slot}
}

func configured(t testing.TB) *Service {
	t.Helper()
	s := fixture(t)
	for _, cmd := range []pool.Command{{Op: "configure", Resources: slot}, {Op: "register", Resources: slot, Region: "test", WorkerID: "node", Realm: "realm"}} {
		s.mustCommand(t, context.Background(), cmd)
	}
	return s
}

func TestConcurrentReservationAndOfflineWorker(t *testing.T) {
	t.Parallel()
	s := configured(t)
	ctx := t.Context()
	winner := make(chan *pool.Placement, 16)
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			r, err := s.Command(ctx, request(i))
			if err == nil {
				winner <- r.Placement
			} else if !errors.Is(err, pool.ErrCapacity) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(winner) != 1 {
		t.Fatalf("%d admissions", len(winner))
	}
	p := <-winner
	if err := s.Reconcile(ctx, p.PlacementID); err == nil {
		t.Fatal("offline worker confirmed")
	}
	cmd := pool.Command{Op: "confirm", PlacementID: p.PlacementID, WorkerID: p.WorkerID, Realm: p.Realm, Epoch: p.Epoch, WorkspaceID: "injected"}
	if _, err := s.Command(ctx, cmd); !errors.Is(err, pool.ErrInvalid) {
		t.Fatal("controller can confirm without a worker", err)
	}
	st, err := s.Inspect(ctx, p.PlacementID)
	if err != nil || st.Placement.Phase != "reserved" || st.Placement.WorkspaceID != "" {
		t.Fatal("forbidden confirmation changed placement", st, err)
	}
	cmd.Op, cmd.WorkspaceID = "release", ""
	s.mustCommand(t, ctx, cmd)
	if err := s.Reconcile(ctx, p.PlacementID); err == nil {
		t.Fatal("offline worker removed")
	}
	proof := pool.Receipt{ID: "receipt", WorkerID: p.WorkerID, Realm: p.Realm, PlacementID: p.PlacementID, Epoch: p.Epoch, WorkspaceName: p.WorkspaceName, VerifiedAt: time.Now(), AdminScope: true, Complete: true, Absent: true, Quiesced: true}
	if _, err := s.Verify(ctx, proof); err == nil {
		t.Fatal("receipt accepted without observed cleanup")
	}
	if _, err := s.Command(ctx, request(30)); !errors.Is(err, pool.ErrCapacity) {
		t.Fatal("lost reservation on offline worker", err)
	}
	cmd.Op, cmd.WorkspaceID = "confirm", "injected"
	if _, err := s.Command(ctx, cmd); !errors.Is(err, pool.ErrInvalid) {
		t.Fatal("controller confirmed after release", err)
	}
}

func BenchmarkReservationReplay(b *testing.B) {
	s := configured(b)
	c := request(1)
	if _, err := s.Command(b.Context(), c); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if _, err := s.Command(b.Context(), c); err != nil {
			b.Fatal(err)
		}
	}
}

func TestRouteIdentitySurvivesRestart(t *testing.T) {
	t.Parallel()
	s := configured(t)
	c := worker.Config{Realm: "realm", Binary: "/bin/false", Gateway: "openshell", Endpoint: "https://replacement.invalid:17670", ClientTLSDir: "/unused", AdminSubject: "admin", AdminRole: "admin", IdentityProvider: "mtls", SentinelName: "inventory-sentinel", SentinelID: "marker"}
	if _, err := New(t.Context(), s.db, map[string]worker.Config{"node": c}); err == nil {
		t.Fatal("rebound worker to a new endpoint")
	}
	if _, err := New(t.Context(), s.db, nil); err == nil {
		t.Fatal("lost route to registered worker")
	}
}

func TestDrainKeepsQueueAndQuarantinesHistoricalLease(t *testing.T) {
	t.Parallel()
	s := configured(t)
	ctx := t.Context()
	s.mustCommand(t, ctx, request(1))
	ids, err := s.due(ctx, 2)
	if err != nil || len(ids) != 1 {
		t.Fatal(ids, err)
	}
	if more, err := s.due(ctx, 2); err != nil || len(more) != 0 {
		t.Fatal(more, err)
	}
	r, err := s.Command(ctx, pool.Command{Op: "drain", WorkerID: "node", Realm: "realm"})
	if err != nil || r.Fenced != 1 {
		t.Fatal(r, err)
	}
	ids, err = s.due(ctx, 2)
	if err != nil || len(ids) != 1 {
		t.Fatal("cleanup must be immediately eligible", ids, err)
	}
	if _, err := s.Command(ctx, pool.Command{Op: "retire", WorkerID: "node", Realm: "realm"}); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("retired with unresolved placement", err)
	}
}

func removedPlacement(t *testing.T) (*Service, pool.Receipt, usage.Event) {
	t.Helper()
	s := processService(t)
	ctx := t.Context()
	c := request(21)
	s.mustCommand(t, ctx, c)
	requireOK(t, s.Reconcile(ctx, c.PlacementID))
	r, err := s.Command(ctx, pool.Command{Op: "release", PlacementID: c.PlacementID, WorkerID: "node", Realm: "realm", Epoch: c.Epoch})
	requireOK(t, err)
	p := r.Placement
	if err = s.Reconcile(ctx, p.PlacementID); err != nil {
		t.Fatal(err)
	}
	st, err := s.Inspect(ctx, p.PlacementID)
	if err != nil || st.RemovedAt == nil {
		t.Fatal(err)
	}
	proof := pool.Receipt{ID: "proof", WorkerID: p.WorkerID, Realm: p.Realm, PlacementID: p.PlacementID, WorkspaceID: p.WorkspaceID, WorkspaceName: p.WorkspaceName, Epoch: p.Epoch, AdminScope: true, Complete: true, Absent: true, Quiesced: true, VerifiedAt: *st.RemovedAt}
	now := awaitDBTime(t, ctx, s, time.UnixMilli(st.RemovedAt.UnixMilli()+1))
	e := usage.Event{Version: 1, Environment: "test", TenantID: p.TenantID, BuilderID: p.BuilderID, WorkerID: p.WorkerID, BootID: "boot", Sequence: 1, PlacementID: p.PlacementID, Epoch: 1, AttemptID: "a", Kind: usage.AllocationStop, UnixMS: now.UnixMilli(), MonotonicMS: now.UnixMilli() - p.ReservedAt.UnixMilli()}
	return s, proof, e
}

func awaitDBTime(t *testing.T, ctx context.Context, s *Service, target time.Time) time.Time {
	t.Helper()
	for {
		var now time.Time
		requireOK(t, s.db.QueryRow(ctx, "select clock_timestamp()").Scan(&now))
		if !now.Before(target) {
			return now
		}
		time.Sleep(time.Millisecond)
	}
}

func TestReceiptCannotInvalidateAcceptedHistory(t *testing.T) {
	t.Parallel()
	s, proof, e := removedPlacement(t)
	ctx := t.Context()
	requireOK(t, s.Collect(ctx, "node", []usage.Event{e}))
	if _, err := s.Verify(ctx, proof); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("retroactive receipt accepted", err)
	}
	proof.VerifiedAt = time.UnixMilli(e.UnixMS)
	if _, err := s.Verify(ctx, proof); err != nil {
		t.Fatal(err)
	}
	requireOK(t, s.Collect(ctx, "node", []usage.Event{e}))
}

func TestRoutePreservesAbsoluteDNS(t *testing.T) {
	t.Parallel()
	s := fixture(t)
	ctx := t.Context()
	c := testRoutes()["node"]
	c.Endpoint = "https://WORKER.invalid.:017670"
	absolute := map[string]worker.Config{"node": c}
	if _, err := New(ctx, s.db, absolute); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("changed relative route to absolute", err)
	}
	// Normalize the original absolute spelling written by a legacy controller.
	s.mustExec(t, ctx, "UPDATE openshell_test.routes SET endpoint=$1 WHERE worker='node'", c.Endpoint)
	_, err := New(ctx, s.db, absolute)
	requireOK(t, err)
	var stored string
	requireOK(t, s.db.QueryRow(ctx, "SELECT endpoint FROM openshell_test.routes WHERE worker='node'").Scan(&stored))
	if stored != "https://worker.invalid.:17670" {
		t.Fatal("lost absolute DNS binding", stored)
	}
	if _, err := New(ctx, s.db, testRoutes()); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("changed absolute route to relative", err)
	}
}

func TestRouteAuthorityUniqueAcrossSpellingsAndRestarts(t *testing.T) {
	t.Parallel()
	s := fixture(t)
	c := worker.Config{Realm: "realm", Binary: "/bin/false", Gateway: "openshell", Endpoint: "https://WORKER.invalid:017670", ClientTLSDir: "/unused", AdminSubject: "admin", AdminRole: "admin", IdentityProvider: "mtls", SentinelName: "inventory-sentinel", SentinelID: "marker"}
	if _, err := New(t.Context(), s.db, map[string]worker.Config{"node": c}); err != nil {
		t.Fatal("equivalent spelling failed", err)
	}
	cfg := s.db.Config()
	cfg.MaxConns = 5
	db, err := pgxpool.NewWithConfig(t.Context(), cfg)
	requireOK(t, err)
	defer db.Close()
	d := c
	d.Realm, d.Endpoint = "other", "https://other.invalid:17670"
	if _, err := New(t.Context(), db, map[string]worker.Config{"node": c, "second": d}); err != nil {
		t.Fatal("distinct authorities rejected", err)
	}
	d.Endpoint = "https://worker.invalid.:17670"
	if _, err := New(t.Context(), db, map[string]worker.Config{"node": c, "second": d}); !errors.Is(err, pool.ErrInvalid) {
		t.Fatal("accepted duplicate authority", err)
	}
	// Include rows persisted by an older controller, even when the old
	// route has been retired and omitted from the new configuration.
	s.mustExec(t, t.Context(), "UPDATE openshell_test.routes SET endpoint=$1 WHERE worker='node'", c.Endpoint)
	d.Realm = "replacement"
	if _, err := New(t.Context(), s.db, map[string]worker.Config{"replacement": d}); err == nil {
		t.Fatal("reused historical authority")
	}
}

func TestReceiptCoversBothDisputedStops(t *testing.T) {
	t.Parallel()
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse-%t", reverse), func(t *testing.T) {
			t.Parallel()
			s, proof, late := removedPlacement(t)
			ctx := t.Context()
			early := late
			early.UnixMS = proof.VerifiedAt.UnixMilli()
			early.MonotonicMS -= late.UnixMS - early.UnixMS
			first, second := early, late
			if reverse {
				first, second = late, early
			}
			requireOK(t, s.Collect(ctx, "node", []usage.Event{first}))
			if err := s.Collect(ctx, "node", []usage.Event{second}); !errors.Is(err, pool.ErrConflict) {
				t.Fatal(err)
			}
			if _, err := s.Verify(ctx, proof); !errors.Is(err, pool.ErrConflict) {
				t.Fatal("receipt excluded a disputed stop", err)
			}
			proof.VerifiedAt = time.UnixMilli(late.UnixMS)
			if _, err := s.Verify(ctx, proof); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReceiptCoversSubsequentDisputesAfterRestart(t *testing.T) {
	t.Parallel()
	s, proof, stop := removedPlacement(t)
	ctx := t.Context()
	requireOK(t, s.Collect(ctx, "node", []usage.Event{stop}))
	var previous int64
	for range 3 {
		previous = stop.UnixMS
		stop.UnixMS = awaitDBTime(t, ctx, s, time.UnixMilli(previous+1)).UnixMilli()
		stop.MonotonicMS += stop.UnixMS - previous
		if err := s.Collect(ctx, "node", []usage.Event{stop}); !errors.Is(err, pool.ErrConflict) {
			t.Fatal(err)
		}
	}
	restarted, err := New(ctx, s.db, testRoutes())
	requireOK(t, err)
	proof.VerifiedAt = time.UnixMilli(previous)
	if _, err := restarted.Verify(ctx, proof); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("receipt excluded the final disputed stop", err)
	}
	proof.VerifiedAt = time.UnixMilli(stop.UnixMS)
	if _, err := restarted.Verify(ctx, proof); err != nil {
		t.Fatal(err)
	}
}

func TestReceiptReadsCollectorCommitAfterLockWait(t *testing.T) {
	s, proof, late := removedPlacement(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cfg := s.db.Config()
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	requireOK(t, err)
	defer db.Close()
	verifier := &Service{db: db}
	seed := late
	seed.UnixMS = proof.VerifiedAt.UnixMilli()
	seed.MonotonicMS -= late.UnixMS - seed.UnixMS
	seed.AttemptID = "seed"
	requireOK(t, s.Collect(ctx, "node", []usage.Event{seed}))
	late.Sequence++
	_, err = raceCollector(t, ctx, s, late, func() error {
		_, err := verifier.Verify(ctx, proof)
		return err
	})
	if !errors.Is(err, pool.ErrConflict) {
		t.Fatal("verification missed a committed stop", err)
	}
}

// Pause a real collector at its source lock and wait until the transition
// blocks on its placement. Sample the database clock before releasing it.
func raceCollector(t *testing.T, ctx context.Context, s *Service, e usage.Event, transition func() error) (time.Time, error) {
	t.Helper()
	block, err := s.db.Begin(ctx)
	requireOK(t, err)
	defer block.Rollback(context.Background())
	var pid int
	requireOK(t, block.QueryRow(ctx, "SELECT pg_backend_pid() FROM openshell_test.usage_sources FOR UPDATE").Scan(&pid))
	collected := make(chan error, 1)
	go func() { collected <- s.Collect(ctx, "node", []usage.Event{e}) }()
	collector := waitingOn(t, ctx, s, pid)
	done := make(chan error, 1)
	go func() { done <- transition() }()
	waitingOn(t, ctx, s, collector)
	var beforeCommit time.Time
	requireOK(t, s.db.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&beforeCommit))
	requireOK(t, block.Commit(ctx))
	requireOK(t, <-collected)
	return beforeCommit, <-done
}

func waitingOn(t *testing.T, ctx context.Context, s *Service, pid int) int {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	t.Helper()
	for {
		var waiter int
		requireOK(t, s.db.QueryRow(ctx, `SELECT coalesce(max(pid),0) FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid))`, pid).Scan(&waiter))
		if waiter != 0 {
			return waiter
		}
		time.Sleep(time.Millisecond)
	}
}

func TestStartupWhileReserving(t *testing.T) {
	t.Parallel()
	s := configured(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	defer tx.Rollback(context.Background())
	var pid int
	requireOK(t, tx.QueryRow(ctx, "SELECT pg_backend_pid() FROM openshell_test.control WHERE singleton FOR UPDATE").Scan(&pid))
	started := make(chan error, 1)
	go func() {
		_, err := New(ctx, s.db, testRoutes())
		started <- err
	}()
	// Startup must wait without blocking the transition's placement write.
	waitingOn(t, ctx, s, pid)
	if _, err := s.transition(ctx, tx, request(1)); err != nil {
		t.Fatal(err)
	}
	requireOK(t, tx.Commit(ctx))
	requireOK(t, <-started)
}

func TestFenceWaitsForCollector(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"release", "drain", "sweep"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			s := configured(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			c := request(1)
			r, err := s.Command(ctx, c)
			requireOK(t, err)
			p := r.Placement
			e := usage.Event{Version: 1, Environment: "test", TenantID: p.TenantID, BuilderID: p.BuilderID, WorkerID: p.WorkerID, BootID: "boot", Sequence: 1, PlacementID: p.PlacementID, Epoch: 1, AttemptID: "a", Kind: usage.AllocationStart, UnixMS: p.ReservedAt.UnixMilli(), MonotonicMS: 100}
			requireOK(t, s.Collect(ctx, "node", []usage.Event{e}))
			if op == "sweep" {
				p.ExpiresAt = p.ReservedAt.Add(time.Millisecond)
				s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=$1 WHERE id=$2", p, p.PlacementID)
				awaitDBTime(t, ctx, s, p.ExpiresAt)
			}
			e.Sequence, e.Kind = 2, usage.AllocationStop
			beforeCommit, err := raceCollector(t, ctx, s, e, func() error {
				_, err := s.Command(ctx, pool.Command{Op: op, WorkerID: "node", Realm: "realm", PlacementID: c.PlacementID, Epoch: 1})
				return err
			})
			requireOK(t, err)
			st, err := s.Inspect(ctx, c.PlacementID)
			if err != nil || st.Placement.FencedAt.Before(beforeCommit) {
				t.Fatalf("fence predates collection: %v, %v, %v", st.Placement.FencedAt, beforeCommit, err)
			}
		})
	}
}

// useTestClock makes clock functions in the test's schema win over PostgreSQL's.
// It sends SQL because fixtureWriter leaves connection parameters alone.
func useTestClock(cfg *pgxpool.Config) {
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET search_path = openshell_test, pg_catalog")
		return err
	}
}

// Only this controller sees the shifted database clock. No host clock or
// global PostgreSQL setting is modified.
func shiftedClock(t *testing.T, s *Service, sample time.Time) *Service {
	t.Helper()
	ctx := t.Context()
	s.mustExec(t, ctx, fmt.Sprintf(`CREATE FUNCTION openshell_test.clock_timestamp() RETURNS timestamptz LANGUAGE SQL VOLATILE
 AS $$ SELECT '%s'::timestamptz $$`, sample.UTC().Format(time.RFC3339Nano)))
	cfg := s.db.Config()
	useTestClock(cfg)
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	requireOK(t, err)
	t.Cleanup(db.Close)
	controller, err := New(ctx, db, testRoutes())
	requireOK(t, err)
	controller.routes["node"] = s.routes["node"]
	return controller
}

type pauseCommit struct{ armed, provider bool }

func (p *pauseCommit) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if data.SQL == "SELECT pg_try_advisory_xact_lock(hashtextextended($1, $2))" {
		p.provider = true
	}
	if p.armed && p.provider && data.SQL == "commit" {
		p.armed = false
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	return ctx
}
func (*pauseCommit) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestStartupDuringRemoval(t *testing.T) {
	t.Parallel()
	s := queued(t, 1, 0)
	ctx := t.Context()
	token, _, err := s.guardWrite(ctx, "p0")
	requireOK(t, err)
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, "UPDATE openshell_test.placements SET removed_at=clock_timestamp() WHERE id='p0'")
	requireOK(t, err)
	started := make(chan error, 1)
	go func() { _, e := New(ctx, s.db, testRoutes()); started <- e }()
	waitingOn(t, ctx, s, int(tx.Conn().PgConn().PID()))
	requireOK(t, releaseToken(ctx, tx, completedWrite{id: "p0"}, token))
	requireOK(t, tx.Commit(ctx))
	requireOK(t, <-started)
}

func TestRenewalAdmissionReplyLost(t *testing.T) {
	t.Parallel()
	s := processService(t)
	c := confirmedLease(t, s)
	lost := errors.New("lost reply")
	_, err := s.guardLease(t.Context(), &c, func(ctx context.Context, token string, fn func(pgx.Tx) error) error {
		if err := s.withGuardLock(ctx, token, fn); err != nil {
			return err
		}
		return lost
	})
	if !errors.Is(err, lost) {
		t.Fatal(err)
	}
	s.mustCommand(t, t.Context(), c)
}

type cancelIntentDelete struct{ cancel context.CancelFunc }

func (c cancelIntentDelete) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(d.SQL, "DELETE FROM openshell_test.lease_intents") {
		return context.WithValue(ctx, cancelKey{}, true)
	}
	return ctx
}

type cancelKey struct{}

func (c cancelIntentDelete) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	if ctx.Value(cancelKey{}) != nil && d.Err == nil {
		c.cancel()
	}
}

func TestCanceledBeforeRenewalCommit(t *testing.T) {
	t.Parallel()
	s := processService(t)
	c := confirmedLease(t, s)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := s.db.Config()
	cfg.ConnConfig.Tracer = cancelIntentDelete{cancel}
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	requireOK(t, err)
	defer db.Close()
	other, err := New(ctx, db, testRoutes())
	requireOK(t, err)
	other.routes = s.routes
	if _, err := other.Command(ctx, c); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	s.mustCommand(t, t.Context(), c)
}

func TestGuardInsertCommitReplyLost(t *testing.T) {
	t.Parallel()
	s := queued(t, 0, 2)
	ctx := t.Context()
	lost := errors.New("lost commit response")
	_, _, err := s.guardWriteUsing(ctx, "p0", func(ctx context.Context, token string, fn func(pgx.Tx) error) error {
		if err := s.withGuardLock(ctx, token, fn); err != nil {
			return err
		}
		var exists bool
		if err := s.db.QueryRow(ctx, "SELECT EXISTS(SELECT FROM openshell_test.provider_writes WHERE token=$1::text::uuid)", token).Scan(&exists); err != nil || !exists {
			t.Fatal("guard not committed", err)
		}
		return lost
	})
	if !errors.Is(err, lost) {
		t.Fatal(err)
	}
	token, _, err := s.guardWrite(ctx, "p1")
	if err != nil || token == "" {
		t.Fatal("orphan blocked next creation", err)
	}
	requireOK(t, s.releaseWrite("p1", token))
}

func TestReservedRealmConflictDoesNotObserveExpiry(t *testing.T) {
	t.Parallel()
	s := queued(t, 0, 2)
	ctx := t.Context()
	s.routes["node"] = route{"realm", &heldCleanup{}}
	st, err := s.Inspect(ctx, "p1")
	requireOK(t, err)
	ahead := shiftedClock(t, s, st.Placement.ExpiresAt.Add(time.Second))
	token, _, err := s.guardWrite(ctx, "p0")
	requireOK(t, err)
	if err := ahead.Reconcile(ctx, "p1"); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("observed an unguarded expiry", err)
	}
	requireOK(t, s.releaseWrite("p0", token))
	requireOK(t, s.Reconcile(ctx, "p1"))
}

// Hold the guard outside the controller's connection budget.
func blockRelease(t *testing.T, s *Service, id string) (string, pgx.Tx) {
	t.Helper()
	ctx := t.Context()
	token, _, err := s.guardWrite(ctx, id)
	if err != nil || token == "" {
		t.Fatal("guard", id, err)
	}
	conn, err := pgx.ConnectConfig(ctx, s.db.Config().ConnConfig.Copy())
	requireOK(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	tx, err := conn.Begin(ctx)
	requireOK(t, err)
	_, err = tx.Exec(ctx, "SELECT FROM openshell_test.provider_writes WHERE placement=$1 FOR UPDATE", id)
	requireOK(t, err)
	return token, tx
}

func TestRenewDuringBlockedInitialReleases(t *testing.T) {
	s := queued(t, 2, 0)
	ctx := t.Context()
	cfg := s.db.Config()
	cfg.MaxConns = 4
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	requireOK(t, err)
	defer db.Close()
	s.db = db
	s.routes["node"] = route{"realm", &heldCleanup{}}
	lease := confirmedLease(t, s)
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, id := range []string{"p0", "p1"} {
		token, tx := blockRelease(t, s, id)
		defer tx.Rollback(ctx)
		wg.Go(func() {
			if err := s.releaseWrite(id, token); err != nil {
				t.Error(err)
			}
		})
		waitingOn(t, ctx, s, int(tx.Conn().PgConn().PID()))
	}
	// The sweep and renewal must finish before either deletion resumes.
	budget, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	s.retryReleases(budget)
	s.mustCommand(t, budget, lease)
}

func TestSlowReleaseRetryDoesNotBlockUnrelatedCleanup(t *testing.T) {
	t.Parallel()
	s := queued(t, 2, 1)
	ctx := t.Context()
	// Hold one removal while retrying a creation whose guard takes
	// longer than the previous per-token retry deadline to delete.
	s.mustExec(t, ctx, `CREATE FUNCTION openshell_test.delay_release() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN PERFORM pg_sleep(0.4); RETURN OLD; END $$;
 CREATE TRIGGER delay_release BEFORE DELETE ON openshell_test.provider_writes FOR EACH ROW
 WHEN (OLD.creating) EXECUTE FUNCTION openshell_test.delay_release()`)
	stop, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	var locks []pgx.Tx
	for _, id := range []string{"p0", "p2"} {
		token, tx := blockRelease(t, s, id)
		defer tx.Rollback(ctx)
		locks = append(locks, tx)
		s.releases.Store(token, completedWrite{id: id})
	}
	wg.Go(func() { s.retryReleases(stop) })
	// Neither release can complete until both are waiting, independently
	// of sync.Map iteration order.
	for _, tx := range locks {
		waitingOn(t, ctx, s, int(tx.Conn().PgConn().PID()))
	}
	requireOK(t, locks[1].Commit(ctx))
	waitQueueState(t, s, "SELECT NOT EXISTS(SELECT FROM openshell_test.provider_writes WHERE placement='p2')")
	requireOK(t, locks[0].Commit(ctx))
	wg.Wait()
}

func TestGuardCleanupRecoveredWithoutReleasingNewOwner(t *testing.T) {
	t.Parallel()
	s := queued(t, 0, 2)
	ctx := t.Context()
	token, _, err := s.guardWrite(ctx, "p0")
	if err != nil || token == "" {
		t.Fatal("missing guard", err)
	}
	// Simulate a transient database error after provider completion.
	s.mustExec(t, ctx, `ALTER TABLE openshell_test.provider_writes RENAME TO offline_writes`)
	if err := s.releaseWrite("p0", token); err == nil {
		t.Fatal("expected cleanup failure")
	}
	s.mustExec(t, ctx, `ALTER TABLE openshell_test.offline_writes RENAME TO provider_writes`)
	s.retryReleases(ctx)
	replacement, _, err := s.guardWrite(ctx, "p0")
	if err != nil || replacement == "" || replacement == token {
		t.Fatal("release was not retried", err)
	}
	requireOK(t, s.releaseWrite("p0", token))
	if other, _, err := s.guardWrite(ctx, "p1"); err != nil || other != "" {
		t.Fatal("stale release cleared new ownership", err)
	}
	requireOK(t, s.releaseWrite("p0", replacement))
}

func TestGuardAdmissionWaitsForConfirmation(t *testing.T) {
	t.Parallel()
	s := queued(t, 0, 1)
	ctx := t.Context()
	token, _, err := s.guardWrite(ctx, "p0")
	requireOK(t, err)
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	defer tx.Rollback(ctx)
	_, err = s.transition(ctx, tx, pool.Command{Op: "confirm", WorkerID: "node", Realm: "realm", Epoch: 1, PlacementID: "p0", WorkspaceID: "uid"})
	requireOK(t, err)
	requireOK(t, releaseToken(ctx, tx, completedWrite{id: "p0", workspace: "uid"}, token))
	result := make(chan error, 1)
	go func() {
		next, _, err := s.guardWrite(ctx, "p0")
		if next != "" {
			err = errors.New("admitted stale creation")
		}
		result <- err
	}()
	waitingOn(t, ctx, s, int(tx.Conn().PgConn().PID()))
	requireOK(t, tx.Commit(ctx))
	requireOK(t, <-result)
}

func TestAmbiguousConfirmationCannotReviveReservation(t *testing.T) {
	t.Parallel()
	s := processService(t)
	ctx := t.Context()
	s.mustCommand(t, ctx, request(0))
	s.mustExec(t, ctx, `CREATE OR REPLACE FUNCTION openshell_test.check_prior_lease() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'lost commit outcome' USING ERRCODE='08007'; END $$`)
	if s.Reconcile(ctx, "p0") == nil {
		t.Fatal("accepted uncertain confirmation")
	}
	other, err := New(ctx, s.db, testRoutes())
	requireOK(t, err)
	other.routes = s.routes
	if err := other.Reconcile(ctx, "p0"); !errors.Is(err, pool.ErrStale) {
		t.Fatal("revived reservation", err)
	}
	s.mustCommand(t, ctx, pool.Command{Op: "release", PlacementID: "p0", Epoch: 1, WorkerID: "node", Realm: "realm"})
	requireOK(t, s.Reconcile(ctx, "p0"))
	var count int
	requireOK(t, s.db.QueryRow(ctx, "SELECT count(*) FROM openshell_test.lease_intents").Scan(&count))
	if count != 0 {
		t.Fatal("obsolete intent", count)
	}
}

func TestAmbiguousRenewalCannotReviveRolledBackLease(t *testing.T) {
	t.Parallel()
	s := processService(t)
	ctx := t.Context()
	c := confirmedLease(t, s)
	// Simulate an expired deferred check whose rejection detail never reaches
	// the controller. The wall clock seen by the retry is before expiry.
	s.mustExec(t, ctx, `CREATE OR REPLACE FUNCTION openshell_test.check_prior_lease() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'lost commit outcome' USING ERRCODE='08007'; END $$`)
	if _, err := s.Command(ctx, c); err == nil {
		t.Fatal("accepted uncertain renewal")
	}
	s.mustExec(t, ctx, "DROP TRIGGER os_lease_commit ON openshell_test.placements")
	other, err := New(ctx, s.db, testRoutes())
	requireOK(t, err)
	other.routes = s.routes
	if _, err := other.Command(ctx, c); !errors.Is(err, pool.ErrStale) {
		t.Fatal("revived lease", err)
	}
	c.Op = "release"
	s.mustCommand(t, ctx, c)
	requireOK(t, s.Reconcile(ctx, c.PlacementID))
	var count int
	requireOK(t, s.db.QueryRow(ctx, "SELECT count(*) FROM openshell_test.lease_intents").Scan(&count))
	if count != 0 {
		t.Fatal("obsolete intent", count)
	}
}

func TestClockRollbackAfterDeferredExpiry(t *testing.T) {
	t.Parallel()
	s := queued(t, 0, 1)
	ctx := t.Context()
	// Simulate the server crossing the expiry at commit only.
	s.mustExec(t, ctx, `CREATE OR REPLACE FUNCTION openshell_test.check_prior_lease() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'expired' USING ERRCODE='OS001', DETAIL=OLD.body->>'expiresAt'; END $$`)
	c := pool.Command{Op: "confirm", WorkerID: "node", Realm: "realm", Epoch: 1, PlacementID: "p0", WorkspaceID: "uid"}
	if _, err := s.apply(ctx, c); !errors.Is(err, pool.ErrStale) {
		t.Fatal(err)
	}
	s.mustExec(t, ctx, "DROP TRIGGER os_lease_commit ON openshell_test.placements")
	if _, err := s.apply(ctx, c); !errors.Is(err, pool.ErrStale) {
		t.Fatal("revived lease", err)
	}
}

func TestServerRejectsConfirmationWhenCommitArrivesAfterExpiry(t *testing.T) {
	t.Parallel()
	s := queued(t, 0, 1)
	ctx := t.Context()
	// The transition uses a fixed, valid sample. The trigger uses
	// pg_catalog's clock, which we wait to advance past expiry.
	st, err := s.Inspect(ctx, "p0")
	requireOK(t, err)
	p := st.Placement
	p.ExpiresAt = p.ReservedAt.Add(time.Millisecond)
	s.mustExec(t, ctx, "UPDATE openshell_test.placements SET body=$1 WHERE id=$2", p, p.PlacementID)
	back := shiftedClock(t, s, p.ReservedAt.Add(time.Microsecond))
	tx, err := back.db.Begin(ctx)
	requireOK(t, err)
	defer tx.Rollback(ctx)
	if _, err := s.transition(ctx, tx, pool.Command{Op: "confirm", WorkerID: "node", Realm: "realm", Epoch: 1, PlacementID: "p0", WorkspaceID: "uid"}); err != nil {
		t.Fatal(err)
	}
	awaitDBTime(t, ctx, s, p.ExpiresAt)
	var pgErr *pgconn.PgError
	if err := tx.Commit(ctx); !errors.As(err, &pgErr) || pgErr.Code != "OS001" {
		t.Fatal("deferred lease check", err)
	}
	st, err = s.Inspect(ctx, "p0")
	if err != nil || st.Placement.Phase != "reserved" {
		t.Fatal("expired confirmation committed", err, st)
	}
}

func TestLeaseDeadlineFollowsConfirmationThroughCommit(t *testing.T) {
	s := queued(t, 0, 1)
	ctx := t.Context()
	st, err := s.Inspect(ctx, "p0")
	requireOK(t, err)
	back := shiftedClock(t, s, st.Placement.ExpiresAt.Add(-400*time.Millisecond))
	cfg := back.db.Config()
	pause := &pauseCommit{armed: true}
	cfg.ConnConfig.Tracer = pause
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	requireOK(t, err)
	defer db.Close()
	other := Service{db: db, provider: make(chan struct{}, 1), routes: map[string]route{"node": {"realm", &heldCleanup{}}}}
	if err := other.Reconcile(ctx, "p0"); err == nil || pause.armed {
		t.Fatal("commit not bounded by lease", err)
	}
	status, err := s.Inspect(ctx, "p0")
	if err != nil || status.Placement.Phase != "reserved" {
		t.Fatal(status, err)
	}
}

func TestRecheckRollbackWithdrawsOldProof(t *testing.T) {
	t.Parallel()
	s, proof, _ := removedPlacement(t)
	ctx := t.Context()
	st, err := s.Inspect(ctx, proof.PlacementID)
	requireOK(t, err)
	back := shiftedClock(t, s, st.Placement.FencedAt)
	requireOK(t, back.Recheck(ctx, proof.PlacementID, 0))
	next, err := s.Inspect(ctx, proof.PlacementID)
	if err != nil || next.RemovedAt == nil || next.RemovedAt.After(proof.VerifiedAt) {
		t.Fatal("expected clock rollback during rescan", next, err)
	}
	if _, err := s.Verify(ctx, proof); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("accepted proof issued before rescan", err)
	}
	if next.Placement.RemovalGeneration != 1 {
		t.Fatal("missing rescan generation", next)
	}
	proof.RemovalGeneration = next.Placement.RemovalGeneration
	proof.VerifiedAt = *next.RemovedAt
	for range 2 {
		if _, err := s.Verify(ctx, proof); err != nil {
			t.Fatal("current proof or replay rejected", err)
		}
	}
	proof.RemovalGeneration--
	if _, err := s.Verify(ctx, proof); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("replayed a different generation", err)
	}
}

func TestRecheckGenerationExhaustion(t *testing.T) {
	t.Parallel()
	s, proof, _ := removedPlacement(t)
	ctx := t.Context()
	if _, err := s.db.Exec(ctx, `UPDATE openshell_test.placements SET body=jsonb_set(body,'{removalGeneration}','9223372036854775807') WHERE id=$1`, proof.PlacementID); err != nil {
		t.Fatal(err)
	}
	if err := s.Recheck(ctx, proof.PlacementID, 9223372036854775807); !errors.Is(err, pool.ErrStale) {
		t.Fatal("generation overflow", err)
	}
	st, err := s.Inspect(ctx, proof.PlacementID)
	if err != nil || st.RemovedAt == nil || st.Placement.RemovalGeneration != 9223372036854775807 {
		t.Fatal("changed exhausted generation", st, err)
	}
}

func TestCommittedStartCannotBeBackdated(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"release", "drain"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			s := configured(t)
			ctx := t.Context()
			r, err := s.Command(ctx, request(1))
			requireOK(t, err)
			p := r.Placement
			at := awaitDBTime(t, ctx, s, time.UnixMilli(p.ReservedAt.UnixMilli()+2))
			start := usage.Event{Version: 1, Environment: "test", TenantID: p.TenantID, BuilderID: p.BuilderID, WorkerID: p.WorkerID, BootID: "boot", Sequence: 1, PlacementID: p.PlacementID, Epoch: 1, AttemptID: "a", Kind: usage.AllocationStart, UnixMS: at.UnixMilli(), MonotonicMS: 100}
			requireOK(t, s.Collect(ctx, p.WorkerID, []usage.Event{start}))
			if op == "drain" {
				// Simulate the first startup over an earlier TEST journal.
				s.mustExec(t, ctx, "DROP TABLE openshell_test.usage_clock")
				if _, err := New(ctx, s.db, testRoutes()); err != nil {
					t.Fatal(err)
				}
			}
			back := shiftedClock(t, s, p.ReservedAt.Add(time.Microsecond))
			c := pool.Command{Op: op, WorkerID: p.WorkerID, Realm: p.Realm, PlacementID: p.PlacementID, Epoch: p.Epoch}
			if _, err := back.Command(ctx, c); !errors.Is(err, pool.ErrStale) {
				t.Fatal("accepted backdated fence", err)
			}
			if _, err := s.Command(ctx, c); err != nil {
				t.Fatal("failed to fence after recovery", err)
			}
			if err := s.Collect(ctx, p.WorkerID, []usage.Event{start}); err != nil {
				t.Fatal("lost exact start replay", err)
			}
		})
	}
}

func TestExpiredObservationBlockedByControlLock(t *testing.T) {
	s := processService(t)
	ctx := t.Context()
	c := confirmedLease(t, s)
	ahead := shiftedClock(t, s, c.ExpiresAt.Add(time.Second))
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	var wg sync.WaitGroup
	defer func() { _ = tx.Rollback(ctx); wg.Wait() }()
	_, err = tx.Exec(ctx, "SELECT FROM openshell_test.control FOR UPDATE")
	requireOK(t, err)
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	wg.Go(func() { _, e := ahead.Command(attempt, c); done <- e })
	waitingOn(t, ctx, s, int(tx.Conn().PgConn().PID()))
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("unrecorded observation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled expiry observation still waiting on control lock")
	}
	requireOK(t, tx.Commit(ctx))
	if _, err := s.Command(ctx, c); !errors.Is(err, pool.ErrStale) {
		t.Fatal("revived after rollback", err)
	}
}

func TestExpiredDuringCheckLosesObservation(t *testing.T) {
	t.Parallel()
	for _, timing := range []string{"BEFORE", "DEFERRED"} {
		t.Run(timing, func(t *testing.T) {
			t.Parallel()
			s := processService(t)
			ctx := t.Context()
			c := confirmedLease(t, s)
			ahead := shiftedClock(t, s, c.ExpiresAt.Add(-10*time.Second))
			advanced := false
			ahead.routes["node"] = route{"realm", delayedCheck{backend: s.routes["node"].client, after: func(context.Context) error {
				s.mustExec(t, ctx, fmt.Sprintf(`CREATE OR REPLACE FUNCTION openshell_test.clock_timestamp() RETURNS timestamptz LANGUAGE SQL VOLATILE AS $$ SELECT '%s'::timestamptz $$`, c.ExpiresAt.Add(time.Second).UTC().Format(time.RFC3339Nano)))
				advanced = true
				return nil
			}}}
			s.mustExec(t, ctx, `CREATE FUNCTION openshell_test.fail_observation() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'lost observation'; END $$`)
			trigger := "TRIGGER fail_observation BEFORE UPDATE ON openshell_test.control"
			if timing == "DEFERRED" {
				trigger = "CONSTRAINT TRIGGER fail_observation AFTER UPDATE ON openshell_test.control DEFERRABLE INITIALLY DEFERRED"
			}
			s.mustExec(t, ctx, "CREATE "+trigger+" FOR EACH ROW EXECUTE FUNCTION openshell_test.fail_observation()")
			if _, err := ahead.Command(ctx, c); !advanced || err == nil || !strings.Contains(err.Error(), "lost observation") {
				t.Fatal("expected failed observation", err)
			}
			s.mustExec(t, ctx, "DROP TRIGGER fail_observation ON openshell_test.control")
			if _, err := s.Command(ctx, c); !errors.Is(err, pool.ErrStale) {
				t.Fatal("lease revived", err)
			}
		})
	}
}

func TestLeaseDeadlineIncludesControlWait(t *testing.T) {
	for _, op := range []string{"confirm", "renew", "check"} {
		t.Run(op, func(t *testing.T) {
			s := configured(t)
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			s.routes["node"] = route{"realm", &heldCleanup{}}
			r, err := s.Command(ctx, request(1))
			requireOK(t, err)
			p := r.Placement
			if op != "confirm" {
				requireOK(t, s.Reconcile(ctx, p.PlacementID))
			}
			// The database clock stalls just short of expiry. Only the
			// monotonic deadline can invalidate the pending transition.
			back := shiftedClock(t, s, p.ExpiresAt.Add(-500*time.Millisecond))
			tx, err := s.db.Begin(ctx)
			requireOK(t, err)
			defer tx.Rollback(context.Background())
			if _, err := tx.Exec(ctx, "SELECT 1 FROM openshell_test.control WHERE singleton FOR UPDATE"); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				if op == "renew" {
					_, err := back.Command(ctx, pool.Command{Op: "renew", WorkerID: p.WorkerID, Realm: p.Realm, PlacementID: p.PlacementID, Epoch: p.Epoch, ExpiresAt: p.ExpiresAt})
					done <- err
				} else {
					done <- back.Reconcile(ctx, p.PlacementID)
				}
			}()
			waitingOn(t, ctx, s, int(tx.Conn().PgConn().PID()))
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("expected monotonic timeout", err)
				}
			case <-time.After(1500 * time.Millisecond):
				cancel()
				requireOK(t, tx.Rollback(t.Context()))
				select {
				case err := <-done:
					t.Fatalf("transition outlived the lease and returned %v", err)
				case <-time.After(queueTimeout + time.Second):
					t.Fatal("transition did not stop after cancellation and control lock release")
				}
			}
			requireOK(t, tx.Commit(ctx))
			st, err := s.Inspect(ctx, p.PlacementID)
			if err != nil || !st.Placement.ExpiresAt.Equal(p.ExpiresAt) || (op == "confirm" && st.Placement.Phase != "reserved") {
				t.Fatal("late transition committed", st, err)
			}
			if op != "confirm" {
				_, err = back.Command(ctx, pool.Command{Op: "renew", WorkerID: p.WorkerID, Realm: p.Realm, PlacementID: p.PlacementID, Epoch: p.Epoch, ExpiresAt: p.ExpiresAt})
			} else {
				err = back.Reconcile(ctx, p.PlacementID)
			}
			if !errors.Is(err, pool.ErrStale) {
				t.Fatal("reset monotonic lease on retry", err)
			}
		})
	}
}

func TestCancellationRollsBackInPlace(t *testing.T) {
	t.Parallel()
	s := fixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	before := s.db.Stat().TotalConns()
	err := s.lifecycleTx(ctx, func(*lifecycleTransaction) error { cancel(); return ctx.Err() })
	if !errors.Is(err, context.Canceled) || s.db.Stat().IdleConns() != before || s.db.Ping(t.Context()) != nil {
		t.Fatal(err, s.db.Stat())
	}
	err = s.lifecycleTx(ctx, func(*lifecycleTransaction) error { t.Error("ran after cancellation"); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatal("began after cancellation", err)
	}
}

func TestCheckWaitsForUncommittedFence(t *testing.T) {
	t.Parallel()
	s := processService(t)
	c := confirmedLease(t, s)
	ctx := t.Context()
	tx, err := s.db.Begin(ctx)
	requireOK(t, err)
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT FROM openshell_test.control FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE openshell_test.placements SET body=jsonb_set(body,'{phase}','"fenced"') WHERE id=$1`, c.PlacementID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Reconcile(ctx, c.PlacementID) }()
	waitingOn(t, ctx, s, int(tx.Conn().PgConn().PID()))
	requireOK(t, tx.Commit(ctx))
	if err := <-done; !errors.Is(err, pool.ErrStale) {
		t.Fatal(err)
	}
}

func TestRenewalRetriesAfterActiveObservation(t *testing.T) {
	t.Parallel()
	s := configured(t)
	s.routes["node"] = route{"realm", &heldCleanup{}}
	c := confirmedLease(t, s)
	observer, err := New(t.Context(), s.db, testRoutes())
	requireOK(t, err)
	started, resume := make(chan struct{}), make(chan struct{})
	observer.routes["node"] = route{"realm", delayedCheck{backend: &heldCleanup{}, after: func(ctx context.Context) error {
		close(started)
		select {
		case <-resume:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() { done <- observer.Reconcile(ctx, c.PlacementID) })
	defer func() { cancel(); wg.Wait() }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("check did not start")
	}
	if _, err := s.Command(ctx, c); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("renewed during observation", err)
	}
	close(resume)
	requireOK(t, <-done)
	r, err := s.Command(ctx, c)
	if err != nil || !r.Placement.ExpiresAt.After(c.ExpiresAt) {
		t.Fatal("renewal retry failed", err)
	}
}

func TestExpiredObserverReturningAfterClockRollback(t *testing.T) {
	s := configured(t)
	s.routes["node"] = route{"realm", &heldCleanup{}}
	c := confirmedLease(t, s)
	// Only the observer sees the database clock just before expiry. The
	// renewing replica sees the original clock after the simulated rollback.
	observer := shiftedClock(t, s, c.ExpiresAt.Add(-500*time.Millisecond))
	expired, resume := make(chan struct{}), make(chan struct{})
	observer.routes["node"] = route{"realm", delayedCheck{backend: &heldCleanup{}, after: func(lease context.Context) error {
		<-lease.Done()
		close(expired)
		<-resume
		return lease.Err()
	}}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	release := sync.OnceFunc(func() { close(resume) })
	done := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() { done <- observer.Reconcile(ctx, c.PlacementID) })
	defer func() { cancel(); release(); wg.Wait() }()
	select {
	case <-expired:
	case <-ctx.Done():
		t.Fatal("check did not reach monotonic expiry")
	}
	if _, err := s.Command(ctx, c); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("renewed while expired observer still returning", err)
	}
	release()
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("check outcome", err)
	}
	if _, err := s.Command(ctx, c); !errors.Is(err, pool.ErrStale) {
		t.Fatal("revived expired observation", err)
	}
	st, err := s.Inspect(ctx, c.PlacementID)
	requireOK(t, err)
	if !st.Placement.ExpiresAt.Equal(c.ExpiresAt) {
		t.Fatal("lease extended", st)
	}
}

func TestObservationAdmittedDuringRenewal(t *testing.T) {
	t.Parallel()
	s := configured(t)
	original := route{"realm", &heldCleanup{}}
	s.routes["node"] = original
	c := confirmedLease(t, s)
	var token string
	s.routes["node"] = route{"realm", delayedCheck{backend: original.client, after: func(ctx context.Context) error {
		var err error
		token, err = s.guardLease(ctx, &pool.Command{Op: "check", PlacementID: c.PlacementID}, s.withGuardLock)
		return err
	}}}
	if _, err := s.Command(t.Context(), c); token == "" || !errors.Is(err, pool.ErrConflict) {
		t.Fatal("missed observer before commit", err)
	}
	s.routes["node"] = original
	requireOK(t, s.completeWrite(token, completedWrite{id: c.PlacementID, checking: true}))
	s.mustCommand(t, t.Context(), c)
}

func TestCompetingRenewalDoesNotSampleExpiry(t *testing.T) {
	t.Parallel()
	s := configured(t)
	s.routes["node"] = route{"realm", &heldCleanup{}}
	c := confirmedLease(t, s)
	ctx := t.Context()
	// A competing replica with a forward clock must not report a
	// terminal expiry it cannot persist. The owner sees the original clock.
	ahead := shiftedClock(t, s, c.ExpiresAt.Add(time.Second))
	token, err := s.guardLease(ctx, &c, s.withGuardLock)
	requireOK(t, err)
	if _, err := ahead.Command(ctx, c); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("live renewal contention is temporary", err)
	}
	requireOK(t, s.releaseWrite(c.PlacementID, token))
	s.mustCommand(t, ctx, c)
}

func TestRenewalCannotQueueBehindShutdown(t *testing.T) {
	s := queued(t, 1, 0)
	b := &heldCleanup{started: make(chan string, 1), resume: make(chan struct{})}
	s.routes["node"] = route{"realm", b}
	c := confirmedLease(t, s)
	s.mustExec(t, t.Context(), "UPDATE openshell_test.placements SET retry_after='infinity' WHERE id='p0'")
	ctx, cancel := context.WithCancel(t.Context())
	var group sync.WaitGroup
	defer func() { cancel(); close(b.resume); group.Wait() }()
	group.Go(func() {
		if err := s.Reconcile(t.Context(), "p0"); err != nil {
			t.Error(err)
		}
	})
	select {
	case <-b.started:
	case <-time.After(3 * time.Second):
		t.Fatal("cleanup did not start")
	}
	cancel()
	group.Go(func() { s.Run(ctx) })
	// A drain writer is now waiting for the held Remove.
	end := time.Now().Add(2 * time.Second)
	for s.foreground.TryRLock() {
		s.foreground.RUnlock()
		if time.Now().After(end) {
			t.Fatal("drain did not start")
		}
		time.Sleep(time.Millisecond)
	}
	limited, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	got := make(chan error, 1)
	group.Go(func() { _, err := s.Command(limited, c); got <- err })
	select {
	case err := <-got:
		if !errors.Is(err, pool.ErrCapacity) && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("renewal blocked behind shutdown")
	}
}

type unreportedWorkspace struct {
	*heldCleanup
	after   func(context.Context) error
	removed string
}

func (b *unreportedWorkspace) Ensure(ctx context.Context, _ worker.Target) (string, error) {
	return "returned-uid", b.after(ctx)
}

func (b *unreportedWorkspace) Remove(_ context.Context, target worker.Target) error {
	b.removed = target.WorkspaceID
	return nil
}

func TestUnreportedWorkspacePinnedOnRejectedConfirmation(t *testing.T) {
	t.Parallel()
	s := queued(t, 0, 1)
	b := &unreportedWorkspace{after: func(ctx context.Context) error {
		_, err := s.Command(ctx, pool.Command{Op: "release", PlacementID: "p0", WorkerID: "node", Realm: "realm", Epoch: 1})
		return err
	}}
	s.routes["node"] = route{"realm", b}
	if err := s.Reconcile(t.Context(), "p0"); !errors.Is(err, pool.ErrStale) {
		t.Fatal(err)
	}
	requireOK(t, s.Reconcile(t.Context(), "p0"))
	if b.removed != "returned-uid" {
		t.Fatalf("removed without pinned identity: %q", b.removed)
	}
}

func TestDefiniteCommitRejectionAllowsRetry(t *testing.T) {
	t.Parallel()
	s := configured(t)
	s.routes["node"] = route{"realm", &heldCleanup{}}
	c := confirmedLease(t, s)
	s.mustExec(t, t.Context(), `CREATE SEQUENCE openshell_test.reject_once;
 CREATE FUNCTION openshell_test.reject_one_commit() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN IF nextval('openshell_test.reject_once')=1 THEN RAISE EXCEPTION 'constraint' USING ERRCODE='23514'; END IF;RETURN NULL;END $$;
 CREATE CONSTRAINT TRIGGER reject_one_commit AFTER UPDATE ON openshell_test.placements DEFERRABLE INITIALLY DEFERRED
 FOR EACH ROW EXECUTE FUNCTION openshell_test.reject_one_commit()`)
	var cause *pgconn.PgError
	if _, err := s.Command(t.Context(), c); !errors.As(err, &cause) || cause.Code != "23514" {
		t.Fatal("expected deferred constraint", err)
	}
	s.mustCommand(t, t.Context(), c)
}

func TestForegroundAdmissionDuringDrain(t *testing.T) {
	s := &Service{}
	s.foreground.Lock()
	defer s.foreground.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.Reconcile(ctx, "p0"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := s.Reconcile(t.Context(), "p0"); !errors.Is(err, pool.ErrCapacity) {
		t.Fatal(err)
	}
}

func TestRenewalDuringObservationAdmission(t *testing.T) {
	t.Parallel()
	s := configured(t)
	s.routes["node"] = route{"realm", &heldCleanup{}}
	c := confirmedLease(t, s)
	observer, err := New(t.Context(), s.db, testRoutes())
	requireOK(t, err)
	// Pause after the durable check intent commits, before the provider
	// transaction can publish its advisory lock.
	token, err := observer.guardLease(t.Context(), &pool.Command{Op: "check", PlacementID: c.PlacementID}, observer.withGuardLock)
	requireOK(t, err)
	if _, err := s.Command(t.Context(), c); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("renewal during admission", err)
	}
	if err := s.Reconcile(t.Context(), c.PlacementID); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("check during admission", err)
	}
	requireOK(t, observer.completeWrite(token, completedWrite{id: c.PlacementID, checking: true}))
	s.mustCommand(t, t.Context(), c)
}

func TestLostObservationDoesNotReopenLease(t *testing.T) {
	t.Parallel()
	s := configured(t)
	s.routes["node"] = route{"realm", &heldCleanup{}}
	c := confirmedLease(t, s)
	// Simulate a controller lost after durable admission. No connection
	// remains to prove it can revalidate an unrecorded expiry.
	token, err := s.guardLease(t.Context(), &pool.Command{Op: "check", PlacementID: c.PlacementID}, s.withGuardLock)
	requireOK(t, err)
	if _, err := s.Command(t.Context(), c); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("revived abandoned lease", err)
	}
	// If cleanup resumes with a terminal observation, retries are stale.
	requireOK(t, s.completeWrite(token, completedWrite{id: c.PlacementID, checking: true, uncertain: true}))
	if _, err := s.Command(t.Context(), c); !errors.Is(err, pool.ErrStale) {
		t.Fatal("revived uncertain lease", err)
	}
	c.Op = "release"
	s.mustCommand(t, t.Context(), c)
	var remaining int
	requireOK(t, s.db.QueryRow(t.Context(), "SELECT count(*) FROM openshell_test.check_intents").Scan(&remaining))
	if remaining != 0 {
		t.Fatal("fence retained observation intent")
	}
}
