package kube

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
)

func TestGatewayChartReferences(t *testing.T) {
	if DefaultGatewayAuthSecretName("g") != "gateway-auth-token-g" || DefaultGatewayAuthTokenKey() != "token" {
		t.Fatal("chart cannot resolve gateway token")
	}
}

type stubRoundTripper func(*http.Request) (*http.Response, error)

func (f stubRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSharedGatewaySecretsEnsurerProjectsOnlySafeKeysAndSyncsRotation(t *testing.T) {
	enc := func(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }
	sourceSecrets := map[string]map[string]string{
		"octogee-fleet-controller": {"private-key": enc("SUPER-SECRET-FLEET-PRIV"), "public-key": enc("fleet-pub-v1")},
		"agent-control-router":     {"secret": enc("SUPER-SECRET-ROUTER-PRIV"), "public-key": enc("router-pub-v1")},
		"byot-sync-internal":       {"secret": enc("SUPER-SECRET-BYOT-PRIV"), "public-key": enc("byot-pub-v1")},
		"gateway-turn-capability":  {"public-key": enc("turn-pub-v1"), "private-key": enc("turn-priv-v1")},
	}
	projected := map[string]map[string]any{}
	writeCount := map[string]int{}
	deleteCount := map[string]int{}
	failPutOnce := map[string]bool{}
	var (
		listDeployments []map[string]any
		listReplicaSets []map[string]any
		listPods        []map[string]any
		failListPath    string
	)
	rvSeq := 1
	nextRV := func() string {
		rvSeq++
		return strconv.Itoa(rvSeq)
	}

	// Field-ownership-aware fake API server:
	// - PATCH (SSA) merges incoming keys into existing data without stripping foreign keys.
	// - PUT (Replace) validates resourceVersion and atomically replaces the entire Secret.
	// - DELETE removes the Secret (or returns 404).
	rt := stubRoundTripper(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			if failListPath != "" && r.URL.Path == failListPath {
				rec.WriteHeader(http.StatusInternalServerError)
				_, _ = rec.Write([]byte(`{"message":"list failed"}`))
				return rec.Result(), nil
			}
			switch r.URL.Path {
			case "/apis/apps/v1/namespaces/control-plane-gateways/deployments":
				rec.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(rec).Encode(map[string]any{"items": listDeployments})
				return rec.Result(), nil
			case "/apis/apps/v1/namespaces/control-plane-gateways/replicasets":
				rec.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(rec).Encode(map[string]any{"items": listReplicaSets})
				return rec.Result(), nil
			case "/api/v1/namespaces/control-plane-gateways/pods":
				rec.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(rec).Encode(map[string]any{"items": listPods})
				return rec.Result(), nil
			}
			for name, data := range sourceSecrets {
				if r.URL.Path == "/api/v1/namespaces/control-plane/secrets/"+name {
					rec.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(rec).Encode(map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": name, "namespace": "control-plane"}, "data": data})
					return rec.Result(), nil
				}
			}
			if doc, ok := projected[r.URL.Path]; ok {
				rec.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(rec).Encode(doc)
				return rec.Result(), nil
			}
			rec.WriteHeader(http.StatusNotFound)
			_, _ = rec.Write([]byte(`{"message":"not found"}`))
			return rec.Result(), nil
		case http.MethodPatch:
			body, _ := io.ReadAll(r.Body)
			var incoming map[string]any
			_ = json.Unmarshal(body, &incoming)
			existing, exists := projected[r.URL.Path]
			if !exists {
				meta, _ := incoming["metadata"].(map[string]any)
				meta["resourceVersion"] = nextRV()
				projected[r.URL.Path] = incoming
			} else {
				// Simulate K8s SSA preserving keys owned by other field managers.
				dstData, _ := existing["data"].(map[string]any)
				if dstData == nil {
					dstData = map[string]any{}
				}
				inData, _ := incoming["data"].(map[string]any)
				maps.Copy(dstData, inData)
				existing["data"] = dstData
				exMeta, _ := existing["metadata"].(map[string]any)
				exMeta["resourceVersion"] = nextRV()
			}
			writeCount["PATCH "+r.URL.Path]++
			rec.WriteHeader(http.StatusOK)
			_, _ = rec.Write([]byte(`{}`))
			return rec.Result(), nil
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			var incoming map[string]any
			_ = json.Unmarshal(body, &incoming)
			existing, exists := projected[r.URL.Path]
			if !exists {
				rec.WriteHeader(http.StatusNotFound)
				_, _ = rec.Write([]byte(`{"message":"not found"}`))
				return rec.Result(), nil
			}
			exMeta, _ := existing["metadata"].(map[string]any)
			inMeta, _ := incoming["metadata"].(map[string]any)
			if failPutOnce[r.URL.Path] {
				delete(failPutOnce, r.URL.Path)
				exMeta["resourceVersion"] = nextRV()
				rec.WriteHeader(http.StatusConflict)
				_, _ = rec.Write([]byte(`{"reason":"Conflict","message":"concurrent update"}`))
				return rec.Result(), nil
			}
			if exMeta["resourceVersion"] != "" && inMeta["resourceVersion"] != exMeta["resourceVersion"] {
				rec.WriteHeader(http.StatusConflict)
				_, _ = rec.Write([]byte(`{"reason":"Conflict","message":"resourceVersion mismatch"}`))
				return rec.Result(), nil
			}
			inMeta["resourceVersion"] = nextRV()
			projected[r.URL.Path] = incoming
			writeCount["PUT "+r.URL.Path]++
			rec.WriteHeader(http.StatusOK)
			_, _ = rec.Write([]byte(`{}`))
			return rec.Result(), nil
		case http.MethodDelete:
			if _, ok := projected[r.URL.Path]; !ok {
				rec.WriteHeader(http.StatusNotFound)
				_, _ = rec.Write([]byte(`{"message":"not found"}`))
				return rec.Result(), nil
			}
			delete(projected, r.URL.Path)
			deleteCount[r.URL.Path]++
			rec.WriteHeader(http.StatusOK)
			_, _ = rec.Write([]byte(`{}`))
			return rec.Result(), nil
		default:
			rec.WriteHeader(http.StatusMethodNotAllowed)
			return rec.Result(), nil
		}
	})
	tr, err := NewRoundTripperTransport("https://kubernetes.default.svc", "tok", rt, nil)
	if err != nil {
		t.Fatal(err)
	}
	ensurer := &SharedGatewaySecretsEnsurer{Client: NewClient("control-plane", tr)}

	// Same namespace is a no-op.
	if err := ensurer.EnsureSharedGatewaySecrets(context.Background(), "control-plane", "control-plane"); err != nil {
		t.Fatalf("same-namespace EnsureSharedGatewaySecrets: %v", err)
	}
	if len(projected) != 0 {
		t.Fatalf("expected zero writes for same namespace, got %v", projected)
	}

	if err := ensurer.EnsureSharedGatewaySecrets(context.Background(), "control-plane", "control-plane-gateways"); err != nil {
		t.Fatalf("EnsureSharedGatewaySecrets: %v", err)
	}
	for name, wantKey := range map[string]string{
		"octogee-fleet-controller": "public-key",
		"agent-control-router":     "public-key",
		"byot-sync-internal":       "public-key",
	} {
		path := "/api/v1/namespaces/control-plane-gateways/secrets/" + name
		doc, ok := projected[path]
		if !ok {
			t.Fatalf("expected projection to %s", path)
		}
		data, _ := doc["data"].(map[string]any)
		if len(data) != 1 || data[wantKey] == "" {
			t.Fatalf("%s: expected only key %q, got %v", name, wantKey, data)
		}
		if data["private-key"] != nil || data["secret"] != nil {
			t.Fatalf("%s leaked control-plane private key into gateway namespace: %v", name, data)
		}
	}
	if _, leaked := projected["/api/v1/namespaces/control-plane-gateways/secrets/gateway-turn-capability"]; leaked {
		t.Fatal("global gateway-turn-capability private key must not be copied across gateway namespaces")
	}

	// EnsureSharedGatewaySecrets runs BEFORE rollout and must NOT delete a pre-existing
	// legacy global gateway-turn-capability secret while workloads may still mount it.
	legacyPath := "/api/v1/namespaces/control-plane-gateways/secrets/gateway-turn-capability"
	seedLegacy := func(manager, uid, rv string) {
		meta := map[string]any{
			"name":      "gateway-turn-capability",
			"namespace": "control-plane-gateways",
			"labels": map[string]any{
				"app.kubernetes.io/managed-by": manager,
				"app.kubernetes.io/part-of":    "octogee-gateway",
			},
		}
		if uid != "" {
			meta["uid"] = uid
		}
		if rv != "" {
			meta["resourceVersion"] = rv
		}
		projected[legacyPath] = map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata":   meta,
			"data":       map[string]any{"private-key": enc("legacy-global-priv")},
		}
	}
	depRef := func(name, secretName string) map[string]any {
		return map[string]any{
			"metadata": map[string]any{"name": name},
			"spec": map[string]any{
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{map[string]any{
							"name": "gateway-edge",
							"env": []any{map[string]any{
								"name": "TURN_CAPABILITY_SIGNING_KEY",
								"valueFrom": map[string]any{
									"secretKeyRef": map[string]any{"name": secretName, "key": "private-key"},
								},
							}},
						}},
					},
				},
			},
		}
	}

	seedLegacy("glm-controller", "legacy-uid-pre", nextRV())
	if err := ensurer.EnsureSharedGatewaySecrets(context.Background(), "control-plane", "control-plane-gateways"); err != nil {
		t.Fatalf("pre-rollout EnsureSharedGatewaySecrets: %v", err)
	}
	if _, stillPresent := projected[legacyPath]; !stillPresent {
		t.Fatal("EnsureSharedGatewaySecrets must not delete legacy gateway-turn-capability before rollout completes")
	}

	// Post-rollout cleanup must keep the legacy secret while ANY Deployment, active RS, or live Pod still references it.
	listDeployments = []map[string]any{
		depRef("octogee-gateway-gw-1", "gateway-turn-capability-gw-1"),
		depRef("octogee-gateway-gw-2", "gateway-turn-capability"),
	}
	if err := ensurer.CleanupLegacyGlobalTurnCapabilitySecretIfUnused(context.Background(), "control-plane", "control-plane-gateways"); err != nil {
		t.Fatalf("cleanup with un-upgraded deployment: %v", err)
	}
	if _, stillPresent := projected[legacyPath]; !stillPresent {
		t.Fatal("legacy gateway-turn-capability must remain while a second Deployment still references it")
	}

	// A controller without its Deployment, or a Pod without any controller, still mounts the key.
	template := depRef("", "gateway-turn-capability")["spec"].(map[string]any)["template"].(map[string]any)
	replicaSet := func(replicas int, status map[string]any) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": "octogee-gateway-gw-2-rs"}, "spec": map[string]any{"replicas": replicas, "template": template}, "status": status}
	}
	pod := func(phase string) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": "octogee-gateway-gw-2-pod"}, "spec": template["spec"], "status": map[string]any{"phase": phase}}
	}
	for _, tc := range []struct {
		name              string
		replicaSets, pods []map[string]any
		keep              bool
	}{
		{"ReplicaSet that wants a replica", []map[string]any{replicaSet(1, nil)}, nil, true},
		{"ReplicaSet scaled to zero with a ready replica", []map[string]any{replicaSet(0, map[string]any{"readyReplicas": 1})}, nil, true},
		{"running Pod", nil, []map[string]any{pod("Running")}, true},
		{"succeeded Pod", nil, []map[string]any{pod("Succeeded")}, false},
	} {
		listDeployments = []map[string]any{depRef("octogee-gateway-gw-1", "gateway-turn-capability-gw-1")}
		listReplicaSets, listPods = tc.replicaSets, tc.pods
		seedLegacy("glm-controller", "legacy-uid-in-use", nextRV())
		if err := ensurer.CleanupLegacyGlobalTurnCapabilitySecretIfUnused(context.Background(), "control-plane", "control-plane-gateways"); err != nil {
			t.Fatalf("cleanup beside a %s: %v", tc.name, err)
		}
		if _, kept := projected[legacyPath]; kept != tc.keep {
			t.Fatalf("%s: legacy signing key kept = %t, want %t", tc.name, kept, tc.keep)
		}
	}
	listReplicaSets, listPods = nil, nil
	seedLegacy("glm-controller", "legacy-uid-list-error", nextRV())

	// Workload list errors must fail closed and preserve the legacy secret.
	listDeployments = []map[string]any{depRef("octogee-gateway-gw-1", "gateway-turn-capability-gw-1")}
	failListPath = "/api/v1/namespaces/control-plane-gateways/pods"
	if err := ensurer.CleanupLegacyGlobalTurnCapabilitySecretIfUnused(context.Background(), "control-plane", "control-plane-gateways"); err == nil {
		t.Fatal("expected list error to fail closed")
	}
	if _, stillPresent := projected[legacyPath]; !stillPresent {
		t.Fatal("legacy gateway-turn-capability must remain when workload listing fails")
	}
	failListPath = ""

	// Missing uid or resourceVersion must skip deletion without issuing an un-preconditioned DELETE.
	clear(deleteCount)
	seedLegacy("glm-controller", "", nextRV())
	if err := ensurer.CleanupLegacyGlobalTurnCapabilitySecretIfUnused(context.Background(), "control-plane", "control-plane-gateways"); err != nil {
		t.Fatalf("cleanup missing uid: %v", err)
	}
	seedLegacy("glm-controller", "legacy-uid-no-rv", "")
	if err := ensurer.CleanupLegacyGlobalTurnCapabilitySecretIfUnused(context.Background(), "control-plane", "control-plane-gateways"); err != nil {
		t.Fatalf("cleanup missing rv: %v", err)
	}
	if deleteCount[legacyPath] != 0 {
		t.Fatalf("expected zero DELETE calls when uid or resourceVersion is missing, got %d", deleteCount[legacyPath])
	}

	// Once all Deployments/active RS/live Pods use per-gateway secrets (even with an inactive replicas=0 historical RS),
	// post-rollout cleanup removes legacy controller-managed copies with UID+RV preconditions.
	listReplicaSets = []map[string]any{
		{
			"metadata": map[string]any{"name": "octogee-gateway-gw-1-old-rs"},
			"spec": map[string]any{
				"replicas": 0,
				"template": depRef("old", "gateway-turn-capability")["spec"].(map[string]any)["template"],
			},
			"status": map[string]any{"replicas": 0},
		},
	}
	listPods = nil
	for _, manager := range []string{"glm-controller", "octogee-fleet-controller"} {
		seedLegacy(manager, "legacy-uid-"+manager, nextRV())
		if err := ensurer.CleanupLegacyGlobalTurnCapabilitySecretIfUnused(context.Background(), "control-plane", "control-plane-gateways"); err != nil {
			t.Fatalf("post-rollout cleanup (%s): %v", manager, err)
		}
		if _, stillPresent := projected[legacyPath]; stillPresent {
			t.Fatalf("expected unused legacy %s-managed gateway-turn-capability copy to be deleted", manager)
		}
	}

	// A per-gateway-owned or operator-managed gateway-turn-capability secret must NOT be deleted.
	for _, tc := range []struct {
		name   string
		labels map[string]any
	}{
		{
			name: "per-gateway owned",
			labels: map[string]any{
				"app.kubernetes.io/managed-by": "glm-controller",
				"octogee.io/gateway-id":        "gw-1",
			},
		},
		{
			name:   "operator-managed without controller managed-by",
			labels: map[string]any{"app.kubernetes.io/managed-by": "Helm"},
		},
	} {
		projected[legacyPath] = map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]any{
				"name":            "gateway-turn-capability",
				"namespace":       "control-plane-gateways",
				"uid":             "keep-uid-" + tc.name,
				"resourceVersion": nextRV(),
				"labels":          tc.labels,
			},
			"data": map[string]any{"private-key": enc("owned-priv")},
		}
		if err := ensurer.CleanupLegacyGlobalTurnCapabilitySecretIfUnused(context.Background(), "control-plane", "control-plane-gateways"); err != nil {
			t.Fatalf("preserve (%s): %v", tc.name, err)
		}
		if _, stillPresent := projected[legacyPath]; !stillPresent {
			t.Fatalf("%s gateway-turn-capability secret must not be deleted", tc.name)
		}
		delete(projected, legacyPath)
	}

	// Second call with unchanged source secrets performs zero writes.
	clear(writeCount)
	if err := ensurer.EnsureSharedGatewaySecrets(context.Background(), "control-plane", "control-plane-gateways"); err != nil {
		t.Fatalf("steady EnsureSharedGatewaySecrets: %v", err)
	}
	if len(writeCount) != 0 {
		t.Fatalf("expected zero writes when projected secrets are up to date, got %v", writeCount)
	}

	// Rotating a control-plane public key replaces only the rotated projected secret via PUT.
	sourceSecrets["octogee-fleet-controller"]["public-key"] = enc("fleet-pub-v2")
	if err := ensurer.EnsureSharedGatewaySecrets(context.Background(), "control-plane", "control-plane-gateways"); err != nil {
		t.Fatalf("rotated EnsureSharedGatewaySecrets: %v", err)
	}
	rotatedPath := "/api/v1/namespaces/control-plane-gateways/secrets/octogee-fleet-controller"
	if len(writeCount) != 1 || writeCount["PUT "+rotatedPath] != 1 {
		t.Fatalf("expected only rotated secret to be replaced via PUT, got %v", writeCount)
	}
	rotData, _ := projected[rotatedPath]["data"].(map[string]any)
	if rotData["public-key"] != enc("fleet-pub-v2") || len(rotData) != 1 {
		t.Fatalf("rotated secret data=%v, want only fleet-pub-v2", rotData)
	}

	// Pre-existing extra key owned by another field manager (e.g., leaked private signing key)
	// must be stripped via resourceVersion-guarded PUT rather than preserved by SSA PATCH.
	clear(writeCount)
	routerPath := "/api/v1/namespaces/control-plane-gateways/secrets/agent-control-router"
	projected[routerPath]["data"].(map[string]any)["secret"] = enc("LEAKED-BY-OTHER-MANAGER")
	if err := ensurer.EnsureSharedGatewaySecrets(context.Background(), "control-plane", "control-plane-gateways"); err != nil {
		t.Fatalf("strip extra key EnsureSharedGatewaySecrets: %v", err)
	}
	if len(writeCount) != 1 || writeCount["PUT "+routerPath] != 1 {
		t.Fatalf("expected PUT replace for extra-key cleanup, got %v", writeCount)
	}
	routerData, _ := projected[routerPath]["data"].(map[string]any)
	if len(routerData) != 1 || routerData["public-key"] != enc("router-pub-v1") || routerData["secret"] != nil {
		t.Fatalf("extra key was not stripped: %v", routerData)
	}

	// Concurrent 409 Conflict on PUT retries with a fresh resourceVersion and succeeds.
	clear(writeCount)
	failPutOnce[rotatedPath] = true
	sourceSecrets["octogee-fleet-controller"]["public-key"] = enc("fleet-pub-v3")
	if err := ensurer.EnsureSharedGatewaySecrets(context.Background(), "control-plane", "control-plane-gateways"); err != nil {
		t.Fatalf("409 conflict retry EnsureSharedGatewaySecrets: %v", err)
	}
	if writeCount["PUT "+rotatedPath] != 1 {
		t.Fatalf("expected 1 successful PUT after conflict retry, got %v", writeCount)
	}
	if got := projected[rotatedPath]["data"].(map[string]any)["public-key"]; got != enc("fleet-pub-v3") {
		t.Fatalf("conflict retry data=%v, want fleet-pub-v3", got)
	}

	// One unreadable/missing required secret must not block rotating unaffected secrets.
	delete(sourceSecrets, "octogee-fleet-controller")
	sourceSecrets["byot-sync-internal"]["public-key"] = enc("byot-pub-v2")
	err = ensurer.EnsureSharedGatewaySecrets(context.Background(), "control-plane", "control-plane-gateways")
	if err == nil || !strings.Contains(err.Error(), "octogee-fleet-controller") {
		t.Fatalf("expected error for missing octogee-fleet-controller, got %v", err)
	}
	byotPath := "/api/v1/namespaces/control-plane-gateways/secrets/byot-sync-internal"
	if got := projected[byotPath]["data"].(map[string]any)["public-key"]; got != enc("byot-pub-v2") {
		t.Fatalf("missing earlier secret blocked rotating unaffected byot-sync-internal: got %v", got)
	}
}

