package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

const repository = "../../../.."

func write(t *testing.T, path string, content []byte) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func qualifies(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	err := run(t.Context(), args, &out)
	return out.String(), err
}

func TestPostgresCatalogsMatchThePinnedBuild(t *testing.T) {
	native := os.Getenv("OCTOGEE_TEST_NATIVE_AGENT_DDL")
	if native == "" || os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_NATIVE_AGENT_DDL or OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	const pinFile = "gateway/openclaw-tarball/current.json"
	var pin struct {
		SourceSHA string `json:"sourceSha"`
	}
	if err := json.Unmarshal(read(t, filepath.Join(repository, pinFile)), &pin); err != nil {
		t.Fatal(err)
	}
	source := "-source-sha=" + pin.SourceSHA
	if _, err := qualifies(t, "-root="+repository, "-ddl="+native, source); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	for _, path := range []string{pinFile, "fleet-controller/go/catalogs/agent-store-routines.json", "fleet-controller/go/catalogs/builder-state-routines.json"} {
		write(t, filepath.Join(root, path), read(t, filepath.Join(repository, path)))
	}
	build := func(agent, state string) string {
		var ddl migration.NativeDDL
		if err := json.Unmarshal(read(t, native), &ddl); err != nil {
			t.Fatal(err)
		}
		ddl.Agents[0] += ";" + agent
		ddl.State += ";" + state
		raw, err := json.Marshal(ddl)
		if err != nil {
			t.Fatal(err)
		}
		return "-ddl=" + write(t, filepath.Join(t.TempDir(), "native-ddl.json"), raw)
	}
	const function = "() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END'"
	for name, test := range map[string]struct{ agent, state, refusal string }{
		"changed routine":      {"CREATE OR REPLACE FUNCTION openclaw_session_entry_snapshots_trigger" + function, "", "agent-store-routines.json routine openclaw_session_entry_snapshots_trigger"},
		"new routine":          {"CREATE FUNCTION planted" + function, "", "agent-store-routines.json routine planted"},
		"changed trigger":      {"DROP TRIGGER session_entry_snapshots_after_insert ON session_entry_snapshots; CREATE TRIGGER session_entry_snapshots_after_insert BEFORE INSERT ON session_entry_snapshots FOR EACH ROW EXECUTE FUNCTION openclaw_session_entry_snapshots_trigger()", "", "agent-store-routines.json trigger session_entry_snapshots_after_insert"},
		"changed default":      {"ALTER TABLE session_nodes ALTER snapshot_revision SET DEFAULT 1", "", "agent-store-routines.json expression default:session_nodes:snapshot_revision"},
		"new state expression": {"", "CREATE TABLE planted (id int DEFAULT 1)", "builder-state-routines.json expression default:planted:id"},
		"state routine":        {"", "CREATE FUNCTION planted" + function, "the native state schema does not make a catalog"},
	} {
		if _, err := qualifies(t, "-root="+root, build(test.agent, test.state), source); err == nil || !strings.Contains(err.Error(), test.refusal) {
			t.Errorf("%s: got %v, want %q", name, err, test.refusal)
		}
	}
	if _, err := qualifies(t, "-root="+root, "-ddl="+native, "-source-sha="+strings.Repeat("b", 40)); err == nil || !strings.Contains(err.Error(), "current.json pins "+pin.SourceSHA) {
		t.Errorf("DDL of another build: %v", err)
	}

	next := strings.Repeat("c", 40)
	write(t, filepath.Join(root, pinFile), []byte(`{"sourceSha":"`+next+`"}`))
	if _, err := qualifies(t, "-root="+root, "-ddl="+native, "-source-sha="+next); err == nil || !strings.Contains(err.Error(), "agent-store-routines.json sourceSha "+pin.SourceSHA) || !strings.Contains(err.Error(), "builder-state-routines.json sourceSha "+pin.SourceSHA) {
		t.Errorf("catalogs of the previous pin: %v", err)
	}
	changed := build("CREATE FUNCTION planted"+function, "CREATE TABLE planted (id int DEFAULT 1)")
	if _, err := qualifies(t, "-root="+root, "-write", changed, "-source-sha="+next); err != nil {
		t.Fatal(err)
	}
	if _, err := qualifies(t, "-root="+root, changed, "-source-sha="+next); err != nil {
		t.Errorf("the replaced catalogs: %v", err)
	}
	if catalog, err := migration.LoadCatalog(filepath.Join(root, "fleet-controller/go/catalogs/agent-store-routines.json")); err != nil || catalog.SourceSHA != next {
		t.Errorf("the controller loads %s: %v", catalog.SourceSHA, err)
	}
}

func TestEmitsTheSchemasOfTheCleanPinnedCheckoutOnly(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires node")
	}
	root, checkout := t.TempDir(), t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", checkout, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	for path, content := range map[string]string{
		"package.json":    `{"type":"module"}`,
		"scripts/tsx.mjs": "",
		"src/infra/database-engine/postgres-schema.ts": "export const postgresSchemaMetadataSql = \"metadata\";\n" +
			"export const postgresSchemaSql = (definition: any, schema: string, tables: any[] = []) => `${schema} ${definition.version} ${tables.map(({ table }) => table)}`;",
		"src/state/openclaw-state-db-engine.ts":                     `export const stateEngineSchema = { version: "state", postgresFragments: [{ tables: ["eager"] }, { tables: ["first use"] }] };`,
		"src/state/openclaw-agent-db-engine.ts":                     `export const agentEngineSchema = { version: 3, postgresMigrations: [{ version: 2, fromSchema: {}, schema: {} }] };`,
		"packages/memory-host-sdk/src/host/memory-search-schema.ts": `export const memoryTextSearchSchema = () => 1, memoryVectorSearchSchema = () => 1, memoryStandingIntentSearchSchema = 1;`,
	} {
		write(t, filepath.Join(checkout, path), []byte(content))
	}
	git("init", "-q")
	git("add", "-A")
	git("commit", "-qm", "native")
	pin := func(sha string) {
		write(t, filepath.Join(root, "gateway/openclaw-tarball/current.json"), []byte(`{"sourceSha":"`+sha+`"}`))
	}

	pin(git("rev-parse", "HEAD"))
	const want = `{"metadata":"metadata","state":"__SCHEMA__ state eager,first use","agents":["__SCHEMA__ 3 ","__SCHEMA__ 2 "]}`
	if ddl, err := qualifies(t, "-root="+root, "emit-ddl", checkout); err != nil || ddl != want {
		t.Errorf("got %s, %v, want %s", ddl, err, want)
	}
	write(t, filepath.Join(checkout, "untracked"), nil)
	if ddl, err := qualifies(t, "-root="+root, "emit-ddl", checkout); err == nil || !strings.Contains(err.Error(), "must be clean") {
		t.Errorf("a changed checkout emitted %s, %v", ddl, err)
	}
	if err := os.Remove(filepath.Join(checkout, "untracked")); err != nil {
		t.Fatal(err)
	}
	pin(strings.Repeat("b", 40))
	if ddl, err := qualifies(t, "-root="+root, "emit-ddl", checkout); err == nil || !strings.Contains(err.Error(), "must be clean") {
		t.Errorf("another commit emitted %s, %v", ddl, err)
	}
}
