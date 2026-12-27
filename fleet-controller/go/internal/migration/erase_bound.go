package migration

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type ErasureTarget struct {
	Schema  string `json:"namespace"`
	OID     string `json:"namespaceOid"`
	Owner   string `json:"owner"`
	Family  string `json:"family"`
	Role    string `json:"role"`
	StoreID string `json:"storeId"`
	AgentID string `json:"agentId"`
}
type ErasureCustody struct {
	BuilderStateCatalogPath string
	UID, Slug, Owner        string
	AssertCurrent           func() error
	AssertStopped           func([]ErasureTarget) ([]string, error)
	Bind                    func([]ErasureTarget) ([]ErasureTarget, error)
}

var sharedOwner = regexp.MustCompile("^octogee_shared_[0-9a-f]{24}$")
var builderOwner = regexp.MustCompile("^octogee_builder_[0-9a-f]{24}$")
var erasureAgent = regexp.MustCompile("^octogee-[a-z0-9][a-z0-9-]*-coach$")

func AgentForSlug(agent, slug string) bool {
	return namePattern.MatchString(slug) && erasureAgent.MatchString(agent) && (agent == "octogee-"+slug+"-coach" || strings.HasPrefix(agent, "octogee-"+slug+"-proj-"))
}
func (t ErasureTarget) owned(slug string) bool {
	if !storeKey.MatchString(t.StoreID) || !schemaName.MatchString(t.Schema) || strings.HasPrefix(t.Schema, "pg_") || t.Schema == "public" || t.Owner == "" || t.OID == "" {
		return false
	}
	if t.Family == "agent" && t.Role == "agent" && AgentForSlug(t.AgentID, slug) {
		return true
	}
	return !sharedOwner.MatchString(t.Owner) && (t.Family == "agent" && t.Role == "agent" && t.AgentID == "octogee-unmatched-route" || t.Family == "state" && t.Role == "global" && t.AgentID == "")
}

func (t ErasureTarget) identity(ctx context.Context, tx pgx.Tx, slug string) (ErasureTarget, bool, error) {
	invalid := errors.New("agent store identity or metadata changed")
	var safe, hasAgents bool
	if err := tx.QueryRow(ctx, `SELECT count(*)=2 AND bool_and(c.relkind='r' AND NOT c.relrowsecurity AND NOT c.relforcerowsecurity),count(*) FILTER(WHERE c.relname='schema_meta')=1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname IN ('schema_meta','openclaw_schema_meta')`, t.Schema).Scan(&safe, &hasAgents); err != nil {
		return t, false, err
	}
	shared := sharedOwner.MatchString(t.Owner)
	if shared && !hasAgents {
		return t, false, nil
	}
	if !safe {
		return t, false, invalid
	}
	var bad string
	if err := tx.QueryRow(ctx, metadataTypesSQL, t.Schema).Scan(&bad); !errors.Is(err, pgx.ErrNoRows) {
		return t, false, invalid
	}
	schema := schemaIdentifier(t.Schema)
	if shared {
		ids, err := storeNames(ctx, tx, "SELECT coalesce(agent_id,'') FROM "+schema+".schema_meta WHERE meta_key='primary' AND role='agent'")
		if err != nil {
			return t, false, err
		}
		if !slices.ContainsFunc(ids, func(id string) bool { return AgentForSlug(id, slug) }) {
			return t, false, nil
		}
	}
	return t.readIdentity(ctx, tx, slug)
}

func (t ErasureTarget) readIdentity(ctx context.Context, tx pgx.Tx, slug string) (ErasureTarget, bool, error) {
	invalid := errors.New("agent store identity or metadata changed")
	schema := schemaIdentifier(t.Schema)
	var agent *string
	rows, err := tx.Query(ctx, "SELECT s.store,s.store_id,m.role,m.agent_id FROM "+schema+".openclaw_schema_meta s CROSS JOIN "+schema+".schema_meta m WHERE m.meta_key='primary'")
	if err != nil {
		return t, false, err
	}
	_, err = pgx.CollectExactlyOneRow(rows, func(row pgx.CollectableRow) (struct{}, error) {
		return struct{}{}, row.Scan(&t.Family, &t.StoreID, &t.Role, &agent)
	})
	if err != nil {
		return t, false, err
	}
	t.AgentID = ""
	if agent != nil {
		t.AgentID = *agent
	}
	if (t.Family == "state") != (agent == nil) || !t.owned(slug) {
		return t, false, invalid
	}
	return t, true, nil
}

const (
	sharedSchemaMetaBatchSize = 200
	sharedSchemaMetaBatchWait = "250ms"
	eraseLockWait             = "30s"
)

