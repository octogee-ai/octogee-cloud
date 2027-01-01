package release

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/charttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

func workflow(t *testing.T, name string) charttest.Object {
	t.Helper()
	text, err := os.ReadFile(scripttest.Path(".github/workflows", name))
	if err != nil {
		t.Fatal(err)
	}
	return charttest.Parse(t, string(text))[0]
}

func step(job any, use string) charttest.Object {
	for _, step := range charttest.List(job, "steps") {
		if strings.HasPrefix(charttest.Text(step, "uses"), use+"@") {
			return step
		}
	}
	return nil
}

func TestKindSmokeTestsTheImagesOfTheCommitItIsNamedAfter(t *testing.T) {
	t.Parallel()
	smoke := workflow(t, "kind-smoke.yml")
	charttest.Equal(t, "trigger", charttest.At(smoke, "on.workflow_run"), "{workflows: [Build main], types: [completed], branches: [main]}")
	condition := strings.Join(strings.Fields(charttest.Text(smoke, "jobs.build.if")), " ")
	if want := "github.repository == 'octogee-ai/octogee-cloud' && (github.event_name == 'workflow_dispatch' || (github.event.workflow_run.conclusion == 'success' && github.event.workflow_run.event == 'push'))"; condition != want {
		t.Errorf("the smokes start when %s\nwant %s", condition, want)
	}
	charttest.Equal(t, "manual commit", charttest.At(smoke, "on.workflow_dispatch.inputs.sha.required"), "true")
	charttest.Equal(t, "manual diagnostic", charttest.At(smoke, "on.workflow_dispatch.inputs.luna_diagnostic.default"), "false")
	if got, want := charttest.Text(smoke, "run-name"), title("${{ github.event.workflow_run.head_sha || inputs.sha }}")+"${{ inputs.luna_diagnostic && ' (Luna diagnostic)' || '' }}"; got != want {
		t.Errorf("runs are named %q, but the release looks for %q", got, want)
	}
	jobs, _ := charttest.At(smoke, "jobs").(map[string]any)
	tested := map[string]bool{}
	for id, job := range jobs {
		if id == "build" {
			continue
		}
		tested[charttest.Text(job, "name")] = true
		charttest.Equal(t, id+" waits", charttest.At(job, "needs"), "build")
		charttest.Equal(t, id+" checkout", charttest.At(step(job, "actions/checkout"), "with.ref"), "${{ needs.build.outputs.sha }}")
		manifest := step(job, "actions/download-artifact")
		charttest.Equal(t, id+" manifest", charttest.At(manifest, "with.name"), "image-manifest-${{ needs.build.outputs.sha }}")
		charttest.Equal(t, id+" manifest run", charttest.At(manifest, "with.run-id"), "${{ needs.build.outputs.run-id }}")
	}
	for _, name := range []string{shared, isolated, "Kind upgrade smoke (amd64)"} {
		if !tested[name] {
			t.Errorf("no job is named %q", name)
		}
	}
}

func TestEverySmokeAndGuideInstallsOneFleetCommit(t *testing.T) {
	t.Parallel()
	smoke := workflow(t, "kind-smoke.yml")
	pinned := charttest.Text(smoke, "env.OCTOGEE_FLEET_COMMIT")
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(pinned) || !regexp.MustCompile(`^v\d+\.\d+\.\d+$`).MatchString(charttest.Text(smoke, "env.OCTOGEE_FLEET_VERSION")) {
		t.Errorf("Fleet is pinned to %q and %q", charttest.Text(smoke, "env.OCTOGEE_FLEET_VERSION"), pinned)
	}
	native := charttest.At(workflow(t, "kind-native.yml"), "jobs.native")
	if commit := charttest.Text(native, "env.OCTOGEE_FLEET_COMMIT"); commit != pinned {
		t.Errorf("the native check installs Fleet %s, the smokes %s", commit, pinned)
	}
	jobs, _ := charttest.At(smoke, "jobs").(map[string]any)
	toolchain := charttest.Text(step(native, "actions/setup-go"), "with.go-version")
	for id, job := range map[string]any{"native": native, "kind-smoke": jobs["kind-smoke"], "kind-isolated-smoke": jobs["kind-isolated-smoke"], "kind-upgrade-smoke": jobs["kind-upgrade-smoke"]} {
		installs := 0
		for _, step := range charttest.List(job, "steps") {
			installs += strings.Count(charttest.Text(step, "run"), "octogee-fleet@${OCTOGEE_FLEET_COMMIT}")
		}
		if version := charttest.Text(step(job, "actions/setup-go"), "with.go-version"); installs != 1 || version == "" || version != toolchain {
			t.Errorf("%s installs the pinned Fleet %d times with Go %q, want once with %q", id, installs, version, toolchain)
		}
	}
	for _, guide := range []string{"getting-started", "gke", "eks", "kind"} {
		text, err := os.ReadFile(scripttest.Path("docs", guide+".md"))
		if err != nil {
			t.Fatal(err)
		}
		lookup := regexp.MustCompile(`fleet_commit=\$\(sed [^\n]*\)`).FindString(string(text))
		command := exec.Command("sh", "-c", lookup+`; printf %s "$fleet_commit"`)
		command.Dir = scripttest.Path()
		out, err := command.Output()
		if err != nil || string(out) != pinned || !strings.Contains(string(text), "octogee-fleet@${fleet_commit:?") {
			t.Errorf("%s.md installs Fleet %q (%v), want %s", guide, out, err, pinned)
		}
	}
}

func TestTheNativeProvisionerCheckCannotQualifyARelease(t *testing.T) {
	t.Parallel()
	native := workflow(t, "kind-native.yml")
	if triggers, _ := charttest.At(native, "on").(map[string]any); len(triggers) != 1 || triggers["workflow_dispatch"] == nil {
		t.Errorf("the native check starts on %v, want only by hand", triggers)
	}
	charttest.Equal(t, "permissions", charttest.At(native, "permissions"), "{actions: read, contents: read}")
	if condition := charttest.Text(native, "jobs.native.if"); !strings.HasSuffix(condition, "&& github.ref == 'refs/heads/main'") {
		t.Errorf("the native check runs when %s", condition)
	}
	for file, foreign := range map[string]string{"release.yml": "kind-native", "kind-smoke.yml": "OCTOGEE_KIND_NATIVE_BINARY_DIR"} {
		if text, err := os.ReadFile(scripttest.Path(".github/workflows", file)); err != nil || strings.Contains(string(text), foreign) {
			t.Errorf("%s uses %s (%v)", file, foreign, err)
		}
	}
}

func TestANewPushNeverStopsARunningPublish(t *testing.T) {
	t.Parallel()
	build := workflow(t, "build-main.yml")
	groups := map[string]bool{}
	for _, job := range []string{"images", "publish"} {
		concurrency := charttest.At(build, "jobs."+job+".concurrency")
		group := charttest.Text(concurrency, "group")
		if groups[group] || !strings.HasSuffix(group, "-${{ github.event_name == 'push' && 'automatic' || github.run_id }}") {
			t.Errorf("%s queues in %q, want its own queue for pushes and none for dispatched builds", job, group)
		}
		groups[group] = true
		if cancels := charttest.At(concurrency, "cancel-in-progress"); cancels != nil && cancels != false {
			t.Errorf("a newer push cancels %s", job)
		}
	}
	charttest.Equal(t, "workflow queue", charttest.At(build, "concurrency"), "")
	charttest.Equal(t, "scan queue", charttest.At(build, "jobs.image-security.concurrency"), "")
}
