package provisioner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

type stageSimRow struct {
	vals []any
	err  error
}

func (r stageSimRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i := range dest {
		switch d := dest[i].(type) {
		case *bool:
			*d = r.vals[i].(bool)
		case *string:
			*d = r.vals[i].(string)
		default:
			return fmt.Errorf("unsupported scan dest %T", dest[i])
		}
	}
	return nil
}

type stageSimAdminDB struct {
	loginRole      string
	ownerRole      string
	createdSchemas map[string]string
}

func (db *stageSimAdminDB) QueryRow(_ context.Context, q string, args ...any) pgx.Row {
	switch {
	case strings.Contains(q, "FROM pg_catalog.pg_auth_members"):
		if args[0].(string) == db.loginRole {
			return stageSimRow{vals: []any{db.ownerRole}}
		}
		return stageSimRow{err: pgx.ErrNoRows}
	case strings.Contains(q, "FROM pg_catalog.pg_roles") && strings.Contains(q, "pg_has_role"):
		return stageSimRow{vals: []any{args[0].(string) == db.ownerRole}}
	case strings.Contains(q, "FROM pg_catalog.pg_namespace"):
		schema := args[0].(string)
		owner, ok := db.createdSchemas[schema]
		if !ok {
			return stageSimRow{err: pgx.ErrNoRows}
		}
		return stageSimRow{vals: []any{owner, true}}
	default:
		return stageSimRow{err: fmt.Errorf("unexpected QueryRow: %s", q)}
	}
}

func (db *stageSimAdminDB) Exec(_ context.Context, stmt string, _ ...any) (pgconn.CommandTag, error) {
	const prefix = "CREATE SCHEMA IF NOT EXISTS "
	if !strings.HasPrefix(stmt, prefix) {
		return pgconn.CommandTag{}, fmt.Errorf("unexpected Exec: %s", stmt)
	}
	rest := strings.TrimPrefix(stmt, prefix)
	rawSchema, rawOwner, ok := strings.Cut(rest, " AUTHORIZATION ")
	if !ok {
		return pgconn.CommandTag{}, errors.New("missing AUTHORIZATION")
	}
	unquote := func(s string) string {
		s = strings.TrimSpace(s)
		if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
			return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
		}
		return s
	}
	schema := unquote(rawSchema)
	if _, exists := db.createdSchemas[schema]; !exists {
		db.createdSchemas[schema] = unquote(rawOwner)
	}
	return pgconn.CommandTag{}, nil
}

func TestInitializeProjectStorePrecreatesAuthorizedSchemaWithoutAdminEnvLeak(t *testing.T) {
	const (
		loginRole = "octogee_gateway_3c8c685a9f29db879eb91794"
		ownerRole = "octogee_builder_111111111111111111111111"
	)
	simDB := &stageSimAdminDB{
		loginRole:      loginRole,
		ownerRole:      ownerRole,
		createdSchemas: map[string]string{},
	}

	stageDir := t.TempDir()
	lockFile, err := os.Open(stageDir)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()

	envSeenFile := filepath.Join(t.TempDir(), "child-env.txt")
	stubBin := filepath.Join(t.TempDir(), "openclaw-stub")
	// Stub openclaw CLI verifies admin secrets are NOT leaked into child env and that the SQLite anchor already exists.
	script := fmt.Sprintf(`#!/bin/sh
set -eu
env > %q
if [ -n "${OPENCLAW_AGENT_STORE_ADMIN_DSN:-}" ] || [ -n "${OPENCLAW_AGENT_STORE_OWNER_ROLE:-}" ]; then
  echo "admin credentials leaked into openclaw child environment" >&2
  exit 2
fi
agent_dir=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--agent-dir" ]; then
    agent_dir="$2"
    shift 2
    continue
  fi
  shift
done
test -s "$agent_dir/openclaw-agent.sqlite"
`, envSeenFile)
	if err := os.WriteFile(stubBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"OPENCLAW_BIN":                        stubBin,
		"OPENCLAW_AGENT_STORE_DSN":            "postgresql://" + loginRole + ":secret@127.0.0.1:5432/octogee_agents?sslmode=require",
		"OPENCLAW_AGENT_STORE_ADMIN_DSN":      "postgresql://octogee_admin:adminsecret@127.0.0.1:5432/octogee_agents?sslmode=require",
		"OCTOGEE_WITHHOLD_AGENT_STORE_CREATE": "true",
	}
	lookup := func(k string) string { return env[k] }
	svc := &LifecycleService{
		LookupEnv:      lookup,
		mountAnchorOps: runtimerestore.NodeAnchorOps{LookupEnv: lookup},
		openSchemaAdmin: func(_ context.Context, gotDSN string) (runtimerestore.SchemaAdminDB, func(context.Context) error, error) {
			if gotDSN != env["OPENCLAW_AGENT_STORE_ADMIN_DSN"] {
				return nil, nil, fmt.Errorf("unexpected admin DSN %q", gotDSN)
			}
			return simDB, func(context.Context) error { return nil }, nil
		},
	}

	if err := svc.initializeProjectStore(t.Context(), stageDir, "octogee-alice-proj-app1-coach", lockFile); err != nil {
		t.Fatalf("initializeProjectStore failed: %v", err)
	}

	anchor, err := svc.mountAnchorOps.ReadPostgresAgentAnchor(t.Context(), filepath.Join(stageDir, "openclaw-agent.sqlite"))
	if err != nil || anchor == nil {
		t.Fatalf("expected pre-seeded SQLite anchor in stageDir, got anchor=%+v err=%v", anchor, err)
	}
	if gotOwner := simDB.createdSchemas[anchor.Schema]; gotOwner != ownerRole {
		t.Fatalf("expected schema %q pre-created with AUTHORIZATION %q, got %q (all=%v)", anchor.Schema, ownerRole, gotOwner, simDB.createdSchemas)
	}
	childEnvBytes, err := os.ReadFile(envSeenFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(childEnvBytes), "OPENCLAW_AGENT_STORE_ADMIN_DSN") {
		t.Fatal("OPENCLAW_AGENT_STORE_ADMIN_DSN leaked to openclaw subprocess")
	}
}

