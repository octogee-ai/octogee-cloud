package gatewayboot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

type fakeBgChild struct {
	pid        int
	done       chan struct{}
	once       sync.Once
	mu         sync.Mutex
	exited     bool
	code       int
	killedSigs []syscall.Signal
}

func newFakeBgChild(pid int) *fakeBgChild {
	return &fakeBgChild{
		pid:  pid,
		done: make(chan struct{}),
	}
}

func (f *fakeBgChild) PID() int {
	return f.pid
}

func (f *fakeBgChild) Kill(sig syscall.Signal) bool {
	f.mu.Lock()
	f.killedSigs = append(f.killedSigs, sig)
	exited := f.exited
	f.mu.Unlock()
	return !exited
}

func (f *fakeBgChild) exit(code int) {
	f.once.Do(func() {
		f.mu.Lock()
		f.exited = true
		f.code = code
		f.mu.Unlock()
		close(f.done)
	})
}

func (f *fakeBgChild) WaitForExit() int {
	<-f.done
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.code
}

func (f *fakeBgChild) HasExited() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exited
}

func (f *fakeBgChild) ExitCode() (int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.exited {
		return 0, false
	}
	return f.code, true
}

func (f *fakeBgChild) signals() []syscall.Signal {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]syscall.Signal, len(f.killedSigs))
	copy(out, f.killedSigs)
	return out
}

type fakeSignals struct {
	mu        sync.Mutex
	listeners map[syscall.Signal]map[int]func()
	nextID    int
}

func newFakeSignals() *fakeSignals {
	return &fakeSignals{listeners: make(map[syscall.Signal]map[int]func())}
}

func (s *fakeSignals) On(sig syscall.Signal, fn func()) func() {
	s.mu.Lock()
	id := s.nextID
	s.nextID++
	if s.listeners[sig] == nil {
		s.listeners[sig] = make(map[int]func())
	}
	s.listeners[sig][id] = fn
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.listeners[sig], id)
		s.mu.Unlock()
	}
}

func (s *fakeSignals) emit(sig syscall.Signal) {
	s.mu.Lock()
	var cbs []func()
	for _, fn := range s.listeners[sig] {
		cbs = append(cbs, fn)
	}
	s.mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
}

func (s *fakeSignals) count(sig syscall.Signal) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.listeners[sig])
}

type mockFS struct {
	mu       sync.Mutex
	files    map[string]string
	dirs     map[string]bool
	symlinks map[string]string
	lstats   map[string]*LstatInfo
	chmods   []string
	writes   []string
	copies   [][2]string
	unlinks  []string
	rms      []string
	renames  [][2]string
	symlnks  [][2]string
	mkdtemps int
}

func newMockFS() *mockFS {
	return &mockFS{
		files:    make(map[string]string),
		dirs:     make(map[string]bool),
		symlinks: make(map[string]string),
		lstats:   make(map[string]*LstatInfo),
	}
}

func (m *mockFS) Exists(p string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, f := m.files[p]
	_, l := m.lstats[p]
	return f || m.dirs[p] || l
}

func (m *mockFS) IsFile(p string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.files[p]
	return ok
}

func (m *mockFS) IsDirectory(p string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dirs[p]
}

func (m *mockFS) Lstat(p string) *LstatInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	if info, ok := m.lstats[p]; ok {
		return info
	}
	if target, ok := m.symlinks[p]; ok && target != "" {
		return &LstatInfo{IsSymbolicLink: true}
	}
	if _, ok := m.files[p]; ok {
		return &LstatInfo{IsSymbolicLink: false}
	}
	if m.dirs[p] {
		return &LstatInfo{IsSymbolicLink: false}
	}
	return nil
}

func (m *mockFS) Readlink(p string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.symlinks[p]
	if !ok {
		return "", os.ErrNotExist
	}
	return t, nil
}

func (m *mockFS) Mkdir(p string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dirs[p] = true
	return nil
}

func (m *mockFS) Chmod(p string, mode os.FileMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.chmods = append(m.chmods, p)
	return nil
}

func (m *mockFS) ReadFile(p string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.files[p]
	if !ok {
		return "", os.ErrNotExist
	}
	return v, nil
}

