package controller

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

var strictPGIdentRe = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// SchemaAdminDB is satisfied by *pgx.Conn, pgx.Tx, and *pgxpool.Pool.
type SchemaAdminDB interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type schemaAdminTxBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

func validAuthorizedSchemaIdent(schemaName string) bool {
	if !strictPGIdentRe.MatchString(schemaName) {
		return false
	}
	if schemaName == "public" || schemaName == "information_schema" || strings.HasPrefix(schemaName, "pg_") {
		return false
	}
	return true
}

func validAuthorizedOwnerIdent(ownerRole string) bool {
	if !strictPGIdentRe.MatchString(ownerRole) {
		return false
	}
	switch ownerRole {
	case "public", "postgres", "cloudsqlsuperuser", "rds_superuser":
		return false
	}
	return !strings.HasPrefix(ownerRole, "pg_")
}

// EnsureAuthorizedSchema pre-creates a tenant PostgreSQL schema owned by
// ownerRole over an admin connection so untrusted tenant roles do not need
// CREATE ON DATABASE. It rejects reserved/unsafe identifiers, verifies
// ownerRole is a non-login, non-privileged (including NOBYPASSRLS) role managed
// by current_user, and executes creation + ownership/ACL verification inside an
// atomic transaction whenever db supports Begin so unexpected grants leave no
// committed schema behind.
func EnsureAuthorizedSchema(ctx context.Context, db SchemaAdminDB, schemaName, ownerRole string) error {
	if db == nil {
		return errors.New("schema administration connection unavailable")
	}
	if !validAuthorizedSchemaIdent(schemaName) {
		return fmt.Errorf("invalid tenant schema identifier %q", schemaName)
	}
	if !validAuthorizedOwnerIdent(ownerRole) {
		return fmt.Errorf("invalid tenant owner role identifier %q", ownerRole)
	}
	if beginner, ok := db.(schemaAdminTxBeginner); ok {
		tx, err := beginner.Begin(ctx)
		if err != nil {
			return err
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback(context.WithoutCancel(ctx))
			}
		}()
		if err := ensureAuthorizedSchemaInScope(ctx, tx, schemaName, ownerRole); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		committed = true
		return nil
	}
	return ensureAuthorizedSchemaInScope(ctx, db, schemaName, ownerRole)
}

