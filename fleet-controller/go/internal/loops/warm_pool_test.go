package loops

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type fakeWarmPoolTransport struct {
	mu             sync.Mutex
	pods           map[string]map[string]any
	serviceAccts   map[string]map[string]any
	secrets        map[string]map[string]any
	deletedPaths   []string
	failPodCreateN int
}

func newFakeWarmPoolTransport() *fakeWarmPoolTransport {
	return &fakeWarmPoolTransport{
		pods:         map[string]map[string]any{},
		serviceAccts: map[string]map[string]any{},
		secrets:      map[string]map[string]any{},
	}
}

func (f *fakeWarmPoolTransport) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch req.Method {
	case http.MethodGet:
		if strings.HasSuffix(req.Path, "/pods") {
			sel := req.Query["labelSelector"]
			want := map[string]string{}
			for _, part := range strings.Split(sel, ",") {
				if k, v, ok := strings.Cut(strings.TrimSpace(part), "="); ok {
					want[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}
			items := []map[string]any{}
			for _, pod := range f.pods {
				meta, _ := pod["metadata"].(map[string]any)
				labels, _ := meta["labels"].(map[string]any)
				match := true
				for k, v := range want {
					if fmt.Sprint(labels[k]) != v {
						match = false
						break
					}
				}
				if match {
					items = append(items, pod)
				}
			}
			raw, _ := json.Marshal(map[string]any{"items": items})
			return &kube.HTTPResponse{Status: http.StatusOK, Body: raw}, nil
		}
		return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"reason":"NotFound"}`)}, nil

	case http.MethodPost:
		var obj map[string]any
		_ = json.Unmarshal(req.Body, &obj)
		meta, _ := obj["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		switch {
		case strings.HasSuffix(req.Path, "/pods"):
			if f.failPodCreateN > 0 {
				f.failPodCreateN--
				return &kube.HTTPResponse{Status: http.StatusInternalServerError, Body: []byte(`{"message":"pod create boom"}`)}, nil
			}
			if _, exists := f.pods[name]; exists {
				return &kube.HTTPResponse{Status: http.StatusConflict, Body: []byte(`{"reason":"AlreadyExists"}`)}, nil
			}
			obj["status"] = map[string]any{"phase": "Running"}
			f.pods[name] = obj
			raw, _ := json.Marshal(obj)
			return &kube.HTTPResponse{Status: http.StatusCreated, Body: raw}, nil
		case strings.HasSuffix(req.Path, "/serviceaccounts"):
			f.serviceAccts[name] = obj
			raw, _ := json.Marshal(obj)
			return &kube.HTTPResponse{Status: http.StatusCreated, Body: raw}, nil
		case strings.HasSuffix(req.Path, "/secrets"):
			f.secrets[name] = obj
			raw, _ := json.Marshal(obj)
			return &kube.HTTPResponse{Status: http.StatusCreated, Body: raw}, nil
		}

	case http.MethodPatch:
		var obj map[string]any
		_ = json.Unmarshal(req.Body, &obj)
		name := req.Path[strings.LastIndex(req.Path, "/")+1:]
		if strings.Contains(req.Path, "/serviceaccounts/") {
			f.serviceAccts[name] = obj
			raw, _ := json.Marshal(obj)
			return &kube.HTTPResponse{Status: http.StatusOK, Body: raw}, nil
		}

	case http.MethodDelete:
		f.deletedPaths = append(f.deletedPaths, req.Path)
		name := req.Path[strings.LastIndex(req.Path, "/")+1:]
		switch {
		case strings.Contains(req.Path, "/pods/"):
			delete(f.pods, name)
		case strings.Contains(req.Path, "/serviceaccounts/"):
			delete(f.serviceAccts, name)
		case strings.Contains(req.Path, "/secrets/"):
			delete(f.secrets, name)
		}
		return &kube.HTTPResponse{Status: http.StatusOK, Body: []byte(`{}`)}, nil
	}
	return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"reason":"NotFound"}`)}, nil
}

