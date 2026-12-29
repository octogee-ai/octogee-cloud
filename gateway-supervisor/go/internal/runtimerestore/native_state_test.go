package runtimerestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

// These tests run a real OpenClaw against disposable PostgreSQL. CI supplies the pinned source checkout.
// gateway/openclaw-tarball/qualify.mjs postgres supplies the installed builds.
const isolatedTemplate = "../../../../gateway/openclaw.isolated.template.json"

type nativeDatabase struct {
	*pgx.Conn
	dsn, prefix string
}

func nativeTest(t *testing.T, variables ...string) ([]string, nativeDatabase) {
	t.Helper()
	var values []string
	for _, name := range variables {
		value := os.Getenv(name)
		if value == "" {
			t.Skipf("set %s to run against a real OpenClaw", name)
		}
		values = append(values, value)
	}
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Fatal("OCTOGEE_TEST_POSTGRES_DSN must name a disposable PostgreSQL")
	}
	db, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal("test database unavailable")
	}
	database := nativeDatabase{Conn: db, dsn: dsn, prefix: fmt.Sprintf("native_%d", db.PgConn().PID())}
	t.Cleanup(func() {
		ctx := context.Background()
		defer db.Close(ctx)
		for _, schema := range database.schemas(ctx, t, "") {
			if _, err := db.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
				t.Errorf("drop %s: %v", schema, err)
			}
		}
	})
	return values, database
}

