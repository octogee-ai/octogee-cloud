package helm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestComputeChartFingerprintAndSharedIntent(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Chart.yaml"), []byte("name: octogee-gateway\nversion: 1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "templates", "deploy.yaml"), []byte("kind: Deployment\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fp1, err := ComputeChartFingerprint(dir)
	if err != nil || len(fp1) != 64 {
		t.Fatalf("unexpected fingerprint: fp=%q err=%v", fp1, err)
	}
	fp2, err := ComputeChartFingerprint(dir)
	if err != nil || fp1 != fp2 {
		t.Fatalf("expected deterministic fingerprint: %q vs %q", fp1, fp2)
	}

	digestTag := "v1@sha256:" + strings.Repeat("a", 64)
	intent := SharedRuntimeIntentForValues(SharedRuntimeInputs{
		GatewayClass:                "shared",
		ImageTag:                    digestTag,
		GatewayEdgeImageTag:         digestTag,
		ChartFingerprint:            fp1,
		DeploymentIntentFingerprint: strings.Repeat("b", 64),
	}, nil, false)
	if !strings.HasPrefix(intent, "v1:") || len(intent) != 67 {
		t.Fatalf("unexpected sharedRuntimeIntent: %q", intent)
	}
	if bad := SharedRuntimeIntentForValues(SharedRuntimeInputs{
		GatewayClass:                "shared",
		ImageTag:                    "latest",
		GatewayEdgeImageTag:         digestTag,
		ChartFingerprint:            fp1,
		DeploymentIntentFingerprint: strings.Repeat("b", 64),
	}, nil, false); bad != "" {
		t.Fatalf("expected non-immutable tag to yield empty shared intent, got %q", bad)
	}
}

func TestBuildUpgradeArgsForAnIsolatedGateway(t *testing.T) {
	args, err := BuildUpgradeArgs(UpsertInstanceOpts{
		Namespace:                   "octogee",
		GatewayID:                   "gw-s-0a1b2c3d",
		ImageRepository:             "ghcr.io/octogee-ai/gateway",
		ImageTag:                    "12345",
		ChartPath:                   "/charts/octogee-gateway",
		GatewayClass:                "isolated",
		DeploymentIntentFingerprint: strings.Repeat("c", 64),
	}, "octogee-gw-gw-s-0a1b2c3d", "10m", "")
	if err != nil {
		t.Fatalf("BuildUpgradeArgs failed: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--server-side=true",
		"--force-conflicts",
		"--take-ownership",
		"--set-string imageTag=12345",
		"--set-string turnCapability.secretName=gateway-turn-capability-gw-s-0a1b2c3d",
		"--wait",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in args: %s", want, joined)
		}
	}
}

func TestSubprocessRunnerRecoveryAndSSA(t *testing.T) {
	var commands [][]string
	var appliedPaths []string

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		appliedPaths = append(appliedPaths, req.Method+" "+req.URL.Path)
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		rec.WriteHeader(200)
		_, _ = rec.Write([]byte(`{}`))
		return rec.Result(), nil
	})
	tr, _ := kube.NewRoundTripperTransport((&url.URL{Scheme: "https", Host: "kubernetes.default.svc"}).String(), "tok", rt, nil)
	client := kube.NewClient("octogee", tr)

	runner := NewSubprocessRunner(RunnerDeps{
		K8sClient:          client,
		ApplyViaServerSide: true,
		RunHelm: func(_ context.Context, args []string, _ int) (SubprocessResult, error) {
			commands = append(commands, args)
			if len(args) > 0 && args[0] == "status" {
				return SubprocessResult{
					Code:   0,
					Stdout: `{"info":{"status":"pending-upgrade"},"version":2}`,
				}, nil
			}
			if len(args) > 0 && args[0] == "history" {
				return SubprocessResult{
					Code:   0,
					Stdout: `[{"revision":1,"status":"superseded"},{"revision":2,"status":"pending-upgrade"}]`,
				}, nil
			}
			if len(args) > 0 && args[0] == "rollback" {
				return SubprocessResult{Code: 0}, nil
			}
			if len(args) > 0 && args[0] == "template" {
				return SubprocessResult{
					Code:   0,
					Stdout: "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: octogee-gateway-gw-1\n  namespace: octogee\nspec:\n  replicas: 1\n",
				}, nil
			}
			return SubprocessResult{Code: 0}, nil
		},
	})

	err := runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
		Namespace:       "octogee",
		GatewayID:       "gw-1",
		ImageRepository: "ghcr.io/octogee-ai/gateway",
		ImageTag:        "sha-abc",
		ChartPath:       "/charts/gw",
		GatewayClass:    "isolated",
	})
	if err != nil {
		t.Fatalf("UpsertInstance SSA failed: %v", err)
	}
	if len(commands) != 4 || commands[1][0] != "history" || commands[2][0] != "rollback" || commands[3][0] != "template" {
		t.Fatalf("unexpected helm command sequence: %+v", commands)
	}
	if len(appliedPaths) != 1 || !strings.Contains(appliedPaths[0], "/deployments/octogee-gateway-gw-1") {
		t.Fatalf("unexpected SSA applied paths: %+v", appliedPaths)
	}
}

