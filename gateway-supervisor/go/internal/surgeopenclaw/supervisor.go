package surgeopenclaw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/lockrecovery"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/openclawboot"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
)

const (
	DefaultHealthTimeout = 600 * time.Second
	DefaultStopGrace     = 30 * time.Second
	OrphanReapPoll       = 250 * time.Millisecond
	HealthPollInterval   = 250 * time.Millisecond
	InitialStartRetryMin = 5 * time.Second
	InitialStartRetryMax = 60 * time.Second
	OpenClawBinary       = "/usr/local/bin/openclaw"
	DefaultOpenClawDir   = "/home/node/.openclaw"
	maxJSONRequestBytes  = 16384
	builderMigrationFile = ".builder-store-migration.json"
)

type ChildExit struct {
	Code   int
	Signal string
	HasErr bool
}

type SpawnedOpenClaw interface {
	PID() int
	Kill(sig syscall.Signal) bool
	Wait() ChildExit
}

type BootWatcher interface {
	BeforeStart(ctx context.Context) error
	Healthy(ctx context.Context) error
}

type Options struct {
	OpenClawDir                  string
	PodUID                       string
	Log                          func(string)
	SocketPath                   string
	HealthTimeout                time.Duration
	StopGrace                    time.Duration
	ReadinessReleased            func(context.Context) (bool, error)
	PrelaunchBoot                bool
	DurableRebuildHeld           bool
	AssertDurableRebuildPromoted func(context.Context) error
	PreparePrelaunch             func(ctx context.Context, assertHeld func() error) error
	AssertPrelaunchAuthority     func(context.Context) error
	PrepareSystemStore           func(ctx context.Context, assertStopped func() error) error
	ActivationMigrationID        string
	SpawnOpenClaw                func() (SpawnedOpenClaw, error)
	PrepareTarget                func(context.Context) error
	PrepareDatabases             func(context.Context) error
	MigrateUserStores            func(ctx context.Context, assertHeld func() error) error
	ProbeHealthz                 func(context.Context) bool
	Sleep                        func(context.Context, time.Duration)
	OnUnexpectedChildExit        func()
	BootWatcher                  BootWatcher
	RecordChildPID               func(pid int) error
	ForgetChildPID               func() error
	ReadChildPID                 func() (int, bool, error)
	ProcessAlive                 func(pid int) bool
	SignalProcessGroup           func(pid int, sig syscall.Signal) bool
	Listen                       func(socketPath string) (net.Listener, error)
}

type Supervisor struct {
	socketPath            string
	gate                  *Gate
	readiness             *ReadinessGate
	opts                  Options
	pidPath               string
	shutdownCtx           context.Context
	shutdownCancel        context.CancelFunc
	serialCh              chan struct{}
	mu                    sync.Mutex
	child                 SpawnedOpenClaw
	stopping              bool
	starting              *startResult
	stoppingChild         *stopResult
	initialStartCancelled bool
	initialCancel         func()
	initialWG             sync.WaitGroup
	server                *http.Server
	listener              net.Listener
	stopOnce              sync.Once
	stopErr               error
	stopDone              chan struct{}
}

type startResult struct {
	done  chan struct{}
	state GateState
	err   error
}

type stopResult struct {
	done chan struct{}
	exit *ChildExit
	err  error
}

type osSpawnedOpenClaw struct {
	cmd  *exec.Cmd
	done chan struct{}
	mu   sync.Mutex
	exit ChildExit
}

func exitFromWaitErr(waitErr error) ChildExit {
	if waitErr == nil {
		return ChildExit{Code: 0}
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			if status.Signaled() {
				return ChildExit{Code: -1, Signal: status.Signal().String()}
			}
			return ChildExit{Code: status.ExitStatus()}
		}
		return ChildExit{Code: exitErr.ExitCode()}
	}
	return ChildExit{Code: -1, HasErr: true}
}

func defaultSpawnOpenClaw(env map[string]string) (SpawnedOpenClaw, error) {
	if err := identity.BeginWorkspaceIdentityBoot(env); err != nil {
		return nil, err
	}
	procEnv := OpenClawProcessEnv(env)
	envSlice := make([]string, 0, len(procEnv))
	for k, v := range procEnv {
		envSlice = append(envSlice, k+"="+v)
	}
	cmd := exec.Command(OpenClawBinary, "gateway", "run", "--bind", "lan", "--port", "18789")
	cmd.Env = envSlice
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	child := &osSpawnedOpenClaw{
		cmd:  cmd,
		done: make(chan struct{}),
	}
	go func() {
		err := cmd.Wait()
		child.mu.Lock()
		child.exit = exitFromWaitErr(err)
		child.mu.Unlock()
		close(child.done)
	}()
	return child, nil
}

func (c *osSpawnedOpenClaw) PID() int {
	if c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}

func (c *osSpawnedOpenClaw) Kill(sig syscall.Signal) bool {
	if c.cmd.Process == nil {
		return false
	}
	return c.cmd.Process.Signal(sig) == nil
}

func (c *osSpawnedOpenClaw) Wait() ChildExit {
	<-c.done
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.exit
}

func defaultSignalProcessGroup(pid int, sig syscall.Signal) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(-pid, sig) == nil
}

func defaultProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func defaultSleep(ctx context.Context, d time.Duration) {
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

func defaultProbeHealthz(ctx context.Context) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, "http://127.0.0.1:18789/healthz", nil)
	if err != nil {
		return false
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

type noopBootWatcher struct{}

func (noopBootWatcher) BeforeStart(context.Context) error { return nil }
func (noopBootWatcher) Healthy(context.Context) error     { return nil }

func matchesBootActivation(opts Options, prior *GateState) bool {
	if opts.ActivationMigrationID == "" || prior == nil || prior.PodUID != opts.PodUID {
		return false
	}
	if prior.Role == "target" {
		return prior.MigrationID == opts.ActivationMigrationID
	}
	return prior.Role == "normal" && prior.TerminalTarget != nil && prior.TerminalTarget.MigrationID == opts.ActivationMigrationID
}

func readOwnedSurgeGate(gate *Gate, podUID string) (GateState, error) {
	state, err := gate.Read()
	if err != nil {
		return GateState{}, err
	}
	if state == nil || state.PodUID != podUID {
		return GateState{}, errors.New("surge OpenClaw process gate disappeared or belongs to another pod")
	}
	return *state, nil
}

func (s *Supervisor) current() (GateState, error) {
	return readOwnedSurgeGate(s.gate, s.opts.PodUID)
}

func (s *Supervisor) getChild() SpawnedOpenClaw {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.child
}

func (s *Supervisor) setChild(next SpawnedOpenClaw) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.child = next
}

func (s *Supervisor) isStopping() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopping || s.shutdownCtx.Err() != nil
}

func (s *Supervisor) recordChildPID(pid int) error {
	if pid <= 0 {
		return nil
	}
	if s.opts.RecordChildPID != nil {
		return s.opts.RecordChildPID(pid)
	}
	return os.WriteFile(s.pidPath, []byte(fmt.Sprintf("%d\n", pid)), 0o600)
}

