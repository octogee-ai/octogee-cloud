package provisioner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

func TestSharedRebuildFlush(t *testing.T) {
	// Serve Git's read-only HTTP discovery format. The real ls-remote must
	// address exactly this tenant's system_config, never the pod's local head.
	rev := strings.Repeat("b", 40)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("unexpected write %s", r.Method)
		}
		switch r.URL.Path {
		case "/alice/system_config.git/info/refs":
			fmt.Fprintf(w, "%s\trefs/heads/main\n", rev)
		case "/alice/system_config.git/HEAD":
			fmt.Fprintln(w, "ref: refs/heads/main")
		default:
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	root := t.TempDir()
	for _, slug := range []string{"alice", "bob"} {
		if err := os.MkdirAll(filepath.Join(root, "customers", slug), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(sysconfig.StatusPath(root), []byte(`{"acceptedCommit":"`+strings.Repeat("c", 40)+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "openclaw.json"), []byte(`{"agents":{"entries":{"octogee-alice-coach":{},"octogee-bob-coach":{}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	pub, key := testEd25519Pair(t)

	for _, tc := range []struct {
		slug, reason, fail string
		status             int
		commit             string
	}{
		{"alice", "shared-durable-rebuild", "", 200, rev},
		{"bob", "shared-durable-rebuild", "", 500, ""},
		{"alice", "shared-durable-rebuild", "files", 500, rev},
		{"alice", "shared-durable-rebuild", "blobs", 500, rev},
		{"alice", "migration-final", "", 200, ""},
	} {
		t.Run(tc.slug+"/"+tc.reason+"/"+tc.fail, func(t *testing.T) {
			step := func(name string) func(context.Context, string) error {
				return func(_ context.Context, slug string) error {
					if slug != tc.slug {
						t.Fatalf("%s: wrong user %s", name, slug)
					}
					if tc.fail == name {
						return errors.New("simulated failure")
					}
					return nil
				}
			}
			deps := FlushDeps{GatewayID: "shared-a", GatewayClass: "shared", OpenClawDir: root, Log: func(string) {},
				LookupEnv: func(key string) string {
					if key == "GITEA_URL" {
						return remote.URL
					}
					return ""
				},
				SyncPath:        func(context.Context, string) error { return nil },
				PersistProjects: step("files"), SyncBlobs: step("blobs"),
			}
			m := &MigrationHTTPState{PublicKey: pub, GatewayID: deps.GatewayID, FlushLocalState: CreateFleetControllerRequestedFlush(deps)}
			m.Lifecycle = NewLifecycleService(deps.GatewayID, deps.GatewayClass, root, false, "", nil, nil, NewRuntimeTracker(), deps.LookupEnv, nil)
			got := signedTransferCall(t, key)(m, "flush", map[string]any{"migrationId": "mig-test", "slug": tc.slug, "reason": tc.reason}, tc.status)
			commit, _ := got["systemConfigCommit"].(string)
			if got["ok"] != (tc.status == 200) || commit != tc.commit || got["workspaceCheckpoint"] != nil {
				t.Fatalf("unexpected Shared receipt: %v", got)
			}
		})
	}
}
