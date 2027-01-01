package tools

import (
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/targettest"
)

func TestReplacingMattermostCredentialsNamesTheMigrationTarget(t *testing.T) {
	t.Parallel()
	targets := nodetest.Read(t, scripttest.Path(registry))
	west := strings.ReplaceAll(targets, "test-central", "test-west")
	const central, unconfirmed = "restricted to WEST platform migration targets", "requires --confirm-platform-migration=test-west"
	for name, test := range map[string]struct {
		targets, target, confirmed, reason string
	}{
		"other target":          {targets, "test-central", "test-central", central},
		"unconfirmed":           {west, "test-west", "", unconfirmed},
		"confirmed for another": {west, "test-west", "prod-west", unconfirmed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": nodetest.File(t, "targets.json", test.targets)}
			tools := map[string]func(scripttest.Call) scripttest.Reply{"go": targettest.Go(t)}
			remote := []string{"kubectl", "gcloud", "openssl", "curl"}
			for _, tool := range remote {
				tools[tool] = func(scripttest.Call) scripttest.Reply { return scripttest.Fail("reached") }
			}
			args := []string{"--env=test", "--deployment-target=" + test.target, "--rotate-platform-credentials", "--confirm-platform-migration=" + test.confirmed, "--yes"}
			result := scripttest.Script{Path: "scripts/setup-mattermost.sh", Args: args, Env: env, Tools: tools}.Run(t).Refused(t, test.reason)
			for _, tool := range remote {
				result.Never(t, tool+" ")
			}
		})
	}
}