func (d nativeDatabase) schemas(ctx context.Context, t *testing.T, kind string) []string {
	t.Helper()
	rows, err := d.Query(ctx, "SELECT nspname FROM pg_namespace WHERE starts_with(nspname, $1)", d.prefix+"_"+kind)
	if err != nil {
		t.Fatal(err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return names
}

type stateStore struct {
	deferred, setup []string
	version         int
	seal            string
}

func (d nativeDatabase) state(t *testing.T) stateStore {
	t.Helper()
	schemas := d.schemas(t.Context(), t, "state_")
	if len(schemas) != 1 {
		t.Fatalf("OpenClaw keeps its state in %q, want one schema", schemas)
	}
	schema := pgx.Identifier{schemas[0]}.Sanitize()
	texts := func(query string, args ...any) []string {
		t.Helper()
		rows, err := d.Query(t.Context(), query, args...)
		if err != nil {
			t.Fatal(err)
		}
		found, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	store := stateStore{
		deferred: texts(`SELECT concat_ws(' ', data_type, is_nullable, coalesce(column_default, 'none')) FROM information_schema.columns
			WHERE table_schema = $1 AND table_name = 'workspace_setup_state' AND column_name = 'bootstrap_deferred'`, schemas[0]),
		setup: texts("SELECT jsonb_build_array(workspace_key, workspace_path, version, bootstrap_seeded_at, setup_completed_at)::text FROM " + schema + ".workspace_setup_state ORDER BY workspace_key"),
	}
	if err := d.QueryRow(t.Context(), "SELECT version::integer, ddl_hash FROM "+schema+".openclaw_schema_meta").Scan(&store.version, &store.seal); err != nil {
		t.Fatal(err)
	}
	return store
}

// rolls checks an older store, the same store after the new build opened it, and after a second start.
func (d nativeDatabase) rolls(t *testing.T, seed, open func()) {
	t.Helper()
	var privileged bool
	if err := d.QueryRow(t.Context(), "SELECT rolsuper OR rolcreaterole OR rolcreatedb OR rolbypassrls FROM pg_roles WHERE rolname = current_user").Scan(&privileged); err != nil || privileged {
		t.Fatalf("the database role is stronger than a gateway's: %v %v", privileged, err)
	}
	seed()
	before := d.state(t)
	if len(before.setup) == 0 {
		t.Fatal("the older store has no workspace setup to keep")
	}
	open()
	after := d.state(t)
	if !slices.Equal(after.setup, before.setup) {
		t.Errorf("workspace setup changed from %v to %v", before.setup, after.setup)
	}
	if !slices.Equal(after.deferred, []string{"bigint YES none"}) {
		t.Errorf("bootstrap_deferred is %q, want a nullable bigint without a default", after.deferred)
	}
	if after.version < before.version {
		t.Errorf("the schema version went from %d back to %d", before.version, after.version)
	}
	changed := after.version != before.version || len(before.deferred) == 0
	if resealed := after.seal != before.seal; resealed != changed {
		t.Errorf("the schema changed: %v, but its seal changed: %v", changed, resealed)
	}
	open()
	if again := d.state(t); again.version != after.version || again.seal != after.seal || !slices.Equal(again.setup, after.setup) || !slices.Equal(again.deferred, after.deferred) {
		t.Errorf("a second start changed the store from %+v to %+v", after, again)
	}
}

func runNative(t *testing.T, command *exec.Cmd) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	bounded := exec.CommandContext(ctx, command.Path, command.Args[1:]...)
	bounded.Dir, bounded.Env = command.Dir, command.Env
	out, err := bounded.CombinedOutput()
	if err != nil || strings.Contains(string(out), "schema drift") {
		t.Fatalf("%s: %v\n%s", strings.Join(command.Args[:min(4, len(command.Args))], " "), err, out)
	}
	return string(out)
}

const openStateStore = `
import path from "node:path";
import { openNodeSqliteDatabase } from "./src/infra/node-sqlite.ts";
import { publishSqliteDatabaseSchemaChange } from "./src/infra/sqlite-database-admission.ts";
import { admitSqliteSchema } from "./src/infra/sqlite-schema-facts.ts";
import { withEngineStoreAdmission } from "./src/infra/database-engine/admission-scope.ts";
import { openEngineStore, readEngineAnchor } from "./src/infra/database-engine/open.ts";
import { stateEngineSchema } from "./src/state/openclaw-state-db-engine.ts";
import { withLegacyWorkspaceBootstrapDeferred } from "./src/state/openclaw-state-db-schema-v40-lazy-additions.ts";

const [step, anchorDir, connection, schemaPrefix] = process.argv.slice(1);
const anchor = openNodeSqliteDatabase(path.join(anchorDir, "anchor.sqlite"));
const open = (schema) => openEngineStore({
  anchor,
  schema,
  input: { connection, schemaPrefix },
  openSqlite() { throw new Error("OpenClaw fell back to SQLite"); },
  prepareAnchor() {},
  inspectSqlite() {
    admitSqliteSchema(anchor);
    return { hasExistingData: false, hasEngineAnchor: Boolean(readEngineAnchor(anchor)) };
  },
});
function seed() {
  const migration = stateEngineSchema.postgresMigrations?.find((item) => item.version === 40);
  if (!migration) throw new Error("OpenClaw no longer migrates state schema 39");
  const { postgresWithoutOptionalColumn, ...fromSchema } = migration.fromSchema;
  const db = open({
    ...stateEngineSchema,
    ...fromSchema,
    sqlite: "",
    postgres: postgresWithoutOptionalColumn?.sql ?? withLegacyWorkspaceBootstrapDeferred(fromSchema.postgres),
    version: 39,
    postgresMigrations: [],
  });
  try {
    db.runTransaction(() => db.exec(` + "`" + `
      INSERT INTO schema_meta (meta_key, role, schema_version, created_at, updated_at) VALUES ('primary', 'global', 39, 1, 1);
      INSERT INTO workspace_setup_state (workspace_key, workspace_path, version, bootstrap_seeded_at, setup_completed_at)
      VALUES ('agent:retained:main', '/tmp/workspace-retained', 1, 1700000000000, 1700000000500);` + "`" + `));
  } finally {
    db.close();
  }
}
function admit() {
  publishSqliteDatabaseSchemaChange(anchor);
  const db = open(stateEngineSchema);
  try {
    db.prepare("SELECT workspace_key, bootstrap_deferred FROM workspace_setup_state").all();
  } finally {
    db.close();
  }
}
try {
  withEngineStoreAdmission(step === "seed" ? seed : admit);
} finally {
  anchor.close();
}
`

func TestNativeStateOpensAnOlderStore(t *testing.T) {
	paths, db := nativeTest(t, "OCTOGEE_TEST_OPENCLAW_CHECKOUT")
	anchors := t.TempDir()
	step := func(name string) func() {
		return func() {
			t.Helper()
			command := exec.Command("node", "--import", "./scripts/tsx.mjs", "--input-type=module", "-e", openStateStore, name, anchors, db.dsn, db.prefix)
			command.Dir = paths[0]
			runNative(t, command)
		}
	}
	db.rolls(t, func() {
		step("seed")()
		if store := db.state(t); store.version != 39 || len(store.deferred) != 0 {
			t.Fatalf("the older store is already new: %+v", store)
		}
	}, step("admit"))
}

// nativeHome is one gateway home that several OpenClaw builds open in turn.
type nativeHome struct {
	t         *testing.T
	directory string
	binary    string
	env       []string
}

func newNativeHome(t *testing.T, db nativeDatabase, binary string, configure func(template map[string]any) map[string]any) *nativeHome {
	t.Helper()
	text, err := os.ReadFile(isolatedTemplate)
	if err != nil {
		t.Fatal(err)
	}
	var template map[string]any
	if err := json.Unmarshal(text, &template); err != nil {
		t.Fatal(err)
	}
	template["database"].(map[string]any)["postgres"].(map[string]any)["schemaPrefix"] = db.prefix
	home := &nativeHome{t: t, directory: t.TempDir(), binary: binary}
	config := filepath.Join(home.directory, "openclaw.json")
	home.write(config, configure(template))
	home.env = append(os.Environ(), "HOME="+home.directory, "OPENCLAW_HOME="+home.directory, "OPENCLAW_STATE_DIR="+home.directory,
		"OPENCLAW_CONFIG_PATH="+config, "OPENCLAW_AGENT_STORE_DSN="+db.dsn, "OPENCLAW_OFFLINE=1", "OPENCLAW_NO_RESPAWN=1")
	return home
}

func (h *nativeHome) write(path string, value any) {
	h.t.Helper()
	text, err := json.Marshal(value)
	if err == nil {
		err = os.WriteFile(path, text, 0o600)
	}
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *nativeHome) openclaw(args ...string) string {
	h.t.Helper()
	command := exec.Command(h.binary, args...)
	command.Env = h.env
	return runNative(h.t, command)
}

func (h *nativeHome) call(method string, params map[string]string) {
	h.t.Helper()
	text, err := json.Marshal(params)
	if err != nil {
		h.t.Fatal(err)
	}
	h.openclaw("gateway", "call", method, "--timeout", "120000", "--params", string(text))
}

func TestNativeStateRollsForwardFromTheOldestBuild(t *testing.T) {
	builds, db := nativeTest(t, "OCTOGEE_TEST_OPENCLAW_PREVIOUS_BIN", "OCTOGEE_TEST_OPENCLAW_BIN")
	home := newNativeHome(t, db, builds[0], func(template map[string]any) map[string]any {
		return map[string]any{"database": template["database"]}
	})
	addAgent := func(id string) {
		t.Helper()
		patch := filepath.Join(home.directory, id+".patch.json")
		home.write(patch, map[string]any{"agents": map[string]any{"entries": map[string]any{id: map[string]any{"name": id, "workspace": filepath.Join(home.directory, "workspace-"+id)}}}})
		home.openclaw("config", "patch", "--file", patch, "--replace-path", "agents.entries."+id)
	}
	previous := home.openclaw("--version")
	starts := 0
	db.rolls(t, func() {
		home.openclaw("setup", "--baseline")
		addAgent("retained")
	}, func() {
		home.binary = builds[1]
		if current := home.openclaw("--version"); current == previous {
			t.Fatalf("both builds are %s", current)
		}
		starts++
		addAgent(fmt.Sprintf("start-%d", starts))
	})
}

type nativeGateway struct {
	*nativeHome
	origin, token string
	log           *bytes.Buffer
}

// serve runs work against a started gateway and stops the gateway before it returns.
func (g nativeGateway) serve(work func()) {
	g.t.Helper()
	command := exec.Command(g.binary, "gateway", "run")
	command.Env = g.env
	g.log.Reset()
	command.Stderr = g.log
	if err := command.Start(); err != nil {
		g.t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = command.Wait(); close(exited) }()
	defer func() {
		_ = command.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
			_ = command.Process.Kill()
			<-exited
		}
	}()
	client := http.Client{Timeout: 10 * time.Second}
	for deadline := time.Now().Add(8 * time.Minute); ; time.Sleep(500 * time.Millisecond) {
		if response, err := client.Get(g.origin + "/readyz"); err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				break
			}
		}
		stopped := false
		select {
		case <-exited:
			stopped = true
		default:
		}
		if stopped || time.Now().After(deadline) {
			_ = command.Process.Kill()
			<-exited
			g.t.Fatalf("the gateway did not become ready:\n%s", g.log.String()[max(0, g.log.Len()-4000):])
		}
	}
	work()
}