func TestWarmPoolControllerFillAndSecurityContract(t *testing.T) {
	tr := newFakeWarmPoolTransport()
	client := kube.NewClient("octogee-gateways", tr)

	seq := 0
	ctrl := NewWarmPoolController(WarmPoolConfig{
		Client:                client,
		Namespace:             "octogee-gateways",
		ControlPlaneNamespace: "octogee",
		TargetReplicas:        3,
		PublicAppOrigins:      "https://app.example.com",
		ResolveCurrentImages: func(context.Context) (string, string, error) {
			return "us-docker.pkg.dev/proj/repo/octogee-gateway:sha-v1", "us-docker.pkg.dev/proj/repo/gateway-edge:sha-v1", nil
		},
		SlotIDGen: func() (string, error) {
			seq++
			return fmt.Sprintf("s%04d", seq), nil
		},
	})

	res, err := ctrl.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if res.Created != 3 || res.CurrentStandby != 3 || res.DrainedOutdated != 0 {
		t.Fatalf("unexpected first tick result: %+v", res)
	}
	if len(tr.pods) != 3 || len(tr.serviceAccts) != 3 || len(tr.secrets) != 3 {
		t.Fatalf("expected 3 pods/SAs/secrets, got pods=%d sa=%d secrets=%d", len(tr.pods), len(tr.serviceAccts), len(tr.secrets))
	}

	// Verify pod security contract on one generated pod.
	pod := tr.pods["octogee-warm-s0001"]
	if pod == nil {
		t.Fatal("missing octogee-warm-s0001")
	}
	spec, _ := pod["spec"].(map[string]any)
	if spec["runtimeClassName"] != "gvisor" || spec["serviceAccountName"] != "octogee-slot-s0001" || spec["restartPolicy"] != "Never" {
		t.Fatalf("unexpected pod spec fields: runtime=%v sa=%v restart=%v", spec["runtimeClassName"], spec["serviceAccountName"], spec["restartPolicy"])
	}
	ns, _ := spec["nodeSelector"].(map[string]any)
	if ns["cloud.google.com/gke-spot"] != "true" || ns["kubernetes.io/arch"] != "amd64" {
		t.Fatalf("unexpected nodeSelector: %+v", ns)
	}

	// Verify edge-only TURN_CAPABILITY_SIGNING_KEY and OCTOGEE_WARM_STANDBY=true on both containers.
	containers, _ := spec["containers"].([]any)
	if len(containers) != 2 {
		t.Fatalf("expected 2 containers, got %d", len(containers))
	}
	var sawGWStandby, sawEdgeStandby, sawEdgeTurnKey bool
	for _, rawC := range containers {
		c, _ := rawC.(map[string]any)
		name, _ := c["name"].(string)
		envs, _ := c["env"].([]any)
		for _, rawE := range envs {
			e, _ := rawE.(map[string]any)
			switch name {
			case "gateway":
				if e["name"] == "TURN_CAPABILITY_SIGNING_KEY" {
					t.Fatal("SECURITY VIOLATION: gateway container must never mount TURN_CAPABILITY_SIGNING_KEY")
				}
				if e["name"] == "OCTOGEE_WARM_STANDBY" && e["value"] == "true" {
					sawGWStandby = true
				}
			case "gateway-edge":
				if e["name"] == "OCTOGEE_WARM_STANDBY" && e["value"] == "true" {
					sawEdgeStandby = true
				}
				if e["name"] == "TURN_CAPABILITY_SIGNING_KEY" {
					vf, _ := e["valueFrom"].(map[string]any)
					ref, _ := vf["secretKeyRef"].(map[string]any)
					if ref["name"] == "gateway-turn-capability-slot-s0001" && ref["key"] == "private-key" {
						sawEdgeTurnKey = true
					}
				}
			}
		}
	}
	if !sawGWStandby || !sawEdgeStandby || !sawEdgeTurnKey {
		t.Fatalf("missing required env vars: gwStandby=%v edgeStandby=%v edgeTurnKey=%v", sawGWStandby, sawEdgeStandby, sawEdgeTurnKey)
	}

	// Verify turn capability secret carries valid Ed25519 keypair + public-key PEM annotation & data.
	sec := tr.secrets["gateway-turn-capability-slot-s0001"]
	data, _ := sec["data"].(map[string]any)
	meta, _ := sec["metadata"].(map[string]any)
	anns, _ := meta["annotations"].(map[string]any)
	rawPriv, err := base64.StdEncoding.DecodeString(fmt.Sprint(data["private-key"]))
	if err != nil {
		t.Fatalf("decode private-key: %v", err)
	}
	priv, err := turncap.ParsePrivateKeyPEM(string(rawPriv))
	if err != nil {
		t.Fatalf("ParsePrivateKeyPEM: %v", err)
	}
	rawPub, _ := base64.StdEncoding.DecodeString(fmt.Sprint(data["public-key"]))
	if string(rawPub) == "" || fmt.Sprint(anns["octogee.ai/public-key"]) != string(rawPub) {
		t.Fatalf("public-key data/annotation mismatch: data=%q ann=%q", string(rawPub), anns["octogee.ai/public-key"])
	}
	rawKID, _ := base64.StdEncoding.DecodeString(fmt.Sprint(data["kid"]))
	pub := priv.Public().(ed25519.PublicKey)
	if string(rawKID) != turncap.KeyIDFromPublicKey(pub) {
		t.Fatalf("kid mismatch: got %q want %q", string(rawKID), turncap.KeyIDFromPublicKey(pub))
	}

	// Second steady-state tick creates nothing.
	res2, err := ctrl.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("ReconcileOnce(2): %v", err)
	}
	if res2.Created != 0 || res2.CurrentStandby != 3 {
		t.Fatalf("expected steady state, got %+v", res2)
	}
}

