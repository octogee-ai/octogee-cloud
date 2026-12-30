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
	"slices"
	"strconv"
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
		{"shared", -1, 16}, {"shared", 16, 16}, {"shared", 40, 16}, {"shared", 80, 16},
		{"shared", 12, 12}, {"shared", 8, 8}, {"shared", 6, 6}, {"shared", 0, 0},
		{"unclaimed", -1, 8}, {"unclaimed", 8, 8}, {"unclaimed", 16, 8}, {"unclaimed", 40, 8}, {"unclaimed", 80, 8},
		{"unclaimed", 4, 4}, {"unclaimed", 0, 0},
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
	if limit != 16 || owner != storeRole("shared", s.scope+":"+s.id) {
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

type simRole struct {
	canLogin  bool
	connLimit int
	parents   []string
	adopted   bool
	dbPrivs   map[string]bool
	config    map[string]string
}

type simRow struct {
	vals []any
}

func (r simRow) Scan(dest ...any) error {
	for i := range dest {
		switch d := dest[i].(type) {
		case *bool:
			*d = r.vals[i].(bool)
		case *int:
			*d = r.vals[i].(int)
		case *string:
			*d = r.vals[i].(string)
		default:
			return fmt.Errorf("unsupported scan dest %T", dest[i])
		}
	}
	return nil
}

type simStringRows struct {
	pgx.Rows
	items []string
	idx   int
}

func (r *simStringRows) Close()                                       {}
func (r *simStringRows) Err() error                                   { return nil }
func (r *simStringRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *simStringRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *simStringRows) Next() bool {
	r.idx++
	return r.idx <= len(r.items)
}
func (r *simStringRows) Scan(dest ...any) error {
	*(dest[0].(*string)) = r.items[r.idx-1]
	return nil
}
func (r *simStringRows) Values() ([]any, error) { return []any{r.items[r.idx-1]}, nil }
func (r *simStringRows) RawValues() [][]byte    { return nil }
func (r *simStringRows) Conn() *pgx.Conn        { return nil }

type pgCatalogSimTx struct {
	pgx.Tx
	db                  string
	admin               string
	canSetTempFileLimit bool
	roles               map[string]*simRole
}

func newPgCatalogSimTx(db string) *pgCatalogSimTx {
	return &pgCatalogSimTx{
		db:                  db,
		admin:               "octogee_admin",
		canSetTempFileLimit: true,
		roles:               map[string]*simRole{},
	}
}

func unquoteIdent(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
	}
	return s
}

func (tx *pgCatalogSimTx) ensureRole(name string) *simRole {
	r := tx.roles[name]
	if r == nil {
		r = &simRole{connLimit: -1, dbPrivs: map[string]bool{}, config: map[string]string{}}
		tx.roles[name] = r
	}
	return r
}

func (tx *pgCatalogSimTx) Query(_ context.Context, q string, args ...any) (pgx.Rows, error) {
	if strings.Contains(q, "FROM pg_auth_members") {
		name := args[0].(string)
		var parents []string
		if r := tx.roles[name]; r != nil {
			parents = slices.Clone(r.parents)
		}
		return &simStringRows{items: parents}, nil
	}
	return nil, fmt.Errorf("unexpected query: %s", q)
}

