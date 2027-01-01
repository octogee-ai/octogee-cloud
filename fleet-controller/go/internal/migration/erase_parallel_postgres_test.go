package migration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type erasureFixture struct {
	*testing.T
	ctx     context.Context
	pool    *pgxpool.Pool
	run     string
	shared  string
	catalog TrustedCatalog
	native  string
	agents  []string
}

func (f *erasureFixture) check(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func newErasureFixture(t *testing.T) *erasureFixture {
	pool, _ := openScaleTestDB(t)
	f := &erasureFixture{T: t, ctx: t.Context(), pool: pool, run: fmt.Sprint(time.Now().UnixNano())}
	var err error
	f.catalog, err = LoadCatalog("../../catalogs/agent-store-routines.json")
	f.check(err)
	if path := os.Getenv("OCTOGEE_TEST_NATIVE_AGENT_DDL"); path != "" {
		raw, err := os.ReadFile(path)
		f.check(err)
		var ddl NativeDDL
		f.check(json.Unmarshal(raw, &ddl))
		for _, agent := range ddl.Agents {
			f.agents = append(f.agents, ddl.Metadata+";"+agent)
		}
		f.native = f.agents[0]
	}
	f.shared = f.role("shared", "gateway")
	return f
}

func (f *erasureFixture) role(kind, seed string) string {
	f.Helper()
	role := syntheticRole(kind, f.run+seed)
	_, err := f.pool.Exec(f.ctx, "CREATE ROLE "+role+" NOLOGIN; GRANT "+role+" TO CURRENT_USER WITH INHERIT TRUE, SET TRUE")
	f.check(err)
	f.Cleanup(func() {
		ctx := context.Background()
		for schemas := range slices.Chunk(f.schemas(ctx, "%"), 10) {
			_, _ = f.pool.Exec(ctx, "DROP SCHEMA "+strings.Join(schemas, ",")+" CASCADE")
		}
		_, _ = f.pool.Exec(ctx, "DROP ROLE IF EXISTS "+role)
	})
	return role
}

func (f *erasureFixture) schemas(ctx context.Context, name string) []string {
	f.Helper()
	rows, err := f.pool.Query(ctx, "SELECT nspname::text FROM pg_namespace WHERE nspname LIKE $1 ORDER BY 1", "agent_"+f.run+"_"+name)
	f.check(err)
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	f.check(err)
	return found
}

func (f *erasureFixture) store(name, owner, agent string, native bool) string {
	f.Helper()
	schema, ddl := f.storeDDL(name, owner, agent, native)
	_, err := f.pool.Exec(f.ctx, ddl)
	f.check(err)
	return schema
}

func (f *erasureFixture) storeDDL(name, owner, agent string, native bool) (string, string) {
	schema := "agent_" + f.run + "_" + name
	ddl := "CREATE TABLE schema_meta (meta_key text PRIMARY KEY, role text, agent_id text); CREATE TABLE openclaw_schema_meta (store text, store_id text)"
	rows := "INSERT INTO schema_meta VALUES ('primary','agent','%s'); INSERT INTO openclaw_schema_meta VALUES ('agent','%s')"
	if native && f.native != "" {
		ddl = strings.ReplaceAll(f.native, "__SCHEMA__", schema)
		rows = "INSERT INTO schema_meta(meta_key,role,agent_id,schema_version,created_at,updated_at) VALUES ('primary','agent','%s',1,1,1); INSERT INTO openclaw_schema_meta(store,version,store_id) VALUES ('agent',1,'%s')"
	}
	return schema, "CREATE SCHEMA " + schema + " AUTHORIZATION " + owner + "; SET LOCAL ROLE " + owner + "; SET LOCAL search_path=" + schema + "; " + ddl + "; " +
		fmt.Sprintf(rows, agent, "11111111-2222-3333-4444-555555555555") + "; RESET ROLE; RESET search_path;"
}

// otherStores creates small stores of other users, several in each transaction.
func (f *erasureFixture) otherStores(count int) {
	f.Helper()
	var batch strings.Builder
	for i := range count {
		_, ddl := f.storeDDL(fmt.Sprintf("other_%03d", i), f.shared, fmt.Sprintf("octogee-other%d-coach", i), false)
		batch.WriteString(ddl)
		if (i+1)%25 == 0 || i+1 == count {
			_, err := f.pool.Exec(f.ctx, batch.String())
			f.check(err)
			batch.Reset()
		}
	}
}

// analyze gives the planner current statistics. A live database has them from autovacuum, because its stores were not all created a moment ago.
func (f *erasureFixture) analyze() {
	f.Helper()
	_, err := f.pool.Exec(f.ctx, `ANALYZE pg_catalog.pg_namespace, pg_catalog.pg_class, pg_catalog.pg_attribute, pg_catalog.pg_type, pg_catalog.pg_index,
		pg_catalog.pg_constraint, pg_catalog.pg_attrdef, pg_catalog.pg_proc, pg_catalog.pg_trigger, pg_catalog.pg_rewrite, pg_catalog.pg_depend`)
	f.check(err)
}

func (f *erasureFixture) user(name, owner string, stores int, native bool) ErasureCustody {
	f.Helper()
	slug := name + "-" + f.run
	for i := range stores {
		agent := "octogee-" + slug + "-coach"
		if i > 0 {
			agent = fmt.Sprintf("octogee-%s-proj-%d-coach", slug, i)
		}
		f.store(fmt.Sprintf("%02d_%s", i, name), owner, agent, native)
	}
	var bound []ErasureTarget
	return ErasureCustody{
		UID: slug, Slug: slug, Owner: syntheticRole("builder", slug),
		AssertCurrent: func() error { return nil },
		AssertStopped: func([]ErasureTarget) ([]string, error) { return nil, nil },
		Bind: func(discovered []ErasureTarget) ([]ErasureTarget, error) {
			if bound == nil {
				bound = discovered
			}
			return bound, nil
		},
	}
}

func (f *erasureFixture) erase(e ErasureCustody) error {
	conn, err := pgx.Connect(f.ctx, f.pool.Config().ConnString())
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return f.catalog.EraseBoundSchemas(f.ctx, conn, e)
}

// awaitReader returns once another connection has waited that long for the metadata of one of the stores.
func (f *erasureFixture) awaitReader(waited time.Duration, done <-chan error, schemas ...string) {
	f.Helper()
	for waiting := false; !waiting; time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-done:
			f.Fatalf("the erasure did not wait for a store it could not read: %v", err)
		default:
		}
		f.check(f.pool.QueryRow(f.ctx, "SELECT EXISTS(SELECT FROM pg_locks WHERE NOT granted AND relation IN (SELECT to_regclass(schema || '.schema_meta') FROM unnest($1::text[]) schema) AND waitstart <= clock_timestamp()-make_interval(secs => $2))",
			schemas, waited.Seconds()).Scan(&waiting))
	}
}

