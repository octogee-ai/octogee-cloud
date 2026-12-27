package openclawboot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

const doctorID = "octogee-alice-coach"
const doctorUUID = "0670a765-83db-4348-8c5e-59de3ed15712"
const doctorConfigFixture = `{"agents":{"ownership":"explicit","entries":{"octogee-alice-coach":{},"octogee-bob-coach":{}}},"bindings":[{"agentId":"octogee-alice-coach"},{"agentId":"octogee-bob-coach"}],"channels":{"mattermost":{"accounts":{"alice-coach":{},"bob-coach":{"enabled":true}}}}}`

type testDoctorOps struct {
	runtimerestore.AnchorOps
	version          int
	owner            string
	schedulerRows    []map[string]any
	schedulerAnchor  *runtimerestore.PostgresAnchor
	schedulerCols    []string
	schedulerQueries []string
}

func (o *testDoctorOps) ReadPostgresAgentAnchor(_ context.Context, path string) (*runtimerestore.PostgresAnchor, error) {
	if filepath.Base(path) == "openclaw.sqlite" {
		return o.schedulerAnchor, nil
	}
	return &runtimerestore.PostgresAnchor{StoreID: doctorUUID, Schema: "fixture"}, nil
}
func (o *testDoctorOps) QueryPostgresStore(_ context.Context, _ runtimerestore.PostgresAnchor, query string) ([]map[string]any, error) {
	if strings.Contains(query, "information_schema.columns") {
		o.schedulerQueries = append(o.schedulerQueries, query)
		cols := o.schedulerCols
		if cols == nil {
			cols = []string{"owner_agent_id", "declaration_key"}
		}
		rows := make([]map[string]any, 0, len(cols))
		for _, c := range cols {
			rows = append(rows, doctorObject{"column_name": c})
		}
		return rows, nil
	}
	if strings.Contains(query, "cron_jobs") {
		o.schedulerQueries = append(o.schedulerQueries, query)
		if o.schedulerRows != nil {
			return o.schedulerRows, nil
		}
		return []doctorObject{{"agent_id": o.owner}}, nil
	}
	if o.schedulerAnchor != nil && strings.Contains(query, "openclaw_schema_meta") {
		return []doctorObject{{"store": "gateway_state", "store_id": o.schedulerAnchor.StoreID, "version": float64(o.version)}}, nil
	}
	return []doctorObject{{"store_id": doctorUUID, "version": float64(o.version), "schema_version": fmt.Sprint(o.version), "role": "agent", "agent_id": doctorID}}, nil
}
func (o *testDoctorOps) SchedulerOwners(_ context.Context, _ string) ([]map[string]any, error) {
	if o.schedulerRows != nil {
		return o.schedulerRows, nil
	}
	return []doctorObject{{"agent_id": o.owner}}, nil
}

func doctorFixture(t *testing.T) (sourceDoctor, fleetbroker.SourceDoctorRequest, string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, "state")
	bin := filepath.Join(home, "openclaw")
	anchor := runtimerestore.AgentStorePath(root, doctorID)
	for _, path := range []string{anchor, runtimerestore.LocalStateStorePath(root)} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "openclaw.json"), []byte(doctorConfigFixture), 0600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
set -eu
case "$1" in
database)
test -z "${OPENCLAW_AGENT_STORE_DSN:-}" && test -z "${GATEWAY_ID:-}" || exit 5
printf '{"schema":"openclaw.agent-schema-preflight.v1","agentId":"%s","databasePath":"%s","status":"indeterminate","foundVersion":null,"requiresWrite":false,"targetVersion":16}' "$5" "$3"
exit 1;;
setup)
test "$HOME" = "$OPENCLAW_STATE_DIR"
grep -q octogee-source-doctor-bootstrap "$OPENCLAW_CONFIG_PATH"
;;
doctor)
test "$*" = "doctor --fix --non-interactive"
if test "$HOME" = "$OPENCLAW_STATE_DIR"; then
test -z "${GATEWAY_ID:-}"
test -f "$HOME/agents/octogee-alice-coach/agent/openclaw-agent.sqlite"
grep -q '"engine":"postgres"' "$OPENCLAW_CONFIG_PATH"
printf private-evidence
else
if grep -q octogee-bob-coach "$OPENCLAW_CONFIG_PATH"; then exit 7; fi
printf scheduler-evidence
fi;;
*) exit 8;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"OPENCLAW_STATE_DIR": root, "OPENCLAW_AGENT_STORE_DSN": "fixture", "HOME": home, "BUILD_SHA": "release", "GATEWAY_ID": "gw"}
	d := sourceDoctor{binary: bin, env: func(k string) string { return env[k] }, assert: func() error { return nil }, ops: &testDoctorOps{version: 16, owner: doctorID}}
	req := fleetbroker.SourceDoctorRequest{AgentIDs: []string{doctorID}, RequestID: "request", HasPostgresAgentStores: true, PostgresAgentStores: []fleetbroker.PostgresAgentStoreAnchor{{AgentID: doctorID, StoreID: doctorUUID, Schema: "fixture"}}, SchedulerStateRecovery: true, HasSchedulerRecovery: true}
	return d, req, anchor
}