func findMatchingSharedAgentSchemas(ctx context.Context, tx pgx.Tx, stores []ErasureTarget, slug string) (map[string]bool, error) {
	matched := map[string]bool{}
	if !namePattern.MatchString(slug) {
		return matched, nil
	}
	for batch := range slices.Chunk(stores, sharedSchemaMetaBatchSize) {
		found, err := readSharedAgentSchemas(ctx, tx, batch, slug, sharedSchemaMetaBatchWait)
		if storeUnavailable(err) {
			found = nil
			for _, store := range batch {
				one, err := readSharedAgentSchemas(ctx, tx, []ErasureTarget{store}, slug, eraseLockWait)
				if storeMissing(err) {
					var remains bool
					if lookup := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE oid=$1::text::oid)", store.OID).Scan(&remains); lookup != nil {
						return nil, lookup
					}
					if !remains {
						continue
					}
				}
				if err != nil {
					return nil, err
				}
				found = append(found, one...)
			}
		} else if err != nil {
			return nil, err
		}
		for _, schema := range found {
			matched[schema] = true
		}
	}
	return matched, nil
}

func storeMissing(err error) bool {
	state := platformstate.SQLState(err)
	return state == "42P01" || state == "3F000"
}

func storeUnavailable(err error) bool {
	state := platformstate.SQLState(err)
	return storeMissing(err) || state == "55P03" || state == "40P01"
}

func readSharedAgentSchemas(ctx context.Context, tx pgx.Tx, stores []ErasureTarget, slug, wait string) ([]string, error) {
	read, err := tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer read.Rollback(ctx)
	if _, err := read.Exec(ctx, "SET LOCAL lock_timeout='"+wait+"'"); err != nil {
		return nil, err
	}
	arms := make([]string, len(stores))
	args := []any{"octogee-" + slug + "-coach", "octogee-" + slug + "-proj-"}
	for i, store := range stores {
		args = append(args, store.Schema)
		arms[i] = fmt.Sprintf("SELECT $%d::text AS nspname, coalesce(agent_id, '') AS agent_id FROM %s.schema_meta WHERE meta_key='primary' AND role='agent' AND (agent_id=$1 OR starts_with(agent_id, $2))", len(args), schemaIdentifier(store.Schema))
	}
	rows, err := read.Query(ctx, strings.Join(arms, " UNION ALL "), args...)
	if err != nil {
		return nil, err
	}
	var matched []string
	var schema, agent string
	_, err = pgx.ForEachRow(rows, []any{&schema, &agent}, func() error {
		if AgentForSlug(agent, slug) {
			matched = append(matched, schema)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return matched, read.Rollback(ctx)
}

func storeNames(ctx context.Context, tx pgx.Tx, q string, args ...any) ([]string, error) {
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
func (e ErasureCustody) discover(ctx context.Context, tx pgx.Tx) ([]ErasureTarget, error) {
	invalid := errors.New("agent store identity or metadata changed")
	type candidate struct {
		target        ErasureTarget
		metaSafe      bool
		hasSchemaMeta bool
		badMetaType   bool
		shared        bool
	}
	rows, err := tx.Query(ctx, eraseCandidatesSQL, e.Owner)
	if err != nil {
		return nil, err
	}
	candidates, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (candidate, error) {
		var c candidate
		err := row.Scan(&c.target.Schema, &c.target.OID, &c.target.Owner, &c.metaSafe, &c.hasSchemaMeta, &c.badMetaType)
		c.shared = sharedOwner.MatchString(c.target.Owner)
		return c, err
	})
	if err != nil {
		return nil, err
	}
	var shared []ErasureTarget
	for _, entry := range candidates {
		if entry.shared && !entry.hasSchemaMeta {
			continue
		}
		if !entry.metaSafe || entry.badMetaType {
			return nil, invalid
		}
		if entry.shared {
			shared = append(shared, entry.target)
		}
	}
	matchedShared, err := findMatchingSharedAgentSchemas(ctx, tx, shared, e.Slug)
	if err != nil {
		return nil, err
	}
	targets := []ErasureTarget{}
	for _, entry := range candidates {
		if entry.shared && (!entry.hasSchemaMeta || !matchedShared[entry.target.Schema]) {
			continue
		}
		t, owned, err := entry.target.readIdentity(ctx, tx, e.Slug)
		if err != nil {
			return nil, err
		}
		if owned {
			targets = append(targets, t)
		}
	}
	return targets, nil
}
func (e ErasureCustody) NoRemainingSchemas(ctx context.Context, tx pgx.Tx) error {
	if !builderOwner.MatchString(e.Owner) || !namePattern.MatchString(e.Slug) || e.UID == "" {
		return errors.New("incomplete agent store erasure identity")
	}
	if _, err := tx.Exec(ctx, "SET LOCAL search_path=pg_catalog; SET LOCAL row_security=off"); err != nil {
		return err
	}
	targets, err := e.discover(ctx, tx)
	if err != nil {
		return err
	}
	if len(targets) > 0 {
		return errors.New("agent stores remain after erasure")
	}
	return nil
}

type StoreTransactions interface {
	Begin(context.Context) (pgx.Tx, error)
}

func (e ErasureCustody) transaction(ctx context.Context, db StoreTransactions, run func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL search_path=pg_catalog; SET LOCAL row_security=off; SET LOCAL lock_timeout='"+eraseLockWait+"'; SET LOCAL statement_timeout='60s'"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "octogee-agent-store-credentials:user:"+e.UID); err != nil {
			return err
		}
		return run(tx)
	})
}