func TestPostgresParallelErasuresAllFinish(t *testing.T) {
	f := newErasureFixture(t)
	const users, stores, others = 5, 20, 300
	var custody []ErasureCustody
	for i := range users {
		custody = append(custody, f.user(fmt.Sprintf("u%d", i), f.shared, stores, true))
	}
	f.otherStores(others)
	f.analyze()

	var discovered sync.WaitGroup
	discovered.Add(users)
	var running atomic.Int32
	running.Store(users)
	// A drop ends within its 60 s statement timeout, so retries stop once none has succeeded for much longer.
	const stall = 3 * time.Minute
	var progress sync.Mutex
	remaining, dropped := users*stores, time.Now()
	stalled := func() error {
		progress.Lock()
		defer progress.Unlock()
		var left int
		if err := f.pool.QueryRow(f.ctx, "SELECT count(*) FROM pg_namespace WHERE nspname LIKE $1", "agent_"+f.run+"_%_u_").Scan(&left); err != nil {
			return err
		}
		if left < remaining {
			remaining, dropped = left, time.Now()
		}
		if time.Since(dropped) < stall {
			return nil
		}
		return fmt.Errorf("no store was dropped for %v: %d of %d remain, %d of %d erasures finished", stall, left, users*stores, users-int(running.Load()), users)
	}
	results := make(chan error, users)
	for _, e := range custody {
		arrive := sync.OnceFunc(discovered.Done)
		retry := false
		e.AssertStopped = func(targets []ErasureTarget) ([]string, error) {
			if !retry && len(targets) != stores {
				t.Errorf("found %d of %d stores", len(targets), stores)
			}
			arrive()
			discovered.Wait()
			return nil, nil
		}
		go func() {
			defer arrive()
			for {
				contended, began := running.Load() > 1, time.Now()
				err := f.erase(e)
				// A reader gives up after eraseLockWait, however slow the erasure it waits for is, and the
				// controller runs its operation again. Without another erasure there is nothing to wait for.
				if retry = contended && platformstate.SQLState(err) == "55P03"; !retry {
					running.Add(-1)
					results <- err
					return
				}
				if waited := time.Since(began); waited < 30*time.Second {
					running.Add(-1)
					results <- fmt.Errorf("gave up on another erasure after %v: %w", waited, err)
					return
				}
				if stuck := stalled(); stuck != nil {
					results <- errors.Join(stuck, err)
					return
				}
			}
		}()
	}
	for range users {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if left := f.schemas(f.ctx, "%_u_"); len(left) > 0 {
		t.Errorf("%d stores of erased users remain", len(left))
	}
	if left := f.schemas(f.ctx, "other_%"); len(left) != others {
		t.Errorf("%d of %d stores of other users remain", len(left), others)
	}
}

func TestPostgresInterruptedErasureKeepsItsProgress(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(fmt.Sprintf("private stores %t", private), func(t *testing.T) {
			f := newErasureFixture(t)
			owner, erased := f.shared, f.role("builder", "owner")
			if private {
				owner = erased
			}
			e := f.user("u", owner, 5, false)
			e.Owner = erased
			lost := errors.New("claim lost")
			first := e
			first.AssertCurrent = func() error {
				if len(f.schemas(f.ctx, "%")) == 3 {
					return lost
				}
				return nil
			}
			if err := f.erase(first); !errors.Is(err, lost) {
				t.Fatalf("the erasure did not stop: %v", err)
			}
			if left := f.schemas(f.ctx, "%"); len(left) != 3 {
				t.Fatalf("%d stores remain after the interruption", len(left))
			}
			f.check(f.erase(e))
			f.check(f.erase(e))
			var remains bool
			f.check(f.pool.QueryRow(f.ctx, "SELECT EXISTS(SELECT FROM pg_roles WHERE rolname=$1)", erased).Scan(&remains))
			if left := f.schemas(f.ctx, "%"); len(left) != 0 || remains {
				t.Fatalf("remaining stores: %v, owner: %t", left, remains)
			}
		})
	}
}

