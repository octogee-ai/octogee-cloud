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

func bootWith(t *testing.T, class string, env map[string]string, run func(step string, attempt int) SpawnRunResult) (int, *testHarness) {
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
	for _, script := range []string{"apply-gateway-class-policy.mjs", "quarantine-user-cron-jobs.mjs"} {
		h.fs.files["/octogee/gateway/"+script] = ""
	}
	h.fs.files["/home/node/.openclaw/openclaw.json"] = "{}"
	attempts := map[string]int{}
	h.spawn.runFn = func(_ string, args []string, _ SpawnRunOptions) (SpawnRunResult, error) {
		step := strings.Join(args, " ")
		attempts[step]++
		result := run(step, attempts[step])
		if args[0] == BootEntrypoints.UserIdentity && result.Status == 0 {
			result.Stdout = "alice\n"
		}
		return result, nil
	}
	h.spawn.spawnBgFn = func(_ string, args []string, _ map[string]string) BackgroundChildHandle {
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
			h.mu.Lock()
			defer h.mu.Unlock()
			h.sleepCnt++
		}
	}
	code, err := RunGatewayBoot(h.deps)
	if err != nil {
		t.Fatal(err)
	}
	return code, h
}

func TestBootStopsAtARefusingStepBeforeOpenClawStarts(t *testing.T) {
	const (
		policy     = "/octogee/gateway/apply-gateway-class-policy.mjs"
		quarantine = "/octogee/gateway/quarantine-user-cron-jobs.mjs"
		defers     = " --defer-builder-store-migration"
	)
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
			code, h := bootWith(t, tc.class, tc.env, func(step string, attempt int) SpawnRunResult {
				if step == tc.step && attempt == tc.on {
					return SpawnRunResult{Status: tc.exit}
				}
				return SpawnRunResult{}
			})
			if code != tc.want {
				t.Errorf("boot exited %d, want %d", code, tc.want)
			}
			if last := h.spawn.runCalls[len(h.spawn.runCalls)-1]; strings.Join(last.args, " ") != tc.step {
				t.Errorf("boot went on to %v", last.args)
			}
			if started := h.spawn.bgSnapshot(); len(started) != 0 {
				t.Errorf("boot started %v", started)
			}
		})
	}
}

func TestBootWaitsForTheDataPlane(t *testing.T) {
	steps := []string{
		BootEntrypoints.UserIdentity, BootEntrypoints.SystemConfigRestore, BootEntrypoints.ConfiguredUserBootstrap,
		BootEntrypoints.IsolatedRuntimeStateRestore + " --defer-builder-store-migration", BootEntrypoints.AgentAnchorRestore,
	}
	_, h := bootWith(t, "isolated", nil, func(step string, attempt int) SpawnRunResult {
		if slices.Contains(steps, step) && attempt < 3 {
			return SpawnRunResult{Status: 1}
		}
		return SpawnRunResult{}
	})
	var ran []string
	for _, call := range h.spawn.runCalls {
		if step := strings.Join(call.args, " "); slices.Contains(steps, step) {
			ran = append(ran, step)
		}
	}
	var want []string
	for _, step := range steps {
		want = append(want, step, step, step)
	}
	if !slices.Equal(ran, want) || h.sleepCnt != 2*len(steps) {
		t.Errorf("boot ran %v with %d pauses, want %v with a pause before each retry", ran, h.sleepCnt, want)
	}
	if !slices.ContainsFunc(h.spawn.bgSnapshot(), func(call bgCall) bool { return call.args[0] == BootEntrypoints.SurgeOpenclawSupervisor }) {
		t.Error("boot did not start OpenClaw")
	}
}
