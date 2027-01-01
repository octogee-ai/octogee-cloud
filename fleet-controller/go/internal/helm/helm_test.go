package helm

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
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

func TestSubprocessRunnerRecoversThenRecordsHelmRelease(t *testing.T) {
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
		K8sClient: client,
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
		t.Fatalf("UpsertInstance failed: %v", err)
	}
	if len(commands) != 4 || commands[1][0] != "history" || commands[2][0] != "rollback" || commands[3][0] != "upgrade" || !slices.Contains(commands[3], "--install") {
		t.Fatalf("unexpected helm command sequence: %+v", commands)
	}
	if len(appliedPaths) != 0 {
		t.Fatalf("gateway manifests bypassed the Helm release: %+v", appliedPaths)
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

func makeTestTurnSecret(t *testing.T, name, namespace, gatewayID string) (doc map[string]any, pubPEM, kid string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})
	pubPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	kid = turncap.KeyIDFromPublicKey(pub)
	doc = map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
			"labels": map[string]string{
				"octogee.io/gateway-id": gatewayID,
			},
		},
		"type": "Opaque",
		"data": map[string]string{
			"private-key": base64.StdEncoding.EncodeToString(privPEM),
			"public-key":  base64.StdEncoding.EncodeToString([]byte(pubPEM)),
			"kid":         base64.StdEncoding.EncodeToString([]byte(kid)),
		},
	}
	return doc, pubPEM, kid
}

func TestUpsertInstanceUsesCustomTurnCapabilitySecretName(t *testing.T) {
	const (
		ns           = "octogee"
		gatewayID    = "gw-1"
		customSecret = "custom-turn-cap-secret"
	)
	defaultSecret := kube.DefaultGatewayTurnCapabilitySecretName(gatewayID)
	customDoc, customPubPEM, customKID := makeTestTurnSecret(t, customSecret, ns, gatewayID)
	defaultDoc, defaultPubPEM, defaultKID := makeTestTurnSecret(t, defaultSecret, ns, gatewayID)
	if customKID == defaultKID {
		t.Fatal("test keypairs must differ")
	}

	secrets := map[string]map[string]any{
		"/api/v1/namespaces/" + ns + "/secrets/" + customSecret:  customDoc,
		"/api/v1/namespaces/" + ns + "/secrets/" + defaultSecret: defaultDoc,
	}
	var gotPaths []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotPaths = append(gotPaths, req.Method+" "+req.URL.Path)
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case http.MethodGet:
			if doc, ok := secrets[req.URL.Path]; ok {
				rec.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(rec).Encode(doc)
				return rec.Result(), nil
			}
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil
		case http.MethodPost:
			var body map[string]any
			raw, _ := io.ReadAll(req.Body)
			_ = json.Unmarshal(raw, &body)
			meta, _ := body["metadata"].(map[string]any)
			name, _ := meta["name"].(string)
			meta["uid"] = "created-uid-" + name
			meta["resourceVersion"] = "10"
			secrets[req.URL.Path+"/"+name] = body
			rec.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(rec).Encode(body)
			return rec.Result(), nil
		case http.MethodPatch:
			doc, ok := secrets[req.URL.Path]
			if !ok {
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			}
			var patch map[string]any
			raw, _ := io.ReadAll(req.Body)
			_ = json.Unmarshal(raw, &patch)
			exMeta, _ := doc["metadata"].(map[string]any)
			pMeta, _ := patch["metadata"].(map[string]any)
			if pAnn, _ := pMeta["annotations"].(map[string]any); pAnn != nil {
				exAnn, _ := exMeta["annotations"].(map[string]any)
				if exAnn == nil {
					exAnn = map[string]any{}
				}
				for k, v := range pAnn {
					if v == nil {
						delete(exAnn, k)
					} else {
						exAnn[k] = v
					}
				}
				exMeta["annotations"] = exAnn
			}
			exMeta["resourceVersion"] = "11"
			rec.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(rec).Encode(doc)
			return rec.Result(), nil
		default:
			rec.WriteHeader(http.StatusMethodNotAllowed)
			return rec.Result(), nil
		}
	})
	tr, err := kube.NewRoundTripperTransport((&url.URL{Scheme: "https", Host: "kubernetes.default.svc"}).String(), "tok", rt, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := kube.NewClient(ns, tr)

	var (
		regGW, regRev, regPub, regKID string
		regCalls                      int
		helmArgs                      []string
	)
	runner := NewSubprocessRunner(RunnerDeps{
		AuthEnsurer: &kube.AuthSecretEnsurer{Client: client},
		RegisterTurnPublicKey: func(_ context.Context, gwID, expectedGatewayRevision, pubPEM, kid string) error {
			regCalls++
			regGW, regRev, regPub, regKID = gwID, expectedGatewayRevision, pubPEM, kid
			return nil
		},
		RunHelm: func(_ context.Context, args []string, _ int) (SubprocessResult, error) {
			if len(args) > 0 && args[0] == "status" {
				return SubprocessResult{Code: 1, Stderr: "release: not found"}, nil
			}
			if len(args) > 0 && args[0] == "upgrade" {
				helmArgs = args
			}
			return SubprocessResult{Code: 0}, nil
		},
	})

	err = runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
		Namespace:                ns,
		GatewayID:                gatewayID,
		GatewayRootRevision:      "42",
		ImageRepository:          "ghcr.io/octogee-ai/gateway",
		ImageTag:                 "sha-abc",
		ChartPath:                "/charts/gw",
		GatewayClass:             "isolated",
		TurnCapabilitySecretName: "  " + customSecret + "  ",
	})
	if err != nil {
		t.Fatalf("UpsertInstance with custom TurnCapabilitySecretName failed: %v", err)
	}
	if regCalls != 1 || regGW != gatewayID || regRev != "42" || regPub != customPubPEM || regKID != customKID {
		t.Fatalf("registered wrong key: calls=%d gw=%q rev=%q kid=%q want=(%q, 42, %q)", regCalls, regGW, regRev, regKID, gatewayID, customKID)
	}
	if !strings.Contains(strings.Join(helmArgs, " "), "--set-string turnCapability.secretName="+customSecret) {
		t.Fatalf("helm upgrade did not receive trimmed custom secretName: %v", helmArgs)
	}
	for _, p := range gotPaths {
		if strings.Contains(p, defaultSecret) {
			t.Fatalf("must not touch default secret when custom override is set: %v", gotPaths)
		}
	}

	t.Run("warm service reconciliation preserves slot key", func(t *testing.T) {
		regCalls, gotPaths, helmArgs = 0, nil, nil
		err := runner.UpsertInstance(t.Context(), UpsertInstanceOpts{
			Namespace: ns, GatewayID: gatewayID, GatewayRootRevision: "43",
			ImageRepository: "ghcr.io/octogee-ai/gateway", ImageTag: "sha-abc", ChartPath: "/charts/gw",
			GatewayClass: "isolated", SizingTier: "s", WarmPoolManaged: true, ServiceAccountName: "octogee-slot-1234567890",
		})
		if err != nil {
			t.Fatal(err)
		}
		if regCalls != 0 || strings.Contains(strings.Join(gotPaths, " "), defaultSecret) {
			t.Errorf("warm upsert touched gateway turn keys: registrations=%d paths=%v", regCalls, gotPaths)
		}
		if !strings.Contains(strings.Join(helmArgs, " "), "warmPoolManaged=true") {
			t.Errorf("warm services were not reconciled: %v", helmArgs)
		}
	})

	// Empty override still resolves and registers the default per-gateway secret.
	regCalls, regRev, gotPaths, helmArgs = 0, "", nil, nil
	err = runner.UpsertInstance(context.Background(), UpsertInstanceOpts{
		Namespace:           ns,
		GatewayID:           gatewayID,
		GatewayRootRevision: "43",
		ImageRepository:     "ghcr.io/octogee-ai/gateway",
		ImageTag:            "sha-abc",
		ChartPath:           "/charts/gw",
		GatewayClass:        "isolated",
	})
	if err != nil {
		t.Fatalf("UpsertInstance with default TurnCapabilitySecretName failed: %v", err)
	}
	if regCalls != 1 || regRev != "43" || regPub != defaultPubPEM || regKID != defaultKID {
		t.Fatalf("registered wrong default key: calls=%d rev=%q kid=%q want=(43, %q)", regCalls, regRev, regKID, defaultKID)
	}
	if !strings.Contains(strings.Join(helmArgs, " "), "--set-string turnCapability.secretName="+defaultSecret) {
		t.Fatalf("helm upgrade did not receive default secretName: %v", helmArgs)
	}
}

