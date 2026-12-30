package gatewayboot

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// bootWith boots with fake children and returns the exit code and, in order, every step, pause and started child.
func bootWith(t *testing.T, class string, env map[string]string, run func(step string, attempt int) SpawnRunResult) (int, []string) {
	t.Helper()
	given := map[string]string{
		"GATEWAY_CLASS": class, "GATEWAY_ID": "gw-1", "OPENCLAW_GATEWAY_TOKEN": "tok", "GATEWAY_EPHEMERAL_HOME": "true",
		"OCTOGEE_RUNNER_HEARTBEAT_DIR": runnerHeartbeatDir(t), "OCTOGEE_RUNNER_METRICS_PORT": "0",
	}
	for name, value := range env {
		given[name] = value
	}
	h := newTestHarness(given)
	h.fs.dirs["/octogee/extensions"] = true
	h.fs.dirs["/opt/openclaw-runtime-deps/npm"] = true
	h.fs.files["/home/node/.openclaw/openclaw.json"] = "{}"
	var trace []string
	record := func(event string) {
		h.mu.Lock()
		defer h.mu.Unlock()
		trace = append(trace, event)
	}
	attempts := map[string]int{}
	h.deps.ApplyClassPolicy = func(context.Context, map[string]string) error {
		attempts[policy]++
		record(policy)
		if res := run(policy, attempts[policy]); res.Status != 0 {
			return &BootExitError{ExitCode: res.Status}
		}
		return nil
	}
	h.deps.QuarantineUserCronJobs = func(context.Context, map[string]string) error {
		attempts[quarantine]++
		record(quarantine)
		if res := run(quarantine, attempts[quarantine]); res.Status != 0 {
			return &BootExitError{ExitCode: res.Status}
		}
		return nil
	}
	h.spawn.runFn = func(_ string, args []string, _ SpawnRunOptions) (SpawnRunResult, error) {
		step := strings.Join(args, " ")
		attempts[step]++
		if args[0] != "-C" {
			record(step)
		}
		result := run(step, attempts[step])
		if args[0] == BootEntrypoints.UserIdentity && result.Status == 0 {
			result.Stdout = "alice\n"
		}
		return result, nil
	}
	h.spawn.spawnBgFn = func(_ string, args []string, _ map[string]string) BackgroundChildHandle {
		record("start " + args[0])
		child := newFakeBgChild(700)
		child.exit(0)
		if args[0] == BootEntrypoints.SurgeOpenclawSupervisor {
			go h.sigs.emit(syscall.SIGTERM)
		}
		return child
	}
	h.deps.RetryDelay = 7 * time.Millisecond
	h.deps.Sleep = func(_ context.Context, delay time.Duration) {
		if delay == h.deps.RetryDelay {
			record("pause")
		}
	}
	code, err := RunGatewayBoot(h.deps)
	if err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return code, slices.Clone(trace)
}

const (
	policy     = "apply-gateway-class-policy"
	quarantine = "quarantine-user-cron-jobs"
	defers     = " --defer-builder-store-migration"
)

var bootOrder = map[string][]string{
	"shared": {
		BootEntrypoints.ClaimEphemeralWriter, BootEntrypoints.RecoverLocks, policy, BootEntrypoints.PreBootConfig, policy, quarantine,
		BootEntrypoints.PrepareOpenclawSqliteJournals, BootEntrypoints.OpenclawBootSentinel + " before-start", "start gateway",
	},
	"isolated": {
		BootEntrypoints.UserIdentity, BootEntrypoints.CleanUserProjectPlaceholders, BootEntrypoints.ClaimEphemeralWriter, BootEntrypoints.RecoverLocks,
		BootEntrypoints.SystemConfigRestore, BootEntrypoints.ConfiguredUserBootstrap, BootEntrypoints.IsolatedRuntimeStateRestore + defers,
		BootEntrypoints.AgentAnchorRestore, policy, BootEntrypoints.PreBootConfig + defers, policy, BootEntrypoints.EnsureConfiguredAgentRuntimeDirs,
		BootEntrypoints.UserClaim + " mark-overlay-applied",
	},
}

