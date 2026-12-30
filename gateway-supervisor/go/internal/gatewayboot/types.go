package gatewayboot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/classpolicy"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/cronquarantine"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/publishgatewaytoken"
)

type GatewayClass string

const (
	GatewayClassShared   GatewayClass = "shared"
	GatewayClassIsolated GatewayClass = "isolated"
)

type GatewayProfile string

const (
	GatewayProfileStandard GatewayProfile = "standard"
	GatewayProfileIsolated GatewayProfile = "isolated"
)

const (
	DefaultOpenClawDir            = "/home/node/.openclaw"
	DefaultScriptsEntrypointsDir  = "/octogee/scripts/entrypoints"
	DefaultRetryDelay             = 5 * time.Second
	DefaultSupervisorRestartDelay = 5 * time.Second
	DefaultHealthPollInterval     = 1 * time.Second
	DefaultHealthFetchTimeout     = 2 * time.Second
	DefaultPrestopFlushTimeout    = 10 * time.Second
)

var BootEntrypoints = struct {
	SharedMaintenanceStartup         string
	PrestopFlush                     string
	UserIdentity                     string
	CleanUserProjectPlaceholders     string
	ClaimEphemeralWriter             string
	RecoverLocks                     string
	SystemConfigRestore              string
	ConfiguredUserBootstrap          string
	IsolatedRuntimeStateRestore      string
	AgentAnchorRestore               string
	PreBootConfig                    string
	EnsureConfiguredAgentRuntimeDirs string
	UserClaim                        string
	GithubCliAuthHydrate             string
	SurgeOpenclawSupervisor          string
	PrepareOpenclawSqliteJournals    string
	OpenclawBootSentinel             string
	Provisioner                      string
	IsolatedToolchainHydrator        string
	ByosubSyncbackRunner             string
	SystemConfigWatch                string
}{
	SharedMaintenanceStartup:         "/octogee/scripts/entrypoints/shared-maintenance-startup.ts",
	PrestopFlush:                     "/octogee/scripts/entrypoints/prestop-flush.ts",
	UserIdentity:                     "/octogee/scripts/entrypoints/user-identity.ts",
	CleanUserProjectPlaceholders:     "/octogee/scripts/entrypoints/clean-user-project-placeholders.ts",
	ClaimEphemeralWriter:             "/octogee/scripts/entrypoints/claim-ephemeral-writer.ts",
	RecoverLocks:                     "/octogee/scripts/entrypoints/recover-restarted-gateway-container-locks.ts",
	SystemConfigRestore:              "/octogee/scripts/entrypoints/system-config-restore.ts",
	ConfiguredUserBootstrap:          "/octogee/scripts/entrypoints/configured-user-bootstrap.ts",
	IsolatedRuntimeStateRestore:      "/octogee/scripts/entrypoints/isolated-runtime-state-restore.ts",
	AgentAnchorRestore:               "/octogee/scripts/entrypoints/agent-anchor-restore.ts",
	PreBootConfig:                    "/octogee/scripts/entrypoints/pre-boot-config.ts",
	EnsureConfiguredAgentRuntimeDirs: "/octogee/scripts/entrypoints/ensure-configured-agent-runtime-dirs.ts",
	UserClaim:                        "/octogee/scripts/entrypoints/user-claim.ts",
	GithubCliAuthHydrate:             "/octogee/scripts/entrypoints/github-cli-auth-hydrate.ts",
	SurgeOpenclawSupervisor:          "/octogee/scripts/entrypoints/surge-openclaw-supervisor.ts",
	PrepareOpenclawSqliteJournals:    "/octogee/scripts/entrypoints/prepare-openclaw-sqlite-journals.ts",
	OpenclawBootSentinel:             "/octogee/scripts/entrypoints/openclaw-boot-sentinel.ts",
	Provisioner:                      "/octogee/scripts/entrypoints/provisioner.ts",
	IsolatedToolchainHydrator:        "/octogee/scripts/entrypoints/isolated-toolchain-hydrator.ts",
	ByosubSyncbackRunner:             "/octogee/scripts/entrypoints/byosub-syncback-runner.ts",
	SystemConfigWatch:                "/octogee/scripts/entrypoints/system-config-watch.ts",
}

type BootExitError struct {
	ExitCode int
}

func (e *BootExitError) Error() string {
	return fmt.Sprintf("gateway boot exited with status %d", e.ExitCode)
}