func TestDoctorClaimFences(t *testing.T) {
	for _, tc := range []struct{ name, err string }{
		{"success", ""}, {"foreign", "outside"}, {"changed", "changed"}, {"sidecar", "not closed"}, {"revoked", "revoked"}, {"version", "identity/version"}, {"roster", "captured owner"}, {"directory", "exported state"}, {"command", "exit 5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, req, anchor := doctorFixture(t)
			config := filepath.Join(d.env("OPENCLAW_STATE_DIR"), "openclaw.json")
			write := func(path, data string) {
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.name {
			case "foreign":
				d.ops = &testDoctorOps{owner: "outside", version: 16}
			case "version":
				d.ops = &testDoctorOps{owner: doctorID, version: 15}
			case "changed", "revoked":
				count := 0
				d.assert = func() error {
					count++
					if count == 7 {
						if tc.name == "revoked" {
							return errors.New("revoked")
						}
						write(anchor, "changed")
					}
					return nil
				}
			case "sidecar":
				write(anchor+"-wal", "busy")
			case "roster":
				req.PostgresAgentStores[0].Schema = "different"
			case "directory":
				write(config, strings.Replace(doctorConfigFixture, `"octogee-bob-coach":{}`, `"octogee-bob-coach":{"workspace":"~/.octogee-source-doctor-diagnostics"}`, 1))
			case "command":
				write(d.binary, "#!/bin/sh\necho private-content >&2\nexit 5\n")
			}
			before, err := snapshot(config)
			if err != nil {
				t.Fatal(err)
			}
			var logs strings.Builder
			err = d.repair(t.Context(), req, "release", func(msg string) { logs.WriteString(msg) })
			if strings.Contains(logs.String()+fmt.Sprint(err), "private-content") {
				t.Fatal("leaked command output")
			}
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("got %v, wanted %q", err, tc.err)
				}
				if err := before.unchanged(); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkDoctorResult(t, d.env("HOME"), config)
		})
	}
}
func checkDoctorResult(t *testing.T, home, config string) {
	t.Helper()
	raw, err := os.ReadFile(config)
	if err != nil || strings.Contains(string(raw), "octogee-bob-coach") || !strings.Contains(string(raw), `"bob-coach":{"enabled":false}`) {
		t.Fatalf("projection %q: %v", raw, err)
	}
	dir := filepath.Join(home, ".octogee-source-doctor-diagnostics", "slot-0")
	for name, want := range map[string]string{"stdout.bin": "scheduler-evidence", "metadata.json": `"status":"passed"`} {
		saved, err := snapshot(filepath.Join(dir, name))
		if err != nil || saved.info.Mode().Perm() != 0600 || !strings.Contains(string(saved.data), want) {
			t.Fatalf("invalid %s: %q %v", name, saved.data, err)
		}
	}
}