func (m *mockFS) WriteFile(p string, c string, mode os.FileMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[p] = c
	m.writes = append(m.writes, p)
	return nil
}

func (m *mockFS) AppendFile(p string, c string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[p] += c
	return nil
}

func (m *mockFS) CopyFile(src, dst string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[dst] = m.files[src]
	m.copies = append(m.copies, [2]string{src, dst})
	return nil
}

func (m *mockFS) Unlink(p string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.symlinks, p)
	delete(m.lstats, p)
	delete(m.files, p)
	m.unlinks = append(m.unlinks, p)
	return nil
}

func (m *mockFS) RmAll(p string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, p)
	delete(m.dirs, p)
	delete(m.symlinks, p)
	delete(m.lstats, p)
	m.rms = append(m.rms, p)
	return nil
}

func (m *mockFS) Symlink(target, linkPath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.symlinks[linkPath] = target
	m.symlnks = append(m.symlnks, [2]string{target, linkPath})
	return nil
}

func (m *mockFS) Rename(oldPath, newPath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.renames = append(m.renames, [2]string{oldPath, newPath})
	delete(m.lstats, oldPath)
	return nil
}

func (m *mockFS) Mkdtemp(dir, pattern string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mkdtemps++
	return filepath.Join(dir, pattern+"abcdef"), nil
}

type runCall struct {
	cmd  string
	args []string
	opts SpawnRunOptions
}

type bgCall struct {
	cmd  string
	args []string
	env  map[string]string
}

type mockSpawn struct {
	mu        sync.Mutex
	runCalls  []runCall
	bgCalls   []bgCall
	runFn     func(cmd string, args []string, opts SpawnRunOptions) (SpawnRunResult, error)
	spawnBgFn func(cmd string, args []string, env map[string]string) BackgroundChildHandle
}

func (s *mockSpawn) Run(cmd string, args []string, opts SpawnRunOptions) (SpawnRunResult, error) {
	s.mu.Lock()
	cp := make([]string, len(args))
	copy(cp, args)
	s.runCalls = append(s.runCalls, runCall{cmd: cmd, args: cp, opts: opts})
	fn := s.runFn
	s.mu.Unlock()
	if fn != nil {
		return fn(cmd, cp, opts)
	}
	return SpawnRunResult{Status: 0}, nil
}

func (s *mockSpawn) SpawnBackground(cmd string, args []string, env map[string]string) BackgroundChildHandle {
	s.mu.Lock()
	cp := make([]string, len(args))
	copy(cp, args)
	s.bgCalls = append(s.bgCalls, bgCall{cmd: cmd, args: cp, env: cloneEnv(env)})
	fn := s.spawnBgFn
	s.mu.Unlock()
	if fn != nil {
		return fn(cmd, cp, env)
	}
	return newFakeBgChild(100)
}

func (s *mockSpawn) ranScripts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.runCalls))
	for _, c := range s.runCalls {
		if len(c.args) > 0 {
			out = append(out, c.args[0])
		}
	}
	return out
}

func (s *mockSpawn) bgSnapshot() []bgCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]bgCall, len(s.bgCalls))
	copy(out, s.bgCalls)
	return out
}

type testHarness struct {
	deps            *BootDeps
	fs              *mockFS
	spawn           *mockSpawn
	sigs            *fakeSignals
	mu              sync.Mutex
	logs            []string
	stderr          []string
	sleepCnt        int
	policyCalls     int
	quarantineCalls int
	execveErr       error
	execCalls       []bgCall
	fetchFn         func(ctx context.Context, url string) (bool, error)
}