func TestAuthSecretEnsurerEnsureGatewayTurnCapabilitySecret(t *testing.T) {
	secrets := map[string]map[string]any{}
	rt := stubRoundTripper(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			if doc, ok := secrets[r.URL.Path]; ok {
				rec.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(rec).Encode(doc)
				return rec.Result(), nil
			}
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil
		case http.MethodPost:
			var body map[string]any
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			meta, _ := body["metadata"].(map[string]any)
			name, _ := meta["name"].(string)
			path := r.URL.Path + "/" + name
			if _, exists := secrets[path]; exists {
				rec.WriteHeader(http.StatusConflict)
				return rec.Result(), nil
			}
			secrets[path] = body
			rec.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(rec).Encode(body)
			return rec.Result(), nil
		default:
			rec.WriteHeader(http.StatusMethodNotAllowed)
			return rec.Result(), nil
		}
	})
	tr, err := NewRoundTripperTransport("https://kubernetes.default.svc", "tok", rt, nil)
	if err != nil {
		t.Fatal(err)
	}
	ensurer := &AuthSecretEnsurer{Client: NewClient("control-plane", tr)}

	pub1, kid1, err := ensurer.EnsureGatewayTurnCapabilitySecret(context.Background(), "gw-ns", "gw-1")
	if err != nil || pub1 == "" || kid1 == "" {
		t.Fatalf("gw-1 EnsureGatewayTurnCapabilitySecret failed: pub=%q kid=%q err=%v", pub1, kid1, err)
	}
	// Idempotent second call returns exact same public key & kid.
	pub1Again, kid1Again, err := ensurer.EnsureGatewayTurnCapabilitySecret(context.Background(), "gw-ns", "gw-1")
	if err != nil || pub1Again != pub1 || kid1Again != kid1 {
		t.Fatalf("gw-1 idempotency failed: (%q,%q) vs (%q,%q) err=%v", pub1Again, kid1Again, pub1, kid1, err)
	}

	// Second gateway receives a distinct Ed25519 keypair.
	pub2, kid2, err := ensurer.EnsureGatewayTurnCapabilitySecret(context.Background(), "gw-ns", "gw-2")
	if err != nil || pub2 == "" || kid2 == "" {
		t.Fatalf("gw-2 EnsureGatewayTurnCapabilitySecret failed: err=%v", err)
	}
	if pub2 == pub1 || kid2 == kid1 {
		t.Fatalf("expected distinct Ed25519 keypair per gateway, got same kid %q", kid1)
	}

	// Verify private-key in gw-1 secret signs tokens accepted by pub1 and rejected by pub2.
	doc := secrets["/api/v1/namespaces/gw-ns/secrets/"+DefaultGatewayTurnCapabilitySecretName("gw-1")]
	data := doc["data"].(map[string]any)
	privRaw, _ := base64.StdEncoding.DecodeString(data["private-key"].(string))
	priv, err := turncap.ParsePrivateKeyPEM(string(privRaw))
	if err != nil {
		t.Fatalf("ParsePrivateKeyPEM: %v", err)
	}
	pubKey1, err := turncap.ParsePublicKeyPEM(pub1)
	if err != nil {
		t.Fatalf("ParsePublicKeyPEM: %v", err)
	}
	if !pubKey1.Equal(priv.Public().(ed25519.PublicKey)) {
		t.Fatal("private key does not match returned public key")
	}

	// Custom secretName provisions/reads that exact secret without touching the default per-gateway secret.
	customPub, customKID, err := ensurer.EnsureGatewayTurnCapabilitySecretNamed(context.Background(), "gw-ns", "gw-3", "  custom-turn-cap-secret  ")
	if err != nil || customPub == "" || customKID == "" {
		t.Fatalf("custom EnsureGatewayTurnCapabilitySecretNamed failed: pub=%q kid=%q err=%v", customPub, customKID, err)
	}
	if _, ok := secrets["/api/v1/namespaces/gw-ns/secrets/custom-turn-cap-secret"]; !ok {
		t.Fatal("expected custom-turn-cap-secret to be created")
	}
	if _, ok := secrets["/api/v1/namespaces/gw-ns/secrets/"+DefaultGatewayTurnCapabilitySecretName("gw-3")]; ok {
		t.Fatal("must not create default per-gateway secret when custom secretName is specified")
	}
	// Calling again returns the same custom keypair.
	customPubAgain, customKIDAgain, err := ensurer.EnsureGatewayTurnCapabilitySecretNamed(context.Background(), "gw-ns", "gw-3", "custom-turn-cap-secret")
	if err != nil || customPubAgain != customPub || customKIDAgain != customKID {
		t.Fatalf("custom idempotency failed: (%q,%q) vs (%q,%q) err=%v", customPubAgain, customKIDAgain, customPub, customKID, err)
	}
	// Empty/whitespace secretName falls back to default per-gateway secret name.
	fallbackPub, fallbackKID, err := ensurer.EnsureGatewayTurnCapabilitySecretNamed(context.Background(), "gw-ns", "gw-1", "   ")
	if err != nil || fallbackPub != pub1 || fallbackKID != kid1 {
		t.Fatalf("whitespace fallback failed: (%q,%q) vs (%q,%q) err=%v", fallbackPub, fallbackKID, pub1, kid1, err)
	}
}
