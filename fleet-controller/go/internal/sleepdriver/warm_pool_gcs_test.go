package sleepdriver

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

func generateTestEd25519KeypairPEM(t *testing.T) (pubPEM, privPEM, kid string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatalf("MarshalPKIXPublicKey: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})),
		turncap.KeyIDFromPublicKey(pub)
}

type stubSignedURLMinter struct {
	mu    sync.Mutex
	calls []struct {
		method, bucket, object string
		expires                time.Duration
	}
}

func (s *stubSignedURLMinter) SignURL(_ context.Context, method, bucket, object string, expires time.Duration) (string, error) {
	s.mu.Lock()
	s.calls = append(s.calls, struct {
		method, bucket, object string
		expires                time.Duration
	}{method: method, bucket: bucket, object: object, expires: expires})
	s.mu.Unlock()
	return fmt.Sprintf("https://storage.googleapis.com/%s/%s?X-Goog-Method=%s&X-Goog-Signature=stub", bucket, object, method), nil
}

type fakeWarmKubeClient struct {
	mu             sync.Mutex
	pods           map[string]kube.K8sObject
	secrets        map[string]map[string]any
	serviceAccts   map[string]map[string]any
	deployments    map[string]kube.K8sObject
	deletedPaths   []string
	deleteBodies   []any
	conflictPodRV  map[string]bool
	conflictDelUID map[string]bool
	patchedLabels  map[string]map[string]string
	patchHistory   []map[string]string
	patchOrderLogs []string
}

func newFakeWarmKubeClient() *fakeWarmKubeClient {
	return &fakeWarmKubeClient{
		pods:           map[string]kube.K8sObject{},
		secrets:        map[string]map[string]any{},
		serviceAccts:   map[string]map[string]any{},
		deployments:    map[string]kube.K8sObject{},
		conflictPodRV:  map[string]bool{},
		conflictDelUID: map[string]bool{},
		patchedLabels:  map[string]map[string]string{},
	}
}

func (f *fakeWarmKubeClient) Get(_ context.Context, path string, out any) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Contains(path, "/serviceaccounts/") {
		name := path[strings.LastIndex(path, "/")+1:]
		sa, ok := f.serviceAccts[name]
		if !ok {
			return false, nil
		}
		raw, _ := json.Marshal(sa)
		return true, json.Unmarshal(raw, out)
	}
	if strings.Contains(path, "/deployments/") {
		name := path[strings.LastIndex(path, "/")+1:]
		dep, ok := f.deployments[name]
		if !ok {
			return false, nil
		}
		raw, _ := json.Marshal(dep)
		return true, json.Unmarshal(raw, out)
	}
	if strings.Contains(path, "/secrets/") {
		name := path[strings.LastIndex(path, "/")+1:]
		sec, ok := f.secrets[name]
		if !ok {
			return false, nil
		}
		raw, _ := json.Marshal(sec)
		return true, json.Unmarshal(raw, out)
	}
	if strings.Contains(path, "/pods/") {
		name := path[strings.LastIndex(path, "/")+1:]
		pod, ok := f.pods[name]
		if !ok {
			return false, nil
		}
		raw, _ := json.Marshal(pod)
		return true, json.Unmarshal(raw, out)
	}
	return false, nil
}

func (f *fakeWarmKubeClient) List(_ context.Context, path string, query map[string]string, out any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.HasSuffix(path, "/pods") {
		return nil
	}
	selector := parseLabelSelector(query["labelSelector"])
	items := []kube.K8sObject{}
	for _, pod := range f.pods {
		if matchesLabels(pod.Metadata.Labels, selector) {
			items = append(items, pod)
		}
	}
	raw, _ := json.Marshal(kube.K8sList[kube.K8sObject]{Items: items})
	return json.Unmarshal(raw, out)
}

func (f *fakeWarmKubeClient) Create(_ context.Context, _ string, _ any, _ any) error {
	return nil
}

func (f *fakeWarmKubeClient) PatchJSONMerge(_ context.Context, path string, patch any, out any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.Contains(path, "/pods/") {
		return nil
	}
	name := path[strings.LastIndex(path, "/")+1:]
	pod, ok := f.pods[name]
	if !ok {
		return &kube.APIError{StatusCode: http.StatusNotFound, Path: path, Reason: "NotFound"}
	}
	raw, _ := json.Marshal(patch)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	meta, _ := m["metadata"].(map[string]any)
	wantRV, _ := meta["resourceVersion"].(string)
	if f.conflictPodRV[name] || (wantRV != "" && wantRV != pod.Metadata.ResourceVersion) {
		delete(f.conflictPodRV, name)
		return &kube.APIError{StatusCode: http.StatusConflict, Path: path, Reason: "Conflict"}
	}
	if labels, ok := meta["labels"].(map[string]any); ok {
		if pod.Metadata.Labels == nil {
			pod.Metadata.Labels = map[string]string{}
		}
		applied := map[string]string{}
		for k, v := range labels {
			if s, ok := v.(string); ok {
				pod.Metadata.Labels[k] = s
				applied[k] = s
			}
		}
		f.patchedLabels[name] = applied
		f.patchHistory = append(f.patchHistory, applied)
	}
	pod.Metadata.ResourceVersion = pod.Metadata.ResourceVersion + "-claimed"
	f.pods[name] = pod
	f.patchOrderLogs = append(f.patchOrderLogs, "patch:"+name)
	if out != nil {
		b, _ := json.Marshal(pod)
		_ = json.Unmarshal(b, out)
	}
	return nil
}

func (f *fakeWarmKubeClient) Delete(ctx context.Context, path string, query map[string]string) (bool, error) {
	return f.DeleteWithOptions(ctx, path, query, nil)
}

func (f *fakeWarmKubeClient) DeleteWithOptions(_ context.Context, path string, _ map[string]string, body any) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedPaths = append(f.deletedPaths, path)
	f.deleteBodies = append(f.deleteBodies, body)
	name := path[strings.LastIndex(path, "/")+1:]
	if f.conflictDelUID[name] {
		return false, &kube.APIError{StatusCode: http.StatusConflict, Path: path, Reason: "Conflict"}
	}
	switch {
	case strings.Contains(path, "/pods/"):
		pod, ok := f.pods[name]
		if !ok {
			return false, nil
		}
		if opts, ok := body.(map[string]any); ok {
			if pc, ok := opts["preconditions"].(map[string]any); ok {
				if wantUID, _ := pc["uid"].(string); wantUID != "" && pod.Metadata.UID != "" && wantUID != pod.Metadata.UID {
					return false, &kube.APIError{StatusCode: http.StatusConflict, Path: path, Reason: "Conflict"}
				}
			}
		}
		delete(f.pods, name)
		return true, nil
	case strings.Contains(path, "/serviceaccounts/"):
		if _, ok := f.serviceAccts[name]; !ok {
			return false, nil
		}
		delete(f.serviceAccts, name)
		return true, nil
	case strings.Contains(path, "/secrets/"):
		if _, ok := f.secrets[name]; !ok {
			return false, nil
		}
		delete(f.secrets, name)
		return true, nil
	}
	return false, nil
}

