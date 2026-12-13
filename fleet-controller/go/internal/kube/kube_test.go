package kube

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func makeJSONResponse(status int, payload any) *http.Response {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	rec.WriteHeader(status)
	if payload != nil {
		_ = json.NewEncoder(rec).Encode(payload)
	}
	return rec.Result()
}

func encodeHelmSecretPayload(t *testing.T, name string, version int, status string, manifest string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"name":     name,
		"version":  version,
		"info":     map[string]any{"status": status},
		"config":   map[string]any{"replicas": 1},
		"manifest": manifest,
	})
	if err != nil {
		t.Fatal(err)
	}
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	if _, err := gz.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	inner := base64.StdEncoding.EncodeToString(gzBuf.Bytes())
	return base64.StdEncoding.EncodeToString([]byte(inner))
}

func testK8sBaseURL() string {
	return (&url.URL{Scheme: "https", Host: "kubernetes.default.svc"}).String()
}

func TestParseRenderedManifests(t *testing.T) {
	rendered := strings.Join([]string{
		"---",
		"# leading comment",
		"apiVersion: apps/v1",
		"kind: Deployment",
		"metadata:",
		"  name: octogee-gateway-shared-1",
		"  namespace: octogee",
		"  labels: {octogee.io/gateway-id: shared-1}",
		"spec:",
		"  replicas: 1",
		"  template:",
		"    spec:",
		"      containers:",
		"        - name: gateway",
		"          image: ghcr.io/octogee-ai/gateway:sha-1",
		"---",
		"apiVersion: v1",
		"kind: ConfigMap",
		"metadata:",
		"  name: script-cfg",
		"data:",
		"  boot.sh: |",
		"    #!/bin/sh",
		"    echo ready",
		"---",
		"empty: true",
	}, "\n")

	manifests := ParseRenderedManifests(rendered)
	if len(manifests) != 2 {
		t.Fatalf("expected 2 valid manifests, got %d", len(manifests))
	}
	if manifests[0]["kind"] != "Deployment" {
		t.Fatalf("unexpected kind %v", manifests[0]["kind"])
	}
	data, _ := manifests[1]["data"].(map[string]any)
	script, _ := data["boot.sh"].(string)
	if !strings.Contains(script, "echo ready") {
		t.Fatalf("expected block scalar content, got %q", script)
	}
}

func TestClientCRUDSSAAndWatch(t *testing.T) {
	var seenPaths []string
	var seenMethods []string
	watchPayload := strings.Join([]string{
		`{"type":"ADDED","object":{"apiVersion":"v1","kind":"Pod","metadata":{"name":"gw-pod-1","labels":{"octogee.io/gateway-id":"gw-1"},"uid":"pod-uid-1"}}}`,
		`{"type":"MODIFIED","object":{"apiVersion":"v1","kind":"Pod","metadata":{"name":"gw-pod-1","labels":{"octogee.io/gateway-id":"gw-1"},"uid":"pod-uid-1"},"status":{"phase":"Running"}}}`,
	}, "\n") + "\n"

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		seenMethods = append(seenMethods, req.Method)
		seenPaths = append(seenPaths, req.URL.Path+"?"+req.URL.RawQuery)
		if req.Header.Get("Authorization") != "Bearer test-token" {
			return makeJSONResponse(401, map[string]string{"reason": "Unauthorized"}), nil
		}
		if req.URL.Query().Get("watch") == "true" {
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(watchPayload)),
			}, nil
		}
		if req.Method == http.MethodPatch {
			return makeJSONResponse(200, map[string]any{"kind": "Deployment"}), nil
		}
		return makeJSONResponse(200, map[string]any{"kind": "ConfigMap"}), nil
	})

	tr, err := NewRoundTripperTransport(testK8sBaseURL(), "test-token", rt, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient("octogee", tr)

	rendered := `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: octogee-gateway-gw-1
spec:
  replicas: 1
`
	applied, err := client.ApplyManifestsServerSide(context.Background(), rendered, DefaultHelmFieldManager)
	if err != nil {
		t.Fatalf("ApplyManifestsServerSide failed: %v", err)
	}
	if applied != 1 {
		t.Fatalf("expected 1 manifest applied, got %d", applied)
	}

	var events []WatchEvent[K8sObject]
	podPath, err := ResourcePath("v1", "Pod", "octogee", "")
	if err != nil {
		t.Fatal(err)
	}
	err = client.Watch(context.Background(), podPath, map[string]string{"resourceVersion": "42"}, func(evt WatchEvent[K8sObject]) error {
		events = append(events, evt)
		return nil
	})
	if err != nil {
		t.Fatalf("Watch failed: %v", err)
	}
	if len(events) != 2 || events[1].Object.Status["phase"] != "Running" {
		t.Fatalf("unexpected watch events: %+v", events)
	}
	if len(seenMethods) != 2 || seenMethods[0] != http.MethodPatch {
		t.Fatalf("unexpected methods: %v paths=%v", seenMethods, seenPaths)
	}
}