func ensureAuthorizedSchemaInScope(ctx context.Context, db SchemaAdminDB, schemaName, ownerRole string) error {
	var eligibleOwner bool
	if err := db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_catalog.pg_roles r
			WHERE r.rolname = $1
			  AND r.rolname <> current_user
			  AND NOT r.rolsuper
			  AND NOT r.rolcreaterole
			  AND NOT r.rolcreatedb
			  AND NOT r.rolbypassrls
			  AND NOT r.rolcanlogin
			  AND pg_catalog.pg_has_role(current_user, r.oid, 'SET')
		)`, ownerRole).Scan(&eligibleOwner); err != nil {
		return err
	}
	if !eligibleOwner {
		return fmt.Errorf("owner role %q is missing or ineligible for tenant schema authorization", ownerRole)
	}

	const checkNamespaceSQL = `
		SELECT r.rolname::text,
		       NOT EXISTS (
		           SELECT 1 FROM pg_catalog.aclexplode(n.nspacl) a
		           WHERE a.grantee <> n.nspowner
		       )
		FROM pg_catalog.pg_namespace n
		JOIN pg_catalog.pg_roles r ON r.oid = n.nspowner
		WHERE n.nspname = $1`

	var actualOwner string
	var aclClean bool
	err := db.QueryRow(ctx, checkNamespaceSQL, schemaName).Scan(&actualOwner, &aclClean)
	if errors.Is(err, pgx.ErrNoRows) {
		qSchema := pgx.Identifier{schemaName}.Sanitize()
		qOwner := pgx.Identifier{ownerRole}.Sanitize()
		if _, err := db.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+qSchema+" AUTHORIZATION "+qOwner); err != nil {
			return err
		}
		err = db.QueryRow(ctx, checkNamespaceSQL, schemaName).Scan(&actualOwner, &aclClean)
	}
	if err != nil {
		return err
	}
	if actualOwner != ownerRole {
		return fmt.Errorf("schema %q is owned by a different role", schemaName)
	}
	if !aclClean {
		return fmt.Errorf("schema %q has unexpected non-owner grants", schemaName)
	}
	return nil
}

const defaultCell = "agent_store_01"

type gatewayStore struct {
	id, uid, owner, cell, scope string
	admin                       string
	client                      url.URL
	withholdCreate              bool
}

func isTruthyStoreEnv(raw string) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	return v == "true" || v == "1"
}

func resolveStore(root platformstate.GatewayRoot, user *platformstate.PlatformUserRecord, env map[string]string) (gatewayStore, error) {
	s := gatewayStore{
		id:             root.GatewayID,
		uid:            value(root.OwnerUID),
		owner:          "unclaimed",
		cell:           value(root.AgentStoreShardID),
		withholdCreate: isTruthyStoreEnv(env["OCTOGEE_WITHHOLD_AGENT_STORE_CREATE"]),
	}
	if s.id == "" || root.RetirementClaim != nil || root.DesiredStatus == "retired" || (s.uid == "") != (value(root.BuilderSlug) == "") {
		return s, errors.New("gateway retired or missing store identity")
	}
	switch root.GatewayClass {
	case "shared":
		if s.uid != "" {
			return s, errors.New("shared gateway cannot have an isolated owner")
		}
		s.owner = "shared"
		if isTruthyStoreEnv(env["OCTOGEE_WITHHOLD_SHARED_AGENT_STORE_CREATE"]) {
			s.withholdCreate = true
		}
	case "isolated":
		if s.uid != "" {
			if user == nil || user.UID != s.uid || value(user.Slug) != value(root.BuilderSlug) {
				return s, errors.New("gateway store owner changed")
			}
			s.owner = "builder:" + s.uid
			if other := value(user.AgentStoreShardID); other != "" {
				if s.cell != "" && s.cell != other {
					return s, errors.New("gateway and owner store cells differ")
				}
				s.cell = other
			}
		}
	default:
		return s, errors.New("unknown gateway class")
	}
	if s.cell == "" {
		s.cell = defaultCell
	}
	if !platformstate.IsValidAgentStoreShardID(s.cell) {
		return s, errors.New("invalid store cell")
	}
	clientConfig := valueOr(env["AGENT_STORE_CELL_DSNS"], env["AGENT_STORE_CELL_CLIENT_DSNS"])
	read := func(raw, fallback string) (*url.URL, error) {
		var m map[string]string
		if strings.TrimSpace(raw) != "" && (json.Unmarshal([]byte(raw), &m) != nil || m == nil) {
			return nil, errors.New("invalid store cell map")
		}
		dsn, ok := m[s.cell]
		if !ok && s.cell == defaultCell {
			dsn = fallback
		}
		u, err := url.Parse(strings.TrimSpace(dsn))
		if err != nil || u.Host == "" || (u.Scheme != "postgres" && u.Scheme != "postgresql") || len(u.Path) < 2 || u.Fragment != "" {
			return nil, fmt.Errorf("missing or invalid store configuration for %s", s.cell)
		}
		return u, nil
	}
	admin, err := read(env["AGENT_STORE_CELL_ADMIN_DSNS"], env["OPENCLAW_AGENT_STORE_ADMIN_DSN"])
	if err != nil {
		return s, err
	}
	client, err := read(clientConfig, valueOr(env["OPENCLAW_AGENT_STORE_CLIENT_DSN"], env["OPENCLAW_AGENT_STORE_DSN"]))
	if err != nil {
		return s, err
	}
	if client.Path != admin.Path || client.Query().Has("password") || client.Query().Has("user") {
		return s, errors.New("gateway client must use the configured store database and scoped identity")
	}
	s.scope = strings.TrimPrefix(client.Path, "/")
	s.admin = admin.String()
	s.client = *client
	return s, nil
}

func storeRole(kind, scope string) string {
	return fmt.Sprintf("octogee_%s_%.12x", kind, sha256.Sum256([]byte(scope)))
}

func (s gatewayStore) login() string { return storeRole("gateway", s.scope+":"+s.id) }
func (s gatewayStore) endpoint(token string) string {
	s.client.User = url.UserPassword(s.login(), token)
	return s.client.String()
}

func (s gatewayStore) issue(ctx context.Context, tx pgx.Tx, token string, check func() error) error {
	if token == "" {
		return errors.New("gateway token unavailable")
	}
	exec := func(q string, args ...any) error { _, err := tx.Exec(ctx, q, args...); return err }
	lock := func(key string) error {
		return exec("SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "octogee-agent-store-credentials:"+key)
	}
	if err := exec("SET LOCAL search_path = pg_catalog"); err != nil {
		return err
	}
	if err := lock("gateway:" + s.id); err != nil {
		return err
	}
	if s.uid != "" {
		if err := lock("user:" + s.uid); err != nil {
			return err
		}
	}
	if err := check(); err != nil {
		return err
	}
	login := s.login()
	neutral := storeRole("unclaimed", s.scope+":"+s.id)
	owner := neutral
	parents := func(role string) ([]string, error) {
		rows, err := tx.Query(ctx, "SELECT parent.rolname::text FROM pg_auth_members m JOIN pg_roles parent ON parent.oid=m.roleid JOIN pg_roles member ON member.oid=m.member WHERE member.rolname=$1", role)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, pgx.RowTo[string])
	}
	roles, err := parents(login)
	if err != nil {
		return err
	}
	if s.owner == "shared" {
		owner = storeRole("shared", s.scope+":"+s.id)
		if legacy := storeRole("shared", s.scope); slices.Contains(roles, legacy) && !slices.Contains(roles, owner) {
			owner = legacy
		}
	} else if s.uid != "" {
		owner = storeRole("builder", s.scope+":"+s.uid)
		var occupied bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_namespace n JOIN pg_roles r ON r.oid=n.nspowner WHERE r.rolname=$1)", neutral).Scan(&occupied); err != nil {
			return err
		}
		if occupied {
			return errors.New("neutral stores require a validated ownership handoff")
		}
	}
	for _, r := range roles {
		if r != owner && !(s.uid != "" && r == neutral) {
			return errors.New("gateway login has a different owner")
		}
	}
	if err := migration.LockSharedCatalog(ctx, tx); err != nil {
		return err
	}
	var db, admin string
	if err := tx.QueryRow(ctx, "SELECT current_database(),current_user").Scan(&db, &admin); err != nil {
		return err
	}
	if db != s.scope {
		return errors.New("store scope changed")
	}
	ident := func(v string) string { return pgx.Identifier{v}.Sanitize() }
	for _, r := range []string{login, owner} {
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_roles WHERE rolname=$1)", r).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if err := exec("CREATE ROLE " + ident(r) + " NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE"); err != nil {
				return err
			}
		}
	}
	if s.owner == "shared" {
		held, err := parents(owner)
		if err != nil {
			return err
		}
		for _, r := range held {
			if err := exec("REVOKE " + ident(r) + " FROM " + ident(owner)); err != nil {
				return err
			}
		}
	}
	if s.uid != "" && slices.Contains(roles, neutral) {
		if err := exec("GRANT " + ident(owner) + " TO " + ident(neutral)); err != nil {
			return err
		}
		if err := exec("REVOKE " + ident(neutral) + " FROM " + ident(login)); err != nil {
			return err
		}
	}
	// Refresh only missing owner grants. Inherited rights and PUBLIC access
	// are not evidence of the explicit privileges required for this role.
	// OCTOGEE_WITHHOLD_AGENT_STORE_CREATE / OCTOGEE_WITHHOLD_SHARED_AGENT_STORE_CREATE
	// revoke CREATE ON DATABASE once admin schema pre-creation is active.
	var adopted, hasConnect, hasCreate, hasLoginCreate bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_auth_members m
			JOIN pg_roles owner ON owner.oid = m.roleid
			JOIN pg_roles admin ON admin.oid = m.member
			WHERE owner.rolname = $1 AND admin.rolname = current_user
			  AND m.inherit_option AND m.set_option
		), EXISTS (
			SELECT 1 FROM pg_database d CROSS JOIN LATERAL aclexplode(d.datacl) a
			JOIN pg_roles owner ON owner.oid = a.grantee
			WHERE d.datname = current_database() AND owner.rolname = $1
			  AND a.privilege_type = 'CONNECT'
		), EXISTS (
			SELECT 1 FROM pg_database d CROSS JOIN LATERAL aclexplode(d.datacl) a
			JOIN pg_roles owner ON owner.oid = a.grantee
			WHERE d.datname = current_database() AND owner.rolname = $1
			  AND a.privilege_type = 'CREATE'
		), EXISTS (
			SELECT 1 FROM pg_database d CROSS JOIN LATERAL aclexplode(d.datacl) a
			JOIN pg_roles login ON login.oid = a.grantee
			WHERE d.datname = current_database() AND login.rolname = $2
			  AND a.privilege_type = 'CREATE'
		)`, owner, login).Scan(&adopted, &hasConnect, &hasCreate, &hasLoginCreate); err != nil {
		return err
	}
	if !adopted {
		if err := exec("GRANT " + ident(owner) + " TO " + ident(admin) + " WITH INHERIT TRUE, SET TRUE"); err != nil {
			return err
		}
	}
	if s.withholdCreate {
		if !hasConnect {
			if err := exec("GRANT CONNECT ON DATABASE " + ident(db) + " TO " + ident(owner)); err != nil {
				return err
			}
		}
		if hasCreate {
			if err := exec("REVOKE CREATE ON DATABASE " + ident(db) + " FROM " + ident(owner)); err != nil {
				return err
			}
		}
		if hasLoginCreate {
			if err := exec("REVOKE CREATE ON DATABASE " + ident(db) + " FROM " + ident(login)); err != nil {
				return err
			}
		}
	} else if !(hasConnect && hasCreate) {
		if err := exec("GRANT CONNECT,CREATE ON DATABASE " + ident(db) + " TO " + ident(owner)); err != nil {
			return err
		}
	}
	for _, stmt := range []string{
		"GRANT " + ident(owner) + " TO " + ident(login),
		"ALTER ROLE " + ident(login) + " SET role = " + ident(owner),
	} {
		if err := exec(stmt); err != nil {
			return err
		}
	}
	// Apply resource guardrails on both owner (role contract) and login
	// (PostgreSQL applies rolconfig GUCs at connection login time).
	// temp_file_limit is SUSET and requires explicit SET privilege on the
	// parameter when the agent-store admin is a non-superuser CREATEROLE role.
	var canSetTempFileLimit bool
	if err := tx.QueryRow(ctx, "SELECT has_parameter_privilege(current_user, 'temp_file_limit', 'SET')").Scan(&canSetTempFileLimit); err != nil {
		return err
	}
	guardrails := []string{
		"statement_timeout = '15s'",
		"idle_in_transaction_session_timeout = '30s'",
		"lock_timeout = '5s'",
	}
	if canSetTempFileLimit {
		guardrails = append(guardrails, "temp_file_limit = '64MB'")
	}
	for _, role := range []string{ident(owner), ident(login)} {
		for _, setting := range guardrails {
			if err := exec("ALTER ROLE " + role + " SET " + setting); err != nil {
				return err
			}
		}
	}
	if _, err := s.capLogin(ctx, tx); err != nil {
		return err
	}
	var password string
	if err := tx.QueryRow(ctx, "SELECT quote_literal($1::text)", token).Scan(&password); err != nil {
		return errors.New("failed to prepare gateway login")
	}
	if err := exec("ALTER ROLE " + ident(login) + " LOGIN PASSWORD " + password); err != nil {
		return errors.New("failed to configure gateway login")
	}
	return check()
}