type toolDetails struct {
	Status   string
	Messages json.RawMessage
	Results  []struct{ Snippet string }
}

// invoke repeats a failed call for two minutes: OpenClaw refuses to read a session while it rebuilds the history a transfer brought.
func (g nativeGateway) invoke(agent, tool string, args map[string]string) toolDetails {
	g.t.Helper()
	body, err := json.Marshal(map[string]any{"tool": tool, "sessionKey": "agent:" + agent + ":main", "args": args})
	if err != nil {
		g.t.Fatal(err)
	}
	client := http.Client{Timeout: time.Minute}
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
		request, err := http.NewRequestWithContext(g.t.Context(), http.MethodPost, g.origin+"/tools/invoke", bytes.NewReader(body))
		if err != nil {
			g.t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+g.token)
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			g.t.Fatal(err)
		}
		text, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if response.StatusCode == http.StatusInternalServerError && time.Now().Before(deadline) {
			continue
		}
		var reply struct {
			Result struct{ Details toolDetails }
		}
		if err = errors.Join(err, json.Unmarshal(text, &reply)); err != nil || response.StatusCode != http.StatusOK {
			g.t.Fatalf("%s for %s: %s %v\n%s\n%s", tool, agent, response.Status, err, text, g.log.String()[max(0, g.log.Len()-4000):])
		}
		return reply.Result.Details
	}
}

