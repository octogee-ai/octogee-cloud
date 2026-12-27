package toolchainhydrator

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn, 8), closed: make(chan struct{})}
}
func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}
func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "pipe"} }
func (l *pipeListener) DialContext(_ context.Context, _, _ string) (net.Conn, error) {
	c, s := net.Pipe()
	select {
	case l.conns <- s:
		return c, nil
	case <-l.closed:
		_ = c.Close()
		_ = s.Close()
		return nil, net.ErrClosed
	}
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func fixtureNPMPackages() map[string]string {
	return map[string]string{
		"@anthropic-ai/claude-code": "2.1.347",
		"@openai/codex":             "0.160.0",
		"@sparticuz/chromium":       "149.0.0",
		"firebase-tools":            "15.28.2",
		"npm-check-updates":         "23.1.0",
		"pnpm":                      "12.29.0",
		"tsx":                       "4.23.15",
		"typescript":                "5.9.3",
	}
}

func fixtureGroupsBytes(t *testing.T) []byte {
	t.Helper()
	doc := map[string]any{
		"schemaVersion": 1,
		"groups": []any{
			map[string]any{
				"id":       "agent-clis",
				"enabled":  true,
				"delivery": "npm",
				"npmPackages": map[string]any{
					"@anthropic-ai/claude-code": "2.1.347",
					"@openai/codex":             "0.160.0",
				},
				"commands": []string{"claude", "codex"},
			},
			map[string]any{
				"id":          "browser",
				"enabled":     true,
				"delivery":    "npm",
				"npmPackages": map[string]any{"@sparticuz/chromium": "149.0.0"},
				"commands":    []string{"chromium"},
			},
			map[string]any{
				"id":       "web-development",
				"enabled":  true,
				"delivery": "npm",
				"npmPackages": map[string]any{
					"firebase-tools":    "15.28.2",
					"npm-check-updates": "23.1.0",
					"pnpm":              "12.29.0",
					"tsx":               "4.23.15",
					"typescript":        "5.9.3",
				},
				"commands": []string{"firebase", "ncu", "pnpm", "tsx", "tsc"},
			},
		},
		"pythonPackages":  []string{},
		"standaloneTools": map[string]any{},
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

func fixtureLockMap() map[string]any {
	pkgs := fixtureNPMPackages()
	packages := map[string]any{
		"": map[string]any{
			"name":         "@octogee/builder-toolchain",
			"version":      "1.0.0",
			"dependencies": pkgs,
		},
		"node_modules/@anthropic-ai/claude-code": map[string]any{
			"version":          "2.1.347",
			"integrity":        "sha512-Y2xhdWRl",
			"hasInstallScript": true,
			"bin":              map[string]any{"claude": "bin/claude.exe"},
		},
		"node_modules/@openai/codex": map[string]any{
			"version":   "0.160.0",
			"integrity": "sha512-Y29kZXg=",
			"bin":       map[string]any{"codex": "bin/codex.js"},
		},
		"node_modules/@sparticuz/chromium": map[string]any{
			"version":   "149.0.0",
			"integrity": "sha512-Y2hyb21pdW0=",
		},
		"node_modules/esbuild": map[string]any{
			"version":          "0.28.2",
			"integrity":        "sha512-ZXNi",
			"hasInstallScript": true,
		},
		"node_modules/protobufjs": map[string]any{
			"version":          "7.6.6",
			"integrity":        "sha512-cHJvdG8=",
			"hasInstallScript": true,
		},
		"node_modules/re2": map[string]any{
			"version":          "1.27.0",
			"integrity":        "sha512-cmUy",
			"hasInstallScript": true,
		},
	}
	binNames := map[string]string{
		"firebase-tools":    "firebase",
		"npm-check-updates": "ncu",
		"typescript":        "tsc",
	}
	for name, ver := range pkgs {
		if strings.HasPrefix(name, "@") {
			continue
		}
		binCmd := name
		if mapped, ok := binNames[name]; ok {
			binCmd = mapped
		}
		entry := map[string]any{
			"version":   ver,
			"integrity": "sha512-Y2FjaGVk",
			"bin":       map[string]any{binCmd: "bin/cli.js"},
		}
		if name == "pnpm" {
			entry["hasInstallScript"] = true
		}
		packages["node_modules/"+name] = entry
	}
	return map[string]any{
		"name":            "@octogee/builder-toolchain",
		"version":         "1.0.0",
		"lockfileVersion": 3,
		"requires":        true,
		"packages":        packages,
	}
}

func writePinnedInputs(t *testing.T, dir string) (pkgPath, lockPath, lockSha, groupsPath, groupsSha, bundleSha string) {
	t.Helper()
	pkgPath = filepath.Join(dir, "package.json")
	lockPath = filepath.Join(dir, "package-lock.json")
	groupsPath = filepath.Join(dir, "groups.json")

	pkgDoc := map[string]any{
		"name":         "@octogee/builder-toolchain",
		"version":      "1.0.0",
		"private":      true,
		"dependencies": fixtureNPMPackages(),
		"allowScripts": map[string]bool{
			"@anthropic-ai/claude-code@2.1.347": true,
			"esbuild@0.28.2":                    true,
			"pnpm@12.29.0":                      true,
			"protobufjs@7.6.6":                  true,
			"re2@1.27.0":                        true,
		},
	}
	pkgBytes, _ := json.Marshal(pkgDoc)
	lockBytes, _ := json.Marshal(fixtureLockMap())
	lockBytes = append(lockBytes, '\n')
	groupsBytes := fixtureGroupsBytes(t)

	if err := os.WriteFile(pkgPath, append(pkgBytes, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, lockBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(groupsPath, groupsBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	lockSha = sha256Hex(lockBytes)
	groupsSha = sha256Hex(groupsBytes)
	h := sha256.New()
	_, _ = h.Write(lockBytes)
	_, _ = h.Write(groupsBytes)
	bundleSha = hex.EncodeToString(h.Sum(nil))
	return pkgPath, lockPath, lockSha, groupsPath, groupsSha, bundleSha
}

func fakeInstall(t *testing.T, destination string) {
	t.Helper()
	binDir := filepath.Join(destination, "node_modules", ".bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte("#!/bin/sh\necho '2.1.347 (Claude Code)'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte("#!/bin/sh\necho 'codex-cli 0.160.0'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"firebase", "ncu", "pnpm", "tsc", "tsx"} {
		if err := os.WriteFile(filepath.Join(binDir, cmd), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	chromDir := filepath.Join(destination, "node_modules", "@sparticuz", "chromium", "build")
	if err := os.MkdirAll(chromDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chromDir, "index.js"), []byte("// mock chromium module\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "chromium"), []byte("#!/bin/sh\necho 'Chromium 149.0.7827.22'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestHydrateSuccessAndFallback(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".octogee", "toolchains")
	pkgPath, lockPath, lockSha, groupsPath, groupsSha, bundleSha := writePinnedInputs(t, home)

	var seenRegistries []string
	var seenTokens []string
	var logs []string
	var published []string

	status, err := Hydrate(context.Background(), HydrateOptions{
		Root:              root,
		PackageJsonPath:   pkgPath,
		PackageLockPath:   lockPath,
		PackageLockSha256: lockSha,
		GroupsPath:        groupsPath,
		GroupsSha256:      groupsSha,
		RegistryCredentialsProvider: func(context.Context) (fleetbroker.NPMRegistryCredentials, error) {
			return fleetbroker.NPMRegistryCredentials{
				RegistryURL: "http://octogee-npm-cache-proxy.shared-test.svc.cluster.local:3005/",
				Token:       strings.Repeat("t", 43),
				ExpiresAt:   "2099-01-01T00:00:00.000Z",
			}, nil
		},
		InstallDependencies: func(_ context.Context, destination string, opts InstallDependenciesOptions) error {
			seenRegistries = append(seenRegistries, opts.RegistryURL)
			seenTokens = append(seenTokens, opts.AuthToken)
			if len(seenRegistries) == 1 {
				return errors.New("proxy unavailable")
			}
			fakeInstall(t, destination)
			return nil
		},
		ResolveChromium: func(_ context.Context, modulePath string) (string, error) {
			return filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(modulePath))))), "chromium"), nil
		},
		PublishStatus: func(_ context.Context, st StatusArtifact) error {
			published = append(published, st.Status)
			return nil
		},
		Log: func(m string) { logs = append(logs, m) },
	})
	if err != nil || status.Status != "ready" {
		t.Fatalf("Hydrate = %+v, err=%v", status, err)
	}
	if len(seenRegistries) != 2 || seenTokens[0] != strings.Repeat("t", 43) || seenTokens[1] != "" {
		t.Fatalf("unexpected registry fallback calls: reg=%v tokens=%v", seenRegistries, seenTokens)
	}
	target, err := os.Readlink(filepath.Join(root, "active"))
	if err != nil || target != filepath.Join("objects", "sha256-"+bundleSha) {
		t.Fatalf("active link = %q, err=%v", target, err)
	}
	readSt, err := ReadToolchainStatus(root)
	if err != nil || readSt == nil || readSt.Status != "ready" {
		t.Fatalf("ReadToolchainStatus = %+v, err=%v", readSt, err)
	}
	if len(published) != 3 || published[0] != "downloading" || published[1] != "verifying" || published[2] != "ready" {
		t.Fatalf("published = %v", published)
	}
}

func TestHydrateFailuresAndDigestChecks(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".octogee", "toolchains")
	pkgPath, lockPath, lockSha, groupsPath, groupsSha, _ := writePinnedInputs(t, home)

	_, err := Hydrate(context.Background(), HydrateOptions{
		Root:              root,
		PackageJsonPath:   pkgPath,
		PackageLockPath:   lockPath,
		PackageLockSha256: strings.Repeat("0", 64),
		GroupsPath:        groupsPath,
		GroupsSha256:      groupsSha,
		Log:               func(string) {},
	})
	var hErr *HydrationError
	if !errors.As(err, &hErr) || hErr.ReasonCode != "toolchain-lock-digest-mismatch" {
		t.Fatalf("expected digest mismatch, got %v", err)
	}

	_, err = Hydrate(context.Background(), HydrateOptions{
		Root:              root,
		PackageJsonPath:   pkgPath,
		PackageLockPath:   lockPath,
		PackageLockSha256: lockSha,
		GroupsPath:        groupsPath,
		GroupsSha256:      groupsSha,
		RegistryCredentialsProvider: func(context.Context) (fleetbroker.NPMRegistryCredentials, error) {
			return fleetbroker.NPMRegistryCredentials{
				RegistryURL: "https://attacker.example/npm/",
				Token:       strings.Repeat("t", 43),
				ExpiresAt:   "2099-01-01T00:00:00.000Z",
			}, nil
		},
		Log: func(string) {},
	})
	if !errors.As(err, &hErr) || hErr.ReasonCode != "npm-proxy-credentials-unavailable" {
		t.Fatalf("expected proxy cred unavailable, got %v", err)
	}
	st, _ := ReadToolchainStatus(root)
	if st == nil || st.Status != "pending" {
		t.Fatalf("expected pending status on credential wait, got %+v", st)
	}

	_, err = Hydrate(context.Background(), HydrateOptions{
		Root:              root,
		PackageJsonPath:   pkgPath,
		PackageLockPath:   lockPath,
		PackageLockSha256: lockSha,
		GroupsPath:        groupsPath,
		GroupsSha256:      groupsSha,
		RegistryCredentialsProvider: func(context.Context) (fleetbroker.NPMRegistryCredentials, error) {
			return fleetbroker.NPMRegistryCredentials{
				RegistryURL: "http://octogee-npm-cache-proxy.shared-test.svc.cluster.local:3005/",
				Token:       strings.Repeat("t", 43),
				ExpiresAt:   "2099-01-01T00:00:00.000Z",
			}, nil
		},
		InstallDependencies: func(_ context.Context, destination string, _ InstallDependenciesOptions) error {
			fakeInstall(t, destination)
			return os.WriteFile(filepath.Join(destination, "node_modules", ".bin", "claude"), []byte("#!/bin/sh\necho 'bad' >&2\nexit 1\n"), 0o755)
		},
		ResolveChromium: func(_ context.Context, modulePath string) (string, error) {
			return filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(modulePath))))), "chromium"), nil
		},
		Log: func(string) {},
	})
	if !errors.As(err, &hErr) || hErr.ReasonCode != "invalid-command-version:claude" {
		t.Fatalf("expected invalid-command-version:claude, got %v", err)
	}
	detail, _ := ReadToolchainDetail(root)
	if detail == nil || detail.ReasonCode != "invalid-command-version:claude" || !strings.Contains(detail.Diagnostic, "claude --version expected 2.1.347") {
		t.Fatalf("unexpected detail: %+v", detail)
	}
}

