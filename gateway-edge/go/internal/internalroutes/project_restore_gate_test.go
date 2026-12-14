package internalroutes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

func TestProjectSaveWaitsForItsRestore(t *testing.T) {
	const checkout = "0b7f2d4e-1c3a-4f5b-8d6e-9a0b1c2d3e4f"
	for _, tc := range []struct {
		name                                   string
		receipt, missingID, corruptID, changed bool
		wantSave                               bool
	}{
		{name: "missing checkout identity", receipt: true, missingID: true},
		{name: "invalid checkout identity", receipt: true, corruptID: true},
		{name: "changed manifest after restore", receipt: true, changed: true, wantSave: true},
		{name: "restore pending", receipt: false, wantSave: false},
		{name: "restore ready", receipt: true, wantSave: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			projects := filepath.Join(root, "alice", "projects")
			dir := filepath.Join(projects, "site")
			if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
			identity, _ := json.Marshal(map[string]any{"version": 1, "id": checkout})
			if tc.corruptID {
				identity = []byte("{}")
			}
			if !tc.missingID {
				if err := os.WriteFile(filepath.Join(dir, ".git", "octogee-checkout.json"), identity, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.changed {
				if err := os.MkdirAll(filepath.Join(dir, ".files"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, ".files", "manifest.json"), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.receipt {
				version, _ := json.Marshal([]any{checkout, nil})
				sum := sha256.Sum256(version)
				receipt, _ := json.Marshal(map[string]any{"version": 1, "slug": "alice", "project": "site", "checkout": checkout, "identity": hex.EncodeToString(sum[:])})
				if err := os.MkdirAll(filepath.Join(projects, workspace.ProjectStateDirectory), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(projects, workspace.ProjectStateDirectory, "site.json"), receipt, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			repoID := int64(41)
			var commits atomic.Int32
			svc := NewPersistenceService(ProjectPersistenceDeps{
				Getenv: func(string) string { return "" },
				ReadUser: func(_ context.Context, slug string) (PersistenceUser, error) {
					return PersistenceUser{UID: "u-alice", Slug: slug, GatewayID: "gw-1", Status: "complete", CheckpointEpoch: 2, CheckpointState: "serving",
						Projects: []PersistenceProject{{ProjectSlug: "site", GiteaRepoName: "site", GiteaRepoID: &repoID}}}, nil
				},
				ResolveProject: func(r, s, p string) (string, bool) { return filepath.Join(r, s, "projects", p), true },
				TrustedGitea:   func(string, string) bool { return true },
				CommitAndPush: func(context.Context, string, workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
					commits.Add(1)
					return workspace.CommitAndPushResult{Pushed: true, NothingToCommit: true, Commit: strings.Repeat("c", 40)}, nil
				},
			})
			_, err := svc.PersistUserProjects(context.Background(), root, "alice")
			if tc.corruptID {
				if err == nil || !strings.Contains(err.Error(), "invalid project checkout identity") || commits.Load() != 0 {
					t.Fatalf("corrupt identity lost its cause: err=%v commits=%d", err, commits.Load())
				}
				return
			}
			if tc.wantSave {
				if err != nil || commits.Load() != 1 {
					t.Fatalf("a restored project must save: err=%v commits=%d", err, commits.Load())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "project restore is incomplete: site") || commits.Load() != 0 {
				t.Fatalf("a project with a pending restore must not save: err=%v commits=%d", err, commits.Load())
			}
		})
	}
}