func parseLabelSelector(sel string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(sel, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

func matchesLabels(labels, selector map[string]string) bool {
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func makeWarmPod(name, uid, rv, ip, slotID, state, gwImage, edgeImage string) kube.K8sObject {
	labels := map[string]string{
		"app":                   "octogee-gateway",
		"octogee.ai/warm-pool":  "s",
		"octogee.ai/pool-state": state,
		"octogee.ai/warm-slot":  slotID,
	}
	if state == "claimed" {
		labels["app"] = "octogee-gateway"
		labels["gateway-id"] = "gw-alice"
		labels["gateway-instance"] = "gw-alice"
		labels["gateway-class"] = "isolated"
		labels["tier"] = "s"
	}
	return kube.K8sObject{
		Metadata: kube.ObjectMeta{
			Name:            name,
			UID:             uid,
			ResourceVersion: rv,
			Labels:          labels,
		},
		Spec: map[string]any{
			"serviceAccountName": "octogee-slot-" + slotID,
			"containers": []any{
				map[string]any{"name": "gateway", "image": gwImage},
				map[string]any{"name": "gateway-edge", "image": edgeImage},
			},
		},
		Status: map[string]any{
			"phase": "Running",
			"podIP": ip,
			"conditions": []any{
				map[string]any{"type": "Ready", "status": "True"},
			},
		},
	}
}

func TestGCSV4URLMinterLocalRSA(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	der := x509.MarshalPKCS1PrivateKey(rsaKey)
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: der}))

	fixedNow := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	minter, err := NewGCSV4URLMinter(GCSV4URLMinterConfig{
		ServiceAccountEmail: "signer@example.iam.gserviceaccount.com",
		PrivateKeyPEM:       privPEM,
		Now:                 func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewGCSV4URLMinter: %v", err)
	}
	signed, err := minter.SignURL(context.Background(), http.MethodPut, "octogee-homes", "homes/gw-alice/sleep-e42.tar.zst", 5*time.Minute)
	if err != nil {
		t.Fatalf("SignURL: %v", err)
	}
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatalf("parse signed URL: %v", err)
	}
	if u.Host != "storage.googleapis.com" || u.Path != "/octogee-homes/homes/gw-alice/sleep-e42.tar.zst" {
		t.Fatalf("unexpected URL host/path: %s", signed)
	}
	q := u.Query()
	if q.Get("X-Goog-Algorithm") != "GOOG4-RSA-SHA256" {
		t.Fatalf("unexpected algorithm: %s", q.Get("X-Goog-Algorithm"))
	}
	if q.Get("X-Goog-Expires") != "300" {
		t.Fatalf("unexpected expires: %s", q.Get("X-Goog-Expires"))
	}
	if q.Get("X-Goog-Date") != "20261230T150000Z" {
		t.Fatalf("unexpected date: %s", q.Get("X-Goog-Date"))
	}
	sigHex := q.Get("X-Goog-Signature")
	sigBytes, err := hex.DecodeString(sigHex)
	if err != nil {
		t.Fatalf("decode hex signature: %v", err)
	}
	// Independently verify the RSA-SHA256 signature over the GCS V4 string-to-sign.
	canonicalQuery := "X-Goog-Algorithm=GOOG4-RSA-SHA256" +
		"&X-Goog-Credential=" + url.QueryEscape("signer@example.iam.gserviceaccount.com/20261230/auto/storage/goog4_request") +
		"&X-Goog-Date=20261230T150000Z" +
		"&X-Goog-Expires=300" +
		"&X-Goog-SignedHeaders=host"
	canonicalReq := "PUT\n/octogee-homes/homes/gw-alice/sleep-e42.tar.zst\n" + canonicalQuery + "\nhost:storage.googleapis.com\n\nhost\nUNSIGNED-PAYLOAD"
	reqHash := sha256.Sum256([]byte(canonicalReq))
	stringToSign := "GOOG4-RSA-SHA256\n20261230T150000Z\n20261230/auto/storage/goog4_request\n" + hex.EncodeToString(reqHash[:])
	digest := sha256.Sum256([]byte(stringToSign))
	if err := rsa.VerifyPKCS1v15(&rsaKey.PublicKey, crypto.SHA256, digest[:], sigBytes); err != nil {
		t.Fatalf("RSA signature verification failed: %v", err)
	}
}

type warmRoundTripFunc func(*http.Request) (*http.Response, error)