func TestHydratePicomatchStagingAndRealRepoManifest(t *testing.T) {
	realLock, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "gateway", "isolated-toolchain", "package-lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	realGroups, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "gateway", "isolated-toolchain", "groups.json"))
	if err != nil {
		t.Fatal(err)
	}
	var lockVal any
	if err := json.Unmarshal(realLock, &lockVal); err != nil {
		t.Fatal(err)
	}
	manifest, err := ParseIsolatedToolGroupsJSON(realGroups)
	if err != nil {
		t.Fatalf("ParseIsolatedToolGroupsJSON(real) = %v", err)
	}
	if _, err := ParseIsolatedToolchainLock(lockVal, manifest); err != nil {
		t.Fatalf("ParseIsolatedToolchainLock(real) = %v", err)
	}

	home := t.TempDir()
	pkgPath, lockPath, _, groupsPath, groupsSha, _ := writePinnedInputs(t, home)
	lock := fixtureLockMap()
	archive := "vendor/picomatch/picomatch-4.0.7-e1f8b86c.tgz"
	archiveBytes := []byte("patched archive")
	pkgs := lock["packages"].(map[string]any)
	pkgs["node_modules/picomatch"] = map[string]any{
		"name":      "@octogee/picomatch",
		"resolved":  "file:" + archive,
		"integrity": "sha512-" + base64.StdEncoding.EncodeToString([]byte("test-integrity")),
	}
	rawLock, _ := json.Marshal(lock)
	if err := os.MkdirAll(filepath.Dir(filepath.Join(home, archive)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, archive), archiveBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, rawLock, 0o600); err != nil {
		t.Fatal(err)
	}

	var stagedBytes []byte
	_, err = Hydrate(context.Background(), HydrateOptions{
		Root:              filepath.Join(home, "runtime"),
		PackageJsonPath:   pkgPath,
		PackageLockPath:   lockPath,
		PackageLockSha256: sha256Hex(rawLock),
		GroupsPath:        groupsPath,
		GroupsSha256:      groupsSha,
		RegistryCredentialsProvider: func(context.Context) (fleetbroker.NPMRegistryCredentials, error) {
			return fleetbroker.NPMRegistryCredentials{
				RegistryURL: "http://octogee-npm-cache-proxy.shared-test.svc.cluster.local:3005/",
				Token:       strings.Repeat("t", 43),
				ExpiresAt:   "2099-01-01T00:00:00.000Z",
			}, nil
		},
		InstallDependencies: func(_ context.Context, destination string, _ InstallDependenciesOptions) error {
			stagedBytes, _ = os.ReadFile(filepath.Join(destination, archive))
			fakeInstall(t, destination)
			return nil
		},
		ResolveChromium: func(_ context.Context, modulePath string) (string, error) {
			return filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(modulePath))))), "chromium"), nil
		},
		Log: func(string) {},
	})
	if err != nil || string(stagedBytes) != string(archiveBytes) {
		t.Fatalf("picomatch staging failed: err=%v staged=%q", err, string(stagedBytes))
	}
}

