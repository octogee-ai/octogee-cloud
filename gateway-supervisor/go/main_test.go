package main

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/gatewayboot"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/provisioner"
)

func TestResolveDispatch(t *testing.T) {
	supported := []string{
		"secret-resolver",
		"clean-user-project-placeholders",
		"claim-ephemeral-writer",
		"recover-restarted-gateway-container-locks",
		"prepare-project-storage",
		"shared-maintenance-startup",
		"user-claim",
		"user-identity",
		"github-cli-auth-hydrate",
		"isolated-toolchain-hydrator",
		"gitea-broker-probe",
		"openclaw-boot-sentinel",
		"source-transfer-stage",
		"ensure-configured-agent-runtime-dirs",
		"isolated-toolchain-command",
		"octo-desk",
		"octo-desktop-style",
		"octo-project",
		"system-config-restore",
		"system-config-watch",
		"byosub-syncback-runner",
		"configured-user-bootstrap",
		"isolated-runtime-state-restore",
		"agent-anchor-restore",
		"octogee-config",
		"prestop-flush",
		"gateway-boot",
		"surge-openclaw-supervisor",
		"held-native-offline-maintenance",
		"sync-subscription-profiles",
		"prepare-openclaw-sqlite-journals",
		"pre-boot-config",
		"publish-gateway-token",
		"checkpoint-gateway-schedules",
		"write-image-agent-schema-descriptor",
		"migrate-user-stores",
		"runner-metrics-exporter",
		"supervise-runner",
	}

	unsupportedNames := []string{"unported-entrypoint", ""}
	if provisioner.NativeRunner {
		supported = append(supported, "provisioner")
	} else {
		unsupportedNames = append(unsupportedNames, "provisioner")
	}
	for _, name := range supported {
		_, _, code, hasFn := resolveDispatch([]string{"/usr/local/bin/octogee-supervisor", "--supports", name})
		if hasFn || code != 0 {
			t.Fatalf("--supports %s: got code=%d hasFn=%v, want code=0 hasFn=false", name, code, hasFn)
		}

		fn, args, code, hasFn := resolveDispatch([]string{"/usr/local/bin/octogee-supervisor", name, "--flag", "x"})
		if !hasFn || fn == nil || code != 0 || len(args) != 2 || args[0] != "--flag" || args[1] != "x" {
			t.Fatalf("subcommand %s: got code=%d hasFn=%v args=%v", name, code, hasFn, args)
		}

		fn2, args2, code2, hasFn2 := resolveDispatch([]string{"/octogee/scripts/" + name, "arg1"})
		if !hasFn2 || fn2 == nil || code2 != 0 || len(args2) != 1 || args2[0] != "arg1" {
			t.Fatalf("multicall %s: got code=%d hasFn=%v args=%v", name, code2, hasFn2, args2)
		}
	}

	for _, unsupported := range unsupportedNames {
		_, _, code, hasFn := resolveDispatch([]string{"octogee-supervisor", "--supports", unsupported})
		if hasFn || code != 1 {
			t.Fatalf("--supports %q: got code=%d hasFn=%v, want code=1 hasFn=false", unsupported, code, hasFn)
		}
	}

	_, _, code, hasFn := resolveDispatch([]string{"octogee-supervisor", "--supports"})
	if hasFn || code != 1 {
		t.Fatalf("bare --supports: got code=%d hasFn=%v, want code=1", code, hasFn)
	}

	_, _, code, hasFn = resolveDispatch([]string{"octogee-supervisor"})
	if hasFn || code != 2 {
		t.Fatalf("no args: got code=%d hasFn=%v, want code=2", code, hasFn)
	}

	_, _, code, hasFn = resolveDispatch([]string{"octogee-supervisor", "unknown-cmd"})
	if hasFn || code != 2 {
		t.Fatalf("unknown cmd: got code=%d hasFn=%v, want code=2", code, hasFn)
	}
}

func TestSupervisorRunsEveryBootStep(t *testing.T) {
	steps := reflect.ValueOf(gatewayboot.BootEntrypoints)
	for i := range steps.NumField() {
		name := strings.TrimSuffix(filepath.Base(steps.Field(i).String()), ".ts")
		if name == "provisioner" && !provisioner.NativeRunner {
			continue
		}
		if _, _, code, _ := resolveDispatch([]string{"octogee-supervisor", "--supports", name}); code != 0 {
			t.Errorf("boot runs %s, which the supervisor does not have", name)
		}
	}
}
