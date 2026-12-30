package internalroutes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

var (
	siteCommit      = strings.Repeat("c", 40)
	workspaceCommit = strings.Repeat("e", 40)
	manifestBlob    = strings.Repeat("f", 40)
)

type persistenceHarness struct {
	t        *testing.T
	root     string
	env      map[string]string
	svc      *PersistenceService
	h        http.Handler
	mu       sync.Mutex
	reads    int
	user     func(read int, slug string) PersistenceUser
	commit   func(dir string, opts workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError)
	saved    []string
	records  []CheckpointRecordInput
	divert   workspace.DivertResult
	wsReads  int
	wsCommit func(read int) (string, bool)
	headOK   bool
	blobsErr error
	manifest bool
}

func restoredProject(t *testing.T, root, slug, project string) string {
	t.Helper()
	const checkout = "0b7f2d4e-1c3a-4f5b-8d6e-9a0b1c2d3e4f"
	projects := filepath.Join(root, slug, "projects")
	dir := filepath.Join(projects, project)
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	identity, _ := json.Marshal(map[string]any{"version": 1, "id": checkout})
	if err := os.WriteFile(filepath.Join(dir, ".git", "octogee-checkout.json"), identity, 0o600); err != nil {
		t.Fatal(err)
	}
	version, _ := json.Marshal([]any{checkout, nil})
	sum := sha256.Sum256(version)
	receipt, _ := json.Marshal(map[string]any{"version": 1, "slug": slug, "project": project, "checkout": checkout, "identity": hex.EncodeToString(sum[:])})
	if err := os.MkdirAll(filepath.Join(projects, workspace.ProjectStateDirectory), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projects, workspace.ProjectStateDirectory, project+".json"), receipt, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func siteProject(enabled bool) PersistenceProject {
	id := int64(41)
	return PersistenceProject{ProjectSlug: "site", GiteaRepoName: "site", GiteaRepoID: &id, CheckoutEnabled: &enabled}
}

func newPersistenceHarness(t *testing.T, env map[string]string) *persistenceHarness {
	t.Helper()
	p := &persistenceHarness{t: t, root: t.TempDir(), env: env, headOK: true}
	for _, slug := range []string{"builder", "other"} {
		if err := os.MkdirAll(filepath.Join(p.root, slug, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		restoredProject(t, p.root, slug, "site")
	}
	p.env["CUSTOMERS_DIR"] = p.root
	p.user = func(_ int, slug string) PersistenceUser {
		return PersistenceUser{UID: "u-" + slug, Slug: slug, GatewayID: "gw-1", Status: "complete", CheckpointEpoch: 4, CheckpointState: "serving", Projects: []PersistenceProject{siteProject(true)}}
	}
	p.commit = func(string, workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
		return workspace.CommitAndPushResult{Committed: true, Pushed: true, Commit: siteCommit}, nil
	}
	p.wsCommit = func(int) (string, bool) { return workspaceCommit, true }
	p.svc = NewPersistenceService(ProjectPersistenceDeps{
		Getenv:           func(k string) string { return p.env[k] },
		AuthMW:           func(next http.Handler) http.Handler { return next },
		ClaimedOwnerSlug: func() string { return "builder" },
		ReadUser: func(_ context.Context, slug string) (PersistenceUser, error) {
			p.mu.Lock()
			p.reads++
			n := p.reads
			p.mu.Unlock()
			return p.user(n, slug), nil
		},
		ResolveProject: func(root, slug, project string) (string, bool) {
			dir := filepath.Join(root, slug, "projects", project)
			_, err := os.Stat(dir)
			return dir, err == nil
		},
		ResolveUser:  func(root, slug string) (string, bool) { return filepath.Join(root, slug), true },
		TrustedGitea: func(string, string) bool { return true },
		CommitAndPush: func(_ context.Context, dir string, opts workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
			if prep := opts.BeforeCommit(); prep.Err != nil {
				return workspace.CommitAndPushResult{}, prep.Err
			}
			res, gerr := p.commit(dir, opts)
			if gerr == nil && res.Committed {
				p.mu.Lock()
				p.saved = append(p.saved, dir)
				p.mu.Unlock()
			}
			return res, gerr
		},
		DivertBinaries: func(context.Context, string, workspace.BlobTarget, bool, []string) workspace.DivertResult {
			return p.divert
		},
		RecordCheckpoint: func(_ context.Context, in CheckpointRecordInput) error {
			p.mu.Lock()
			p.records = append(p.records, in)
			p.mu.Unlock()
			return nil
		},
		ReadWorkspaceCommit: func(context.Context, string) (string, bool) {
			p.mu.Lock()
			p.wsReads++
			n := p.wsReads
			p.mu.Unlock()
			return p.wsCommit(n)
		},
		VerifyProjectHead: func(context.Context, string, string, string) bool { return p.headOK },
		VerifyPinnedBlobs: func(context.Context, string, string, string) error { return p.blobsErr },
		Runner: func(_ context.Context, _ string, args []string, _ string, _ time.Duration) (string, *workspace.GitError) {
			switch {
			case args[0] == "ls-tree" && p.manifest:
				return "100644 blob " + manifestBlob + "\t.files/manifest.json\n", nil
			case args[0] == "ls-tree":
				return "", nil
			case args[0] == "cat-file":
				return `{"files":{}}`, nil
			}
			return "", &workspace.GitError{Code: workspace.ErrGitFailed}
		},
	})
	p.h = NewProjectPersistenceHandler(p.svc)
	return p
}

func isolatedBuilderEnv() map[string]string {
	return map[string]string{"GATEWAY_CLASS": "isolated", "GATEWAY_ID": "gw-1"}
}

func persistentBuilderEnv() map[string]string {
	env := isolatedBuilderEnv()
	env["GATEWAY_RUNTIME_KIND"] = "gce-vm"
	return env
}

func (p *persistenceHarness) post(ctx context.Context, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
	rec := httptest.NewRecorder()
	p.h.ServeHTTP(rec, req)
	return rec
}

func (p *persistenceHarness) savedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.saved)
}

func TestProjectPersistenceRefusesCallersOutsideItsOwnerAndRuntime(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		path string
		body string
		code int
	}{
		{"another owner on an isolated gateway", isolatedBuilderEnv(), "/flush", `{"slug":"other"}`, http.StatusForbidden},
		{"no owner on an isolated gateway", isolatedBuilderEnv(), "/flush", `{}`, http.StatusForbidden},
		{"an invalid owner on a shared gateway", map[string]string{"GATEWAY_CLASS": "shared"}, "/flush", `{"slug":"../builder"}`, http.StatusBadRequest},
		{"idle checks off a shared gateway", isolatedBuilderEnv(), "/idle", `{"slug":"builder"}`, http.StatusConflict},
		{"an invalid owner on an idle check", map[string]string{"GATEWAY_CLASS": "shared"}, "/idle", `{"slug":"../builder"}`, http.StatusBadRequest},
		{"a strict checkpoint off a persistent Builder", isolatedBuilderEnv(), "/checkpoint", `{"slug":"builder"}`, http.StatusConflict},
		{"a strict checkpoint on an ephemeral home", map[string]string{"GATEWAY_CLASS": "isolated", "GATEWAY_RUNTIME_KIND": "gce-vm", "GATEWAY_EPHEMERAL_HOME": "true"}, "/checkpoint", `{"slug":"builder"}`, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPersistenceHarness(t, tc.env)
			if rec := p.post(t.Context(), tc.path, tc.body); rec.Code != tc.code || p.reads != 0 || p.savedCount() != 0 {
				t.Fatalf("%d %s reads=%d saved=%d", rec.Code, rec.Body, p.reads, p.savedCount())
			}
		})
	}
}