func (c TrustedCatalog) EraseBoundSchemas(ctx context.Context, db StoreTransactions, e ErasureCustody) error {
	if c.Family != "" || !builderOwner.MatchString(e.Owner) || !namePattern.MatchString(e.Slug) || e.UID == "" || e.AssertCurrent == nil || e.Bind == nil || e.AssertStopped == nil || !commitSHA.MatchString(c.SourceSHA) || len(c.Expressions) == 0 {
		return errors.New("missing agent store erasure custody")
	}
	var discovered []ErasureTarget
	if err := e.transaction(ctx, db, func(tx pgx.Tx) error {
		if err := e.AssertCurrent(); err != nil {
			return err
		}
		var err error
		discovered, err = e.discover(ctx, tx)
		return err
	}); err != nil {
		return err
	}
	var stopped []string
	checkLogins := func(tx pgx.Tx) error {
		logins, err := storeNames(ctx, tx, ownerLoginsSQL, e.Owner)
		if err != nil {
			return err
		}
		for _, login := range logins {
			if !slices.Contains(stopped, login) {
				return errors.New("retained agent store login has no retirement proof")
			}
		}
		return nil
	}
	private := func(t ErasureTarget) bool { return !sharedOwner.MatchString(t.Owner) }
	stop := func(targets []ErasureTarget) error {
		if len(targets) == 0 {
			return nil
		}
		var err error
		if stopped, err = e.AssertStopped(targets); err != nil {
			return err
		}
		if slices.ContainsFunc(targets, private) {
			return e.transaction(ctx, db, checkLogins)
		}
		return nil
	}
	if err := stop(discovered); err != nil {
		return err
	}
	bound, err := e.Bind(slices.Clone(discovered))
	if err != nil {
		return err
	}
	for _, t := range discovered {
		if !slices.Contains(bound, t) {
			return errors.New("unbound agent store appeared")
		}
	}
	if len(bound) > 0 && len(discovered) == 0 {
		if err := stop(bound); err != nil {
			return err
		}
	}
	for _, t := range bound {
		if !t.owned(e.Slug) {
			return errors.New("foreign agent store in erasure admission")
		}
		trusted := c
		// Only a verified, directly builder-owned global store can use the
		// state catalog. Never retry a failed agent lookup with wider trust.
		if t.Family == "state" {
			if t.Owner != e.Owner || t.Role != "global" || t.AgentID != "" {
				return errors.New("invalid builder state erasure owner")
			}
			var err error
			trusted, err = loadCatalog(e.BuilderStateCatalogPath, "state", c.SourceSHA)
			if err != nil {
				return err
			}
		}
		if err := e.transaction(ctx, db, func(tx pgx.Tx) error {
			return trusted.dropBoundSchema(ctx, tx, t, e.Slug, slices.Contains(discovered, t), func() error {
				if slices.ContainsFunc(bound, private) {
					if err := checkLogins(tx); err != nil {
						return err
					}
				}
				return e.AssertCurrent()
			})
		}); err != nil {
			return err
		}
	}
	if err := stop(bound); err != nil {
		return err
	}
	return e.transaction(ctx, db, func(tx pgx.Tx) error {
		if err := e.NoRemainingSchemas(ctx, tx); err != nil {
			return err
		}
		if err := e.dropOwner(ctx, tx); err != nil {
			return err
		}
		return e.AssertCurrent()
	})
}

