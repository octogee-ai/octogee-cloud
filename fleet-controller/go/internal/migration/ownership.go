package migration

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	handoffLockWait = 30 * time.Second
	// RehearsalLockWait is longer than the transfer's own limit: several moves
	// between the same gateways rehearse at once, and one with many agents holds
	// the gateway locks for about 30 seconds.
	RehearsalLockWait = time.Minute
)

// storeLockWaitError reports that other work held a gateway or user lock for
// the whole wait. Its text does not name the PostgreSQL limit that ended the
// wait, so repeated waits count as one repeated failure.
type storeLockWaitError struct{ cause error }

func (e *storeLockWaitError) Error() string { return "agent store locks are held by other work" }
func (e *storeLockWaitError) Unwrap() error { return e.cause }

type OwnerBinding struct {
	Gateway, Login, Owner string
	RetiredLogins         []string
}

// ReplacedLogin identifies the stopped predecessor of a rebuilt Builder.
// Its completed operation is pinned across the handoff's claim checks.
type ReplacedLogin struct {
	Gateway, Login, Operation, Revision string
}
type StoreHandoff struct {
	Source, Target      OwnerBinding
	Replaced            *ReplacedLogin
	UID, Slug, Database string
	Epoch               int
	Anchors             []SourceAnchor
}

func schemaIdentifier(s string) string { return pgx.Identifier{s}.Sanitize() }

func (h StoreHandoff) Validate() error {
	if h.UID == "" || !namePattern.MatchString(h.Slug) || h.Epoch < 0 || h.Database == "" || len(h.Anchors) == 0 || h.Source.Gateway == "" || h.Target.Gateway == "" || h.Source.Gateway == h.Target.Gateway || h.Target.Owner == h.Source.Owner {
		return errors.New("missing store handoff identity")
	}
	seen := map[string]bool{}
	prefix := "octogee-" + h.Slug
	for _, a := range h.Anchors {
		if a.UID != h.UID || a.Slug != h.Slug || a.Epoch != h.Epoch || !schemaName.MatchString(a.Schema) || strings.HasPrefix(a.Schema, "pg_") || a.Schema == "public" || !storeKey.MatchString(a.StoreID) || !namePattern.MatchString(a.AgentID) || !(a.AgentID == prefix+"-coach" || strings.HasPrefix(a.AgentID, prefix+"-proj-") && strings.HasSuffix(a.AgentID, "-coach")) || seen[a.StoreID] || seen[a.AgentID] || seen[a.Schema] {
			return errors.New("ambiguous handoff inventory")
		}
		seen[a.StoreID], seen[a.AgentID], seen[a.Schema] = true, true, true
	}
	return nil
}

func assertStoreIdentity(ctx context.Context, tx pgx.Tx, a SourceAnchor) error {
	var count int
	if err := tx.QueryRow(ctx, metadataTablesSQL, a.Schema).Scan(&count); err != nil {
		return err
	}
	if count != 2 {
		return errors.New("incomplete agent store metadata")
	}
	schema := schemaIdentifier(a.Schema)
	if _, err := tx.Exec(ctx, "LOCK TABLE "+schema+".schema_meta, "+schema+".openclaw_schema_meta IN ACCESS EXCLUSIVE MODE"); err != nil {
		return err
	}
	var invalid string
	if err := tx.QueryRow(ctx, metadataTypesSQL, a.Schema).Scan(&invalid); err == nil {
		return errors.New("untrusted store metadata type")
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var valid bool
	err := tx.QueryRow(ctx, "SELECT (SELECT count(*)=1 AND bool_and(agent_id=$1) FROM "+schema+".schema_meta WHERE meta_key='primary' AND role='agent') AND (SELECT count(*)=1 AND bool_and(store='agent' AND store_id=$2) FROM "+schema+".openclaw_schema_meta)", a.AgentID, a.StoreID).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return errors.New("agent store identity changed")
	}
	return nil
}