func TestWarmPoolControllerDrainsOutdatedStandbyPreservesClaimed(t *testing.T) {
	tr := newFakeWarmPoolTransport()
	client := kube.NewClient("octogee-gateways", tr)

	// Add a claimed pod from v1 — WarmPoolController must NEVER touch it!
	tr.pods["octogee-warm-claimed1"] = map[string]any{
		"metadata": map[string]any{
			"name": "octogee-warm-claimed1",
			"labels": map[string]any{
				"app":                   "octogee-gateway",
				"gateway-id":            "gw-alice",
				"octogee.ai/warm-pool":  "s",
				"octogee.ai/pool-state": "claimed",
				"octogee.ai/warm-slot":  "claimed1",
			},
		},
		"spec": map[string]any{
			"containers": []any{
				map[string]any{"name": "gateway", "image": "repo/gw:v1"},
				map[string]any{"name": "gateway-edge", "image": "repo/edge:v1"},
			},
		},
		"status": map[string]any{"phase": "Running"},
	}

	gwImg, edgeImg := "repo/gw:v1", "repo/edge:v1"
	seq := 0
	ctrl := NewWarmPoolController(WarmPoolConfig{
		Client:                client,
		Namespace:             "octogee-gateways",
		ControlPlaneNamespace: "octogee",
		TargetReplicas:        2,
		ResolveCurrentImages: func(context.Context) (string, string, error) {
			return gwImg, edgeImg, nil
		},
		SlotIDGen: func() (string, error) {
			seq++
			return fmt.Sprintf("slot%d", seq), nil
		},
	})

	if _, err := ctrl.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("v1 fill: %v", err)
	}
	if len(tr.pods) != 3 { // 1 claimed + 2 standby
		t.Fatalf("expected 3 pods, got %d", len(tr.pods))
	}

	// Roll fleet images to v2!
	gwImg, edgeImg = "repo/gw:v2", "repo/edge:v2"
	res, err := ctrl.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("v2 rollout reconcile: %v", err)
	}
	if res.DrainedOutdated != 2 || res.Created != 2 || res.CurrentStandby != 2 {
		t.Fatalf("expected 2 drained + 2 created on rollout, got %+v", res)
	}
	if tr.pods["octogee-warm-claimed1"] == nil {
		t.Fatal("claimed pod was unexpectedly deleted during rollout drain")
	}
	if tr.pods["octogee-warm-slot1"] != nil || tr.pods["octogee-warm-slot2"] != nil {
		t.Fatal("outdated v1 standby pods were not deleted")
	}
	if tr.serviceAccts["octogee-slot-slot1"] != nil || tr.secrets["gateway-turn-capability-slot-slot1"] != nil {
		t.Fatal("outdated v1 slot KSA / turn-cap secret were not cleaned up")
	}
	if tr.pods["octogee-warm-slot3"] == nil || tr.pods["octogee-warm-slot4"] == nil {
		t.Fatal("expected fresh v2 standby pods slot3 and slot4")
	}
}

func TestWarmPoolControllerCleansUpSlotOnPodCreateFailure(t *testing.T) {
	tr := newFakeWarmPoolTransport()
	tr.failPodCreateN = 1
	client := kube.NewClient("octogee-gateways", tr)

	ctrl := NewWarmPoolController(WarmPoolConfig{
		Client:                client,
		Namespace:             "octogee-gateways",
		ControlPlaneNamespace: "octogee",
		TargetReplicas:        1,
		ResolveCurrentImages: func(context.Context) (string, string, error) {
			return "repo/gw:v1", "repo/edge:v1", nil
		},
		SlotIDGen: func() (string, error) { return "fail1", nil },
	})

	if _, err := ctrl.ReconcileOnce(context.Background()); err == nil {
		t.Fatal("expected error when pod create fails")
	}
	if len(tr.serviceAccts) != 0 || len(tr.secrets) != 0 {
		t.Fatalf("expected failed slot KSA and secret cleaned up, got sa=%d sec=%d", len(tr.serviceAccts), len(tr.secrets))
	}
}

