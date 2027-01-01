package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/targettest"
)

const (
	loader   = "scripts/lib/deployment-target.sh"
	resolver = "scripts/distribution/deployment-target.sh"
	registry = "scripts/go/testdata/deployment-targets.json"
)

// resolved runs the resolver with a prebuilt target command.
func resolved(t *testing.T, path string) string {
	t.Helper()
	return scripttest.Script{Path: path, Args: []string{"--target=test-central"}, Env: map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": scripttest.Path(registry)}, Tools: map[string]func(scripttest.Call) scripttest.Reply{
		"go": func(call scripttest.Call) scripttest.Reply {
			source, err := filepath.EvalSymlinks(call.Flag("-C"))
			if want, _ := filepath.EvalSymlinks(scripttest.Path("core/go")); err != nil || source != want {
				return scripttest.Fail("builds from " + call.Flag("-C"))
			}
			return targettest.Go(t)(call)
		},
	}}.Run(t).Succeeded(t).Stdout
}

func sourced(t *testing.T, library, commands string, tools map[string]func(scripttest.Call) scripttest.Reply) scripttest.Result {
	t.Helper()
	script := nodetest.File(t, "caller.sh", "set -euo pipefail\nsource \"$LIBRARY\"\n"+commands)
	if tools == nil {
		tools = map[string]func(scripttest.Call) scripttest.Reply{"go": targettest.Go(t)}
	}
	env := map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": scripttest.Path(registry), "LIBRARY": scripttest.Path(library)}
	return scripttest.Script{Path: script, Env: env, Tools: tools}.Run(t)
}

func TestLoadsADeploymentTargetIntoTheShell(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

func TestTheResolverRunsThroughLinks(t *testing.T) {
	t.Parallel()
	want := resolved(t, resolver)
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
		if got := resolved(t, filepath.Join(directory, link)); got != want {
			t.Errorf("%s printed %q", link, got)
		}
	}
}

func TestTheResolverBuildsInARelativeTemporaryDirectory(t *testing.T) {
	t.Parallel()
	cache, err := exec.Command("go", "env", "GOCACHE", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	build, modules, _ := strings.Cut(strings.TrimSpace(string(cache)), "\n")
	run := scripttest.Script{Path: scripttest.Path(resolver), Args: []string{"--target=test-central"}, Dir: t.TempDir(), Env: map[string]string{
		"GOCACHE": build, "GOMODCACHE": modules, "GOFLAGS": os.Getenv("GOFLAGS"), "OCTOGEE_DEPLOYMENT_TARGETS": scripttest.Path(registry),
	}}
	scratch := filepath.Join(run.Dir, "scratch")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	run.Tools = map[string]func(scripttest.Call) scripttest.Reply{"mktemp": func(scripttest.Call) scripttest.Reply {
		if err := os.Mkdir(filepath.Join(scratch, "build"), 0o700); err != nil {
			return scripttest.Fail(err.Error())
		}
		return scripttest.Out("scratch/build\n")
	}}
	if got := run.Run(t).Succeeded(t).Stdout; got != resolved(t, resolver) {
		t.Errorf("printed %q", got)
	}
	if left, err := os.ReadDir(scratch); err != nil || len(left) > 0 {
		t.Errorf("left %v, error %v", left, err)
	}
}