// Exercise the production default (including real SQLite anchors and PostgreSQL
// queries) with an isolated schema. Only the installed OpenClaw CLI is simulated.
func TestPostgresSourceDoctorBootIntegration(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set OCTOGEE_TEST_POSTGRES_DSN for the disposable PostgreSQL fixture")
	}
	d, req, anchor := doctorFixture(t)
	root := d.env("OPENCLAW_STATE_DIR")
	for _, k := range []string{"HOME", "OPENCLAW_STATE_DIR", "GATEWAY_ID", "BUILD_SHA"} {
		t.Setenv(k, d.env(k))
	}
	t.Setenv("OPENCLAW_CONFIG_PATH", filepath.Join(root, "openclaw.json"))
	t.Setenv("OPENCLAW_AGENT_STORE_DSN", dsn)
	schema := fmt.Sprintf("doctor_fixture_%d", time.Now().UnixNano())
	req.PostgresAgentStores[0].Schema = schema
	ops := runtimerestore.NodeAnchorOps{}
	if err := ops.WriteAnchorTempFile(t.Context(), anchor, runtimerestore.PostgresAnchor{StoreID: doctorUUID, Schema: schema}); err != nil {
		t.Fatal(err)
	}
	sql := func(query string) {
		conn, err := pgx.Connect(context.Background(), dsn)
		if err != nil {
			t.Fatalf("fixture pgx connect: %v", err)
		}
		defer conn.Close(context.Background())
		if _, err := conn.Exec(context.Background(), query); err != nil {
			t.Fatalf("fixture sql: %v", err)
		}
	}
	sqliteCmd := exec.Command("node", "--input-type=module", "-e", `
import {DatabaseSync} from 'node:sqlite';
const db=new DatabaseSync(process.argv[1]);
db.exec("CREATE TABLE cron_jobs (agent_id text); INSERT INTO cron_jobs VALUES ('octogee-alice-coach')");
db.close();
`, runtimerestore.LocalStateStorePath(root))
	if out, err := sqliteCmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture sqlite: %v %s", err, out)
	}
	t.Cleanup(func() { sql("DROP SCHEMA IF EXISTS " + schema + " CASCADE") })
	sql(fmt.Sprintf(`CREATE SCHEMA %[1]s;
CREATE TABLE %[1]s.openclaw_schema_meta (store text,store_id text,version integer);
INSERT INTO %[1]s.openclaw_schema_meta VALUES ('agent','%[2]s',16);
CREATE TABLE %[1]s.schema_meta (meta_key text,role text,agent_id text,schema_version integer);
INSERT INTO %[1]s.schema_meta VALUES ('primary','agent','%[3]s',16);`, schema, doctorUUID, doctorID))
	claims, assertions, done := 0, 0, 0
	client := &stubBootClient{claimFn: func() (fleetbroker.OpenClawBootClaim, error) {
		claims++
		return fleetbroker.OpenClawBootClaim{Action: "doctor", SourceDoctor: &req}, nil
	},
		assertFn: func(in fleetbroker.OpenClawDoctorAssertInput) error {
			assertions++
			if in.RequestID != "request" || in.ReleaseKey != "release" {
				t.Fatal(in)
			}
			return nil
		},
		doctorFn: func(in fleetbroker.OpenClawDoctorCompleteInput) error {
			done++
			if in.RequestID != "request" || in.ReleaseKey != "release" || len(in.VerifiedAgentIDs) != 1 || in.VerifiedAgentIDs[0] != doctorID {
				t.Fatal(in)
			}
			return nil
		}}
	if err := RunPhase(t.Context(), "before-start", true, Options{Client: client, OpenClawBinary: d.binary, InstalledOpenClawBuild: func() (string, error) { return strings.Repeat("a", 40), nil }}); err != nil {
		t.Fatal(err)
	}
	if claims != 1 || assertions < 10 || done != 1 {
		t.Fatal(claims, assertions, done)
	}
	checkDoctorResult(t, d.env("HOME"), os.Getenv("OPENCLAW_CONFIG_PATH"))
}

func TestDefaultDoctorRespectsOriginalClaim(t *testing.T) {
	for _, test := range []struct{ name, want string }{{"wait", "request changed"}, {"missing", "incomplete"}, {"dsn", "requires OPENCLAW_AGENT_STORE_DSN"}} {
		t.Run(test.name, func(t *testing.T) {
			d, req, _ := doctorFixture(t)
			count := 0
			client := &stubBootClient{claimFn: func() (fleetbroker.OpenClawBootClaim, error) {
				count++
				current := req
				if test.name == "wait" {
					if count == 1 {
						return fleetbroker.OpenClawBootClaim{Action: "wait", SourceDoctor: &current}, nil
					}
					current.PostgresAgentStores = []fleetbroker.PostgresAgentStoreAnchor{{AgentID: doctorID, StoreID: doctorUUID, Schema: "replaced"}}
				}
				if test.name == "missing" {
					current.PostgresAgentStores = nil
				}
				return fleetbroker.OpenClawBootClaim{Action: "doctor", SourceDoctor: &current}, nil
			}, doctorFn: func(fleetbroker.OpenClawDoctorCompleteInput) error { t.Fatal("completed invalid claim"); return nil }}
			err := RunPhase(t.Context(), "before-start", true, Options{Client: client, OpenClawBinary: d.binary, InstalledOpenClawBuild: func() (string, error) { return strings.Repeat("a", 40), nil }, Wait: func(context.Context, time.Duration) error { return nil }, LookupEnv: func(k string) string {
				if k == "OPENCLAW_AGENT_STORE_DSN" {
					return ""
				}
				return d.env(k)
			}})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %v, want %s", err, test.want)
			}
		})
	}
}

