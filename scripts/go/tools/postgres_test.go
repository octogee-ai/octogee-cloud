package tools

import (
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const onlyFakes = `import childProcess from "node:child_process";
import { syncBuiltinESMExports } from "node:module";
import { basename } from "node:path";
const run = childProcess.execFileSync;
childProcess.execFileSync = (command, args, options) => run(command === process.execPath ? "node" : basename(command), args, {
  ...options, env: { ...(options.env ?? process.env), PATH: process.env.PATH, COMMAND: command },
});
syncBuiltinESMExports();
process.getuid = () => Number(process.env.USER_ID);`

type database struct {
	args                   []string
	user                   string
	role, scheduler, cache string
	fails                  string
}

type databaseRun struct {
	scripttest.Result
	directory string
	configs   []string
}

func (r databaseRun) index(t *testing.T, fragments ...string) int {
	t.Helper()
	calls := r.Matching(fragments...)
	if len(calls) == 0 {
		t.Fatalf("nothing ran %q", fragments)
	}
	return slices.IndexFunc(r.Calls, func(call scripttest.Call) bool { return call.String() == calls[0].String() })
}

func checkDatabase(t *testing.T, change func(*database)) databaseRun {
	t.Helper()
	setup := database{user: "501", role: "t", scheduler: "`Cron migration already ${row.status}`"}
	change(&setup)
	temporary, err := os.MkdirTemp("", "pg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(temporary) })
	run := databaseRun{}
	config := func(call scripttest.Call) string {
		return filepath.Join(call.Args[slices.Index(call.Args, "-D")+1], "postgresql.conf")
	}
	var handle func(scripttest.Call) scripttest.Reply
	handle = func(call scripttest.Call) scripttest.Reply {
		line := call.String()
		if setup.fails != "" && strings.Contains(line, setup.fails) {
			return scripttest.Fail("stopped")
		}
		switch call.Tool {
		case "runuser":
			if call.Getenv("COMMAND") != "/usr/sbin/runuser" {
				return scripttest.Fail("runuser is not on PATH")
			}
			inner := call
			inner.Tool, inner.Args = filepath.Base(call.Args[3]), call.Args[4:]
			return handle(inner)
		case "postgres":
			return scripttest.Out("postgres (PostgreSQL) 16.15\n")
		case "initdb":
			nodetest.Write(t, config(call), "", 0o600)
			run.directory = filepath.Dir(filepath.Dir(config(call)))
		case "pg_ctl":
			if !call.Has("stop") {
				run.configs = append(run.configs, nodetest.Read(t, config(call)))
			}
		case "psql":
			if call.Has("-At") {
				return scripttest.Out(setup.role + "\n")
			}
		case "git":
			if call.Args[0] == "init" {
				_ = os.MkdirAll(call.Args[len(call.Args)-1], 0o700)
			}
		case "corepack":
			writeCheckout(t, call.Dir, setup.scheduler)
		}
		return scripttest.Reply{}
	}
	tools := map[string]func(scripttest.Call) scripttest.Reply{}
	for _, tool := range []string{"runuser", "chown", "postgres", "initdb", "pg_ctl", "createdb", "psql", "git", "corepack", "npm", "go", "node"} {
		tools[tool] = handle
	}
	run.Result = nodetest.Tool(t, "scripts/ci/core-postgres.mjs", scripttest.Script{Args: setup.args, Tools: tools, Env: map[string]string{
		"NODE_OPTIONS": nodetest.Preload(t, onlyFakes), "USER_ID": setup.user, "TMPDIR": temporary, "OCTOGEE_CI_NATIVE_CACHE_DIR": setup.cache,
		"OCTOGEE_TEST_POSTGRES_DSN": "postgresql://ambient-must-not-be-used/example",
	}})
	if left, _ := filepath.Glob(filepath.Join(temporary, "oc-pg-*")); run.directory == "" || len(left) > 0 {
		t.Errorf("the private cluster was left behind: %q", left)
	}
	if last := run.Calls[len(run.Calls)-1]; !last.Has("stop") {
		t.Errorf("the last command was %s, not stopping the private server", last)
	}
	return run
}

func writeCheckout(t *testing.T, root, scheduler string) {
	t.Helper()
	for path, content := range map[string]string{
		"package.json": "{}", "node_modules/.modules.yaml": "",
		"src/cron/migration-scope.ts":        `throw new Error("Cron migration requires an exact nonempty agentIds scope");`,
		"src/cron/store/migration.kernel.ts": "throw new Error(" + scheduler + `); const next = phase === "retire" ? "retired" : "aborted";`,
	} {
		nodetest.Write(t, filepath.Join(root, path), content, 0o600)
	}
}

func TestRunsEveryDatabaseSuiteOnAPrivateServer(t *testing.T) {
	run := checkDatabase(t, func(*database) {})
	run.Succeeded(t)
	run.Ordered(t, "git init", "corepack pnpm", "emit-ddl", "npm test --", "go test -race", "octogee_ci_pin_roll", "^TestNativeState")
	var specs, ran []string
	err := filepath.WalkDir(scripttest.Path("core/src"), func(path string, _ fs.DirEntry, err error) error {
		if strings.HasSuffix(path, ".integration.spec.ts") {
			specs = append(specs, strings.TrimPrefix(path, scripttest.Path("core")+"/"))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range run.Matching("npm test --") {
		ran = append(ran, call.Args[2:len(call.Args)-1]...)
	}
	slices.Sort(specs)
	slices.Sort(ran)
	if !slices.Equal(specs, ran) {
		t.Errorf("ran %q, want %q", ran, specs)
	}
	modules := map[string]bool{}
	for _, call := range append(run.Matching("go test -race"), run.Matching("npm test --")...) {
		if module, found := strings.CutPrefix(call.Dir, scripttest.Path()+"/"); found && call.Tool == "go" {
			modules[module] = true
		}
		dsn, err := url.Parse(call.Getenv("OCTOGEE_TEST_POSTGRES_DSN"))
		if err != nil || dsn.User.Username() != "octogee_ci_admin" || dsn.Query().Get("host") != filepath.Join(run.directory, "socket") {
			t.Errorf("%s uses the database %s", call, dsn)
		}
		if call.Tool == "go" && !call.Has("-count=1") {
			t.Errorf("%s may report a cached result", call)
		}
	}
	for _, module := range []string{"core/go", "fleet-controller/go", "platform-api/go", "gateway-supervisor/go", "llm-broker/go"} {
		if !modules[module] {
			t.Errorf("the suites of %s did not run", module)
		}
	}
	for _, call := range run.Matching("go test", "^TestNativeState") {
		dsn, err := url.Parse(call.Getenv("OCTOGEE_TEST_POSTGRES_DSN"))
		if err != nil || dsn.User.Username() != "octogee_ci_gateway" || dsn.Path != "/octogee_ci_pin_roll" || call.Getenv("OCTOGEE_TEST_OPENCLAW_CHECKOUT") != filepath.Join(run.directory, "native") || !call.Has("-count=1") {
			t.Errorf("%s uses the database %s and the OpenClaw source %q", call, dsn, call.Getenv("OCTOGEE_TEST_OPENCLAW_CHECKOUT"))
		}
	}
	fleet := run.Matching("go test", "./internal/controller", "./cmd/qualify-store-catalog")
	if len(fleet) != 1 || fleet[0].Getenv("OCTOGEE_TEST_RESET_HOST") != filepath.Join(run.directory, "socket") || len(run.Matching("createdb", "octogee_ci_reset")) != 1 {
		t.Errorf("the reset script has no database of its own: %v", fleet)
	}
	if roles := run.Matching("CREATE ROLE octogee_ci_admin"); len(roles) != 1 || !strings.Contains(roles[0].String(), "NOSUPERUSER NOCREATEDB CREATEROLE") {
		t.Errorf("the suites run as %v", roles)
	}
	if len(run.configs) != 1 || !strings.Contains(run.configs[0], "max_locks_per_transaction = 64\n") || !strings.Contains(run.configs[0], "listen_addresses = ''") {
		t.Errorf("the server was configured with %q", run.configs)
	}
}

func TestSplitsTheDatabaseSuitesAcrossJobs(t *testing.T) {
	others := []string{"core/go", "gateway-supervisor/go", "llm-broker/go", "platform-api/go"}
	for only, want := range map[string][]string{"ts": {"core"}, "go": append([]string{"fleet-controller/go"}, others...), "go-fleet": {"fleet-controller/go"}, "go-other": others} {
		run := checkDatabase(t, func(d *database) { d.args = []string{"--only=" + only} })
		run.Succeeded(t)
		var got []string
		for _, call := range append(run.Matching("npm test --"), run.Matching("go test -race")...) {
			got = append(got, strings.TrimPrefix(call.Dir, scripttest.Path()+"/"))
		}
		slices.Sort(got)
		slices.Sort(want)
		if rolls := len(run.Matching("go test", "^TestNativeState")); (rolls == 1) != slices.Contains(want, "fleet-controller/go") {
			t.Errorf("--only=%s ran the state roll %d times", only, rolls)
		}
		if !slices.Equal(got, want) {
			t.Errorf("--only=%s ran the suites of %q, want %q", only, got, want)
		}
	}
	nodetest.Tool(t, "scripts/ci/core-postgres.mjs", scripttest.Script{Args: []string{"--only=none"}}).Refused(t, "Unsupported core-postgres mode: none")
}

func TestReportsEveryDatabaseFailureAndStillStopsTheServer(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*database)
		reason string
		suites bool
	}{
		"superuser":         {func(d *database) { d.role = "f" }, "non-superuser", false},
		"unprepared source": {func(d *database) { d.fails = "corepack" }, "corepack", false},
		"no native schemas": {func(d *database) { d.fails = "emit-ddl" }, "emit-ddl", false},
		"suite failure":     {func(d *database) { d.fails = "./internal/adminapi" }, "Go fleet PostgreSQL integration failed", true},
		"scheduler wording": {func(d *database) { d.scheduler = "`Cron migration is ${row.status}`" }, "no longer produces", true},
		"pin roll failure":  {func(d *database) { d.fails = "^TestNativeState" }, "PostgreSQL state pin-roll failed", true},
	} {
		t.Run(name, func(t *testing.T) {
			run := checkDatabase(t, test.change)
			run.Refused(t, test.reason)
			want := [2]int{}
			if test.suites {
				want = [2]int{1, 5}
			}
			if got := [2]int{len(run.Matching("npm test --")), len(run.Matching("go test -race"))}; got != want {
				t.Errorf("ran %v TypeScript and Go suites, want %v", got, want)
			}
			if test.suites {
				run.Ordered(t, "^TestNativeState", "DROP DATABASE IF EXISTS octogee_ci_pin_roll", "DROP ROLE IF EXISTS octogee_ci_gateway")
			}
		})
	}
}

func TestStartsTheServerAsPostgresWhenRunByRoot(t *testing.T) {
	run := checkDatabase(t, func(d *database) { d.user = "0" })
	run.Succeeded(t)
	if servers := run.Matching("runuser -u postgres -- /usr/lib/postgresql/16/bin/"); len(servers) != 3 {
		t.Errorf("the server commands ran as %v", servers)
	}
	run.Ordered(t, "chown -R postgres:postgres", "runuser -u postgres")
}

func TestKeepsOnlyACompletePinnedCheckoutInTheCache(t *testing.T) {
	pin := nodetest.Decode[struct{ SourceSha string }](t, nodetest.Read(t, scripttest.Path("gateway/openclaw-tarball/current.json")))
	cache := t.TempDir()
	cached := func(d *database) { d.cache, d.args = cache, []string{"--only=go-fleet"} }
	entries := func() []string {
		found, err := os.ReadDir(cache)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, entry := range found {
			names = append(names, entry.Name())
		}
		return names
	}
	checkDatabase(t, func(d *database) { cached(d); d.fails = "corepack" }).Refused(t)
	if left := entries(); len(left) > 0 {
		t.Errorf("a failed preparation left %q", left)
	}
	nodetest.Write(t, filepath.Join(cache, pin.SourceSha, "package.json"), "{}", 0o600)
	if prepared := checkDatabase(t, cached).Succeeded(t); len(prepared.Matching("corepack")) != 1 {
		t.Error("an incomplete checkout was used")
	}
	if got := entries(); !slices.Equal(got, []string{pin.SourceSha}) {
		t.Errorf("the cache holds %q", got)
	}
	reused := checkDatabase(t, cached)
	reused.Succeeded(t).Never(t, "corepack")
	if len(reused.Matching("emit-ddl "+filepath.Join(cache, pin.SourceSha))) != 1 {
		t.Error("the cached checkout was not used")
	}
}