func TestProjectFlushSavesOnlyEnabledActiveCheckouts(t *testing.T) {
	p := newPersistenceHarness(t, isolatedBuilderEnv())
	restoredProject(t, p.root, "builder", "paused")
	restoredProject(t, p.root, "builder", "orphan")
	restoredProject(t, p.root, "builder", "pending")
	off := false
	p.user = func(_ int, slug string) PersistenceUser {
		return PersistenceUser{UID: "u-builder", Slug: slug, GatewayID: "gw-1", CheckpointEpoch: 4, Projects: []PersistenceProject{
			siteProject(true),
			{ProjectSlug: "paused", GiteaRepoName: "paused", CheckoutEnabled: &off},
			{ProjectSlug: "pending", GiteaRepoName: "pending", ProvisioningState: "provisioning"},
		}}
	}
	rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`)
	if rec.Code != 200 || p.savedCount() != 1 || filepath.Base(p.saved[0]) != "site" || !strings.Contains(rec.Body.String(), `"projects":1`) {
		t.Fatalf("%d %s saved=%v", rec.Code, rec.Body, p.saved)
	}

	p.user = func(_ int, slug string) PersistenceUser {
		return PersistenceUser{UID: "u-builder", Slug: slug, GatewayID: "gw-1", CheckpointEpoch: 4, Projects: []PersistenceProject{{ProjectSlug: "missing", GiteaRepoName: "missing"}}}
	}
	if rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`); rec.Code != http.StatusServiceUnavailable || p.savedCount() != 1 {
		t.Fatalf("a missing enabled project: %d saved=%d", rec.Code, p.savedCount())
	}
}