func TestCheckSchedulerSystemCron(t *testing.T) {
	const wantErr = "scheduler source Doctor found jobs outside the captured source roster"
	const dreamingKey = "memory-core:memory-dreaming-promotion"
	dreamingRow := doctorObject{"agent_id": nil, "owner_agent_id": nil, "declaration_key": dreamingKey}
	tenantRow := doctorObject{"agent_id": doctorID, "owner_agent_id": doctorID, "declaration_key": nil}

	for _, tc := range []struct {
		name    string
		rows    []map[string]any
		wantErr string
	}{
		{"dreaming_with_tenant", []map[string]any{dreamingRow, tenantRow}, ""},
		{"dreaming_only", []map[string]any{dreamingRow}, ""},
		{"null_agent_null_key", []map[string]any{{"agent_id": nil, "owner_agent_id": nil, "declaration_key": nil}}, wantErr},
		{"null_agent_empty_key", []map[string]any{{"agent_id": nil, "owner_agent_id": nil, "declaration_key": ""}}, wantErr},
		{"null_agent_unknown_key", []map[string]any{{"agent_id": nil, "owner_agent_id": nil, "declaration_key": "other:system-job"}}, wantErr},
		{"empty_agent_dreaming_key", []map[string]any{{"agent_id": "", "owner_agent_id": nil, "declaration_key": dreamingKey}}, wantErr},
		{"null_agent_empty_owner_dreaming_key", []map[string]any{{"agent_id": nil, "owner_agent_id": "", "declaration_key": dreamingKey}}, wantErr},
		{"null_agent_tenant_owner_dreaming_key", []map[string]any{{"agent_id": nil, "owner_agent_id": doctorID, "declaration_key": dreamingKey}}, wantErr},
		{"null_agent_foreign_owner_dreaming_key", []map[string]any{{"agent_id": nil, "owner_agent_id": "outside", "declaration_key": dreamingKey}}, wantErr},
		{"foreign_agent_dreaming_key", []map[string]any{{"agent_id": "outside", "owner_agent_id": nil, "declaration_key": dreamingKey}}, wantErr},
		{"missing_owner_and_key_columns", []map[string]any{{"agent_id": nil}}, wantErr},
		{"missing_owner_column", []map[string]any{{"agent_id": nil, "declaration_key": dreamingKey}}, wantErr},
		{"departed_tenant_agent", []map[string]any{{"agent_id": "octogee-bob-coach", "owner_agent_id": "octogee-bob-coach", "declaration_key": nil}}, wantErr},
		{"dreaming_plus_unknown_null_job", []map[string]any{dreamingRow, {"agent_id": nil, "owner_agent_id": nil, "declaration_key": nil}}, wantErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _, anchor := doctorFixture(t)
			d.root = d.env("OPENCLAW_STATE_DIR")
			snap, err := snapshot(anchor)
			if err != nil {
				t.Fatal(err)
			}
			d.stores = []doctorStore{{id: doctorID, anchor: runtimerestore.PostgresAnchor{StoreID: doctorUUID, Schema: "fixture"}, file: snap}}
			d.ops = &testDoctorOps{version: 16, schedulerRows: tc.rows}
			err = d.checkScheduler(t.Context())
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if tc.name == "dreaming_with_tenant" {
					dFull, fullReq, _ := doctorFixture(t)
					dFull.ops = &testDoctorOps{version: 16, schedulerRows: tc.rows}
					if err := dFull.repair(t.Context(), fullReq, "release", func(string) {}); err != nil {
						t.Fatalf("repair failed with built-in system cron: %v", err)
					}
					checkDoctorResult(t, dFull.env("HOME"), filepath.Join(dFull.env("OPENCLAW_STATE_DIR"), "openclaw.json"))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want %q", err, tc.wantErr)
			}
		})
	}

	for _, tc := range []struct {
		name      string
		cols      []string
		rows      []map[string]any
		wantQuery string
		wantErr   string
	}{
		{
			name:      "postgres_query_selects_owner_and_declaration_key",
			cols:      []string{"owner_agent_id", "declaration_key"},
			rows:      []map[string]any{dreamingRow, tenantRow},
			wantQuery: "SELECT DISTINCT agent_id, owner_agent_id, declaration_key FROM $schema.cron_jobs",
		},
		{
			name:      "postgres_legacy_schema_tenant_only",
			cols:      []string{},
			rows:      []map[string]any{{"agent_id": doctorID}},
			wantQuery: "SELECT DISTINCT agent_id FROM $schema.cron_jobs",
		},
		{
			name:      "postgres_legacy_schema_missing_owner_null_agent_fails_closed",
			cols:      []string{"declaration_key"},
			rows:      []map[string]any{{"agent_id": nil}},
			wantQuery: "SELECT DISTINCT agent_id FROM $schema.cron_jobs",
			wantErr:   wantErr,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _, anchor := doctorFixture(t)
			d.root = d.env("OPENCLAW_STATE_DIR")
			snap, err := snapshot(anchor)
			if err != nil {
				t.Fatal(err)
			}
			d.stores = []doctorStore{{id: doctorID, anchor: runtimerestore.PostgresAnchor{StoreID: doctorUUID, Schema: "agent_schema"}, file: snap}}
			ops := &testDoctorOps{
				version:         16,
				schedulerAnchor: &runtimerestore.PostgresAnchor{StoreID: "11111111-1111-4111-8111-111111111111", Schema: "state_schema"},
				schedulerCols:   tc.cols,
				schedulerRows:   tc.rows,
			}
			d.ops = ops
			err = d.checkScheduler(t.Context())
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want %q", err, tc.wantErr)
			}
			if len(ops.schedulerQueries) != 2 ||
				!strings.Contains(ops.schedulerQueries[0], "table_schema = 'state_schema'") ||
				ops.schedulerQueries[1] != tc.wantQuery {
				t.Fatalf("unexpected scheduler queries: got %v, want %q", ops.schedulerQueries, tc.wantQuery)
			}
		})
	}
}