func TestSubprocessRunnerUninstallAndSharedInspection(t *testing.T) {
	if !IsRetryableUninstallFailure("gateway workload still terminating: pod/p1") {
		t.Fatal("expected terminating workload error to be retryable")
	}
	benignErr := `helm uninstall octogee-gw-s1 failed (code=1): uninstall: Failed to purge the release: secrets "sh.helm.release.v1.octogee-gw-s1.v2" not found; uninstallation completed with 1 error(s): resource Deployment still exists. status: Terminating, message: waiting`
	if !IsRetryableUninstallFailure(benignErr) {
		t.Fatal("expected benign uninstall error to be retryable")
	}

	digestTag := "v1@sha256:" + strings.Repeat("a", 64)
	fp := strings.Repeat("b", 64)
	dif := strings.Repeat("c", 64)
	sri := SharedRuntimeIntentForValues(SharedRuntimeInputs{
		GatewayClass:                "shared",
		ImageTag:                    digestTag,
		GatewayEdgeImageTag:         digestTag,
		ChartFingerprint:            fp,
		DeploymentIntentFingerprint: dif,
	}, nil, false)
	manifest := strings.Join([]string{
		"apiVersion: apps/v1",
		"kind: Deployment",
		"metadata:",
		"  name: octogee-gateway-shared-1",
		"  namespace: octogee",
		"spec:",
		"  template:",
		"    metadata:",
		"      labels:",
		"        gateway-class: shared",
		"        gateway-id: shared-1",
		"    spec:",
		"      containers:",
		"        - name: gateway",
		"          image: ghcr.io/octogee-ai/gateway:" + digestTag,
		"        - name: gateway-edge",
		"          image: ghcr.io/octogee-ai/edge:" + digestTag,
	}, "\n")

	statusPayload, _ := json.Marshal(map[string]any{
		"info":     map[string]any{"status": "deployed"},
		"version":  3,
		"manifest": manifest,
		"config": map[string]any{
			"gatewayId":                   "shared-1",
			"imageTag":                    digestTag,
			"image":                       map[string]any{"repository": "ghcr.io/octogee-ai/gateway", "tag": digestTag},
			"gatewayEdge":                 map[string]any{"image": map[string]any{"repository": "ghcr.io/octogee-ai/edge", "tag": digestTag}},
			"gatewayClass":                "shared",
			"sharedRuntimeIntent":         sri,
			"chartFingerprint":            fp,
			"deploymentIntentFingerprint": dif,
		},
	})

	runner := NewSubprocessRunner(RunnerDeps{
		RunHelm: func(_ context.Context, args []string, _ int) (SubprocessResult, error) {
			switch args[0] {
			case "status":
				return SubprocessResult{Code: 0, Stdout: string(statusPayload)}, nil
			case "template":
				return SubprocessResult{Code: 0, Stdout: manifest}, nil
			case "uninstall":
				return SubprocessResult{Code: 1, Stderr: "Error: uninstall: Release not loaded: octogee-gw-shared-1: release: not found"}, nil
			case "list":
				return SubprocessResult{Code: 0, Stdout: `[{"name":"octogee-gw-shared-1","namespace":"octogee","status":"pending-install"}]`}, nil
			}
			return SubprocessResult{Code: 0}, nil
		},
	})

	obs, err := runner.ReadSharedInstallation(context.Background(), "octogee", "shared-1", true)
	if err != nil || obs == nil || obs.SoftwareMatches == nil || !*obs.SoftwareMatches {
		t.Fatalf("unexpected shared installation observation: %+v err=%v", obs, err)
	}
	for _, bad := range []string{
		manifest + "\n---\n" + manifest,
		strings.Replace(manifest, "kind: Deployment", "kind: Service\nkind: Deployment", 1),
		strings.Replace(manifest, "gateway-id: shared-1", "gateway-id: shared-2", 1),
		strings.Replace(manifest, "name: gateway-edge", "name: gateway", 1),
	} {
		if verifySharedRenderedManifest(bad, "octogee", obs.Instance) {
			t.Fatal("accepted ambiguous or unrelated deployment")
		}
	}

	match, err := runner.MatchesDeployedManifest(context.Background(), UpsertInstanceOpts{
		Namespace:       "octogee",
		GatewayID:       "shared-1",
		ImageRepository: "ghcr.io/octogee-ai/gateway",
		ImageTag:        digestTag,
	}, 3)
	if err != nil || !match {
		t.Fatalf("expected deployed manifest match, got match=%v err=%v", match, err)
	}
	if err := runner.RemoveInstance(context.Background(), "octogee", "shared-1"); err != nil {
		t.Fatalf("expected not-found uninstall to succeed, got %v", err)
	}
	pending, err := runner.ListPendingReleases(context.Background(), "octogee")
	if err != nil || len(pending) != 1 || pending[0] != "shared-1" {
		t.Fatalf("unexpected pending releases: %v err=%v", pending, err)
	}
}

