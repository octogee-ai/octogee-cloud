package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func TestGatewayStoreIdentity(t *testing.T) {
	uid, slug, cell := "alice", "alice-builder", "agent_store_02"
	root := platformstate.GatewayRoot{GatewayID: "gw-a", GatewayClass: "isolated", OwnerUID: &uid, BuilderSlug: &slug}
	u := &platformstate.PlatformUserRecord{UID: uid, Slug: &slug, AgentStoreShardID: &cell}
	env := map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": "postgresql://admin/other", "OPENCLAW_AGENT_STORE_CLIENT_DSN": "postgresql://client/other"}
	if _, err := resolveStore(root, u, env); err == nil {
		t.Fatal("unconfigured cell fell back to default")
	}
	env["AGENT_STORE_CELL_ADMIN_DSNS"] = `{"agent_store_02":"postgresql://admin/fleettest"}`
	env["AGENT_STORE_CELL_DSNS"] = `{"agent_store_02":"postgresql://client/fleettest?sslmode=require"}`
	s, err := resolveStore(root, u, env)
	if err != nil {
		t.Fatal(err)
	}
	if s.cell != cell || s.owner != "builder:alice" || s.login() != "octogee_gateway_3c8c685a9f29db879eb91794" {
		t.Fatal("incompatible scoped identity")
	}
	endpoint, _ := url.Parse(s.endpoint("synthetic:/@"))
	pass, _ := endpoint.User.Password()
	if endpoint.User.Username() != s.login() || pass != "synthetic:/@" || endpoint.Host != "client" || endpoint.Query().Get("sslmode") != "require" {
		t.Fatal("incorrect client endpoint")
	}
	other := defaultCell
	u.Slug = &other
	if _, err := resolveStore(root, u, env); err == nil {
		t.Fatal("accepted a changed builder slug")
	}
	u.Slug = &slug
	root.AgentStoreShardID = &other
	if _, err := resolveStore(root, u, env); err == nil {
		t.Fatal("accepted an owner across cells")
	}
	root.AgentStoreShardID = nil
	env["AGENT_STORE_CELL_DSNS"] = `{"agent_store_02":"postgresql://client/other"}`
	if _, err := resolveStore(root, u, env); err == nil {
		t.Fatal("different databases accepted")
	}
}

// Count only the owner grants, never retain role names or statements.
type storeGrantTrace struct {
	pgx.Tx
	membership, database int
}

func (s *storeGrantTrace) Exec(ctx context.Context, stmt string, args ...any) (pgconn.CommandTag, error) {
	if strings.HasPrefix(stmt, "GRANT ") {
		if strings.Contains(stmt, " WITH INHERIT ") {
			s.membership++
		}
		if strings.Contains(stmt, " ON DATABASE ") {
			s.database++
		}
	}
	return s.Tx.Exec(ctx, stmt, args...)
}

func TestPostgresGatewayStoreRefreshLimits(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := t.Context()
	conn, err := connectAgentStore(ctx, dsn)
	if err != nil {
		t.Fatal("test database unavailable")
	}
	defer conn.Close(ctx)
	for _, tc := range []struct {
		owner       string
		prior, want int
	}{
		{"shared", -1, 80}, {"shared", 16, 80}, {"shared", 40, 80}, {"shared", 100, 80}, {"shared", 64, 64},
		{"shared", 24, 24}, {"shared", 0, 0}, {"unclaimed", 16, 40}, {"unclaimed", 80, 40},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.owner, tc.prior), func(t *testing.T) {
			tx, err := conn.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			s := gatewayStore{id: fmt.Sprintf("fixture-%d", time.Now().UnixNano()), scope: conn.Config().Database, owner: tc.owner}
			if _, err := tx.Exec(ctx, fmt.Sprintf("CREATE ROLE %s LOGIN CONNECTION LIMIT %d", pgx.Identifier{s.login()}.Sanitize(), tc.prior)); err != nil {
				t.Fatal(err)
			}
			if err := s.issue(ctx, tx, "fixture-refresh", func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			var got int
			if err := tx.QueryRow(ctx, "SELECT rolconnlimit FROM pg_roles WHERE rolname=$1", s.login()).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("login limit %d, want %d", got, tc.want)
			}
		})
	}
}

