package gatewayboot

import (
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/heartbeat"
)

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func readRunnerHeartbeat(dir, name string) (heartbeat.RunnerHeartbeat, bool) {
	for _, hb := range heartbeat.ReadHeartbeats(dir) {
		if hb.Name == name {
			return hb, true
		}
	}
	return heartbeat.RunnerHeartbeat{}, false
}

type sequencedChildren struct {
	mu       sync.Mutex
	children []*fakeBgChild
}

func (s *sequencedChildren) spawn(string, []string, map[string]string) BackgroundChildHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := newFakeBgChild(1000 + len(s.children))
	s.children = append(s.children, c)
	return c
}

func (s *sequencedChildren) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.children)
}

func (s *sequencedChildren) at(i int) *fakeBgChild {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.children[i]
}

func TestSupervisedRunnerRunsItsEntrypointDirectlyWithHeartbeatAndBackoff(t *testing.T) {
	hbDir := t.TempDir()
	h := newTestHarness(map[string]string{"OCTOGEE_RUNNER_HEARTBEAT_DIR": hbDir})
	var sleepMu sync.Mutex
	var sleeps []time.Duration
	h.deps.Sleep = func(_ context.Context, d time.Duration) {
		sleepMu.Lock()
		sleeps = append(sleeps, d)
		sleepMu.Unlock()
	}
	kids := &sequencedChildren{}
	h.spawn.spawnBgFn = kids.spawn
	sup := NewProcessSupervisor(h.deps)
	defer sup.Dispose()

	sup.SuperviseRunner(SupervisedRunnerSpec{
		Name:           "byosub-syncback",
		RestartDelayMs: 30000,
		RunnerCommand:  "/octogee/gateway/shared-auxiliary-runner.sh",
		EntrypointPath: BootEntrypoints.ByosubSyncbackRunner,
	})
	waitFor(t, "first runner", func() bool { return kids.count() == 1 })
	calls := h.spawn.bgSnapshot()
	if len(calls) != 1 || calls[0].cmd != "/octogee/gateway/shared-auxiliary-runner.sh" || !reflect.DeepEqual(calls[0].args, []string{BootEntrypoints.ByosubSyncbackRunner}) {
		t.Fatalf("runner spawned as %+v, want the runner command with only its entrypoint", calls)
	}
	waitFor(t, "running heartbeat", func() bool {
		hb, ok := readRunnerHeartbeat(hbDir, "byosub-syncback")
		return ok && hb.Running && hb.Restarts == 0
	})

	kids.at(0).exit(3)
	waitFor(t, "restarted runner", func() bool { return kids.count() == 2 })
	waitFor(t, "restart heartbeat", func() bool {
		hb, ok := readRunnerHeartbeat(hbDir, "byosub-syncback")
		return ok && hb.Running && hb.Restarts == 1
	})
	sleepMu.Lock()
	gotSleeps := append([]time.Duration(nil), sleeps...)
	sleepMu.Unlock()
	if !reflect.DeepEqual(gotSleeps, []time.Duration{30 * time.Second}) {
		t.Fatalf("restart backoff = %v, want [30s]", gotSleeps)
	}

	h.sigs.emit(syscall.SIGTERM)
	if got := kids.at(1).signals(); !reflect.DeepEqual(got, []syscall.Signal{syscall.SIGTERM}) {
		t.Fatalf("running runner got %v on shutdown, want SIGTERM", got)
	}
	kids.at(1).exit(143)
	waitFor(t, "stopped heartbeat", func() bool {
		hb, ok := readRunnerHeartbeat(hbDir, "byosub-syncback")
		return ok && !hb.Running && hb.LastExitCode != nil && *hb.LastExitCode == 143
	})
	if kids.count() != 2 {
		t.Fatalf("runner restarted during shutdown: %d spawns", kids.count())
	}
}

