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
	mu                sync.Mutex
	pods              map[string]map[string]any
	serviceAccts      map[string]map[string]any
	secrets           map[string]map[string]any
	deletedPaths      []string
	failPodCreateN    int
	failSecretDeleteN int
	onPodDelete       func(name string, obj map[string]any, body []byte) *kube.HTTPResponse
	onPodCreateCtx    func()
	rvSeq             int
}

func newFakeWarmPoolTransport() *fakeWarmPoolTransport {
	return &fakeWarmPoolTransport{
		pods:         map[string]map[string]any{},
		serviceAccts: map[string]map[string]any{},
		secrets:      map[string]map[string]any{},
	}
}

func matchWarmSelector(obj map[string]any, sel string) bool {
	meta, _ := obj["metadata"].(map[string]any)
	labels, _ := meta["labels"].(map[string]any)
	for _, part := range strings.Split(sel, ",") {
		if k, v, ok := strings.Cut(strings.TrimSpace(part), "="); ok {
			if fmt.Sprint(labels[strings.TrimSpace(k)]) != strings.TrimSpace(v) {
				return false
			}
		}
	}
	return true
}

func (f *fakeWarmPoolTransport) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch req.Method {
	case http.MethodGet:
		sel := req.Query["labelSelector"]
		var src map[string]map[string]any
		switch {
		case strings.HasSuffix(req.Path, "/pods"):
			src = f.pods
		case strings.Contains(req.Path, "/pods/"):
			name := req.Path[strings.LastIndex(req.Path, "/")+1:]
			if pod, ok := f.pods[name]; ok {
				raw, _ := json.Marshal(pod)
				return &kube.HTTPResponse{Status: http.StatusOK, Body: raw}, nil
			}
			return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"reason":"NotFound"}`)}, nil
		case strings.HasSuffix(req.Path, "/serviceaccounts"):
			src = f.serviceAccts
		case strings.HasSuffix(req.Path, "/secrets"):
			src = f.secrets
		default:
			return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"reason":"NotFound"}`)}, nil
		}
		items := []map[string]any{}
		for _, obj := range src {
			if matchWarmSelector(obj, sel) {
				items = append(items, obj)
			}
		}
		raw, _ := json.Marshal(map[string]any{"items": items})
		return &kube.HTTPResponse{Status: http.StatusOK, Body: raw}, nil

	case http.MethodPost:
		var obj map[string]any
		_ = json.Unmarshal(req.Body, &obj)
		meta, _ := obj["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		switch {
		case strings.HasSuffix(req.Path, "/pods"):
			if f.onPodCreateCtx != nil {
				fn := f.onPodCreateCtx
				f.onPodCreateCtx = nil
				fn()
			}
			if f.failPodCreateN > 0 {
				f.failPodCreateN--
				// Simulate ambiguous pod create failure (leave pod persisted on -1? handled separately).
				return &kube.HTTPResponse{Status: http.StatusInternalServerError, Body: []byte(`{"message":"pod create boom"}`)}, nil
			}
			if _, exists := f.pods[name]; exists {
				return &kube.HTTPResponse{Status: http.StatusConflict, Body: []byte(`{"reason":"AlreadyExists"}`)}, nil
			}
			f.rvSeq++
			meta["uid"] = fmt.Sprintf("uid-%s", name)
			meta["resourceVersion"] = fmt.Sprintf("%d", f.rvSeq)
			obj["status"] = map[string]any{"phase": "Running"}
			f.pods[name] = obj
			raw, _ := json.Marshal(obj)
			return &kube.HTTPResponse{Status: http.StatusCreated, Body: raw}, nil
		case strings.HasSuffix(req.Path, "/serviceaccounts"):
			if _, exists := f.serviceAccts[name]; exists {
				return &kube.HTTPResponse{Status: http.StatusConflict, Body: []byte(`{"reason":"AlreadyExists"}`)}, nil
			}
			f.serviceAccts[name] = obj
			raw, _ := json.Marshal(obj)
			return &kube.HTTPResponse{Status: http.StatusCreated, Body: raw}, nil
		case strings.HasSuffix(req.Path, "/secrets"):
			if _, exists := f.secrets[name]; exists {
				return &kube.HTTPResponse{Status: http.StatusConflict, Body: []byte(`{"reason":"AlreadyExists"}`)}, nil
			}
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
			if f.onPodDelete != nil {
				if resp := f.onPodDelete(name, f.pods[name], req.Body); resp != nil {
					return resp, nil
				}
			}
			delete(f.pods, name)
		case strings.Contains(req.Path, "/serviceaccounts/"):
			delete(f.serviceAccts, name)
		case strings.Contains(req.Path, "/secrets/"):
			if f.failSecretDeleteN > 0 {
				f.failSecretDeleteN--
				return &kube.HTTPResponse{Status: http.StatusInternalServerError, Body: []byte(`{"message":"secret delete boom"}`)}, nil
			}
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
	client := kube.NewClient("example-gateways", tr)

	valuesPath := filepath.Join(t.TempDir(), "gateway-values.yaml")
	const testValuesYAML = `
allowOlderOpenclawMainBuilds: true
computeClass: octogee-gateway-example
env:
  platformMetaEnabled: "true"
  platformVertexEnabled: "true"
  gcloudProject: "example-project"
  firebaseProjectId: "example-project"
  githubOrg: "octogee"
  mmInternalUrl: "http://mattermost.example-project.svc.cluster.local:8065"
  mmSiteUrl: "https://mattermost.example.test"
  mmReplyToMode: "all"
  mmStreamingMode: "progress"
  apiPublicUrl: "https://api.example.test"
  giteaPublicBaseUrl: "https://git.example.test"
  openclawLogLevel: "info"
  logLevel: "info"
  logKeepLongIdentifiers: true
  allowedWsOrigins: "https://app.example.test,https://app-example.web.app"
gatewayEdge:
  publicAppOrigins:
    - https://example-project.web.app
    - https://app.example.test
  env:
    FIREBASE_PROJECT_ID: "example-project"
    GCLOUD_PROJECT: "example-project"
    GCP_PROJECT_ID: "example-project"
    APP_URL: "https://app.example.test"
    API_PUBLIC_URL: "https://api.example.test"
    SITE_URL: "https://example-project.web.app"
    GATEWAY_SERVICE_ACCOUNT: "octogee-gateway@example.iam.gserviceaccount.com"
    GATEWAY_AGENT_PROFILE_ENABLED: "true"
    OCTOGEE_KMS_KEY_NAME: "projects/example-project/locations/us-central1/keyRings/octogee-creds/cryptoKeys/integrations-at-rest"
`
	if err := os.WriteFile(valuesPath, []byte(testValuesYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	ctrl := NewWarmPoolController(WarmPoolConfig{
		Client:                client,
		Namespace:             "example-gateways",
		ControlPlaneNamespace: "example-project",
		TargetReplicas:        1,
		Env: map[string]string{
			"GATEWAY_VALUES_FILE":     valuesPath,
			"DEPLOYMENT_TARGET_ID":    "example-central",
			"GCP_PROJECT_ID":          "example-project",
			"GATEWAY_SERVICE_ACCOUNT": "octogee-gateway@example.iam.gserviceaccount.com",
		},
		ResolveCurrentImages: func(context.Context) (string, string, error) {
			return "us-central1-docker.pkg.dev/example/octogee-gateway-runtime/octogee-gateway:2026.12.27-main.1@sha256:aaaa",
				"us-central1-docker.pkg.dev/example/octogee-gateway-runtime/gateway-edge:abc@sha256:bbbb",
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
	if ns["cloud.google.com/compute-class"] != "octogee-gateway-example" || ns["kubernetes.io/arch"] != "amd64" {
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
		"PUBLIC_APP_ORIGINS":        "https://example-project.web.app,https://app.example.test",
		"GCLOUD_PROJECT":            "example-project",
		"CLOUDSDK_CORE_PROJECT":     "example-project",
		"GCP_PROJECT_ID":            "example-project",
		"FIREBASE_PROJECT_ID":       "example-project",
		"GITHUB_ORG":                "octogee",
		"PLATFORM_VERTEX_BASE_URL":  "http://llm-broker.example-project.svc.cluster.local:3010",
		"PLATFORM_META_BASE_URL":    "http://llm-broker.example-project.svc.cluster.local:3010/v1",
		"MM_SITE_URL":               "https://mattermost.example.test",
		"MM_REPLY_TO_MODE":          "all",
		"MM_STREAMING_MODE":         "progress",
		"API_PUBLIC_URL":            "https://api.example.test",
		"APP_URL":                   "https://app.example.test",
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
		"PUBLIC_APP_ORIGINS":            "https://example-project.web.app,https://app.example.test",
		"FIREBASE_PROJECT_ID":           "example-project",
		"GCLOUD_PROJECT":                "example-project",
		"GCP_PROJECT_ID":                "example-project",
		"APP_URL":                       "https://app.example.test",
		"API_PUBLIC_URL":                "https://api.example.test",
		"SITE_URL":                      "https://example-project.web.app",
		"GITEA_PUBLIC_BASE_URL":         "https://git.example.test",
		"OCTOGEE_ALLOWED_WS_ORIGINS":    "https://app.example.test,https://app-example.web.app",
		"GATEWAY_SERVICE_ACCOUNT":       "octogee-gateway@example.iam.gserviceaccount.com",
		"GATEWAY_AGENT_PROFILE_ENABLED": "true",
		"DEPLOYMENT_TARGET_ID":          "example-central",
		"PLATFORM_VERTEX_BASE_URL":      "http://llm-broker.example-project.svc.cluster.local:3010",
		"PLATFORM_META_BASE_URL":        "http://llm-broker.example-project.svc.cluster.local:3010/v1",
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

func TestWarmPoolControllerPreservesConcurrentlyClaimedSlotOnDeleteConflict(t *testing.T) {
	tr := newFakeWarmPoolTransport()
	client := kube.NewClient("octogee-gateways", tr)
	gwImg := "repo/gw:v1"
	ctrl := NewWarmPoolController(WarmPoolConfig{
		Client:                client,
		Namespace:             "octogee-gateways",
		ControlPlaneNamespace: "octogee",
		TargetReplicas:        1,
		ResolveCurrentImages: func(context.Context) (string, string, error) {
			return gwImg, "repo/edge:v1", nil
		},
		SlotIDGen: func() (string, error) { return "race1", nil },
	})
	if _, err := ctrl.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("fill: %v", err)
	}
	tr.onPodDelete = func(name string, obj map[string]any, body []byte) *kube.HTTPResponse {
		if name == "octogee-warm-race1" {
			// Verify UID and resourceVersion preconditions were supplied.
			var opts map[string]any
			_ = json.Unmarshal(body, &opts)
			pc, _ := opts["preconditions"].(map[string]any)
			if pc["uid"] == "" || pc["resourceVersion"] == "" {
				t.Errorf("expected uid and resourceVersion preconditions on pod delete, got %+v", opts)
			}
			// Simulate concurrent Restore claiming the pod -> 409 Conflict.
			return &kube.HTTPResponse{Status: http.StatusConflict, Body: []byte(`{"reason":"Conflict"}`)}
		}
		return nil
	}
	gwImg = "repo/gw:v2"
	if _, err := ctrl.ReconcileOnce(context.Background()); err == nil {
		t.Fatal("expected conflict error when standby pod delete loses race")
	}
	if tr.pods["octogee-warm-race1"] == nil || tr.serviceAccts["octogee-slot-race1"] == nil || tr.secrets["gateway-turn-capability-slot-race1"] == nil {
		t.Fatal("409 Conflict on standby pod delete must preserve pod, KSA, and turn-cap secret")
	}
}

func TestWarmPoolControllerSlotIDCollisionRetriesWithoutDeletingExistingSlot(t *testing.T) {
	tr := newFakeWarmPoolTransport()
	client := kube.NewClient("octogee-gateways", tr)
	// Pre-populate an occupied slot "dup1".
	tr.serviceAccts["octogee-slot-dup1"] = map[string]any{
		"metadata": map[string]any{"name": "octogee-slot-dup1", "labels": map[string]any{warmPoolTierLabelKey: "s", warmPoolSlotLabelKey: "dup1"}},
	}
	tr.secrets["gateway-turn-capability-slot-dup1"] = map[string]any{
		"metadata": map[string]any{"name": "gateway-turn-capability-slot-dup1", "labels": map[string]any{warmPoolTierLabelKey: "s", warmPoolSlotLabelKey: "dup1"}},
	}
	tr.pods["octogee-warm-dup1"] = map[string]any{
		"metadata": map[string]any{"name": "octogee-warm-dup1", "labels": map[string]any{warmPoolTierLabelKey: "s", warmPoolStateLabelKey: "claimed", warmPoolSlotLabelKey: "dup1"}},
	}
	ids := []string{"dup1", "fresh2"}
	i := 0
	ctrl := NewWarmPoolController(WarmPoolConfig{
		Client:                client,
		Namespace:             "octogee-gateways",
		ControlPlaneNamespace: "octogee",
		TargetReplicas:        1,
		ResolveCurrentImages: func(context.Context) (string, string, error) {
			return "repo/gw:v1", "repo/edge:v1", nil
		},
		SlotIDGen: func() (string, error) {
			id := ids[i]
			i++
			return id, nil
		},
	})
	res, err := ctrl.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if res.Created != 1 || tr.pods["octogee-warm-fresh2"] == nil {
		t.Fatalf("expected retry to create fresh2, got %+v", res)
	}
	if tr.serviceAccts["octogee-slot-dup1"] == nil || tr.secrets["gateway-turn-capability-slot-dup1"] == nil {
		t.Fatal("existing occupied slot dup1 resources must never be deleted on collision")
	}
}

func TestWarmPoolControllerCleanupRunsWithCanceledContext(t *testing.T) {
	tr := newFakeWarmPoolTransport()
	client := kube.NewClient("octogee-gateways", tr)
	ctx, cancel := context.WithCancel(context.Background())
	tr.failPodCreateN = 1
	tr.onPodCreateCtx = cancel

	ctrl := NewWarmPoolController(WarmPoolConfig{
		Client:                client,
		Namespace:             "octogee-gateways",
		ControlPlaneNamespace: "octogee",
		TargetReplicas:        1,
		ResolveCurrentImages: func(context.Context) (string, string, error) {
			return "repo/gw:v1", "repo/edge:v1", nil
		},
		SlotIDGen: func() (string, error) { return "cancel1", nil },
	})
	if err := ctrl.createStandbySlot(ctx, "repo/gw:v1", "repo/edge:v1"); err == nil {
		t.Fatal("expected pod create failure")
	}
	if len(tr.serviceAccts) != 0 || len(tr.secrets) != 0 {
		t.Fatalf("cleanup must run with WithoutCancel after pod create failure, remaining sa=%d sec=%d", len(tr.serviceAccts), len(tr.secrets))
	}
}

func TestWarmPoolControllerSweepsOrphanedSlotResourcesOnNextTick(t *testing.T) {
	tr := newFakeWarmPoolTransport()
	client := kube.NewClient("octogee-gateways", tr)
	gwImg := "repo/gw:v1"
	ctrl := NewWarmPoolController(WarmPoolConfig{
		Client:                client,
		Namespace:             "octogee-gateways",
		ControlPlaneNamespace: "octogee",
		TargetReplicas:        1,
		ResolveCurrentImages: func(context.Context) (string, string, error) {
			return gwImg, "repo/edge:v1", nil
		},
		SlotIDGen: func() (string, error) {
			if len(tr.pods) == 0 && len(tr.secrets) == 0 {
				return "s1", nil
			}
			return "s2", nil
		},
	})
	if _, err := ctrl.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("fill: %v", err)
	}
	tr.failSecretDeleteN = 1
	gwImg = "repo/gw:v2"
	if _, err := ctrl.ReconcileOnce(context.Background()); err == nil {
		t.Fatal("expected transient secret delete error on pass 1")
	}
	if tr.secrets["gateway-turn-capability-slot-s1"] == nil {
		t.Fatal("expected orphaned s1 secret still present after failed delete on pass 1")
	}
	if _, err := ctrl.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("pass 2 reconcile failed: %v", err)
	}
	if tr.secrets["gateway-turn-capability-slot-s1"] != nil {
		t.Fatal("expected orphaned s1 secret swept automatically on pass 2")
	}
}

func TestWarmPoolControllerRecyclesStandbyPodWithTerminatedContainer(t *testing.T) {
	tr := newFakeWarmPoolTransport()
	client := kube.NewClient("octogee-gateways", tr)
	seq := 0
	ctrl := NewWarmPoolController(WarmPoolConfig{
		Client:                client,
		Namespace:             "octogee-gateways",
		ControlPlaneNamespace: "octogee",
		TargetReplicas:        1,
		ResolveCurrentImages: func(context.Context) (string, string, error) {
			return "repo/gw:v1", "repo/edge:v1", nil
		},
		SlotIDGen: func() (string, error) {
			seq++
			return fmt.Sprintf("term%d", seq), nil
		},
	})
	if _, err := ctrl.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("fill: %v", err)
	}
	tr.pods["octogee-warm-term1"]["status"] = map[string]any{
		"phase": "Running",
		"containerStatuses": []any{
			map[string]any{"name": "gateway-edge", "state": map[string]any{"running": map[string]any{}}},
			map[string]any{"name": "gateway", "state": map[string]any{"terminated": map[string]any{"exitCode": float64(137)}}},
		},
	}
	res, err := ctrl.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if res.CleanedFailed != 1 || res.Created != 1 || tr.pods["octogee-warm-term1"] != nil || tr.pods["octogee-warm-term2"] == nil {
		t.Fatalf("expected terminated gateway container pod recycled, got %+v", res)
	}
}

func TestWarmPoolControllerDrainsStandbyOnSpecHashChange(t *testing.T) {
	tr := newFakeWarmPoolTransport()
	client := kube.NewClient("octogee-gateways", tr)
	env := map[string]string{"LLM_BROKER_URL": "http://broker-v1:3010"}
	seq := 0
	ctrl := NewWarmPoolController(WarmPoolConfig{
		Client:                client,
		Namespace:             "octogee-gateways",
		ControlPlaneNamespace: "octogee",
		TargetReplicas:        1,
		Env:                   env,
		ResolveCurrentImages: func(context.Context) (string, string, error) {
			return "repo/gw:v1", "repo/edge:v1", nil
		},
		SlotIDGen: func() (string, error) {
			seq++
			return fmt.Sprintf("cfg%d", seq), nil
		},
	})
	if _, err := ctrl.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("fill: %v", err)
	}
	// Change config env while keeping images identical.
	env["LLM_BROKER_URL"] = "http://broker-v2:3010"
	res, err := ctrl.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("reconcile after config change: %v", err)
	}
	if res.DrainedOutdated != 1 || res.Created != 1 || tr.pods["octogee-warm-cfg1"] != nil || tr.pods["octogee-warm-cfg2"] == nil {
		t.Fatalf("expected standby drained on spec-hash change, got %+v", res)
	}
}

func TestWarmPoolControllerAmbiguousPodCreateCleansUpPersistedPod(t *testing.T) {
	tr := newFakeWarmPoolTransport()
	// Simulate an ambiguous timeout: the pod WAS persisted server-side before returning 500.
	tr.onPodCreateCtx = func() {
		tr.pods["octogee-warm-ambig1"] = map[string]any{
			"metadata": map[string]any{
				"name":            "octogee-warm-ambig1",
				"uid":             "uid-ambig1",
				"resourceVersion": "7",
				"labels":          map[string]any{warmPoolTierLabelKey: "s", warmPoolSlotLabelKey: "ambig1", "octogee.ai/pool-state": "standby"},
			},
		}
	}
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
		SlotIDGen: func() (string, error) { return "ambig1", nil },
	})
	if err := ctrl.createStandbySlot(context.Background(), "repo/gw:v1", "repo/edge:v1"); err == nil {
		t.Fatal("expected error from ambiguous pod create failure")
	}
	if len(tr.pods) != 0 || len(tr.serviceAccts) != 0 || len(tr.secrets) != 0 {
		t.Fatalf("expected persisted pod + SA + Secret deleted after ambiguous create failure, got pods=%d sa=%d sec=%d", len(tr.pods), len(tr.serviceAccts), len(tr.secrets))
	}
}