func TestBuildChartArgsWarmPoolManaged(t *testing.T) {
	args, err := BuildTemplateArgs(UpsertInstanceOpts{
		Namespace:       "octogee-gateways",
		GatewayID:       "gw-warm-1",
		ImageRepository: "us-docker.pkg.dev/proj/repo/octogee-gateway",
		ImageTag:        "sha-v1",
		ChartPath:       "/charts/octogee-gateway",
		GatewayClass:    "isolated",
		SizingTier:      "s",
		WarmPoolManaged: true,
	}, "octogee-gw-gw-warm-1", "")
	if err != nil {
		t.Fatalf("BuildTemplateArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--set warmPoolManaged=true") {
		t.Fatalf("expected --set warmPoolManaged=true in args: %v", args)
	}

	nonWarmArgs, err := BuildTemplateArgs(UpsertInstanceOpts{
		Namespace:       "octogee-gateways",
		GatewayID:       "gw-std-1",
		ImageRepository: "us-docker.pkg.dev/proj/repo/octogee-gateway",
		ImageTag:        "sha-v1",
		ChartPath:       "/charts/octogee-gateway",
		GatewayClass:    "isolated",
		SizingTier:      "s",
	}, "octogee-gw-gw-std-1", "")
	if err != nil {
		t.Fatalf("BuildTemplateArgs(non-warm): %v", err)
	}
	if strings.Contains(strings.Join(nonWarmArgs, " "), "warmPoolManaged") {
		t.Fatalf("did not expect warmPoolManaged when false: %v", nonWarmArgs)
	}
}