func TestNativeMemoryStaysWithItsAgentThroughRebuilds(t *testing.T) {
	builds, db := nativeTest(t, "OCTOGEE_TEST_OPENCLAW_BIN")
	agents := []string{"octogee-fixture-coach", "octogee-fixture-proj-cart-coach", "octogee-fixture-proj-billing-coach"}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	token := newUUIDv4()
	first := builds[0]
	if previous := os.Getenv("OCTOGEE_TEST_OPENCLAW_PREVIOUS_BIN"); previous != "" {
		first = previous
	}
	workspaces := t.TempDir()
	home := newNativeHome(t, db, first, func(template map[string]any) map[string]any {
		entries := map[string]any{}
		for _, agent := range agents {
			entries[agent] = map[string]any{"workspace": filepath.Join(workspaces, agent)}
		}
		tools := template["tools"].(map[string]any)
		allowed := slices.DeleteFunc(slices.Clone(tools["alsoAllow"].([]any)), func(tool any) bool { return !strings.HasPrefix(tool.(string), "memory_") })
		search := maps.Clone(template["memory"].(map[string]any)["search"].(map[string]any))
		search["provider"] = "none"
		return map[string]any{
			"database": template["database"], "session": template["session"],
			"agents":  map[string]any{"ownership": "explicit", "defaults": map[string]any{"systemAgent": map[string]any{"agentId": agents[0]}}, "entries": entries},
			"tools":   map[string]any{"profile": tools["profile"], "sessions": tools["sessions"], "alsoAllow": allowed},
			"memory":  map[string]any{"search": search},
			"gateway": map[string]any{"mode": "local", "bind": "loopback", "port": port, "auth": map[string]any{"mode": "token", "token": token}},
			"plugins": map[string]any{"allow": []string{"memory-core"}, "entries": map[string]any{"memory-core": map[string]any{"config": map[string]any{"dreaming": map[string]any{"enabled": false}}}}},
		}
	})
	home.env = append(home.env, "OPENCLAW_GATEWAY_TOKEN="+token)
	gateway := nativeGateway{home, fmt.Sprintf("http://127.0.0.1:%d", port), token, &bytes.Buffer{}}
	ops := NodeAnchorOps{LookupEnv: func(name string) string {
		if name == "OPENCLAW_AGENT_STORE_DSN" {
			return db.dsn
		}
		return os.Getenv(name)
	}}
	anchors := func() []fleetbroker.AgentAnchor {
		t.Helper()
		var found []fleetbroker.AgentAnchor
		for _, agent := range agents {
			anchor, err := ops.ReadPostgresAgentAnchor(t.Context(), filepath.Join(home.directory, "agents", agent, "agent", "openclaw-agent.sqlite"))
			if err != nil || anchor == nil {
				t.Fatalf("%s has no store: %v", agent, err)
			}
			found = append(found, fleetbroker.AgentAnchor{AgentID: agent, StoreID: anchor.StoreID, Schema: anchor.Schema})
		}
		return found
	}
	index := func() {
		t.Helper()
		for _, agent := range agents {
			home.openclaw("memory", "index", "--agent", agent, "--force")
		}
	}
	session := func(agent string) string { return "agent:" + agent + ":mattermost:channel:earlier" }

	for _, agent := range agents {
		if err := os.MkdirAll(filepath.Join(workspaces, agent), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workspaces, agent, "MEMORY.md"), []byte("Builddecision owned by "+agent+"."), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gateway.serve(func() {
		for _, agent := range agents {
			home.call("sessions.create", map[string]string{"key": session(agent), "agentId": agent})
			home.call("chat.inject", map[string]string{"sessionKey": session(agent), "agentId": agent, "message": "Testreceipt owned by " + agent + "."})
		}
	})
	home.binary = builds[0]
	follower := agents[1]
	for rebuild := range 2 {
		sources := anchors()
		if err := os.Rename(filepath.Join(home.directory, "agents"), filepath.Join(home.directory, fmt.Sprintf("previous-%d", rebuild))); err != nil {
			t.Fatal(err)
		}
		index()
		targets := anchors()
		if err := ops.TransferTranscripts(t.Context(), sources[0], targets[1]); err == nil {
			t.Fatalf("%s received the history of %s", targets[1].AgentID, sources[0].AgentID)
		}
		for i := range agents {
			for attempt := range 2 {
				if err := ops.TransferTranscripts(t.Context(), sources[i], targets[i]); err != nil {
					t.Fatalf("%s, attempt %d: %v", agents[i], attempt, err)
				}
			}
		}
		if rebuild == 0 {
			gateway.serve(func() {
				if history := gateway.invoke(follower, "sessions_history", map[string]string{"sessionKey": session(follower)}); !strings.Contains(string(history.Messages), "Testreceipt owned by "+follower+".") {
					t.Errorf("%s lost its history: %s", follower, history.Messages)
				}
				home.call("chat.inject", map[string]string{"agentId": follower, "sessionKey": session(follower), "message": "Followupreceipt after the first rebuild."})
			})
		}
	}
	index()
	gateway.serve(func() {
		for _, agent := range agents {
			for corpus, query := range map[string]string{"memory": "Builddecision", "sessions": "Testreceipt"} {
				var snippets strings.Builder
				for _, hit := range gateway.invoke(agent, "memory_search", map[string]string{"corpus": corpus, "query": query}).Results {
					snippets.WriteString(hit.Snippet + "\n")
				}
				for _, owner := range agents {
					if recalled := strings.Contains(snippets.String(), "owned by "+owner+"."); recalled != (owner == agent) {
						t.Errorf("%s recalls the %s of %s: %v\n%s", agent, corpus, owner, recalled, snippets.String())
					}
				}
			}
			for _, owner := range agents {
				history := gateway.invoke(agent, "sessions_history", map[string]string{"sessionKey": session(owner)})
				if owner != agent {
					if history.Status != "forbidden" {
						t.Errorf("%s reads the session of %s: %s", agent, owner, history.Messages)
					}
					continue
				}
				followups := 0
				if agent == follower {
					followups = 1
				}
				if text := string(history.Messages); strings.Count(text, "owned by "+agent+".") != 1 || strings.Count(text, "Followupreceipt") != followups {
					t.Errorf("%s has a changed history: %s", agent, text)
				}
			}
		}
	})
}