func TestFleetInformerCacheAndDiagnostics(t *testing.T) {
	helmSecretB64 := encodeHelmSecretPayload(t, "octogee-gateway-gw-1", 4, "deployed", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: octogee-gateway-gw-1\n")
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(req.URL.Path, "/secrets"):
			return makeJSONResponse(200, K8sList[K8sObject]{
				Items: []K8sObject{
					{
						Metadata: ObjectMeta{
							Name:   "sh.helm.release.v1.octogee-gateway-gw-1.v4",
							Labels: map[string]string{"owner": "helm", "name": "octogee-gateway-gw-1", "version": "4"},
						},
						Data: map[string]any{"release": helmSecretB64},
					},
				},
			}), nil
		case strings.Contains(req.URL.Path, "/deployments"):
			return makeJSONResponse(200, K8sList[K8sObject]{
				Items: []K8sObject{
					{
						Metadata: ObjectMeta{Name: "octogee-gateway-gw-1"},
						Spec:     map[string]any{"replicas": float64(1)},
						Status:   map[string]any{"availableReplicas": float64(1)},
					},
				},
			}), nil
		case strings.Contains(req.URL.Path, "/replicasets"):
			return makeJSONResponse(200, K8sList[K8sObject]{
				Items: []K8sObject{
					{
						Metadata: ObjectMeta{
							Name:   "octogee-gateway-gw-1-rs1",
							UID:    "rs-uid-1",
							Labels: map[string]string{"octogee.io/gateway-id": "gw-1"},
						},
						Spec:   map[string]any{"replicas": float64(1)},
						Status: map[string]any{"replicas": float64(1)},
					},
				},
			}), nil
		case strings.Contains(req.URL.Path, "/pods"):
			return makeJSONResponse(200, K8sList[K8sObject]{
				Items: []K8sObject{
					{
						Metadata: ObjectMeta{
							Name:              "octogee-gateway-gw-1-pod1",
							UID:               "pod-uid-1",
							CreationTimestamp: "2026-12-13T10:00:00Z",
							Labels:            map[string]string{"octogee.io/gateway-id": "gw-1"},
							OwnerReferences:   []OwnerReference{{Kind: "ReplicaSet", UID: "rs-uid-1"}},
						},
						Spec: map[string]any{"nodeName": "gke-node-spot-1"},
						Status: map[string]any{
							"phase": "Running",
							"containerStatuses": []any{
								map[string]any{
									"name":         "gateway",
									"ready":        true,
									"restartCount": float64(1),
									"state": map[string]any{
										"running": map[string]any{"startedAt": "2026-12-13T10:01:00Z"},
									},
								},
							},
						},
					},
				},
			}), nil
		case strings.Contains(req.URL.Path, "/nodes"):
			return makeJSONResponse(200, K8sList[K8sObject]{
				Items: []K8sObject{
					{
						Metadata: ObjectMeta{
							Name: "gke-node-spot-1",
							Labels: map[string]string{
								"cloud.google.com/gke-spot":     "true",
								"cloud.google.com/gke-nodepool": "spot-pool",
							},
						},
						Spec: map[string]any{"providerID": (&url.URL{Scheme: "gce", Host: "example-gcp-project", Path: "/us-central1-a/gke-node-instance-99"}).String()},
					},
				},
			}), nil
		}
		return makeJSONResponse(404, nil), nil
	})
	tr, _ := NewRoundTripperTransport(testK8sBaseURL(), "tok", rt, nil)
	client := NewClient("octogee", tr)
	fixedNow := time.Date(2026, 12, 13, 10, 5, 0, 0, time.UTC)
	cache := NewFleetInformerCache(client, func() time.Time { return fixedNow })

	if err := cache.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce failed: %v", err)
	}
	rel, ok := cache.ReadHelmRelease("octogee-gateway-gw-1")
	if !ok || rel.Version != 4 || rel.Status != "deployed" {
		t.Fatalf("unexpected helm release: ok=%v rel=%+v", ok, rel)
	}
	desired, available, ready, ok := cache.ReadDeploymentReplicas("octogee-gateway-gw-1")
	if !ok || !ready || desired != 1 || available != 1 {
		t.Fatalf("unexpected replicas: %d/%d ready=%v ok=%v", desired, available, ready, ok)
	}
	rss, ok := cache.ListObservedReplicaSets("gw-1")
	if !ok || len(rss) != 1 || rss[0].UID != "rs-uid-1" {
		t.Fatalf("unexpected replicasets: %+v", rss)
	}
	diag, ok := cache.ReadGatewayPodDiagnostics("gw-1")
	if !ok || diag.Status != PodStatusReady || diag.SpotPods != 1 || diag.TotalRestarts != 1 {
		t.Fatalf("unexpected diagnostics: %+v", diag)
	}
	if diag.Pods[0].InstanceID == nil || *diag.Pods[0].InstanceID != "gke-node-instance-99" {
		t.Fatalf("expected GCE instanceId from providerID, got %+v", diag.Pods[0].InstanceID)
	}
}

