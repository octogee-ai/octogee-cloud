package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func checkOpenShellReport(t *testing.T, h *agentTestHarness, version string, ready, enabled, available bool) {
	t.Helper()
	calls := h.callsBySuffix("/vm-runtime")
	var report GatewayVmRuntimeRequest
	if len(calls) == 0 {
		t.Fatal("no runtime reports")
	}
	if err := json.Unmarshal([]byte(calls[len(calls)-1].Body), &report); err != nil {
		t.Fatal(err)
	}
	want := GatewayVmOpenShellSample{BundleVersion: version, Ready: ready, Enabled: enabled, Available: available}
	if report.Images == nil || report.Images.OpenShell == nil || *report.Images.OpenShell != want {
		t.Fatalf("missing or wrong report, want %+v, got %s", want, calls[len(calls)-1].Body)
	}
}

func TestOpenShellConvergenceRequiresVerifiedServiceAndCompletePolicyReload(t *testing.T) {
	ctx := context.Background()
	b := openshellBundleFixture()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, nil, nil, nil, nil, "")
	h.d.CheckOpenShell = func(context.Context) error { return errors.New("workspace unavailable") }
	state, err := ConvergeOnce(ctx, h.d, InitialAgentState(), nil, nil)
	if err == nil || state.AppliedVersion != nil || h.docker.containers[openShellGatewayContainer] != nil {
		t.Fatalf("enabled OpenShell on unavailable host: %+v, %v", state, err)
	}
	checkOpenShellReport(t, h, b.Version, false, true, false)

	h.d.CheckOpenShell = func(context.Context) error { return nil }
	b.OpenShell.GatewayEndpoint = "https://remote.example:17670"
	if _, err := ConvergeOnce(ctx, h.d, state, nil, nil); err == nil {
		t.Fatal("accepted non-local OpenShell gateway")
	}
	b.OpenShell.GatewayEndpoint = openShellLocalEndpoint
	h.docker.override = func(_ context.Context, method, p string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		if p == "/exec/gateway-cli/start" {
			return &DockerResponse{Status: 200, Raw: dockerMultiplexFrame(1, `{"sandboxes":[],"next_page_token":"partial"}`)}, true, nil
		}
		return nil, false, nil
	}
	state, err = ConvergeOnce(ctx, h.d, state, nil, nil)
	if err == nil || state.AppliedVersion != nil {
		t.Fatalf("acknowledged incomplete policy rollout: %+v, %v", state, err)
	}
	checkOpenShellReport(t, h, b.Version, false, true, true)

	h.docker.override = nil
	state, err = ConvergeOnce(ctx, h.d, state, nil, nil)
	if err != nil || state.AppliedVersion == nil || *state.AppliedVersion != b.Version {
		t.Fatalf("retry failed: %+v, %v", state, err)
	}
	checkOpenShellReport(t, h, b.Version, true, true, true)

	b.Version = "policy-edit"
	b.OpenShell.Policy.NetworkPolicies[0].Rules[0].Path = "/new"
	h.docker.override = func(_ context.Context, method, p string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		if strings.HasPrefix(p, "/exec/") && strings.HasSuffix(p, "/json") {
			return &DockerResponse{Status: 200, Body: map[string]any{"Running": true, "ExitCode": nil}}, true, nil
		}
		return nil, false, nil
	}
	state, err = ConvergeOnce(ctx, h.d, state, nil, nil)
	if err == nil || (state.AppliedVersion != nil && *state.AppliedVersion == b.Version) {
		t.Fatalf("acknowledged unfinished docker exec: %+v, %v", state, err)
	}
	checkOpenShellReport(t, h, b.Version, false, true, true)
	h.docker.override = nil
	if _, err := ConvergeOnce(ctx, h.d, state, nil, nil); err != nil {
		t.Fatal(err)
	}
	checkOpenShellReport(t, h, b.Version, true, true, true)
}

func TestOpenShellSameVersionLosesReadiness(t *testing.T) {
	b := openshellBundleFixture()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, nil, nil, nil, nil, "")
	state, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkOpenShellReport(t, h, b.Version, true, true, true)
	h.d.CheckOpenShell = func(context.Context) error { return errors.New("service offline") }
	if failed, err := ConvergeOnce(context.Background(), h.d, state, nil, nil); err == nil || failed.AppliedVersion != nil {
		t.Fatal("accepted service outage")
	}
	checkOpenShellReport(t, h, b.Version, false, true, false)
}

func TestOpenShellExplicitWithdrawalAfterRestart(t *testing.T) {
	b := homeBundleFixture()
	b.OpenShellWithdrawal = true
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, nil, nil, nil, nil, "")
	h.d.CheckOpenShell = nil
	h.docker.containers["orphan"] = &fakeContainerEntry{Config: map[string]any{"Image": "sandbox", "HostConfig": map[string]any{"CgroupParent": OpenShellSandboxCgroupParent}}, Running: true}
	if _, err := ConvergeOnce(context.Background(), h.d, InitialAgentState(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if h.docker.containers["orphan"] != nil {
		t.Fatal("withdrawal missed sandbox after loss of local config")
	}
	checkOpenShellReport(t, h, b.Version, true, false, false)
}

func TestOpenShellRollbackReappliesAfterInterruptedReload(t *testing.T) {
	fs := newFakeAgentFs(nil)
	cfg := openshellBundleFixture().OpenShell
	const root = "/srv/octogee"
	res, err := MaterializeOpenShellState(fs, root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.WriteFile(res.Dir+"/"+OpenShellAppliedPolicyFilename, res.PolicyFingerprint, 0644); err != nil {
		t.Fatal(err)
	}
	edited := openshellBundleFixture().OpenShell
	edited.Policy.NetworkPolicies[0].Rules[0].Path = "/changed"
	if _, err := MaterializeOpenShellState(fs, root, edited); err != nil {
		t.Fatal(err)
	}
	rollback, err := MaterializeOpenShellState(fs, root, cfg)
	if err != nil || !rollback.PolicyReloadNeeded {
		t.Fatalf("skipped rollback: %+v, %v", rollback, err)
	}
}
