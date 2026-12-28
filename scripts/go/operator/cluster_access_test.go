package operator

import (
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

// A kubeconfig may still hold a working context of the right name after a refresh fails.
func TestScriptsStopWhenTheClusterCannotBeSelected(t *testing.T) {
	t.Parallel()
	selected := target(t, "test-central")
	anything := func(call) reply { return reply{} }
	for _, line := range []string{
		"provision-namespace.sh --destroy feat-alice --yes",
		"rotate-secret.sh --env=test --yes model-key-issuer",
		"setup-gitea.sh --env=test --yes",
		"setup-mattermost.sh --env=test --yes",
		"setup-monitoring.sh --env=test",
		"setup-monitoring-iap.sh --env=test",
		"setup-monitoring-secrets.sh --env=test",
		"setup-secrets.sh --env=test --phase=bootstrap --yes",
		"teardown-env.sh --env=test --yes",
		"verify-env.sh --env=test",
		"verify-monitoring.sh --env=test",
		"ops/reconcile-gitea-org.sh --env=test --slug=alice --yes",
	} {
		words := strings.Fields(line)
		for failure, reason := range map[string]string{"refresh": "refused the refresh", "switch": "no context exists", "mismatch": ""} {
			if failure == "mismatch" && words[0] == "verify-env.sh" {
				continue
			}
			t.Run(words[0]+"/"+failure, func(t *testing.T) {
				t.Parallel()
				gcloud := func(c call) reply {
					if !c.Has("container clusters get-credentials "+selected.ClusterName, "--dns-endpoint") || c.Flag("--project") != selected.ClusterProjectID || c.Flag("--region") != selected.Region {
						t.Errorf("unexpected gcloud call: %s", c)
					}
					if failure == "refresh" {
						return scripttest.Fail(reason)
					}
					return reply{}
				}
				kubectl := func(c call) reply {
					switch {
					case failure == "refresh", !c.Has("config"):
						t.Errorf("used the cached cluster: %s", c)
					case c.Has("use-context "+selected.context()) && failure == "switch":
						return scripttest.Fail(reason)
					case c.Has("current-context"):
						return scripttest.Out("another-cluster\n")
					}
					return reply{}
				}
				files := map[string]string{".env.test": ""}
				result := scripttest.Script{Path: checkout(t, files) + "/scripts/" + words[0], Args: words[1:],
					Env: map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": scripttest.Path("core/src/fixtures/deployment-targets.json")},
					Tools: tools{"go": goBuild(t), "gcloud": gcloud, "kubectl": kubectl, "helm": anything, "terraform": anything, "psql": anything,
						"cloud-sql-proxy": anything, "firebase": anything, "curl": anything}}.Run(t)
				result.Refused(t, reason)
				for _, tool := range []string{"helm ", "terraform ", "psql ", "firebase ", "curl "} {
					result.Never(t, tool)
				}
			})
		}
	}
}