func TestPostgresGatewayStore(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	if u, err := url.Parse(dsn); err == nil && (u.Scheme == "postgresql" || u.Scheme == "postgres") {
		// Exercise the published Node DSN format against real PostgreSQL.
		q := u.Query()
		q.Set("uselibpqcompat", "true")
		u.RawQuery = q.Encode()
		dsn = u.String()
	}
	conn, err := connectAgentStore(ctx, dsn)
	if err != nil {
		t.Fatal("test database unavailable")
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	s := gatewayStore{id: fmt.Sprintf("fixture-%d", time.Now().UnixNano()), scope: conn.Config().Database, owner: "shared"}
	calls := 0
	check := func() error { calls++; return nil }
	if err := s.issue(ctx, tx, "synthetic", check); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("missing before/after fence: %d", calls)
	}
	var limit int
	var owner string
	read := func() {
		if err := tx.QueryRow(ctx, "SELECT m.rolconnlimit, r.rolname FROM pg_auth_members a JOIN pg_roles m ON m.oid=a.member JOIN pg_roles r ON r.oid=a.roleid WHERE m.rolname=$1", s.login()).Scan(&limit, &owner); err != nil {
			t.Fatal(err)
		}
	}
	read()
	if limit != 80 || owner != storeRole("shared", s.scope+":"+s.id) {
		t.Fatal("gateway role was not scoped to shared slot")
	}
	refresh := func(membership, database int) {
		t.Helper()
		trace := &storeGrantTrace{Tx: tx}
		if err := s.issue(ctx, trace, "fixture-refresh", check); err != nil {
			t.Fatal(err)
		}
		if trace.membership != membership || trace.database != database {
			t.Fatalf("owner grant writes: membership=%d database=%d, want %d and %d", trace.membership, trace.database, membership, database)
		}
	}
	// Keep the migration hold through every grant repair below.
	if _, err := tx.Exec(ctx, "ALTER ROLE "+pgx.Identifier{s.login()}.Sanitize()+" CONNECTION LIMIT 0"); err != nil {
		t.Fatal(err)
	}
	qOwner, qDB := pgx.Identifier{owner}.Sanitize(), pgx.Identifier{s.scope}.Sanitize()
	for _, privilege := range []string{"CONNECT", "CREATE"} {
		if _, err := tx.Exec(ctx, "REVOKE "+privilege+" ON DATABASE "+qDB+" FROM "+qOwner); err != nil {
			t.Fatal(err)
		}
		refresh(0, 1)
	}
	for _, option := range []string{"INHERIT", "SET"} {
		if _, err := tx.Exec(ctx, "GRANT "+qOwner+" TO CURRENT_USER WITH "+option+" FALSE"); err != nil {
			t.Fatal(err)
		}
		refresh(1, 0)
	}
	refresh(0, 0)
	read()
	if limit != 0 {
		t.Fatal("issued through a migration hold")
	}
	t.Run("legacy shared login", func(t *testing.T) {
		// A separate transaction scope leaves the original slot intact for retirement.
		nested, err := tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer nested.Rollback(ctx)
		legacy := storeRole("shared", s.scope)
		qLegacy := pgx.Identifier{legacy}.Sanitize()
		qLogin := pgx.Identifier{s.login()}.Sanitize()
		for _, sql := range []string{"CREATE ROLE " + qLegacy + " NOLOGIN", "REVOKE " + qOwner + " FROM " + qLogin, "GRANT " + qLegacy + " TO " + qLogin} {
			if _, err := nested.Exec(ctx, sql); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.issue(ctx, nested, "refresh", check); err != nil {
			t.Fatal(err)
		}
		var parents []string
		if err := nested.QueryRow(ctx, "SELECT array_agg(parent.rolname::text) FROM pg_auth_members m JOIN pg_roles parent ON parent.oid=m.roleid WHERE m.member=$1::regrole", s.login()).Scan(&parents); err != nil {
			t.Fatal(err)
		}
		if len(parents) != 1 || parents[0] != legacy {
			t.Fatalf("legacy refresh changed membership: %v", parents)
		}
		var defaultRole bool
		if err := nested.QueryRow(ctx, "SELECT COALESCE($2 = ANY(rolconfig),false) FROM pg_roles WHERE rolname=$1", s.login(), "role="+legacy).Scan(&defaultRole); err != nil || !defaultRole {
			t.Fatalf("legacy login must default to %s: %v", legacy, err)
		}
		if _, err := nested.Exec(ctx, "GRANT "+qOwner+" TO "+qLogin); err != nil {
			t.Fatal(err)
		}
		if err := s.issue(ctx, nested, "mixed", check); err == nil || err.Error() != "gateway login has a different owner" {
			t.Fatalf("expected ownership conflict, got %v", err)
		}
	})
	t.Run("isolated refresh fences its gateway and user without the legacy fleet lock", func(t *testing.T) {
		isolated := gatewayStore{id: s.id + "-isolated", scope: s.scope, owner: "builder:" + s.id, uid: s.id}
		if err := isolated.issue(ctx, tx, "isolated", check); err != nil {
			t.Fatal(err)
		}
		peer, err := connectAgentStore(ctx, dsn)
		if err != nil {
			t.Fatal("peer connection failed")
		}
		defer peer.Close(ctx)
		// The legacy fleet lock is distinct from the catalog lock for database grants.
		var available bool
		if err := peer.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended('octogee-agent-store-credentials', 0))").Scan(&available); err != nil || !available {
			t.Fatalf("legacy fleet lock unavailable: %v", err)
		}
		for subject, available := range map[string]bool{
			"gateway:" + isolated.id: false, "user:" + isolated.uid: false,
			"gateway:" + isolated.id + "-other": true, "user:" + isolated.uid + "-other": true,
		} {
			var got bool
			if err := peer.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))", "octogee-agent-store-credentials:"+subject).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != available {
				t.Errorf("%s lock availability: %v, want %v", subject, got, available)
			}
		}
	})
	calls = 0
	if err := s.revoke(ctx, tx, check); err != nil {
		t.Fatal(err)
	}
	var login, create bool
	if err := tx.QueryRow(ctx, "SELECT rolcanlogin,has_database_privilege($2,current_database(),'CREATE') FROM pg_roles WHERE rolname=$1", s.login(), owner).Scan(&login, &create); err != nil {
		t.Fatal(err)
	}
	if login || create || calls != 2 {
		t.Fatal("retirement did not fence store access")
	}
	s.owner, s.uid = "builder:alice", "alice"
	if err := s.issue(ctx, tx, "fixture", check); err == nil {
		t.Fatal("changed gateway owner without a handoff")
	}
}