func TestSupervisedPrimaryRunnerIsTheRunnerProcess(t *testing.T) {
	hbDir := t.TempDir()
	h := newTestHarness(map[string]string{"OCTOGEE_RUNNER_HEARTBEAT_DIR": hbDir})
	kids := &sequencedChildren{}
	h.spawn.spawnBgFn = kids.spawn
	sup := NewProcessSupervisor(h.deps)
	defer sup.Dispose()

	sup.SupervisePrimaryRunner(SupervisedRunnerSpec{
		Name:           "surge-openclaw-supervisor",
		RestartDelayMs: 5000,
		RunnerCommand:  h.deps.Paths.BundledRunner,
		EntrypointPath: BootEntrypoints.SurgeOpenclawSupervisor,
	})
	waitFor(t, "primary runner", func() bool { return kids.count() == 1 })
	if sup.GetPrimaryOpenClaw() != kids.at(0) {
		t.Fatal("primary is not the spawned runner")
	}
	h.sigs.emit(syscall.SIGTERM)
	kids.at(0).exit(7)
	if code := sup.WaitForShutdown(); code != 7 {
		t.Fatalf("shutdown code = %d, want the runner's 7", code)
	}
	waitFor(t, "stopped heartbeat", func() bool {
		hb, ok := readRunnerHeartbeat(hbDir, "surge-openclaw-supervisor")
		return ok && !hb.Running
	})
}

func freeTCPPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
}

func TestMetricsExporterServesRunnerHeartbeatsFromTheBootProcess(t *testing.T) {
	hbDir := t.TempDir()
	port := freeTCPPort(t)
	h := newTestHarness(map[string]string{
		"OCTOGEE_RUNNER_HEARTBEAT_DIR": hbDir,
		"OCTOGEE_RUNNER_METRICS_PORT":  port,
		"OPENCLAW_DIR":                 filepath.Join(t.TempDir(), "openclaw"),
	})
	now := time.Now().UnixMilli()
	if err := heartbeat.WriteHeartbeat(hbDir, heartbeat.RunnerHeartbeat{Name: "fleet-controller", Running: true, StartedAt: now, Restarts: 2, Ts: now}); err != nil {
		t.Fatal(err)
	}
	sup := NewProcessSupervisor(h.deps)
	defer sup.Dispose()

	sup.StartMetricsExporter()

	get := func(path string) (int, string) {
		resp, err := http.Get("http://127.0.0.1:" + port + path)
		if err != nil {
			return 0, ""
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	waitFor(t, "metrics listener", func() bool { code, _ := get("/healthz"); return code == http.StatusOK })
	code, body := get("/metrics")
	if code != http.StatusOK || !strings.Contains(body, `octogee_runner_up{runner="fleet-controller"} 1`) || !strings.Contains(body, `octogee_runner_restart_total{runner="fleet-controller"} 2`) {
		t.Fatalf("/metrics = %d %q", code, body)
	}
	if calls := h.spawn.bgSnapshot(); len(calls) != 0 {
		t.Fatalf("metrics exporter spawned processes: %+v", calls)
	}

	h.sigs.emit(syscall.SIGTERM)
	waitFor(t, "metrics listener to stop", func() bool { code, _ := get("/healthz"); return code == 0 })
}

func TestAuxiliaryRunnersStartByClass(t *testing.T) {
	h := newTestHarness(nil)
	for class, want := range map[GatewayClass][]string{
		GatewayClassShared:   {"fleet-controller"},
		GatewayClassIsolated: {"fleet-controller", "isolated-toolchain-hydrator", "byosub-syncback", "system-config-watch"},
	} {
		var names []string
		for _, runner := range auxiliaryRunners(h.deps, class) {
			names = append(names, runner.Name)
		}
		if !reflect.DeepEqual(names, want) {
			t.Errorf("%s gateway runners = %v, want %v", class, names, want)
		}
	}
}

func TestStartOpenClawRuntimeSharedPollsStartupz(t *testing.T) {
	h := newTestHarness(map[string]string{"BUILD_SHA": "test-sha"})
	kids := &sequencedChildren{}
	h.spawn.spawnBgFn = kids.spawn
	h.deps.Sleep = func(context.Context, time.Duration) {}

	var fetchURLs []string
	h.deps.Fetch = func(_ context.Context, url string) (bool, error) {
		fetchURLs = append(fetchURLs, url)
		return len(fetchURLs) >= 2, nil
	}

	sup := NewProcessSupervisor(h.deps)
	defer sup.Dispose()

	if err := StartOpenClawRuntime(h.deps, sup, GatewayClassShared); err != nil {
		t.Fatalf("StartOpenClawRuntime() error = %v", err)
	}
	wantURLs := []string{
		"http://127.0.0.1:18789/startupz",
		"http://127.0.0.1:18789/startupz",
	}
	if !reflect.DeepEqual(fetchURLs, wantURLs) {
		t.Fatalf("fetch URLs = %v, want %v", fetchURLs, wantURLs)
	}
}