func (s *Supervisor) forgetChildPID() error {
	if s.opts.ForgetChildPID != nil {
		return s.opts.ForgetChildPID()
	}
	err := os.Remove(s.pidPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *Supervisor) readChildPID() (int, bool, error) {
	if s.opts.ReadChildPID != nil {
		return s.opts.ReadChildPID()
	}
	raw, err := os.ReadFile(s.pidPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		return 0, false, nil
	}
	return pid, true, nil
}

func (s *Supervisor) reapOrphanedOpenClaw() error {
	if !s.opts.ProbeHealthz(s.shutdownCtx) {
		return nil
	}
	pid, ok, err := s.readChildPID()
	if err != nil {
		return err
	}
	if !ok || !s.opts.ProcessAlive(pid) {
		return errors.New("OpenClaw already answers on 18789 with no supervised child; refusing to start a second gateway")
	}
	s.opts.Log(fmt.Sprintf("[surge-openclaw] reaping orphaned OpenClaw group pid=%d before start", pid))
	s.opts.SignalProcessGroup(pid, syscall.SIGTERM)
	deadline := time.Now().Add(s.opts.StopGrace)
	for time.Now().Before(deadline) {
		if !s.opts.ProcessAlive(pid) && !s.opts.ProbeHealthz(s.shutdownCtx) {
			return s.forgetChildPID()
		}
		s.opts.Sleep(s.shutdownCtx, OrphanReapPoll)
	}
	s.opts.SignalProcessGroup(pid, syscall.SIGKILL)
	s.opts.Sleep(s.shutdownCtx, OrphanReapPoll)
	if s.opts.ProbeHealthz(s.shutdownCtx) {
		return fmt.Errorf("orphaned OpenClaw group pid=%d survived SIGKILL; refusing to start a second gateway", pid)
	}
	return s.forgetChildPID()
}

func (s *Supervisor) stopActiveChild() (*ChildExit, error) {
	active := s.getChild()
	if active == nil {
		return nil, nil
	}
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.stopping = false
		s.mu.Unlock()
	}()

	stopRequestedAt := time.Now()
	active.Kill(syscall.SIGTERM)

	waitCh := make(chan ChildExit, 1)
	go func() {
		waitCh <- active.Wait()
	}()

	var exit ChildExit
	timer := time.NewTimer(s.opts.StopGrace)
	select {
	case exit = <-waitCh:
		timer.Stop()
	case <-timer.C:
		s.opts.Log(fmt.Sprintf("[surge-openclaw] OpenClaw ignored SIGTERM for %dms; killing its process group", s.opts.StopGrace.Milliseconds()))
		pid := active.PID()
		if pid <= 0 || !s.opts.SignalProcessGroup(pid, syscall.SIGKILL) {
			active.Kill(syscall.SIGKILL)
		}
		exit = <-waitCh
	}

	s.mu.Lock()
	if s.child == active {
		s.child = nil
	}
	s.mu.Unlock()

	forgetErr := s.forgetChildPID()
	s.opts.Log(fmt.Sprintf("[surge-openclaw] OpenClaw stopped in %dms", time.Since(stopRequestedAt).Milliseconds()))
	return &exit, forgetErr
}

func assertSuccessfulOpenClawExit(exit *ChildExit) error {
	if exit == nil {
		return nil
	}
	if exit.HasErr || exit.Code != 0 || exit.Signal != "" {
		sig := exit.Signal
		if sig == "" {
			sig = "null"
		}
		return fmt.Errorf("OpenClaw shutdown exited with code %d, signal %s", exit.Code, sig)
	}
	return nil
}

func (s *Supervisor) stopChild(requireSuccess bool) error {
	s.mu.Lock()
	res := s.stoppingChild
	if res == nil {
		res = &stopResult{done: make(chan struct{})}
		s.stoppingChild = res
		s.mu.Unlock()

		exit, forgetErr := s.stopActiveChild()
		res.exit = exit
		res.err = forgetErr
		close(res.done)

		s.mu.Lock()
		if s.stoppingChild == res {
			s.stoppingChild = nil
		}
		s.mu.Unlock()
	} else {
		s.mu.Unlock()
		<-res.done
	}
	var errs []error
	if requireSuccess {
		if err := assertSuccessfulOpenClawExit(res.exit); err != nil {
			errs = append(errs, err)
		}
	}
	if res.err != nil {
		errs = append(errs, res.err)
	}
	return errors.Join(errs...)
}

func (s *Supervisor) waitForHealth(spawned SpawnedOpenClaw) error {
	deadline := time.Now().Add(s.opts.HealthTimeout)
	for time.Now().Before(deadline) {
		if err := s.shutdownCtx.Err(); err != nil {
			return err
		}
		if s.opts.ProbeHealthz(s.shutdownCtx) {
			if err := s.shutdownCtx.Err(); err != nil {
				return err
			}
			return nil
		}
		if err := s.shutdownCtx.Err(); err != nil {
			return err
		}
		if s.getChild() != spawned {
			return errors.New("OpenClaw exited before becoming healthy")
		}
		s.opts.Sleep(s.shutdownCtx, HealthPollInterval)
	}
	return fmt.Errorf("OpenClaw did not become healthy within %dms", s.opts.HealthTimeout.Milliseconds())
}

func (s *Supervisor) preparePermittedOpenClawChild(before GateState, prepare bool) (GateState, error) {
	if err := s.shutdownCtx.Err(); err != nil {
		return GateState{}, err
	}
	if err := s.reapOrphanedOpenClaw(); err != nil {
		return GateState{}, err
	}
	if err := s.shutdownCtx.Err(); err != nil {
		return GateState{}, err
	}
	assertStopped := func() error {
		if err := s.shutdownCtx.Err(); err != nil {
			return err
		}
		state, err := s.current()
		if err != nil {
			return err
		}
		if state.PodUID != s.opts.PodUID || state.Mode != "permitted" || state.Phase != "starting" || s.getChild() != nil {
			return errors.New("User system-store preparation lost its stopped-writer boundary")
		}
		return nil
	}
	if s.opts.PrepareSystemStore != nil {
		if err := assertStopped(); err != nil {
			return GateState{}, err
		}
		if err := s.opts.PrepareSystemStore(s.shutdownCtx, assertStopped); err != nil {
			return GateState{}, err
		}
		if err := assertStopped(); err != nil {
			return GateState{}, err
		}
	}
	if prepare || before.Role == "target" {
		if err := s.opts.PrepareTarget(s.shutdownCtx); err != nil {
			return GateState{}, err
		}
	}
	if err := s.shutdownCtx.Err(); err != nil {
		return GateState{}, err
	}
	afterPrep, err := s.current()
	if err != nil {
		return GateState{}, err
	}
	if err := s.shutdownCtx.Err(); err != nil {
		return GateState{}, err
	}
	if afterPrep.Mode != "permitted" {
		return GateState{}, errors.New("surge OpenClaw process was held during target preparation")
	}
	if err := s.opts.PrepareDatabases(s.shutdownCtx); err != nil {
		return GateState{}, err
	}
	if err := s.shutdownCtx.Err(); err != nil {
		return GateState{}, err
	}
	afterDB, err := s.current()
	if err != nil {
		return GateState{}, err
	}
	if afterDB.Mode != "permitted" {
		return GateState{}, errors.New("surge OpenClaw process was held during database preparation")
	}
	if err := s.shutdownCtx.Err(); err != nil {
		return GateState{}, err
	}
	return afterPrep, nil
}

