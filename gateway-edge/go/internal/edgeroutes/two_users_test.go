package edgeroutes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawcontrol"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

// TestEdgeOnAHomeSharedWithTheGateway is one step of the two-user test in
// vm-gateway-agent. That test runs it inside the edge's container, as the
// edge's user, on the home that the gateway wrote as the person's user.
func TestEdgeOnAHomeSharedWithTheGateway(t *testing.T) {
	step := os.Getenv("OCTOGEE_BUILDER_USERS")
	if step == "" {
		t.Skip("set by the two-user test in vm-gateway-agent")
	}
	ctx := t.Context()
	dir := os.Getenv("OPENCLAW_DIR")
	customers := filepath.Join(dir, "customers")
	checkout := filepath.Join(customers, "alice")
	t.Setenv("CUSTOMERS_DIR", customers)
	t.Setenv("GITEA_URL", "http://127.0.0.1:38127")

	// A config sync starts with the edge's lease in the gateway's folder.
	lease, held, err := openclawcontrol.AcquireSystemConfigMutationLease(dir, nil)
	if err != nil || !held {
		t.Fatalf("no lease on the system config: %v", err)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}

	git := workspace.NewWorkspaceGitHandler(workspace.GitHandlerDeps{
		LocalGatewayID: func() string { return "gw-1" },
		UsersRoot:      func() string { return customers },
		Authorize: func(_ context.Context, req workspace.GitAuthRequest) (workspace.GitAuthOutcome, error) {
			return workspace.GitAuthOutcome{Kind: "authorized", Authorization: &workspace.GitAuthorization{
				GatewayID: req.GatewayID, UID: "u-alice", Slug: req.Slug, ProjectSlug: req.ProjectSlug,
				CommitAuthor: workspace.CommitAuthor{Name: "Alice", Email: "alice@example.invalid"},
			}}, nil
		},
	}, func(*http.Request) string { return "gw-1" })
	call := func(method, target, body string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer caller-token")
		rec := httptest.NewRecorder()
		git.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, target, rec.Code, rec.Body)
		}
		return out
	}
	edit := "edge-" + step + ".md"
	if err := os.WriteFile(filepath.Join(checkout, edit), []byte("from the edge\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if status := fmt.Sprint(call("GET", "/git/status?slug=alice", "")); !strings.Contains(status, edit) {
		t.Fatalf("the workspace status does not show the edge's file: %s", status)
	}
	if out := call("POST", "/git/commit", `{"slug":"alice","message":"edge commit"}`); out["empty"] != false {
		t.Fatalf("the edge's commit: %v", out)
	}
	// The project's checkout is on the computer's scratch disk, mounted inside the home.
	call("GET", "/git/status?slug=alice&project=app", "")

	// The import arrives in the edge's own temporary folder and is merged into
	// the workspace checkout that the gateway made.
	source, sourceHead := importTestRepo(t, map[string]string{"imported-" + step + ".md": "imported"})
	head := gitForImportTest(t, checkout, "rev-parse", "HEAD")
	commit, _, err := applyImportRepository(ctx, importRepositoryOptions{
		SourceDir: source, SourceHead: sourceHead, TargetDir: checkout, DestinationHead: head,
		ImportID: strings.ReplaceAll(step, "-", "") + "import1", Slug: "alice", NoPush: true,
		StoreBlob: func(_ context.Context, _ string, body []byte, mime string) (map[string]any, error) {
			return testImportBlob(body, mime), nil
		},
		CleanupBlobs: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatalf("import into the workspace: %v\n%s", err, gitForImportTest(t, checkout, "status", "--porcelain", "--untracked-files=all"))
	}
	if got := gitForImportTest(t, checkout, "rev-parse", "HEAD"); got != commit {
		t.Fatalf("the workspace is at %s after the import of %s", got, commit)
	}
	if _, err := os.Stat(filepath.Join(checkout, "imported-"+step+".md")); err != nil {
		t.Fatal(err)
	}

	// The import replaced the workspace's files. The gateway's step edits and
	// removes this one.
	if err := os.WriteFile(filepath.Join(checkout, edit), []byte("from the edge\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// What the person's user may never read: the edge's own files.
	if err := os.WriteFile(filepath.Join(os.TempDir(), "edge-secret"), []byte("edge only\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The edge leaves a lease behind, as after a crash, and says it is alive.
	// The gateway's step takes the lease over and reads the sign of life, which
	// is only good for a few seconds.
	if _, held, err := openclawcontrol.AcquireSystemConfigMutationLease(dir, nil); err != nil || !held {
		t.Fatalf("no second lease on the system config: %v", err)
	}
	if err := openclawcontrol.PublishCapabilityOnce(nil, ""); err != nil {
		t.Fatal(err)
	}
}
