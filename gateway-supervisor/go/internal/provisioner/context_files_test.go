package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacelease"
)

func setupContextWorkspace(t *testing.T, slug string, files map[string]string) (openclawDir, customersDir, customerDir string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	customersDir = filepath.Join(root, "customers")
	customerDir = filepath.Join(customersDir, slug)
	metaDir := filepath.Join(root, "git-metadata", slug, "workspace.git")
	for _, d := range []string{customerDir, metaDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(customerDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root, customersDir, customerDir
}

func assertPersonalFilesIntact(t *testing.T, customerDir string, expected map[string]string) {
	t.Helper()
	for name, want := range expected {
		got, err := os.ReadFile(filepath.Join(customerDir, name))
		if err != nil {
			t.Fatalf("personal file %s missing or unreadable: %v", name, err)
		}
		if string(got) != want {
			t.Fatalf("personal file %s modified: got %q, want %q", name, string(got), want)
		}
	}
}

func TestApplyContextFilePolicyRemovesBootstrapAndPreservesPersonalFiles(t *testing.T) {
	personal := map[string]string{
		"SOUL.md":     "personal soul\n",
		"USER.md":     "personal user\n",
		"MEMORY.md":   "personal memory\n",
		"IDENTITY.md": "personal identity\n",
		"BRIEF.md":    "personal brief\n",
	}
	seed := map[string]string{"BOOTSTRAP.md": "transient onboarding\n"}
	for k, v := range personal {
		seed[k] = v
	}
	_, customersDir, customerDir := setupContextWorkspace(t, "alice", seed)

	var logs []string
	policy := map[string]any{
		"templateKey":  "free",
		"removedFiles": []any{"BOOTSTRAP.md", "BOOTSTRAP.md"},
	}
	removed, err := applyContextFilePolicy(customersDir, "alice", policy, func(m string) { logs = append(logs, m) })
	if err != nil {
		t.Fatalf("applyContextFilePolicy failed: %v", err)
	}
	if !slices.Equal(removed, []string{"BOOTSTRAP.md"}) {
		t.Fatalf("removed = %v, want [BOOTSTRAP.md]", removed)
	}
	if _, err := os.Lstat(filepath.Join(customerDir, "BOOTSTRAP.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("BOOTSTRAP.md still exists: err=%v", err)
	}
	assertPersonalFilesIntact(t, customerDir, personal)
	if len(logs) != 1 || !strings.Contains(logs[0], "removed BOOTSTRAP.md") {
		t.Fatalf("unexpected logs: %v", logs)
	}

	// Idempotent when already absent.
	logs = nil
	removed, err = applyContextFilePolicy(customersDir, "alice", policy, func(m string) { logs = append(logs, m) })
	if err != nil {
		t.Fatalf("idempotent applyContextFilePolicy failed: %v", err)
	}
	if len(removed) != 0 || len(logs) != 0 {
		t.Fatalf("expected no-op on second run, got removed=%v logs=%v", removed, logs)
	}
	assertPersonalFilesIntact(t, customerDir, personal)
}

func TestApplyContextFilePolicyNoOpWhenNilOrEmpty(t *testing.T) {
	// Even without workspace git metadata, nil or empty removedFiles is a no-op.
	root := t.TempDir()
	customersDir := filepath.Join(root, "customers")
	for _, policy := range []any{
		nil,
		map[string]any{"templateKey": "default"},
		map[string]any{"templateKey": "default", "removedFiles": nil},
		map[string]any{"templateKey": "default", "removedFiles": []any{}},
		map[string]any{"templateKey": "default", "removedFiles": []string{}},
	} {
		removed, err := applyContextFilePolicy(customersDir, "alice", policy, nil)
		if err != nil || len(removed) != 0 {
			t.Fatalf("policy=%#v: got removed=%v err=%v", policy, removed, err)
		}
	}
}

func TestApplyContextFilePolicyRefusesPersonalAndNonAllowlistedFiles(t *testing.T) {
	personal := map[string]string{
		"SOUL.md":     "soul\n",
		"USER.md":     "user\n",
		"MEMORY.md":   "memory\n",
		"IDENTITY.md": "identity\n",
		"BRIEF.md":    "brief\n",
	}
	seed := map[string]string{
		"AGENTS.md":    "agents\n",
		"TOOLS.md":     "tools\n",
		"HEARTBEAT.md": "heartbeat\n",
		"BOOTSTRAP.md": "bootstrap\n",
	}
	for k, v := range personal {
		seed[k] = v
	}
	_, customersDir, customerDir := setupContextWorkspace(t, "alice", seed)

	for _, tc := range []struct {
		name    string
		file    string
		wantErr string
	}{
		{"SOUL.md", "SOUL.md", "user-owned"},
		{"USER.md", "USER.md", "user-owned"},
		{"MEMORY.md", "MEMORY.md", "user-owned"},
		{"IDENTITY.md", "IDENTITY.md", "user-owned"},
		{"BRIEF.md", "BRIEF.md", "user-owned"},
		{"case variant soul.md", "soul.md", "user-owned"},
		{"case variant user.md", "user.md", "user-owned"},
		{"case variant bootstrap.md", "bootstrap.md", "non-allowlisted"},
		{"AGENTS.md", "AGENTS.md", "non-allowlisted"},
		{"TOOLS.md", "TOOLS.md", "non-allowlisted"},
		{"HEARTBEAT.md", "HEARTBEAT.md", "non-allowlisted"},
		{"arbitrary file", "notes.txt", "non-allowlisted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := map[string]any{
				"templateKey":  "free",
				"removedFiles": []any{"BOOTSTRAP.md", tc.file},
			}
			_, err := applyContextFilePolicy(customersDir, "alice", policy, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("file=%q: got err=%v, want substring %q", tc.file, err, tc.wantErr)
			}
			// Validation rejects the policy before deleting anything.
			if _, err := os.Lstat(filepath.Join(customerDir, "BOOTSTRAP.md")); err != nil {
				t.Fatalf("BOOTSTRAP.md should not be removed when policy is invalid: %v", err)
			}
			assertPersonalFilesIntact(t, customerDir, personal)
		})
	}
}

func TestApplyContextFilePolicyRefusesTraversalAndMalformedPolicies(t *testing.T) {
	_, customersDir, customerDir := setupContextWorkspace(t, "alice", map[string]string{
		"BOOTSTRAP.md": "bootstrap\n",
		"SOUL.md":      "soul\n",
	})

	for _, bad := range []string{
		"",
		".",
		"..",
		"../BOOTSTRAP.md",
		"../bob/BOOTSTRAP.md",
		"sub/BOOTSTRAP.md",
		"/BOOTSTRAP.md",
		`sub\BOOTSTRAP.md`,
		"BOOTSTRAP.md\x00",
	} {
		policy := map[string]any{"templateKey": "free", "removedFiles": []any{bad}}
		if _, err := applyContextFilePolicy(customersDir, "alice", policy, nil); err == nil || !strings.Contains(err.Error(), "invalid context filename") {
			t.Fatalf("bad=%q: got err=%v, want invalid context filename", bad, err)
		}
	}

	for _, badPolicy := range []any{
		"not-an-object",
		map[string]any{"removedFiles": "BOOTSTRAP.md"},
		map[string]any{"removedFiles": []any{123}},
	} {
		if _, err := applyContextFilePolicy(customersDir, "alice", badPolicy, nil); err == nil {
			t.Fatalf("expected error for malformed policy %#v", badPolicy)
		}
	}

	if _, err := os.Lstat(filepath.Join(customerDir, "BOOTSTRAP.md")); err != nil {
		t.Fatalf("BOOTSTRAP.md should remain intact: %v", err)
	}
}

func TestApplyContextFilePolicyRefusesSymlinksHardlinksDirectoriesAndFIFOs(t *testing.T) {
	policy := map[string]any{"templateKey": "free", "removedFiles": []any{"BOOTSTRAP.md"}}

	t.Run("symlink to personal file", func(t *testing.T) {
		_, customersDir, customerDir := setupContextWorkspace(t, "alice", map[string]string{"SOUL.md": "soul\n"})
		link := filepath.Join(customerDir, "BOOTSTRAP.md")
		if err := os.Symlink("SOUL.md", link); err != nil {
			t.Fatal(err)
		}
		if _, err := applyContextFilePolicy(customersDir, "alice", policy, nil); !errors.Is(err, errUnsafeContextFileTarget) || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("got err=%v, want errUnsafeContextFileTarget symlink refusal", err)
		}
		if _, err := os.Lstat(link); err != nil {
			t.Fatalf("symlink was unexpectedly removed: %v", err)
		}
		assertPersonalFilesIntact(t, customerDir, map[string]string{"SOUL.md": "soul\n"})
	})

	t.Run("symlink outside customerDir", func(t *testing.T) {
		root, customersDir, customerDir := setupContextWorkspace(t, "alice", nil)
		outside := filepath.Join(root, "outside.txt")
		if err := os.WriteFile(outside, []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(customerDir, "BOOTSTRAP.md")); err != nil {
			t.Fatal(err)
		}
		if _, err := applyContextFilePolicy(customersDir, "alice", policy, nil); !errors.Is(err, errUnsafeContextFileTarget) || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("got err=%v, want errUnsafeContextFileTarget symlink refusal", err)
		}
		if got, err := os.ReadFile(outside); err != nil || string(got) != "keep\n" {
			t.Fatalf("outside file affected: err=%v got=%q", err, string(got))
		}
	})

	t.Run("dangling symlink", func(t *testing.T) {
		_, customersDir, customerDir := setupContextWorkspace(t, "alice", nil)
		link := filepath.Join(customerDir, "BOOTSTRAP.md")
		if err := os.Symlink("does-not-exist.md", link); err != nil {
			t.Fatal(err)
		}
		if _, err := applyContextFilePolicy(customersDir, "alice", policy, nil); !errors.Is(err, errUnsafeContextFileTarget) || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("got err=%v, want errUnsafeContextFileTarget symlink refusal", err)
		}
		if _, err := os.Lstat(link); err != nil {
			t.Fatalf("dangling symlink was unexpectedly removed: %v", err)
		}
	})

	t.Run("hardlink nlink != 1", func(t *testing.T) {
		_, customersDir, customerDir := setupContextWorkspace(t, "alice", map[string]string{"SOUL.md": "soul\n"})
		link := filepath.Join(customerDir, "BOOTSTRAP.md")
		if err := os.Link(filepath.Join(customerDir, "SOUL.md"), link); err != nil {
			t.Fatal(err)
		}
		if _, err := applyContextFilePolicy(customersDir, "alice", policy, nil); !errors.Is(err, errUnsafeContextFileTarget) || !strings.Contains(err.Error(), "hardlinked") {
			t.Fatalf("got err=%v, want errUnsafeContextFileTarget hardlinked refusal", err)
		}
		if _, err := os.Lstat(link); err != nil {
			t.Fatalf("hardlink was unexpectedly removed: %v", err)
		}
		assertPersonalFilesIntact(t, customerDir, map[string]string{"SOUL.md": "soul\n"})
	})

	t.Run("directory", func(t *testing.T) {
		_, customersDir, customerDir := setupContextWorkspace(t, "alice", nil)
		dirPath := filepath.Join(customerDir, "BOOTSTRAP.md")
		if err := os.Mkdir(dirPath, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := applyContextFilePolicy(customersDir, "alice", policy, nil); !errors.Is(err, errUnsafeContextFileTarget) || !strings.Contains(err.Error(), "directory") {
			t.Fatalf("got err=%v, want errUnsafeContextFileTarget directory refusal", err)
		}
		if info, err := os.Lstat(dirPath); err != nil || !info.IsDir() {
			t.Fatalf("directory was unexpectedly altered: err=%v info=%v", err, info)
		}
	})

	t.Run("non-regular FIFO", func(t *testing.T) {
		_, customersDir, customerDir := setupContextWorkspace(t, "alice", nil)
		fifoPath := filepath.Join(customerDir, "BOOTSTRAP.md")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Skipf("mkfifo unavailable: %v", err)
		}
		if _, err := applyContextFilePolicy(customersDir, "alice", policy, nil); !errors.Is(err, errUnsafeContextFileTarget) || !strings.Contains(err.Error(), "non-regular") {
			t.Fatalf("got err=%v, want errUnsafeContextFileTarget non-regular refusal", err)
		}
		if _, err := os.Lstat(fifoPath); err != nil {
			t.Fatalf("FIFO was unexpectedly removed: %v", err)
		}
	})

	t.Run("symlinked customer directory", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		customersDir := filepath.Join(root, "customers")
		realTarget := filepath.Join(root, "elsewhere")
		metaDir := filepath.Join(root, "git-metadata", "alice", "workspace.git")
		for _, d := range []string{customersDir, realTarget, metaDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(realTarget, "BOOTSTRAP.md"), []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realTarget, filepath.Join(customersDir, "alice")); err != nil {
			t.Fatal(err)
		}
		if _, err := applyContextFilePolicy(customersDir, "alice", policy, nil); err == nil || errors.Is(err, errUnsafeContextFileTarget) || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("got err=%v, want fatal symlinked customer dir refusal", err)
		}
		if _, err := os.Lstat(filepath.Join(realTarget, "BOOTSTRAP.md")); err != nil {
			t.Fatalf("file behind symlinked customer dir was removed: %v", err)
		}
	})
}

