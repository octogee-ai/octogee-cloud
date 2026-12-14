package gatewayboot

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/exporter"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/supervise"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

const (
	openClawHealthzURL       = "http://127.0.0.1:18789/healthz"
	defaultRunnerMetricsPort = "9092"
)

type SupervisedRunnerSpec struct {
	Name           string
	RestartDelayMs int
	RunnerCommand  string
	EntrypointPath string
}

type ProcessSupervisor struct {
	deps           *BootDeps
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
	mu             sync.Mutex
	activeChildren map[BackgroundChildHandle]struct{}
	shuttingDown   bool
	primary        BackgroundChildHandle
	shutdownDone   chan struct{}
	shutdownOnce   sync.Once
	shutdownCode   int
	offTerm        func()
	offInt         func()
	wg             sync.WaitGroup
}

func NewProcessSupervisor(deps *BootDeps) *ProcessSupervisor {
	ctx, cancel := context.WithCancel(context.Background())
	s := &ProcessSupervisor{
		deps:           deps,
		shutdownCtx:    ctx,
		shutdownCancel: cancel,
		activeChildren: make(map[BackgroundChildHandle]struct{}),
		shutdownDone:   make(chan struct{}),
	}

	onSignal := func() {
		s.mu.Lock()
		if s.shuttingDown {
			s.mu.Unlock()
			return
		}
		s.shuttingDown = true
		s.shutdownCancel()
		children := make([]BackgroundChildHandle, 0, len(s.activeChildren))
		for c := range s.activeChildren {
			children = append(children, c)
		}
		primary := s.primary
		s.mu.Unlock()

		s.deps.Log("entrypoint: received SIGTERM — forwarding to children")
		for _, c := range children {
			c.Kill(syscall.SIGTERM)
		}
		if primary != nil {
			go func() {
				s.resolveShutdown(primary.WaitForExit())
			}()
		} else {
			s.resolveShutdown(0)
		}
	}

	s.offTerm = deps.Signals.On(syscall.SIGTERM, onSignal)
	s.offInt = deps.Signals.On(syscall.SIGINT, onSignal)
	return s
}

func (s *ProcessSupervisor) resolveShutdown(code int) {
	s.shutdownOnce.Do(func() {
		s.mu.Lock()
		s.shutdownCode = code
		s.mu.Unlock()
		close(s.shutdownDone)
	})
}

func (s *ProcessSupervisor) ShutdownContext() context.Context {
	return s.shutdownCtx
}

func (s *ProcessSupervisor) IsShuttingDown() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shuttingDown
}

func (s *ProcessSupervisor) SetPrimaryOpenClaw(handle BackgroundChildHandle) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.primary = handle
}

func (s *ProcessSupervisor) GetPrimaryOpenClaw() BackgroundChildHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.primary
}

func (s *ProcessSupervisor) TrackChild(handle BackgroundChildHandle) {
	s.mu.Lock()
	s.activeChildren[handle] = struct{}{}
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		handle.WaitForExit()
		s.mu.Lock()
		delete(s.activeChildren, handle)
		s.mu.Unlock()
	}()
}

type supervisedRunner struct {
	s         *ProcessSupervisor
	handle    BackgroundChildHandle
	isPrimary bool
}

func (r *supervisedRunner) WaitForExit() int {
	code := r.handle.WaitForExit()
	r.s.mu.Lock()
	delete(r.s.activeChildren, r.handle)
	if r.isPrimary && r.s.primary == r.handle {
		r.s.primary = nil
	}
	r.s.mu.Unlock()
	return code
}

func (r *supervisedRunner) Kill() {
	r.handle.Kill(syscall.SIGTERM)
}

type unstartedRunner struct{}

func (unstartedRunner) WaitForExit() int { return 0 }
func (unstartedRunner) Kill()            {}

func (s *ProcessSupervisor) guardRestartDelay() time.Duration {
	if s.deps.SupervisorRestartDelay > 0 {
		return s.deps.SupervisorRestartDelay
	}
	return DefaultSupervisorRestartDelay
}

func (s *ProcessSupervisor) heartbeatDir() string {
	return heartbeat.DefaultHeartbeatDir(func(key string) (string, bool) {
		v, ok := s.deps.Env[key]
		return v, ok
	})
}