func TestProjectFlushLogsInfoOnlyWhenChangesPersisted(t *testing.T) {
	var stdout, stderr bytes.Buffer
	p := newPersistenceHarness(t, isolatedBuilderEnv())
	p.svc.deps.Logger = logging.NewLoggerWithWriters("gateway-edge", logging.LevelInfo, &stdout, &stderr)

	// 0 projects: no-op pass must not emit INFO logs.
	p.user = func(_ int, slug string) PersistenceUser {
		return PersistenceUser{UID: "u-builder", Slug: slug, GatewayID: "gw-1", CheckpointEpoch: 4, Projects: nil}
	}
	if rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`); rec.Code != http.StatusOK {
		t.Fatalf("empty flush status=%d body=%s", rec.Code, rec.Body.String())
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("expected zero INFO logs for 0-project flush, got stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	// 1 clean project (nothing to commit): no-op pass must not emit INFO logs.
	p.user = func(_ int, slug string) PersistenceUser {
		return PersistenceUser{UID: "u-builder", Slug: slug, GatewayID: "gw-1", CheckpointEpoch: 4, Projects: []PersistenceProject{siteProject(true)}}
	}
	p.commit = func(string, workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
		return workspace.CommitAndPushResult{Committed: false, NothingToCommit: true, Pushed: true, Commit: siteCommit}, nil
	}
	if rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`); rec.Code != http.StatusOK {
		t.Fatalf("clean flush status=%d body=%s", rec.Code, rec.Body.String())
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("expected zero INFO logs for clean no-op flush, got stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	// 1 dirty project committed & pushed: must emit concise INFO log.
	p.commit = func(string, workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
		return workspace.CommitAndPushResult{Committed: true, Pushed: true, Commit: siteCommit}, nil
	}
	if rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`); rec.Code != http.StatusOK {
		t.Fatalf("dirty flush status=%d body=%s", rec.Code, rec.Body.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr on dirty flush: %q", stderr.String())
	}
	var row map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &row); err != nil {
		t.Fatalf("expected structured INFO log on dirty flush, got %q (%v)", stdout.String(), err)
	}
	if row["severity"] != "INFO" || row["slug"] != "builder" || row["projects"] != float64(1) || row["committed"] != float64(1) || row["pushed"] != float64(1) {
		t.Fatalf("unexpected dirty flush log row: %+v", row)
	}

	// Failed push after local commit followed by local HEAD reset to a commit already on remote
	// (RemoteUpdated=false) must NOT falsely log INFO as a push recovery.
	stdout.Reset()
	stderr.Reset()
	p.commit = func(string, workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
		return workspace.CommitAndPushResult{Committed: true, Pushed: false, PushError: "remote unavailable", Commit: siteCommit}, nil
	}
	if rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed push flush status=%d body=%s", rec.Code, rec.Body.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("expected zero INFO logs on failed push flush, got stdout=%q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	p.commit = func(string, workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
		return workspace.CommitAndPushResult{Committed: false, NothingToCommit: true, Pushed: true, RemoteUpdated: false, Commit: siteCommit}, nil
	}
	if rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`); rec.Code != http.StatusOK {
		t.Fatalf("reset-to-remote flush status=%d body=%s", rec.Code, rec.Body.String())
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("expected zero INFO logs when reset checkout already matched remote, got stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	// Clean retry that actually pushes an unpushed local commit (RemoteUpdated=true)
	// must emit INFO with committed=0, pushed=1.
	p.commit = func(string, workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
		return workspace.CommitAndPushResult{Committed: false, NothingToCommit: true, Pushed: true, RemoteUpdated: true, Commit: siteCommit}, nil
	}
	if rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`); rec.Code != http.StatusOK {
		t.Fatalf("retry push flush status=%d body=%s", rec.Code, rec.Body.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr on retry push flush: %q", stderr.String())
	}
	var retryRow map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &retryRow); err != nil {
		t.Fatalf("expected structured INFO log on push-recovery flush, got %q (%v)", stdout.String(), err)
	}
	if retryRow["severity"] != "INFO" || retryRow["slug"] != "builder" || retryRow["projects"] != float64(1) || retryRow["committed"] != float64(0) || retryRow["pushed"] != float64(1) {
		t.Fatalf("unexpected push-recovery flush log row: %+v", retryRow)
	}

	// Multi-project partial failure: project 1 commits & pushes, project 2 fails push.
	// Project 1's durable push must still be logged at INFO, and on retry only project 2's
	// recovered push is logged at INFO.
	restoredProject(t, p.root, "builder", "docs")
	docsID := int64(42)
	enabled := true
	p.user = func(_ int, slug string) PersistenceUser {
		return PersistenceUser{UID: "u-builder", Slug: slug, GatewayID: "gw-1", CheckpointEpoch: 4, Projects: []PersistenceProject{
			siteProject(true),
			{ProjectSlug: "docs", GiteaRepoName: "docs", GiteaRepoID: &docsID, CheckoutEnabled: &enabled},
		}}
	}
	stdout.Reset()
	stderr.Reset()
	var succeededProj, failedProj string
	p.commit = func(dir string, _ workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
		base := filepath.Base(dir)
		if succeededProj == "" {
			succeededProj = base
			return workspace.CommitAndPushResult{Committed: true, Pushed: true, RemoteUpdated: true, Commit: siteCommit}, nil
		}
		failedProj = base
		return workspace.CommitAndPushResult{Committed: true, Pushed: false, PushError: "remote unavailable", Commit: siteCommit}, nil
	}
	if rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("partial-failure flush status=%d body=%s", rec.Code, rec.Body.String())
	}
	var partialRow map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &partialRow); err != nil {
		t.Fatalf("expected INFO log for project %s pushed before project %s failed, got stdout=%q (%v)", succeededProj, failedProj, stdout.String(), err)
	}
	if partialRow["severity"] != "INFO" || partialRow["committed"] != float64(1) || partialRow["pushed"] != float64(1) || partialRow["partial"] != true {
		t.Fatalf("unexpected partial-failure INFO log row: %+v", partialRow)
	}

	stdout.Reset()
	stderr.Reset()
	p.commit = func(dir string, _ workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
		if filepath.Base(dir) == failedProj {
			return workspace.CommitAndPushResult{Committed: false, NothingToCommit: true, Pushed: true, RemoteUpdated: true, Commit: siteCommit}, nil
		}
		return workspace.CommitAndPushResult{Committed: false, NothingToCommit: true, Pushed: true, RemoteUpdated: false, Commit: siteCommit}, nil
	}
	if rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`); rec.Code != http.StatusOK {
		t.Fatalf("partial-failure retry status=%d body=%s", rec.Code, rec.Body.String())
	}
	var recoveryRow map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &recoveryRow); err != nil {
		t.Fatalf("expected INFO log on retry pushing %s, got stdout=%q (%v)", failedProj, stdout.String(), err)
	}
	if recoveryRow["severity"] != "INFO" || recoveryRow["committed"] != float64(0) || recoveryRow["pushed"] != float64(1) {
		t.Fatalf("unexpected retry recovery INFO log row: %+v", recoveryRow)
	}

	// Post-push authority change after a successful project commit+push must still record
	// the durable push in the partial INFO log.
	stdout.Reset()
	stderr.Reset()
	pushedOnce := false
	p.user = func(_ int, slug string) PersistenceUser {
		return PersistenceUser{UID: "u-builder", Slug: slug, GatewayID: "gw-1", CheckpointEpoch: 4, Projects: []PersistenceProject{
			siteProject(!pushedOnce),
		}}
	}
	p.commit = func(string, workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
		pushedOnce = true
		return workspace.CommitAndPushResult{Committed: true, Pushed: true, RemoteUpdated: true, Commit: siteCommit}, nil
	}
	if rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("post-push authority-change flush status=%d body=%s", rec.Code, rec.Body.String())
	}
	var postPushRow map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &postPushRow); err != nil {
		t.Fatalf("expected partial INFO log after post-push authority change, got stdout=%q (%v)", stdout.String(), err)
	}
	if postPushRow["severity"] != "INFO" || postPushRow["committed"] != float64(1) || postPushRow["pushed"] != float64(1) || postPushRow["partial"] != true {
		t.Fatalf("unexpected post-push authority-change INFO log row: %+v", postPushRow)
	}
}