func TestApplyContextFilePolicyRespectsWorkspaceMutationLease(t *testing.T) {
	_, customersDir, customerDir := setupContextWorkspace(t, "alice", map[string]string{
		"BOOTSTRAP.md": "transient\n",
		"SOUL.md":      "soul\n",
	})

	lease, err := workspacelease.Acquire(customerDir, customersDir)
	if err != nil || lease == nil {
		t.Fatalf("acquire test lease: lease=%v err=%v", lease, err)
	}

	policy := map[string]any{"templateKey": "free", "removedFiles": []any{"BOOTSTRAP.md"}}
	_, err = applyContextFilePolicy(customersDir, "alice", policy, nil)
	if !errors.Is(err, errWorkspaceMutationLeaseBusy) {
		_ = lease.Release()
		t.Fatalf("expected errWorkspaceMutationLeaseBusy while lease held, got: %v", err)
	}
	if _, statErr := os.Lstat(filepath.Join(customerDir, "BOOTSTRAP.md")); statErr != nil {
		_ = lease.Release()
		t.Fatalf("BOOTSTRAP.md removed while lease was held: %v", statErr)
	}

	if err := lease.Release(); err != nil {
		t.Fatalf("release test lease: %v", err)
	}

	removed, err := applyContextFilePolicy(customersDir, "alice", policy, nil)
	if err != nil {
		t.Fatalf("applyContextFilePolicy after lease release failed: %v", err)
	}
	if !slices.Equal(removed, []string{"BOOTSTRAP.md"}) {
		t.Fatalf("removed = %v, want [BOOTSTRAP.md]", removed)
	}
	if _, err := os.Lstat(filepath.Join(customerDir, "BOOTSTRAP.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("BOOTSTRAP.md still exists after lease release: %v", err)
	}
	assertPersonalFilesIntact(t, customerDir, map[string]string{"SOUL.md": "soul\n"})
}

func TestApplyContextFilePolicyConcurrentLeaseContentionRace(t *testing.T) {
	_, customersDir, customerDir := setupContextWorkspace(t, "alice", map[string]string{
		"BOOTSTRAP.md": "transient\n",
		"SOUL.md":      "soul\n",
	})
	policy := map[string]any{"templateKey": "free", "removedFiles": []any{"BOOTSTRAP.md"}}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			lease, err := workspacelease.Acquire(customerDir, customersDir)
			if err == nil && lease != nil {
				time.Sleep(2 * time.Millisecond)
				_ = lease.Release()
			}
			time.Sleep(1 * time.Millisecond)
		}
	}()

	var succeeded bool
	for range 100 {
		_, err := applyContextFilePolicy(customersDir, "alice", policy, nil)
		if err == nil {
			succeeded = true
			break
		}
		if !errors.Is(err, errWorkspaceMutationLeaseBusy) {
			close(stop)
			wg.Wait()
			t.Fatalf("unexpected error under concurrent lease contention: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	if !succeeded {
		t.Fatal("applyContextFilePolicy never acquired lease")
	}
	if _, err := os.Lstat(filepath.Join(customerDir, "BOOTSTRAP.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("BOOTSTRAP.md still exists: %v", err)
	}
	assertPersonalFilesIntact(t, customerDir, map[string]string{"SOUL.md": "soul\n"})
}

type contextMountRPC struct {
	GatewayRPCClient
	mu    sync.Mutex
	cfg   map[string]any
	slug  string
	patch any
}

func (r *contextMountRPC) ConfigGet(context.Context) (ConfigGetResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return ConfigGetResult{Config: r.cfg, Hash: "base"}, nil
}

func (r *contextMountRPC) ConfigPatch(_ context.Context, patch any, _ string, _ []string) (ConfigPatchResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.patch = patch
	return ConfigPatchResult{OK: true, Hash: "next"}, nil
}

func (r *contextMountRPC) SecretsReload(context.Context) (SecretsReloadResult, error) {
	return SecretsReloadResult{OK: true}, nil
}

func (r *contextMountRPC) ChannelsStatus(context.Context) (any, error) {
	return map[string]any{
		"channelAccounts": map[string]any{
			"mattermost": []any{
				map[string]any{
					"accountId": r.slug + "-coach",
					"running":   true,
					"connected": true,
					"lifecycle": "ready",
				},
			},
		},
	}, nil
}

func TestMountOrConvergeUserRemovesFreeTierBootstrapAndRespectsLease(t *testing.T) {
	personal := map[string]string{
		"SOUL.md":     "soul content\n",
		"USER.md":     "user content\n",
		"MEMORY.md":   "memory content\n",
		"IDENTITY.md": "identity content\n",
		"BRIEF.md":    "brief content\n",
	}

	// Build a bare Gitea fixture repo containing BOOTSTRAP.md + all personal files.
	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	work := filepath.Join(repoRoot, "seed")
	git(repoRoot, "init", "-b", "main", work)
	if err := os.WriteFile(filepath.Join(work, "BOOTSTRAP.md"), []byte("onboarding\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, content := range personal {
		if err := os.WriteFile(filepath.Join(work, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git(work, "add", ".")
	git(work, "-c", "user.email=fixture@example.com", "-c", "user.name=Fixture", "commit", "-m", "seed workspace")
	bare := filepath.Join(repoRoot, "alice", "workspace.git")
	git(repoRoot, "clone", "--bare", work, bare)
	git(bare, "update-server-info")

	giteaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Basic fixture" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.FileServer(http.Dir(repoRoot)).ServeHTTP(w, r)
	}))
	t.Cleanup(giteaSrv.Close)

	const ownerMM = "oooooooooooooooooooooooooo"
	const coachDM = "dddddddddddddddddddddddddd"
	var mu sync.Mutex
	contextPolicy := map[string]any{"templateKey": "default", "removedFiles": []any{}}

	brokerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/user-snapshot":
			mu.Lock()
			pol := contextPolicy
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user": map[string]any{
					"uid":                "u1",
					"slug":               "alice",
					"gatewayId":          "gw-1",
					"status":             "complete",
					"planInputs":         map[string]any{},
					"contextTemplateKey": pol["templateKey"],
					"contextFilePolicy":  pol,
					"persona":            nil,
					"mattermostUserId":   "mm-u1",
					"customerMmUserId":   ownerMM,
					"coachToken":         "tok-coach",
					"agentIds":           []string{"octogee-alice-coach"},
					"channels":           []any{map[string]any{"scope": "workspace", "kind": "coach-dm", "channelId": coachDM}},
				},
			})
		case "/internal/fleet/mounted", "/internal/fleet/provisioned":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(brokerSrv.Close)

	stateDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(stateDir, "token")
	if err := os.WriteFile(tokenFile, []byte("fixture-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"GITEA_URL":                             giteaSrv.URL,
		"FLEET_BROKER_URL":                      brokerSrv.URL,
		"OCTOGEE_API_URL":                       brokerSrv.URL,
		"OCTOGEE_API_SA_TOKEN_PATH":             tokenFile,
		"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": tokenFile,
	}
	lookup := func(k string) string { return env[k] }
	rpc := &contextMountRPC{cfg: map[string]any{"agents": map[string]any{"entries": map[string]any{}}}, slug: "alice"}
	broker := NewProvisionerBroker("gw-1", "rev-1", lookup, brokerSrv.Client())
	l := NewLifecycleService("gw-1", "isolated", stateDir, true, "alice", broker, rpc, NewRuntimeTracker(), lookup, func(string) {})
	l.Gitea.SeedHTTPToken("alice", &giteabroker.HTTPToken{
		AuthorizationHeader: "Basic fixture",
		RemoteBaseURL:       giteaSrv.URL,
		ExpiresAt:           float64(time.Now().Add(time.Hour).UnixMilli()),
	})

	// Step 1: Initial mount with empty removedFiles keeps BOOTSTRAP.md.
	if err := l.MountOrConvergeUser(t.Context(), "u1", "alice", ""); err != nil {
		t.Fatalf("initial MountOrConvergeUser failed: %v", err)
	}
	customerDir := filepath.Join(l.CustomersDir, "alice")
	if _, err := os.Lstat(filepath.Join(customerDir, "BOOTSTRAP.md")); err != nil {
		t.Fatalf("expected BOOTSTRAP.md after default mount: %v", err)
	}
	initialFP := l.appliedFP["alice"]
	if initialFP == "" {
		t.Fatal("expected appliedFP to be recorded after initial mount")
	}

	// Step 2: Account transitions to free-tier policy with removedFiles: ["BOOTSTRAP.md"].
	mu.Lock()
	contextPolicy = map[string]any{"templateKey": "free", "removedFiles": []any{"BOOTSTRAP.md"}}
	mu.Unlock()

	// While workspace mutation lease is held, MountOrConvergeUser fails and does not mark converged.
	lease, err := workspacelease.Acquire(customerDir, l.CustomersDir)
	if err != nil || lease == nil {
		t.Fatalf("acquire workspace lease: lease=%v err=%v", lease, err)
	}
	err = l.MountOrConvergeUser(t.Context(), "u1", "alice", "")
	if !errors.Is(err, errWorkspaceMutationLeaseBusy) {
		_ = lease.Release()
		t.Fatalf("expected lease contention error during MountOrConvergeUser, got: %v", err)
	}
	if l.appliedFP["alice"] != initialFP {
		_ = lease.Release()
		t.Fatalf("appliedFP advanced despite context file removal failure: got %q, want %q", l.appliedFP["alice"], initialFP)
	}
	if _, statErr := os.Lstat(filepath.Join(customerDir, "BOOTSTRAP.md")); statErr != nil {
		_ = lease.Release()
		t.Fatalf("BOOTSTRAP.md removed while lease held: %v", statErr)
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}

	// Step 3: After lease release, MountOrConvergeUser removes BOOTSTRAP.md, preserves personal files, and advances appliedFP.
	if err := l.MountOrConvergeUser(t.Context(), "u1", "alice", ""); err != nil {
		t.Fatalf("converge MountOrConvergeUser failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(customerDir, "BOOTSTRAP.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("BOOTSTRAP.md still exists after free-tier converge: %v", err)
	}
	assertPersonalFilesIntact(t, customerDir, personal)
	if l.appliedFP["alice"] == initialFP {
		t.Fatal("expected appliedFP to update after contextFilePolicy converged")
	}

	// Step 4: If the user/agent replaces BOOTSTRAP.md with an unsafe target (directory or hardlink to SOUL.md),
	// MountOrConvergeUser logs and skips the refusal instead of wedging convergence, while preserving SOUL.md.
	for _, tc := range []struct {
		name  string
		setup func(dir string) error
	}{
		{
			name: "directory",
			setup: func(dir string) error {
				return os.Mkdir(filepath.Join(dir, "BOOTSTRAP.md"), 0o700)
			},
		},
		{
			name: "hardlink to SOUL.md",
			setup: func(dir string) error {
				return os.Link(filepath.Join(dir, "SOUL.md"), filepath.Join(dir, "BOOTSTRAP.md"))
			},
		},
		{
			name: "symlink to SOUL.md",
			setup: func(dir string) error {
				return os.Symlink("SOUL.md", filepath.Join(dir, "BOOTSTRAP.md"))
			},
		},
	} {
		t.Run("non-fatal unsafe target "+tc.name, func(t *testing.T) {
			target := filepath.Join(customerDir, "BOOTSTRAP.md")
			_ = os.RemoveAll(target)
			if err := tc.setup(customerDir); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(target) })

			var logMu sync.Mutex
			var logs []string
			l.Log = func(m string) {
				logMu.Lock()
				logs = append(logs, m)
				logMu.Unlock()
			}
			l.replaceApplied("alice", "stale-fp")

			if err := l.MountOrConvergeUser(t.Context(), "u1", "alice", ""); err != nil {
				t.Fatalf("MountOrConvergeUser wedged on unsafe BOOTSTRAP.md (%s): %v", tc.name, err)
			}
			if _, err := os.Lstat(target); err != nil {
				t.Fatalf("unsafe BOOTSTRAP.md (%s) was unexpectedly removed: %v", tc.name, err)
			}
			assertPersonalFilesIntact(t, customerDir, personal)
			if l.appliedFP["alice"] == "stale-fp" {
				t.Fatalf("expected appliedFP to converge past unsafe target (%s)", tc.name)
			}
			logMu.Lock()
			joined := strings.Join(logs, "\n")
			logMu.Unlock()
			if !strings.Contains(joined, "skipping unsafe workspace removal target (non-fatal)") {
				t.Fatalf("expected non-fatal refusal log, got: %q", joined)
			}
		})
	}
}

