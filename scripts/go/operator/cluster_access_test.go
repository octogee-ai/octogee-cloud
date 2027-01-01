package operator

import (
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/targettest"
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
					Env: map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": scripttest.Path("scripts/go/testdata/deployment-targets.json")},
					Tools: tools{"go": targettest.Go(t), "gcloud": gcloud, "kubectl": kubectl, "helm": anything, "terraform": anything, "psql": anything,
						"cloud-sql-proxy": anything, "firebase": anything, "curl": anything}}.Run(t)
				result.Refused(t, reason)
				for _, tool := range []string{"helm ", "terraform ", "psql ", "firebase ", "curl "} {
					result.Never(t, tool)
				}
			})
		}
	}
}

// The public control plane endpoint is closed, so credentials without the DNS endpoint reach nothing.
func TestCredentialsUseTheDNSEndpoint(t *testing.T) {
	t.Parallel()
	const caller = "--impersonate-service-account=caller@example.iam.gserviceaccount.com"
	const wrapped = "gcloud() { command gcloud " + caller + ` "$@"; }` + "\n"
	load := "source '" + scripttest.Path("scripts/lib/deployment-target.sh") + "'\n"
	for name, tc := range map[string]struct{ before, command, prefix, added string }{
		"plain":                   {command: "container clusters get-credentials main --region us-central1", added: " --dns-endpoint"},
		"already chosen":          {command: "container clusters get-credentials main --dns-endpoint"},
		"private address chosen":  {command: "container clusters get-credentials main --internal-ip"},
		"global flags first":      {command: "--project data --quiet --verbosity=error container clusters get-credentials main", added: " --dns-endpoint"},
		"flags between the words": {command: "container --project data clusters --quiet get-credentials main", added: " --dns-endpoint"},
		"token file":              {command: "--access-token-file /token container clusters get-credentials main", added: " --dns-endpoint"},
		"another cluster command": {command: "--project data container clusters list"},
		"another command":         {command: "secrets describe get-credentials"},
		"caller's own function":   {before: wrapped, command: "container clusters get-credentials main", prefix: caller + " ", added: " --dns-endpoint"},
		"loaded twice":            {before: wrapped + load, command: "container clusters get-credentials main", prefix: caller + " ", added: " --dns-endpoint"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := library(t, "", tc.before+load+"gcloud "+tc.command, tools{"gcloud": func(call) reply { return reply{} }}).Succeeded(t)
			if want := "gcloud " + tc.prefix + tc.command + tc.added; len(result.Calls) != 1 || result.Calls[0].String() != want {
				t.Errorf("ran %v, want %s", result.Calls, want)
			}
		})
	}
}

func TestGatewayShellOpensOnTheChosenCluster(t *testing.T) {
	t.Parallel()
	selected := target(t, "test-central")
	scripttest.Script{Path: scripttest.Path("scripts/shell-gateway.sh"), Args: []string{"--env=test"},
		Env: map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": scripttest.Path("scripts/go/testdata/deployment-targets.json")},
		Tools: tools{"go": targettest.Go(t), "gcloud": func(call) reply { return reply{} }, "kubectl": func(c call) reply {
			if c.Args[0] != "config" && (c.Args[0] != "exec" || c.Flag("--context") != selected.context() || c.Flag("-n") != selected.Namespace) {
				t.Errorf("unexpected call: %s", c)
			}
			return reply{}
		}}}.Run(t).Succeeded(t).Ordered(t, "exec -it deployment/octogee-gateway")
}