// A Shared replacement has two pods using one login. Upgrade only managed
// defaults (16, 40 on Shared and 8 on isolated), leaving holds and tighter
// operator limits intact.
const connectionsPerGatewayPod = 40

func (s gatewayStore) capLogin(ctx context.Context, tx pgx.Tx) (int, error) {
	budget, previousDefault := connectionsPerGatewayPod, 8
	if s.owner == "shared" {
		budget, previousDefault = 2*connectionsPerGatewayPod, connectionsPerGatewayPod
	}
	login := pgx.Identifier{s.login()}.Sanitize()
	read := func() (int, error) {
		var limit int
		err := tx.QueryRow(ctx, "SELECT rolconnlimit FROM pg_roles WHERE rolname=$1", s.login()).Scan(&limit)
		return limit, err
	}
	needsChange := func(limit int) bool {
		return limit < 0 || limit > budget || limit == 16 || limit == previousDefault
	}
	limit, err := read()
	if err != nil || !needsChange(limit) {
		return limit, err
	}
	// The gateway advisory lock doesn't cover an operator's direct ALTER
	// ROLE. An optionless ALTER takes the catalog tuple lock without
	// changing any attribute. Recheck after acquiring it so a newer hold
	// or custom limit wins. Keep the steady-state path read-only.
	if err := s.lockLogin(ctx, tx); err != nil {
		return 0, err
	}
	limit, err = read()
	if err != nil || !needsChange(limit) {
		return limit, err
	}
	_, err = tx.Exec(ctx, fmt.Sprintf("ALTER ROLE %s CONNECTION LIMIT %d", login, budget))
	return budget, err
}