type BootPaths struct {
	OpenClawDir             string
	HomeDir                 string
	BundledRunner           string
	SharedAuxiliaryRunner   string
	SharedMaintenanceMarker string
	HobbyDesktopBinary      string
	OpenClawTemplate        string
	ImageExtensionsDir      string
	RuntimeDepsNpmDir       string
	ScriptsEntrypointsDir   string
	GitBinary               string
	OpenClawBinary          string
	ClaudeBinary            string
	ClaudeConfigDir         string
}

type SpawnRunOptions struct {
	Env           map[string]string
	Cwd           string
	CaptureStdout bool
	Timeout       time.Duration
	Ctx           context.Context
}

type SpawnRunResult struct {
	Status   int
	Stdout   string
	TimedOut bool
}

type BackgroundChildHandle interface {
	PID() int
	Kill(sig syscall.Signal) bool
	WaitForExit() int
	HasExited() bool
	ExitCode() (int, bool)
}

type LstatInfo struct {
	IsSymbolicLink bool
}

type BootFS interface {
	Exists(filePath string) bool
	IsFile(filePath string) bool
	IsDirectory(filePath string) bool
	Lstat(filePath string) *LstatInfo
	Readlink(filePath string) (string, error)
	Mkdir(dirPath string) error
	Chmod(filePath string, mode os.FileMode) error
	ReadFile(filePath string) (string, error)
	WriteFile(filePath string, content string, mode os.FileMode) error
	AppendFile(filePath string, content string) error
	CopyFile(src string, dest string) error
	Unlink(filePath string) error
	RmAll(targetPath string) error
	Symlink(target string, linkPath string) error
	Rename(oldPath string, newPath string) error
	Mkdtemp(dir string, pattern string) (string, error)
}

type BootSpawn interface {
	Run(command string, args []string, options SpawnRunOptions) (SpawnRunResult, error)
	SpawnBackground(command string, args []string, env map[string]string) BackgroundChildHandle
}

type BootSignals interface {
	On(sig syscall.Signal, listener func()) func()
}

type BootFetch func(ctx context.Context, url string) (bool, error)

type BootDeps struct {
	Env                        map[string]string
	Paths                      BootPaths
	FS                         BootFS
	Spawn                      BootSpawn
	Execve                     func(file string, args []string, env map[string]string) error
	Fetch                      BootFetch
	Sleep                      func(ctx context.Context, d time.Duration)
	Log                        func(message string)
	Stderr                     func(message string)
	Signals                    BootSignals
	ApplyClassPolicy           func(ctx context.Context, env map[string]string) error
	QuarantineUserCronJobs     func(ctx context.Context, env map[string]string) error
	BeginWorkspaceIdentityBoot func(env map[string]string) error
	PublishGatewayToken        func(ctx context.Context, env map[string]string, log func(string)) int
	HealthPollInterval         time.Duration
	HealthFetchTimeout         time.Duration
	RetryDelay                 time.Duration
	SupervisorRestartDelay     time.Duration
	PrestopFlushTimeout        time.Duration
}

func ResolveEntrypoint(paths BootPaths, canonicalPath string) string {
	if paths.ScriptsEntrypointsDir == DefaultScriptsEntrypointsDir ||
		!strings.HasPrefix(canonicalPath, DefaultScriptsEntrypointsDir+"/") {
		return canonicalPath
	}
	return filepath.Join(paths.ScriptsEntrypointsDir, canonicalPath[len(DefaultScriptsEntrypointsDir)+1:])
}

func FormatBootLogLine(message string, now time.Time) string {
	return now.UTC().Format("2006-01-02T15:04:05") + ".000+00:00 [entrypoint] " + message
}

func ExitStatusFrom(waitErr error) int {
	if waitErr == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			if status.Signaled() {
				return 128 + int(status.Signal())
			}
			return status.ExitStatus()
		}
		if code := exitErr.ExitCode(); code >= 0 {
			return code
		}
	}
	return 1
}

