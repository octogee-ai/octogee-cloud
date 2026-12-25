package kube

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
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
	patchCount := map[string]int{}

	rt := stubRoundTripper(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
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
		}
		if r.Method == http.MethodPatch {
			body, _ := io.ReadAll(r.Body)
			var doc map[string]any
			_ = json.Unmarshal(body, &doc)
			projected[r.URL.Path] = doc
			patchCount[r.URL.Path]++
			rec.WriteHeader(http.StatusOK)
			_, _ = rec.Write([]byte(`{}`))
			return rec.Result(), nil
		}
		rec.WriteHeader(http.StatusMethodNotAllowed)
		return rec.Result(), nil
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
		"gateway-turn-capability":  "private-key",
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
		if name != "gateway-turn-capability" && (data["private-key"] != nil || data["secret"] != nil) {
			t.Fatalf("%s leaked control-plane private key into gateway namespace: %v", name, data)
		}
	}

	// Second call with unchanged source secrets performs zero PATCHes.
	clear(patchCount)
	if err := ensurer.EnsureSharedGatewaySecrets(context.Background(), "control-plane", "control-plane-gateways"); err != nil {
		t.Fatalf("steady EnsureSharedGatewaySecrets: %v", err)
	}
	if len(patchCount) != 0 {
		t.Fatalf("expected zero PATCHes when projected secrets are up to date, got %v", patchCount)
	}

	// Rotating a control-plane public key updates only the rotated projected secret.
	sourceSecrets["octogee-fleet-controller"]["public-key"] = enc("fleet-pub-v2")
	if err := ensurer.EnsureSharedGatewaySecrets(context.Background(), "control-plane", "control-plane-gateways"); err != nil {
		t.Fatalf("rotated EnsureSharedGatewaySecrets: %v", err)
	}
	rotatedPath := "/api/v1/namespaces/control-plane-gateways/secrets/octogee-fleet-controller"
	if len(patchCount) != 1 || patchCount[rotatedPath] != 1 {
		t.Fatalf("expected only rotated secret to be patched once, got %v", patchCount)
	}
	rotData, _ := projected[rotatedPath]["data"].(map[string]any)
	if rotData["public-key"] != enc("fleet-pub-v2") || len(rotData) != 1 {
		t.Fatalf("rotated secret data=%v, want only fleet-pub-v2", rotData)
	}
}