// Older retirement operations disabled the login but left its direct grant.
// Only detach a proven historical Builder in the handoff transaction. A dry
// run, a lost claim or any failed store validation rolls this back as well.
func detachRetiredLogins(ctx context.Context, tx pgx.Tx, b OwnerBinding, replaced string) error {
	eligible := b.RetiredLogins
	if replaced != "" {
		eligible = append(slices.Clone(eligible), replaced)
	}
	if len(eligible) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT l.rolname::text FROM pg_auth_members m
 JOIN pg_roles r ON r.oid=m.roleid JOIN pg_roles l ON l.oid=m.member
 WHERE r.rolname=$1 AND r.rolname ~ '^octogee_builder_[0-9a-f]{24}$'
 AND NOT r.rolcanlogin AND NOT r.rolsuper AND NOT r.rolcreaterole
 AND l.rolname=ANY($2::text[]) AND l.rolname ~ '^octogee_gateway_[0-9a-f]{24}$'
 AND l.rolname<>$3 AND l.rolname<>current_user AND (NOT l.rolcanlogin OR l.rolname=$4)
 AND NOT l.rolsuper AND NOT l.rolcreaterole AND NOT l.rolcreatedb AND NOT l.rolreplication AND NOT l.rolbypassrls
 AND NOT EXISTS(SELECT FROM pg_auth_members g WHERE g.roleid=l.oid AND g.member<>(SELECT oid FROM pg_roles WHERE rolname=current_user))
 AND NOT EXISTS(SELECT FROM pg_auth_members g WHERE g.member=l.oid AND g.roleid<>r.oid)
 AND NOT EXISTS(SELECT FROM pg_stat_activity a WHERE a.usesysid=l.oid)`, b.Owner, eligible, b.Login, replaced)
	if err != nil {
		return err
	}
	logins, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, login := range logins {
		// Never terminate a session. The stopped predecessor alone may
		// still have LOGIN. Rehearsal and claim loss roll back both changes.
		if login == replaced {
			if _, err := tx.Exec(ctx, "ALTER ROLE "+pgx.Identifier{login}.Sanitize()+" NOLOGIN"); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, "REVOKE "+pgx.Identifier{b.Owner}.Sanitize()+" FROM "+pgx.Identifier{login}.Sanitize()); err != nil {
			return err
		}
	}
	return nil
}

func verifyStoreOwner(ctx context.Context, tx pgx.Tx, b OwnerBinding) error {
	var verified bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_auth_members m JOIN pg_roles r ON r.oid=m.roleid JOIN pg_roles l ON l.oid=m.member
 WHERE r.rolname=$1 AND l.rolname=$2 AND NOT r.rolcanlogin AND l.rolcanlogin AND NOT r.rolsuper AND NOT r.rolcreaterole AND NOT l.rolsuper AND NOT l.rolcreaterole
 AND pg_has_role(current_user,r.oid,'SET') AND pg_has_role(current_user,r.oid,'USAGE')
 AND NOT EXISTS(SELECT FROM pg_auth_members other WHERE other.member=l.oid AND other.roleid<>r.oid)
 AND NOT EXISTS(SELECT FROM pg_auth_members other WHERE other.roleid=r.oid AND other.member NOT IN (l.oid,(SELECT oid FROM pg_roles WHERE rolname=current_user))))`, b.Owner, b.Login).Scan(&verified)
	if err != nil {
		return err
	}
	if !verified {
		return errors.New("agent store owner is ambiguous")
	}
	return nil
}

// LockSharedCatalog serializes changes to the rights on the agent store
// database. Take it last: after the gateway and user locks, and never lock a
// store's tables while holding it.
func LockSharedCatalog(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "octogee-agent-store-credentials:shared-catalog")
	return err
}

func (h StoreHandoff) lock(ctx context.Context, tx pgx.Tx, wait time.Duration, assertCurrent func() error) error {
	if assertCurrent == nil {
		return errors.New("missing handoff claim")
	}
	if err := h.Validate(); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL search_path=pg_catalog; SET LOCAL row_security=off; SET LOCAL lock_timeout=%d; SET LOCAL statement_timeout=0", wait.Milliseconds())); err != nil {
		return err
	}
	var db string
	if err := tx.QueryRow(ctx, "SELECT current_database()").Scan(&db); err != nil {
		return err
	}
	if db != h.Database {
		return errors.New("agent store database changed")
	}
	keys := []string{"gateway:" + h.Source.Gateway, "gateway:" + h.Target.Gateway, "user:" + h.UID}
	replaced := ""
	if old := h.Replaced; old != nil {
		if old.Gateway == "" || old.Gateway == h.Source.Gateway || old.Gateway == h.Target.Gateway ||
			old.Login == "" || old.Login == h.Source.Login || old.Login == h.Target.Login || old.Operation == "" || old.Revision == "" {
			return errors.New("invalid replaced Builder identity")
		}
		keys = append(keys, "gateway:"+old.Gateway)
		replaced = old.Login
	}
	slices.Sort(keys)
	for _, key := range keys {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "octogee-agent-store-credentials:"+key); err != nil {
			// lock_timeout ended the wait, or the database cancelled it.
			if state := platformstate.SQLState(err); state == "55P03" || state == "57014" {
				return &storeLockWaitError{err}
			}
			return err
		}
	}
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout='30s'"); err != nil {
		return err
	}
	if err := assertCurrent(); err != nil {
		return err
	}
	if err := detachRetiredLogins(ctx, tx, h.Source, replaced); err != nil {
		return err
	}
	if err := detachRetiredLogins(ctx, tx, h.Target, ""); err != nil {
		return err
	}
	if err := verifyStoreOwner(ctx, tx, h.Source); err != nil {
		return err
	}
	if err := verifyStoreOwner(ctx, tx, h.Target); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout='2s'"); err != nil {
		return err
	}
	return nil
}

