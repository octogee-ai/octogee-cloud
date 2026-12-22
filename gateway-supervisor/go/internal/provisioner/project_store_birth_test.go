package provisioner

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"golang.org/x/sys/unix"
)

func TestPostgresProjectBirthRejectsRetainedStoreAndSurvivesRestart(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set OCTOGEE_TEST_POSTGRES_DSN to run against disposable PostgreSQL")
	}
	ctx := t.Context()
	db, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("test database unavailable")
	}
	defer db.Close(ctx)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	store := func(n int) fleetbroker.AgentAnchor {
		t.Helper()
		a := fleetbroker.AgentAnchor{AgentID: "octogee-alice-proj-app1-coach", Schema: fmt.Sprintf("birth_%d_%d", db.PgConn().PID(), n), StoreID: fmt.Sprintf("11111111-1111-4111-8111-%012d", n)}
		_, err := db.Exec(ctx, "CREATE SCHEMA "+a.Schema+";CREATE TABLE "+a.Schema+".openclaw_schema_meta(store text,store_id text);CREATE TABLE "+a.Schema+".schema_meta(meta_key text,agent_id text)")
		must(err)
		_, err = db.Exec(ctx, "INSERT INTO "+a.Schema+".openclaw_schema_meta VALUES('agent',$1)", a.StoreID)
		must(err)
		_, err = db.Exec(ctx, "INSERT INTO "+a.Schema+".schema_meta VALUES('primary',$1)", a.AgentID)
		must(err)
		return a
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(err)
	restart := func() *LifecycleService {
		return &LifecycleService{mountAnchorOps: runtimerestore.NodeAnchorOps{LookupEnv: func(k string) string {
			if k == "OPENCLAW_AGENT_STORE_DSN" {
				return dsn
			}
			return ""
		}}}
	}
	const agent = "octogee-alice-proj-app1-coach"
	token := "token"
	snap := &BrokerUserSnapshot{Slug: "alice", UID: "u1", ProjectAgents: []BrokerProjectAgent{{ProjectID: "app1", Enabled: true, Token: &token, StoreGeneration: "current"}}}
	check := func(root string, a fleetbroker.AgentAnchor, want string) {
		t.Helper()
		l := restart()
		must(runtimerestore.VerifyAgentAnchorInPostgres(ctx, l.mountAnchorOps, a))
		got, err := l.projectStoreBirths(ctx, root, snap, []fleetbroker.AgentAnchor{a}, nil)
		must(err)
		if got[a.StoreID] != want {
			t.Fatalf("proof for %s = %q want %q", a.Schema, got[a.StoreID], want)
		}
	}
	write := func(path string, a fleetbroker.AgentAnchor) {
		t.Helper()
		must(restart().mountAnchorOps.WriteAnchorTempFile(ctx, path, runtimerestore.PostgresAnchor{Schema: a.Schema, StoreID: a.StoreID}))
	}
	// The retired creator opened a different file before the replacement
	// reserved its inode, then finishes PostgreSQL initialization afterwards.
	oldPath := filepath.Join(root, "retired")
	must(os.WriteFile(oldPath, nil, 0600))
	staleRoot := filepath.Join(root, "late")
	must(restart().prepareProjectBirths(ctx, staleRoot, snap))
	old := store(1)
	defer db.Exec(ctx, "DROP SCHEMA "+old.Schema+" CASCADE")
	write(oldPath, old)
	stalePath := runtimerestore.AgentStorePath(staleRoot, agent)
	must(os.Rename(oldPath, stalePath))
	must(restart().prepareProjectBirths(ctx, staleRoot, snap))
	check(staleRoot, old, "")
	retained, err := restart().mountAnchorOps.ReadPostgresAgentAnchor(ctx, stalePath)
	must(err)
	if retained == nil || retained.StoreID != old.StoreID {
		t.Fatal("replaced retained anchor")
	}

	// Retry after PG initialization but before SQLite commits its identity.
	must(restart().prepareProjectBirths(ctx, root, snap))
	path := runtimerestore.AgentStorePath(root, agent)
	pending, err := os.Lstat(path)
	must(err)
	fresh := store(2)
	defer db.Exec(ctx, "DROP SCHEMA "+fresh.Schema+" CASCADE")
	must(restart().prepareProjectBirths(ctx, root, snap))
	write(path, fresh)
	current, err := os.Lstat(path)
	must(err)
	if !os.SameFile(pending, current) {
		t.Fatal("replaced pending store")
	}
	check(root, fresh, "current")
	check(root, fresh, "current")
	check(root, old, "")
	must(unix.Setxattr(path, birthAttr, []byte("current"), 0))
	check(root, fresh, "")
	must(unix.Removexattr(path, birthAttr))
	must(restart().prepareProjectBirths(ctx, root, snap))
	check(root, fresh, "")
}