func TestProjectFlushRechecksAuthorityAroundTheCommit(t *testing.T) {
	t.Run("the owner turns the checkout off before the commit", func(t *testing.T) {
		p := newPersistenceHarness(t, isolatedBuilderEnv())
		p.user = func(read int, slug string) PersistenceUser {
			return PersistenceUser{UID: "u-builder", Slug: slug, GatewayID: "gw-1", CheckpointEpoch: 4, Projects: []PersistenceProject{siteProject(read <= 2)}}
		}
		if rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`); rec.Code != http.StatusServiceUnavailable || p.savedCount() != 0 {
			t.Fatalf("%d saved=%d", rec.Code, p.savedCount())
		}
	})
	for _, tc := range []struct {
		name   string
		change func(*PersistenceUser)
	}{
		{"the project repository is replaced", func(u *PersistenceUser) { id := int64(42); u.Projects[0].GiteaRepoID = &id }},
		{"the assignment epoch moves", func(u *PersistenceUser) { u.CheckpointEpoch = 5 }},
		{"the user moves to another gateway", func(u *PersistenceUser) { u.GatewayID = "gw-2" }},
	} {
		t.Run(tc.name+" during the save", func(t *testing.T) {
			p := newPersistenceHarness(t, persistentBuilderEnv())
			pushed := false
			p.commit = func(string, workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
				pushed = true
				return workspace.CommitAndPushResult{Committed: true, Pushed: true, Commit: siteCommit}, nil
			}
			p.user = func(_ int, slug string) PersistenceUser {
				u := PersistenceUser{UID: "u-builder", Slug: slug, GatewayID: "gw-1", CheckpointEpoch: 4, Projects: []PersistenceProject{siteProject(true)}}
				if pushed {
					tc.change(&u)
				}
				return u
			}
			if rec := p.post(t.Context(), "/checkpoint", `{"slug":"builder"}`); rec.Code != http.StatusServiceUnavailable || len(p.records) != 0 {
				t.Fatalf("%d records=%v", rec.Code, p.records)
			}
		})
	}
}

func TestProjectFlushAcknowledgesOnlyAConfirmedRemoteSave(t *testing.T) {
	for _, tc := range []struct {
		name   string
		divert workspace.DivertResult
		commit func(string, workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError)
	}{
		{"binary storage fails", workspace.DivertResult{Failures: []string{"logo.png"}, FailedPaths: []string{"logo.png"}}, nil},
		{"the push fails", workspace.DivertResult{}, func(string, workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
			return workspace.CommitAndPushResult{Committed: true, Pushed: false, PushError: "remote unavailable", Commit: siteCommit}, nil
		}},
		{"the push is unconfirmed", workspace.DivertResult{}, func(string, workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
			return workspace.CommitAndPushResult{Committed: true, Commit: siteCommit}, nil
		}},
		{"the checkout belongs to another repository", workspace.DivertResult{}, func(_ string, opts workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
			if opts.Repository.Kind != "repository" || opts.Repository.ID == nil || *opts.Repository.ID != 41 {
				t.Errorf("saved against %+v", opts.Repository)
			}
			return workspace.CommitAndPushResult{}, &workspace.GitError{Code: workspace.ErrRepoMismatch}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPersistenceHarness(t, isolatedBuilderEnv())
			p.divert = tc.divert
			if tc.commit != nil {
				p.commit = tc.commit
			}
			if rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`); rec.Code != http.StatusServiceUnavailable || (tc.commit == nil && p.savedCount() != 0) {
				t.Fatalf("%d %s saved=%d", rec.Code, rec.Body, p.savedCount())
			}
		})
	}
}

