package migration

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

const NativeSchemaPlaceholder = "__SCHEMA__"

// NativeDDL holds the schemas one native build creates, with NativeSchemaPlaceholder for the schema name.
type NativeDDL struct {
	Metadata string   `json:"metadata"`
	State    string   `json:"state"`
	Agents   []string `json:"agents"`
}

// QualifyCatalogs creates each native schema, records its definitions and rolls it back.
// A state definition never enters the agent catalog, nor an agent definition the state catalog.
func QualifyCatalogs(ctx context.Context, conn *pgx.Conn, sourceSHA string, ddl NativeDDL) (agent, state TrustedCatalog, err error) {
	if strings.TrimSpace(ddl.State) == "" || len(ddl.Agents) == 0 {
		return agent, state, errors.New("expected native state and agent DDL")
	}
	if agent, err = qualifyCatalog(ctx, conn, sourceSHA, "", ddl.Metadata, ddl.Agents); err != nil {
		return agent, state, err
	}
	state, err = qualifyCatalog(ctx, conn, sourceSHA, "state", ddl.Metadata, []string{ddl.State})
	return agent, state, err
}

func qualifyCatalog(ctx context.Context, conn *pgx.Conn, sourceSHA, family, metadata string, schemas []string) (TrustedCatalog, error) {
	out := TrustedCatalog{SourceSHA: sourceSHA, Family: family, Routines: map[string][]string{}, Triggers: map[string][]string{}, Expressions: map[string][]string{}}
	var random [16]byte
	_, _ = rand.Read(random[:])
	schema := "octogee_qualify_" + hex.EncodeToString(random[:])
	for _, ddl := range schemas {
		if err := out.record(ctx, conn, schema, strings.ReplaceAll(metadata, NativeSchemaPlaceholder, schema), strings.ReplaceAll(ddl, NativeSchemaPlaceholder, schema)); err != nil {
			return out, err
		}
	}
	if !out.complete(family) {
		return out, fmt.Errorf("the native %s schema does not make a catalog the controller accepts", cmp.Or(family, "agent"))
	}
	return out, nil
}

func (c TrustedCatalog) record(ctx context.Context, conn *pgx.Conn, schema string, setup ...string) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	statements := append([]string{"CREATE SCHEMA " + schema + "; SET LOCAL search_path = " + schema}, setup...)
	for _, sql := range append(statements, "SET LOCAL search_path = pg_catalog") {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return err
		}
	}
	if err := readRoutines(ctx, tx, schema, collected(c.Routines)); err != nil {
		return err
	}
	if err := readTriggers(ctx, tx, schema, collected(c.Triggers)); err != nil {
		return err
	}
	return readExpressions(ctx, tx, schema, collected(c.Expressions), expressionsSQL)
}

func collected(table map[string][]string) visitDefinition {
	return func(key, fingerprint string) error {
		if !slices.Contains(table[key], fingerprint) {
			table[key] = append(table[key], fingerprint)
		}
		return nil
	}
}

// Changes names what differs between a committed catalog and the one its pinned build produces.
func (c TrustedCatalog) Changes(qualified TrustedCatalog) []string {
	var out []string
	if c.SourceSHA != qualified.SourceSHA {
		out = append(out, "sourceSha "+c.SourceSHA)
	}
	if c.Family != qualified.Family {
		out = append(out, "family "+c.Family)
	}
	for _, table := range []struct {
		name          string
		before, after map[string][]string
	}{{"routine", c.Routines, qualified.Routines}, {"trigger", c.Triggers, qualified.Triggers}, {"expression", c.Expressions, qualified.Expressions}} {
		keys := maps.Clone(table.after)
		maps.Copy(keys, table.before)
		for _, key := range slices.Sorted(maps.Keys(keys)) {
			if !slices.Equal(table.before[key], table.after[key]) {
				out = append(out, table.name+" "+key)
			}
		}
	}
	return out
}
