package sysconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSystemConfigRestoreRecoversTheAcceptedConfigInsteadOfReseeding(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		commitDeletion  bool
		recoveryPublish bool
	}{
		{name: "deleted from the checkout"},
		{name: "deletion committed and pushed", commitDeletion: true, recoveryPublish: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gitea := newFakeGitea(t)
			root := t.TempDir()
			openclawDir := filepath.Join(root, ".openclaw")
			template := filepath.Join(root, "template.json")
			writeJSONFile(t, template, map[string]any{"stock": true})
			lookup := gitea.env(openclawDir, nil)
			config := map[string]any{"recovered": true}
			if _, err := ReconcilePlatformInvariants(config, lookup); err != nil {
				t.Fatal(err)
			}
			accepted := gitea.publish("acme", trackedFiles(config, CurrentSystemConfigSchemaVersion), "accepted")
			if tc.commitDeletion {
				gitea.publish("acme", map[string]string{OpenClawConfigFilename: ""}, "delete config")
			}
			repoDir := gitea.checkout(openclawDir, "acme")
			if !tc.commitDeletion {
				if err := os.Remove(filepath.Join(repoDir, OpenClawConfigFilename)); err != nil {
					t.Fatal(err)
				}
			}
			result, err := RestoreSystemConfigForSlug("acme", RestoreOptions{OpenClawDir: openclawDir, TemplatePath: template, LookupEnv: lookup})
			if err != nil || result.Seeded || !result.Restored {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			restored := readJSONFile(t, SystemConfigPath(openclawDir))
			if restored["recovered"] != true || restored["stock"] != nil {
				t.Fatalf("restored=%v", restored)
			}
			if ignore, _ := os.ReadFile(filepath.Join(repoDir, SystemConfigGitignoreFilename)); string(ignore) != SystemConfigGitignore {
				t.Fatalf(".gitignore=%q", ignore)
			}
			remote := gitea.remoteHead("acme")
			if tc.recoveryPublish {
				if remote == accepted || remote != runRealGit(t, repoDir, "rev-parse", "HEAD") {
					t.Fatalf("recovery commit not published: remote=%s", remote)
				}
				if msg := runRealGit(t, repoDir, "log", "-1", "--format=%B"); !strings.Contains(msg, "Octogee-Config-Source: recovery") {
					t.Fatalf("recovery commit=%q", msg)
				}
			} else if remote != accepted {
				t.Fatalf("restoring the checked-out head moved the remote to %s", remote)
			}
		})
	}
}