func TestBuilderCheckpointPublishesOnlyAVerifiedRevisionAtTheExactEpoch(t *testing.T) {
	t.Run("a verified save records every revision at the epoch", func(t *testing.T) {
		p := newPersistenceHarness(t, persistentBuilderEnv())
		p.manifest = true
		rec := p.post(t.Context(), "/checkpoint", `{"slug":"builder"}`)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"workspaceCheckpoint":true`) || len(p.records) != 1 {
			t.Fatalf("%d %s records=%v", rec.Code, rec.Body, p.records)
		}
		got := p.records[0]
		if got.UID != "u-builder" || got.GatewayID != "gw-1" || got.AssignmentEpoch != 4 || len(got.Commits) != 2 || got.Commits["site"] != siteCommit || got.Commits["workspace"] != workspaceCommit {
			t.Fatalf("recorded %+v", got)
		}
	})
	for _, tc := range []struct {
		name  string
		setup func(*persistenceHarness)
	}{
		{"the workspace has unpushed changes", func(p *persistenceHarness) { p.wsCommit = func(int) (string, bool) { return "", false } }},
		{"the workspace moves during verification", func(p *persistenceHarness) {
			p.wsCommit = func(n int) (string, bool) {
				if n > 1 {
					return strings.Repeat("d", 40), true
				}
				return workspaceCommit, true
			}
		}},
		{"a project head moves during verification", func(p *persistenceHarness) { p.headOK = false }},
		{"a pinned binary does not match its stored object", func(p *persistenceHarness) {
			p.manifest = true
			p.blobsErr = errors.New("stored object differs")
		}},
		{"the project checkout is not the canonical repository", func(p *persistenceHarness) {
			p.svc.deps.TrustedGitea = func(string, string) bool { return false }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPersistenceHarness(t, persistentBuilderEnv())
			tc.setup(p)
			if rec := p.post(t.Context(), "/checkpoint", `{"slug":"builder"}`); rec.Code != http.StatusServiceUnavailable || len(p.records) != 0 {
				t.Fatalf("%d %s records=%v", rec.Code, rec.Body, p.records)
			}
		})
	}
	t.Run("an ordinary flush keeps the project save without publishing a dirty workspace", func(t *testing.T) {
		p := newPersistenceHarness(t, persistentBuilderEnv())
		p.wsCommit = func(int) (string, bool) { return "", false }
		if rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`); rec.Code != 200 || p.savedCount() != 1 || len(p.records) != 0 {
			t.Fatalf("%d saved=%d records=%v", rec.Code, p.savedCount(), p.records)
		}
	})
}

func TestProjectSavesOfOneOwnerRunOneAtATime(t *testing.T) {
	p := newPersistenceHarness(t, isolatedBuilderEnv())
	var active, maxActive atomic.Int32
	entered := make(chan string, 4)
	release := make(chan struct{})
	p.commit = func(dir string, _ workspace.CommitAndPushOptions) (workspace.CommitAndPushResult, *workspace.GitError) {
		n := active.Add(1)
		defer active.Add(-1)
		for {
			m := maxActive.Load()
			if n <= m || maxActive.CompareAndSwap(m, n) {
				break
			}
		}
		owner := filepath.Base(filepath.Dir(filepath.Dir(dir)))
		entered <- owner
		if owner == "builder" {
			<-release
		}
		return workspace.CommitAndPushResult{Committed: true, Pushed: true, Commit: siteCommit}, nil
	}

	first := make(chan int, 1)
	go func() { first <- p.post(context.Background(), "/flush", `{"slug":"builder"}`).Code }()
	if owner := <-entered; owner != "builder" {
		t.Fatalf("first save entered for %s", owner)
	}

	if _, err := p.svc.PersistUserProjects(t.Context(), p.root, "other"); err != nil || <-entered != "other" {
		t.Fatalf("an independent owner waited behind a blocked save: %v", err)
	}

	abandoned, cancel := context.WithCancel(context.Background())
	queued := make(chan int, 1)
	activeTail := queueTail(p.svc, p.root, "builder")
	go func() { queued <- p.post(abandoned, "/flush", `{"slug":"builder"}`).Code }()
	queuedTail := waitForQueuedBehind(t, p.svc, p.root, "builder", activeTail)
	successor := make(chan int, 1)
	go func() { successor <- p.post(context.Background(), "/flush", `{"slug":"builder"}`).Code }()
	waitForQueuedBehind(t, p.svc, p.root, "builder", queuedTail)
	cancel()
	if code := <-queued; code != http.StatusServiceUnavailable {
		t.Fatalf("abandoned queued save: %d", code)
	}
	select {
	case owner := <-entered:
		t.Fatalf("a successor's save for %s passed the still-active writer", owner)
	case <-time.After(200 * time.Millisecond):
	}

	close(release)
	if code := <-first; code != 200 {
		t.Fatalf("first save: %d", code)
	}
	if code := <-successor; code != 200 {
		t.Fatalf("successor save: %d", code)
	}
	if maxActive.Load() > 2 {
		t.Fatalf("%d saves ran at once", maxActive.Load())
	}
}