func NewDefaultBootPaths(env map[string]string) BootPaths {
	homeDir := strings.TrimSpace(env["HOME"])
	if homeDir == "" {
		homeDir = "/home/node"
	}
	openclawDir := DefaultOpenClawDir
	if homeDir != "/home/node" {
		openclawDir = filepath.Join(homeDir, ".openclaw")
	}
	claudeBin := strings.TrimSpace(env["CLAUDE_BIN"])
	if claudeBin == "" {
		claudeBin = "claude"
	}
	return BootPaths{
		OpenClawDir:             openclawDir,
		HomeDir:                 homeDir,
		BundledRunner:           "/octogee/gateway/bundled-entrypoint-runner.sh",
		SharedAuxiliaryRunner:   "/octogee/gateway/shared-auxiliary-runner.sh",
		SharedMaintenanceMarker: "/etc/octogee/shared-maintenance-startup.json",
		HobbyDesktopBinary:      "/usr/local/bin/octogee-hobby-desktop",
		OpenClawTemplate:        "/octogee/gateway/openclaw.template.json",
		ImageExtensionsDir:      "/octogee/extensions",
		RuntimeDepsNpmDir:       "/opt/openclaw-runtime-deps/npm",
		ScriptsEntrypointsDir:   DefaultScriptsEntrypointsDir,
		GitBinary:               "git",
		OpenClawBinary:          "openclaw",
		ClaudeBinary:            claudeBin,
		ClaudeConfigDir:         strings.TrimSpace(env["CLAUDE_CONFIG_DIR"]),
	}
}

type osBootFS struct{}

func NewDefaultBootFS() BootFS {
	return osBootFS{}
}

func (osBootFS) Exists(filePath string) bool {
	_, err := os.Stat(filePath)
	return err == nil
}

func (osBootFS) IsFile(filePath string) bool {
	info, err := os.Stat(filePath)
	return err == nil && info.Mode().IsRegular()
}

func (osBootFS) IsDirectory(filePath string) bool {
	info, err := os.Stat(filePath)
	return err == nil && info.IsDir()
}

func (osBootFS) Lstat(filePath string) *LstatInfo {
	info, err := os.Lstat(filePath)
	if err != nil {
		return nil
	}
	return &LstatInfo{IsSymbolicLink: info.Mode()&os.ModeSymlink != 0}
}

func (osBootFS) Readlink(filePath string) (string, error) {
	return os.Readlink(filePath)
}

func (osBootFS) Mkdir(dirPath string) error {
	return os.MkdirAll(dirPath, 0o755)
}

func (osBootFS) Chmod(filePath string, mode os.FileMode) error {
	return os.Chmod(filePath, mode)
}

func (osBootFS) ReadFile(filePath string) (string, error) {
	raw, err := os.ReadFile(filePath)
	return string(raw), err
}

func (osBootFS) WriteFile(filePath string, content string, mode os.FileMode) error {
	if mode == 0 {
		mode = 0o644
	}
	return os.WriteFile(filePath, []byte(content), mode)
}

func (osBootFS) AppendFile(filePath string, content string) error {
	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(content)
	return err
}

func (osBootFS) CopyFile(src string, dest string) error {
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dest, raw, 0o644)
}

func (osBootFS) Unlink(filePath string) error {
	return os.Remove(filePath)
}

func (osBootFS) RmAll(targetPath string) error {
	return os.RemoveAll(targetPath)
}

func (osBootFS) Symlink(target string, linkPath string) error {
	return os.Symlink(target, linkPath)
}

func (osBootFS) Rename(oldPath string, newPath string) error {
	return os.Rename(oldPath, newPath)
}

func (osBootFS) Mkdtemp(dir string, pattern string) (string, error) {
	return os.MkdirTemp(dir, pattern)
}

func envToSlice(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

func cloneEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	return out
}

func environMap() map[string]string {
	out := make(map[string]string)
	for _, kv := range os.Environ() {
		if idx := strings.IndexByte(kv, '='); idx >= 0 {
			out[kv[:idx]] = kv[idx+1:]
		}
	}
	return out
}

type osBootSpawn struct {
	inProcess map[string]InProcessCommandFunc
}

func NewDefaultBootSpawn() BootSpawn {
	return osBootSpawn{inProcess: defaultInProcessCommands()}
}

func NewBootSpawnWithInProcess(commands map[string]InProcessCommandFunc) BootSpawn {
	return osBootSpawn{inProcess: commands}
}