func (s gatewayStore) lockLogin(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "ALTER ROLE "+pgx.Identifier{s.login()}.Sanitize())
	return err
}

// PostgreSQL 16 serializes GRANT and REVOKE on the granted role, not
// the login tuple. Membership cycles are forbidden, so revoking a role
// from itself takes that lock without adding or removing any grant.
// Use only inside the rollback-only guard. Revalidate the locked owner
// after waiting, including SET rights and any additional memberships.
func (s gatewayStore) lockMembership(ctx context.Context, tx pgx.Tx) (string, error) {
	var owner string
	if err := tx.QueryRow(ctx, `
        SELECT DISTINCT o.rolname FROM pg_roles l
        JOIN pg_auth_members m ON m.member=l.oid JOIN pg_roles o ON o.oid=m.roleid
        WHERE l.rolname=$1 AND o.rolname IN ($2,$3)`,
		s.login(), storeRole("shared", s.scope+":"+s.id), storeRole("shared", s.scope)).Scan(&owner); err != nil {
		return "", err
	}
	role := pgx.Identifier{owner}.Sanitize()
	// Suppress the expected warning about the nonexistent self-grant.
	if _, err := tx.Exec(ctx, "SET LOCAL client_min_messages = error; REVOKE "+role+" FROM "+role); err != nil {
		return "", err
	}
	return owner, nil
}

