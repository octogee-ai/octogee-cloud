package provisioner

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestStagedImportAcceptsOnlyTheMigratingUsersTree(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  string
		tree  []string
		roots []string
	}{
		{"a clean pre-copy", "pre", []string{"customers/chris/notes.md", "customers/chris/.git/config", "git-metadata/chris/projects/app.git/index", "agents/octogee-chris-coach/sessions/sessions.json"}, []string{"git-metadata", "customers"}},
		{"the user's project agent state", "pre", []string{"customers/chris/notes.md", "agents/octogee-chris-proj-cityscout-coach/sessions/sessions.json"}, []string{"customers"}},
		{"a name that only contains two dots", "pre", []string{"customers/chris/notes/foo..bar.txt"}, []string{"customers"}},
		{"bare parent directories", "pre", []string{"customers/chris/", "git-metadata/"}, []string{"customers"}},
		{"a key transfer", "keys", []string{"customer-keys/chris/id_ed25519"}, []string{"customer-keys"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := stagedTree(t, tc.mode, tc.tree)
			roots, err := checkedImportRoots(s)
			if err != nil || !slices.Equal(roots, tc.roots) {
				t.Fatalf("roots=%v err=%v", roots, err)
			}
		})
	}
}

func TestStagedImportRefusesStateOutsideTheMigratingUser(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
		tree []string
	}{
		{"a legacy operator agent", "pre", []string{"customers/chris/a", "agents/octogee-ops-chris/sessions/sessions.json"}},
		{"an opaque agent", "pre", []string{"customers/chris/a", "agents/discord-helper/agent/auth.json"}},
		{"a neutral route agent", "pre", []string{"customers/chris/a", "agents/octogee-unmatched-route/agent/auth.json"}},
		{"another user's workspace", "pre", []string{"customers/chris/a", "customers/other/secrets"}},
		{"another user's Git metadata", "pre", []string{"customers/chris/a", "git-metadata/bob/projects/app.git/index"}},
		{"another user's key", "keys", []string{"customer-keys/chris/k", "customer-keys/other/id_ed25519"}},
		{"pod-local keys in a pre-copy", "pre", []string{"customers/chris/a", "customer-keys/chris/id_ed25519"}},
		{"agent state in a key transfer", "keys", []string{"customer-keys/chris/k", "agents/octogee-chris-coach/a"}},
		{"an unknown top-level directory", "pre", []string{"customers/chris/a", "etc/openclaw.json"}},
		{"agent memory", "pre", []string{"customers/chris/a", "memory/octogee-chris-coach.sqlite"}},
		{"another user's agent", "pre", []string{"customers/chris/a", "agents/octogee-attacker-coach/sessions.json"}},
		{"another user's project agent", "pre", []string{"customers/chris/a", "agents/octogee-attacker-proj-cityscout-coach/sessions.json"}},
		{"a user whose name extends this one", "pre", []string{"customers/chris/a", "customers/chrisx/a"}},
		{"an agent named as a file", "pre", []string{"customers/chris/a", "agents/octogee-chris-coach"}},
		{"a file where the user directory belongs", "pre", []string{"customers/chris"}},
		{"a live agent database", "pre", []string{"customers/chris/state/openclaw-agent.sqlite-wal"}},
		{"no workspace in a pre-copy", "pre", []string{"git-metadata/chris/index"}},
		{"no key in a key transfer", "keys", []string{"customer-keys/"}},
		{"a final transfer", "final", []string{"customers/chris/a"}},
		{"a symbolic link", "pre", []string{"customers/chris/a", "customers/chris/link->/etc/passwd"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := stagedTree(t, tc.mode, tc.tree)
			if roots, err := checkedImportRoots(s); !errors.Is(err, errRefuseStage) {
				t.Fatalf("roots=%v err=%v", roots, err)
			}
		})
	}
}

func stagedTree(t *testing.T, mode string, tree []string) *rsyncImportSession {
	t.Helper()
	s := &rsyncImportSession{transferScope: transferScope{"mig-1", "chris", mode}, stage: t.TempDir()}
	for _, rel := range tree {
		path := filepath.Join(s.stage, filepath.FromSlash(strings.TrimSuffix(rel, "/")))
		if strings.HasSuffix(rel, "/") {
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
			continue
		}
		path, target, isLink := strings.Cut(path, "->")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if isLink {
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return s
}
