package internalroutes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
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