func newTestHarness(env map[string]string) *testHarness {
	if env == nil {
		env = map[string]string{}
	}
	mfs := newMockFS()
	msp := &mockSpawn{}
	sigs := newFakeSignals()
	h := &testHarness{
		fs:    mfs,
		spawn: msp,
		sigs:  sigs,
	}
	deps := &BootDeps{
		Env:   env,
		Paths: NewDefaultBootPaths(env),
		FS:    mfs,
		Spawn: msp,
		Execve: func(file string, args []string, env map[string]string) error {
			h.mu.Lock()
			h.execCalls = append(h.execCalls, bgCall{cmd: file, args: args, env: env})
			err := h.execveErr
			h.mu.Unlock()
			if err != nil {
				return err
			}
			return errors.New("execve-called")
		},
		Fetch: func(ctx context.Context, rawURL string) (bool, error) {
			if h.fetchFn != nil {
				return h.fetchFn(ctx, rawURL)
			}
			return true, nil
		},
		Sleep: func(_ context.Context, _ time.Duration) {
			h.mu.Lock()
			h.sleepCnt++
			h.mu.Unlock()
		},
		Log: func(msg string) {
			h.mu.Lock()
			h.logs = append(h.logs, msg)
			h.mu.Unlock()
		},
		Stderr: func(msg string) {
			h.mu.Lock()
			h.stderr = append(h.stderr, msg)
			h.mu.Unlock()
		},
		Signals: sigs,
		ApplyClassPolicy: func(context.Context, map[string]string) error {
			h.mu.Lock()
			h.policyCalls++
			h.mu.Unlock()
			return nil
		},
		QuarantineUserCronJobs: func(context.Context, map[string]string) error {
			h.mu.Lock()
			h.quarantineCalls++
			h.mu.Unlock()
			return nil
		},
		BeginWorkspaceIdentityBoot: func(map[string]string) error { return nil },
		HealthPollInterval:         5 * time.Millisecond,
		HealthFetchTimeout:         50 * time.Millisecond,
		RetryDelay:                 5 * time.Millisecond,
		SupervisorRestartDelay:     5 * time.Millisecond,
		PrestopFlushTimeout:        100 * time.Millisecond,
	}
	h.deps = deps
	return h
}

func runnerHeartbeatDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "runner-heartbeats-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestEnvAndClass(t *testing.T) {
	if DualReadGatewayClass("builder") != "isolated" || DualReadGatewayClass("shared") != "shared" {
		t.Fatal("DualReadGatewayClass mismatch")
	}
	if ResolveRawGatewayClass(map[string]string{}) != "shared" || ResolveRawGatewayClass(map[string]string{"GATEWAY_CLASS": "builder"}) != "isolated" {
		t.Fatal("ResolveRawGatewayClass mismatch")
	}

	h := newTestHarness(map[string]string{
		"GATEWAY_CLASS":          "builder",
		"GATEWAY_PROFILE":        "builder",
		"OPENCLAW_STATE_DIR":     "/stale",
		"GATEWAY_EPHEMERAL_HOME": "true",
	})
	val, err := PrepareBaseEnvAndValidate(h.deps)
	if err != nil {
		t.Fatal(err)
	}
	if val.GatewayClass != GatewayClassIsolated || val.GatewayProfile != GatewayProfileIsolated || val.OpenClawDir != DefaultOpenClawDir {
		t.Fatalf("unexpected validated env: %+v", val)
	}
	if h.deps.Env["OPENCLAW_DIR"] != DefaultOpenClawDir || h.deps.Env["OPENCLAW_STATE_DIR"] != DefaultOpenClawDir {
		t.Fatal("OPENCLAW_DIR/STATE_DIR not pinned")
	}
	if len(h.fs.rms) != 1 || h.fs.rms[0] != "/home/node/.openclaw/prestop-finished" {
		t.Fatalf("expected prestop-finished removed, got %v", h.fs.rms)
	}

	badClass := newTestHarness(map[string]string{"GATEWAY_CLASS": "operator"})
	if _, err := PrepareBaseEnvAndValidate(badClass.deps); err == nil || !strings.Contains(strings.Join(badClass.stderr, ""), "FATAL: GATEWAY_CLASS must be shared or isolated") {
		t.Fatalf("expected GATEWAY_CLASS failure, got %v", err)
	}

	noTok := newTestHarness(map[string]string{})
	if _, err := ConfigureRuntimeEnv(noTok.deps, GatewayClassShared, DefaultOpenClawDir); err == nil || !strings.Contains(strings.Join(noTok.stderr, ""), "FATAL: OPENCLAW_GATEWAY_TOKEN is empty or unset.") {
		t.Fatalf("expected token failure, got %v", err)
	}

	iso := newTestHarness(map[string]string{"OPENCLAW_GATEWAY_TOKEN": "tok-iso", "OPENCLAW_CONFIG_PATH": "/ignored.json"})
	cfg, err := ConfigureRuntimeEnv(iso.deps, GatewayClassIsolated, DefaultOpenClawDir)
	if err != nil || cfg != "/home/node/.openclaw/system_config/openclaw.json" || iso.deps.Env["OCTOGEE_POD_RELAY_TOKEN"] != "tok-iso" {
		t.Fatalf("ConfigureRuntimeEnv isolated failed: cfg=%s err=%v", cfg, err)
	}
}