func TestHydrationLoopAndBrokerGuardsOverNetPipe(t *testing.T) {
	dir := t.TempDir()
	credPath := filepath.Join(dir, "cred")
	if err := os.WriteFile(credPath, []byte("cred-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := identity.WriteUserClaim(dir, identity.UserClaimRecord{
		SchemaVersion: 1,
		GatewayID:     "walter",
		OwnerUID:      "uid-alice",
		BuilderSlug:   "alice",
		ClaimedAt:     1,
	}); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"HOME":                                  dir,
		"OPENCLAW_DIR":                          dir,
		"GATEWAY_ID":                            "walter",
		"FLEET_CONTROLLER_PORT":                 "4111",
		"OCTOGEE_BUILDER_TOOLCHAIN_LOCK_SHA256": strings.Repeat("a", 64),
		"OCTOGEE_BUILDER_TOOL_GROUPS_SHA256":    strings.Repeat("b", 64),
		"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": credPath,
		"FLEET_BROKER_URL":                      "http://pipe",
	}
	cfg := ResolveConfig(func(k string) string { return env[k] })
	if cfg.BuilderSlug != "alice" || cfg.ReadinessURL != "http://127.0.0.1:4111/toolchain-ready" {
		t.Fatalf("unexpected ResolveConfig: %+v", cfg)
	}

	pl := newPipeListener()
	readyCount := 0
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/toolchain-ready" {
				readyCount++
				if readyCount < 2 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.URL.Path == "/internal/fleet/npm-registry-credentials" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"forbidden: ` + fleetbroker.RetiredVMBindingDenialReason + `"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}),
	}
	go func() { _ = srv.Serve(pl) }()
	defer func() {
		_ = srv.Close()
		_ = pl.Close()
	}()

	httpClient := &http.Client{Transport: &http.Transport{DialContext: pl.DialContext}}
	if ProbeUserInteractiveReadiness(context.Background(), "http://pipe/toolchain-ready", httpClient) {
		t.Fatal("expected first readiness probe false")
	}
	if !ProbeUserInteractiveReadiness(context.Background(), "http://pipe/toolchain-ready", httpClient) {
		t.Fatal("expected second readiness probe true")
	}

	var logs []string
	rawBroker := fleetbroker.NewClient("walter", "", fleetbroker.ClientOptions{
		LookupEnv:  func(k string) string { return env[k] },
		HTTPClient: httpClient,
	})
	guarded := GuardRetiredRuntimeBrokerClient(rawBroker, func(m string) { logs = append(logs, m) })
	_, err := guarded.NPMRegistryCredentials(context.Background(), "alice")
	if !isRuntimeRetired(err) {
		t.Fatalf("expected runtime-retired, got %v", err)
	}
	_, err2 := guarded.UIDForSlug(context.Background(), "alice")
	if !isRuntimeRetired(err2) || len(logs) != 1 {
		t.Fatalf("expected cached retirement without duplicate log: err=%v logs=%v", err2, logs)
	}

	var sleeps []time.Duration
	attempts := 0
	shutdownWaited := false
	err = RunHydrationLoop(context.Background(), LoopOptions{
		ProbeInteractiveReadiness: func(context.Context) bool { return true },
		Hydrate: func(_ context.Context, attempt int) (StatusArtifact, error) {
			attempts++
			if attempt < 3 {
				return StatusArtifact{}, hydrationErr("npm-install-failed", nil)
			}
			return StatusArtifact{SchemaVersion: 1, Status: "ready", UpdatedAt: "2026-08-30T00:00:00.000Z"}, nil
		},
		EnsureReadyPublished: func(context.Context, StatusArtifact) error { return nil },
		WriteStatus:          func(context.Context, string) error { return nil },
		Log:                  func(string) {},
		Sleep:                func(_ context.Context, d time.Duration) { sleeps = append(sleeps, d) },
		WaitForShutdown:      func(context.Context) { shutdownWaited = true },
		InitialBackoff:       10 * time.Millisecond,
		MaxBackoff:           20 * time.Millisecond,
	})
	if err != nil || attempts != 3 || !shutdownWaited || len(sleeps) != 2 || sleeps[0] != 10*time.Millisecond || sleeps[1] != 20*time.Millisecond {
		t.Fatalf("unexpected loop result: err=%v attempts=%d waited=%v sleeps=%v", err, attempts, shutdownWaited, sleeps)
	}
}