func (s *Supervisor) startPermittedOpenClawChild(before GateState, prepare bool) (GateState, error) {
	retriedPreHealthExit := false
	for {
		afterPrep, err := s.preparePermittedOpenClawChild(before, prepare)
		if err != nil {
			return GateState{}, err
		}
		if err := s.shutdownCtx.Err(); err != nil {
			return GateState{}, err
		}
		if err := s.opts.BootWatcher.BeforeStart(s.shutdownCtx); err != nil {
			return GateState{}, err
		}
		if err := s.shutdownCtx.Err(); err != nil {
			return GateState{}, err
		}

		spawnedAt := time.Now()
		spawned, err := s.opts.SpawnOpenClaw()
		if err != nil {
			return GateState{}, err
		}
		s.setChild(spawned)
		pidLabel := "unknown"
		if pid := spawned.PID(); pid > 0 {
			pidLabel = strconv.Itoa(pid)
		}
		s.opts.Log("[surge-openclaw] OpenClaw spawned pid=" + pidLabel)

		var stateMu sync.Mutex
		healthy := false
		exitedBeforeHealth := false
		exitCleanupDone := make(chan struct{})

		go func() {
			exit := spawned.Wait()
			codeLabel := "none"
			if !exit.HasErr && exit.Code >= 0 {
				codeLabel = strconv.Itoa(exit.Code)
			}
			sigLabel := "none"
			if exit.Signal != "" {
				sigLabel = exit.Signal
			}
			s.opts.Log(fmt.Sprintf("[surge-openclaw] OpenClaw exited code=%s signal=%s after %dms", codeLabel, sigLabel, time.Since(spawnedAt).Milliseconds()))

			s.mu.Lock()
			isOwned := s.child == spawned
			if isOwned {
				s.child = nil
			}
			s.mu.Unlock()

			if !isOwned {
				close(exitCleanupDone)
				return
			}
			_ = s.forgetChildPID()
			close(exitCleanupDone)

			if !s.isStopping() {
				stateMu.Lock()
				isHealthy := healthy
				if !isHealthy && !retriedPreHealthExit {
					exitedBeforeHealth = true
					stateMu.Unlock()
					return
				}
				stateMu.Unlock()
				s.opts.Log("[surge-openclaw] OpenClaw exited outside a supervised stop")
				if s.opts.OnUnexpectedChildExit != nil {
					s.opts.OnUnexpectedChildExit()
				}
			}
		}()

		pidErr := s.recordChildPID(spawned.PID())
		if s.getChild() != spawned {
			_ = s.forgetChildPID()
		}
		if pidErr != nil {
			return GateState{}, pidErr
		}

		healthErr := s.waitForHealth(spawned)
		if healthErr != nil {
			if !retriedPreHealthExit && s.shutdownCtx.Err() == nil {
				s.opts.Log(fmt.Sprintf("[surge-openclaw] OpenClaw did not become healthy; restarting once: %s", healthErr.Error()))
				_ = s.stopChild(false)
				stateMu.Lock()
				ebh := exitedBeforeHealth
				stateMu.Unlock()
				if ebh {
					<-exitCleanupDone
				}
				retriedPreHealthExit = true
				continue
			}
			return GateState{}, healthErr
		}

		if s.getChild() != spawned {
			stateMu.Lock()
			ebh := exitedBeforeHealth
			stateMu.Unlock()
			if ebh && !retriedPreHealthExit && s.shutdownCtx.Err() == nil {
				<-exitCleanupDone
				retriedPreHealthExit = true
				continue
			}
			return GateState{}, errors.New("OpenClaw exited before becoming healthy")
		}

		s.opts.Log(fmt.Sprintf("[surge-openclaw] OpenClaw healthy after %dms", time.Since(spawnedAt).Milliseconds()))
		if err := s.shutdownCtx.Err(); err != nil {
			return GateState{}, err
		}
		stateMu.Lock()
		healthy = true
		stateMu.Unlock()
		if err := s.opts.BootWatcher.Healthy(s.shutdownCtx); err != nil {
			return GateState{}, err
		}
		if err := s.shutdownCtx.Err(); err != nil {
			return GateState{}, err
		}
		return s.gate.MarkRunning(s.opts.PodUID, afterPrep.MigrationID)
	}
}

func assertUserStoreMigrationComplete(openclawDir string) error {
	_, err := os.Stat(filepath.Join(openclawDir, builderMigrationFile))
	if err == nil {
		return errors.New("User store migration is incomplete; rerun the held migration before starting OpenClaw")
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *Supervisor) startChild(prepare bool) (GateState, error) {
	if err := s.shutdownCtx.Err(); err != nil {
		return GateState{}, err
	}
	s.mu.Lock()
	if s.starting != nil {
		res := s.starting
		s.mu.Unlock()
		<-res.done
		return res.state, res.err
	}
	res := &startResult{done: make(chan struct{})}
	s.starting = res
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		if s.starting == res {
			s.starting = nil
		}
		s.mu.Unlock()
		close(res.done)
	}()

	work := func() (GateState, error) {
		before, err := s.current()
		if err != nil {
			return GateState{}, err
		}
		if err := s.shutdownCtx.Err(); err != nil {
			return GateState{}, err
		}
		if before.Mode != "permitted" {
			return GateState{}, errors.New("surge OpenClaw process is held")
		}
		if s.getChild() != nil {
			return before, nil
		}
		if err := assertUserStoreMigrationComplete(s.opts.OpenClawDir); err != nil {
			return GateState{}, err
		}
		if _, err := s.gate.MarkStarting(s.opts.PodUID, before.MigrationID); err != nil {
			return GateState{}, err
		}
		return s.startPermittedOpenClawChild(before, prepare)
	}

	state, err := work()
	if err != nil {
		var cleanupErrs []error
		if stopErr := s.stopChild(false); stopErr != nil {
			cleanupErrs = append(cleanupErrs, stopErr)
		}
		if cur, curErr := s.current(); curErr != nil {
			cleanupErrs = append(cleanupErrs, curErr)
		} else if cur.Mode == "permitted" {
			if _, markErr := s.gate.MarkHeld(s.opts.PodUID, cur.MigrationID); markErr != nil {
				cleanupErrs = append(cleanupErrs, markErr)
			}
		}
		if len(cleanupErrs) > 0 {
			combined := append([]error{err}, cleanupErrs...)
			res.err = fmt.Errorf("OpenClaw start failed and process hold cleanup failed: %w", errors.Join(combined...))
			return GateState{}, res.err
		}
		res.err = err
		return GateState{}, err
	}
	res.state = state
	return state, nil
}

