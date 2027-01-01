package kube

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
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

func TestClientServerSideApply(t *testing.T) {
	var requests []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests = append(requests, req.Method+" "+req.URL.Path+"?"+req.URL.RawQuery)
		if req.Header.Get("Authorization") != "Bearer test-token" {
			return makeJSONResponse(401, map[string]string{"reason": "Unauthorized"}), nil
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

	path, err := ResourcePath("apps/v1", "Deployment", "octogee", "octogee-gateway-gw-1")
	if err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": "octogee-gateway-gw-1"},
		"spec":       map[string]any{"replicas": 1},
	}
	if err := client.ServerSideApply(context.Background(), path, manifest, DefaultHelmFieldManager, true, nil); err != nil {
		t.Fatalf("ServerSideApply failed: %v", err)
	}
	if want := []string{"PATCH /apis/apps/v1/namespaces/octogee/deployments/octogee-gateway-gw-1?fieldManager=" + DefaultHelmFieldManager + "&force=true"}; !slices.Equal(requests, want) {
		t.Fatalf("requests = %v, want %v", requests, want)
	}
}

func TestFleetInformerCacheAndDiagnostics(t *testing.T) {
	helmSecretB64 := encodeHelmSecretPayload(t, "octogee-gw-1", 4, "deployed", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: octogee-gateway-gw-1\n")
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(req.URL.Path, "/secrets"):
			return makeJSONResponse(200, K8sList[K8sObject]{
				Items: []K8sObject{
					{
						Metadata: ObjectMeta{
							Name:   "sh.helm.release.v1.octogee-gw-1.v4",
							Labels: map[string]string{"owner": "helm", "name": "octogee-gw-1", "status": "deployed", "version": "4"},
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
							Name:        "gke-node-spot-1",
							Annotations: map[string]string{"container.googleapis.com/instance_id": "123456789"},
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
	rel, ok, err := cache.ReadHelmRelease("octogee-gw-1")
	if err != nil || !ok || rel.Version != 4 || rel.Status != "deployed" {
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
	if diag.Pods[0].InstanceID == nil || *diag.Pods[0].InstanceID != "123456789" {
		t.Fatalf("expected numeric GCE instanceId from the GKE annotation, got %+v", diag.Pods[0].InstanceID)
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
		case req.URL.Path == "/api/v1/namespaces/default/services/kubernetes":
			return makeJSONResponse(200, map[string]any{"spec": map[string]any{"clusterIP": "10.0.0.11"}}), nil
		case req.URL.Path == "/api/v1/namespaces/default/endpoints/kubernetes":
			return makeJSONResponse(200, map[string]any{"subsets": []any{map[string]any{"addresses": []any{map[string]any{"ip": "10.0.0.10"}, map[string]any{"ip": "fd00::1"}, map[string]any{"ip": "169.254.1.1"}}}}}), nil
		case strings.Contains(req.URL.Path, "/endpointslices"):
			return makeJSONResponse(200, map[string]any{
				"items": []map[string]any{
					{"endpoints": []map[string]any{{"addresses": []string{"10.0.0.10", "10.0.0.12"}}}},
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

	verifyModelKeys(t, client, secrets)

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

	resolver := NewCachedAPIServerEgressResolver(client, time.Minute, nil)
	cidrs, err := resolver.Resolve(context.Background())
	if err != nil || len(cidrs) != 2 || cidrs[0] != "10.0.0.10/32" || cidrs[1] != "10.0.0.11/32" {
		t.Fatalf("unexpected apiserver egress CIDRs: %v err=%v", cidrs, err)
	}
}

func strPtr(s string) *string {
	return &s
}

type helmSecretServer struct {
	secrets []K8sObject
	served  []K8sObject
	pages   int
}

func (s *helmSecretServer) matches(obj K8sObject, selector string) bool {
	for term := range strings.SplitSeq(selector, ",") {
		if k, v, ok := strings.Cut(term, "!="); ok {
			if obj.Metadata.Labels[k] == v {
				return false
			}
		} else if k, v, ok := strings.Cut(term, "="); ok && obj.Metadata.Labels[k] != v {
			return false
		}
	}
	return true
}

func (s *helmSecretServer) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(req.URL.Path, "/secrets") {
		return makeJSONResponse(200, K8sList[K8sObject]{}), nil
	}
	q := req.URL.Query()
	var matched []K8sObject
	for _, obj := range s.secrets {
		if s.matches(obj, q.Get("labelSelector")) {
			matched = append(matched, obj)
		}
	}
	start, _ := strconv.Atoi(q.Get("continue"))
	end := len(matched)
	if limit, _ := strconv.Atoi(q.Get("limit")); limit > 0 && start+limit < end {
		end = start + limit
	}
	page := K8sList[K8sObject]{Items: matched[start:end]}
	if end < len(matched) {
		page.Metadata.Continue = strconv.Itoa(end)
	}
	s.pages++
	s.served = append(s.served, page.Items...)
	return makeJSONResponse(200, page), nil
}

func helmRevisionSecret(t *testing.T, name string, version int, status string) K8sObject {
	t.Helper()
	return K8sObject{
		Metadata: ObjectMeta{
			Name:   "sh.helm.release.v1." + name + ".v" + strconv.Itoa(version),
			Labels: map[string]string{"owner": "helm", "name": name, "status": status, "version": strconv.Itoa(version)},
		},
		Data: map[string]any{"release": encodeHelmSecretPayload(t, name, version, status, "kind: Deployment\n")},
	}
}

func TestSyncOnceReadsOnlyTheNewestRevisionOfEachGatewayRelease(t *testing.T) {
	histories := map[string][]string{
		"octogee-gw-a": {"superseded", "superseded", "superseded", "superseded", "superseded", "superseded", "superseded", "superseded", "deployed", "failed"},
		"octogee-gw-b": {"superseded", "deployed", "pending-upgrade"},
		"octogee-gw-c": {"superseded", "superseded", "superseded", "deployed"},
		"octogee-gw-d": {"failed", "failed"},
		"octogee-gw-e": {"superseded", "superseded", "uninstalled"},
		"octogee":      {"superseded", "superseded", "superseded", "deployed"},
	}
	server := &helmSecretServer{}
	for i := range 95 {
		server.secrets = append(server.secrets, helmRevisionSecret(t, "octogee-gw-filler-"+strconv.Itoa(i), 1, "deployed"))
	}
	for revision := 1; revision <= 10; revision++ {
		for _, name := range slices.Sorted(maps.Keys(histories)) {
			if statuses := histories[name]; revision <= len(statuses) {
				server.secrets = append(server.secrets, helmRevisionSecret(t, name, revision, statuses[revision-1]))
			}
		}
	}
	tr, _ := NewRoundTripperTransport(testK8sBaseURL(), "tok", server, nil)
	cache := NewFleetInformerCache(NewClient("octogee", tr), nil)
	if err := cache.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}

	for name, statuses := range histories {
		rel, ok, err := cache.ReadHelmRelease(name)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(name, GatewayReleasePrefix) {
			if ok {
				t.Fatalf("%s is not a gateway release but was read: %+v", name, rel)
			}
			continue
		}
		if !ok || rel.Version != len(statuses) || rel.Status != statuses[len(statuses)-1] {
			t.Fatalf("%s: want revision %d %s, got %+v", name, len(statuses), statuses[len(statuses)-1], rel)
		}
	}
	if got := len(cache.ListHelmReleases()); got != 100 {
		t.Fatalf("want 100 gateway releases, got %d", got)
	}
	for _, obj := range server.served {
		if obj.Metadata.Labels["status"] == "superseded" {
			t.Fatalf("superseded revision %s was transferred", obj.Metadata.Name)
		}
	}
	if server.pages < 2 {
		t.Fatalf("release secrets were listed in %d page(s)", server.pages)
	}
}

func TestSyncOnceMarksAGatewayReleaseUnreadableWithoutFallingBack(t *testing.T) {
	server := &helmSecretServer{secrets: []K8sObject{
		helmRevisionSecret(t, "octogee-gw-a", 1, "deployed"),
		helmRevisionSecret(t, "octogee-gw-a", 2, "failed"),
		helmRevisionSecret(t, "octogee-gw-b", 3, "deployed"),
		helmRevisionSecret(t, "octogee-gw-c", 1, "deployed"),
		helmRevisionSecret(t, "octogee-gw-c", 2, "failed"),
	}}
	server.secrets[1].Data["release"] = "corrupt-payload"
	server.secrets[4].Metadata.Labels["version"] = "two"
	tr, _ := NewRoundTripperTransport(testK8sBaseURL(), "tok", server, nil)
	cache := NewFleetInformerCache(NewClient("octogee", tr), nil)
	if err := cache.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	for name, revision := range map[string]string{"octogee-gw-a": "2", "octogee-gw-c": `"two"`} {
		rel, ok, err := cache.ReadHelmRelease(name)
		var unreadable *UnreadableHelmReleaseError
		if rel != nil || !ok || !errors.As(err, &unreadable) || unreadable.Release != name || unreadable.Revision != revision || strings.Contains(err.Error(), "corrupt-payload") {
			t.Fatalf("%s: got %+v %v %v", name, rel, ok, err)
		}
	}
	if rel, ok, err := cache.ReadHelmRelease("octogee-gw-b"); err != nil || !ok || rel.Version != 3 {
		t.Fatalf("healthy release lost: %+v %v %v", rel, ok, err)
	}
	if got := cache.ListHelmReleases(); len(got) != 1 || got[0].Name != "octogee-gw-b" {
		t.Fatalf("listed %+v", got)
	}
}