func TestCheckSchedulerSQLiteSystemCron(t *testing.T) {
	const wantErr = "scheduler source Doctor found jobs outside the captured source roster"
	for _, tc := range []struct {
		name    string
		sql     string
		wantErr string
	}{
		{
			name: "dreaming_with_tenant",
			sql: `CREATE TABLE cron_jobs (agent_id TEXT, owner_agent_id TEXT, declaration_key TEXT);
INSERT INTO cron_jobs VALUES (NULL, NULL, 'memory-core:memory-dreaming-promotion');
INSERT INTO cron_jobs VALUES ('octogee-alice-coach', 'octogee-alice-coach', NULL);`,
		},
		{
			name: "dreaming_with_unowned_unknown_job",
			sql: `CREATE TABLE cron_jobs (agent_id TEXT, owner_agent_id TEXT, declaration_key TEXT);
INSERT INTO cron_jobs VALUES (NULL, NULL, 'memory-core:memory-dreaming-promotion');
INSERT INTO cron_jobs VALUES (NULL, NULL, NULL);`,
			wantErr: wantErr,
		},
		{
			name: "dreaming_with_owned_row",
			sql: `CREATE TABLE cron_jobs (agent_id TEXT, owner_agent_id TEXT, declaration_key TEXT);
INSERT INTO cron_jobs VALUES (NULL, 'outside', 'memory-core:memory-dreaming-promotion');`,
			wantErr: wantErr,
		},
		{
			name: "legacy_schema_null_agent_fails_closed",
			sql: `CREATE TABLE cron_jobs (agent_id TEXT);
INSERT INTO cron_jobs VALUES (NULL);`,
			wantErr: wantErr,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _, anchor := doctorFixture(t)
			d.root = d.env("OPENCLAW_STATE_DIR")
			snap, err := snapshot(anchor)
			if err != nil {
				t.Fatal(err)
			}
			dbPath := runtimerestore.LocalStateStorePath(d.root)
			cmd := exec.Command("node", "--input-type=module", "-e", `
import {DatabaseSync} from 'node:sqlite';
const db = new DatabaseSync(process.argv[1]);
db.exec(process.argv[2]);
db.close();
`, dbPath, tc.sql)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("sqlite fixture: %v %s", err, out)
			}
			d.stores = []doctorStore{{id: doctorID, anchor: runtimerestore.PostgresAnchor{StoreID: doctorUUID, Schema: "fixture"}, file: snap}}
			d.ops = runtimerestore.NodeAnchorOps{}
			err = d.checkScheduler(t.Context())
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want %q", err, tc.wantErr)
			}
		})
	}
}