func TestEarlyHandoff(t *testing.T) {
	h := newTestHarness(map[string]string{})
	h.fs.lstats[h.deps.Paths.SharedMaintenanceMarker] = &LstatInfo{IsSymbolicLink: true}
	if err := RunSharedMaintenanceGate(h.deps, "shared"); err != nil {
		t.Fatal(err)
	}
	if got := h.spawn.ranScripts(); !reflect.DeepEqual(got, []string{BootEntrypoints.SharedMaintenanceStartup}) {
		t.Fatalf("unexpected scripts: %v", got)
	}

	hFail := newTestHarness(map[string]string{})
	hFail.fs.lstats[hFail.deps.Paths.SharedMaintenanceMarker] = &LstatInfo{}
	hFail.spawn.runFn = func(string, []string, SpawnRunOptions) (SpawnRunResult, error) {
		return SpawnRunResult{Status: 42}, nil
	}
	err := RunSharedMaintenanceGate(hFail.deps, "shared")
	var be *BootExitError
	if !errors.As(err, &be) || be.ExitCode != 42 {
		t.Fatalf("expected BootExitError(42), got %v", err)
	}

	hx2 := newTestHarness(map[string]string{"GATEWAY_COMPUTER_DESKTOP": "x11"})
	if err := MaybeHandoffX11Desktop(hx2.deps, "isolated"); err == nil || err.Error() != "execve-called" {
		t.Fatalf("expected execve error, got %v", err)
	}
	if len(hx2.execCalls) != 1 || hx2.execCalls[0].cmd != hx2.deps.Paths.HobbyDesktopBinary {
		t.Fatalf("unexpected exec calls: %+v", hx2.execCalls)
	}
}

func TestWorkspaceFS(t *testing.T) {
	h := newTestHarness(map[string]string{"GATEWAY_ID": "gw-1", "GIT_SSH_HOST": "gitea.local"})
	gwID, err := EnsureWorkspaceStructure(h.deps, DefaultOpenClawDir)
	if err != nil || gwID != "gw-1" {
		t.Fatalf("EnsureWorkspaceStructure = %q, %v", gwID, err)
	}
	if !h.fs.IsFile("/home/node/.openclaw/secrets/mattermost-accounts.json") {
		t.Fatal("expected mattermost-accounts.json created")
	}

	if err := WriteGiteaSshConfig(h.deps, GatewayClassIsolated, DefaultOpenClawDir, "alice-1"); err != nil {
		t.Fatal(err)
	}
	sshCfg, _ := h.fs.ReadFile("/home/node/.ssh/config")
	if !strings.Contains(sshCfg, "IdentityFile /home/node/.openclaw/customer-keys/alice-1/id_ed25519") {
		t.Fatalf("unexpected ssh config: %s", sshCfg)
	}
	if err := WriteGiteaSshConfig(h.deps, GatewayClassIsolated, DefaultOpenClawDir, "../escape"); err == nil {
		t.Fatal("expected bad slug error")
	}

	quarantine := newTestHarness(map[string]string{"TMPDIR": "/var/tmp"})
	quarantine.fs.lstats["/home/node/.openclaw/system_config/npm"] = &LstatInfo{IsSymbolicLink: false}
	if err := PrepareCanonicalPluginRoots(quarantine.deps, GatewayClassIsolated, DefaultOpenClawDir, "/home/node/.openclaw/system_config/openclaw.json", false); err != nil {
		t.Fatal(err)
	}
	if len(quarantine.fs.renames) != 1 || quarantine.fs.renames[0][1] != "/var/tmp/openclaw-system-config.abcdef/npm" {
		t.Fatalf("unexpected renames: %+v", quarantine.fs.renames)
	}

	proj := newTestHarness(map[string]string{})
	proj.fs.dirs["/octogee/extensions"] = true
	proj.fs.dirs["/opt/openclaw-runtime-deps/npm"] = true
	proj.fs.symlinks["/home/node/.openclaw/extensions"] = "/octogee/extensions"
	proj.fs.symlinks["/home/node/.openclaw/npm"] = "/retired/npm"
	if err := ProjectImagePlugins(proj.deps, DefaultOpenClawDir); err != nil {
		t.Fatal(err)
	}
	if len(proj.fs.unlinks) != 1 || proj.fs.unlinks[0] != "/home/node/.openclaw/npm" {
		t.Fatalf("expected only stale npm unlinked, got %v", proj.fs.unlinks)
	}
}