func (e ErasureCustody) dropOwner(ctx context.Context, tx pgx.Tx) error {
	logins, err := storeNames(ctx, tx, ownerLoginsSQL, e.Owner)
	if err != nil || len(logins) > 0 {
		return err
	}
	var db string
	var exists bool
	if err := tx.QueryRow(ctx, "SELECT current_database(), EXISTS(SELECT 1 FROM pg_roles WHERE rolname=$1)", e.Owner).Scan(&db, &exists); err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if err := LockSharedCatalog(ctx, tx); err != nil {
		return err
	}
	var hasRemainingObjects bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_roles r
		WHERE r.rolname = $1
		  AND (
		      EXISTS (SELECT 1 FROM pg_namespace n WHERE n.nspowner = r.oid)
		   OR EXISTS (SELECT 1 FROM pg_class c WHERE c.relowner = r.oid)
		   OR EXISTS (SELECT 1 FROM pg_proc p WHERE p.proowner = r.oid)
		   OR EXISTS (SELECT 1 FROM pg_ts_config t WHERE t.cfgowner = r.oid)
		  )
	)`, e.Owner).Scan(&hasRemainingObjects); err != nil {
		return err
	}
	if hasRemainingObjects {
		return errors.New("unexpected database objects still owned by builder role")
	}
	owner := schemaIdentifier(e.Owner)
	if _, err := tx.Exec(ctx, "REVOKE ALL ON DATABASE "+schemaIdentifier(db)+" FROM "+owner); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "DROP ROLE IF EXISTS "+owner)
	return err
}

func (c TrustedCatalog) dropBoundSchema(ctx context.Context, tx pgx.Tx, t ErasureTarget, slug string, discovered bool, check func() error) error {
	invalid := errors.New("erasure schema ownership changed")
	exists := func() (bool, error) {
		var count, matching int
		err := tx.QueryRow(ctx, `SELECT count(*),count(*) FILTER(WHERE n.nspname=$1 AND n.oid::text=$2 AND r.rolname=$3) FROM pg_namespace n JOIN pg_roles r ON r.oid=n.nspowner WHERE n.nspname=$1 OR n.oid::text=$2`, t.Schema, t.OID, t.Owner).Scan(&count, &matching)
		if err != nil {
			return false, err
		}
		if count == 0 {
			return false, nil
		}
		if count != 1 || matching != 1 || !discovered {
			return false, invalid
		}
		return true, nil
	}
	if present, err := exists(); err != nil || !present {
		return err
	}
	if err := c.transferSchema(ctx, tx, t.Schema, t.Owner, t.Owner); err != nil {
		return err
	}
	current, ok, err := t.identity(ctx, tx, slug)
	if err != nil {
		return err
	}
	if !ok || current != t {
		return invalid
	}
	if err := AssertNoExternalStoreDependency(ctx, tx, t.OID, t.Schema); err != nil {
		return err
	}
	objects := []struct{ kind, query string }{
		{"VIEW", "SELECT relname FROM pg_class WHERE relnamespace=$1::text::oid AND relkind='v' ORDER BY oid"},
		{"TABLE", "SELECT relname FROM pg_class WHERE relnamespace=$1::text::oid AND relkind IN ('r','p') ORDER BY oid"},
		{"FUNCTION", "SELECT oid::regprocedure::text FROM pg_proc WHERE pronamespace=$1::text::oid AND prokind='f' ORDER BY oid"},
		{"SEQUENCE", "SELECT relname FROM pg_class WHERE relnamespace=$1::text::oid AND relkind='S' ORDER BY oid"},
		{"TEXT SEARCH CONFIGURATION", "SELECT cfgname FROM pg_ts_config WHERE cfgnamespace=$1::text::oid ORDER BY oid"},
	}
	for _, group := range objects {
		names, err := storeNames(ctx, tx, group.query, t.OID)
		if err != nil {
			return err
		}
		if len(names) == 0 {
			continue
		}
		if group.kind != "FUNCTION" {
			for i, name := range names {
				names[i] = pgx.Identifier{t.Schema, name}.Sanitize()
			}
		}
		if group.kind == "TEXT SEARCH CONFIGURATION" {
			for _, name := range names {
				if _, err := tx.Exec(ctx, "DROP TEXT SEARCH CONFIGURATION "+name+" RESTRICT"); err != nil {
					return err
				}
			}
			continue
		}
		if _, err := tx.Exec(ctx, "DROP "+group.kind+" "+strings.Join(names, ",")+" RESTRICT"); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, "DROP SCHEMA "+schemaIdentifier(t.Schema)+" RESTRICT"); err != nil {
		return err
	}
	return check()
}

func AssertNoExternalStoreDependency(ctx context.Context, tx pgx.Tx, oid, schema string) error {
	var kind, identity string
	if err := tx.QueryRow(ctx, eraseDependenciesSQL, oid, schema).Scan(&kind, &identity); err == nil {
		return fmt.Errorf("external dependency on store %s", schema)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return nil
}