// A rollout can reuse a published Secret. Commit any budget increase before
// standby startup, then lock and revalidate the login through the separate
// assignment reservation. Never depend on a pending budget change to serve
// builders whose assignments have already been paused.
func (d *deploymentReconciler) withSharedLogin(ctx context.Context, root platformstate.GatewayRoot, reserve func(context.Context) error) error {
	s, err := resolveStore(root, nil, d.env)
	if err != nil {
		return err
	}
	if s.owner != "shared" {
		return errors.New("expected shared gateway")
	}
	mode := commitChanges
	if reserve != nil {
		mode = reservationGuard
	}
	return s.withAdmin(ctx, mode, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL search_path = pg_catalog"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "octogee-agent-store-credentials:gateway:"+s.id); err != nil {
			return err
		}
		if err := d.checkWrite(ctx, root); err != nil {
			return err
		}
		var lockedOwner string
		if reserve == nil {
			if _, err := s.capLogin(ctx, tx); err != nil {
				return err
			}
		} else {
			if err := s.lockLogin(ctx, tx); err != nil {
				return err
			}
			owner, err := s.lockMembership(ctx, tx)
			if err != nil {
				return err
			}
			lockedOwner = owner
		}
		// Verify after any lock wait. A concurrent NOLOGIN, lost SET grant
		// or hold invalidates admission, even on a retry at the new default.
		var valid bool
		if err := tx.QueryRow(ctx, `
            SELECT current_database()=$1 AND count(DISTINCT o.oid)=1 AND bool_and(
                l.rolcanlogin AND NOT l.rolsuper AND NOT l.rolcreaterole
                AND l.rolconnlimit > $5 AND l.rolconnlimit <= $6
                AND NOT o.rolcanlogin AND o.rolname IN ($3,$4)
                AND ($7::text='' OR o.rolname=$7) AND pg_has_role(l.oid,o.oid,'SET'))
            FROM pg_roles l JOIN pg_auth_members m ON m.member=l.oid
            JOIN pg_roles o ON o.oid=m.roleid WHERE l.rolname=$2`,
			s.scope, s.login(), storeRole("shared", s.scope+":"+s.id), storeRole("shared", s.scope),
			connectionsPerGatewayPod, 2*connectionsPerGatewayPod, lockedOwner).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return errors.New("shared gateway login unavailable, restricted or missing its owner")
		}
		if err := d.checkWrite(ctx, root); err != nil {
			return err
		}
		if reserve != nil {
			return reserve(ctx)
		}
		return nil
	})
}

