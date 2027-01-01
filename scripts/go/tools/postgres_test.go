package tools

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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
childProcess.spawn = (...started) => {
  childProcess.execFileSync(...started);
  return { on() {}, unref() {}, kill() {} };
};
syncBuiltinESMExports();
process.getuid = () => Number(process.env.USER_ID);`

type database struct {
	args                   []string
	user                   string
	role, scheduler, cache string
	fails, log             string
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
	run, temporary := runDatabaseScript(t, change)
	if left, _ := filepath.Glob(filepath.Join(temporary, "oc-pg-*")); run.directory == "" || len(left) > 0 {
		t.Errorf("the private cluster was left behind: %q", left)
	}
	if last := run.Calls[len(run.Calls)-1]; !last.Has("stop") {
		t.Errorf("the last command was %s, not stopping the private server", last)
	}
	return run
}

func runDatabaseScript(t *testing.T, change func(*database)) (databaseRun, string) {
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
	logged := func(text string) {
		path := filepath.Join(run.directory, "server.log")
		before, _ := os.ReadFile(path)
		nodetest.Write(t, path, string(before)+text, 0o600)
	}
	var handle func(scripttest.Call) scripttest.Reply
	handle = func(call scripttest.Call) scripttest.Reply {
		line := call.String()
		if strings.Contains(line, "go test") {
			logged(strings.ReplaceAll(setup.log, "SUITE", call.Dir))
		}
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
				logged("")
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
	for _, tool := range []string{"runuser", "chown", "postgres", "initdb", "pg_ctl", "createdb", "psql", "git", "corepack", "go", "node"} {
		tools[tool] = handle
	}
	run.Result = nodetest.Tool(t, "scripts/ci/core-postgres.mjs", scripttest.Script{Args: setup.args, Tools: tools, Env: map[string]string{
		"NODE_OPTIONS": nodetest.Preload(t, onlyFakes), "USER_ID": setup.user, "TMPDIR": temporary, "OCTOGEE_CI_NATIVE_CACHE_DIR": setup.cache,
		"OCTOGEE_TEST_POSTGRES_DSN": "postgresql://ambient-must-not-be-used/example",
	}})
	return run, temporary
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
	t.Parallel()
	run := checkDatabase(t, func(*database) {})
	run.Succeeded(t)
	run.Ordered(t, "git init", "corepack pnpm", "emit-ddl", "go test -race", "octogee_ci_pin_roll", "^TestNativeState")
	modules := map[string]bool{}
	for _, call := range run.Matching("go test -race") {
		if module, found := strings.CutPrefix(call.Dir, scripttest.Path()+"/"); found {
			modules[module] = true
		}
		dsn, err := url.Parse(call.Getenv("OCTOGEE_TEST_POSTGRES_DSN"))
		if err != nil || dsn.User.Username() != "octogee_ci_admin" || dsn.Query().Get("host") != filepath.Join(run.directory, "socket") {
			t.Errorf("%s uses the database %s", call, dsn)
		}
		if !call.Has("-count=1") {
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
	if len(run.configs) != 1 || !strings.Contains(run.configs[0], "max_locks_per_transaction = 64\n") || !strings.Contains(run.configs[0], "log_lock_waits = on\n") || !strings.Contains(run.configs[0], "listen_addresses = ''") {
		t.Errorf("the server was configured with %q", run.configs)
	}
}

func TestSplitsTheDatabaseSuitesAcrossJobs(t *testing.T) {
	t.Parallel()
	others := []string{"core/go", "gateway-supervisor/go", "llm-broker/go", "platform-api/go"}
	for only, want := range map[string]struct {
		suites    []string
		fleetPkgs []string
		pinRoll   bool
		resetDB   bool
	}{
		"go":                  {append([]string{"fleet-controller/go"}, others...), []string{"./internal/controller", "./internal/adminapi", "./internal/migration", "./cmd/qualify-store-catalog"}, true, true},
		"go-fleet":            {[]string{"fleet-controller/go"}, []string{"./internal/controller", "./internal/adminapi", "./internal/migration", "./cmd/qualify-store-catalog"}, true, true},
		"go-fleet-controller": {[]string{"fleet-controller/go"}, []string{"./internal/controller"}, false, true},
		"go-fleet-other":      {[]string{"fleet-controller/go"}, []string{"./internal/adminapi", "./internal/migration", "./cmd/qualify-store-catalog"}, true, false},
		"go-other":            {others, nil, false, false},
	} {
		t.Run(only, func(t *testing.T) {
			t.Parallel()
			run := checkDatabase(t, func(d *database) { d.args = []string{"--only=" + only} })
			run.Succeeded(t)
			var got []string
			calls := run.Matching("go test -race")
			fleetIdx := -1
			for i, call := range calls {
				suite := strings.TrimPrefix(call.Dir, scripttest.Path()+"/")
				got = append(got, suite)
				if suite == "fleet-controller/go" {
					fleetIdx = i
				}
			}
			slices.Sort(got)
			wantSuites := slices.Clone(want.suites)
			slices.Sort(wantSuites)
			if rolls := len(run.Matching("go test", "^TestNativeState")); (rolls == 1) != want.pinRoll {
				t.Errorf("--only=%s ran the state roll %d times, want pinRoll=%v", only, rolls, want.pinRoll)
			}
			if resets := len(run.Matching("createdb", "octogee_ci_reset")); (resets == 1) != want.resetDB {
				t.Errorf("--only=%s created octogee_ci_reset %d times, want resetDB=%v", only, resets, want.resetDB)
			}
			if !slices.Equal(got, wantSuites) {
				t.Errorf("--only=%s ran the suites of %q, want %q", only, got, wantSuites)
			}
			if want.fleetPkgs != nil {
				if fleetIdx < 0 {
					t.Fatalf("--only=%s did not invoke fleet-controller/go", only)
				}
				fleetCall := calls[fleetIdx]
				for _, pkg := range []string{"./internal/controller", "./internal/adminapi", "./internal/migration", "./cmd/qualify-store-catalog"} {
					if fleetCall.Has(pkg) != slices.Contains(want.fleetPkgs, pkg) {
						t.Errorf("--only=%s fleet call %s has %s=%v, want %v", only, fleetCall, pkg, fleetCall.Has(pkg), slices.Contains(want.fleetPkgs, pkg))
					}
				}
				if (fleetCall.Getenv("OCTOGEE_TEST_RESET_HOST") != "") != want.resetDB {
					t.Errorf("--only=%s set OCTOGEE_TEST_RESET_HOST=%q, want resetDB=%v", only, fleetCall.Getenv("OCTOGEE_TEST_RESET_HOST"), want.resetDB)
				}
			}
		})
	}
	nodetest.Tool(t, "scripts/ci/core-postgres.mjs", scripttest.Script{Args: []string{"--only=none"}}).Refused(t, "Unsupported core-postgres mode: none")
}

func TestReportsEveryDatabaseFailureAndStillStopsTheServer(t *testing.T) {
	t.Parallel()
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
			t.Parallel()
			run := checkDatabase(t, test.change)
			run.Refused(t, test.reason)
			want := 0
			if test.suites {
				want = 5
			}
			if got := len(run.Matching("go test -race")); got != want {
				t.Errorf("ran %d suites, want %d", got, want)
			}
			if test.suites {
				run.Ordered(t, "^TestNativeState", "DROP DATABASE IF EXISTS octogee_ci_pin_roll", "DROP ROLE IF EXISTS octogee_ci_gateway")
			}
		})
	}
}

func TestShowsLockWaitsOnlyForTheFailedSuite(t *testing.T) {
	t.Parallel()
	const at = "2026-01-02 03:04:05.678 UTC "
	log := at + "[6] STATEMENT:  SELECT unrelated\n\t\n" + at + "[7] LOG:  process 7 still waiting for ShareLock on transaction 9 after 1000.1 ms\n" +
		at + "[7] DETAIL:  Process holding the lock: 8. Wait queue: 7.\n" +
		at + "[7] STATEMENT:  UPDATE stores\n\t   SET directory='SUITE'\n" +
		at + "[9] LOG:  lock wait: process 7 has waited 5 s for process 8 (example, idle in transaction), whose last query is: ALTER ROLE a PASSWORD 'it''s-\r\n\tsecret'\n" +
		at + "[7] ERROR:  canceling statement due to lock timeout\n" +
		at + "[7] STATEMENT:  SELECT dblink('postgresql://a:secret@example/b')\n" +
		at + "[6] ERROR:  relation \"unrelated\" does not exist\n" + at + "[6] STATEMENT:  SELECT unrelated\n"
	locks := func(d *database) { d.args, d.log = []string{"--only=go-other"}, log }
	passed := checkDatabase(t, locks)
	if output := passed.Succeeded(t).Output(); output != "" {
		t.Errorf("a passing run printed %s", output)
	}
	failed := checkDatabase(t, func(d *database) { locks(d); d.fails = "./cmd/octogee-api" })
	failed.Refused(t, "Go platform API PostgreSQL integration failed. PostgreSQL lock waits:",
		"process 7 still waiting for ShareLock", "Process holding the lock: 8", "UPDATE stores SET directory='"+scripttest.Path("platform-api/go")+"'",
		"has waited 5 s for process 8 (example, idle in transaction), whose last query is: ALTER ROLE a PASSWORD [redacted]", "canceling statement due to lock timeout", "SELECT dblink('[redacted]")
	if output := failed.Output(); strings.Contains(output, "secret") || strings.Contains(output, "unrelated") || strings.Contains(output, scripttest.Path("core/go")) {
		t.Errorf("the failed run printed %s", output)
	}
	long := checkDatabase(t, func(d *database) {
		locks(d)
		d.fails, d.log = "./cmd/octogee-api", strings.Repeat(log, 100)
	})
	if lines := strings.Count(long.Stderr, at); lines != 200 {
		t.Errorf("printed %d lines", lines)
	}
}

func TestStartsTheServerAsPostgresWhenRunByRoot(t *testing.T) {
	t.Parallel()
	run := checkDatabase(t, func(d *database) { d.user = "0" })
	run.Succeeded(t)
	if servers := run.Matching("runuser -u postgres -- /usr/lib/postgresql/16/bin/"); len(servers) != 3 {
		t.Errorf("the server commands ran as %v", servers)
	}
	run.Ordered(t, "chown -R postgres:postgres", "runuser -u postgres")
}

func TestKeepsOnlyACompletePinnedCheckoutInTheCache(t *testing.T) {
	t.Parallel()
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

func TestPreparesThePinnedCheckoutWithoutADatabase(t *testing.T) {
	t.Parallel()
	pin := nodetest.Decode[struct{ SourceSha string }](t, nodetest.Read(t, scripttest.Path("gateway/openclaw-tarball/current.json")))
	cache := t.TempDir()
	only := func(d *database) { d.cache, d.args = cache, []string{"--only=native-checkout"} }
	prepared, temporary := runDatabaseScript(t, only)
	prepared.Succeeded(t).Ordered(t, "git init", "fetch --depth=1 https://github.com/ceckert/openclaw.git "+pin.SourceSha, "checkout --detach "+pin.SourceSha, "corepack pnpm")
	for _, call := range prepared.Calls {
		if call.Tool != "git" && call.Tool != "corepack" {
			t.Errorf("preparing the checkout ran %s", call)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(temporary, "oc-pg-*")); len(left) > 0 {
		t.Errorf("preparing the checkout left %q", left)
	}
	if again, _ := runDatabaseScript(t, only); len(again.Succeeded(t).Calls) > 0 {
		t.Errorf("a prepared checkout was prepared again: %v", again.Calls)
	}
	suites := checkDatabase(t, func(d *database) { d.cache, d.args = cache, []string{"--only=go-fleet"} })
	suites.Succeeded(t).Never(t, "corepack")
	if len(suites.Matching("emit-ddl "+filepath.Join(cache, pin.SourceSha))) != 1 {
		t.Error("the suites did not use the prepared checkout")
	}
	nowhere, _ := runDatabaseScript(t, func(d *database) { d.args = []string{"--only=native-checkout"} })
	nowhere.Refused(t, "native-checkout needs OCTOGEE_CI_NATIVE_CACHE_DIR")
	if len(nowhere.Calls) > 0 {
		t.Errorf("with nowhere to keep the checkout it ran %v", nowhere.Calls)
	}
}

func TestControllerJobsPartitionThePostgresSuite(t *testing.T) {
	t.Parallel()
	type matrix struct{ Include []struct{ Name, Run string } }
	jobs := nodetest.Decode[matrix](t, nodetest.Read(t, scripttest.Path(".github/check-packages.json")))
	counts := map[string]int{"TestPostgres": 0, "TestPostgres_new": 0, "TestPostgres123": 0, "TestPostgresΩ": 0}
	for letter := 'A'; letter <= 'Z'; letter++ {
		counts["TestPostgres"+string(letter)+"Case"] = 0
	}
	shards := 0
	for _, job := range jobs.Include {
		if !strings.HasPrefix(job.Name, "go-postgres-fleet-controller") {
			continue
		}
		shards++
		args, ok := strings.CutPrefix(job.Run, "node scripts/ci/core-postgres.mjs ")
		if !ok {
			t.Fatalf("unexpected command %q", job.Run)
		}
		run := checkDatabase(t, func(d *database) { d.args = strings.Fields(args) })
		run.Succeeded(t)
		calls := run.Matching("go test -race", "./internal/controller")
		if len(calls) != 1 || !calls[0].Has("-count=1") || calls[0].Getenv("OCTOGEE_TEST_RESET_HOST") != filepath.Join(run.directory, "socket") {
			t.Fatalf("%s did not run the controller on its private database: %v", job.Name, calls)
		}
		include := regexp.MustCompile(calls[0].Flag("-run"))
		if include.MatchString("TestOther") {
			t.Errorf("%s also runs unrelated tests", job.Name)
		}
		selected := 0
		for name := range counts {
			if include.MatchString(name) {
				counts[name]++
				selected++
			}
		}
		if selected == 0 {
			t.Errorf("%s selected no tests", job.Name)
		}
	}
	if shards != 3 {
		t.Errorf("got %d controller jobs, want 3", shards)
	}
	for name, count := range counts {
		if count != 1 {
			t.Errorf("%s ran %d times, want one", name, count)
		}
	}
}