func verifyGatewayStorePublication(t *testing.T, db *platformstate.Store, id string) {
	ctx := context.Background()
	root, err := db.Gateways.GetRoot(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": "postgresql://unused/fleettest", "OPENCLAW_AGENT_STORE_CLIENT_DSN": "postgresql://client/fleettest"}
	s, err := resolveStore(*root, nil, env)
	if err != nil {
		t.Fatal(err)
	}
	enc := func(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/v1/namespaces/fixture/secrets/gateway-auth-token-"+id {
			t.Error("attempted to mutate an already current gateway secret")
			w.WriteHeader(400)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"token": enc("fixture"), "agent-store-dsn": enc(s.endpoint("fixture")), "agent-store-owner": enc(s.owner)}, "metadata": map[string]string{"resourceVersion": "123"}})
	}))
	defer srv.Close()
	d := deploymentReconciler{namespace: "fixture", env: env, store: db, k8s: &kube.Client{Transport: &kube.RoundTripperTransport{BaseURL: srv.URL, Client: srv.Client()}}}
	if err := d.prepareGateway(ctx, *root); err != nil {
		t.Fatal(err)
	}
	root.Revision = "stale"
	if err := d.prepareGateway(ctx, *root); err == nil {
		t.Fatal("stale deployment authority accepted")
	}
}

func TestAgentStoreTransport(t *testing.T) {
	const endpoint = "postgresql://controller:a%40b%2Fc@db.example.test:5432/octogee_agents?application_name=fleet&sslmode="
	for _, mode := range []string{"no-verify", "require", "verify-full", "disable"} {
		t.Run(mode, func(t *testing.T) {
			cfg, err := agentStoreConfig(endpoint + mode)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.User != "controller" || cfg.Password != "a@b/c" || cfg.Database != "octogee_agents" || cfg.RuntimeParams["application_name"] != "fleet" {
				t.Fatal("store connection settings changed")
			}
			if (cfg.TLSConfig != nil) != (mode != "disable") || len(cfg.Fallbacks) != 0 {
				t.Fatal("unexpected store transport or fallback")
			}
			if mode == "verify-full" && (cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != "db.example.test") {
				t.Fatal("lost server verification")
			}
		})
	}
	for _, mode := range []string{"no-verify&sslmode=disable", "verify-full&sslmode=no-verify", "no-verify&ssl=true", "no-verify&broken=%", "unknown"} {
		if _, err := agentStoreConfig(endpoint + mode); err == nil || err.Error() != "invalid agent store connection settings" {
			t.Fatal("ambiguous or invalid settings must fail without exposing the endpoint")
		}
	}
}

func TestCloudAgentStoreTLS(t *testing.T) {
	const raw = "postgresql://admin@db.example.test/octogee_agents?sslmode=verify-ca&uselibpqcompat=true&sslrootcert=../../../../deploy/cloud-sql/octogee-pg-server-ca.pem"
	// pgx otherwise sends the Node-specific flag directly to PostgreSQL.
	cfg, err := agentStoreConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.RuntimeParams["uselibpqcompat"]; ok {
		t.Fatal("unexpected Node startup parameter")
	}
	if cfg.TLSConfig == nil || cfg.TLSConfig.RootCAs == nil || cfg.TLSConfig.VerifyPeerCertificate == nil || len(cfg.Fallbacks) != 0 {
		t.Fatal("instance CA verification missing")
	}
	if cfg.TLSConfig.VerifyPeerCertificate([][]byte{{0}}, nil) == nil {
		t.Fatal("accepted malformed certificate")
	}
}