// Node's uselibpqcompat flag selects semantics pgx already implements.
// Forwarding it to PostgreSQL as a startup parameter breaks the connection.
// Translate only the admin connection. OpenClaw still needs the original URL.
func agentStoreConfig(raw string) (*pgx.ConnConfig, error) {
	invalid := errors.New("invalid agent store connection settings")
	if u, err := url.Parse(raw); err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") {
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil || len(q["sslmode"]) > 1 || len(q["uselibpqcompat"]) > 1 {
			return nil, invalid
		}
		if q.Has("uselibpqcompat") {
			if q.Get("uselibpqcompat") != "true" {
				return nil, invalid
			}
			q.Del("uselibpqcompat")
		}
		// The GKE and EKS installers also use Node's TLS-only spelling.
		if q.Get("sslmode") == "no-verify" {
			if q.Has("ssl") {
				return nil, invalid
			}
			q.Set("sslmode", "require")
		}
		u.RawQuery = q.Encode()
		raw = u.String()
	}
	cfg, err := pgx.ParseConfig(raw)
	if err != nil {
		return nil, invalid
	}
	return cfg, nil
}

func connectAgentStore(ctx context.Context, raw string) (*pgx.Conn, error) {
	cfg, err := agentStoreConfig(raw)
	if err != nil {
		return nil, err
	}
	return pgx.ConnectConfig(ctx, cfg)
}

func (s gatewayStore) provision(ctx context.Context, token string, check func() error) error {
	return s.withAdmin(ctx, commitChanges, func(ctx context.Context, tx pgx.Tx) error { return s.issue(ctx, tx, token, check) })
}

type storeAdminMode int

const (
	commitChanges storeAdminMode = iota
	reservationGuard
)