func (s osBootSpawn) Run(command string, args []string, options SpawnRunOptions) (SpawnRunResult, error) {
	if stem, subArgs, ok := ExtractBundledEntrypointStem(command, args); ok {
		if fn, found := s.inProcess[stem]; found && fn != nil {
			return runInProcess(fn, subArgs, options), nil
		}
	}
	cmd := exec.Command(command, args...)
	if options.Env != nil {
		cmd.Env = envToSlice(options.Env)
	}
	if options.Cwd != "" {
		cmd.Dir = options.Cwd
	}
	cmd.Stdin = os.Stdin
	cmd.Stderr = os.Stderr
	var stdoutBuf bytes.Buffer
	if options.CaptureStdout {
		cmd.Stdout = &stdoutBuf
	} else {
		cmd.Stdout = os.Stdout
	}
	if err := cmd.Start(); err != nil {
		return SpawnRunResult{Status: 1}, nil
	}
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	ctx := options.Ctx
	if ctx == nil {
		ctx = context.Background()
	}

	var timeoutCh <-chan time.Time
	var timeoutTimer *time.Timer
	if options.Timeout > 0 {
		timeoutTimer = time.NewTimer(options.Timeout)
		defer timeoutTimer.Stop()
		timeoutCh = timeoutTimer.C
	}

	timedOut := false
	aborted := false
	for {
		select {
		case err := <-waitDone:
			status := ExitStatusFrom(err)
			if timedOut {
				status = 124
			}
			return SpawnRunResult{Status: status, Stdout: stdoutBuf.String(), TimedOut: timedOut}, nil
		case <-timeoutCh:
			timeoutCh = nil
			timedOut = true
			if cmd.Process != nil {
				_ = cmd.Process.Signal(syscall.SIGTERM)
			}
			go func() {
				t := time.NewTimer(2 * time.Second)
				defer t.Stop()
				select {
				case <-t.C:
					if cmd.Process != nil {
						_ = cmd.Process.Signal(syscall.SIGKILL)
					}
				case <-waitDone:
				}
			}()
		case <-ctx.Done():
			if !aborted {
				aborted = true
				if cmd.Process != nil {
					_ = cmd.Process.Signal(syscall.SIGTERM)
				}
			}
			ctx = context.Background()
		}
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func runInProcess(fn InProcessCommandFunc, args []string, options SpawnRunOptions) SpawnRunResult {
	ctx := options.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	var cancel context.CancelFunc
	if options.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, options.Timeout)
		defer cancel()
	}

	env := options.Env
	if env == nil {
		env = environMap()
	}
	var stdoutBuf lockedBuffer
	var stdout io.Writer = os.Stdout
	if options.CaptureStdout {
		stdout = &stdoutBuf
	}

	done := make(chan int, 1)
	go func() {
		done <- fn(ctx, args, env, stdout)
	}()

	if options.Timeout > 0 {
		select {
		case status := <-done:
			return SpawnRunResult{Status: status, Stdout: stdoutBuf.String()}
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return SpawnRunResult{Status: 124, Stdout: stdoutBuf.String(), TimedOut: true}
			}
			select {
			case status := <-done:
				return SpawnRunResult{Status: status, Stdout: stdoutBuf.String()}
			case <-time.After(100 * time.Millisecond):
				return SpawnRunResult{Status: 1, Stdout: stdoutBuf.String()}
			}
		}
	}

	status := <-done
	return SpawnRunResult{Status: status, Stdout: stdoutBuf.String()}
}

type osBackgroundChild struct {
	cmd    *exec.Cmd
	done   chan struct{}
	mu     sync.Mutex
	exited bool
	code   int
}

func (osBootSpawn) SpawnBackground(command string, args []string, env map[string]string) BackgroundChildHandle {
	cmd := exec.Command(command, args...)
	if env != nil {
		cmd.Env = envToSlice(env)
	}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	c := &osBackgroundChild{
		cmd:  cmd,
		done: make(chan struct{}),
	}
	if err := cmd.Start(); err != nil {
		c.mu.Lock()
		c.exited = true
		c.code = 1
		c.mu.Unlock()
		close(c.done)
		return c
	}
	go func() {
		err := cmd.Wait()
		code := ExitStatusFrom(err)
		c.mu.Lock()
		c.exited = true
		c.code = code
		c.mu.Unlock()
		close(c.done)
	}()
	return c
}

func (c *osBackgroundChild) PID() int {
	if c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}

func (c *osBackgroundChild) Kill(sig syscall.Signal) bool {
	c.mu.Lock()
	exited := c.exited
	c.mu.Unlock()
	if exited || c.cmd.Process == nil {
		return false
	}
	return c.cmd.Process.Signal(sig) == nil
}

func (c *osBackgroundChild) WaitForExit() int {
	<-c.done
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.code
}

func (c *osBackgroundChild) HasExited() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.exited
}