func (tx *pgCatalogSimTx) QueryRow(_ context.Context, q string, args ...any) pgx.Row {
	switch {
	case strings.Contains(q, "FROM pg_namespace"):
		return simRow{vals: []any{false}}
	case strings.Contains(q, "SELECT current_database(),current_user"):
		return simRow{vals: []any{tx.db, tx.admin}}
	case strings.Contains(q, "SELECT EXISTS(SELECT FROM pg_roles WHERE rolname=$1)"):
		_, ok := tx.roles[args[0].(string)]
		return simRow{vals: []any{ok}}
	case strings.Contains(q, "count(DISTINCT a.privilege_type) = 2"):
		r := tx.ensureRole(args[0].(string))
		return simRow{vals: []any{r.adopted, r.dbPrivs["CONNECT"] && r.dbPrivs["CREATE"]}}
	case strings.Contains(q, "privilege_type = 'CONNECT'") && strings.Contains(q, "privilege_type = 'CREATE'"):
		r := tx.ensureRole(args[0].(string))
		return simRow{vals: []any{r.adopted, r.dbPrivs["CONNECT"], r.dbPrivs["CREATE"]}}
	case strings.Contains(q, "has_parameter_privilege"):
		return simRow{vals: []any{tx.canSetTempFileLimit}}
	case strings.Contains(q, "SELECT rolconnlimit FROM pg_roles WHERE rolname=$1"):
		r := tx.ensureRole(args[0].(string))
		return simRow{vals: []any{r.connLimit}}
	case strings.Contains(q, "SELECT quote_literal($1::text)"):
		return simRow{vals: []any{"'" + strings.ReplaceAll(args[0].(string), "'", "''") + "'"}}
	default:
		panic("unexpected QueryRow: " + q)
	}
}

func (tx *pgCatalogSimTx) Exec(_ context.Context, stmt string, _ ...any) (pgconn.CommandTag, error) {
	switch {
	case strings.HasPrefix(stmt, "SET LOCAL "), strings.HasPrefix(stmt, "SELECT pg_advisory_xact_lock"):
		return pgconn.CommandTag{}, nil
	case strings.HasPrefix(stmt, "CREATE ROLE "):
		rest := strings.TrimPrefix(stmt, "CREATE ROLE ")
		fields := strings.Fields(rest)
		r := tx.ensureRole(unquoteIdent(fields[0]))
		r.canLogin = slices.Contains(fields, "LOGIN")
		for i := 0; i+2 < len(fields); i++ {
			if fields[i] == "CONNECTION" && fields[i+1] == "LIMIT" {
				n, _ := strconv.Atoi(fields[i+2])
				r.connLimit = n
			}
		}
	case strings.HasPrefix(stmt, "GRANT ") && strings.Contains(stmt, " ON DATABASE "):
		rest := strings.TrimPrefix(stmt, "GRANT ")
		privPart, afterOn, _ := strings.Cut(rest, " ON DATABASE ")
		_, grantee, _ := strings.Cut(afterOn, " TO ")
		r := tx.ensureRole(unquoteIdent(grantee))
		for _, p := range strings.Split(privPart, ",") {
			r.dbPrivs[strings.TrimSpace(p)] = true
		}
	case strings.HasPrefix(stmt, "REVOKE ") && strings.Contains(stmt, " ON DATABASE "):
		rest := strings.TrimPrefix(stmt, "REVOKE ")
		privPart, afterOn, _ := strings.Cut(rest, " ON DATABASE ")
		_, grantee, _ := strings.Cut(afterOn, " FROM ")
		r := tx.ensureRole(unquoteIdent(grantee))
		for _, p := range strings.Split(privPart, ",") {
			delete(r.dbPrivs, strings.TrimSpace(p))
		}
	case strings.HasPrefix(stmt, "GRANT ") && strings.Contains(stmt, " WITH INHERIT TRUE, SET TRUE"):
		rest := strings.TrimPrefix(stmt, "GRANT ")
		rolePart, _, _ := strings.Cut(rest, " TO ")
		tx.ensureRole(unquoteIdent(rolePart)).adopted = true
	case strings.HasPrefix(stmt, "GRANT "):
		rest := strings.TrimPrefix(stmt, "GRANT ")
		parent, member, _ := strings.Cut(rest, " TO ")
		pName, mName := unquoteIdent(parent), unquoteIdent(member)
		r := tx.ensureRole(mName)
		if !slices.Contains(r.parents, pName) {
			r.parents = append(r.parents, pName)
		}
	case strings.HasPrefix(stmt, "REVOKE "):
		rest := strings.TrimPrefix(stmt, "REVOKE ")
		parent, member, _ := strings.Cut(rest, " FROM ")
		pName, mName := unquoteIdent(parent), unquoteIdent(member)
		if r := tx.roles[mName]; r != nil {
			r.parents = slices.DeleteFunc(r.parents, func(v string) bool { return v == pName })
		}
	case strings.HasPrefix(stmt, "ALTER ROLE "):
		rest := strings.TrimPrefix(stmt, "ALTER ROLE ")
		fields := strings.Fields(rest)
		name := unquoteIdent(fields[0])
		r := tx.ensureRole(name)
		if len(fields) == 1 {
			return pgconn.CommandTag{}, nil
		}
		switch {
		case fields[1] == "SET":
			_, setExpr, _ := strings.Cut(rest, " SET ")
			k, v, _ := strings.Cut(setExpr, "=")
			param := strings.TrimSpace(k)
			if param == "temp_file_limit" && !tx.canSetTempFileLimit {
				return pgconn.CommandTag{}, fmt.Errorf(`ERROR: permission denied to set parameter "temp_file_limit" (SQLSTATE 42501)`)
			}
			r.config[param] = unquoteIdent(v)
		case fields[1] == "CONNECTION" && fields[2] == "LIMIT":
			n, _ := strconv.Atoi(fields[3])
			r.connLimit = n
		case fields[1] == "LOGIN":
			r.canLogin = true
		}
	default:
		return pgconn.CommandTag{}, fmt.Errorf("unexpected Exec: %s", stmt)
	}
	return pgconn.CommandTag{}, nil
}