func (h StoreHandoff) Transfer(ctx context.Context, tx pgx.Tx, c TrustedCatalog, assertCurrent func() error) error {
	return h.transfer(ctx, tx, c, handoffLockWait, assertCurrent)
}

// Rehearse runs the whole transfer for a caller that rolls it back. It waits up
// to lockWait for each lock.
func (h StoreHandoff) Rehearse(ctx context.Context, tx pgx.Tx, c TrustedCatalog, lockWait time.Duration, assertCurrent func() error) error {
	return h.transfer(ctx, tx, c, lockWait, assertCurrent)
}

func (h StoreHandoff) transfer(ctx context.Context, tx pgx.Tx, c TrustedCatalog, lockWait time.Duration, assertCurrent func() error) error {
	if !commitSHA.MatchString(c.SourceSHA) || len(c.Expressions) == 0 {
		return errors.New("missing handoff claim")
	}
	if err := h.lock(ctx, tx, lockWait, assertCurrent); err != nil {
		return err
	}
	stores := slices.Clone(h.Anchors)
	slices.SortFunc(stores, func(a, b SourceAnchor) int { return strings.Compare(a.Schema, b.Schema) })
	for _, a := range stores {
		var source string
		if err := tx.QueryRow(ctx, "SELECT r.rolname FROM pg_namespace n JOIN pg_roles r ON r.oid=n.nspowner WHERE n.nspname=$1 AND NOT r.rolcanlogin", a.Schema).Scan(&source); err != nil {
			return err
		}
		if source != h.Source.Owner && source != h.Target.Owner {
			return errors.New("original store ownership changed")
		}
		if err := assertStoreIdentity(ctx, tx, a); err != nil {
			return err
		}
		if err := c.transferSchema(ctx, tx, a.Schema, source, h.Target.Owner); err != nil {
			return err
		}
	}
	if err := assertCurrent(); err != nil {
		return err
	}
	if h.Replaced != nil {
		// A login change becomes visible only at commit. Reject a reconnect
		// during transfer without disconnecting the session or changing grants.
		if _, err := tx.Exec(ctx, "SELECT pg_stat_clear_snapshot()"); err != nil {
			return err
		}
		var active bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_stat_activity WHERE usename=$1)", h.Replaced.Login).Scan(&active); err != nil {
			return err
		}
		if active {
			return errors.New("replaced Builder login still active")
		}
	}
	return nil
}