func TestBootStopsAtARefusingStepBeforeOpenClawStarts(t *testing.T) {
	vm := map[string]string{"GATEWAY_RUNTIME_KIND": "gce-vm"}
	for _, tc := range []struct {
		class, step string
		on          int
		env         map[string]string
		exit, want  int
	}{
		{"shared", policy, 1, nil, 41, 41},
		{"shared", BootEntrypoints.PreBootConfig, 1, nil, 42, 42},
		{"shared", policy, 2, nil, 43, 43},
		{"shared", quarantine, 1, nil, 44, 44},
		{"isolated", BootEntrypoints.UserIdentity, 1, nil, 2, 2},
		{"isolated", BootEntrypoints.UserIdentity, 1, nil, 72, 72},
		{"isolated", BootEntrypoints.UserIdentity, 1, vm, 72, 0},
		{"isolated", BootEntrypoints.CleanUserProjectPlaceholders, 1, nil, 45, 45},
		{"isolated", BootEntrypoints.ClaimEphemeralWriter, 1, nil, 46, 46},
		{"isolated", BootEntrypoints.RecoverLocks, 1, nil, 47, 47},
		{"isolated", BootEntrypoints.IsolatedRuntimeStateRestore + defers, 1, nil, 2, 2},
		{"isolated", policy, 1, nil, 48, 48},
		{"isolated", BootEntrypoints.PreBootConfig + defers, 1, nil, 49, 49},
		{"isolated", policy, 2, nil, 50, 50},
		{"isolated", BootEntrypoints.UserClaim + " mark-overlay-applied", 1, nil, 51, 51},
	} {
		t.Run(tc.class+" "+tc.step+" "+strconv.Itoa(tc.want), func(t *testing.T) {
			code, trace := bootWith(t, tc.class, tc.env, func(step string, attempt int) SpawnRunResult {
				if step == tc.step && attempt == tc.on {
					return SpawnRunResult{Status: tc.exit}
				}
				return SpawnRunResult{}
			})
			if code != tc.want {
				t.Errorf("boot exited %d, want %d", code, tc.want)
			}
			var want []string
			for seen := 0; seen < tc.on; {
				step := bootOrder[tc.class][len(want)]
				want = append(want, step)
				if step == tc.step {
					seen++
				}
			}
			if !slices.Equal(trace, want) {
				t.Errorf("boot ran %q, want %q", trace, want)
			}
		})
	}
}

func TestBootWaitsForTheDataPlane(t *testing.T) {
	waits := []string{
		BootEntrypoints.UserIdentity, BootEntrypoints.SystemConfigRestore, BootEntrypoints.ConfiguredUserBootstrap,
		BootEntrypoints.IsolatedRuntimeStateRestore + defers, BootEntrypoints.AgentAnchorRestore,
	}
	_, trace := bootWith(t, "isolated", nil, func(step string, attempt int) SpawnRunResult {
		if slices.Contains(waits, step) && attempt < 3 {
			return SpawnRunResult{Status: 1}
		}
		return SpawnRunResult{}
	})
	var want []string
	for _, step := range bootOrder["isolated"] {
		if slices.Contains(waits, step) {
			want = append(want, step, "pause", step, "pause")
		}
		want = append(want, step)
	}
	started := slices.IndexFunc(trace, func(event string) bool { return strings.HasPrefix(event, "start ") })
	if started < 0 || !slices.Equal(trace[:started], want) {
		t.Errorf("before the first child, boot ran %q, want %q", trace, want)
	}
	if !slices.Contains(trace, "start "+BootEntrypoints.SurgeOpenclawSupervisor) {
		t.Error("boot did not start OpenClaw")
	}
}

func TestSharedBootStartsOpenClawAfterEveryStep(t *testing.T) {
	code, trace := bootWith(t, "shared", nil, func(string, int) SpawnRunResult { return SpawnRunResult{} })
	if code != 0 || !slices.Equal(trace, bootOrder["shared"]) {
		t.Errorf("boot exited %d after %q", code, trace)
	}
}