func TestGatewayStoreHardeningConnectionLimitsTimeoutsAndCreatePrivilege(t *testing.T) {
	uid, slug := "alice", "alice-builder"
	isoRoot := platformstate.GatewayRoot{GatewayID: "gw-iso", GatewayClass: "isolated", OwnerUID: &uid, BuilderSlug: &slug}
	sharedRoot := platformstate.GatewayRoot{GatewayID: "gw-shared", GatewayClass: "shared"}
	user := &platformstate.PlatformUserRecord{UID: uid, Slug: &slug}
	baseEnv := map[string]string{
		"OPENCLAW_AGENT_STORE_ADMIN_DSN":  "postgresql://admin/octogee_agents",
		"OPENCLAW_AGENT_STORE_CLIENT_DSN": "postgresql://client/octogee_agents?sslmode=require",
	}

	// 1. Verify connection limits (8 isolated, 16 shared) and role-scoped timeouts/temp_file_limit.
	tx := newPgCatalogSimTx("octogee_agents")
	isoStore, err := resolveStore(isoRoot, user, baseEnv)
	if err != nil {
		t.Fatalf("resolveStore isolated: %v", err)
	}
	sharedStore, err := resolveStore(sharedRoot, nil, baseEnv)
	if err != nil {
		t.Fatalf("resolveStore shared: %v", err)
	}
	if err := isoStore.issue(t.Context(), tx, "tok-iso", func() error { return nil }); err != nil {
		t.Fatalf("isolated issue: %v", err)
	}
	if err := sharedStore.issue(t.Context(), tx, "tok-shared", func() error { return nil }); err != nil {
		t.Fatalf("shared issue: %v", err)
	}

	isoLogin := tx.roles[isoStore.login()]
	sharedLogin := tx.roles[sharedStore.login()]
	if isoLogin == nil || isoLogin.connLimit != 8 {
		t.Fatalf("expected isolated CONNECTION LIMIT 8, got %+v", isoLogin)
	}
	if sharedLogin == nil || sharedLogin.connLimit != 16 {
		t.Fatalf("expected shared CONNECTION LIMIT 16, got %+v", sharedLogin)
	}

	wantGuardrails := map[string]string{
		"statement_timeout":                   "15s",
		"idle_in_transaction_session_timeout": "30s",
		"lock_timeout":                        "5s",
		"temp_file_limit":                     "64MB",
	}
	for label, roleName := range map[string]string{
		"isolated owner": isoStore.binding().Owner,
		"isolated login": isoStore.login(),
		"shared owner":   sharedStore.binding().Owner,
		"shared login":   sharedStore.login(),
	} {
		role := tx.roles[roleName]
		if role == nil {
			t.Fatalf("missing %s role %q", label, roleName)
		}
		for k, want := range wantGuardrails {
			if got := role.config[k]; got != want {
				t.Fatalf("%s (%s) config[%q] = %q, want %q", label, roleName, k, got, want)
			}
		}
	}

	// 1b. Non-superuser CREATEROLE admin lacking SET privilege on temp_file_limit still configures USERSET timeouts cleanly.
	txNoTempPriv := newPgCatalogSimTx("octogee_agents")
	txNoTempPriv.canSetTempFileLimit = false
	if err := isoStore.issue(t.Context(), txNoTempPriv, "tok-iso-scoped", func() error { return nil }); err != nil {
		t.Fatalf("scoped CREATEROLE admin issue without temp_file_limit privilege: %v", err)
	}
	for label, roleName := range map[string]string{
		"scoped owner": isoStore.binding().Owner,
		"scoped login": isoStore.login(),
	} {
		role := txNoTempPriv.roles[roleName]
		if role == nil {
			t.Fatalf("missing %s role %q", label, roleName)
		}
		for k, want := range map[string]string{
			"statement_timeout":                   "15s",
			"idle_in_transaction_session_timeout": "30s",
			"lock_timeout":                        "5s",
		} {
			if got := role.config[k]; got != want {
				t.Fatalf("%s (%s) config[%q] = %q, want %q", label, roleName, k, got, want)
			}
		}
		if _, hasTemp := role.config["temp_file_limit"]; hasTemp {
			t.Fatalf("%s (%s) unexpectedly set temp_file_limit without parameter privilege: %v", label, roleName, role.config)
		}
	}

	// 2. Verify clamping of unlimited (-1) and legacy (40/80) limits while preserving holds (0) and existing positive limits <= budget (including shared connlimit=8).
	for _, tc := range []struct {
		store gatewayStore
		prior int
		want  int
	}{
		{isoStore, -1, 8},
		{isoStore, 40, 8},
		{isoStore, 16, 8},
		{isoStore, 8, 8},
		{isoStore, 4, 4},
		{isoStore, 0, 0},
		{sharedStore, -1, 16},
		{sharedStore, 80, 16},
		{sharedStore, 40, 16},
		{sharedStore, 16, 16},
		{sharedStore, 12, 12},
		{sharedStore, 8, 8},
		{sharedStore, 0, 0},
	} {
		txClamp := newPgCatalogSimTx("octogee_agents")
		txClamp.ensureRole(tc.store.login()).connLimit = tc.prior
		if err := tc.store.issue(t.Context(), txClamp, "tok-clamp", func() error { return nil }); err != nil {
			t.Fatalf("clamp %s/%d: %v", tc.store.owner, tc.prior, err)
		}
		if got := txClamp.roles[tc.store.login()].connLimit; got != tc.want {
			t.Fatalf("clamp %s prior=%d: got %d, want %d", tc.store.owner, tc.prior, got, tc.want)
		}
	}

	// 3. When OCTOGEE_WITHHOLD_AGENT_STORE_CREATE=true, pre-existing CREATE ON DATABASE is revoked on reconcile while CONNECT is granted.
	withholdEnv := map[string]string{
		"OPENCLAW_AGENT_STORE_ADMIN_DSN":      baseEnv["OPENCLAW_AGENT_STORE_ADMIN_DSN"],
		"OPENCLAW_AGENT_STORE_CLIENT_DSN":     baseEnv["OPENCLAW_AGENT_STORE_CLIENT_DSN"],
		"OCTOGEE_WITHHOLD_AGENT_STORE_CREATE": "true",
	}
	hardenedIso, err := resolveStore(isoRoot, user, withholdEnv)
	if err != nil {
		t.Fatalf("resolveStore withholdCreate: %v", err)
	}
	isoOwner := hardenedIso.binding().Owner
	if !tx.roles[isoOwner].dbPrivs["CREATE"] {
		t.Fatalf("expected baseline owner role to start with CREATE before withhold reconcile")
	}
	if err := hardenedIso.issue(t.Context(), tx, "tok-iso-hardened", func() error { return nil }); err != nil {
		t.Fatalf("hardened issue: %v", err)
	}
	if !tx.roles[isoOwner].dbPrivs["CONNECT"] || tx.roles[isoOwner].dbPrivs["CREATE"] {
		t.Fatalf("expected CONNECT=true and CREATE=false after withhold reconcile, got %v", tx.roles[isoOwner].dbPrivs)
	}
}

