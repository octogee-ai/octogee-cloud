package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestPostgresSharedStateCleanup(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-test")
	check(err)
	defer pool.Close()
	suffix := fmt.Sprint(time.Now().UnixNano())
	platformSchema := "go_fleet_state_" + suffix
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: platformSchema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+platformSchema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: platformSchema})
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("test database unavailable")
	}
	defer admin.Close(ctx)
	scope := admin.Config().Database

	var ddl struct{ Metadata, State string }
	if path := os.Getenv("OCTOGEE_TEST_NATIVE_AGENT_DDL"); path != "" {
		raw, err := os.ReadFile(path)
		check(err)
		check(json.Unmarshal(raw, &ddl))
	}
	gatewayA, gatewayB, gatewayC, isolated := "shared-a"+suffix, "shared-b"+suffix, "shared-c"+suffix, "isolated-"+suffix
	artifact := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "build"}
	for _, id := range []string{gatewayA, gatewayB, gatewayC} {
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		check(db.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": 1}, &platformstate.GatewayRootFence{Revision: root.Revision}))
	}

	stores := map[string]gatewayStore{
		gatewayA: {id: gatewayA, owner: "shared", scope: scope},
		gatewayB: {id: gatewayB, owner: "shared", scope: scope},
		gatewayC: {id: gatewayC, owner: "shared", scope: scope},
		isolated: {id: isolated, uid: "fixture-" + suffix, owner: "builder:fixture-" + suffix, scope: scope},
	}
	owners := map[string]string{}
	for id, s := range stores {
		check(pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error { return s.issue(ctx, tx, "fixture", func() error { return nil }) }))
		owners[id] = s.binding().Owner
	}
	var created []string
	defer func() {
		for _, schema := range created {
			_, _ = admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		}
		for _, s := range stores {
			for _, role := range []string{s.login(), s.binding().Owner} {
				_, _ = admin.Exec(ctx, "DROP OWNED BY "+pgx.Identifier{role}.Sanitize())
				_, _ = admin.Exec(ctx, "DROP ROLE IF EXISTS "+pgx.Identifier{role}.Sanitize())
			}
		}
	}()
	old := time.Now().Add(-2 * time.Hour).UnixMilli()
	storeIDs := 0
	makeStore := func(gateway, label, kind string, createdAt int64, pending bool) (string, string) {
		t.Helper()
		storeIDs++
		schema, storeID := "state_cleanup_"+label+"_"+suffix, fmt.Sprintf("11111111-2222-3333-4444-%012d", storeIDs)
		created = append(created, schema)
		check(pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
			for _, q := range []string{"SET LOCAL ROLE " + pgx.Identifier{owners[gateway]}.Sanitize(), "CREATE SCHEMA " + schema, "SET LOCAL search_path=" + schema} {
				if _, err := tx.Exec(ctx, q); err != nil {
					return err
				}
			}
			role, agent, store := "global", any(nil), "state"
			if kind == "agent" {
				role, agent, store = "agent", "octogee-coach", "agent"
			}
			statements := []string{
				"CREATE TABLE schema_meta (meta_key text PRIMARY KEY, role text NOT NULL, schema_version bigint, agent_id text, app_version text, created_at bigint, updated_at bigint)",
				"CREATE TABLE openclaw_schema_meta (store text PRIMARY KEY, version bigint NOT NULL, store_id text NOT NULL, fingerprint text, ddl_hash text, server_major bigint)",
				"CREATE TABLE delivery_queue_entries (queue_name text NOT NULL, id text NOT NULL, status text NOT NULL, entry_json text NOT NULL, enqueued_at bigint NOT NULL, updated_at bigint NOT NULL, PRIMARY KEY (queue_name, id))",
				"CREATE TABLE session_inbox (target_agent_id text NOT NULL, target_session_key text NOT NULL, kind text NOT NULL, idempotency_key text NOT NULL UNIQUE, payload_json text NOT NULL, state text NOT NULL, created_at bigint NOT NULL, updated_at bigint NOT NULL)",
			}
			if kind == "unreadable" {
				statements[1] = "CREATE TABLE openclaw_schema_meta (store text PRIMARY KEY, version bigint NOT NULL)"
			}
			if ddl.State != "" && kind == "state" {
				statements = []string{strings.ReplaceAll(ddl.Metadata, "__SCHEMA__", schema), strings.ReplaceAll(ddl.State, "__SCHEMA__", schema)}
			}
			for _, q := range statements {
				if _, err := tx.Exec(ctx, q); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, "INSERT INTO schema_meta(meta_key,role,schema_version,agent_id,created_at,updated_at) VALUES ('primary',$1,$2,$3,$4,$4)", role, 42, agent, createdAt); err != nil {
				return err
			}
			if kind == "unreadable" {
				_, err := tx.Exec(ctx, "INSERT INTO openclaw_schema_meta(store,version) VALUES ($1,$2)", store, 42)
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO openclaw_schema_meta(store,version,store_id) VALUES ($1,$2,$3)", store, 42, storeID); err != nil {
				return err
			}
			if pending {
				for _, q := range []string{
					"INSERT INTO delivery_queue_entries(queue_name,id,status,entry_json,enqueued_at,updated_at) VALUES ('outbound','d1','pending','{}',1,1),('outbound','d2','failed','{}',1,1)",
					"INSERT INTO session_inbox(target_agent_id,target_session_key,kind,idempotency_key,payload_json,state,created_at,updated_at) VALUES ('main','agent:main:main','session_message','k1','{}','pending',1,1),('main','agent:main:main','session_message','k2','{}','delivered',1,1)",
				} {
					if _, err := tx.Exec(ctx, q); err != nil {
						return err
					}
				}
			}
			return nil
		}))
		return schema, storeID
	}
	liveA, liveStoreA := makeStore(gatewayA, "live", "state", old, false)
	orphanA, _ := makeStore(gatewayA, "orphan", "state", old-1, true)
	youngA, _ := makeStore(gatewayA, "young", "state", time.Now().UnixMilli(), false)
	agentA, _ := makeStore(gatewayA, "agent", "agent", old-2, false)
	anchoredA, anchoredStoreA := makeStore(gatewayA, "anchored", "state", old-3, false)
	otherB, _ := makeStore(gatewayB, "other", "state", old-4, false)
	isolatedState, _ := makeStore(isolated, "isolated", "state", old-5, false)
	unreadableA, _ := makeStore(gatewayA, "unreadable", "unreadable", old-6, false)
	secondsA, _ := makeStore(gatewayA, "seconds", "state", old/1000-7, false)
	liveC, liveStoreC := makeStore(gatewayC, "livec", "state", old, false)
	elsewhere := "shared-elsewhere"
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "anchor-" + suffix, CreatedAt: 1}))
	check(db.AgentStores.Put(ctx, "anchor-"+suffix, platformstate.AgentStoreRecord{Kind: "gateway-state", GatewayID: &elsewhere, StoreID: anchoredStoreA, Schema: anchoredA, RecordedAt: 100}))

	pod := surge.SurgePod{UID: "pod-a", Name: gatewayA + "-0", PodIP: "10.0.0.1", Ready: true, GatewayContainerRunning: true}
	podC := surge.SurgePod{UID: "pod-c", Name: gatewayC + "-0", PodIP: "10.0.0.3", Ready: true, GatewayContainerRunning: true}
	pods := map[string][]surge.SurgePod{gatewayA: {pod}, gatewayC: {podC}}
	reported := map[string]surge.PodStateStore{pod.UID: {StoreID: liveStoreA, Schema: liveA}, podC.UID: {StoreID: liveStoreC, Schema: liveC}}
	var liveErr error
	calls := map[string]int{}
	flipAt := 0
	tracer := &countingTracer{}
	c := &sharedStateCleanup{
		store: db, now: time.Now,
		env: map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn, "OPENCLAW_AGENT_STORE_CLIENT_DSN": dsn},
		connect: func(ctx context.Context, raw string) (*pgx.Conn, error) {
			calls["connect"]++
			cfg, err := agentStoreConfig(raw)
			if err != nil {
				return nil, err
			}
			cfg.Tracer = tracer
			return pgx.ConnectConfig(ctx, cfg)
		},
		pods: func(_ context.Context, id string) ([]surge.SurgePod, error) { calls["pods"]++; return pods[id], nil },
		live: func(_ context.Context, p surge.SurgePod) (surge.PodStateStore, error) {
			calls["health"]++
			if calls["health"] == flipAt {
				return surge.PodStateStore{StoreID: "99999999-2222-3333-4444-555555555555", Schema: liveA}, nil
			}
			return reported[p.UID], liveErr
		},
	}
	tick := func() error {
		t.Helper()
		var errA error
		for _, id := range []string{gatewayA, gatewayB} {
			root, err := db.Gateways.GetRoot(ctx, id)
			check(err)
			if err := c.gateway(ctx, *root); id == gatewayA {
				errA = err
			}
		}
		return errA
	}
	present := func() map[string]bool {
		t.Helper()
		rows, err := admin.Query(ctx, "SELECT nspname::text FROM pg_namespace WHERE nspname LIKE 'state_cleanup_%' AND nspname LIKE '%'||$1", suffix)
		check(err)
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		check(err)
		out := map[string]bool{}
		for _, n := range names {
			out[n] = true
		}
		return out
	}
	expect := func(step string, gone ...string) {
		t.Helper()
		have := present()
		for _, s := range []string{liveA, orphanA, youngA, agentA, anchoredA, otherB, isolatedState, unreadableA, secondsA, liveC} {
			want := true
			for _, g := range gone {
				want = want && g != s
			}
			if have[s] != want {
				t.Fatalf("%s: schema %s present=%v, want %v", step, s, have[s], want)
			}
		}
	}

	t.Run("mid-roll", func(t *testing.T) {
		check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: gatewayA, UID: "anchor-" + suffix, Slug: "alice", Source: "migrate-user", State: "quiescing", Epoch: 1, CreatedAt: 100, UpdatedAt: 100}))
		tick()
		expect("mid-roll")
		check(db.Gateways.DeleteAssignment(ctx, gatewayA, "anchor-"+suffix, nil))
	})
	t.Run("surge pod set", func(t *testing.T) {
		pods[gatewayA] = []surge.SurgePod{pod, {UID: "pod-b", Name: gatewayA + "-1", PodIP: "10.0.0.2", Ready: true}}
		tick()
		expect("two pods")
		pods[gatewayA] = []surge.SurgePod{pod}
	})
	t.Run("stale observation", func(t *testing.T) {
		liveErr = errors.New("pod does not report its state store")
		tick()
		expect("stale")
		liveErr = nil
	})
	audits := func() int {
		t.Helper()
		var n int
		check(pool.QueryRow(ctx, "SELECT count(*) FROM "+platformSchema+".operation_audits WHERE what = 'drop an orphaned shared gateway state store'").Scan(&n))
		return n
	}
	t.Run("observation changes during the pass", func(t *testing.T) {
		flipAt = calls["health"] + 2
		check(tick())
		expect("changed observation")
		if n := audits(); n != 0 {
			t.Fatalf("a changed observation wrote %d audits", n)
		}
		flipAt = 0
	})
	t.Run("only the orphan goes", func(t *testing.T) {
		check(tick())
		expect("cleanup", orphanA)
		check(tick())
		expect("second pass", orphanA)
		rows, err := pool.Query(ctx, "SELECT mutation, status FROM "+platformSchema+".operation_audits WHERE what = 'drop an orphaned shared gateway state store'")
		check(err)
		type audit struct {
			Mutation map[string]any
			Status   string
		}
		audits, err := pgx.CollectRows(rows, pgx.RowToStructByPos[audit])
		check(err)
		if len(audits) != 1 || audits[0].Status != "completed" || audits[0].Mutation["schema"] != orphanA {
			t.Fatalf("unexpected audits %+v", audits)
		}
		lost := audits[0].Mutation["lostWork"].(map[string]any)
		if lost["pendingDeliveries"] != float64(1) || lost["pendingInboxMessages"] != float64(1) || lost["unfinishedPublications"] != float64(0) || lost["pendingApprovals"] != float64(0) {
			t.Fatalf("unexpected lost work %+v", lost)
		}
		compared := audits[0].Mutation["comparedPods"].([]any)
		if len(compared) != 1 || compared[0].(map[string]any)["uid"] != "pod-a" || audits[0].Mutation["ageMs"].(float64) < float64(time.Hour.Milliseconds()) {
			t.Fatalf("unexpected evidence %+v", audits[0].Mutation)
		}
	})
	t.Run("standing cost", func(t *testing.T) {
		root, err := db.Gateways.GetRoot(ctx, gatewayC)
		check(err)
		for pass, want := range []map[string]int{
			{"pods": 1, "health": 1, "connect": 1, "queries": 2},
			{"pods": 1, "health": 0, "connect": 0, "queries": 0},
		} {
			clear(calls)
			tracer.n = 0
			check(c.gateway(ctx, *root))
			calls["queries"] = tracer.n
			for k, v := range want {
				if calls[k] != v {
					t.Fatalf("pass %d on a gateway with only its live store: %v, want %v", pass+1, calls, want)
				}
			}
		}
		expect("standing cost", orphanA)
	})
	if ddl.State != "" {
		t.Run("pinned state tables", func(t *testing.T) {
			for _, w := range sharedStateLostWork {
				var n int64
				check(admin.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{liveA, w.table}.Sanitize()+" WHERE "+w.pending).Scan(&n))
			}
		})
	}
}

type countingTracer struct{ n int }

func (c *countingTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n++
	return ctx
}

func (c *countingTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