func (s *Supervisor) runSerial(work func() (GateState, error)) (GateState, error) {
	if err := s.shutdownCtx.Err(); err != nil {
		return GateState{}, err
	}
	select {
	case <-s.serialCh:
	case <-s.shutdownCtx.Done():
		return GateState{}, s.shutdownCtx.Err()
	}
	defer func() {
		s.serialCh <- struct{}{}
	}()
	if err := s.shutdownCtx.Err(); err != nil {
		return GateState{}, err
	}
	return work()
}

func (s *Supervisor) assertNormalStartAuthorized(ctx context.Context) error {
	if !s.opts.DurableRebuildHeld {
		return nil
	}
	if s.opts.AssertDurableRebuildPromoted == nil {
		return errors.New("Durable rebuild candidate requires signed restore")
	}
	return s.opts.AssertDurableRebuildPromoted(ctx)
}

func (s *Supervisor) permitNormal(awaitReady bool) (GateState, error) {
	if err := s.assertNormalStartAuthorized(s.shutdownCtx); err != nil {
		return GateState{}, err
	}
	permitted, err := s.gate.PermitNormal(s.opts.PodUID)
	if err != nil {
		return GateState{}, err
	}
	if awaitReady {
		return s.startChild(true)
	}
	if s.getChild() == nil {
		s.initialWG.Add(1)
		go func() {
			defer s.initialWG.Done()
			if _, err := s.runSerial(func() (GateState, error) {
				return s.startChild(true)
			}); err != nil {
				s.opts.Log(fmt.Sprintf("[surge-openclaw] background permitted start failed: %s", err.Error()))
			}
		}()
	}
	return permitted, nil
}

func (s *Supervisor) holdNormal() (GateState, error) {
	if _, err := s.gate.HoldNormal(s.opts.PodUID); err != nil {
		return GateState{}, err
	}
	_ = s.stopChild(false)
	return s.gate.MarkHeld(s.opts.PodUID, "")
}

func (s *Supervisor) stopAndMarkHeld(state GateState, input MigrationRequest) (GateState, error) {
	_ = s.stopChild(false)
	if state.Phase == "cancelling" {
		return state, nil
	}
	return s.gate.MarkHeld(s.opts.PodUID, input.MigrationID)
}

func (s *Supervisor) migrateHeldUserStores(expectedPodUID string) (GateState, error) {
	if expectedPodUID != s.opts.PodUID {
		return GateState{}, errors.New("User store migration addresses another allocation")
	}
	cur, err := s.current()
	if err != nil {
		return GateState{}, err
	}
	if cur.Role != "normal" {
		return GateState{}, errors.New("User store migration requires a normal allocation without an active handoff")
	}
	released, err := s.readinessReleased(s.shutdownCtx)
	if err != nil {
		return GateState{}, err
	}
	if !released {
		return GateState{}, errors.New("User store migration requires a previously serving retained source allocation")
	}
	if _, err := s.holdNormal(); err != nil {
		return GateState{}, err
	}
	if err := s.reapOrphanedOpenClaw(); err != nil {
		return GateState{}, err
	}
	assertHeld := func() error {
		if err := s.shutdownCtx.Err(); err != nil {
			return err
		}
		state, err := s.current()
		if err != nil {
			return err
		}
		if s.getChild() != nil || state.Role != "normal" || state.Mode != "held" || state.Phase != "held" {
			return errors.New("User store migration lost its stopped-writer hold")
		}
		return nil
	}
	if err := assertHeld(); err != nil {
		return GateState{}, err
	}
	if s.opts.MigrateUserStores == nil {
		return GateState{}, errors.New("User store migration handler is unavailable")
	}
	if err := s.opts.MigrateUserStores(s.shutdownCtx, assertHeld); err != nil {
		return GateState{}, err
	}
	if err := assertHeld(); err != nil {
		return GateState{}, err
	}
	return s.current()
}

func (s *Supervisor) readinessReleased(ctx context.Context) (bool, error) {
	if s.opts.ReadinessReleased != nil {
		return s.opts.ReadinessReleased(ctx)
	}
	return s.readiness.Released()
}

func (s *Supervisor) dispatch(req SupervisorRequest) (GateState, error) {
	switch req.Action {
	case "status":
		return s.current()
	case "hold-normal":
		return s.holdNormal()
	case "migrate-builder-stores":
		return s.migrateHeldUserStores(req.ExpectedPodUID)
	case "permit-normal":
		awaitReady := req.AwaitReady == nil || *req.AwaitReady
		return s.permitNormal(awaitReady)
	case "settle":
		return s.gate.Settle(s.opts.PodUID)
	}

	migReq := MigrationRequest{
		MigrationID:  req.MigrationID,
		Slug:         req.Slug,
		TargetPodUID: req.TargetPodUID,
	}

	switch req.Action {
	case "hold":
		state, err := s.gate.Hold(s.opts.PodUID, migReq)
		if err != nil {
			return GateState{}, err
		}
		return s.stopAndMarkHeld(state, migReq)
	case "rehold":
		state, err := s.gate.ReholdTarget(s.opts.PodUID, migReq)
		if err != nil {
			return GateState{}, err
		}
		if err := s.readiness.Hold(); err != nil {
			return GateState{}, err
		}
		return s.stopAndMarkHeld(state, migReq)
	case "rehold-released-target":
		state, err := s.gate.ReholdReleasedTarget(s.opts.PodUID, migReq)
		if err != nil {
			return GateState{}, err
		}
		if err := s.readiness.Hold(); err != nil {
			return GateState{}, err
		}
		return s.stopAndMarkHeld(state, migReq)
	case "claim":
		return s.gate.ClaimTargetCompletion(s.opts.PodUID, migReq)
	case "finalize-cancellation":
		return s.gate.FinalizeTargetCancellation(s.opts.PodUID, migReq)
	case "release-target":
		state, err := s.current()
		if err != nil {
			return GateState{}, err
		}
		if state.Role == "normal" && terminalTargetMatches(state, migReq) {
			if err := s.readiness.Release(migReq.TargetPodUID); err != nil {
				return GateState{}, err
			}
			return state, nil
		}
		if !(state.Role == "target" && state.Mode == "permitted" && sameMigration(state, migReq)) {
			return GateState{}, errors.New("surge OpenClaw process gate does not permit this target migration")
		}
		if err := s.readiness.Release(migReq.TargetPodUID); err != nil {
			return GateState{}, err
		}
		return s.gate.SettleTargetCompletion(s.opts.PodUID, migReq)
	case "hydrate":
		return s.gate.HydrateTarget(s.opts.PodUID, migReq)
	case "permit":
		if _, err := s.gate.PermitTarget(s.opts.PodUID, migReq); err != nil {
			return GateState{}, err
		}
		return s.startChild(false)
	case "unreserve":
		return s.gate.UnreserveTarget(s.opts.PodUID, migReq)
	case "resume":
		if _, err := s.gate.ResumeSource(s.opts.PodUID, migReq); err != nil {
			return GateState{}, err
		}
		if _, err := s.startChild(false); err != nil {
			return GateState{}, err
		}
		return s.gate.Settle(s.opts.PodUID)
	default:
		return GateState{}, errors.New("invalid surge OpenClaw process supervisor action")
	}
}