func TestPostgresGatewayStoreNonSuperuserCreateRoleAdmin(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := t.Context()
	conn, err := connectAgentStore(ctx, dsn)
	if err != nil {
		t.Fatalf("test database unavailable: %v", err)
	}
	defer conn.Close(ctx)

	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)

	suffix := fmt.Sprintf("%x", time.Now().UnixNano())
	scopedAdmin := "octogee_scoped_admin_" + suffix
	qAdmin := pgx.Identifier{scopedAdmin}.Sanitize()
	qDB := pgx.Identifier{conn.Config().Database}.Sanitize()

	for _, stmt := range []string{
		"CREATE ROLE " + qAdmin + " NOLOGIN NOSUPERUSER NOCREATEDB CREATEROLE NOREPLICATION NOBYPASSRLS",
		"GRANT " + qAdmin + " TO CURRENT_USER WITH SET TRUE",
		"GRANT CONNECT, CREATE ON DATABASE " + qDB + " TO " + qAdmin + " WITH GRANT OPTION",
		"SET LOCAL ROLE " + qAdmin,
	} {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			t.Fatalf("setup scoped CREATEROLE admin (%s): %v", stmt, err)
		}
	}

	var isSuper, canCreateRole, canSetTemp bool
	if err := tx.QueryRow(ctx, `
		SELECT rolsuper, rolcreaterole, has_parameter_privilege(current_user, 'temp_file_limit', 'SET')
		FROM pg_roles WHERE rolname = current_user`).Scan(&isSuper, &canCreateRole, &canSetTemp); err != nil {
		t.Fatal(err)
	}
	if isSuper || !canCreateRole || canSetTemp {
		t.Fatalf("expected non-superuser CREATEROLE without temp_file_limit privilege, got super=%t createrole=%t canSetTemp=%t", isSuper, canCreateRole, canSetTemp)
	}

	s := gatewayStore{id: "scoped-" + suffix, scope: conn.Config().Database, owner: "shared"}
	if err := s.issue(ctx, tx, "fixture-scoped-token", func() error { return nil }); err != nil {
		t.Fatalf("issue under non-superuser CREATEROLE admin failed: %v", err)
	}

	for _, roleName := range []string{s.binding().Owner, s.login()} {
		var rolconfig []string
		if err := tx.QueryRow(ctx, "SELECT COALESCE(rolconfig, '{}'::text[]) FROM pg_roles WHERE rolname = $1", roleName).Scan(&rolconfig); err != nil {
			t.Fatalf("read rolconfig for %s: %v", roleName, err)
		}
		for _, want := range []string{
			"statement_timeout=15s",
			"idle_in_transaction_session_timeout=30s",
			"lock_timeout=5s",
		} {
			if !slices.Contains(rolconfig, want) {
				t.Fatalf("role %s missing %q in rolconfig %v", roleName, want, rolconfig)
			}
		}
		for _, entry := range rolconfig {
			if strings.HasPrefix(entry, "temp_file_limit=") {
				t.Fatalf("role %s unexpectedly configured temp_file_limit without parameter privilege: %v", roleName, rolconfig)
			}
		}
	}
}