func TestRecoverOnlyPendingRelease(t *testing.T) {
	for _, tc := range []struct{ history, action string }{
		{`[{"revision":1,"status":"pending-install"}]`, "uninstall"},
		{`[{"revision":3,"status":"pending-upgrade"},{"revision":2,"status":"superseded"}]`, "rollback"},
		{`[{"revision":1,"status":"pending-upgrade"},{"revision":2,"status":"deployed"}]`, ""},
		{`[]`, ""},
	} {
		action := ""
		runner := NewSubprocessRunner(RunnerDeps{RunHelm: func(ctx context.Context, args []string, _ int) (SubprocessResult, error) {
			if args[0] == "history" {
				return SubprocessResult{Stdout: tc.history}, nil
			}
			action = args[0]
			return SubprocessResult{}, nil
		}})
		_, err := runner.RecoverRelease(t.Context(), "fixture", "shared-test")
		if (err == nil) != (tc.action != "") || action != tc.action {
			t.Fatalf("%s: %s, %v", tc.history, action, err)
		}
	}
}

func TestBuildUpgradeArgsPassesControlPlaneNamespaceWhenIsolated(t *testing.T) {
	args, err := BuildUpgradeArgs(UpsertInstanceOpts{
		Namespace:             "control-plane-gateways",
		ControlPlaneNamespace: "control-plane",
		GatewayID:             "shared-a",
		ImageRepository:       "ghcr.io/octogee-ai/gateway",
		ImageTag:              "12345",
		ChartPath:             "/charts/octogee-gateway",
		GatewayClass:          "shared",
	}, "octogee-gw-shared-a", "10m", "")
	if err != nil {
		t.Fatalf("BuildUpgradeArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-n control-plane-gateways",
		"--set-string controlPlaneNamespace=control-plane",
		"--set-string env.mmInternalUrl=http://mattermost.control-plane.svc.cluster.local:8065",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in args: %s", want, joined)
		}
	}
	if strings.Contains(joined, "mattermost.control-plane-gateways.svc.cluster.local") {
		t.Fatalf("mmInternalUrl must not target the isolated gateway namespace: %s", joined)
	}
}