func (s *ProcessSupervisor) launchSuperviseLoop(spec SupervisedRunnerSpec, isPrimary bool) {
	spawn := func() supervise.SupervisedChild {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.shuttingDown {
			return unstartedRunner{}
		}
		handle := s.deps.Spawn.SpawnBackground(spec.RunnerCommand, []string{spec.EntrypointPath}, cloneEnv(s.deps.Env))
		s.activeChildren[handle] = struct{}{}
		if isPrimary {
			s.primary = handle
		}
		return &supervisedRunner{s: s, handle: handle, isPrimary: isPrimary}
	}
	opts := supervise.Options{
		Name:         spec.Name,
		Spawn:        spawn,
		HeartbeatDir: s.heartbeatDir(),
		RestartDelay: time.Duration(spec.RestartDelayMs) * time.Millisecond,
		Sleep:        s.deps.Sleep,
		ShouldStop:   s.IsShuttingDown,
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for !s.IsShuttingDown() {
			_, err := supervise.RunLoop(s.shutdownCtx, opts)
			if err == nil {
				return
			}
			s.deps.Log(fmt.Sprintf("runner[%s] heartbeat failed (%s) — restarting in %s...", spec.Name, err, s.guardRestartDelay()))
			s.deps.Sleep(s.shutdownCtx, s.guardRestartDelay())
		}
	}()
}

func (s *ProcessSupervisor) SuperviseRunner(spec SupervisedRunnerSpec) {
	s.launchSuperviseLoop(spec, false)
}

func (s *ProcessSupervisor) SupervisePrimaryRunner(spec SupervisedRunnerSpec) {
	s.launchSuperviseLoop(spec, true)
}

func (s *ProcessSupervisor) StartMetricsExporter() {
	port := s.deps.Env["OCTOGEE_RUNNER_METRICS_PORT"]
	if port == "" {
		port = defaultRunnerMetricsPort
	}
	handler := exporter.NewHandler(exporter.Options{
		Dir:         s.heartbeatDir(),
		OpenClawDir: sysconfig.OpenClawDir(func(key string) string { return s.deps.Env[key] }),
	})

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for !s.IsShuttingDown() {
			err := serveRunnerMetrics(s.shutdownCtx, ":"+port, handler)
			if err == nil {
				return
			}
			s.deps.Log(fmt.Sprintf("runner metrics on :%s failed (%s) — restarting in %s...", port, err, s.guardRestartDelay()))
			s.deps.Sleep(s.shutdownCtx, s.guardRestartDelay())
		}
	}()
}

func serveRunnerMetrics(ctx context.Context, addr string, handler http.Handler) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		<-stopped
		return nil
	}
	_ = srv.Close()
	return err
}

func (s *ProcessSupervisor) MarkExitingWithoutSignal() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shuttingDown = true
}

func (s *ProcessSupervisor) SignalChildren() {
	s.mu.Lock()
	s.shutdownCancel()
	children := make([]BackgroundChildHandle, 0, len(s.activeChildren))
	for c := range s.activeChildren {
		children = append(children, c)
	}
	s.mu.Unlock()
	for _, c := range children {
		c.Kill(syscall.SIGTERM)
	}
}

func (s *ProcessSupervisor) WaitForShutdown() int {
	<-s.shutdownDone
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shutdownCode
}

func (s *ProcessSupervisor) Dispose() {
	if s.offTerm != nil {
		s.offTerm()
	}
	if s.offInt != nil {
		s.offInt()
	}
	s.mu.Lock()
	s.shuttingDown = true
	s.mu.Unlock()
	s.shutdownCancel()
}

func runRequiredBundledScript(deps *BootDeps, canonicalPath string, extraArgs []string, ctx context.Context) error {
	script := ResolveEntrypoint(deps.Paths, canonicalPath)
	args := append([]string{script}, extraArgs...)
	result, err := deps.Spawn.Run(deps.Paths.BundledRunner, args, SpawnRunOptions{
		Env: cloneEnv(deps.Env),
		Ctx: ctx,
	})
	if err != nil {
		return err
	}
	if result.Status != 0 {
		return &BootExitError{ExitCode: result.Status}
	}
	return nil
}

