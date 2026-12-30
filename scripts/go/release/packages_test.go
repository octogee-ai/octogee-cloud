package release

import (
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

func TestAPullRequestRunsTheChecksOfEverythingItCanBreak(t *testing.T) {
	all := nodetest.Decode[matrix](t, nodetest.Read(t, scripttest.Path(".github/check-packages.json")))
	if full := nodetest.Decode[matrix](t, packageChecks(t, "--full").Succeeded(t).Stdout); !reflect.DeepEqual(full, all) {
		t.Errorf("a push to main runs %s, want every check", full.names())
	}
	for _, change := range []struct {
		paths []string
		want  string
	}{
		{[]string{"docs/kind.md", "README.md"}, "scripts release-artifacts"},
		{[]string{"platform-api/src/routes/index.ts"}, "scripts platform-api release-artifacts"},
		{[]string{"platform-api/src/a\n'b.ts"}, "scripts platform-api release-artifacts"},
		{[]string{"gateway-edge/go/old.go", "platform-api/src/new.ts"}, "scripts builder-users gateway-edge platform-api release-artifacts"},
		{[]string{"vm-gateway-agent/agent.go"}, "scripts vm-gateway-agent builder-users release-artifacts"},
		{[]string{"fleet-controller/go/main.go"}, "scripts go-postgres go-postgres-fleet-controller go-postgres-fleet-other fleet-controller release-artifacts"},
		{[]string{"platform-api/go/main.go"}, "scripts go-postgres go-postgres-fleet-controller go-postgres-fleet-other platform-api release-artifacts"},
		{[]string{"gateway-supervisor/go/main.go"}, "scripts gateway-supervisor builder-users go-postgres go-postgres-fleet-controller go-postgres-fleet-other release-artifacts"},
		{[]string{"llm-broker/go/main.go"}, "scripts go-postgres go-postgres-fleet-controller go-postgres-fleet-other llm-broker platform-api release-artifacts"},
		{[]string{"desktop/image/rootfs/etc/systemd/system/octo-desktop.service"}, "scripts gateway-supervisor vm-gateway-agent vm-systemd builder-users fleet-controller release-artifacts"},
		{[]string{"charts/octogee/values.yaml"}, "scripts builder-users gateway-edge fleet-controller release-artifacts"},
		{[]string{"terraform/modules/gke/main.tf"}, "scripts release-artifacts"},
		{[]string{"vm-bridge/Dockerfile"}, "scripts release-artifacts"},
	} {
		selected := checked(t, change.paths...)
		if selected.names() != change.want {
			t.Errorf("%q runs %s\nwant %s", change.paths, selected.names(), change.want)
		}
		for _, job := range selected.Include {
			if !slices.ContainsFunc(all.Include, func(known map[string]any) bool { return reflect.DeepEqual(known, job) }) {
				t.Errorf("%q changes the check %v", change.paths, job)
			}
		}
	}
	for _, paths := range [][]string{
		{}, {"new-component/main.go"}, {"templates/shared/AGENTS.md"}, {"core/go/store.go"}, {"shared/types/user.ts"}, {"scripts/setup-secrets.sh"},
		{".github/workflows/checks.yml"}, {"gateway/Dockerfile"}, {"platform-api/package.json"}, {"docs/kind.md", "pnpm-lock.yaml"}, {"pnpm-workspace.yaml"},
	} {
		if selected := checked(t, paths...); !reflect.DeepEqual(selected, all) {
			t.Errorf("%q runs only %s", paths, selected.names())
		}
	}
}

func TestAPackageCheckRunsOnlyByItsName(t *testing.T) {
	injected := filepath.Join(t.TempDir(), "injected")
	packageChecks(t, "--run", "scripts; touch "+injected).Refused(t, "Unknown package check: scripts; touch")
	if matches, _ := filepath.Glob(injected); matches != nil {
		t.Error("ran a command from the check's name")
	}
	packageChecks(t).Refused(t, "Usage: check-packages.mjs")
}
