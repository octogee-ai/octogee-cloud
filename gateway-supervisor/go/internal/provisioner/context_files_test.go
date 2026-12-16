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