func (c TrustedCatalog) transferSchema(ctx context.Context, tx pgx.Tx, schema, from, to string) error {
	rows, err := tx.Query(ctx, relationsSQL, schema)
	if err != nil {
		return err
	}
	type object struct {
		oid        uint32
		name, kind string
		cache      *int64
	}
	objects, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (object, error) {
		var r object
		err := row.Scan(&r.oid, &r.name, &r.kind, &r.cache)
		return r, err
	})
	if err != nil {
		return err
	}
	var views []uint32
	for _, r := range objects {
		if r.kind == "v" {
			views = append(views, r.oid)
		}
	}
	if len(views) > 0 {
		if err := c.verifyViews(ctx, tx, schema, views); err != nil {
			return err
		}
	}
	exec := func(q string) error { _, err := tx.Exec(ctx, q); return err }
	quoted, owner := schemaIdentifier(schema), schemaIdentifier(to)
	if err := exec("GRANT ALL ON SCHEMA " + quoted + " TO " + schemaIdentifier(from)); err != nil {
		return err
	}
	var changes []string
	columns, err := tx.Query(ctx, "SELECT c.relname,array_agg(quote_ident(a.attname) ORDER BY a.attnum) FROM pg_attribute a JOIN pg_class c ON c.oid=a.attrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND a.attnum>0 AND NOT a.attisdropped GROUP BY c.relname", schema)
	if err != nil {
		return err
	}
	namesByObject := map[string][]string{}
	defer columns.Close()
	for columns.Next() {
		var object string
		var names []string
		if err := columns.Scan(&object, &names); err != nil {
			return err
		}
		namesByObject[object] = names
	}
	if err := columns.Err(); err != nil {
		return err
	}
	for _, r := range objects {
		name := pgx.Identifier{schema, r.name}.Sanitize()
		var kind string
		switch r.kind {
		case "r", "v":
			if err := exec("LOCK TABLE " + name + " IN ACCESS EXCLUSIVE MODE"); err != nil {
				return err
			}
			kind = "TABLE"
			if r.kind == "v" {
				kind = "VIEW"
			}
		case "S":
			if r.cache == nil || *r.cache <= 0 {
				return errors.New("invalid sequence cache")
			}
			if err := exec("ALTER SEQUENCE " + name + " CACHE " + strconv.FormatInt(*r.cache, 10)); err != nil {
				return err
			}
			kind = "SEQUENCE"
		default:
			return errors.New("unsupported agent relation")
		}
		grantKind := "TABLE"
		if kind == "SEQUENCE" {
			grantKind = "SEQUENCE"
		}
		if err := exec("GRANT ALL ON " + grantKind + " " + name + " TO " + schemaIdentifier(from)); err != nil {
			return err
		}
		if cols := namesByObject[r.name]; grantKind == "TABLE" && len(cols) > 0 {
			if err := exec("GRANT SELECT (" + strings.Join(cols, ",") + ") ON " + name + " TO " + schemaIdentifier(from)); err != nil {
				return err
			}
		}
		changes = append(changes, "ALTER "+kind+" "+name+" OWNER TO "+owner)
	}
	functions, err := tx.Query(ctx, routineCostsSQL, schema)
	if err != nil {
		return err
	}
	type routine struct {
		signature string
		cost      float64
	}
	routines, err := pgx.CollectRows(functions, func(row pgx.CollectableRow) (routine, error) {
		var r routine
		err := row.Scan(&r.signature, &r.cost)
		return r, err
	})
	if err != nil {
		return err
	}
	for _, r := range routines {
		if r.cost <= 0 || math.IsNaN(r.cost) || math.IsInf(r.cost, 0) {
			return errors.New("invalid routine cost")
		}
		if err := exec("ALTER FUNCTION " + r.signature + " COST " + strconv.FormatFloat(r.cost, 'g', -1, 64)); err != nil {
			return err
		}
		changes = append(changes, "REVOKE ALL ON FUNCTION "+r.signature+" FROM PUBLIC", "ALTER FUNCTION "+r.signature+" OWNER TO "+owner)
	}
	if len(views) > 0 {
		if err := c.verifyViews(ctx, tx, schema, views); err != nil {
			return err
		}
	}
	if err := revokeReadOnlyRebuildGrants(ctx, tx, schema); err != nil {
		return err
	}
	if err := c.verifyCatalog(ctx, tx, schema, views); err != nil {
		return err
	}
	if from == to {
		return nil
	}
	configs, err := tx.Query(ctx, "SELECT cfgname FROM pg_ts_config c JOIN pg_namespace n ON n.oid=c.cfgnamespace WHERE n.nspname=$1", schema)
	if err != nil {
		return err
	}
	names, err := pgx.CollectRows(configs, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, name := range names {
		changes = append(changes, "ALTER TEXT SEARCH CONFIGURATION "+pgx.Identifier{schema, name}.Sanitize()+" OWNER TO "+owner)
	}
	if err := exec(fmt.Sprintf("ALTER SCHEMA %s OWNER TO %s", quoted, owner)); err != nil {
		return err
	}
	for _, q := range changes {
		if err := exec(q); err != nil {
			return err
		}
	}
	return nil
}

func revokeReadOnlyRebuildGrants(ctx context.Context, tx pgx.Tx, schema string) error {
	rows, err := tx.Query(ctx, readOnlyRebuildGranteesSQL, schema)
	if err != nil {
		return err
	}
	grantees, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	quoted := schemaIdentifier(schema)
	for _, grantee := range grantees {
		role := schemaIdentifier(grantee)
		if _, err := tx.Exec(ctx, "REVOKE SELECT ON ALL TABLES IN SCHEMA "+quoted+" FROM "+role); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "REVOKE USAGE ON SCHEMA "+quoted+" FROM "+role); err != nil {
			return err
		}
	}
	return nil
}