func TestEnsurersAndStorageHelpers(t *testing.T) {
	secrets := map[string]map[string]any{}
	sas := map[string]map[string]any{}

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(req.URL.Path, "/secrets/") && req.Method == http.MethodGet:
			name := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
			if s, ok := secrets[name]; ok {
				return makeJSONResponse(200, s), nil
			}
			return makeJSONResponse(404, map[string]string{"reason": "NotFound"}), nil
		case strings.HasSuffix(req.URL.Path, "/secrets") && req.Method == http.MethodPost:
			var obj map[string]any
			_ = json.NewDecoder(req.Body).Decode(&obj)
			meta, _ := obj["metadata"].(map[string]any)
			name, _ := meta["name"].(string)
			secrets[name] = obj
			return makeJSONResponse(201, obj), nil
		case strings.Contains(req.URL.Path, "/secrets/") && req.Method == http.MethodPatch:
			var obj map[string]any
			_ = json.NewDecoder(req.Body).Decode(&obj)
			name := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
			secrets[name] = obj
			return makeJSONResponse(200, obj), nil
		case strings.Contains(req.URL.Path, "/serviceaccounts/") && req.Method == http.MethodPatch:
			var obj map[string]any
			_ = json.NewDecoder(req.Body).Decode(&obj)
			name := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
			sas[name] = obj
			return makeJSONResponse(200, obj), nil
		case strings.Contains(req.URL.Path, "/persistentvolumeclaims/"):
			return makeJSONResponse(200, map[string]any{
				"metadata": map[string]any{"name": "octogee-gateway-gw-iso-home"},
				"spec":     map[string]any{"resources": map[string]any{"requests": map[string]any{"storage": "20Gi"}}},
				"status":   map[string]any{"phase": "Bound"},
			}), nil
		case strings.HasSuffix(req.URL.Path, "/pods"):
			return makeJSONResponse(200, K8sList[K8sObject]{
				Items: []K8sObject{
					{
						Metadata: ObjectMeta{Name: "gw-iso-pod", Labels: map[string]string{"octogee.io/gateway-id": "gw-iso"}},
						Spec: map[string]any{
							"volumes": []any{
								map[string]any{"persistentVolumeClaim": map[string]any{"claimName": "octogee-gateway-gw-iso-home"}},
							},
						},
					},
				},
			}), nil
		case strings.HasSuffix(req.URL.Path, "/jobs"):
			return makeJSONResponse(200, K8sList[K8sObject]{}), nil
		case strings.Contains(req.URL.Path, "/endpointslices"):
			return makeJSONResponse(200, map[string]any{
				"items": []map[string]any{
					{"endpoints": []map[string]any{{"addresses": []string{"10.0.0.10", "10.0.0.11"}}}},
				},
			}), nil
		}
		return makeJSONResponse(404, nil), nil
	})
	tr, _ := NewRoundTripperTransport(testK8sBaseURL(), "tok", rt, nil)
	client := NewClient("octogee", tr)

	authEnsurer := &AuthSecretEnsurer{
		Client:       client,
		RandTokenGen: func() (string, error) { return "fixed-secret-token", nil },
	}
	tok, err := authEnsurer.EnsureGatewayAuthSecret(context.Background(), "octogee", "gw-1", "", "")
	if err != nil || tok != "fixed-secret-token" {
		t.Fatalf("unexpected auth secret ensure: tok=%q err=%v", tok, err)
	}
	tok2, err := authEnsurer.EnsureGatewayAuthSecret(context.Background(), "octogee", "gw-1", "", "")
	if err != nil || tok2 != "fixed-secret-token" {
		t.Fatalf("expected idempotent auth secret read, got %q err=%v", tok2, err)
	}

	sanitized := WithoutGatewayWorkloadIdentity(&GatewayServiceAccountSpec{
		Create:      true,
		Name:        "gw-sa",
		Annotations: map[string]string{WorkloadIdentityAnnotation: "sa@example.invalid", "keep": "yes"},
	})
	if _, hasWI := sanitized.Annotations[WorkloadIdentityAnnotation]; hasWI || sanitized.Annotations["keep"] != "yes" {
		t.Fatalf("unexpected sanitized annotations: %+v", sanitized.Annotations)
	}
	saEnsurer := &ServiceAccountEnsurer{Client: client}
	saName, err := saEnsurer.EnsureGatewayServiceAccount(context.Background(), "octogee", "gw-1", sanitized)
	if err != nil || saName != "gw-sa" || sas["gw-sa"] == nil {
		t.Fatalf("unexpected service account ensure: name=%q err=%v", saName, err)
	}

	issuer := &HTTPModelKeySourceIssuer{
		BaseURL: (&url.URL{Scheme: "http", Host: "platform-api:3001"}).String(),
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return makeJSONResponse(200, ModelKeySourceResult{
				Mode: "managed",
				Data: map[string]string{"ANTHROPIC_API_KEY": "sk-ant-test"},
			}), nil
		}),
	}
	keyEnsurer := &ModelKeySecretEnsurer{Client: client, Issuer: issuer}
	keySecretName, err := keyEnsurer.EnsureModelKeySecret(context.Background(), "octogee", "gw-1", "", tok, "provision", false)
	if err != nil || keySecretName != "octogee-gateway-gw-1-model-keys" {
		t.Fatalf("unexpected model key ensure: %q err=%v", keySecretName, err)
	}

	pvcStatus, err := InspectIsolatedPodHome(context.Background(), client, "octogee", "gw-iso", "")
	if err != nil || !pvcStatus.Exists || pvcStatus.Phase != "Bound" || len(pvcStatus.Blockers) != 1 {
		t.Fatalf("unexpected isolated pod home status: %+v err=%v", pvcStatus, err)
	}
	if err := AssertIsolatedRuntimeStorage(IsolatedRuntimeStorageRequest{RuntimeKind: "isolated", StorageSize: "20Gi"}); err != nil {
		t.Fatalf("expected valid isolated storage: %v", err)
	}
	if err := AssertIsolatedRuntimeStorage(IsolatedRuntimeStorageRequest{RuntimeKind: "isolated", StorageSize: ""}); err == nil {
		t.Fatal("expected error for empty isolated storage size")
	}

	tracker := NewPodReplacementTracker(time.Hour)
	prevPlace, prevHist, changed := tracker.Reconcile(nil, nil, GatewayPodDiagnostics{
		Pods: []GatewayPodDiagnostic{{Name: "pod-a", UID: strPtr("uid-a"), ReplicaSetUID: strPtr("rs-1"), Phase: "Running", ReadyContainers: 1}},
	}, 1000)
	if !changed || prevPlace.UID != "uid-a" || prevHist != nil {
		t.Fatalf("unexpected initial placement: place=%+v hist=%+v changed=%v", prevPlace, prevHist, changed)
	}
	nextPlace, nextHist, changed := tracker.Reconcile(prevPlace, prevHist, GatewayPodDiagnostics{
		Pods: []GatewayPodDiagnostic{{Name: "pod-b", UID: strPtr("uid-b"), ReplicaSetUID: strPtr("rs-1"), Phase: "Running", ReadyContainers: 1}},
	}, 2000)
	if !changed || nextPlace.UID != "uid-b" || nextHist == nil || nextHist.Total != 1 {
		t.Fatalf("expected replacement tracking event, got place=%+v hist=%+v changed=%v", nextPlace, nextHist, changed)
	}

	resolver := NewCachedAPIServerEgressResolver(client, time.Minute, nil)
	cidrs, err := resolver.Resolve(context.Background())
	if err != nil || len(cidrs) != 2 || cidrs[0] != "10.0.0.10/32" {
		t.Fatalf("unexpected apiserver egress CIDRs: %v err=%v", cidrs, err)
	}
}

func strPtr(s string) *string {
	return &s
}
