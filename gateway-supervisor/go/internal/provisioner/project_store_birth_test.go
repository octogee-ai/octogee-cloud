package provisioner

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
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
	old := store(1)
	defer db.Exec(ctx, "DROP SCHEMA "+old.Schema+" CASCADE")
	path := runtimerestore.AgentStorePath(root, old.AgentID)
	marker := filepath.Join(filepath.Dir(path), birthMarker)
	token := "token"
	snap := &BrokerUserSnapshot{Slug: "alice", UID: "u1", ProjectAgents: []BrokerProjectAgent{{ProjectID: "app1", Enabled: true, Token: &token, StoreGeneration: "current"}}}
	must(restart().prepareProjectBirths(ctx, root, snap))
	check := func(a fleetbroker.AgentAnchor, want string) {
		t.Helper()
		l := restart()
		must(runtimerestore.VerifyAgentAnchorInPostgres(ctx, l.mountAnchorOps, a))
		got, err := l.projectStoreBirths(root, snap, []fleetbroker.AgentAnchor{a})
		must(err)
		if got[a.StoreID] != want {
			t.Fatalf("proof for %s = %q want %q", a.Schema, got[a.StoreID], want)
		}
	}
	// An old identity appears between the empty-path observation and report.
	must(os.WriteFile(path, []byte("anchor"), 0600))
	check(old, "")
	fresh := store(2)
	defer db.Exec(ctx, "DROP SCHEMA "+fresh.Schema+" CASCADE")
	check(fresh, "current")
	check(fresh, "current")
	check(old, "")
	must(os.WriteFile(marker, []byte("current"), 0600))
	check(fresh, "")
	must(os.Remove(marker))
	must(restart().prepareProjectBirths(ctx, root, snap))
	check(fresh, "")
}