func TestInitializeProjectStoreRejectsMismatchedOwnerRoleOverrideBeforeSchemaCreation(t *testing.T) {
	const (
		loginRole      = "octogee_gateway_3c8c685a9f29db879eb91794"
		resolvedOwner  = "octogee_builder_111111111111111111111111"
		mismatchedRole = "octogee_builder_222222222222222222222222"
	)
	simDB := &stageSimAdminDB{
		loginRole:      loginRole,
		ownerRole:      resolvedOwner,
		createdSchemas: map[string]string{},
	}

	stageDir := t.TempDir()
	lockFile, err := os.Open(stageDir)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()

	stubMarker := filepath.Join(t.TempDir(), "ran")
	stubBin := filepath.Join(t.TempDir(), "openclaw-stub")
	if err := os.WriteFile(stubBin, []byte("#!/bin/sh\ntouch "+stubMarker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"OPENCLAW_BIN":                    stubBin,
		"OPENCLAW_AGENT_STORE_DSN":        "postgresql://" + loginRole + ":secret@127.0.0.1:5432/octogee_agents?sslmode=require",
		"OPENCLAW_AGENT_STORE_ADMIN_DSN":  "postgresql://octogee_admin:adminsecret@127.0.0.1:5432/octogee_agents?sslmode=require",
		"OPENCLAW_AGENT_STORE_OWNER_ROLE": mismatchedRole,
	}
	lookup := func(k string) string { return env[k] }
	svc := &LifecycleService{
		LookupEnv:      lookup,
		mountAnchorOps: runtimerestore.NodeAnchorOps{LookupEnv: lookup},
		openSchemaAdmin: func(_ context.Context, _ string) (runtimerestore.SchemaAdminDB, func(context.Context) error, error) {
			return simDB, func(context.Context) error { return nil }, nil
		},
	}

	err = svc.initializeProjectStore(t.Context(), stageDir, "octogee-alice-proj-app2-coach", lockFile)
	if err == nil || !strings.Contains(err.Error(), "OPENCLAW_AGENT_STORE_OWNER_ROLE") {
		t.Fatalf("expected mismatched OPENCLAW_AGENT_STORE_OWNER_ROLE error, got %v", err)
	}
	if len(simDB.createdSchemas) != 0 {
		t.Fatalf("expected zero pre-created schemas on owner role mismatch, got %v", simDB.createdSchemas)
	}
	if _, statErr := os.Lstat(filepath.Join(stageDir, "openclaw-agent.sqlite")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no SQLite anchor file on owner role mismatch, stat err=%v", statErr)
	}
	if _, statErr := os.Lstat(stubMarker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("openclaw child command ran despite mismatched owner role override")
	}

	// Matching OPENCLAW_AGENT_STORE_OWNER_ROLE succeeds and authorizes resolvedOwner.
	env["OPENCLAW_AGENT_STORE_OWNER_ROLE"] = resolvedOwner
	if err := svc.initializeProjectStore(t.Context(), stageDir, "octogee-alice-proj-app2-coach", lockFile); err != nil {
		t.Fatalf("expected matching OPENCLAW_AGENT_STORE_OWNER_ROLE to succeed, got %v", err)
	}
	if len(simDB.createdSchemas) != 1 {
		t.Fatalf("expected 1 created schema after matching override, got %v", simDB.createdSchemas)
	}
}