func (s *Supervisor) isInitialStartCancelled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.initialStartCancelled
}

func (s *Supervisor) cancelInitialStart() {
	s.mu.Lock()
	s.initialStartCancelled = true
	cancel := s.initialCancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Supervisor) recoverInitialStart(firstErr error, retryCtx context.Context) {
	failure := firstErr
	for attempt := 0; ; attempt++ {
		s.opts.Log(fmt.Sprintf("[surge-openclaw] initial permitted start failed: %s", failure.Error()))
		if s.isInitialStartCancelled() || s.shutdownCtx.Err() != nil {
			return
		}
		delay := InitialStartRetryMin << attempt
		if delay > InitialStartRetryMax || delay <= 0 {
			delay = InitialStartRetryMax
		}
		s.opts.Log(fmt.Sprintf("[surge-openclaw] retrying the initial start in %dms", delay.Milliseconds()))
		s.opts.Sleep(retryCtx, delay)
		if s.isInitialStartCancelled() || s.shutdownCtx.Err() != nil {
			return
		}
		_, err := s.runSerial(func() (GateState, error) {
			if s.isInitialStartCancelled() {
				return GateState{}, nil
			}
			if err := s.assertNormalStartAuthorized(s.shutdownCtx); err != nil {
				return GateState{}, err
			}
			if _, err := s.gate.PermitNormal(s.opts.PodUID); err != nil {
				return GateState{}, err
			}
			return s.startChild(false)
		})
		if err == nil {
			return
		}
		failure = err
	}
}

func respondJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Supervisor) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/" {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxJSONRequestBytes+1))
	if err != nil {
		s.opts.Log(fmt.Sprintf("[surge-openclaw] supervisor request failed: %s", err.Error()))
		respondJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if len(raw) > maxJSONRequestBytes {
		err := errors.New("request too large")
		s.opts.Log(fmt.Sprintf("[surge-openclaw] supervisor request failed: %s", err.Error()))
		respondJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	req, err := ParseSupervisorRequest(raw)
	if err != nil {
		s.opts.Log(fmt.Sprintf("[surge-openclaw] supervisor request failed: %s", err.Error()))
		respondJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	var state GateState
	if req.Action == "status" {
		state, err = s.dispatch(req)
	} else {
		state, err = s.runSerial(func() (GateState, error) {
			s.cancelInitialStart()
			owner := ""
			if req.MigrationID != "" {
				owner = fmt.Sprintf(" migration=%s slug=%s", req.MigrationID, req.Slug)
			}
			s.opts.Log(fmt.Sprintf("[surge-openclaw] gate request %s%s", req.Action, owner))
			return s.dispatch(req)
		})
	}
	if err != nil {
		s.opts.Log(fmt.Sprintf("[surge-openclaw] supervisor request failed: %s", err.Error()))
		respondJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	respondJSON(w, http.StatusOK, state)
}

func (s *Supervisor) SocketPath() string {
	return s.socketPath
}

func (s *Supervisor) State() (GateState, error) {
	return s.current()
}

func (s *Supervisor) Stop() error {
	s.stopOnce.Do(func() {
		s.shutdownCancel()
		s.cancelInitialStart()

		var errs []error
		if err := s.stopChild(true); err != nil {
			errs = append(errs, err)
		}

		s.initialWG.Wait()

		<-s.serialCh
		s.serialCh <- struct{}{}

		if err := s.forgetChildPID(); err != nil {
			errs = append(errs, err)
		}
		if s.server != nil {
			if err := s.server.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errs = append(errs, err)
			}
		}
		if err := os.Remove(s.socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
		if len(errs) > 0 {
			parts := make([]string, len(errs))
			for i, e := range errs {
				parts[i] = e.Error()
			}
			s.stopErr = fmt.Errorf("surge shutdown failed: %s", strings.Join(parts, "; "))
		}
		close(s.stopDone)
	})
	<-s.stopDone
	return s.stopErr
}

func initializeBootGate(s *Supervisor) (GateState, error) {
	prior, err := s.gate.Read()
	if err != nil {
		return GateState{}, err
	}
	matchingActivation := matchesBootActivation(s.opts, prior)
	holdForPrelaunch := s.opts.DurableRebuildHeld || s.opts.PrelaunchBoot || (s.opts.ActivationMigrationID != "" && !matchingActivation)
	if holdForPrelaunch {
		if err := s.readiness.Hold(); err != nil {
			return GateState{}, err
		}
		if err := s.reapOrphanedOpenClaw(); err != nil {
			return GateState{}, err
		}
	}
	released := false
	if !s.opts.DurableRebuildHeld {
		r, err := s.readinessReleased(s.shutdownCtx)
		if err != nil {
			return GateState{}, err
		}
		released = r
	}
	priorPhase := "none"
	if prior != nil {
		priorPhase = GatePhase(*prior)
	}
	act := s.opts.ActivationMigrationID
	if act == "" {
		act = "none"
	}
	s.opts.Log(fmt.Sprintf("[surge-openclaw] boot gate pod=%s prior=%s readinessReleased=%v prelaunchBoot=%v activation=%s hold=%v",
		s.opts.PodUID, priorPhase, released, s.opts.PrelaunchBoot, act, holdForPrelaunch))

	initial, err := s.gate.Ensure(s.opts.PodUID, released)
	if err != nil {
		return GateState{}, err
	}
	if holdForPrelaunch && !matchingActivation && (!s.opts.DurableRebuildHeld || initial.Role != "target") {
		initial, err = s.gate.HoldPrelaunch(s.opts.PodUID)
		if err != nil {
			return GateState{}, err
		}
	}
	if s.opts.PrelaunchBoot {
		if s.opts.PreparePrelaunch == nil {
			return GateState{}, errors.New("Isolated prelaunch config preparation is unavailable")
		}
		assertHeld := func() error {
			state, err := readOwnedSurgeGate(s.gate, s.opts.PodUID)
			if err != nil {
				return err
			}
			if state.Role != "normal" || state.Mode != "held" || state.Phase != "held" {
				return errors.New("Isolated prelaunch lost its stopped-writer hold")
			}
			if s.opts.AssertPrelaunchAuthority != nil {
				return s.opts.AssertPrelaunchAuthority(s.shutdownCtx)
			}
			return nil
		}
		if err := assertHeld(); err != nil {
			return GateState{}, err
		}
		if err := s.opts.PreparePrelaunch(s.shutdownCtx, assertHeld); err != nil {
			return GateState{}, err
		}
		if err := assertHeld(); err != nil {
			return GateState{}, err
		}
		initial, err = s.gate.PermitNormal(s.opts.PodUID)
		if err != nil {
			return GateState{}, err
		}
		if err := s.readiness.Release(s.opts.PodUID); err != nil {
			return GateState{}, err
		}
	}
	return initial, nil
}

func Start(opts Options) (*Supervisor, error) {
	if opts.Log == nil {
		opts.Log = func(string) {}
	}
	if opts.SocketPath == "" {
		opts.SocketPath = SocketPath(opts.OpenClawDir)
	}
	if opts.HealthTimeout <= 0 {
		opts.HealthTimeout = DefaultHealthTimeout
	}
	if opts.StopGrace <= 0 {
		opts.StopGrace = DefaultStopGrace
	}
	if opts.ProbeHealthz == nil {
		opts.ProbeHealthz = defaultProbeHealthz
	}
	if opts.Sleep == nil {
		opts.Sleep = defaultSleep
	}
	if opts.SpawnOpenClaw == nil {
		opts.SpawnOpenClaw = func() (SpawnedOpenClaw, error) {
			return defaultSpawnOpenClaw(environMap())
		}
	}
	if opts.PrepareTarget == nil {
		opts.PrepareTarget = func(ctx context.Context) error {
			return PrepareConfiguredIsolatedTarget(ctx, environMap(), nil)
		}
	}
	if opts.PrepareDatabases == nil {
		opts.PrepareDatabases = func(ctx context.Context) error {
			return defaultPrepareDatabases(ctx, opts.OpenClawDir, environMap(), opts.Log)
		}
	}
	if opts.BootWatcher == nil {
		opts.BootWatcher = noopBootWatcher{}
	}
	if opts.ProcessAlive == nil {
		opts.ProcessAlive = defaultProcessAlive
	}
	if opts.SignalProcessGroup == nil {
		opts.SignalProcessGroup = defaultSignalProcessGroup
	}

	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	serialCh := make(chan struct{}, 1)
	serialCh <- struct{}{}

	s := &Supervisor{
		socketPath:     opts.SocketPath,
		gate:           NewGate(opts.OpenClawDir, opts.Log),
		readiness:      NewReadinessGate(opts.OpenClawDir, opts.PodUID),
		opts:           opts,
		pidPath:        filepath.Join(opts.OpenClawDir, SurgeOpenClawPIDFile),
		shutdownCtx:    shutdownCtx,
		shutdownCancel: shutdownCancel,
		serialCh:       serialCh,
		stopDone:       make(chan struct{}),
	}

	initial, err := initializeBootGate(s)
	if err != nil {
		shutdownCancel()
		return nil, err
	}

	if err := os.MkdirAll(opts.OpenClawDir, 0o755); err != nil {
		shutdownCancel()
		return nil, err
	}
	if err := os.Remove(opts.SocketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		shutdownCancel()
		return nil, err
	}
	var ln net.Listener
	if opts.Listen != nil {
		ln, err = opts.Listen(opts.SocketPath)
		if err != nil {
			shutdownCancel()
			return nil, err
		}
	} else {
		ln, err = net.Listen("unix", opts.SocketPath)
		if err != nil {
			shutdownCancel()
			return nil, err
		}
		if err := os.Chmod(opts.SocketPath, 0o600); err != nil {
			_ = ln.Close()
			shutdownCancel()
			return nil, err
		}
	}

	srv := &http.Server{
		Handler: http.HandlerFunc(s.handleHTTP),
	}
	s.listener = ln
	s.server = srv

	go func() {
		_ = srv.Serve(ln)
	}()

	if initial.Mode == "permitted" {
		retryCtx, retryCancel := context.WithCancel(s.shutdownCtx)
		s.mu.Lock()
		s.initialCancel = retryCancel
		s.mu.Unlock()
		s.initialWG.Add(1)
		go func() {
			defer s.initialWG.Done()
			defer retryCancel()
			_, err := s.runSerial(func() (GateState, error) {
				return s.startChild(false)
			})
			if err != nil {
				s.recoverInitialStart(err, retryCtx)
			}
		}()
	}

	return s, nil
}

func runCommand(ctx context.Context, command string, args []string, env map[string]string) error {
	cmd := exec.CommandContext(ctx, command, args...)
	if env != nil {
		envSlice := make([]string, 0, len(env))
		for k, v := range env {
			envSlice = append(envSlice, k+"="+v)
		}
		cmd.Env = envSlice
	}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s failed: %w", command, strings.Join(args, " "), err)
	}
	return nil
}

func PrepareConfiguredIsolatedTarget(
	ctx context.Context,
	env map[string]string,
	run func(ctx context.Context, command string, args []string, env map[string]string) error,
) error {
	if run == nil {
		run = runCommand
	}
	tsx := env["TSX"]
	if tsx == "" {
		tsx = "/octogee/gateway/bundled-entrypoint-runner.sh"
	}
	policy := env["GATEWAY_CLASS_POLICY_PATH"]
	if policy == "" {
		policy = "/octogee/gateway/apply-gateway-class-policy.mjs"
	}
	nodeBin := "/usr/local/bin/node"
	if _, err := os.Stat(nodeBin); err != nil {
		nodeBin = "node"
	}
	userEnv := make(map[string]string, len(env)+1)
	for k, v := range env {
		userEnv[k] = v
	}
	userEnv["GATEWAY_CLASS"] = "isolated"

	if err := run(ctx, tsx, []string{"/octogee/scripts/entrypoints/pre-boot-config.ts"}, userEnv); err != nil {
		return err
	}
	if err := run(ctx, nodeBin, []string{policy}, userEnv); err != nil {
		return err
	}
	if err := run(ctx, tsx, []string{"/octogee/scripts/entrypoints/ensure-configured-agent-runtime-dirs.ts"}, userEnv); err != nil {
		return err
	}
	return run(ctx, tsx, []string{"/octogee/scripts/entrypoints/clean-user-project-placeholders.ts"}, userEnv)
}

func openclawStateRoot(env map[string]string, fallback string) string {
	if s := strings.TrimSpace(env["OPENCLAW_STATE_DIR"]); s != "" {
		return s
	}
	if s := strings.TrimSpace(env["OPENCLAW_DIR"]); s != "" {
		return s
	}
	if fallback != "" {
		return fallback
	}
	home := env["HOME"]
	if home == "" {
		home = "/home/node"
	}
	return filepath.Join(home, ".openclaw")
}

func assertUserPostgresSelection(ctx context.Context, env map[string]string, fallbackDir string) error {
	if !identity.IsIsolatedGatewayClassValue(env["GATEWAY_CLASS"]) {
		return nil
	}
	stateDir := openclawStateRoot(env, fallbackDir)
	configPath := env["OPENCLAW_CONFIG_PATH"]
	if configPath == "" {
		configPath = filepath.Join(stateDir, "system_config", "openclaw.json")
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	var cfg struct {
		Database struct {
			Engine   string `json:"engine"`
			Families map[string]struct {
				Engine string `json:"engine"`
			} `json:"families"`
		} `json:"database"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	stateFile := filepath.Join(stateDir, "state", "openclaw.sqlite")
	if _, err := os.Stat(stateFile); err == nil {
		anchor, err := (runtimerestore.NodeAnchorOps{}).ReadPostgresAgentAnchor(ctx, stateFile)
		if err != nil {
			return err
		}
		if anchor == nil {
			return errors.New("User stores require offline migration before startup")
		}
	}
	families := append([]string{"state", "agent"}, runtimerestore.AuxiliaryFamilies...)
	for _, family := range families {
		selected := cfg.Database.Families[family].Engine
		if selected == "" {
			selected = cfg.Database.Engine
		}
		if selected == "" {
			selected = "sqlite"
		}
		if selected != "sqlite" && selected != "postgres" {
			return fmt.Errorf("Invalid database engine for %s", family)
		}
		if selected != "postgres" {
			return errors.New("User stores require offline migration before startup")
		}
	}
	return nil
}

func runTsxEval(ctx context.Context, script string, env map[string]string, args ...string) error {
	nodeBin := "/usr/local/bin/node"
	if _, err := os.Stat(nodeBin); err != nil {
		nodeBin = "node"
	}
	loader := "/octogee/scripts/node_modules/tsx/dist/loader.mjs"
	allArgs := append([]string{"--import", loader, "--input-type=module", "-e", script}, args...)
	cmd := exec.CommandContext(ctx, nodeBin, allArgs...)
	cmd.Dir = "/octogee/scripts"
	if env != nil {
		envSlice := make([]string, 0, len(env))
		for k, v := range env {
			envSlice = append(envSlice, k+"="+v)
		}
		cmd.Env = envSlice
	}
	var stderr bytes.Buffer
	cmd.Stdout = os.Stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("%s", msg)
		}
		return err
	}
	return nil
}

func defaultPrepareDatabases(ctx context.Context, openclawDir string, env map[string]string, log func(string)) error {
	if err := assertUserPostgresSelection(ctx, env, openclawDir); err != nil {
		return err
	}
	stateDir := openclawStateRoot(env, openclawDir)
	prepEnv := make(map[string]string, len(env)+1)
	for k, v := range env {
		prepEnv[k] = v
	}
	prepEnv["OPENCLAW_STATE_DIR"] = stateDir
	if err := runCommand(ctx, "/octogee/gateway/bundled-entrypoint-runner.sh", []string{"/octogee/scripts/entrypoints/prepare-openclaw-sqlite-journals.ts"}, prepEnv); err != nil {
		return err
	}
	if identity.IsIsolatedGatewayClassValue(env["GATEWAY_CLASS"]) && env["GATEWAY_RUNTIME_KIND"] == "cluster" {
		stateFile := filepath.Join(stateDir, "state", "openclaw.sqlite")
		if _, err := os.Stat(stateFile); err == nil {
			const script = `import { prepareGatewayStateStore } from "./lib/gateway-state-store-preparation.js";
await prepareGatewayStateStore({ log: (m) => console.log(m) });`
			if err := runTsxEval(ctx, script, prepEnv); err != nil {
				return err
			}
		}
	}
	_ = log
	return nil
}

type surgeBootWatcher struct {
	openclawDir string
	gatewayID   string
	revisionID  string
	releaseKey  string
	env         map[string]string
	log         func(string)
}

func (w *surgeBootWatcher) BeforeStart(ctx context.Context) error {
	client := fleetbroker.NewClient(w.gatewayID, w.revisionID, fleetbroker.ClientOptions{
		LookupEnv: func(k string) string { return w.env[k] },
	})
	var inspectFn func(context.Context) error
	if identity.IsIsolatedGatewayClassValue(w.env["GATEWAY_CLASS"]) {
		configPath := w.env["OPENCLAW_CONFIG_PATH"]
		if configPath == "" {
			configPath = filepath.Join(w.openclawDir, "openclaw.json")
		}
		inspectFn = func(c context.Context) error {
			const script = `import { inspectConfiguredUserAgentStores } from "./lib/openclaw-user-store-preflight.js";
await inspectConfiguredUserAgentStores({ stateDir: process.argv[1], configPath: process.argv[2] });`
			return runTsxEval(c, script, w.env, w.openclawDir, configPath)
		}
	}
	return openclawboot.RunPhase(ctx, "before-start", true, openclawboot.Options{
		LookupEnv:         func(k string) string { return w.env[k] },
		Client:            client,
		Log:               w.log,
		InspectUserStores: inspectFn,
		InstalledOpenClawBuild: func() (string, error) {
			return openclawboot.ReadInstalledOpenClawBuild(OpenClawBinary)
		},
	})
}

func (w *surgeBootWatcher) Healthy(ctx context.Context) error {
	client := fleetbroker.NewClient(w.gatewayID, w.revisionID, fleetbroker.ClientOptions{
		LookupEnv: func(k string) string { return w.env[k] },
	})
	return openclawboot.RunPhase(ctx, "healthy", true, openclawboot.Options{
		LookupEnv: func(k string) string { return w.env[k] },
		Client:    client,
		Log:       w.log,
		InstalledOpenClawBuild: func() (string, error) {
			return openclawboot.ReadInstalledOpenClawBuild(OpenClawBinary)
		},
	})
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

func Run(_ []string) int {
	logger := servicelogger.New("surge-openclaw-supervisor")
	env := environMap()

	podUID := strings.TrimSpace(env["POD_UID"])
	if podUID == "" {
		logger.Error("[surge-openclaw] supervisor fatal: POD_UID is required for the surge OpenClaw supervisor")
		return 1
	}
	gatewayID := strings.TrimSpace(env["GATEWAY_ID"])
	if gatewayID == "" {
		logger.Error("[surge-openclaw] supervisor fatal: GATEWAY_ID is required for the surge OpenClaw supervisor")
		return 1
	}
	revisionID := strings.TrimSpace(env["GATEWAY_REVISION_ID"])
	if revisionID == "" {
		revisionID = gatewayID
	}
	releaseKey := strings.TrimSpace(env["GATEWAY_IMAGE_TAG"])
	if releaseKey == "" {
		releaseKey = strings.TrimSpace(env["BUILD_SHA"])
	}
	if releaseKey == "" {
		logger.Error("[surge-openclaw] supervisor fatal: GATEWAY_IMAGE_TAG or BUILD_SHA is required for the surge OpenClaw supervisor")
		return 1
	}
	openclawDir := strings.TrimSpace(env["OPENCLAW_DIR"])
	if openclawDir == "" {
		openclawDir = DefaultOpenClawDir
	}

	client := fleetbroker.NewClient(gatewayID, revisionID, fleetbroker.ClientOptions{
		LookupEnv: func(k string) string { return env[k] },
	})
	readIdentity := func(ctx context.Context, nativeBoot bool) (*identity.UserIdentity, error) {
		return client.BuilderIdentity(ctx, fleetbroker.BuilderIdentityOptions{
			NativeBoot:         nativeBoot,
			DurableRebuildHeld: env["GATEWAY_RUNTIME_KIND"] == "gce-vm",
		})
	}
	readBootMode, readAllocationAuthority := UserAuthorityReaders(env, readIdentity)

	ctx := context.Background()
	boot, err := readBootMode(ctx)
	if err != nil {
		logger.Error(fmt.Sprintf("[surge-openclaw] supervisor fatal: %s", err.Error()))
		return 1
	}

	hostname, err := os.Hostname()
	if err != nil {
		logger.Error(fmt.Sprintf("[surge-openclaw] supervisor fatal: %s", err.Error()))
		return 1
	}
	pidNs, err := lockrecovery.CurrentPIDNamespace()
	if err != nil {
		logger.Error(fmt.Sprintf("[surge-openclaw] supervisor fatal: %s", err.Error()))
		return 1
	}
	lockEnv := make(map[string]string, len(env)+2)
	for k, v := range env {
		lockEnv[k] = v
	}
	lockEnv["OPENCLAW_STATE_DIR"] = openclawDir
	lockEnv["OPENCLAW_CONFIG_PATH"] = filepath.Join(openclawDir, "system_config", "openclaw.json")
	if _, err := lockrecovery.RecoverIsolatedPodGatewayLocks(lockrecovery.StartOptions{
		Env:          lockEnv,
		Hostname:     hostname,
		PIDNamespace: pidNs,
		Run:          lockrecovery.RunOpenClawOS,
		Log:          logger.Info,
	}); err != nil {
		logger.Error(fmt.Sprintf("[surge-openclaw] supervisor fatal: %s", err.Error()))
		return 1
	}

	unexpectedExitCh := make(chan struct{}, 1)
	sup, err := Start(Options{
		OpenClawDir:           openclawDir,
		PodUID:                podUID,
		Log:                   logger.Info,
		PrelaunchBoot:         boot.PrelaunchBoot,
		DurableRebuildHeld:    boot.DurableRebuildHeld,
		ActivationMigrationID: boot.ActivationMigrationID,
		BootWatcher: &surgeBootWatcher{
			openclawDir: openclawDir,
			gatewayID:   gatewayID,
			revisionID:  revisionID,
			releaseKey:  releaseKey,
			env:         env,
			log:         logger.Info,
		},
		AssertDurableRebuildPromoted: func(ctx context.Context) error {
			current, err := readBootMode(ctx)
			if err != nil {
				return err
			}
			if current.DurableRebuildHeld || boot.UserAuthorityKey == "" || current.UserAuthorityKey != boot.UserAuthorityKey {
				return errors.New("Durable rebuild candidate requires signed restore")
			}
			return nil
		},
		PrepareSystemStore: func(ctx context.Context, assertStopped func() error) error {
			anchorPath := filepath.Join(openclawDir, "agents", "octogee-unmatched-route", "agent", "openclaw-agent.sqlite")
			if _, err := os.Lstat(anchorPath); errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err := assertStopped(); err != nil {
				return err
			}
			authority, hasAuthority, err := readAllocationAuthority(ctx)
			if err != nil {
				return err
			}
			const script = `import { prepareUserSystemStore } from "./lib/user-system-store.js";
const root = process.argv[1];
const podUid = process.argv[2];
const expectedAuth = process.argv[3];
const hasAuth = process.argv[4] === "1";
import * as fs from "node:fs/promises";
import * as path from "node:path";
const assertCurrent = async () => {
  const gate = JSON.parse(await fs.readFile(path.join(root, ".surge-openclaw-process-gate.json"), "utf8"));
  if (gate.podUid !== podUid || gate.mode !== "permitted" || gate.phase !== "starting") {
    throw new Error("User system-store preparation lost its stopped-writer boundary");
  }
};
await prepareUserSystemStore({
  root,
  assertCurrent,
  log: (m) => console.log(m),
  readAuthority: hasAuth ? async () => expectedAuth : undefined,
});`
			hasAuthFlag := "0"
			if hasAuthority {
				hasAuthFlag = "1"
			}
			if err := runTsxEval(ctx, script, env, openclawDir, podUID, authority, hasAuthFlag); err != nil {
				return err
			}
			if err := assertStopped(); err != nil {
				return err
			}
			if hasAuthority {
				nextAuth, _, err := readAllocationAuthority(ctx)
				if err != nil {
					return err
				}
				if nextAuth != authority {
					return errors.New("User system-store allocation changed")
				}
			}
			return nil
		},
		AssertPrelaunchAuthority: func(ctx context.Context) error {
			current, err := readBootMode(ctx)
			if err != nil {
				return err
			}
			if !current.PrelaunchBoot || boot.UserAuthorityKey == "" || current.UserAuthorityKey != boot.UserAuthorityKey {
				return errors.New("Isolated prelaunch authority changed")
			}
			return nil
		},
		PreparePrelaunch: func(ctx context.Context, assertHeld func() error) error {
			if err := assertHeld(); err != nil {
				return err
			}
			const script = `import { prepareUserSystemStore } from "./lib/user-system-store.js";
import { prepareIsolatedPrelaunchConfig } from "./lib/system-config.js";
import { userClaimSlug } from "@octogee/shared/server/user-claim";
import * as fs from "node:fs/promises";
import * as path from "node:path";
const root = process.argv[1];
const podUid = process.argv[2];
const assertCurrent = async () => {
  const gate = JSON.parse(await fs.readFile(path.join(root, ".surge-openclaw-process-gate.json"), "utf8"));
  if (gate.role !== "normal" || gate.mode !== "held" || gate.phase !== "held" || gate.podUid !== podUid) {
    throw new Error("Isolated prelaunch lost its stopped-writer hold");
  }
};
await prepareUserSystemStore({ root, assertCurrent, log: (m) => console.log(m) });
const slug = userClaimSlug();
if (!slug) throw new Error("Isolated prelaunch requires its owner slug");
await prepareIsolatedPrelaunchConfig(root, slug);`
			if err := runTsxEval(ctx, script, env, openclawDir, podUID); err != nil {
				return err
			}
			return assertHeld()
		},
		MigrateUserStores: func(ctx context.Context, assertHeld func() error) error {
			if err := assertHeld(); err != nil {
				return err
			}
			const script = `import { migrateUserStores } from "./lib/user-store-migration.js";
import * as fs from "node:fs/promises";
import * as path from "node:path";
const root = process.argv[1];
const podUid = process.argv[2];
const assertHeld = async () => {
  const gate = JSON.parse(await fs.readFile(path.join(root, ".surge-openclaw-process-gate.json"), "utf8"));
  if (gate.role !== "normal" || gate.mode !== "held" || gate.phase !== "held" || gate.podUid !== podUid) {
    throw new Error("User store migration lost its stopped-writer hold");
  }
};
await migrateUserStores({ assertHeld, log: (m) => console.log(m) });`
			if err := runTsxEval(ctx, script, env, openclawDir, podUID); err != nil {
				return err
			}
			return assertHeld()
		},
		OnUnexpectedChildExit: func() {
			logger.Error("[surge-openclaw] exiting so the runner restarts the supervisor and OpenClaw")
			select {
			case unexpectedExitCh <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		logger.Error(fmt.Sprintf("[surge-openclaw] supervisor fatal: %s", err.Error()))
		return 1
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	select {
	case <-sigCh:
		if err := sup.Stop(); err != nil {
			logger.Error(fmt.Sprintf("[surge-openclaw] supervisor stop failed: %s", err.Error()))
			return 1
		}
		return 0
	case <-unexpectedExitCh:
		return 1
	}
}
