package migration

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type UncommittedStores struct {
	UID, Slug       string
	Source, Target  OwnerBinding
	Roster          []string
	Original, Bound []platformstate.AgentStoreRecord
}

func (c TrustedCatalog) CleanupUncommitted(ctx context.Context, tx pgx.Tx, s UncommittedStores, check func() error) (map[string]any, error) {
	invalid := errors.New("uncommitted store custody changed")
	if check == nil || s.UID == "" || !namePattern.MatchString(s.Slug) || !sharedOwner.MatchString(s.Source.Owner) || !sharedOwner.MatchString(s.Target.Owner) || s.Source.Owner == s.Target.Owner || s.Source.Gateway == s.Target.Gateway || len(s.Original) == 0 || len(s.Roster) == 0 || !commitSHA.MatchString(c.SourceSHA) || len(c.Expressions) == 0 {
		return nil, invalid
	}
	if _, err := tx.Exec(ctx, "SET LOCAL search_path=pg_catalog; SET LOCAL row_security=off; SET LOCAL lock_timeout='10s'; SET LOCAL statement_timeout='30s'"); err != nil {
		return nil, err
	}
	keys := []string{"user:" + s.UID, "gateway:" + s.Target.Gateway, "gateway:" + s.Source.Gateway}
	slices.Sort(keys)
	for _, key := range keys {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "octogee-agent-store-credentials:"+key); err != nil {
			return nil, err
		}
	}
	if err := check(); err != nil {
		return nil, err
	}
	for _, owner := range []OwnerBinding{s.Source, s.Target} {
		if err := verifyStoreOwner(ctx, tx, owner); err != nil {
			return nil, err
		}
	}
	source := map[string]bool{}
	revoked := []string{}
	for _, row := range s.Original {
		if row.GatewayID == nil || *row.GatewayID != s.Source.Gateway || row.Kind != "agent" || !AgentForSlug(row.AgentID, s.Slug) || !storeKey.MatchString(row.StoreID) || !schemaName.MatchString(row.Schema) || row.Schema == "public" || strings.HasPrefix(row.Schema, "pg_") || source[row.Schema] || source[row.StoreID] {
			return nil, invalid
		}
		source[row.Schema], source[row.StoreID] = true, true
		var grant bool
		err := tx.QueryRow(ctx, `SELECT has_schema_privilege($2::name,n.oid,'USAGE') OR EXISTS (SELECT FROM pg_class c WHERE c.relnamespace=n.oid AND c.relkind IN ('r','v') AND has_table_privilege($2::name,c.oid,'SELECT')) FROM pg_namespace n JOIN pg_roles r ON r.oid=n.nspowner WHERE n.nspname=$1 AND r.rolname=$3`, row.Schema, s.Target.Owner, s.Source.Owner).Scan(&grant)
		if err != nil {
			return nil, invalid
		}
		if err := assertStoreIdentity(ctx, tx, SourceAnchor{Schema: row.Schema, StoreID: row.StoreID, AgentID: row.AgentID}); err != nil {
			return nil, err
		}
		if grant {
			revoked = append(revoked, row.Schema)
		}
	}
	bound := map[string]platformstate.AgentStoreRecord{}
	for _, row := range s.Bound {
		if row.GatewayID == nil || *row.GatewayID != s.Target.Gateway || row.Kind != "agent" || !slices.Contains(s.Roster, row.AgentID) || source[row.Schema] || source[row.StoreID] || !schemaName.MatchString(row.Schema) || !storeKey.MatchString(row.StoreID) || bound[row.Schema].Schema != "" {
			return nil, invalid
		}
		bound[row.Schema] = row
	}
	rows, err := tx.Query(ctx, `SELECT n.nspname,n.oid::text,r.rolname FROM pg_namespace n JOIN pg_roles r ON r.oid=n.nspowner WHERE r.rolname=$1 AND NOT r.rolcanlogin ORDER BY n.nspname`, s.Target.Owner)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ErasureTarget, error) {
		var t ErasureTarget
		err := row.Scan(&t.Schema, &t.OID, &t.Owner)
		return t, err
	})
	if err != nil {
		return nil, err
	}
	var pending []ErasureTarget
	seen := map[string]bool{}
	for _, candidate := range all {
		if source[candidate.Schema] {
			return nil, invalid
		}
		t, ours, err := candidate.identity(ctx, tx, s.Slug)
		if err != nil {
			return nil, err
		}
		if !ours {
			continue
		}
		if source[t.StoreID] || !slices.Contains(s.Roster, t.AgentID) || seen[t.AgentID] || seen[t.StoreID] {
			return nil, invalid
		}
		if len(s.Bound) > 0 {
			row := bound[t.Schema]
			if row.AgentID != t.AgentID || row.StoreID != t.StoreID {
				return nil, invalid
			}
			delete(bound, t.Schema)
		}
		seen[t.AgentID], seen[t.StoreID] = true, true
		pending = append(pending, t)
	}
	for schema := range bound {
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_namespace WHERE nspname=$1)", schema).Scan(&exists); err != nil || exists {
			return nil, invalid
		}
	}
	dropped := []string{}
	for _, t := range pending {
		if err := c.dropBoundSchema(ctx, tx, t, s.Slug, true, check); err != nil {
			return nil, err
		}
		dropped = append(dropped, t.Schema)
	}
	if len(revoked) > 0 {
		slices.Sort(revoked)
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+schemaIdentifier(s.Source.Owner)); err != nil {
			return nil, err
		}
		for _, schema := range revoked {
			for _, command := range []string{"REVOKE SELECT ON ALL TABLES IN SCHEMA ", "REVOKE USAGE ON SCHEMA "} {
				if _, err := tx.Exec(ctx, command+schemaIdentifier(schema)+" FROM "+schemaIdentifier(s.Target.Owner)); err != nil {
					return nil, err
				}
			}
		}
		if _, err := tx.Exec(ctx, "RESET ROLE"); err != nil {
			return nil, err
		}
	}
	if err := check(); err != nil {
		return nil, err
	}
	return map[string]any{"droppedSchemas": dropped, "revokedSourceSchemas": revoked}, nil
}