func queueTail(svc *PersistenceService, root, slug string) chan struct{} {
	svc.queueMu.Lock()
	defer svc.queueMu.Unlock()
	return svc.tails[filepath.Clean(filepath.Join(root, slug))]
}

func waitForQueuedBehind(t *testing.T, svc *PersistenceService, root, slug string, tail chan struct{}) chan struct{} {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if next := queueTail(svc, root, slug); next != nil && next != tail {
			return next
		}
	}
	t.Fatal("the save never queued")
	return nil
}

type brokerRoundTrip func(*http.Request) (*http.Response, error)

func (f brokerRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProjectFlushAdmitsOnlyTheCanonicallyAssignedReadyOwner(t *testing.T) {
	for _, tc := range []struct {
		name     string
		uid      string
		snapshot func(*PersistenceUser)
		roster   func(read int) []map[string]any
		code     int
	}{
		{name: "the canonical serving owner", code: 200},
		{name: "a quiescing owner", roster: func(int) []map[string]any {
			return []map[string]any{{"uid": "u-builder", "epoch": 4, "state": "quiescing"}}
		}, code: 200},
		{name: "an owner without a user record", uid: "-", code: 503},
		{name: "a snapshot of another user", snapshot: func(u *PersistenceUser) { u.UID = "u-other" }, code: 503},
		{name: "a snapshot on another gateway", snapshot: func(u *PersistenceUser) { u.GatewayID = "gw-2" }, code: 503},
		{name: "a user still provisioning", snapshot: func(u *PersistenceUser) { u.Status = "provisioning" }, code: 503},
		{name: "a missing assignment", roster: func(int) []map[string]any { return nil }, code: 503},
		{name: "a migrating assignment", roster: func(int) []map[string]any {
			return []map[string]any{{"uid": "u-builder", "epoch": 4, "state": "migrating"}}
		}, code: 503},
		{name: "two assignments", roster: func(int) []map[string]any {
			return []map[string]any{{"uid": "u-builder", "epoch": 4, "state": "serving"}, {"uid": "u-builder", "epoch": 5, "state": "serving"}}
		}, code: 503},
		{name: "an epoch that moves during the save", roster: func(read int) []map[string]any {
			return []map[string]any{{"uid": "u-builder", "epoch": 4 + read/2, "state": "serving"}}
		}, code: 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPersistenceHarness(t, isolatedBuilderEnv())
			token := filepath.Join(t.TempDir(), "credential")
			if err := os.WriteFile(token, []byte("gateway-credential"), 0o600); err != nil {
				t.Fatal(err)
			}
			p.env["FLEET_BROKER_URL"] = "http://octogee-api.octogee.svc.cluster.local:3001"
			p.env["OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH"] = token
			var rosterReads int
			p.svc.deps.ReadUser = p.svc.defaultReadUser
			p.svc.deps.Client = &http.Client{Transport: brokerRoundTrip(func(r *http.Request) (*http.Response, error) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["gatewayId"] != "gw-1" || r.Header.Get(auth.GatewayCredentialTokenHeader) != "gateway-credential" {
					t.Errorf("%s without the gateway's identity: %v", r.URL.Path, body)
				}
				var out any
				switch r.URL.Path {
				case "/internal/fleet/uid-for-slug":
					if tc.uid == "-" {
						return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
					}
					out = map[string]any{"uid": "u-builder"}
				case "/internal/fleet/user-snapshot":
					u := PersistenceUser{UID: "u-builder", Slug: "builder", GatewayID: "gw-1", Status: "complete", Projects: []PersistenceProject{siteProject(true)}}
					if tc.snapshot != nil {
						tc.snapshot(&u)
					}
					out = map[string]any{"user": u}
				case "/internal/fleet/assignment-roster":
					rosterReads++
					rows := []map[string]any{{"uid": "u-builder", "epoch": 4, "state": "serving"}}
					if tc.roster != nil {
						rows = tc.roster(rosterReads)
					}
					out = map[string]any{"assignments": rows}
				default:
					t.Errorf("unexpected broker call %s", r.URL.Path)
				}
				raw, _ := json.Marshal(out)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
			})}
			rec := p.post(t.Context(), "/flush", `{"slug":"builder"}`)
			wantSaved := 0
			if tc.code == 200 {
				wantSaved = 1
			}
			if rec.Code != tc.code || p.savedCount() != wantSaved {
				t.Fatalf("%d %s saved=%d", rec.Code, rec.Body, p.savedCount())
			}
		})
	}
}