func TestPostgresErasureNeverSkipsARenamedStore(t *testing.T) {
	f := newErasureFixture(t)
	e := f.user("u", f.shared, 1, false)
	store := f.schemas(f.ctx, "%")[0]
	holder, err := f.pool.Begin(f.ctx)
	f.check(err)
	defer holder.Rollback(context.Background())
	_, err = holder.Exec(f.ctx, "LOCK TABLE "+store+".schema_meta IN ACCESS EXCLUSIVE MODE; ALTER SCHEMA "+store+" RENAME TO "+store+"_renamed")
	f.check(err)
	done := make(chan error, 1)
	go func() { done <- f.erase(e) }()
	f.awaitReader(0, done, store)
	f.check(holder.Commit(f.ctx))
	if err := <-done; err == nil {
		t.Fatalf("the erasure reported success, remaining stores: %v", f.schemas(f.ctx, "%"))
	}
	f.check(f.erase(e))
	if left := f.schemas(f.ctx, "%"); len(left) != 0 {
		t.Fatalf("remaining stores: %v", left)
	}
}

func TestPostgresErasureDoesNotBlockWorkOnOtherStores(t *testing.T) {
	f := newErasureFixture(t)
	e := f.user("u", f.shared, 2, false)
	near, moving, leaving := f.store("a", f.shared, "octogee-other-coach", false), f.store("b", f.shared, "octogee-other-proj-1-coach", false), f.store("c", f.shared, "octogee-gone-coach", false)

	holder, err := f.pool.Begin(f.ctx)
	f.check(err)
	defer holder.Rollback(context.Background())
	lock := func(schema string) {
		t.Helper()
		_, err := holder.Exec(f.ctx, "SET LOCAL lock_timeout='2s'; LOCK TABLE "+schema+".schema_meta IN ACCESS EXCLUSIVE MODE")
		f.check(err)
	}
	lock(moving)
	lock(leaving)
	done := make(chan error, 1)
	go func() { done <- f.erase(e) }()
	f.awaitReader(0, done, moving)
	lock(near)
	_, err = holder.Exec(f.ctx, "DROP SCHEMA "+leaving+" CASCADE")
	f.check(err)
	select {
	case err := <-done:
		t.Fatalf("the erasure did not wait for a store it could not read: %v", err)
	case <-time.After(time.Second):
	}
	f.awaitReader(0, done, near, moving)
	f.check(holder.Commit(f.ctx))
	f.check(<-done)
	if left := f.schemas(f.ctx, "%"); !slices.Equal(left, []string{near, moving}) {
		t.Fatalf("remaining stores: %v", left)
	}
}

func TestPostgresErasureChecksDependenciesWithoutReadingOtherStores(t *testing.T) {
	f := newErasureFixture(t)
	schema := f.store("a", f.shared, "octogee-other-coach", true)
	external := f.store("b", f.shared, "octogee-other-proj-1-coach", false)
	var oid string
	f.check(f.pool.QueryRow(f.ctx, "SELECT oid::text FROM pg_namespace WHERE nspname=$1", schema).Scan(&oid))
	var kind, identity, plan string
	if err := f.pool.QueryRow(f.ctx, eraseDependenciesSQL, oid, schema).Scan(&kind, &identity); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a store depends on itself: %s %s %v", kind, identity, err)
	}
	_, err := f.pool.Exec(f.ctx, "CREATE VIEW "+external+".leak AS SELECT meta_key FROM "+schema+".schema_meta")
	f.check(err)
	f.check(f.pool.QueryRow(f.ctx, eraseDependenciesSQL, oid, schema).Scan(&kind, &identity))
	f.check(f.pool.QueryRow(f.ctx, "EXPLAIN (FORMAT JSON) "+eraseDependenciesSQL, oid, schema).Scan(&plan))
	var nodes []map[string]any
	f.check(json.Unmarshal([]byte(plan), &nodes))
	if scansClasses(nodes[0]) {
		t.Fatal("the dependency check reads the tables of every store")
	}
}

func scansClasses(node any) bool {
	switch n := node.(type) {
	case map[string]any:
		if n["Node Type"] == "Seq Scan" && n["Relation Name"] == "pg_class" {
			return true
		}
		for _, child := range n {
			if scansClasses(child) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(n, scansClasses)
	}
	return false
}