func (s gatewayStore) withAdmin(ctx context.Context, mode storeAdminMode, run func(context.Context, pgx.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := connectAgentStore(ctx, s.admin)
	if err != nil {
		return errors.New("store administration connection failed")
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := run(ctx, tx); err != nil {
		return err
	}
	// The platform transaction has already reserved the roster. This
	// separate connection held only locks. Its cleanup must never turn
	// a successful reservation into a failed handoff.
	if mode == reservationGuard {
		return nil
	}
	return tx.Commit(ctx)
}

func (d *deploymentReconciler) prepareGateway(ctx context.Context, root platformstate.GatewayRoot) error {
	read := func() (gatewayStore, error) {
		if err := d.checkWrite(ctx, root); err != nil {
			return gatewayStore{}, err
		}
		var u *platformstate.PlatformUserRecord
		if uid := value(root.OwnerUID); uid != "" {
			var err error
			u, err = d.store.Users.Get(ctx, uid)
			if err != nil {
				return gatewayStore{}, err
			}
		}
		return resolveStore(root, u, d.env)
	}
	s, err := read()
	if err != nil {
		return err
	}
	check := func() error {
		current, err := read()
		if err != nil {
			return err
		}
		if current.cell != s.cell {
			return errors.New("gateway store cell changed")
		}
		return nil
	}
	ns := d.effectiveGatewayNS(ctx)
	auth := kube.AuthSecretEnsurer{Client: d.k8s}
	token, err := auth.EnsureGatewayAuthSecret(ctx, ns, s.id, "", "")
	if err != nil {
		return errors.New("gateway authentication unavailable")
	}
	name := kube.DefaultGatewayAuthSecretName(s.id)
	obj, ok, err := d.k8s.GetResource(ctx, "v1", "Secret", ns, name)
	if err != nil || !ok {
		return errors.New("gateway secret unavailable")
	}
	data, _ := obj["data"].(map[string]any)
	meta, _ := obj["metadata"].(map[string]any)
	version, _ := meta["resourceVersion"].(string)
	enc := func(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }
	if version == "" || data["token"] != enc(token) {
		return errors.New("gateway secret changed")
	}
	dsn, owner := enc(s.endpoint(token)), enc(s.owner)
	if data["agent-store-dsn"] == dsn && data["agent-store-owner"] == owner {
		return check()
	}
	if err := s.provision(ctx, token, check); err != nil {
		return fmt.Errorf("store provisioning failed: %w", err)
	}
	if err := check(); err != nil {
		return err
	}
	path, err := kube.ResourcePath("v1", "Secret", ns, name)
	if err != nil {
		return err
	}
	patch := map[string]any{"metadata": map[string]string{"resourceVersion": version}, "data": map[string]string{"agent-store-dsn": dsn, "agent-store-owner": owner}}
	if err := d.k8s.PatchJSONMerge(ctx, path, patch, nil); err != nil {
		return errors.New("gateway store publication failed")
	}
	return check()
}

// lockRetirement fences the gateway's login and returns its role id, or zero
// when the login is absent.
func (s gatewayStore) lockRetirement(ctx context.Context, tx pgx.Tx, check func() error) (oid uint32, err error) {
	if s.id == "" || s.scope == "" || check == nil {
		return 0, errors.New("gateway store retirement scope missing")
	}
	exec := func(sql string, args ...any) error { _, err := tx.Exec(ctx, sql, args...); return err }
	if err := exec("SET LOCAL search_path = pg_catalog"); err != nil {
		return 0, err
	}
	if err := exec("SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "octogee-agent-store-credentials:gateway:"+s.id); err != nil {
		return 0, err
	}
	if s.uid != "" {
		// Serialize removal of the per-gateway grant with issuance and
		// handoff for the same user, in gateway then user lock order.
		if s.owner != "builder:"+s.uid {
			return 0, errors.New("retirement owner changed")
		}
		if err := exec("SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "octogee-agent-store-credentials:user:"+s.uid); err != nil {
			return 0, err
		}
	}
	if err := check(); err != nil {
		return 0, err
	}
	err = tx.QueryRow(ctx, "SELECT oid FROM pg_roles WHERE rolname=$1", s.login()).Scan(&oid)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return oid, err
}

// disableLogin ends the gateway's sessions and keeps its login disabled until
// tx ends. The login keeps its owner membership until removeAccess has seen
// every session end.
func (s gatewayStore) disableLogin(ctx context.Context, tx pgx.Tx, oid uint32) error {
	// A session can hold its own role row through an open password change.
	// End it first, or disabling the login waits on that transaction.
	if err := s.terminateSessions(ctx, tx, oid); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "ALTER ROLE "+pgx.Identifier{s.login()}.Sanitize()+" NOLOGIN")
	return err
}

func (s gatewayStore) revoke(ctx context.Context, tx pgx.Tx, check func() error) error {
	oid, err := s.lockRetirement(ctx, tx, check)
	if err != nil {
		return err
	}
	if oid != 0 {
		if err := s.disableLogin(ctx, tx, oid); err != nil {
			return err
		}
	}
	return s.removeAccess(ctx, tx, oid, oid != 0, check)
}

func (s gatewayStore) removeAccess(ctx context.Context, tx pgx.Tx, oid uint32, exists bool, check func() error) error {
	if err := s.drainSessions(ctx, tx, oid, exists, check); err != nil {
		return err
	}
	exec := func(sql string) error { _, err := tx.Exec(ctx, sql); return err }
	if exists && s.uid != "" {
		login := pgx.Identifier{s.login()}.Sanitize()
		// The owner survives the home. Only this retired gateway's login
		// must leave it before the next home can prove sole membership.
		owner := s.binding().Owner
		var granted bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT FROM pg_auth_members m JOIN pg_roles r ON r.oid=m.roleid
			WHERE m.member=$1 AND r.rolname=$2)`, oid, owner).Scan(&granted); err != nil {
			return err
		}
		if granted {
			if err := exec("REVOKE " + pgx.Identifier{owner}.Sanitize() + " FROM " + login); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, "SELECT pg_has_role($1::oid, $2::name, 'MEMBER')", oid, owner).Scan(&granted); err != nil {
				return err
			}
			if granted {
				return errors.New("retired gateway still has builder membership")
			}
		}
	}
	for _, kind := range []string{"shared", "unclaimed"} {
		name := storeRole(kind, s.scope+":"+s.id)
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname=$1)", name).Scan(&exists); err != nil {
			return err
		}
		if exists {
			if err := migration.LockSharedCatalog(ctx, tx); err != nil {
				return err
			}
			if err := exec("REVOKE CREATE ON DATABASE " + pgx.Identifier{s.scope}.Sanitize() + " FROM " + pgx.Identifier{name}.Sanitize()); err != nil {
				return err
			}
		}
	}
	return check()
}

const gatewaySessions = " FROM pg_stat_activity WHERE usesysid=$1 AND pid<>pg_backend_pid()"

func (s gatewayStore) terminateSessions(ctx context.Context, tx pgx.Tx, oid uint32) error {
	// Undo the temporary grant exactly, including any preexisting options.
	// Termination itself is independent of the savepoint.
	temp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	login := pgx.Identifier{s.login()}.Sanitize()
	for _, sql := range []string{"GRANT " + login + " TO CURRENT_USER WITH SET TRUE", "SET LOCAL ROLE " + login} {
		if _, err := temp.Exec(ctx, sql); err != nil {
			return err
		}
	}
	if _, err := temp.Exec(ctx, "SELECT pg_terminate_backend(pid)"+gatewaySessions, oid); err != nil {
		return err
	}
	return temp.Rollback(ctx)
}

// drainSessions waits for the sessions of a disabled login to end. Dropping a
// role leaves its sessions connected, and only a member of it could end them.
// Nothing tells whose they were, so they block every retirement in this
// database, also when a login was created again under the same name.
func (s gatewayStore) drainSessions(ctx context.Context, tx pgx.Tx, oid uint32, exists bool, check func() error) error {
	refresh := func() error { _, err := tx.Exec(ctx, "SELECT pg_stat_clear_snapshot()"); return err }
	if err := refresh(); err != nil {
		return err
	}
	// A backend checks its login before it reports its user, and holds its
	// startup transaction until then. Wait for the ones that may have passed.
	var startups []string
	if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(l.virtualxid),'{}')
 FROM pg_locks l LEFT JOIN pg_stat_activity a ON a.pid=l.pid
 WHERE l.locktype='virtualxid' AND l.granted AND l.virtualtransaction=l.virtualxid
 AND (a.pid IS NULL OR a.usesysid IS NULL AND a.backend_type='client backend')`).Scan(&startups); err != nil {
		return err
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		var pending, active, dropped bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_locks WHERE locktype='virtualxid' AND virtualxid=ANY($1::text[]))", startups).Scan(&pending); err != nil {
			return err
		}
		// Read sessions after startups. A finished startup is listed by now.
		if err := refresh(); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT`+gatewaySessions+`), EXISTS(
 SELECT FROM pg_stat_activity a WHERE a.datname=current_database() AND a.usesysid<>0
 AND NOT EXISTS (SELECT FROM pg_roles r WHERE r.oid=a.usesysid))`, oid).Scan(&active, &dropped); err != nil {
			return err
		}
		if !pending && !active && !dropped {
			return nil
		}
		if time.Now().After(deadline) {
			if dropped {
				return errors.New("a dropped login left sessions connected")
			}
			return errors.New("gateway sessions still active")
		}
		if active && exists {
			if err := check(); err != nil {
				return err
			}
			if err := s.terminateSessions(ctx, tx, oid); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, "SELECT pg_sleep(0.1)"); err != nil {
			return err
		}
	}
}

func (s gatewayStore) retire(ctx context.Context, check func() error) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := connectAgentStore(ctx, s.admin)
	if err != nil {
		return errors.New("store retirement connection failed")
	}
	defer conn.Close(ctx)
	// Issuance waits on this lock too. Holding it across both transactions keeps
	// a queued issuer from enabling the login while an old session is connected.
	if _, err := conn.Exec(ctx, "SELECT pg_catalog.pg_advisory_lock(pg_catalog.hashtextextended($1, 0))", "octogee-agent-store-credentials:gateway:"+s.id); err != nil {
		return err
	}
	// Sessions can reconnect until the disabled login commits.
	var oid uint32
	if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) (err error) {
		if oid, err = s.lockRetirement(ctx, tx, check); err != nil {
			return err
		}
		if oid != 0 {
			if err := s.disableLogin(ctx, tx, oid); err != nil {
				return err
			}
		}
		return check()
	}); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		current, err := s.lockRetirement(ctx, tx, check)
		if err != nil {
			return err
		}
		if current != 0 {
			if current != oid {
				return errors.New("gateway login was replaced during retirement")
			}
			if err := s.disableLogin(ctx, tx, oid); err != nil {
				return err
			}
		}
		return s.removeAccess(ctx, tx, oid, current != 0, check)
	})
}