func seedContextTemplates(t *testing.T, tiers map[string]string, projectTemplate string) string {
	t.Helper()
	root := t.TempDir()
	for key, body := range tiers {
		dir := filepath.Join(root, "tiers", key)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if projectTemplate != "" {
		projDir := filepath.Join(root, "claws", "project", "workspace")
		if err := os.MkdirAll(projDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projDir, "AGENTS.md"), []byte(projectTemplate), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestContextConvergenceShrinksMigratedToolsPreservesBoundedNotesAndConvergesProjectAgents(t *testing.T) {
	templatesDir := seedContextTemplates(t, map[string]string{
		"octogee": "# AGENTS.md — Coach Operating Manual\n\n## Every Session\n\nPlatform manual.\n",
		"free":    "# AGENTS.md — Coach Operating Manual\n\n## Every Session\n\nFree manual.\n",
	}, "# Project Agent Operating Manual\n\n## Two Directories\n\nPrivate project manual.\n")

	bloatedAgents := "# AGENTS.md — Coach Operating Manual\n\nOld 13.5 KB manual prose...\n\n## Tools\n\n### Local notes (migrated from TOOLS.md)\n\n# TOOLS.md — Technical Reference\n\n## Omarchy Desktop Cheat Sheet\n\n| Task | Key |\n| --- | --- |\n| Open | SUPER+SPACE |\n\n## Builder Notes\n\n```markdown\n## Fake Heading Inside Fence\n```\nPrefer concise TypeScript answers and 🐙 reactions.\n"
	personal := map[string]string{
		"SOUL.md":   "custom soul\n",
		"USER.md":   "# USER.md — About You\n\n## The Basics\n- **Name:** Alice\n- **Timezone:** unknown\n\n## Notes\nKeep.\n",
		"MEMORY.md": "custom memory\n",
	}
	seed := map[string]string{
		"AGENTS.md": bloatedAgents,
		"TOOLS.md":  "# TOOLS.md - Local Notes\n\n## What Goes Here\n\n- living-room → Main area\n",
	}
	for k, v := range personal {
		seed[k] = v
	}
	openclawDir, customersDir, customerDir := setupContextWorkspace(t, "alice", seed)

	// Seed a restored GitHub-backed private project coach with legacy stub + migrated TOOLS.md,
	// plus an imported custom project coach and a Gitea-backed project repo AGENTS.md.
	ghCoachDir := filepath.Join(customerDir, ".system", "project-coaches", "app1")
	importedCoachDir := filepath.Join(customerDir, ".system", "project-coaches", "imported")
	repoProjDir := filepath.Join(customerDir, "projects", "giteaproj")
	for _, d := range []string{ghCoachDir, importedCoachDir, repoProjDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ghCoachDir, "AGENTS.md"), []byte("# Project agent\n\nKeep your agent files and memory in this private workspace. Use the connected repository, when available, for source code and its own instructions.\n\n## Project Notes\n\nAlways run `pnpm test` in `packages/web`.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ghCoachDir, "IDENTITY.md"), []byte("- Name: App1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ghCoachDir, "TOOLS.md"), []byte("# TOOLS.md — Technical Reference\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	customImportedCoach := "# Custom Imported Project Specialist\n\nDomain-specific medical compliance workflow.\n"
	if err := os.WriteFile(filepath.Join(importedCoachDir, "AGENTS.md"), []byte(customImportedCoach), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(importedCoachDir, "IDENTITY.md"), []byte("- Name: Imported\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	customRepoAgents := "# Builder Repo AGENTS.md\n\nNever overwrite user repo files.\n"
	if err := os.WriteFile(filepath.Join(repoProjDir, "AGENTS.md"), []byte(customRepoAgents), 0o600); err != nil {
		t.Fatal(err)
	}

	tz := "America/Los_Angeles"
	tok := "tok-proj"
	l := &LifecycleService{
		GatewayID:    "gw-shared",
		OpenClawDir:  openclawDir,
		CustomersDir: customersDir,
		LookupEnv: func(k string) string {
			if k == "OCTOGEE_TEMPLATES_DIR" {
				return templatesDir
			}
			return ""
		},
		Log: func(string) {},
	}
	snap := &BrokerUserSnapshot{
		UID:                "u-alice",
		Slug:               "alice",
		Status:             "complete",
		TimeZone:           &tz,
		ContextTemplateKey: "octogee",
		ContextFilePolicy:  map[string]any{"templateKey": "octogee", "removedFiles": []any{}},
		ResolvedPolicy:     map[string]any{"modelAccess": "catalog"},
		ProjectAgents: []BrokerProjectAgent{
			{ProjectID: "app1", Enabled: true, Token: &tok, GithubBacked: true},
			{ProjectID: "imported", Enabled: true, Token: &tok, GithubBacked: true},
			{ProjectID: "giteaproj", Enabled: true, Token: &tok, GithubBacked: false},
		},
	}

	if err := l.applyContextFilePolicy(snap); err != nil {
		t.Fatalf("applyContextFilePolicy failed: %v", err)
	}
	if err := l.convergeMountedProjectCoachInstructions(snap); err != nil {
		t.Fatalf("convergeMountedProjectCoachInstructions failed: %v", err)
	}

	// 1. Workspace AGENTS.md shrunk to template + preserved ## Builder Notes; TOOLS.md unlinked.
	gotAgentsBytes, err := os.ReadFile(filepath.Join(customerDir, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	gotAgents := string(gotAgentsBytes)
	if strings.Contains(gotAgents, "Omarchy Desktop Cheat Sheet") || strings.Contains(gotAgents, "migrated from TOOLS.md") {
		t.Fatalf("expected legacy migrated TOOLS.md bloat stripped, got:\n%s", gotAgents)
	}
	if !strings.HasPrefix(gotAgents, "# AGENTS.md — Coach Operating Manual\n\n## Every Session\n\nPlatform manual.\n") {
		t.Fatalf("unexpected converged header:\n%s", gotAgents)
	}
	if !strings.Contains(gotAgents, "## Builder Notes\n") || !strings.Contains(gotAgents, "## Fake Heading Inside Fence") || !strings.Contains(gotAgents, "🐙 reactions.") {
		t.Fatalf("expected fenced ## Builder Notes preserved, got:\n%s", gotAgents)
	}
	if _, err := os.Lstat(filepath.Join(customerDir, "TOOLS.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected workspace TOOLS.md retired, err=%v", err)
	}

	// 2. USER.md timezone updated while SOUL.md and MEMORY.md remain untouched.
	gotUser, err := os.ReadFile(filepath.Join(customerDir, "USER.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotUser), "- **Timezone:** America/Los_Angeles\n") {
		t.Fatalf("expected USER.md timezone converged, got:\n%s", string(gotUser))
	}
	assertPersonalFilesIntact(t, customerDir, map[string]string{"SOUL.md": "custom soul\n", "MEMORY.md": "custom memory\n"})

	// 3. GitHub-backed stub project coach converged + ## Project Notes kept + TOOLS.md removed.
	gotProjAgents, err := os.ReadFile(filepath.Join(ghCoachDir, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(gotProjAgents), "# Project Agent Operating Manual\n") || !strings.Contains(string(gotProjAgents), "Always run `pnpm test` in `packages/web`.") {
		t.Fatalf("unexpected converged project coach AGENTS.md:\n%s", string(gotProjAgents))
	}
	if _, err := os.Lstat(filepath.Join(ghCoachDir, "TOOLS.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected project coach TOOLS.md retired, err=%v", err)
	}

	// 4. Imported custom project coach and Gitea-backed repo AGENTS.md remain 100% untouched.
	if got, _ := os.ReadFile(filepath.Join(importedCoachDir, "AGENTS.md")); string(got) != customImportedCoach {
		t.Fatalf("imported project coach overwritten: %q", string(got))
	}
	if got, _ := os.ReadFile(filepath.Join(repoProjDir, "AGENTS.md")); string(got) != customRepoAgents {
		t.Fatalf("builder repo AGENTS.md modified: %q", string(got))
	}

	// 5. Idempotent zero-churn second pass: mtime unchanged.
	infoBefore, err := os.Stat(filepath.Join(customerDir, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if err := l.applyContextFilePolicy(snap); err != nil {
		t.Fatalf("second applyContextFilePolicy failed: %v", err)
	}
	infoAfter, err := os.Stat(filepath.Join(customerDir, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
		t.Fatalf("expected zero-write idempotency, mtime changed %v -> %v", infoBefore.ModTime(), infoAfter.ModTime())
	}

	// 6. Paid/catalog workspace with a custom imported AGENTS.md is preserved, whereas free/house_only converges.
	customCatalogAgents := "# Custom Imported OpenClaw Agent\n\nBespoke research workflow.\n"
	if err := os.WriteFile(filepath.Join(customerDir, "AGENTS.md"), []byte(customCatalogAgents), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.applyContextFilePolicy(snap); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(customerDir, "AGENTS.md")); string(got) != customCatalogAgents {
		t.Fatalf("expected catalog imported AGENTS.md preserved, got:\n%s", string(got))
	}
	freeSnap := *snap
	freeSnap.ContextTemplateKey = "free"
	freeSnap.ContextFilePolicy = map[string]any{"templateKey": "free", "removedFiles": []any{"BOOTSTRAP.md"}}
	freeSnap.ResolvedPolicy = map[string]any{"modelAccess": "house_only"}
	if err := l.applyContextFilePolicy(&freeSnap); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(customerDir, "AGENTS.md")); !strings.HasPrefix(string(got), "# AGENTS.md — Coach Operating Manual\n\n## Every Session\n\nFree manual.\n") {
		t.Fatalf("expected house_only workspace to converge onto free template, got:\n%s", string(got))
	}

	// 7. Oversized ## Builder Notes with multi-byte UTF-8 and unclosed code fence truncates cleanly and idempotently within 4000 UTF-16 units.
	hugeNotes := "## Builder Notes\n\n```ts\n" + strings.Repeat("const emoji = \"🐙🎙\";\n", 350)
	if err := os.WriteFile(filepath.Join(customerDir, "AGENTS.md"), []byte("# AGENTS.md - Your Workspace\n\n"+hugeNotes), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.applyContextFilePolicy(&freeSnap); err != nil {
		t.Fatal(err)
	}
	firstTrunc, _ := os.ReadFile(filepath.Join(customerDir, "AGENTS.md"))
	if err := l.applyContextFilePolicy(&freeSnap); err != nil {
		t.Fatal(err)
	}
	secondTrunc, _ := os.ReadFile(filepath.Join(customerDir, "AGENTS.md"))
	if string(firstTrunc) != string(secondTrunc) {
		t.Fatal("truncated Builder Notes was not idempotent on second convergence pass")
	}
	if strings.Count(string(firstTrunc), "```")%2 != 0 {
		t.Fatalf("expected unclosed code fence closed after truncation:\n%s", string(firstTrunc))
	}

	// 8. Symlinked AGENTS.md or USER.md is refused non-fatally without overwriting target SOUL.md.
	_ = os.Remove(filepath.Join(customerDir, "AGENTS.md"))
	if err := os.Symlink("SOUL.md", filepath.Join(customerDir, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	if err := l.applyContextFilePolicy(&freeSnap); err != nil {
		t.Fatalf("expected non-fatal skip on symlinked AGENTS.md, got: %v", err)
	}
	assertPersonalFilesIntact(t, customerDir, map[string]string{"SOUL.md": "custom soul\n"})
}

func TestPeriodicContextMaintenanceReconvergesOnTemplateReleaseOrIntervalAndSkipsFenced(t *testing.T) {
	synctest.Test(t, periodicContextMaintenance)
}

func periodicContextMaintenance(t *testing.T) {
	templatesDir := seedContextTemplates(t, map[string]string{
		"octogee": "# AGENTS.md — Coach Operating Manual\n\nVersion 1.\n",
	}, "# Project Agent Operating Manual\n\nProject v1.\n")

	openclawDir, customersDir, customerDir := setupContextWorkspace(t, "alice", map[string]string{
		"AGENTS.md": "# AGENTS.md - Your Workspace\n\nStub.\n",
		"SOUL.md":   "soul\n",
	})
	if err := WriteMountedMarker(customersDir, "alice"); err != nil {
		t.Fatal(err)
	}

	l := NewLifecycleService("gw-shared", "shared", openclawDir, false, "", nil, nil, NewRuntimeTracker(), func(k string) string {
		if k == "OCTOGEE_TEMPLATES_DIR" {
			return templatesDir
		}
		return ""
	}, func(string) {})
	snap := &BrokerUserSnapshot{
		UID:                "u-alice",
		Slug:               "alice",
		Status:             "complete",
		ContextTemplateKey: "octogee",
		ContextFilePolicy:  map[string]any{"templateKey": "octogee", "removedFiles": []any{}},
	}
	l.SeedSnapshot(snap)
	l.mu.Lock()
	l.desiredUsers["alice"] = DesiredUser{UID: "u-alice", EnsureAllowed: false}
	l.mu.Unlock()

	// Fenced / EnsureAllowed == false: skipped without writing.
	l.maintainMountedContextFiles(t.Context(), []string{"alice"}, map[string]bool{"alice": true}, map[string]bool{})
	if got, _ := os.ReadFile(filepath.Join(customerDir, "AGENTS.md")); !strings.Contains(string(got), "Stub.") {
		t.Fatalf("expected fenced user skipped, got: %q", string(got))
	}

	// Unfenced: converges immediately on first sweep.
	l.mu.Lock()
	l.desiredUsers["alice"] = DesiredUser{UID: "u-alice", EnsureAllowed: true}
	l.mu.Unlock()
	l.maintainMountedContextFiles(t.Context(), []string{"alice"}, map[string]bool{"alice": true}, map[string]bool{})
	if got, _ := os.ReadFile(filepath.Join(customerDir, "AGENTS.md")); !strings.Contains(string(got), "Version 1.") {
		t.Fatalf("expected initial periodic convergence to Version 1, got: %q", string(got))
	}

	// Within 30-min interval and same template digest: throttled (no disk check).
	if err := os.WriteFile(filepath.Join(customerDir, "AGENTS.md"), []byte("# AGENTS.md - Your Workspace\n\nAgent self-edit.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l.maintainMountedContextFiles(t.Context(), []string{"alice"}, map[string]bool{"alice": true}, map[string]bool{})
	if got, _ := os.ReadFile(filepath.Join(customerDir, "AGENTS.md")); !strings.Contains(string(got), "Agent self-edit.") {
		t.Fatalf("expected throttled skip inside maintenance window, got: %q", string(got))
	}

	// New release shrinks/updates template on disk -> digest changes -> converges immediately without waiting 30m!
	if err := os.WriteFile(filepath.Join(templatesDir, "tiers", "octogee", "AGENTS.md"), []byte("# AGENTS.md — Coach Operating Manual\n\nVersion 2 shrunk.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l.maintainMountedContextFiles(t.Context(), []string{"alice"}, map[string]bool{"alice": true}, map[string]bool{})
	if got, _ := os.ReadFile(filepath.Join(customerDir, "AGENTS.md")); !strings.Contains(string(got), "Version 2 shrunk.") {
		t.Fatalf("expected template digest change to trigger immediate convergence, got: %q", string(got))
	}

	// The same template: an edit survives until the interval is over, and no longer.
	if err := os.WriteFile(filepath.Join(customerDir, "AGENTS.md"), []byte("# AGENTS.md - Your Workspace\n\nLate self-edit.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		wait time.Duration
		want string
	}{{30*time.Minute - time.Millisecond, "Late self-edit."}, {time.Millisecond, "Version 2 shrunk."}} {
		time.Sleep(step.wait)
		l.maintainMountedContextFiles(t.Context(), []string{"alice"}, map[string]bool{"alice": true}, map[string]bool{})
		if got, _ := os.ReadFile(filepath.Join(customerDir, "AGENTS.md")); !strings.Contains(string(got), step.want) {
			t.Fatalf("%v later: got %q, want %q", step.wait, string(got), step.want)
		}
	}
}

func TestContextConvergenceParserEdgeCasesAndIsolatedGitSafety(t *testing.T) {
	templatesDir := seedContextTemplates(t, map[string]string{
		"octogee": "# AGENTS.md — Coach Operating Manual\n\nCompact manual.\n",
	}, "# Project Agent Operating Manual\n\nCompact project manual.\n")

	// 1. Custom TOOLS.md with # and ## headings survives Pass 1 -> Pass 2 idempotently without data loss.
	openclawDir, customersDir, customerDir := setupContextWorkspace(t, "alice", map[string]string{
		"AGENTS.md": "# AGENTS.md - Your Workspace\n\nStub.\n",
		"TOOLS.md":  "# My Local Setup\n\n## SSH Hosts\n- build-box: 10.0.0.8\n",
	})
	l := &LifecycleService{
		GatewayID:    "gw-shared",
		OpenClawDir:  openclawDir,
		CustomersDir: customersDir,
		LookupEnv: func(k string) string {
			if k == "OCTOGEE_TEMPLATES_DIR" {
				return templatesDir
			}
			return ""
		},
		Log: func(string) {},
	}
	snap := &BrokerUserSnapshot{
		UID:                "u-alice",
		Slug:               "alice",
		Status:             "complete",
		ContextTemplateKey: "octogee",
		ContextFilePolicy:  map[string]any{"templateKey": "octogee", "removedFiles": []any{}},
		ResolvedPolicy:     map[string]any{"modelAccess": "catalog"},
	}
	if err := l.applyContextFilePolicy(snap); err != nil {
		t.Fatal(err)
	}
	pass1Bytes, _ := os.ReadFile(filepath.Join(customerDir, "AGENTS.md"))
	if !strings.Contains(string(pass1Bytes), "build-box: 10.0.0.8") {
		t.Fatalf("expected custom TOOLS.md notes migrated into Builder Notes on pass 1:\n%s", string(pass1Bytes))
	}
	if err := l.applyContextFilePolicy(snap); err != nil {
		t.Fatal(err)
	}
	pass2Bytes, _ := os.ReadFile(filepath.Join(customerDir, "AGENTS.md"))
	if string(pass1Bytes) != string(pass2Bytes) || !strings.Contains(string(pass2Bytes), "build-box: 10.0.0.8") {
		t.Fatalf("pass 2 lost or mutated custom notes with #/## headings:\npass1=%q\npass2=%q", string(pass1Bytes), string(pass2Bytes))
	}

	// 2. Short unclosed fence closes without false trim notice; 24-backtick unclosed fence stays <= 4000 UTF-16 units idempotently.
	shortUnclosed := boundCustomNotesSection("Builder Notes", "```sh\necho hi", maxPreservedNotesUTF16Units)
	if strings.Contains(shortUnclosed, trimmedNotesNotice) || !strings.HasSuffix(shortUnclosed, "```\n") {
		t.Fatalf("short unclosed fence got false trim notice or stayed open: %q", shortUnclosed)
	}
	longFence := strings.Repeat("`", 24)
	longUnclosedInput := longFence + "txt\n" + strings.Repeat("line of notes 🐙\n", 400)
	longPass1 := boundCustomNotesSection("Builder Notes", longUnclosedInput, maxPreservedNotesUTF16Units)
	if strings.Count(longPass1, longFence) != 2 {
		t.Fatalf("expected 24-backtick fence closed:\n%s", longPass1)
	}
	extractedLong := extractTopLevelSection(longPass1, "Builder Notes")
	longPass2 := boundCustomNotesSection("Builder Notes", extractedLong, maxPreservedNotesUTF16Units)
	if longPass1 != longPass2 {
		t.Fatalf("24-backtick truncated section was not idempotent:\npass1=%d\npass2=%d", len(longPass1), len(longPass2))
	}

	// 3. Mid-file migrated stock TOOLS.md inside a custom imported catalog AGENTS.md preserves trailing custom ## sections.
	customWithMidTools := "# Bespoke Research Agent\n\nIntro.\n\n## Tools\n\n### Local notes (migrated from TOOLS.md)\n\n# TOOLS.md — Technical Reference\n\n## Omarchy Desktop Cheat Sheet\n\nOld table.\n\n## Domain Rules\n\nPreserve every domain invariant.\n"
	if err := os.WriteFile(filepath.Join(customerDir, "AGENTS.md"), []byte(customWithMidTools), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.applyContextFilePolicy(snap); err != nil {
		t.Fatal(err)
	}
	gotCustom, _ := os.ReadFile(filepath.Join(customerDir, "AGENTS.md"))
	if strings.Contains(string(gotCustom), "Omarchy Desktop Cheat Sheet") || !strings.Contains(string(gotCustom), "## Domain Rules\n\nPreserve every domain invariant.") {
		t.Fatalf("expected mid-file stock TOOLS.md stripped while keeping trailing ## Domain Rules, got:\n%s", string(gotCustom))
	}

	// 4. Isolated Builder git safety: defers when ahead of origin/main (never pushes user's unpushed commits)
	// and ignores customer .gitconfig when rolling back a failed remote push on a clean synced main checkout.
	gitRun := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	isoRoot, _, isoCustomer := setupContextWorkspace(t, "bob", nil)
	metaGit := filepath.Join(isoRoot, "git-metadata", "bob", "workspace.git")
	_ = os.RemoveAll(metaGit)
	bareOrigin := filepath.Join(t.TempDir(), "origin.git")
	gitRun(isoRoot, "init", "--bare", "--initial-branch=main", bareOrigin)
	gitRun(isoCustomer, "init", "--initial-branch=main", "--separate-git-dir="+metaGit)
	if err := os.WriteFile(filepath.Join(isoCustomer, ".gitignore"), []byte("TOOLS.md\n.gitconfig\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(isoCustomer, "AGENTS.md"), []byte("# AGENTS.md - Your Workspace\n\nInitial stub.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(isoCustomer, "remote", "add", "origin", bareOrigin)
	gitRun(isoCustomer, "add", ".gitignore", "AGENTS.md")
	gitRun(isoCustomer, "-c", "user.name=Test", "-c", "user.email=test@octogee.com", "commit", "-m", "init")
	gitRun(isoCustomer, "push", "origin", "main:refs/heads/main")
	headSHA := gitRun(isoCustomer, "rev-parse", "HEAD")
	gitRun(isoCustomer, "update-ref", "refs/remotes/origin/main", headSHA)

	// Plant a malicious .gitconfig and an ignored TOOLS.md in customerDir.
	markerOwned := filepath.Join(t.TempDir(), "pwned")
	if err := os.WriteFile(filepath.Join(isoCustomer, ".gitconfig"), []byte("[core]\n\tsshCommand = touch "+markerOwned+"\n[alias]\n\tstatus = !touch "+markerOwned+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(isoCustomer, "TOOLS.md"), []byte("# TOOLS.md — Technical Reference\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"OCTOGEE_TEMPLATES_DIR": templatesDir,
		"GITEA_URL":             "http://127.0.0.1:9",
	}
	lookup := func(k string) string { return env[k] }
	isoL := NewLifecycleService("gw-iso", "isolated", isoRoot, true, "bob", nil, nil, NewRuntimeTracker(), lookup, func(string) {})
	isoSnap := &BrokerUserSnapshot{
		UID:                "u-bob",
		Slug:               "bob",
		Status:             "complete",
		ContextTemplateKey: "octogee",
		ContextFilePolicy:  map[string]any{"templateKey": "octogee", "removedFiles": []any{}},
	}

	// Push to unreachable Gitea rolls back cleanly to headSHA so workspace.git stays 100% clean,
	// and malicious .gitconfig was never executed!
	if err := isoL.applyContextFilePolicy(isoSnap); err != nil {
		t.Fatalf("isolated applyContextFilePolicy returned fatal error on unreachable push: %v", err)
	}
	if _, err := os.Stat(markerOwned); err == nil {
		t.Fatal("SECURITY: customer .gitconfig executed during isolated workspace git check!")
	}
	if status := gitRun(isoCustomer, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Fatalf("expected clean workspace after failed push rollback, got status=%q", status)
	}
	if cur := gitRun(isoCustomer, "rev-parse", "HEAD"); cur != headSHA {
		t.Fatalf("expected HEAD rolled back to %s, got %s", headSHA, cur)
	}

	// If builder has an unpushed local commit ahead of origin/main, template mutation is skipped entirely.
	if err := os.WriteFile(filepath.Join(isoCustomer, "notes.md"), []byte("unpushed builder work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(isoCustomer, "add", "notes.md")
	gitRun(isoCustomer, "-c", "user.name=Bob", "-c", "user.email=bob@octogee.com", "commit", "-m", "local unpushed")
	aheadSHA := gitRun(isoCustomer, "rev-parse", "HEAD")
	if err := isoL.applyContextFilePolicy(isoSnap); err != nil {
		t.Fatal(err)
	}
	if cur := gitRun(isoCustomer, "rev-parse", "HEAD"); cur != aheadSHA {
		t.Fatalf("expected unpushed builder commit left untouched at %s, got %s", aheadSHA, cur)
	}
}