func (f warmRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWarmPoolGCSDriverFreeze(t *testing.T) {
	fleetPub, fleetPriv, _ := generateTestEd25519KeypairPEM(t)
	var archiveCalled atomic.Bool
	var gotArchiveReq map[string]any
	var gotSigValid bool

	httpClient := &http.Client{
		Transport: warmRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			if r.Method == http.MethodPost && r.URL.Host == "10.0.0.42:3003" && r.URL.Path == "/internal/lifecycle/archive-home" {
				body, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(body, &gotArchiveReq)
				gotSigValid = heartbeat.VerifyFleetHTTPRequest(fleetPub, heartbeat.FleetHTTPRequest{
					Method:  http.MethodPost,
					Path:    "/internal/lifecycle/archive-home",
					JobID:   heartbeat.GatewayScopedJobID("archive-home-42", "gw-alice"),
					RawBody: string(body),
				}, r.Header.Get(heartbeat.SignatureHeader), time.Now().UnixMilli())
				archiveCalled.Store(true)
				rec.Header().Set("Content-Type", "application/json")
				rec.WriteHeader(http.StatusOK)
				_, _ = rec.Write([]byte(`{"ok":true,"sizeBytes":98765,"sha256":"deadbeef"}`))
				return rec.Result(), nil
			}
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil
		}),
	}

	k8s := newFakeWarmKubeClient()
	k8s.pods["octogee-warm-slot01"] = makeWarmPod("octogee-warm-slot01", "uid-pod-1", "10", "10.0.0.42", "slot01", "claimed", "repo/gw:v1", "repo/edge:v1")
	k8s.serviceAccts["octogee-slot-slot01"] = map[string]any{"metadata": map[string]any{"name": "octogee-slot-slot01", "uid": "uid-octogee-slot-slot01"}}
	k8s.secrets["gateway-turn-capability-slot-slot01"] = map[string]any{"metadata": map[string]any{"name": "gateway-turn-capability-slot-slot01", "uid": "uid-gateway-turn-capability-slot-slot01"}}

	minter := &stubSignedURLMinter{}
	var postFreezeGW, postFreezeSlot string
	drv, err := NewWarmPoolGCSDriver(WarmPoolGCSConfig{
		Client:                    k8s,
		Bucket:                    "octogee-warm-homes",
		FleetControllerPrivateKey: fleetPriv,
		URLMinter:                 minter,
		HTTPClient:                httpClient,
		PostFreezeHook: func(_ context.Context, gwID, slotID, podUID string) error {
			if podUID != "uid-pod-1" {
				t.Fatalf("unexpected unbind UID %q", podUID)
			}
			postFreezeGW = gwID
			postFreezeSlot = slotID
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewWarmPoolGCSDriver: %v", err)
	}

	ref, err := drv.Freeze(context.Background(), GatewaySleepTarget{
		GatewayID:   "gw-alice",
		Namespace:   "gw-ns",
		PodName:     "octogee-warm-slot01",
		PodUID:      "uid-pod-1",
		Release:     3,
		PayloadHash: "hash-v3",
		SleepEpoch:  42,
	})
	if err != nil {
		t.Fatalf("Freeze failed: %v", err)
	}
	if !archiveCalled.Load() || !gotSigValid {
		t.Fatalf("archive-home called=%v sigValid=%v", archiveCalled.Load(), gotSigValid)
	}
	if gotArchiveReq["gatewayId"] != "gw-alice" || gotArchiveReq["epoch"] != float64(42) {
		t.Fatalf("unexpected archive-home payload: %+v", gotArchiveReq)
	}
	if !strings.Contains(fmt.Sprint(gotArchiveReq["putUrl"]), "homes/gw-alice/sleep-e42.tar.zst") {
		t.Fatalf("unexpected putUrl: %v", gotArchiveReq["putUrl"])
	}
	if ref.Driver != WarmPoolGCSDriverName || ref.ID != "gs://octogee-warm-homes/homes/gw-alice/sleep-e42.tar.zst" || ref.SizeBytes != 98765 || ref.PayloadHash != "hash-v3" || ref.Release != 3 {
		t.Fatalf("unexpected SnapshotRef: %+v", ref)
	}
	if postFreezeGW != "gw-alice" || postFreezeSlot != "slot01" {
		t.Fatalf("PostFreezeHook got (%q, %q), want (gw-alice, slot01)", postFreezeGW, postFreezeSlot)
	}
	if len(k8s.pods) != 0 || len(k8s.serviceAccts) != 0 || len(k8s.secrets) != 0 {
		t.Fatalf("expected claimed pod, slot KSA, and turn-cap secret deleted; remaining pods=%d sa=%d sec=%d", len(k8s.pods), len(k8s.serviceAccts), len(k8s.secrets))
	}
}

func TestWarmPoolGCSDriverRestorePreBindParallelClaimAndColdUpgradePreservation(t *testing.T) {
	fleetPub, fleetPriv, _ := generateTestEd25519KeypairPEM(t)
	turnPub, turnPriv, turnKID := generateTestEd25519KeypairPEM(t)

	var eventsMu sync.Mutex
	var events []string
	recordEvent := func(ev string) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	}

	var reqMu sync.Mutex
	var edgeClaimed, supClaimed atomic.Bool
	var edgeHealthPolls, supHealthPolls atomic.Int32
	var gotClaimReq, gotClaimEdgeReq map[string]any
	var edgeSigOK, supSigOK bool

	const podIP = "10.0.0.22"
	httpClient := &http.Client{
		Transport: warmRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch r.URL.Host + r.URL.Path {
			case podIP + ":3001/internal/lifecycle/claim-edge":
				body, _ := io.ReadAll(r.Body)
				reqMu.Lock()
				_ = json.Unmarshal(body, &gotClaimEdgeReq)
				edgeSigOK = heartbeat.VerifyFleetHTTPRequest(fleetPub, heartbeat.FleetHTTPRequest{
					Method:  http.MethodPost,
					Path:    "/internal/lifecycle/claim-edge",
					JobID:   heartbeat.GatewayScopedJobID("claim-edge", "gw-alice"),
					RawBody: string(body),
				}, r.Header.Get(heartbeat.SignatureHeader), time.Now().UnixMilli())
				reqMu.Unlock()
				recordEvent("claim-edge")
				edgeClaimed.Store(true)
				rec.WriteHeader(http.StatusOK)
				_, _ = rec.Write([]byte(`{"ok":true}`))
			case podIP + ":3001/health":
				rec.WriteHeader(http.StatusOK)
				if !edgeClaimed.Load() || edgeHealthPolls.Add(1) < 2 {
					_, _ = rec.Write([]byte(`{"status":"standby"}`))
				} else {
					_, _ = rec.Write([]byte(`{"status":"ok"}`))
				}
			case podIP + ":3003/internal/lifecycle/claim":
				body, _ := io.ReadAll(r.Body)
				reqMu.Lock()
				_ = json.Unmarshal(body, &gotClaimReq)
				supSigOK = heartbeat.VerifyFleetHTTPRequest(fleetPub, heartbeat.FleetHTTPRequest{
					Method:  http.MethodPost,
					Path:    "/internal/lifecycle/claim",
					JobID:   heartbeat.GatewayScopedJobID("claim", "gw-alice"),
					RawBody: string(body),
				}, r.Header.Get(heartbeat.SignatureHeader), time.Now().UnixMilli())
				reqMu.Unlock()
				recordEvent("claim")
				supClaimed.Store(true)
				rec.WriteHeader(http.StatusOK)
				_, _ = rec.Write([]byte(`{"ok":true}`))
			case podIP + ":3003/health":
				rec.WriteHeader(http.StatusOK)
				if !supClaimed.Load() || supHealthPolls.Add(1) < 2 {
					_, _ = rec.Write([]byte(`{"status":"standby","warmStandby":true}`))
				} else if supHealthPolls.Load() == 2 {
					_, _ = rec.Write([]byte(`{"status":"booting"}`))
				} else {
					_, _ = rec.Write([]byte(`{"status":"ready","warmStandby":false}`))
				}
			default:
				rec.WriteHeader(http.StatusNotFound)
			}
			return rec.Result(), nil
		}),
	}
	const edgePort = 3001

	k8s := newFakeWarmKubeClient()
	// Older image standby pod must be skipped.
	k8s.pods["octogee-warm-old00"] = makeWarmPod("octogee-warm-old00", "uid-old", "5", podIP, "old00", "standby", "repo/gw:v1", "repo/edge:v1")
	// Contended standby pod that fails RV precondition with 409; driver must fall through to slot02.
	k8s.pods["octogee-warm-slot01"] = makeWarmPod("octogee-warm-slot01", "uid-1", "10", podIP, "slot01", "standby", "repo/gw:v2", "repo/edge:v2")
	k8s.conflictPodRV["octogee-warm-slot01"] = true
	k8s.pods["octogee-warm-slot02"] = makeWarmPod("octogee-warm-slot02", "uid-2", "11", podIP, "slot02", "standby", "repo/gw:v2", "repo/edge:v2")

	k8s.serviceAccts["octogee-slot-slot02"] = map[string]any{"metadata": map[string]any{"name": "octogee-slot-slot02", "uid": "sa-slot2"}}
	k8s.secrets["gateway-turn-capability-slot-slot02"] = map[string]any{
		"metadata": map[string]any{"name": "gateway-turn-capability-slot-slot02", "uid": "secret-slot2"},
		"data": map[string]any{
			"private-key": base64.StdEncoding.EncodeToString([]byte(turnPriv)),
			"public-key":  base64.StdEncoding.EncodeToString([]byte(turnPub)),
			"kid":         base64.StdEncoding.EncodeToString([]byte(turnKID)),
		},
	}
	k8s.secrets["gateway-auth-token-gw-alice"] = map[string]any{
		"metadata": map[string]any{"name": "gateway-auth-token-gw-alice"},
		"data": map[string]any{
			"token":           base64.StdEncoding.EncodeToString([]byte("secret-gw-token")),
			"agent-store-dsn": base64.StdEncoding.EncodeToString([]byte("postgres://agent-store/alice")),
		},
	}

	var boundInfo WarmPodBindInfo
	minter := &stubSignedURLMinter{}
	drv, err := NewWarmPoolGCSDriver(WarmPoolGCSConfig{
		Client:                    k8s,
		Bucket:                    "octogee-warm-homes",
		FleetControllerPrivateKey: fleetPriv,
		URLMinter:                 minter,
		HTTPClient:                httpClient,
		PollInterval:              5 * time.Millisecond,
		PreBindHook: func(_ context.Context, info WarmPodBindInfo) error {
			recordEvent("pre-bind")
			boundInfo = info
			return nil
		},
		PostFreezeHook: func(context.Context, string, string, string) error {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewWarmPoolGCSDriver: %v", err)
	}

	// Simulate cold_upgrade across a release bump (v1 -> v2): ref.ID must still be preserved and downloaded!
	wakeRes, err := drv.Restore(context.Background(), GatewaySleepTarget{
		GatewayID:                     "gw-alice",
		RevisionID:                    "gw-alice",
		OwnerUID:                      "uid-alice",
		BuilderSlug:                   "alice",
		Namespace:                     "gw-ns",
		Release:                       2,
		PayloadHash:                   "hash-v2",
		SleepEpoch:                    7,
		WakeMode:                      "cold_upgrade",
		GatewayImage:                  "repo/gw:v2",
		EdgeImage:                     "repo/edge:v2",
		MMInteractionsCallbackBaseURL: "http://mm-cb/gw-alice",
	}, SnapshotRef{
		Driver:      WarmPoolGCSDriverName,
		ID:          "gs://octogee-warm-homes/homes/gw-alice/sleep-e6.tar.zst",
		Release:     1,
		PayloadHash: "hash-v1",
	})
	if err != nil {
		t.Fatalf("Restore failed: %v", err)
	}

	if supHealthPolls.Load() < 3 {
		t.Error("promoted while supervisor was still booting")
	}
	if wakeRes.PodName != "octogee-warm-slot02" || wakeRes.PodUID != "uid-2" || wakeRes.CacheTier != "warm" {
		t.Fatalf("unexpected WakeResult: %+v", wakeRes)
	}
	if wakeRes.Origin != fmt.Sprintf("http://%s:%d", podIP, edgePort) {
		t.Fatalf("unexpected Origin: %q", wakeRes.Origin)
	}
	if boundInfo.ServiceAccountUID != "sa-slot2" || boundInfo.TurnSecretUID != "secret-slot2" || boundInfo.Release != 2 || boundInfo.ServiceAccountName != "octogee-slot-slot02" || boundInfo.PodName != "octogee-warm-slot02" || boundInfo.PodUID != "uid-2" || boundInfo.TurnCapabilityKeyID != turnKID || boundInfo.TurnCapabilityPublicKeyPEM != turnPub {
		t.Fatalf("unexpected PreBindHook info: %+v", boundInfo)
	}
	// PreBindHook MUST run BEFORE any claim call hits the pod.
	eventsMu.Lock()
	if len(events) < 3 || events[0] != "pre-bind" {
		t.Fatalf("expected pre-bind before claim calls, got event order: %v", events)
	}
	eventsMu.Unlock()

	if !edgeSigOK || !supSigOK {
		t.Fatalf("expected valid fleet signatures: edge=%v sup=%v", edgeSigOK, supSigOK)
	}
	if gotClaimEdgeReq["openclawGatewayToken"] != "secret-gw-token" || gotClaimEdgeReq["agentStoreDsn"] != "postgres://agent-store/alice" {
		t.Fatalf("unexpected claim-edge request: %+v", gotClaimEdgeReq)
	}
	if gotClaimReq["ownerUid"] != "uid-alice" || gotClaimReq["builderSlug"] != "alice" || gotClaimReq["mmInteractionsCallbackBaseUrl"] != "http://mm-cb/gw-alice" {
		t.Fatalf("unexpected claim request: %+v", gotClaimReq)
	}
	if !strings.Contains(fmt.Sprint(gotClaimReq["snapshotDownloadUrl"]), "homes/gw-alice/sleep-e6.tar.zst") {
		t.Fatalf("expected cold_upgrade to preserve snapshotDownloadUrl, got: %v", gotClaimReq["snapshotDownloadUrl"])
	}
	// Verify intermediate "claiming" patch sets app=octogee-gateway (unlocking
	// egress NetworkPolicies during pre-boot) while omitting gateway-instance
	// until final promotion to "claimed".
	if len(k8s.patchHistory) < 2 {
		t.Fatalf("expected 2 pod patches (claiming -> claimed), got %d: %+v", len(k8s.patchHistory), k8s.patchHistory)
	}
	if _, hasInstance := k8s.patchHistory[0]["gateway-instance"]; hasInstance || k8s.patchHistory[0]["app"] != "octogee-gateway" || k8s.patchHistory[0]["octogee.ai/claiming-instance"] != "gw-alice" || k8s.patchHistory[0]["octogee.ai/pool-state"] != "claiming" {
		t.Fatalf("intermediate patch must be pool-state=claiming with app=octogee-gateway, claiming-instance=gw-alice, and without gateway-instance, got %+v", k8s.patchHistory[0])
	}
	// Verify claimed pod labels were atomically patched.
	gotLabels := k8s.patchedLabels["octogee-warm-slot02"]
	if gotLabels["app"] != "octogee-gateway" || gotLabels["gateway-id"] != "gw-alice" || gotLabels["gateway-instance"] != "gw-alice" || gotLabels["gateway-class"] != "isolated" || gotLabels["tier"] != "s" || gotLabels["octogee.ai/pool-state"] != "claimed" {
		t.Fatalf("unexpected claimed labels: %+v", gotLabels)
	}
}

func TestWarmPoolGCSDriverDeleteSnapshot(t *testing.T) {
	k8s := newFakeWarmKubeClient()
	deletes := 0
	var deletedBucket, deletedPrefix string
	drv, err := NewWarmPoolGCSDriver(WarmPoolGCSConfig{
		Client: k8s,
		Bucket: "octogee-warm-homes",
		GCSDeleter: func(_ context.Context, bucket, prefix string) error {
			deletes++
			deletedBucket = bucket
			deletedPrefix = prefix
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewWarmPoolGCSDriver: %v", err)
	}
	if err := drv.DeleteSnapshot(context.Background(), GatewaySleepTarget{GatewayID: "gw-alice"}, SnapshotRef{
		Driver: WarmPoolGCSDriverName,
		ID:     "gs://other-bucket/homes/gw-alice/sleep-e4.tar.zst",
	}); err != nil {
		t.Fatalf("DeleteSnapshot failed: %v", err)
	}
	if deletedBucket != "other-bucket" || deletedPrefix != "homes/gw-alice/sleep-e4.tar.zst" {
		t.Fatalf("unexpected delete target: bucket=%q prefix=%q", deletedBucket, deletedPrefix)
	}
	for _, ref := range []string{"", "gs://other-bucket/homes/gw-alice/", "gs://other-bucket/homes/gw-bob/sleep-e4.tar.zst"} {
		if err := drv.DeleteSnapshot(t.Context(), GatewaySleepTarget{GatewayID: "gw-alice"}, SnapshotRef{Driver: WarmPoolGCSDriverName, ID: ref}); err == nil || deletes != 1 {
			t.Fatalf("unsafe deletion %q: calls=%d err=%v", ref, deletes, err)
		}
	}
	if err := drv.DeleteGatewayArchives(t.Context(), "gw-alice", ""); err != nil || deletedBucket != "octogee-warm-homes" || deletedPrefix != "homes/gw-alice/" {
		t.Fatalf("retirement bucket=%q prefix=%q err=%v", deletedBucket, deletedPrefix, err)
	}
}

func TestWarmPoolGCSDriverVerifyWarmWriter(t *testing.T) {
	k := newFakeWarmKubeClient()
	drv := &WarmPoolGCSDriver{client: k, edgePort: 3001}
	target := GatewaySleepTarget{Namespace: "gw-ns", GatewayID: "gw-alice"}
	expected := WakeResult{Origin: "http://10.0.0.9:3001", PodName: "octogee-warm-slot09", PodUID: "uid-9"}
	k.pods[expected.PodName] = makeWarmPod(expected.PodName, expected.PodUID, "20", "10.0.0.9", "slot09", "claimed", "gw", "edge")
	if err := drv.VerifyWarmWriter(t.Context(), target, expected); err != nil {
		t.Fatal(err)
	}
	k.pods["octogee-warm-slot10"] = makeWarmPod("octogee-warm-slot10", "uid-10", "21", "10.0.0.10", "slot10", "claimed", "gw", "edge")
	if err := drv.VerifyWarmWriter(t.Context(), target, expected); err == nil {
		t.Fatal("accepted a second writer")
	}
	delete(k.pods, "octogee-warm-slot10")
	k.pods[expected.PodName] = makeWarmPod(expected.PodName, "new-uid", "22", "10.0.0.9", "slot09", "claimed", "gw", "edge")
	if err := drv.VerifyWarmWriter(t.Context(), target, expected); err == nil {
		t.Fatal("accepted a replacement writer")
	}
}

func TestInspectGatewayWorkloadRecognizesClaimedBareWarmPod(t *testing.T) {
	k8s := newFakeWarmKubeClient()
	k8s.pods["octogee-warm-slot09"] = makeWarmPod("octogee-warm-slot09", "uid-9", "20", "10.0.0.9", "slot09", "claimed", "repo/gw:v2", "repo/edge:v2")

	status, err := InspectGatewayWorkload(context.Background(), k8s, "gw-ns", "gw-alice", 3001)
	if err != nil {
		t.Fatalf("InspectGatewayWorkload: %v", err)
	}
	if status.DeploymentExists {
		t.Fatal("expected DeploymentExists=false for bare warm pod")
	}
	if status.AmbiguousRollout {
		t.Fatal("expected bare claimed warm pod NOT to be flagged AmbiguousRollout")
	}
	if status.ActivePods != 1 || status.ActivePod == nil || status.ActivePod.Name != "octogee-warm-slot09" {
		t.Fatalf("expected ActivePod=octogee-warm-slot09, got active=%d pod=%+v", status.ActivePods, status.ActivePod)
	}
	if status.ReadyPod == nil || status.ReadyPod.Origin != "http://10.0.0.9:3001" {
		t.Fatalf("expected ReadyPod origin http://10.0.0.9:3001, got %+v", status.ReadyPod)
	}

	// Negative control: an unowned bare pod WITHOUT octogee.ai/pool-state=claimed must still be flagged ambiguous.
	k8s2 := newFakeWarmKubeClient()
	rogue := makeWarmPod("rogue-pod", "uid-rogue", "1", "10.0.0.99", "x", "claimed", "repo/gw:v2", "repo/edge:v2")
	delete(rogue.Metadata.Labels, "octogee.ai/pool-state")
	k8s2.pods["rogue-pod"] = rogue
	status2, err := InspectGatewayWorkload(context.Background(), k8s2, "gw-ns", "gw-alice", 3001)
	if err != nil {
		t.Fatalf("InspectGatewayWorkload(rogue): %v", err)
	}
	if !status2.AmbiguousRollout || status2.ReadyPod != nil || status2.ActivePod != nil {
		t.Fatalf("expected unowned pod without claimed label to be flagged AmbiguousRollout, got %+v", status2)
	}

	// Negative control: missing warm-slot label must be flagged ambiguous.
	k8s3 := newFakeWarmKubeClient()
	noSlot := makeWarmPod("rogue-no-slot", "uid-noslot", "1", "10.0.0.98", "", "claimed", "repo/gw:v2", "repo/edge:v2")
	delete(noSlot.Metadata.Labels, WarmSlotLabelKey)
	k8s3.pods["rogue-no-slot"] = noSlot
	status3, err := InspectGatewayWorkload(context.Background(), k8s3, "gw-ns", "gw-alice", 3001)
	if err != nil {
		t.Fatalf("InspectGatewayWorkload(noSlot): %v", err)
	}
	if !status3.AmbiguousRollout {
		t.Fatalf("expected ownerless pod without warm-slot label to be flagged AmbiguousRollout, got %+v", status3)
	}

	// Negative control: mismatched gateway-id must be rejected by isClaimedBareWarmPod.
	mismatch := makeWarmPod("octogee-warm-other", "uid-other", "1", "10.0.0.97", "slot99", "claimed", "repo/gw:v2", "repo/edge:v2")
	mismatch.Metadata.Labels["gateway-id"] = "gw-bob"
	if isClaimedBareWarmPod(mismatch, "gw-alice") {
		t.Fatal("isClaimedBareWarmPod must reject mismatched gateway-id")
	}
}

func TestWarmPoolGCSDriverPreBindFailureRollsBackPod(t *testing.T) {
	_, fleetPriv, _ := generateTestEd25519KeypairPEM(t)
	turnPub, turnPriv, turnKID := generateTestEd25519KeypairPEM(t)

	k8s := newFakeWarmKubeClient()
	k8s.pods["octogee-warm-slot03"] = makeWarmPod("octogee-warm-slot03", "uid-3", "11", "10.0.0.3", "slot03", "standby", "repo/gw:v2", "repo/edge:v2")
	k8s.secrets["gateway-turn-capability-slot-slot03"] = map[string]any{
		"metadata": map[string]any{"name": "gateway-turn-capability-slot-slot03", "uid": "uid-gateway-turn-capability-slot-slot03"},
		"data": map[string]any{
			"private-key": base64.StdEncoding.EncodeToString([]byte(turnPriv)),
			"public-key":  base64.StdEncoding.EncodeToString([]byte(turnPub)),
			"kid":         base64.StdEncoding.EncodeToString([]byte(turnKID)),
		},
	}

	drv, err := NewWarmPoolGCSDriver(WarmPoolGCSConfig{
		Client:                    k8s,
		Bucket:                    "octogee-warm-homes",
		FleetControllerPrivateKey: fleetPriv,
		PreBindHook: func(context.Context, WarmPodBindInfo) error {
			return errors.New("postgres unavailable")
		},
		PostFreezeHook: func(context.Context, string, string, string) error {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewWarmPoolGCSDriver: %v", err)
	}

	if _, err := drv.Restore(context.Background(), GatewaySleepTarget{
		GatewayID:    "gw-alice",
		Namespace:    "gw-ns",
		GatewayImage: "repo/gw:v2",
		EdgeImage:    "repo/edge:v2",
	}, SnapshotRef{}); err == nil {
		t.Fatal("expected Restore to fail when PreBindHook fails")
	}
	if len(k8s.pods) != 0 {
		t.Fatalf("expected claimed pod to be deleted on PreBindHook failure, remaining: %d", len(k8s.pods))
	}
}

func TestWarmPoolGCSDriverRejectsPreBindWithoutPostFreeze(t *testing.T) {
	k8s := newFakeWarmKubeClient()
	_, err := NewWarmPoolGCSDriver(WarmPoolGCSConfig{
		Client:      k8s,
		Bucket:      "octogee-warm-homes",
		PreBindHook: func(context.Context, WarmPodBindInfo) error { return nil },
	})
	if err == nil {
		t.Fatal("expected constructor error when PreBindHook is set without PostFreezeHook")
	}
}

func TestWarmPoolGCSDriverRestoreRejectsForeignArchivePrefix(t *testing.T) {
	k8s := newFakeWarmKubeClient()
	k8s.pods["octogee-warm-slot01"] = makeWarmPod("octogee-warm-slot01", "uid-1", "10", "10.0.0.1", "slot01", "standby", "repo/gw:v2", "repo/edge:v2")
	drv, err := NewWarmPoolGCSDriver(WarmPoolGCSConfig{
		Client: k8s,
		Bucket: "octogee-warm-homes",
	})
	if err != nil {
		t.Fatalf("NewWarmPoolGCSDriver: %v", err)
	}
	_, err = drv.Restore(context.Background(), GatewaySleepTarget{
		GatewayID:    "gw-alice",
		Namespace:    "gw-ns",
		GatewayImage: "repo/gw:v2",
		EdgeImage:    "repo/edge:v2",
	}, SnapshotRef{
		Driver: WarmPoolGCSDriverName,
		ID:     "gs://octogee-warm-homes/homes/gw-mallory/sleep-e1.tar.zst",
	})
	if err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("expected ownership rejection error, got %v", err)
	}
	if len(k8s.patchHistory) != 0 {
		t.Fatalf("foreign archive must be rejected before patching any standby pod, got %d patches", len(k8s.patchHistory))
	}
}

func TestWarmPoolGCSDriverFreezeResumesAfterPostFreezeFailure(t *testing.T) {
	_, fleetPriv, _ := generateTestEd25519KeypairPEM(t)
	var headCalls atomic.Int32
	var archiveCalls atomic.Int32
	httpClient := &http.Client{
		Transport: warmRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			if r.Method == http.MethodPost && r.URL.Path == "/internal/lifecycle/archive-home" {
				archiveCalls.Add(1)
				rec.Header().Set("Content-Type", "application/json")
				rec.WriteHeader(http.StatusOK)
				_, _ = rec.Write([]byte(`{"ok":true,"sizeBytes":12345,"sha256":"abc"}`))
				return rec.Result(), nil
			}
			if r.Method == http.MethodHead && strings.Contains(r.URL.Path, "homes/gw-alice/sleep-e9.tar.zst") {
				headCalls.Add(1)
				rec.Header().Set("Content-Length", "12345")
				rec.WriteHeader(http.StatusOK)
				return rec.Result(), nil
			}
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil
		}),
	}
	k8s := newFakeWarmKubeClient()
	k8s.pods["octogee-warm-slot09"] = makeWarmPod("octogee-warm-slot09", "uid-pod-9", "10", "10.0.0.9", "slot09", "claimed", "repo/gw:v1", "repo/edge:v1")

	var pfCalls atomic.Int32
	drv, err := NewWarmPoolGCSDriver(WarmPoolGCSConfig{
		Client:                    k8s,
		Bucket:                    "octogee-warm-homes",
		FleetControllerPrivateKey: fleetPriv,
		URLMinter:                 &stubSignedURLMinter{},
		HTTPClient:                httpClient,
		PostFreezeHook: func(context.Context, string, string, string) error {
			if pfCalls.Add(1) == 1 {
				return errors.New("transient db error")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewWarmPoolGCSDriver: %v", err)
	}
	target := GatewaySleepTarget{
		GatewayID:   "gw-alice",
		Namespace:   "gw-ns",
		PodName:     "octogee-warm-slot09",
		PodUID:      "uid-pod-9",
		Release:     2,
		PayloadHash: "hash-v2",
		SleepEpoch:  9,
	}
	if _, err := drv.Freeze(context.Background(), target); err == nil {
		t.Fatal("expected first Freeze to fail on transient postFreeze error")
	}
	if len(k8s.pods) != 0 {
		t.Fatal("expected pod already deleted after archive upload")
	}
	ref, err := drv.Freeze(context.Background(), target)
	if err != nil {
		t.Fatalf("second Freeze retry failed: %v", err)
	}
	if ref.ID != "gs://octogee-warm-homes/homes/gw-alice/sleep-e9.tar.zst" || ref.SizeBytes != 12345 {
		t.Fatalf("unexpected resumed SnapshotRef: %+v", ref)
	}
	if headCalls.Load() != 1 || archiveCalls.Load() != 1 || pfCalls.Load() != 2 {
		t.Fatalf("expected head=1 archive=1 postFreeze=2, got head=%d archive=%d pf=%d", headCalls.Load(), archiveCalls.Load(), pfCalls.Load())
	}
}

func TestWarmPoolGCSDriverArchiveUsesDedicatedTimeout(t *testing.T) {
	_, fleetPriv, _ := generateTestEd25519KeypairPEM(t)
	httpClient := &http.Client{
		Timeout: 25 * time.Millisecond,
		Transport: warmRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost && r.URL.Path == "/internal/lifecycle/archive-home" {
				select {
				case <-time.After(80 * time.Millisecond):
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				rec.WriteHeader(http.StatusOK)
				_, _ = rec.Write([]byte(`{"ok":true,"sizeBytes":42,"sha256":"xyz"}`))
				return rec.Result(), nil
			}
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil
		}),
	}
	k8s := newFakeWarmKubeClient()
	k8s.pods["octogee-warm-slot10"] = makeWarmPod("octogee-warm-slot10", "uid-pod-10", "10", "10.0.0.10", "slot10", "claimed", "repo/gw:v1", "repo/edge:v1")
	drv, err := NewWarmPoolGCSDriver(WarmPoolGCSConfig{
		Client:                    k8s,
		Bucket:                    "octogee-warm-homes",
		FleetControllerPrivateKey: fleetPriv,
		URLMinter:                 &stubSignedURLMinter{},
		HTTPClient:                httpClient,
		SignedURLTTL:              500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewWarmPoolGCSDriver: %v", err)
	}
	ref, err := drv.Freeze(context.Background(), GatewaySleepTarget{
		GatewayID:  "gw-alice",
		Namespace:  "gw-ns",
		PodName:    "octogee-warm-slot10",
		PodUID:     "uid-pod-10",
		SleepEpoch: 10,
	})
	if err != nil {
		t.Fatalf("slow archive-home should succeed past short health probe timeout, got: %v", err)
	}
	if ref.SizeBytes != 42 {
		t.Fatalf("unexpected sizeBytes: %d", ref.SizeBytes)
	}
}

func TestWarmPoolGCSDriverRestoreReusesClaimedPodWithoutClaimingSecond(t *testing.T) {
	const podIP = "10.0.0.55"
	httpClient := &http.Client{
		Transport: warmRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/health" {
				rec.WriteHeader(http.StatusOK)
				if r.URL.Port() == "3001" {
					_, _ = rec.Write([]byte(`{"status":"ok"}`))
				} else {
					_, _ = rec.Write([]byte(`{"status":"ready"}`))
				}
				return rec.Result(), nil
			}
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil
		}),
	}
	k8s := newFakeWarmKubeClient()
	k8s.pods["octogee-warm-bound1"] = makeWarmPod("octogee-warm-bound1", "uid-bound-1", "15", podIP, "bound1", "claimed", "repo/gw:v2", "repo/edge:v2")
	k8s.pods["octogee-warm-standby2"] = makeWarmPod("octogee-warm-standby2", "uid-standby-2", "16", "10.0.0.56", "standby2", "standby", "repo/gw:v2", "repo/edge:v2")

	drv, err := NewWarmPoolGCSDriver(WarmPoolGCSConfig{
		Client:     k8s,
		Bucket:     "octogee-warm-homes",
		HTTPClient: httpClient,
	})
	if err != nil {
		t.Fatalf("NewWarmPoolGCSDriver: %v", err)
	}
	res, err := drv.Restore(context.Background(), GatewaySleepTarget{
		GatewayID:    "gw-alice",
		RevisionID:   "gw-alice",
		Namespace:    "gw-ns",
		GatewayImage: "repo/gw:v2",
		EdgeImage:    "repo/edge:v2",
	}, SnapshotRef{})
	if err != nil {
		t.Fatalf("Restore reuse failed: %v", err)
	}
	if res.PodName != "octogee-warm-bound1" || res.PodUID != "uid-bound-1" {
		t.Fatalf("expected existing bound pod reused, got %+v", res)
	}
	if len(k8s.patchHistory) != 0 {
		t.Fatalf("must not claim second standby pod, got patches: %+v", k8s.patchHistory)
	}
	if k8s.pods["octogee-warm-standby2"].Metadata.Labels[WarmPoolStateLabelKey] != "standby" {
		t.Fatal("standby pod must remain untouched")
	}
}

func TestWarmPoolGCSDriverRollbackAbortsCredentialDeleteOnPodConflict(t *testing.T) {
	_, fleetPriv, _ := generateTestEd25519KeypairPEM(t)
	turnPub, turnPriv, turnKID := generateTestEd25519KeypairPEM(t)
	k8s := newFakeWarmKubeClient()
	k8s.pods["octogee-warm-slot04"] = makeWarmPod("octogee-warm-slot04", "uid-4", "11", "10.0.0.4", "slot04", "standby", "repo/gw:v2", "repo/edge:v2")
	k8s.conflictDelUID["octogee-warm-slot04"] = true
	k8s.serviceAccts["octogee-slot-slot04"] = map[string]any{"metadata": map[string]any{"name": "octogee-slot-slot04", "uid": "sa-uid-4"}}
	k8s.secrets["gateway-turn-capability-slot-slot04"] = map[string]any{
		"metadata": map[string]any{"name": "gateway-turn-capability-slot-slot04", "uid": "sec-uid-4"},
		"data": map[string]any{
			"private-key": base64.StdEncoding.EncodeToString([]byte(turnPriv)),
			"public-key":  base64.StdEncoding.EncodeToString([]byte(turnPub)),
			"kid":         base64.StdEncoding.EncodeToString([]byte(turnKID)),
		},
	}
	postFreezeCalled := false
	drv, err := NewWarmPoolGCSDriver(WarmPoolGCSConfig{
		Client:                    k8s,
		Bucket:                    "octogee-warm-homes",
		FleetControllerPrivateKey: fleetPriv,
		PreBindHook: func(context.Context, WarmPodBindInfo) error {
			return errors.New("pre-bind failed")
		},
		PostFreezeHook: func(context.Context, string, string, string) error {
			postFreezeCalled = true
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewWarmPoolGCSDriver: %v", err)
	}
	if _, err := drv.Restore(context.Background(), GatewaySleepTarget{
		GatewayID:    "gw-alice",
		Namespace:    "gw-ns",
		GatewayImage: "repo/gw:v2",
		EdgeImage:    "repo/edge:v2",
	}, SnapshotRef{}); err == nil {
		t.Fatal("expected Restore error")
	}
	if postFreezeCalled {
		t.Fatal("must not call postFreeze when pod delete returns 409 Conflict")
	}
	if len(k8s.serviceAccts) != 1 || len(k8s.secrets) != 1 {
		t.Fatalf("must preserve KSA and Secret when pod delete returns 409 Conflict, got sa=%d sec=%d", len(k8s.serviceAccts), len(k8s.secrets))
	}
}

func TestWarmPoolGCSDriverHasWarmHome(t *testing.T) {
	const ref = "gs://homes/homes/gw-a/sleep-e4.tar.zst"
	status, size := http.StatusOK, "641"
	client := &http.Client{Transport: warmRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodHead {
			t.Fatalf("unexpected request: %s", req.Method)
		}
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Length", size)
		rec.WriteHeader(status)
		return rec.Result(), nil
	})}
	drv, err := NewWarmPoolGCSDriver(WarmPoolGCSConfig{Client: newFakeWarmKubeClient(), Bucket: "homes", URLMinter: &stubSignedURLMinter{}, HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := drv.HasWarmHome(t.Context(), "gw-a", ref); err != nil || !ok {
		t.Fatalf("verified home unavailable: %v", err)
	}
	if ok, err := drv.HasWarmHome(t.Context(), "gw-b", ref); err == nil || ok {
		t.Fatal("accepted foreign archive")
	}
	size = "0"
	if ok, err := drv.HasWarmHome(t.Context(), "gw-a", ref); ok || err != nil {
		t.Fatalf("empty archive: %v %v", ok, err)
	}
	status = http.StatusServiceUnavailable
	if ok, err := drv.HasWarmHome(t.Context(), "gw-a", ref); ok || err == nil {
		t.Fatal("ignored transient HEAD failure")
	}
}

func TestWarmPoolGCSDriverDirectClaimAcceptsBooting(t *testing.T) {
	_, fleetPriv, _ := generateTestEd25519KeypairPEM(t)
	turnPub, turnPriv, turnKID := generateTestEd25519KeypairPEM(t)
	k8s := newFakeWarmKubeClient()
	const podIP = "10.42.0.99"
	k8s.pods["octogee-warm-slot09"] = makeWarmPod("octogee-warm-slot09", "uid-9", "19", podIP, "slot09", "standby", "repo/gw:v2", "repo/edge:v2")
	k8s.serviceAccts["octogee-slot-slot09"] = map[string]any{"metadata": map[string]any{"name": "octogee-slot-slot09", "uid": "sa-slot9"}}
	k8s.secrets["gateway-turn-capability-slot-slot09"] = map[string]any{
		"metadata": map[string]any{"name": "gateway-turn-capability-slot-slot09", "uid": "secret-slot9"},
		"data": map[string]any{
			"private-key": base64.StdEncoding.EncodeToString([]byte(turnPriv)),
			"public-key":  base64.StdEncoding.EncodeToString([]byte(turnPub)),
			"kid":         base64.StdEncoding.EncodeToString([]byte(turnKID)),
		},
	}
	k8s.secrets[kube.DefaultGatewayAuthSecretName("gw-direct")] = map[string]any{
		"metadata": map[string]any{"name": kube.DefaultGatewayAuthSecretName("gw-direct")},
		"data": map[string]any{
			"token":           base64.StdEncoding.EncodeToString([]byte("tok-direct")),
			"agent-store-dsn": base64.StdEncoding.EncodeToString([]byte("postgres://agent/direct")),
		},
	}

	var supClaimed atomic.Bool
	httpClient := &http.Client{
		Transport: warmRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch req.URL.Host + req.URL.Path {
			case podIP + ":3001/internal/lifecycle/claim-edge":
				rec.WriteHeader(http.StatusOK)
				_, _ = rec.Write([]byte(`{"ok":true}`))
			case podIP + ":3001/health":
				rec.WriteHeader(http.StatusOK)
				_, _ = rec.Write([]byte(`{"status":"ok"}`))
			case podIP + ":3003/internal/lifecycle/claim":
				supClaimed.Store(true)
				rec.WriteHeader(http.StatusOK)
				_, _ = rec.Write([]byte(`{"ok":true}`))
			case podIP + ":3003/health":
				rec.WriteHeader(http.StatusOK)
				if !supClaimed.Load() {
					_, _ = rec.Write([]byte(`{"status":"standby","warmStandby":true}`))
				} else {
					_, _ = rec.Write([]byte(`{"status":"booting"}`))
				}
			default:
				rec.WriteHeader(http.StatusNotFound)
			}
			return rec.Result(), nil
		}),
	}

	drv, err := NewWarmPoolGCSDriver(WarmPoolGCSConfig{
		Client:                    k8s,
		Bucket:                    "octogee-warm-homes",
		FleetControllerPrivateKey: fleetPriv,
		URLMinter:                 &stubSignedURLMinter{},
		HTTPClient:                httpClient,
		PollInterval:              time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewWarmPoolGCSDriver: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	res, err := drv.Restore(ctx, GatewaySleepTarget{
		GatewayID:    "gw-direct",
		RevisionID:   "gw-direct",
		OwnerUID:     "uid-direct",
		BuilderSlug:  "direct",
		Namespace:    "gw-ns",
		Release:      1,
		SleepEpoch:   0,
		WakeMode:     "cold_boot",
		GatewayImage: "repo/gw:v2",
		EdgeImage:    "repo/edge:v2",
	}, SnapshotRef{Driver: WarmPoolGCSDriverName})
	if err != nil {
		t.Fatalf("direct claim Restore failed while supervisor was booting: %v", err)
	}
	if res.PodName != "octogee-warm-slot09" || res.PodUID != "uid-9" {
		t.Fatalf("unexpected WakeResult: %+v", res)
	}
	if got := k8s.patchedLabels["octogee-warm-slot09"][WarmPoolStateLabelKey]; got != "claimed" {
		t.Fatalf("expected pod promoted to claimed, got %q", got)
	}
}
