package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const (
	loader   = "scripts/lib/deployment-target.sh"
	resolver = "scripts/distribution/deployment-target.sh"
	registry = "scripts/go/testdata/deployment-targets.json"
)

func targetTools(t *testing.T) map[string]string {
	t.Helper()
	cache, err := exec.Command("go", "env", "GOCACHE", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	build, modules, _ := strings.Cut(strings.TrimSpace(string(cache)), "\n")
	return map[string]string{"GOCACHE": build, "GOMODCACHE": modules, "GOFLAGS": os.Getenv("GOFLAGS"), "OCTOGEE_DEPLOYMENT_TARGETS": scripttest.Path(registry)}
}

func sourced(t *testing.T, library, commands string, tools map[string]func(scripttest.Call) scripttest.Reply) scripttest.Result {
	t.Helper()
	script := nodetest.File(t, "caller.sh", "set -euo pipefail\nsource \"$LIBRARY\"\n"+commands)
	env := targetTools(t)
	env["LIBRARY"] = scripttest.Path(library)
	return scripttest.Script{Path: script, Env: env, Tools: tools}.Run(t)
}

func TestLoadsADeploymentTargetIntoTheShell(t *testing.T) {
	type target struct {
		Region, Namespace string
		CloudSql          struct{ Instance string }
		Kms               struct{ Key string }
	}
	targets := nodetest.Decode[struct{ Targets map[string]target }](t, nodetest.Read(t, scripttest.Path(registry))).Targets
	prod, test := targets["prod-central"], targets["test-central"]
	got := sourced(t, loader, `octogee_load_deployment_target --target=prod-central
other="$(octogee_deployment_target_field --environment=test namespace)"
echo "$TARGET_ID $TARGET_REGION $TARGET_NAMESPACE $TARGET_CLOUD_SQL_INSTANCE $TARGET_CLOUD_SQL_PITR_ENABLED ${TARGET_KMS_KEY_NAME##*/} $other"`, nil).Succeeded(t).Stdout
	want := strings.Join([]string{"prod-central", prod.Region, prod.Namespace, prod.CloudSql.Instance, "false", prod.Kms.Key, test.Namespace}, " ") + "\n"
	if got != want {
		t.Errorf("loaded %q, want %q", got, want)
	}
}

func TestStopsWhenADeploymentTargetCannotBeLoaded(t *testing.T) {
	sourced(t, loader, "octogee_load_deployment_target --environment=dev", nil).Refused(t, "Unknown deployment environment: dev")
	sourced(t, loader, "octogee_deployment_target_field --environment=test no_such_field", nil).Refused(t, "deployment target has no no_such_field")
	silent := map[string]func(scripttest.Call) scripttest.Reply{"go": func(call scripttest.Call) scripttest.Reply {
		for i, arg := range call.Args {
			if arg == "-o" {
				nodetest.Write(t, call.Args[i+1], "#!/bin/sh\n", 0o700)
			}
		}
		return scripttest.Reply{}
	}}
	sourced(t, loader, "octogee_load_deployment_target --target=prod-central", silent).Refused(t, "returned empty output")
	unknown := sourced(t, "scripts/distribution/deployment.sh", "octogee_load_deployment_target --target=test-central\necho \"$TARGET_ID\"\noctogee_deployment_command ../unknown", nil)
	if unknown.Refused(t, "Unknown deployment command"); unknown.Exit != 2 || unknown.Stdout != "test-central\n" {
		t.Errorf("exit %d after %q", unknown.Exit, unknown.Stdout)
	}
}

func TestTheNodeResolverAnswersLikeTheGoCommand(t *testing.T) {
	for _, args := range []string{"--check", "--environment=test --reject-candidate-target", "--target=prod-central --format=json", "--helm --target=test-central", "--check --target=test-central", "--environment=dev"} {
		run := scripttest.Script{Args: strings.Fields(args), Env: targetTools(t)}
		node := nodetest.Tool(t, "scripts/distribution/deployment-target.mjs", run)
		run.Path = resolver
		native := run.Run(t)
		if refused := args == "--environment=dev" || strings.HasPrefix(args, "--check "); refused != (native.Exit != 0) {
			t.Errorf("%s: exit %d", args, native.Exit)
		}
		if node.Exit != native.Exit || node.Stdout != native.Stdout || node.Stderr != native.Stderr {
			t.Errorf("%s: Node exits %d with\n%s\nGo exits %d with\n%s", args, node.Exit, node.Output(), native.Exit, native.Output())
		}
	}
}

func TestTheResolverRunsThroughLinks(t *testing.T) {
	want := scripttest.Script{Path: resolver, Args: []string{"--target=test-central"}, Env: targetTools(t)}.Run(t).Succeeded(t).Stdout
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(scripttest.Path())
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(directory, filepath.Join(root, resolver))
	if err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"absolute": filepath.Join(root, resolver), "relative": relative, "second": "relative", "distribution": filepath.Join(root, "scripts/distribution")} {
		if err := os.Symlink(target, filepath.Join(directory, link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, link := range []string{"absolute", "second", "distribution/deployment-target.sh"} {
		if got := (scripttest.Script{Path: filepath.Join(directory, link), Args: []string{"--target=test-central"}, Env: targetTools(t)}).Run(t).Succeeded(t).Stdout; got != want {
			t.Errorf("%s printed %q", link, got)
		}
	}
}

func TestTheResolverBuildsInARelativeTemporaryDirectory(t *testing.T) {
	run := scripttest.Script{Path: resolver, Args: []string{"--target=test-central"}, Env: targetTools(t)}
	want := run.Run(t).Succeeded(t).Stdout
	run.Dir = t.TempDir()
	scratch := filepath.Join(run.Dir, "scratch")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	run.Path = scripttest.Path(resolver)
	run.Tools = map[string]func(scripttest.Call) scripttest.Reply{"mktemp": func(scripttest.Call) scripttest.Reply {
		if err := os.Mkdir(filepath.Join(scratch, "build"), 0o700); err != nil {
			return scripttest.Fail(err.Error())
		}
		return scripttest.Out("scratch/build\n")
	}}
	if got := run.Run(t).Succeeded(t).Stdout; got != want {
		t.Errorf("printed %q", got)
	}
	if left, err := os.ReadDir(scratch); err != nil || len(left) > 0 {
		t.Errorf("left %v, error %v", left, err)
	}
}
