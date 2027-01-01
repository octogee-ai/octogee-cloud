package release

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

type matrix struct{ Include []map[string]any }

func (m matrix) names() string {
	var names []string
	for _, job := range m.Include {
		names = append(names, job["name"].(string))
	}
	return strings.Join(names, " ")
}

func packageChecks(t *testing.T, args ...string) scripttest.Result {
	t.Helper()
	return nodetest.Tool(t, "scripts/ci/check-packages.mjs", scripttest.Script{Args: args})
}

// checked returns the package checks that CI runs for a pull request that changes the paths.
func checked(t *testing.T, paths ...string) matrix {
	t.Helper()
	changed := nodetest.File(t, "paths", strings.Join(append(paths, ""), "\x00"))
	return nodetest.Decode[matrix](t, packageChecks(t, changed).Succeeded(t).Stdout)
}

// checkedEach is checked for several pull requests in one process.
func checkedEach(t *testing.T, changes [][]string) []matrix {
	t.Helper()
	source := fmt.Sprintf(`import { readFileSync } from "node:fs"; import { checkPackages } from %q;
console.log(JSON.stringify(JSON.parse(readFileSync(process.argv[1], "utf8")).map(paths => checkPackages(paths))));`, scripttest.Path("scripts/ci/check-packages.mjs"))
	script := scripttest.Script{Path: nodetest.Binary(t), Args: []string{"--input-type=module", "-e", source, nodetest.File(t, "changes.json", nodetest.JSON(t, changes))}}
	return nodetest.Decode[[]matrix](t, script.Run(t).Succeeded(t).Stdout)
}

