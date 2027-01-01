package operator

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/targettest"
)

func TestSecretVersionPruning(t *testing.T) {
	t.Parallel()
	const confirm = "--apply --confirm=octogee/secret-versions/"
	project := target(t, "test-central").FirebaseProjectID
	states := func(states ...string) []secretVersion {
		var versions []secretVersion
		for _, state := range states {
			versions = append(versions, secretVersion{state, "value"})
		}
		return versions
	}
	for name, tc := range map[string]struct {
		project, args, status, head, reason string
		arrange                             func(*secretManager, string)
	}{
		"dry run":               {project: project},
		"applied":               {project: project, args: confirm + project},
		"production dry run":    {project: "octogee"},
		"data project":          {project: "octogee-data-prod", args: confirm + "octogee-data-prod"},
		"no confirmation":       {project: project, args: "--apply", reason: "requires --confirm=octogee/secret-versions/" + project},
		"confirmed for another": {project: project, args: confirm + "octogee", reason: "requires --confirm=octogee/secret-versions/" + project},
		"unknown project":       {project: "other", args: confirm + "other", reason: "Project must be "},
		"changed checkout":      {project: project, args: confirm + project, status: " M file\n", reason: "working tree must be clean"},
		"unmerged checkout":     {project: project, args: confirm + project, head: strings.Repeat("b", 40), reason: "requires the exact merged origin/main commit"},
		"newest one disabled": {project: project, args: confirm + project, reason: project + "/zeta newest version is not enabled: 2",
			arrange: func(m *secretManager, project string) { m.secrets[project+"/zeta"] = states("ENABLED", "DISABLED") }},
		"destruction refused": {project: project, args: confirm + project, reason: "Failed to destroy superseded version " + project + "/alpha/",
			arrange: func(m *secretManager, _ string) { m.fail = "secrets versions destroy" }},
		"destruction without effect": {project: project, args: confirm + project, reason: "did not verify for " + project + "/alpha",
			arrange: func(m *secretManager, _ string) { m.stuck = true }},
		"versions unreadable": {project: project, args: confirm + project, reason: "Failed to list versions for " + project + "/alpha",
			arrange: func(m *secretManager, _ string) { m.fail = "secrets versions list" }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			manager := newSecretManager(nil)
			many := slices.Repeat([]string{"ENABLED"}, 11)
			many[0], many[1] = "DESTROYED", "DISABLED"
			credentials := []string{"byok-user", "byosub-user", "gateway-model-key-user", "labelled-user", "labelled-slug", "labelled-kind"}
			manager.labels = map[string]map[string]string{"labelled-user": {"uid": "someone"}, "labelled-slug": {"slug": "gateway"}, "labelled-kind": {"octogee_kind": "gateway_model_key"}, "alpha": {"team": "platform"}}
			for secret, versions := range map[string][]secretVersion{"alpha": states(many...), "beta": states("ENABLED", "ENABLED"), "single": states("ENABLED"), "empty": states("DESTROYED")} {
				manager.secrets[tc.project+"/"+secret] = versions
			}
			for _, secret := range credentials {
				manager.secrets[tc.project+"/"+secret] = states("ENABLED", "ENABLED")
			}
			if tc.arrange != nil {
				tc.arrange(manager, tc.project)
			}
			before := map[string][]secretVersion{}
			for name, versions := range manager.secrets {
				before[name] = slices.Clone(versions)
			}
			result := scripttest.Script{Path: "scripts/ops/prune-secret-manager-versions.sh", Args: append([]string{"--project=" + tc.project}, strings.Fields(tc.args)...),
				Env: map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": scripttest.Path("scripts/go/testdata/deployment-targets.json")},
				Tools: tools{"go": targettest.Go(t), "gcloud": manager.gcloud(t), "git": func(c call) reply {
					switch {
					case c.Has("status --porcelain"):
						return scripttest.Out(tc.status)
					case c.Has("rev-parse HEAD") && tc.head != "":
						return scripttest.Out(tc.head + "\n")
					case c.Has("rev-parse"):
						return scripttest.Out(releaseSHA + "\n")
					}
					return reply{}
				}}}.Run(t)
			if tc.reason != "" {
				result.Refused(t, tc.reason)
				if !reflect.DeepEqual(manager.secrets, before) || len(manager.receipts) != 0 {
					t.Errorf("left %v and recorded %q", manager.secrets, manager.receipts)
				}
				return
			}
			var receipt struct {
				Project, Mode, Cleanup, GitCommit          string
				ExcludedUserCredentials, DestroyedVersions int
				Candidates                                 []struct {
					Secret, KeptVersion string
					Versions            []struct{ Version, State string }
				}
				EmptySecrets []string
			}
			if err := json.Unmarshal([]byte(result.Succeeded(t).Stdout), &receipt); err != nil {
				t.Fatal(err)
			}
			want, destroyed := maps.Clone(before), 0
			applied := tc.args != ""
			if applied {
				destroyed = 10
				want[tc.project+"/alpha"] = states(append(slices.Repeat([]string{"DESTROYED"}, 10), "ENABLED")...)
				want[tc.project+"/beta"] = states("DESTROYED", "ENABLED")
			}
			if !reflect.DeepEqual(manager.secrets, want) {
				t.Errorf("left %v, want %v", manager.secrets, want)
			}
			if receipt.Project != tc.project || receipt.GitCommit != releaseSHA || receipt.DestroyedVersions != destroyed || receipt.ExcludedUserCredentials != len(credentials) || !slices.Equal(receipt.EmptySecrets, []string{"empty"}) ||
				len(receipt.Candidates) != 2 || receipt.Candidates[0].KeptVersion != "11" || len(receipt.Candidates[0].Versions) != 9 {
				t.Errorf("reported %s", result.Stdout)
			}
			if applied != (len(manager.receipts) == 1) || applied && manager.receipts[0] != result.Stdout {
				t.Errorf("recorded %q", manager.receipts)
			}
		})
	}
}