func TestProcessSupervisorAndShutdown(t *testing.T) {
	h := newTestHarness(map[string]string{})
	sup := NewProcessSupervisor(h.deps)
	defer sup.Dispose()

	primary := newFakeBgChild(100)
	aux := newFakeBgChild(101)
	sup.TrackChild(primary)
	sup.TrackChild(aux)
	sup.SetPrimaryOpenClaw(primary)

	h.sigs.emit(syscall.SIGTERM)
	h.sigs.emit(syscall.SIGINT)
	h.sigs.emit(syscall.SIGTERM)

	termLogs := 0
	h.mu.Lock()
	for _, l := range h.logs {
		if strings.Contains(l, "received SIGTERM") {
			termLogs++
		}
	}
	h.mu.Unlock()
	if termLogs != 1 {
		t.Fatalf("expected 1 received SIGTERM log, got %d", termLogs)
	}
	if !reflect.DeepEqual(primary.signals(), []syscall.Signal{syscall.SIGTERM}) || !reflect.DeepEqual(aux.signals(), []syscall.Signal{syscall.SIGTERM}) {
		t.Fatalf("unexpected signals: primary=%v aux=%v", primary.signals(), aux.signals())
	}
	primary.exit(17)
	if code := sup.WaitForShutdown(); code != 17 {
		t.Fatalf("WaitForShutdown = %d, want 17", code)
	}
	sup.Dispose()
	if h.sigs.count(syscall.SIGTERM) != 0 || h.sigs.count(syscall.SIGINT) != 0 {
		t.Fatal("expected signal listeners disposed")
	}
}

func TestExitWhenOpenClawDies(t *testing.T) {
	h := newTestHarness(map[string]string{})
	sup := NewProcessSupervisor(h.deps)
	defer sup.Dispose()
	openclaw := newFakeBgChild(300)
	aux := newFakeBgChild(301)
	sup.TrackChild(openclaw)
	sup.TrackChild(aux)
	sup.SetPrimaryOpenClaw(openclaw)
	h.spawn.runFn = func(string, []string, SpawnRunOptions) (SpawnRunResult, error) {
		return SpawnRunResult{Status: 124, TimedOut: true}, nil
	}

	go func() {
		time.Sleep(10 * time.Millisecond)
		openclaw.exit(0)
	}()
	status := ExitWhenOpenClawDies(h.deps, sup, openclaw)
	if status != 1 {
		t.Fatalf("status = %d, want 1", status)
	}
	if len(aux.signals()) != 1 || aux.signals()[0] != syscall.SIGTERM {
		t.Fatalf("expected SIGTERM to aux, got %v", aux.signals())
	}
}