func TestPullRequestUsesTheBaseOfTheTestedMerge(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	git := func(args ...string) string { return nodetest.Git(t, dir, args...) }
	git("init", "-b", "main")
	git("commit", "--allow-empty", "-m", "original base")
	git("switch", "-c", "pr")
	path := "fleet-controller/go/internal/sleepdriver/warm_pool_gcs.go"
	nodetest.Write(t, filepath.Join(dir, path), "package sleepdriver", 0o600)
	git("add", ".")
	git("commit", "-m", "change fleet")
	head := git("rev-parse", "HEAD")
	git("switch", "main")
	nodetest.Write(t, filepath.Join(dir, ".github/workflows/unrelated.yml"), "name: unrelated", 0o600)
	git("add", ".")
	git("commit", "-m", "main advances")
	git("merge", "--no-ff", "-m", "test merge", "pr")
	plan := func(sha string) matrix {
		result := nodetest.Tool(t, "scripts/ci/check-packages.mjs", scripttest.Script{Dir: dir, Args: []string{"--pull-request", sha}})
		return nodetest.Decode[matrix](t, result.Succeeded(t).Stdout)
	}
	if got, want := plan(head), checked(t, path); !reflect.DeepEqual(got, want) {
		t.Errorf("merge runs %s, want %s", got.names(), want.names())
	}
	if got, full := plan(git("rev-parse", "HEAD^1")), checked(t); !reflect.DeepEqual(got, full) {
		t.Errorf("unexpected head ran only %s", got.names())
	}
	// The same fleet-only deletion must run all jobs if Git's output overflows.
	// Reuse subtrees so 384 x 384 paths of 256 bytes each need only one blob.
	tree := func(entries string) string {
		cmd := exec.Command("git", "--git-dir="+filepath.Join(dir, ".git"), "mktree")
		cmd.Stdin = strings.NewReader(entries)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	repeat := func(kind, object string, count int) string {
		var entries strings.Builder
		for i := range count {
			fmt.Fprintf(&entries, "%s %s\t%0117d\n", kind, object, i)
		}
		return tree(entries.String())
	}
	files := repeat("100644 blob", git("rev-parse", "HEAD:"+path), 384)
	deletion := func(n int) matrix {
		dirs := repeat("040000 tree", files, n)
		fleet := tree("040000 tree " + dirs + "\tgo\n")
		base := git("commit-tree", tree("040000 tree "+fleet+"\tfleet-controller\n"), "-m", "before deletion")
		merge := git("commit-tree", head+"^{tree}", "-p", base, "-p", head, "-m", "remove directories")
		git("update-ref", "HEAD", merge)
		return plan(head)
	}
	if got, want := deletion(1), checked(t, path); !reflect.DeepEqual(got, want) {
		t.Errorf("small deletion ran %s, want %s", got.names(), want.names())
	}
	if got, full := deletion(384), checked(t); !reflect.DeepEqual(got, full) {
		t.Errorf("large deletion ran only %s", got.names())
	}
}

func TestScriptShardsRunEveryPackageOnceWithRaceDetection(t *testing.T) {
	t.Parallel()
	list := exec.Command("go", "list", "-race", "./...")
	list.Dir = scripttest.Path("scripts/go")
	output, err := list.Output()
	if err != nil {
		t.Fatal(err)
	}
	var tested []string
	for _, job := range checked(t, "README.md").Include {
		name := job["name"].(string)
		if !strings.HasPrefix(name, "scripts") {
			continue
		}
		run := scripttest.Script{Args: []string{"--run", name}, Tools: map[string]func(scripttest.Call) scripttest.Reply{
			"pnpm": func(scripttest.Call) scripttest.Reply { return scripttest.Out("") },
			"go": func(c scripttest.Call) scripttest.Reply {
				if c.Has("list", "./...") {
					return scripttest.Out(string(output))
				}
				return scripttest.Out("")
			},
		}}
		result := nodetest.Tool(t, "scripts/ci/check-packages.mjs", run).Succeeded(t)
		for _, c := range result.Calls {
			if c.Tool == "go" && c.Has("test", "-race", "-count=1") {
				for _, pkg := range c.Operands("-C")[1:] {
					tested = append(tested, strings.Replace(pkg, "./", "github.com/octogee-ai/octogee-cloud/scripts/go/", 1))
				}
			}
		}
	}
	slices.Sort(tested)
	want := strings.Fields(string(output))
	slices.Sort(want)
	if !slices.Equal(tested, want) {
		t.Errorf("script shards tested %v, want %v", tested, want)
	}
}

func TestAPullRequestRunsTheChecksOfEverythingItCanBreak(t *testing.T) {
	t.Parallel()
	all := nodetest.Decode[matrix](t, nodetest.Read(t, scripttest.Path(".github/check-packages.json")))
	if full := nodetest.Decode[matrix](t, packageChecks(t, "--full").Succeeded(t).Stdout); !reflect.DeepEqual(full, all) {
		t.Errorf("a push to main runs %s, want every check", full.names())
	}
	const scripts = "scripts scripts-installer scripts-operator scripts-smoke "
	changes := []struct {
		paths []string
		want  string
	}{
		{[]string{"docs/kind.md", "README.md"}, scripts + "release-artifacts"},
		{[]string{"platform-api/src/routes/index.ts"}, scripts + "platform-api release-artifacts"},
		{[]string{"gateway-edge/go/old.go", "platform-api/src/new.ts"}, scripts + "builder-users gateway-edge platform-api release-artifacts"},
		{[]string{"vm-gateway-agent/agent.go"}, scripts + "vm-gateway-agent builder-users release-artifacts"},
		{[]string{"fleet-controller/go/main.go"}, scripts + "go-postgres-fleet-controller go-postgres-fleet-controller-g-r go-postgres-fleet-controller-rest go-postgres-fleet-other fleet-controller release-artifacts"},
		{[]string{"platform-api/go/main.go"}, scripts + "go-postgres platform-api release-artifacts"},
		{[]string{"gateway-supervisor/go/main.go"}, scripts + "gateway-supervisor builder-users go-postgres go-postgres-fleet-other release-artifacts"},
		{[]string{"llm-broker/go/main.go"}, scripts + "go-postgres llm-broker platform-api release-artifacts"},
		{[]string{"fleet-controller/go/old.go", "platform-api/go/new.go"}, scripts + "go-postgres go-postgres-fleet-controller go-postgres-fleet-controller-g-r go-postgres-fleet-controller-rest go-postgres-fleet-other fleet-controller platform-api release-artifacts"},
		{[]string{"desktop/image/rootfs/etc/systemd/system/octo-desktop.service"}, scripts + "gateway-supervisor vm-gateway-agent vm-systemd builder-users fleet-controller release-artifacts"},
		{[]string{"charts/octogee/values.yaml"}, scripts + "builder-users gateway-edge fleet-controller release-artifacts"},
		{[]string{"terraform/modules/gke/main.tf"}, scripts + "release-artifacts"},
		{[]string{"vm-bridge/Dockerfile"}, scripts + "release-artifacts"},
	}
	var partial [][]string
	for _, change := range changes {
		partial = append(partial, change.paths)
	}
	for i, selected := range checkedEach(t, partial) {
		change := changes[i]
		if selected.names() != change.want {
			t.Errorf("%q runs %s\nwant %s", change.paths, selected.names(), change.want)
		}
		for _, job := range selected.Include {
			if !slices.ContainsFunc(all.Include, func(known map[string]any) bool { return reflect.DeepEqual(known, job) }) {
				t.Errorf("%q changes the check %v", change.paths, job)
			}
		}
	}
	if both := checked(t, "platform-api/src/a\n'b.ts", "gateway-edge/go/old.go"); both.names() != scripts+"builder-users gateway-edge platform-api release-artifacts" {
		t.Errorf("a path with a line break and a second component run %s", both.names())
	}
	if late := checked(t, "docs/kind.md", "pnpm-lock.yaml"); !reflect.DeepEqual(late, all) {
		t.Errorf("a lockfile after a document runs only %s", late.names())
	}
	unknown := [][]string{
		{}, {"new-component/main.go"}, {"templates/shared/AGENTS.md"}, {"core/go/store.go"}, {"shared/types/user.ts"}, {"scripts/setup-secrets.sh"},
		{".github/workflows/checks.yml"}, {"gateway/Dockerfile"}, {"platform-api/package.json"}, {"docs/kind.md", "pnpm-lock.yaml"}, {"pnpm-workspace.yaml"},
	}
	for i, selected := range checkedEach(t, unknown) {
		if !reflect.DeepEqual(selected, all) {
			t.Errorf("%q runs only %s", unknown[i], selected.names())
		}
	}
}

func TestAPackageCheckRunsOnlyByItsName(t *testing.T) {
	t.Parallel()
	injected := filepath.Join(t.TempDir(), "injected")
	packageChecks(t, "--run", "scripts; touch "+injected).Refused(t, "Unknown package check: scripts; touch")
	if matches, _ := filepath.Glob(injected); matches != nil {
		t.Error("ran a command from the check's name")
	}
	packageChecks(t).Refused(t, "Usage: check-packages.mjs")
}