func probeOpenClawHealth(deps *BootDeps) bool {
	timeout := deps.HealthFetchTimeout
	if timeout <= 0 {
		timeout = DefaultHealthFetchTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ok, err := deps.Fetch(ctx, openClawHealthzURL)
	if err != nil {
		return false
	}
	return ok
}

func waitForSharedOpenClawHealthy(deps *BootDeps, supervisor *ProcessSupervisor, openclaw BackgroundChildHandle) error {
	pollInterval := deps.HealthPollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultHealthPollInterval
	}

	for {
		if supervisor.IsShuttingDown() {
			return &BootExitError{ExitCode: supervisor.WaitForShutdown()}
		}
		if openclaw.HasExited() {
			deps.Log("OpenClaw exited before becoming healthy")
			return &BootExitError{ExitCode: openclaw.WaitForExit()}
		}
		if probeOpenClawHealth(deps) {
			return nil
		}
		if openclaw.HasExited() {
			deps.Log("OpenClaw exited before becoming healthy")
			return &BootExitError{ExitCode: openclaw.WaitForExit()}
		}
		exitedCh := make(chan struct{})
		go func() {
			openclaw.WaitForExit()
			close(exitedCh)
		}()
		sleepCtx, sleepCancel := context.WithCancel(supervisor.ShutdownContext())
		sleepDone := make(chan struct{})
		go func() {
			deps.Sleep(sleepCtx, pollInterval)
			close(sleepDone)
		}()
		select {
		case <-exitedCh:
			sleepCancel()
			<-sleepDone
		case <-sleepDone:
			sleepCancel()
		}
	}
}

func StartOpenClawRuntime(deps *BootDeps, supervisor *ProcessSupervisor, gatewayClass GatewayClass) error {
	buildSha := deps.Env["BUILD_SHA"]
	if buildSha == "" {
		buildSha = "unknown"
	}

	if gatewayClass == GatewayClassIsolated {
		supervisor.SuperviseRunner(SupervisedRunnerSpec{
			Name:           "github-cli-auth",
			RestartDelayMs: 5000,
			RunnerCommand:  deps.Paths.BundledRunner,
			EntrypointPath: ResolveEntrypoint(deps.Paths, BootEntrypoints.GithubCliAuthHydrate),
		})
		deps.Log(fmt.Sprintf("Starting OpenClaw process supervisor (hold-capable isolated boot: %s)...", buildSha))
		supervisor.SupervisePrimaryRunner(SupervisedRunnerSpec{
			Name:           "surge-openclaw-supervisor",
			RestartDelayMs: 5000,
			RunnerCommand:  deps.Paths.BundledRunner,
			EntrypointPath: ResolveEntrypoint(deps.Paths, BootEntrypoints.SurgeOpenclawSupervisor),
		})
		return nil
	}

	if err := runRequiredBundledScript(deps, BootEntrypoints.PrepareOpenclawSqliteJournals, nil, supervisor.ShutdownContext()); err != nil {
		return err
	}
	if err := runRequiredBundledScript(deps, BootEntrypoints.OpenclawBootSentinel, []string{"before-start"}, supervisor.ShutdownContext()); err != nil {
		return err
	}
	deps.Log(fmt.Sprintf("Starting OpenClaw gateway... (build: %s)", buildSha))

	openclaw := deps.Spawn.SpawnBackground(
		deps.Paths.OpenClawBinary,
		[]string{"gateway", "run", "--bind", "lan", "--port", "18789"},
		cloneEnv(deps.Env),
	)
	supervisor.TrackChild(openclaw)
	supervisor.SetPrimaryOpenClaw(openclaw)

	if err := waitForSharedOpenClawHealthy(deps, supervisor, openclaw); err != nil {
		return err
	}

	if err := runRequiredBundledScript(deps, BootEntrypoints.OpenclawBootSentinel, []string{"healthy"}, supervisor.ShutdownContext()); err != nil {
		return err
	}
	deps.Log("OpenClaw gateway healthy; starting auxiliary runners")
	return nil
}