func TestDefaultReadUserCachesSlugUIDAndEvictsOnFailure(t *testing.T) {
	p := newPersistenceHarness(t, map[string]string{"GATEWAY_CLASS": "shared", "GATEWAY_ID": "gw-1"})
	token := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(token, []byte("gateway-credential"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.env["FLEET_BROKER_URL"] = "http://octogee-api.octogee.svc.cluster.local:3001"
	p.env["OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH"] = token

	var uidLookups, snapshotCalls, rosterCalls atomic.Int32
	var activeUID atomic.Value
	activeUID.Store("u-builder-1")
	p.svc.deps.Client = &http.Client{Transport: brokerRoundTrip(func(r *http.Request) (*http.Response, error) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		curUID := activeUID.Load().(string)
		var out any
		switch r.URL.Path {
		case "/internal/fleet/uid-for-slug":
			uidLookups.Add(1)
			out = map[string]any{"uid": curUID}
		case "/internal/fleet/user-snapshot":
			snapshotCalls.Add(1)
			if body["uid"] != curUID {
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}
			out = map[string]any{"user": PersistenceUser{
				UID: curUID, Slug: "builder", GatewayID: "gw-1", Status: "complete",
			}}
		case "/internal/fleet/assignment-roster":
			rosterCalls.Add(1)
			out = map[string]any{"assignments": []map[string]any{
				{"uid": curUID, "epoch": 4, "state": "serving"},
			}}
		default:
			t.Errorf("unexpected broker call %s", r.URL.Path)
		}
		raw, _ := json.Marshal(out)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	})}

	if _, err := p.svc.defaultReadUser(t.Context(), "builder"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.svc.defaultReadUser(t.Context(), "builder"); err != nil {
		t.Fatal(err)
	}
	if uidLookups.Load() != 1 || snapshotCalls.Load() != 2 || rosterCalls.Load() != 2 {
		t.Fatalf("expected cached uid-for-slug across calls: uidLookups=%d snapshots=%d rosters=%d", uidLookups.Load(), snapshotCalls.Load(), rosterCalls.Load())
	}

	// Simulate the slug moving to a new UID; the stale cache entry must be evicted and re-resolved.
	activeUID.Store("u-builder-2")
	u, err := p.svc.defaultReadUser(t.Context(), "builder")
	if err != nil || u.UID != "u-builder-2" || uidLookups.Load() != 2 {
		t.Fatalf("expected cache eviction and re-lookup: uid=%q err=%v uidLookups=%d", u.UID, err, uidLookups.Load())
	}
}

func TestDefaultReadUserReresolvesCachedUIDMissingFromRoster(t *testing.T) {
	for name, staleRosterReads := range map[string]int32{
		"roster already names the new owner":           0,
		"roster names the new owner only on the retry": 1,
	} {
		t.Run(name, func(t *testing.T) {
			p := newPersistenceHarness(t, map[string]string{"GATEWAY_CLASS": "shared", "GATEWAY_ID": "gw-1"})
			token := filepath.Join(t.TempDir(), "credential")
			if err := os.WriteFile(token, []byte("gateway-credential"), 0o600); err != nil {
				t.Fatal(err)
			}
			p.env["FLEET_BROKER_URL"] = "http://octogee-api.octogee.svc.cluster.local:3001"
			p.env["OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH"] = token

			var assignedUID atomic.Value
			assignedUID.Store("u-builder-1")
			var staleReads atomic.Int32
			p.svc.deps.Client = &http.Client{Transport: brokerRoundTrip(func(r *http.Request) (*http.Response, error) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				var out any
				switch r.URL.Path {
				case "/internal/fleet/uid-for-slug":
					out = map[string]any{"uid": assignedUID.Load()}
				case "/internal/fleet/user-snapshot":
					out = map[string]any{"user": PersistenceUser{
						UID: body["uid"].(string), Slug: "builder", GatewayID: "gw-1", Status: "complete",
					}}
				case "/internal/fleet/assignment-roster":
					row := map[string]any{"uid": assignedUID.Load(), "epoch": 7, "state": "serving"}
					if staleReads.Add(-1) >= 0 {
						row = map[string]any{"uid": "u-builder-1", "epoch": 6, "state": "released"}
					}
					out = map[string]any{"assignments": []map[string]any{row}}
				default:
					t.Errorf("unexpected broker call %s", r.URL.Path)
				}
				raw, _ := json.Marshal(out)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
			})}

			if _, err := p.svc.defaultReadUser(t.Context(), "builder"); err != nil {
				t.Fatal(err)
			}
			assignedUID.Store("u-builder-2")
			staleReads.Store(staleRosterReads)
			u, err := p.svc.defaultReadUser(t.Context(), "builder")
			if err != nil || u.UID != "u-builder-2" || u.CheckpointEpoch != 7 {
				t.Fatalf("expected the reassigned owner on the first call after reassignment: uid=%q epoch=%d err=%v", u.UID, u.CheckpointEpoch, err)
			}
		})
	}
}

func TestCleanSharedAutosaveSkipsRemoteLsRemoteAfterAck(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(t.TempDir(), "workspace.git")
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		if dir != "" {
			cmd.Dir = dir
		}
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.invalid",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("", "init", "--bare", "--initial-branch=main", remote)
	ws := filepath.Join(root, "alice")
	run("", "clone", remote, ws)
	run(ws, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(ws, "add", "README.md")
	run(ws, "commit", "-m", "init")
	run(ws, "push", "-u", "origin", "main")

	var lsRemoteCalls, recordCalls atomic.Int32
	var epoch atomic.Int64
	epoch.Store(1)
	svc := NewPersistenceService(ProjectPersistenceDeps{
		Getenv: func(k string) string {
			switch k {
			case "GATEWAY_CLASS":
				return "shared"
			case "CUSTOMERS_DIR":
				return root
			default:
				return ""
			}
		},
		AuthMW: func(next http.Handler) http.Handler { return next },
		Runner: func(ctx context.Context, cwd string, args []string, _ string, _ time.Duration) (string, *workspace.GitError) {
			if len(args) > 0 && args[0] == "ls-remote" {
				lsRemoteCalls.Add(1)
			}
			cmd := exec.CommandContext(ctx, "git", args...)
			cmd.Dir = cwd
			cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
			out, err := cmd.Output()
			if err != nil {
				return "", &workspace.GitError{Code: workspace.ErrGitFailed, Cwd: cwd}
			}
			return string(out), nil
		},
		ReadUser: func(_ context.Context, slug string) (PersistenceUser, error) {
			return PersistenceUser{
				UID: "u-alice", Slug: slug, GatewayID: "gw-shared-1", Status: "complete",
				CheckpointEpoch: epoch.Load(), CheckpointState: "serving",
			}, nil
		},
		ResolveUser:  func(r, s string) (string, bool) { return filepath.Join(r, s), true },
		TrustedGitea: func(_, repo string) bool { return repo == "workspace" },
		RecordCheckpoint: func(context.Context, CheckpointRecordInput) error {
			recordCalls.Add(1)
			return nil
		},
	})
	h := NewProjectPersistenceHandler(svc)
	flush := func(body string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/flush", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("flush %s: %d %s", body, rec.Code, rec.Body.String())
		}
	}

	// First autosave verifies remote via ls-remote and records checkpoint.
	flush(`{"slug":"alice","autosave":true}`)
	if lsRemoteCalls.Load() != 1 || recordCalls.Load() != 1 {
		t.Fatalf("first autosave: lsRemote=%d records=%d", lsRemoteCalls.Load(), recordCalls.Load())
	}

	// Subsequent clean autosaves at the same epoch skip ls-remote and checkpoint RPC.
	flush(`{"slug":"alice","autosave":true}`)
	flush(`{"slug":"alice","autosave":true}`)
	if lsRemoteCalls.Load() != 1 || recordCalls.Load() != 1 {
		t.Fatalf("idle clean autosaves must skip ls-remote: lsRemote=%d records=%d", lsRemoteCalls.Load(), recordCalls.Load())
	}

	// After the verification interval lapses, one autosave re-verifies with ls-remote
	// and refreshes verifiedAt so the following tick skips ls-remote again.
	sigKey := filepath.Clean(filepath.Join(root, "alice"))
	svc.sigMu.Lock()
	st := svc.lastAutosave[sigKey]
	st.verifiedAt = time.Now().Add(-(autosaveRemoteVerifyInterval + time.Minute))
	svc.lastAutosave[sigKey] = st
	svc.sigMu.Unlock()
	flush(`{"slug":"alice","autosave":true}`)
	if lsRemoteCalls.Load() != 2 || recordCalls.Load() != 1 {
		t.Fatalf("expired verification window must re-verify remote once without rewriting checkpoint: lsRemote=%d records=%d", lsRemoteCalls.Load(), recordCalls.Load())
	}
	flush(`{"slug":"alice","autosave":true}`)
	if lsRemoteCalls.Load() != 2 || recordCalls.Load() != 1 {
		t.Fatalf("refreshed verification window must skip ls-remote again: lsRemote=%d records=%d", lsRemoteCalls.Load(), recordCalls.Load())
	}

	// Explicit non-autosave flush still verifies with remote and records checkpoint.
	flush(`{"slug":"alice","autosave":false}`)
	if lsRemoteCalls.Load() != 3 || recordCalls.Load() != 2 {
		t.Fatalf("explicit flush must still hit remote: lsRemote=%d records=%d", lsRemoteCalls.Load(), recordCalls.Load())
	}

	// Epoch bump bypasses the skip and re-verifies remote.
	epoch.Store(2)
	flush(`{"slug":"alice","autosave":true}`)
	if lsRemoteCalls.Load() != 4 || recordCalls.Load() != 3 {
		t.Fatalf("epoch change must re-verify remote: lsRemote=%d records=%d", lsRemoteCalls.Load(), recordCalls.Load())
	}
}