func TestRunGatewayBootShared(t *testing.T) {
	h := newTestHarness(map[string]string{
		"GATEWAY_CLASS":                "shared",
		"GATEWAY_ID":                   "gw-shared-1",
		"OPENCLAW_GATEWAY_TOKEN":       "tok-shared",
		"BUILD_SHA":                    "sha-123",
		"OCTOGEE_RUNNER_HEARTBEAT_DIR": runnerHeartbeatDir(t),
		"OCTOGEE_RUNNER_METRICS_PORT":  "0",
	})
	h.fs.dirs["/octogee/extensions"] = true
	h.fs.dirs["/opt/openclaw-runtime-deps/npm"] = true
	h.fs.files["/home/node/.openclaw/openclaw.json"] = "{}"

	openclaw := newFakeBgChild(500)
	h.spawn.spawnBgFn = func(cmd string, _ []string, _ map[string]string) BackgroundChildHandle {
		if cmd == "openclaw" {
			return openclaw
		}
		return newFakeBgChild(501)
	}

	var identityBootCalled bool
	h.deps.BeginWorkspaceIdentityBoot = func(env map[string]string) error {
		identityBootCalled = true
		return nil
	}

	done := make(chan int, 1)
	go func() {
		code, err := RunGatewayBoot(h.deps)
		if err != nil {
			t.Errorf("RunGatewayBoot error: %v", err)
		}
		done <- code
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		foundFleet := false
		for _, c := range h.spawn.bgSnapshot() {
			if c.cmd == "/octogee/gateway/shared-auxiliary-runner.sh" && len(c.args) == 1 && c.args[0] == BootEntrypoints.Provisioner {
				foundFleet = true
				break
			}
		}
		if foundFleet {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	openclaw.exit(9)
	if code := <-done; code != 9 {
		t.Fatalf("boot exit code = %d, want 9", code)
	}
	if !identityBootCalled {
		t.Fatal("expected BeginWorkspaceIdentityBoot called")
	}
	if h.policyCalls != 2 || h.quarantineCalls != 1 {
		t.Fatalf("expected 2 ApplyClassPolicy and 1 QuarantineUserCronJobs calls, got policy=%d quarantine=%d", h.policyCalls, h.quarantineCalls)
	}

	wantScripts := []string{
		BootEntrypoints.RecoverLocks,
		BootEntrypoints.PreBootConfig,
		BootEntrypoints.PrepareOpenclawSqliteJournals,
		BootEntrypoints.OpenclawBootSentinel,
		BootEntrypoints.OpenclawBootSentinel,
		BootEntrypoints.PrestopFlush,
	}
	if got := h.spawn.ranScripts(); !reflect.DeepEqual(got, wantScripts) {
		t.Fatalf("ranScripts = %v, want %v", got, wantScripts)
	}
}

func TestRunGatewayBootIsolatedAndDurableRebuildHeld(t *testing.T) {
	for _, held := range []bool{false, true} {
		hbDir := runnerHeartbeatDir(t)
		h := newTestHarness(map[string]string{
			"GATEWAY_CLASS":                "builder",
			"GATEWAY_PROFILE":              "builder",
			"GATEWAY_ID":                   "gw-iso-1",
			"OPENCLAW_GATEWAY_TOKEN":       "tok-iso",
			"GATEWAY_EPHEMERAL_HOME":       "true",
			"OCTOGEE_RUNNER_HEARTBEAT_DIR": hbDir,
			"OCTOGEE_RUNNER_METRICS_PORT":  "0",
		})
		h.fs.dirs["/octogee/extensions"] = true
		h.fs.dirs["/opt/openclaw-runtime-deps/npm"] = true
		h.spawn.runFn = func(_ string, args []string, _ SpawnRunOptions) (SpawnRunResult, error) {
			if len(args) > 0 && args[0] == BootEntrypoints.UserIdentity {
				if held {
					return SpawnRunResult{Status: 0, Stdout: "alice\ndurable-rebuild-held\n"}, nil
				}
				return SpawnRunResult{Status: 0, Stdout: "alice\n"}, nil
			}
			return SpawnRunResult{Status: 0}, nil
		}

		primary := newFakeBgChild(600)
		h.spawn.spawnBgFn = func(_ string, args []string, _ map[string]string) BackgroundChildHandle {
			if len(args) == 1 && args[0] == BootEntrypoints.SurgeOpenclawSupervisor {
				return primary
			}
			return newFakeBgChild(601)
		}

		done := make(chan int, 1)
		go func() {
			code, err := RunGatewayBoot(h.deps)
			if err != nil {
				t.Errorf("RunGatewayBoot error: %v", err)
			}
			done <- code
		}()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			found := false
			for _, c := range h.spawn.bgSnapshot() {
				if len(c.args) == 1 && c.args[0] == BootEntrypoints.SystemConfigWatch {
					found = true
					break
				}
			}
			if found {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		h.sigs.emit(syscall.SIGTERM)
		primary.exit(0)
		if code := <-done; code != 0 {
			t.Fatalf("held=%v code=%d want 0", held, code)
		}

		scripts := h.spawn.ranScripts()
		if held {
			if h.deps.Env["OCTOGEE_DURABLE_REBUILD_HELD"] != "true" {
				t.Fatal("expected OCTOGEE_DURABLE_REBUILD_HELD=true")
			}
			for _, forbidden := range []string{
				BootEntrypoints.ClaimEphemeralWriter,
				BootEntrypoints.SystemConfigRestore,
				BootEntrypoints.ConfiguredUserBootstrap,
				BootEntrypoints.IsolatedRuntimeStateRestore,
				BootEntrypoints.AgentAnchorRestore,
			} {
				for _, s := range scripts {
					if s == forbidden {
						t.Fatalf("held mode ran forbidden script %s", forbidden)
					}
				}
			}
			if h.policyCalls != 1 || h.quarantineCalls != 0 {
				t.Fatalf("held mode expected 1 ApplyClassPolicy and 0 QuarantineUserCronJobs calls, got policy=%d quarantine=%d", h.policyCalls, h.quarantineCalls)
			}
		} else {
			if _, ok := h.deps.Env["OCTOGEE_DURABLE_REBUILD_HELD"]; ok {
				t.Fatal("expected OCTOGEE_DURABLE_REBUILD_HELD unset")
			}
			if h.policyCalls != 2 || h.quarantineCalls != 0 {
				t.Fatalf("isolated expected 2 ApplyClassPolicy and 0 QuarantineUserCronJobs calls, got policy=%d quarantine=%d", h.policyCalls, h.quarantineCalls)
			}
			want := []string{
				BootEntrypoints.UserIdentity,
				BootEntrypoints.CleanUserProjectPlaceholders,
				BootEntrypoints.ClaimEphemeralWriter,
				BootEntrypoints.RecoverLocks,
				BootEntrypoints.SystemConfigRestore,
				BootEntrypoints.ConfiguredUserBootstrap,
				BootEntrypoints.IsolatedRuntimeStateRestore,
				BootEntrypoints.AgentAnchorRestore,
				"-C",
				"-C",
				BootEntrypoints.PreBootConfig,
				BootEntrypoints.EnsureConfiguredAgentRuntimeDirs,
				BootEntrypoints.UserClaim,
			}
			if !reflect.DeepEqual(scripts, want) {
				t.Fatalf("isolated scripts = %v, want %v", scripts, want)
			}
		}
	}
}

func TestFirstRunOnlyOnIsolatedBoot(t *testing.T) {
	for _, class := range []GatewayClass{GatewayClassShared, GatewayClassIsolated} {
		t.Run(string(class), func(t *testing.T) {
			home := t.TempDir()
			if err := os.WriteFile(filepath.Join(home, ".credentials.json"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			h := newTestHarness(map[string]string{"HOME": home, "CLAUDE_CONFIG_DIR": home, "CLAUDE_BIN": filepath.Join(home, "absent")})
			child := newFakeBgChild(100)
			h.spawn.spawnBgFn = func(string, []string, map[string]string) BackgroundChildHandle { return child }
			sup := NewProcessSupervisor(h.deps)
			defer func() { sup.Dispose(); child.exit(0); sup.wg.Wait() }()
			if err := StartAuxiliaryRunners(h.deps, sup, class); err != nil {
				t.Fatal(err)
			}
			_, err := os.Stat(filepath.Join(home, ".claude.json"))
			if class == GatewayClassIsolated && err != nil || class == GatewayClassShared && !os.IsNotExist(err) {
				t.Fatalf("unexpected first-run config: %v", err)
			}
			if calls := h.spawn.ranScripts(); len(calls) != 0 {
				t.Fatalf("unexpected startup helper: %v", calls)
			}
		})
	}
}

func TestRestoreOrSeedRuntimeStatePassesSharedAnchorCacheEnv(t *testing.T) {
	h := newTestHarness(map[string]string{
		"GATEWAY_CLASS": "isolated",
		"GATEWAY_ID":    "gw-alice",
	})
	var stateCachePath, anchorCachePath string
	h.spawn.runFn = func(_ string, args []string, opts SpawnRunOptions) (SpawnRunResult, error) {
		if len(args) > 0 {
			switch args[0] {
			case BootEntrypoints.IsolatedRuntimeStateRestore:
				stateCachePath = opts.Env[runtimerestore.PrebootAnchorsCacheEnv]
			case BootEntrypoints.AgentAnchorRestore:
				anchorCachePath = opts.Env[runtimerestore.PrebootAnchorsCacheEnv]
			}
		}
		return SpawnRunResult{Status: 0}, nil
	}

	err := RestoreOrSeedRuntimeState(h.deps, RestoreOrSeedOptions{
		GatewayClass:       GatewayClassIsolated,
		GatewayID:          "gw-alice",
		BuilderSlug:        "alice",
		OpenClawConfigPath: "/home/node/.openclaw/openclaw.json",
		Ctx:                context.Background(),
	})
	if err != nil {
		t.Fatalf("RestoreOrSeedRuntimeState failed: %v", err)
	}
	if stateCachePath == "" || stateCachePath != anchorCachePath {
		t.Fatalf("expected matching anchor cache env across restore steps, got state=%q anchor=%q", stateCachePath, anchorCachePath)
	}
	expectedDir := filepath.Dir(stateCachePath)
	cleaned := false
	for _, rm := range h.fs.rms {
		if rm == expectedDir {
			cleaned = true
			break
		}
	}
	if !cleaned {
		t.Fatalf("expected anchor cache dir %q to be cleaned up, rms=%v", expectedDir, h.fs.rms)
	}
}

func TestPublishGatewayTokenAndHarden(t *testing.T) {
	skip := newTestHarness(map[string]string{"GATEWAY_ID": "gw-1", "GCP_PROJECT_ID": "p1"})
	called := false
	skip.deps.PublishGatewayToken = func(context.Context, map[string]string, func(string)) int {
		called = true
		return 0
	}
	if err := PublishGatewayTokenAndHarden(skip.deps, "gw-1", "/tmp/cfg.json", context.Background()); err != nil {
		t.Fatalf("skip err = %v", err)
	}
	if called {
		t.Fatal("expected publish skipped when flag unset")
	}

	okH := newTestHarness(map[string]string{
		"GATEWAY_ID":                          "gw-1",
		"GCP_PROJECT_ID":                      "p1",
		"GATEWAY_AUTH_SECRET_MANAGER_PUBLISH": "true",
	})
	okH.deps.PublishGatewayToken = func(context.Context, map[string]string, func(string)) int { return 0 }
	if err := PublishGatewayTokenAndHarden(okH.deps, "gw-1", "/tmp/cfg.json", context.Background()); err != nil {
		t.Fatalf("ok err = %v", err)
	}
	if !strings.Contains(strings.Join(okH.logs, "\n"), "gateway auth token published to Secret Manager (gateway-auth-token-gw-1)") {
		t.Fatalf("missing publish log: %v", okH.logs)
	}

	fatalH := newTestHarness(map[string]string{
		"GATEWAY_ID":                          "gw-1",
		"GCP_PROJECT_ID":                      "p1",
		"GATEWAY_AUTH_SECRET_MANAGER_PUBLISH": "1",
	})
	fatalH.deps.PublishGatewayToken = func(context.Context, map[string]string, func(string)) int { return 2 }
	err := PublishGatewayTokenAndHarden(fatalH.deps, "gw-1", "/tmp/cfg.json", context.Background())
	var be *BootExitError
	if !errors.As(err, &be) || be.ExitCode != 1 {
		t.Fatalf("expected BootExitError(1), got %v", err)
	}

	warnH := newTestHarness(map[string]string{
		"GATEWAY_ID":                          "gw-1",
		"GCP_PROJECT_ID":                      "p1",
		"GATEWAY_AUTH_SECRET_MANAGER_PUBLISH": "true",
	})
	warnH.deps.PublishGatewayToken = func(context.Context, map[string]string, func(string)) int { return 1 }
	if err := PublishGatewayTokenAndHarden(warnH.deps, "gw-1", "/tmp/cfg.json", context.Background()); err != nil {
		t.Fatalf("transient err = %v", err)
	}
	if !strings.Contains(strings.Join(warnH.logs, "\n"), "WARN: publish-gateway-token exit=1 (transient)") {
		t.Fatalf("missing transient warning: %v", warnH.logs)
	}
}