func StartAuxiliaryRunners(deps *BootDeps, supervisor *ProcessSupervisor, gatewayClass GatewayClass) error {
	runnerCommand := deps.Paths.BundledRunner
	if gatewayClass == GatewayClassShared {
		runnerCommand = deps.Paths.SharedAuxiliaryRunner
	}

	supervisor.SuperviseRunner(SupervisedRunnerSpec{
		Name:           "fleet-controller",
		RestartDelayMs: 5000,
		RunnerCommand:  runnerCommand,
		EntrypointPath: ResolveEntrypoint(deps.Paths, BootEntrypoints.Provisioner),
	})

	if gatewayClass == GatewayClassIsolated {
		supervisor.SuperviseRunner(SupervisedRunnerSpec{
			Name:           "isolated-toolchain-hydrator",
			RestartDelayMs: 30000,
			RunnerCommand:  runnerCommand,
			EntrypointPath: ResolveEntrypoint(deps.Paths, BootEntrypoints.IsolatedToolchainHydrator),
		})
	}

	deps.Log("In-gateway project code runners disabled: previews and publishing use the isolated build service")
	deps.Log("site-build-api disabled: site publishing runs through trusted CI/CD, not the gateway pod")

	supervisor.SuperviseRunner(SupervisedRunnerSpec{
		Name:           "byosub-syncback",
		RestartDelayMs: 30000,
		RunnerCommand:  runnerCommand,
		EntrypointPath: ResolveEntrypoint(deps.Paths, BootEntrypoints.ByosubSyncbackRunner),
	})

	if gatewayClass == GatewayClassIsolated {
		supervisor.SuperviseRunner(SupervisedRunnerSpec{
			Name:           "system-config-watch",
			RestartDelayMs: 5000,
			RunnerCommand:  runnerCommand,
			EntrypointPath: ResolveEntrypoint(deps.Paths, BootEntrypoints.SystemConfigWatch),
		})
	}

	supervisor.StartMetricsExporter()

	if gatewayClass == GatewayClassIsolated && deps.FS.IsFile(deps.Paths.StampClaudeFirstRun) {
		stampResult, err := deps.Spawn.Run(deps.Paths.NodeBinary, []string{deps.Paths.StampClaudeFirstRun}, SpawnRunOptions{
			Env: cloneEnv(deps.Env),
			Ctx: supervisor.ShutdownContext(),
		})
		if err != nil {
			return err
		}
		if stampResult.Status != 0 {
			deps.Log("stamp-claude-first-run: non-fatal failure")
		}
	}
	return nil
}

func ExitWhenOpenClawDies(deps *BootDeps, supervisor *ProcessSupervisor, openclaw BackgroundChildHandle) int {
	rawStatus := openclaw.WaitForExit()
	if supervisor.IsShuttingDown() {
		return supervisor.WaitForShutdown()
	}

	exitStatus := rawStatus
	if exitStatus == 0 {
		exitStatus = 1
	}
	supervisor.MarkExitingWithoutSignal()
	deps.Log(fmt.Sprintf("FATAL: OpenClaw gateway process exited (status=%d); exiting container so Kubernetes restarts it", exitStatus))

	flushTimeout := deps.PrestopFlushTimeout
	if flushTimeout <= 0 {
		flushTimeout = DefaultPrestopFlushTimeout
	}
	flushScript := ResolveEntrypoint(deps.Paths, BootEntrypoints.PrestopFlush)
	flushResult, err := deps.Spawn.Run(deps.Paths.BundledRunner, []string{flushScript}, SpawnRunOptions{
		Env:     cloneEnv(deps.Env),
		Timeout: flushTimeout,
	})
	if err != nil {
		deps.Log(fmt.Sprintf("prestop-flush failed (error %s) during the OpenClaw-death container exit", err.Error()))
	} else if flushResult.Status != 0 {
		deps.Log(fmt.Sprintf("prestop-flush failed (exit %d) during the OpenClaw-death container exit", flushResult.Status))
	}

	supervisor.SignalChildren()
	return exitStatus
}

func AwaitLifecycleExit(deps *BootDeps, supervisor *ProcessSupervisor, gatewayClass GatewayClass) int {
	if gatewayClass == GatewayClassShared {
		if openclaw := supervisor.GetPrimaryOpenClaw(); openclaw != nil {
			return ExitWhenOpenClawDies(deps, supervisor, openclaw)
		}
	}
	return supervisor.WaitForShutdown()
}