func (c *osBackgroundChild) ExitCode() (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.exited {
		return 0, false
	}
	return c.code, true
}

func DefaultSleep(ctx context.Context, d time.Duration) {
	if ctx != nil && ctx.Err() != nil {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	if ctx == nil {
		<-t.C
		return
	}
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

type osBootSignals struct {
	mu        sync.Mutex
	listeners map[syscall.Signal]map[uint64]func()
	nextID    uint64
	notifyCh  map[syscall.Signal]chan os.Signal
}

func NewDefaultBootSignals() BootSignals {
	return &osBootSignals{
		listeners: make(map[syscall.Signal]map[uint64]func()),
		notifyCh:  make(map[syscall.Signal]chan os.Signal),
	}
}

func (s *osBootSignals) On(sig syscall.Signal, listener func()) func() {
	s.mu.Lock()
	id := s.nextID
	s.nextID++
	m, ok := s.listeners[sig]
	if !ok {
		m = make(map[uint64]func())
		s.listeners[sig] = m
		ch := make(chan os.Signal, 4)
		s.notifyCh[sig] = ch
		signal.Notify(ch, sig)
		go func(target syscall.Signal, sigCh chan os.Signal) {
			for range sigCh {
				s.mu.Lock()
				var cbs []func()
				for _, fn := range s.listeners[target] {
					cbs = append(cbs, fn)
				}
				s.mu.Unlock()
				for _, fn := range cbs {
					fn()
				}
			}
		}(sig, ch)
	}
	m[id] = listener
	s.mu.Unlock()

	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if m, ok := s.listeners[sig]; ok {
			delete(m, id)
			if len(m) == 0 {
				delete(s.listeners, sig)
				if ch, ok := s.notifyCh[sig]; ok {
					signal.Stop(ch)
					close(ch)
					delete(s.notifyCh, sig)
				}
			}
		}
	}
}

func defaultExecve(file string, args []string, env map[string]string) error {
	resolved, err := exec.LookPath(file)
	if err != nil {
		return err
	}
	return syscall.Exec(resolved, args, envToSlice(env))
}

var defaultFetchClient = &http.Client{Timeout: 30 * time.Second}

func defaultFetch(ctx context.Context, rawURL string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false, err
	}
	resp, err := defaultFetchClient.Do(req)
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300, nil
}

func NewDefaultBootDeps() *BootDeps {
	env := environMap()
	return &BootDeps{
		Env:     env,
		Paths:   NewDefaultBootPaths(env),
		FS:      NewDefaultBootFS(),
		Spawn:   NewDefaultBootSpawn(),
		Execve:  defaultExecve,
		Fetch:   defaultFetch,
		Sleep:   DefaultSleep,
		Log:     func(message string) { _, _ = fmt.Fprintln(os.Stdout, FormatBootLogLine(message, time.Now())) },
		Stderr:  func(message string) { _, _ = fmt.Fprint(os.Stderr, message) },
		Signals: NewDefaultBootSignals(),
		ApplyClassPolicy: func(ctx context.Context, env map[string]string) error {
			code := classpolicy.RunWithIO(ctx, nil, func(k string) string { return env[k] }, os.Stdout, os.Stderr)
			if code != 0 {
				return &BootExitError{ExitCode: code}
			}
			return nil
		},
		QuarantineUserCronJobs: func(ctx context.Context, env map[string]string) error {
			_, err := cronquarantine.Quarantine(ctx, func(k string) string { return env[k] }, func(line string) {
				_, _ = fmt.Fprintln(os.Stdout, line)
			})
			if err != nil {
				_, _ = fmt.Fprintln(os.Stderr, err.Error())
				return &BootExitError{ExitCode: 1}
			}
			return nil
		},
		BeginWorkspaceIdentityBoot: identity.BeginWorkspaceIdentityBoot,
		PublishGatewayToken: func(ctx context.Context, env map[string]string, log func(string)) int {
			return publishgatewaytoken.Publish(ctx, publishgatewaytoken.Options{
				Getenv: func(k string) string { return env[k] },
				Log:    log,
			})
		},
		HealthPollInterval:     DefaultHealthPollInterval,
		HealthFetchTimeout:     DefaultHealthFetchTimeout,
		RetryDelay:             DefaultRetryDelay,
		SupervisorRestartDelay: DefaultSupervisorRestartDelay,
		PrestopFlushTimeout:    DefaultPrestopFlushTimeout,
	}
}
