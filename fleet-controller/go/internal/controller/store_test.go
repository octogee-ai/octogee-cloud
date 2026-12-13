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
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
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

func TestPostgresGatewayStore(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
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
	if limit != 40 || owner != storeRole("shared", s.scope+":"+s.id) {
		t.Fatal("gateway role was not scoped to shared slot")
	}
	if _, err := tx.Exec(ctx, "ALTER ROLE "+pgx.Identifier{s.login()}.Sanitize()+" CONNECTION LIMIT 0"); err != nil {
		t.Fatal(err)
	}
	if err := s.issue(ctx, tx, "fixture-refresh", check); err != nil {
		t.Fatal(err)
	}
	read()
	if limit != 0 {
		t.Fatal("issued through a migration hold")
	}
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
