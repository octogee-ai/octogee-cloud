package internalroutes

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

func TestCleanSharedAutosaveRetriesAnUnacknowledgedCheckpoint(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "alice", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	var recordCalls atomic.Int32
	var acknowledge atomic.Bool
	svc := NewPersistenceService(ProjectPersistenceDeps{
		Getenv: func(k string) string {
			switch k {
			case "GATEWAY_CLASS":
				return "shared"
			case "CUSTOMERS_DIR":
				return root
			}
			return ""
		},
		AuthMW: func(next http.Handler) http.Handler { return next },
		ReadUser: func(_ context.Context, slug string) (PersistenceUser, error) {
			return PersistenceUser{UID: "u-alice", Slug: slug, GatewayID: "gw-shared-1", Status: "complete", CheckpointEpoch: 1, CheckpointState: "serving"}, nil
		},
		ResolveUser:  func(r, s string) (string, bool) { return filepath.Join(r, s), true },
		TrustedGitea: func(_, repo string) bool { return repo == "workspace" },
		CommitAndPush: func(context.Context, string, workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
			return workspace.CommitAndPushResult{Pushed: true, NothingToCommit: true, Commit: strings.Repeat("a", 40)}, nil
		},
		RecordCheckpoint: func(context.Context, CheckpointRecordInput) error {
			recordCalls.Add(1)
			if acknowledge.Load() {
				return nil
			}
			return errors.New("Workspace checkpoint was not acknowledged: HTTP 503")
		},
	})
	h := NewProjectPersistenceHandler(svc)
	autosave := func() {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/flush", strings.NewReader(`{"slug":"alice","autosave":true}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("autosave: %d %s", rec.Code, rec.Body.String())
		}
	}

	autosave()
	acknowledge.Store(true)
	autosave()
	if got := recordCalls.Load(); got != 2 {
		t.Fatalf("an identical autosave after an unacknowledged checkpoint must record it again: records=%d", got)
	}
	autosave()
	if got := recordCalls.Load(); got != 2 {
		t.Fatalf("an identical autosave after an acknowledged checkpoint must be skipped: records=%d", got)
	}
}
