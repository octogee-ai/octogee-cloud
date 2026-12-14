//go:build workspace_contract

package internalroutes

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

// Driven by TestWorkspacePair in the platform API.
func TestWorkspaceBrokerClient(t *testing.T) {
	base := os.Getenv("WORKSPACE_FIXTURE_URL")
	if !strings.HasPrefix(base, "http://127.0.0.1:") {
		t.Fatal("requires the loopback workspace fixture")
	}
	token := filepath.Join(t.TempDir(), "projected")
	if err := os.WriteFile(token, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"OPENCLAW_RUNTIME_BROKER_URL": base, "WORKSPACE_COMMIT_PROOF_BROKER_URL": base, "GATEWAY_ID": "gw1", "OCTOGEE_API_SA_TOKEN_PATH": token, "OCTOGEE_SIDECAR_BROKER_TOKEN_PATH": token}
	getenv := func(k string) string { return env[k] }
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	authorize := workspace.DefaultGitAuthorizer(client, getenv)
	verify := DefaultVerifyCommitProof(client, getenv)
	for _, tc := range []struct{ project, kind string }{
		{"", "workspace"}, {"demo", "repository"}, {"blank", "unrecorded-project"}, {"checkpoint", "project-checkpoint"}, {"github", "github-checkout"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			var pid *string
			if tc.project != "" {
				pid = &tc.project
			}
			result, err := authorize(t.Context(), workspace.GitAuthRequest{GatewayID: "gw1", Authorization: "Bearer owner", Slug: "alice", ProjectSlug: pid, Lane: workspace.GitLane{Access: "read"}})
			if err != nil || result.Kind != "authorized" || result.Authorization == nil {
				t.Fatalf("authorization %+v %v", result, err)
			}
			repo := result.Authorization.Repository
			if repo.Kind != tc.kind || (repo.Kind == "repository" && (repo.ID == nil || *repo.ID != 71)) {
				t.Fatalf("repository %+v", repo)
			}
			target := CommitProofTarget{AgentID: "octogee-alice-coach", Slug: "alice", Project: pid}
			body, _ := json.Marshal(target)
			const ts = "1700000000000"
			mac := hmac.New(sha256.New, []byte("fixture-coach"))
			mac.Write([]byte("octogee-workspace-commit-v1\n" + ts + "\n/internal/workspace/commit\n" + string(body)))
			proof, ok, err := verify(t.Context(), target, ts, hex.EncodeToString(mac.Sum(nil)), string(body))
			if err != nil || !ok || !reflect.DeepEqual(proof, repo) {
				t.Fatalf("commit %+v ok=%v err=%v", proof, ok, err)
			}
		})
	}
}
