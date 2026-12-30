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
	var confirming func()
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
			if confirming != nil && calls["health"] == 2 {
				confirming()
			}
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
	tables := pgx.Identifier{platformSchema}.Sanitize() + "."
	writer := func(statements ...string) {
		t.Helper()
		for _, q := range statements {
			if _, err := pool.Exec(ctx, q); err != nil {
				t.Errorf("concurrent write: %v", err)
			}
		}
	}
	once := func(prefix string, fn func()) func(string) {
		done := false
		return func(q string) {
			if !done && strings.HasPrefix(strings.ToUpper(q), prefix) {
				done = true
				fn()
			}
		}
	}
	reset := func() {
		clear(calls)
		confirming, tracer.before, tracer.after = nil, nil, nil
	}
	byID := "WHERE gateway_id = '" + gatewayA + "'"
	for name, change := range map[string]struct{ write, undo string }{
		"draining": {
			"UPDATE " + tables + "gateways SET desired_status = 'draining' " + byID,
			"UPDATE " + tables + "gateways SET desired_status = 'running' " + byID,
		},
		"restarting": {
			"UPDATE " + tables + "gateways SET runtime_restart_fence = '{\"operationId\":\"op\"}' " + byID,
			"UPDATE " + tables + "gateways SET runtime_restart_fence = NULL " + byID,
		},
		"assignment quiescing": {
			"INSERT INTO " + tables + "gateway_assignments (gateway_id, uid, slug, source, state, epoch, created_at, updated_at) VALUES ('" + gatewayA + "', 'anchor-" + suffix + "', 'alice', 'migrate-user', 'quiescing', 1, 100, 100)",
			"DELETE FROM " + tables + "gateway_assignments " + byID,
		},
		"orphan recorded": {
			"UPDATE " + tables + "agent_stores SET schema = '" + orphanA + "' WHERE store_id = '" + anchoredStoreA + "'",
			"UPDATE " + tables + "agent_stores SET schema = '" + anchoredA + "' WHERE store_id = '" + anchoredStoreA + "'",
		},
	} {
		t.Run(name+" after selection", func(t *testing.T) {
			reset()
			confirming = func() { writer(change.write) }
			if err := tick(); err == nil {
				t.Error("a changed gateway was not reported")
			}
			reset()
			expect(name)
			writer(change.undo)
		})
	}
	t.Run("writer still open at the fence", func(t *testing.T) {
		reset()
		tx, err := pool.Begin(ctx)
		check(err)
		_, err = tx.Exec(ctx, "UPDATE "+tables+"agent_stores SET recorded_at = recorded_at + 1 WHERE store_id = $1", anchoredStoreA)
		check(err)
		if err := tick(); err == nil {
			t.Error("cleanup passed an open registration")
		}
		check(tx.Rollback(ctx))
		expect("open registration")
	})
	t.Run("another schema takes the name", func(t *testing.T) {
		reset()
		swap := func(from, to string) {
			t.Helper()
			if _, err := admin.Exec(ctx, "ALTER SCHEMA "+from+" RENAME TO "+to); err != nil {
				t.Error(err)
			}
		}
		aside := "state_cleanup_aside_" + suffix
		created = append(created, aside)
		tracer.after = once("SELECT PG_ADVISORY_XACT_LOCK", func() { swap(orphanA, aside); swap(liveA, orphanA) })
		if err := tick(); err == nil {
			t.Error("a replaced schema was not reported")
		}
		swap(orphanA, liveA)
		swap(aside, orphanA)
		expect("replaced name")
	})
	t.Run("another schema starts to depend on it", func(t *testing.T) {
		reset()
		view := pgx.Identifier{liveA, "external"}.Sanitize()
		tracer.before = once("DROP TABLE", func() {
			if _, err := admin.Exec(ctx, "CREATE VIEW "+view+" AS SELECT meta_key FROM "+orphanA+".schema_meta"); err != nil {
				t.Error(err)
			}
		})
		if err := tick(); err == nil {
			t.Error("an external dependency was not reported")
		}
		expect("external dependency")
		if _, err := admin.Exec(ctx, "DROP VIEW "+view); err != nil {
			t.Errorf("the external view is gone: %v", err)
		}
	})
	t.Run("cancelled before the commit", func(t *testing.T) {
		reset()
		original := ctx
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(original)
		root, err := db.Gateways.GetRoot(ctx, gatewayA)
		check(err)
		tracer.before = once("COMMIT", cancel)
		err = c.gateway(ctx, *root)
		ctx = original
		if err == nil {
			t.Error("a cancelled drop was not reported")
		}
		expect("cancelled")
	})
	settled := func(status string) int {
		t.Helper()
		var n int
		check(pool.QueryRow(ctx, "SELECT count(*) FROM "+tables+"operation_audits WHERE status = $1", status).Scan(&n))
		return n
	}
	t.Run("interrupted audits are settled", func(t *testing.T) {
		reset()
		if settled("in-progress") != 1 {
			t.Fatal("an unconfirmed commit must stay unfinished")
		}
		delete(pods, gatewayA)
		check(c.tick(ctx))
		pods[gatewayA] = []surge.SurgePod{pod}
		if settled("in-progress") != 0 || settled("completed") != 0 {
			t.Fatal("a drop that did not happen was not recorded as failed")
		}
		_, err := pool.Exec(ctx, "DELETE FROM "+tables+"operation_audits")
		check(err)
	})
	t.Run("only the orphan goes", func(t *testing.T) {
		reset()
		var waited []error
		tracer.before = once("COMMIT", func() {
			for _, q := range []string{
				"UPDATE " + tables + "gateways SET updated_at = updated_at + 1 " + byID,
				"INSERT INTO " + tables + "gateway_assignments (gateway_id, uid, slug, source, state, epoch, created_at, updated_at) VALUES ('" + gatewayA + "', 'anchor-" + suffix + "', 'alice', 'migrate-user', 'quiescing', 1, 100, 100)",
				"UPDATE " + tables + "agent_stores SET recorded_at = recorded_at + 1 WHERE store_id = '" + anchoredStoreA + "'",
			} {
				err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
					_, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '50ms'; "+q)
					return err
				})
				waited = append(waited, err)
			}
		})
		confirming = func() {
			err := pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '50ms'; ALTER SCHEMA "+orphanA+" RENAME TO state_cleanup_moved_"+suffix+"; ALTER SCHEMA "+liveA+" RENAME TO "+orphanA)
				return err
			})
			if platformstate.SQLState(err) != "57014" {
				t.Errorf("another schema took the name after the identity check: %v", err)
			}
		}
		root, err := db.Gateways.GetRoot(ctx, gatewayA)
		check(err)
		interrupted, cancel := context.WithCancel(ctx)
		defer cancel()
		tracer.after = once("COMMIT", cancel)
		check(c.gateway(interrupted, *root))
		if len(waited) != 3 {
			t.Fatalf("commit hook saw %d writers", len(waited))
		}
		for _, err := range waited {
			if platformstate.SQLState(err) != "55P03" {
				t.Errorf("a writer passed the fence: %v", err)
			}
		}
		reset()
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
		_, err = pool.Exec(ctx, "UPDATE "+tables+"operation_audits SET status = 'in-progress', completed_at = NULL, outcome = NULL")
		check(err)
		check(c.tick(ctx))
		if settled("completed") != 1 {
			t.Fatal("a drop whose audit was interrupted was not recorded as completed")
		}
	})
	t.Run("standing cost", func(t *testing.T) {
		c.setCleanPod(gatewayC, "")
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
	for _, tc := range []struct{ name, status, shard string }{
		{"retired", "retired", ""},
		{"moved shard", "paused", "agent_store_02"},
	} {
		t.Run("settle after "+tc.name, func(t *testing.T) {
			_, err := pool.Exec(ctx, "UPDATE "+tables+"operation_audits SET status = 'in-progress', completed_at = NULL, outcome = NULL")
			check(err)
			_, err = pool.Exec(ctx, "UPDATE "+tables+"gateways SET desired_status=$2, agent_store_shard_id=NULLIF($3,'') WHERE gateway_id=$1", gatewayA, tc.status, tc.shard)
			check(err)
			if err := c.tick(ctx); err != nil || settled("completed") != 1 {
				t.Errorf("interrupted audit must settle on its original cell after %s: %v", tc.name, err)
			}
		})
	}
	t.Run("clean pod is rechecked", func(t *testing.T) {
		root, err := db.Gateways.GetRoot(ctx, gatewayC)
		check(err)
		check(c.gateway(ctx, *root))
		extra, _ := makeStore(gatewayC, "late", "state", old, false)
		defer admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+extra+" CASCADE")
		now := time.Now().Add(2 * time.Hour)
		c.now = func() time.Time { return now }
		defer func() { c.now = time.Now }()
		check(c.gateway(ctx, *root))
		if present()[extra] || !present()[liveC] {
			t.Error("unchanged pod hid an orphan past the rescan interval")
		}
	})
	t.Run("unknown creation time", func(t *testing.T) {
		root, err := db.Gateways.GetRoot(ctx, gatewayC)
		check(err)
		c.setCleanPod(gatewayC, "")
		ns, _ := makeStore(gatewayC, "undated", "legacy", old, false)
		defer admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+ns+" CASCADE")
		_, err = admin.Exec(ctx, "UPDATE "+ns+".schema_meta SET created_at=NULL")
		check(err)
		if err := c.gateway(ctx, *root); err != nil || !present()[ns] {
			t.Errorf("undated schema should be skipped: %v", err)
		}
	})
	t.Run("blocked oldest does not starve next orphan", func(t *testing.T) {
		root, err := db.Gateways.GetRoot(ctx, gatewayB)
		check(err)
		live, id := makeStore(gatewayB, "liveb", "state", old, false)
		next, _ := makeStore(gatewayB, "next", "state", old, false)
		p := pod
		p.UID, p.Name = "pod-b", gatewayB+"-0"
		pods[gatewayB] = []surge.SurgePod{p}
		reported[p.UID] = surge.PodStateStore{Schema: live, StoreID: id}
		_, err = admin.Exec(ctx, "CREATE VIEW "+live+".external AS SELECT meta_key FROM "+otherB+".schema_meta")
		check(err)
		if err := c.gateway(ctx, *root); err == nil || !present()[next] {
			t.Fatal("first attempt must stop at the external dependency")
		}
		if err := c.gateway(ctx, *root); err != nil || present()[next] || !present()[otherB] || !present()[live] {
			t.Errorf("second attempt did not advance safely: %v", err)
		}
	})
	for _, tc := range []struct{ name, write string }{
		{"identity", ".openclaw_schema_meta SET store_id = '" + anchoredStoreA + "'"},
		{"delivery", ".delivery_queue_entries SET status = 'pending' WHERE id = 'd2'"},
	} {
		t.Run("writer changes "+tc.name, func(t *testing.T) {
			reset()
			c.setCleanPod(gatewayC, "")
			root, err := db.Gateways.GetRoot(ctx, gatewayC)
			check(err)
			ns, _ := makeStore(gatewayC, tc.name, "state", old-20, true)
			tx, err := pool.Begin(ctx)
			check(err)
			defer tx.Rollback(ctx)
			_, err = tx.Exec(ctx, "UPDATE "+ns+tc.write)
			check(err)
			tracer.before = once("DROP TABLE", func() { check(tx.Commit(ctx)) })
			if err := c.gateway(ctx, *root); platformstate.SQLState(err) != "55P03" || !present()[ns] {
				t.Errorf("cleanup did not defer to an active %s writer: %v", tc.name, err)
			}
			_ = tx.Rollback(ctx)
			_, err = admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+ns+" CASCADE")
			check(err)
		})
	}
	t.Run("live identity changes after discovery", func(t *testing.T) {
		reset()
		c.setCleanPod(gatewayC, "")
		root, err := db.Gateways.GetRoot(ctx, gatewayC)
		check(err)
		ns, _ := makeStore(gatewayC, "changed", "state", old-50, false)
		defer admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+ns+" CASCADE")
		query := "UPDATE " + liveC + ".openclaw_schema_meta SET store_id=$1"
		tracer.after = once("SELECT PG_ADVISORY_XACT_LOCK", func() {
			_, err := admin.Exec(ctx, query, anchoredStoreA)
			check(err)
		})
		if err := c.gateway(ctx, *root); err == nil || !present()[ns] {
			t.Errorf("cleanup accepted a stale live identity: %v", err)
		}
		_, err = admin.Exec(ctx, query, liveStoreC)
		check(err)
	})
	t.Run("empty identity", func(t *testing.T) {
		reset()
		c.setCleanPod(gatewayC, "")
		root, err := db.Gateways.GetRoot(ctx, gatewayC)
		check(err)
		ns, _ := makeStore(gatewayC, "empty", "state", old-50, false)
		defer admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+ns+" CASCADE")
		_, err = admin.Exec(ctx, "UPDATE "+ns+".openclaw_schema_meta SET store_id=''")
		check(err)
		check(c.gateway(ctx, *root))
		if !present()[ns] {
			t.Error("schema without an identity was removed")
		}
	})
	t.Run("surge after audit creation", func(t *testing.T) {
		reset()
		c.setCleanPod(gatewayC, "")
		root, err := db.Gateways.GetRoot(ctx, gatewayC)
		check(err)
		ns, _ := makeStore(gatewayC, "surge", "state", old-30, false)
		defer admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+ns+" CASCADE")
		before := audits()
		list := c.pods
		defer func() { c.pods = list }()
		c.pods = func(ctx context.Context, id string) ([]surge.SurgePod, error) {
			if audits() > before {
				return []surge.SurgePod{podC, pod}, nil
			}
			return list(ctx, id)
		}
		if err := c.gateway(ctx, *root); err == nil || !present()[ns] || settled("in-progress") != 0 {
			t.Errorf("cleanup committed or left an open audit during a surge: %v", err)
		}
	})
	t.Run("unsettled drop blocks retry", func(t *testing.T) {
		reset()
		delete(pods, gatewayB)
		ns, _ := makeStore(gatewayC, "retry", "state", old-70, false)
		root, err := db.Gateways.GetRoot(ctx, gatewayC)
		check(err)
		c.setCleanPod(gatewayC, "")
		tx, err := pool.Begin(ctx)
		check(err)
		_, err = tx.Exec(ctx, "LOCK TABLE "+tables+"agent_stores IN ROW EXCLUSIVE MODE")
		check(err)
		if err := c.gateway(ctx, *root); err == nil {
			t.Error("expected platform contention")
		}
		check(tx.Rollback(ctx))
		tag, err := pool.Exec(ctx, "UPDATE "+tables+"operation_audits SET status='in-progress',completed_at=NULL,outcome=NULL WHERE mutation->>'schema'=$1", ns)
		check(err)
		if tag.RowsAffected() != 1 {
			t.Fatal("missing interrupted audit")
		}
		before := audits()
		connect := c.connect
		c.connect = func(context.Context, string) (*pgx.Conn, error) {
			c.connect = connect
			return nil, errors.New("temporary outage")
		}
		if err := c.tick(ctx); err == nil || !present()[ns] || audits() != before {
			t.Errorf("unsettled attempt was retried: %v", err)
		}
		check(c.tick(ctx))
		if present()[ns] || settled("in-progress") != 0 {
			t.Error("settled attempt did not retry")
		}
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

type countingTracer struct {
	n             int
	last          string
	before, after func(string)
}

func (c *countingTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.n++
	c.last = data.SQL
	if c.before != nil {
		c.before(data.SQL)
	}
	return ctx
}

func (c *countingTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
	if c.after != nil {
		c.after(c.last)
	}
}