func TestParseWarmPoolReplicas(t *testing.T) {
	if got := ParseWarmPoolReplicas(map[string]string{}); got != DefaultWarmPoolSReplicas {
		t.Fatalf("default replicas = %d, want %d", got, DefaultWarmPoolSReplicas)
	}
	if got := ParseWarmPoolReplicas(map[string]string{"WARM_POOL_S_REPLICAS": "0"}); got != 0 {
		t.Fatalf("explicit 0 replicas = %d, want 0", got)
	}
	if got := ParseWarmPoolReplicas(map[string]string{"WARM_POOL_S_REPLICAS": "7"}); got != 7 {
		t.Fatalf("explicit 7 replicas = %d, want 7", got)
	}
}

func TestWarmPoolControllerGatewayValuesComputeClassAndEnvParity(t *testing.T) {
	tr := newFakeWarmPoolTransport()
	client := kube.NewClient("octogee-test-gateways", tr)

	valuesPath := filepath.Join(t.TempDir(), "gateway-values.yaml")
	const testValuesYAML = `
allowOlderOpenclawMainBuilds: true
computeClass: octogee-gateway-test
env:
  platformMetaEnabled: "true"
  platformVertexEnabled: "true"
  gcloudProject: "octogee-test"
  firebaseProjectId: "octogee-test"
  githubOrg: "octogee"
  mmInternalUrl: "http://mattermost.octogee-test.svc.cluster.local:8065"
  mmSiteUrl: "https://mattermost-test.octogee.com"
  mmReplyToMode: "all"
  mmStreamingMode: "progress"
  apiPublicUrl: "https://api-test.octogee.com"
  giteaPublicBaseUrl: "https://git-test.octogee.com"
  openclawLogLevel: "info"
  logLevel: "info"
  logKeepLongIdentifiers: true
  allowedWsOrigins: "https://app-test.octogee.com,https://app-octogee-test.web.app"
gatewayEdge:
  publicAppOrigins:
    - https://octogee-test.web.app
    - https://app-test.octogee.com
  env:
    FIREBASE_PROJECT_ID: "octogee-test"
    GCLOUD_PROJECT: "octogee-test"
    GCP_PROJECT_ID: "octogee-test"
    APP_URL: "https://app-test.octogee.com"
    API_PUBLIC_URL: "https://api-test.octogee.com"
    SITE_URL: "https://octogee-test.web.app"
    GATEWAY_SERVICE_ACCOUNT: "octogee-gateway@octogee-test.iam.gserviceaccount.com"
    GATEWAY_AGENT_PROFILE_ENABLED: "true"
    OCTOGEE_KMS_KEY_NAME: "projects/octogee-test/locations/us-central1/keyRings/octogee-creds/cryptoKeys/integrations-at-rest"
`
	if err := os.WriteFile(valuesPath, []byte(testValuesYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	ctrl := NewWarmPoolController(WarmPoolConfig{
		Client:                client,
		Namespace:             "octogee-test-gateways",
		ControlPlaneNamespace: "octogee-test",
		TargetReplicas:        1,
		Env: map[string]string{
			"GATEWAY_VALUES_FILE":     valuesPath,
			"DEPLOYMENT_TARGET_ID":    "test-central",
			"GCP_PROJECT_ID":          "octogee-test",
			"GATEWAY_SERVICE_ACCOUNT": "octogee-gateway@octogee-test.iam.gserviceaccount.com",
		},
		ResolveCurrentImages: func(context.Context) (string, string, error) {
			return "us-central1-docker.pkg.dev/octogee/octogee-gateway-runtime/octogee-gateway:2026.12.27-main.1@sha256:aaaa",
				"us-central1-docker.pkg.dev/octogee/octogee-gateway-runtime/gateway-edge:abc@sha256:bbbb",
				nil
		},
		SlotIDGen: func() (string, error) { return "test01", nil },
	})

	if _, err := ctrl.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	pod := tr.pods["octogee-warm-test01"]
	if pod == nil {
		t.Fatal("missing octogee-warm-test01")
	}
	spec, _ := pod["spec"].(map[string]any)
	ns, _ := spec["nodeSelector"].(map[string]any)
	if ns["cloud.google.com/compute-class"] != "octogee-gateway-test" || ns["kubernetes.io/arch"] != "amd64" {
		t.Fatalf("expected Autopilot computeClass nodeSelector, got %+v", ns)
	}
	if _, hasRawSpot := ns["cloud.google.com/gke-spot"]; hasRawSpot {
		t.Fatalf("computeClass nodeSelector must omit raw cloud.google.com/gke-spot, got %+v", ns)
	}

	envMapFor := func(containerName string) map[string]string {
		out := map[string]string{}
		containers, _ := spec["containers"].([]any)
		for _, rawC := range containers {
			c, _ := rawC.(map[string]any)
			if c["name"] != containerName {
				continue
			}
			envs, _ := c["env"].([]any)
			for _, rawE := range envs {
				e, _ := rawE.(map[string]any)
				if name, ok := e["name"].(string); ok {
					if val, ok := e["value"].(string); ok {
						out[name] = val
					}
				}
			}
		}
		return out
	}

	gwEnv := envMapFor("gateway")
	wantGW := map[string]string{
		"PUBLIC_APP_ORIGINS":        "https://octogee-test.web.app,https://app-test.octogee.com",
		"GCLOUD_PROJECT":            "octogee-test",
		"CLOUDSDK_CORE_PROJECT":     "octogee-test",
		"GCP_PROJECT_ID":            "octogee-test",
		"FIREBASE_PROJECT_ID":       "octogee-test",
		"GITHUB_ORG":                "octogee",
		"PLATFORM_VERTEX_BASE_URL":  "http://llm-broker.octogee-test.svc.cluster.local:3010",
		"PLATFORM_META_BASE_URL":    "http://llm-broker.octogee-test.svc.cluster.local:3010/v1",
		"MM_SITE_URL":               "https://mattermost-test.octogee.com",
		"MM_REPLY_TO_MODE":          "all",
		"MM_STREAMING_MODE":         "progress",
		"API_PUBLIC_URL":            "https://api-test.octogee.com",
		"APP_URL":                   "https://app-test.octogee.com",
		"LOG_KEEP_LONG_IDENTIFIERS": "true",
		"GATEWAY_IMAGE_TAG":         "2026.12.27-main.1@sha256:aaaa",
		"OPENCLAW_ALLOW_OLDER_BINARY_DESTRUCTIVE_ACTIONS": "1",
	}
	for k, want := range wantGW {
		if got := gwEnv[k]; got != want {
			t.Errorf("gateway env %s = %q, want %q", k, got, want)
		}
	}

	edgeEnv := envMapFor("gateway-edge")
	wantEdge := map[string]string{
		"PUBLIC_APP_ORIGINS":            "https://octogee-test.web.app,https://app-test.octogee.com",
		"FIREBASE_PROJECT_ID":           "octogee-test",
		"GCLOUD_PROJECT":                "octogee-test",
		"GCP_PROJECT_ID":                "octogee-test",
		"APP_URL":                       "https://app-test.octogee.com",
		"API_PUBLIC_URL":                "https://api-test.octogee.com",
		"SITE_URL":                      "https://octogee-test.web.app",
		"GITEA_PUBLIC_BASE_URL":         "https://git-test.octogee.com",
		"OCTOGEE_ALLOWED_WS_ORIGINS":    "https://app-test.octogee.com,https://app-octogee-test.web.app",
		"GATEWAY_SERVICE_ACCOUNT":       "octogee-gateway@octogee-test.iam.gserviceaccount.com",
		"GATEWAY_AGENT_PROFILE_ENABLED": "true",
		"DEPLOYMENT_TARGET_ID":          "test-central",
		"PLATFORM_VERTEX_BASE_URL":      "http://llm-broker.octogee-test.svc.cluster.local:3010",
		"PLATFORM_META_BASE_URL":        "http://llm-broker.octogee-test.svc.cluster.local:3010/v1",
	}
	for k, want := range wantEdge {
		if got := edgeEnv[k]; got != want {
			t.Errorf("gateway-edge env %s = %q, want %q", k, got, want)
		}
	}
	if _, leakedKMS := edgeEnv["OCTOGEE_KMS_KEY_NAME"]; leakedKMS {
		t.Fatal("gateway-edge must omit OCTOGEE_KMS_KEY_NAME matching deployment.yaml")
	}
}
