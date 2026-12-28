// Command qualify-store-catalog checks the store catalogs the controller trusts against the native schemas of the pinned OpenClaw build.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

const usage = `Usage, from fleet-controller/go:
  go run ./cmd/qualify-store-catalog emit-ddl <checkout>
      prints the native DDL as JSON
  OCTOGEE_TEST_POSTGRES_DSN=<disposable database> go run ./cmd/qualify-store-catalog [-write] <checkout>
  OCTOGEE_TEST_POSTGRES_DSN=<disposable database> go run ./cmd/qualify-store-catalog [-write] -ddl=<native-ddl.json> -source-sha=<sha>
      fails when a catalog differs from the native schemas, or replaces both catalogs with -write
<checkout> is a clean OpenClaw checkout with its dependencies, at the sourceSha in gateway/openclaw-tarball/current.json`

const emitDDL = `
import { postgresSchemaMetadataSql, postgresSchemaSql } from "./src/infra/database-engine/postgres-schema.ts";
import { stateEngineSchema } from "./src/state/openclaw-state-db-engine.ts";
import { agentEngineSchema } from "./src/state/openclaw-agent-db-engine.ts";
import { memoryVectorSearchSchema, memoryTextSearchSchema, memoryStandingIntentSearchSchema } from "./packages/memory-host-sdk/src/host/memory-search-schema.ts";
const schema = "` + migration.NativeSchemaPlaceholder + `";
const searchExtensions = {
  memoryText: memoryTextSearchSchema("trigram"),
  memoryStandingIntent: memoryStandingIntentSearchSchema,
  memoryVector: memoryVectorSearchSchema(1536),
};
const schemas = [agentEngineSchema, ...(agentEngineSchema.postgresMigrations ?? []).flatMap(step =>
  [step.fromSchema, step.schema].map(definition => ({ id: "agent", version: step.version, sqlite: "",
    search: agentEngineSchema.search, ...definition })))];
// Include first-use tables as well as eager and version-additive tables.
const tables = stateEngineSchema.postgresFragments.flatMap(({ tables }) =>
  tables.map(table => ({ kind: "table", table })));
process.stdout.write(JSON.stringify({ metadata: postgresSchemaMetadataSql,
  state: postgresSchemaSql(stateEngineSchema, schema, tables),
  agents: [...new Set(schemas.map(definition => postgresSchemaSql({ ...definition, searchExtensions }, schema)))] }));
`

func output(ctx context.Context, directory, name string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, name, args...)
	command.Dir, command.Stderr = directory, os.Stderr
	out, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("%s in %s: %w", name, directory, err)
	}
	return bytes.TrimSpace(out), nil
}

func nativeDDL(ctx context.Context, checkout, pin string) ([]byte, error) {
	head, err := output(ctx, checkout, "git", "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	dirty, err := output(ctx, checkout, "git", "status", "--porcelain")
	if err != nil {
		return nil, err
	}
	if string(head) != pin || len(dirty) > 0 {
		return nil, fmt.Errorf("OpenClaw must be clean at the pinned source SHA %s", pin)
	}
	return output(ctx, checkout, "node", "--import", "./scripts/tsx.mjs", "--input-type=module", "-e", emitDDL)
}

func run(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("qualify-store-catalog", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	root := flags.String("root", "../..", "")
	write := flags.Bool("write", false, "")
	file := flags.String("ddl", "", "")
	source := flags.String("source-sha", "", "")
	if flags.Parse(args) != nil {
		return errors.New(usage)
	}
	raw, err := os.ReadFile(filepath.Join(*root, "gateway/openclaw-tarball/current.json"))
	if err != nil {
		return err
	}
	var pin struct {
		SourceSHA string `json:"sourceSha"`
	}
	if err := json.Unmarshal(raw, &pin); err != nil {
		return err
	}
	emit := flags.Arg(0) == "emit-ddl"
	var ddl []byte
	switch {
	case emit && flags.NArg() == 2:
		ddl, err = nativeDDL(ctx, flags.Arg(1), pin.SourceSHA)
	case !emit && flags.NArg() == 1 && *file == "":
		ddl, err = nativeDDL(ctx, flags.Arg(0), pin.SourceSHA)
	case flags.NArg() == 0 && *file != "" && *source != "":
		if *source != pin.SourceSHA {
			return fmt.Errorf("the native DDL came from %s, but current.json pins %s", *source, pin.SourceSHA)
		}
		ddl, err = os.ReadFile(*file)
	default:
		return errors.New(usage)
	}
	if err != nil {
		return err
	}
	if emit {
		_, err = stdout.Write(ddl)
		return err
	}
	return qualify(ctx, *root, pin.SourceSHA, ddl, *write, stdout)
}

func qualify(ctx context.Context, root, pin string, raw []byte, write bool, stdout io.Writer) error {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		return errors.New(usage)
	}
	var ddl migration.NativeDDL
	if err := json.Unmarshal(raw, &ddl); err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	agent, state, err := migration.QualifyCatalogs(ctx, conn, pin, ddl)
	if err != nil {
		return err
	}
	var stale []string
	for _, catalog := range []struct {
		name      string
		qualified migration.TrustedCatalog
	}{{"agent-store-routines.json", agent}, {"builder-state-routines.json", state}} {
		path := filepath.Join(root, "fleet-controller/go/catalogs", catalog.name)
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var committed migration.TrustedCatalog
		if err := json.Unmarshal(content, &committed); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		q := catalog.qualified
		changes := committed.Changes(q)
		fmt.Fprintf(stdout, "%s: %d routines, %d triggers and %d expressions from %s, %d changed\n", catalog.name, len(q.Routines), len(q.Triggers), len(q.Expressions), pin, len(changes))
		for _, change := range changes {
			stale = append(stale, catalog.name+" "+change)
		}
		if write {
			content, err := json.MarshalIndent(q, "", "  ")
			if err != nil {
				return err
			}
			if err := os.WriteFile(path, append(content, '\n'), 0o644); err != nil {
				return err
			}
		}
	}
	if len(stale) > 0 && !write {
		return fmt.Errorf("the catalogs do not match the pinned build; run again with -write and commit them:\n%s", strings.Join(stale, "\n"))
	}
	return nil
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	err := run(ctx, os.Args[1:], os.Stdout)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
