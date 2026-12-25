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

func TestSharedGatewaySecretsEnsurerProjectsOnlySafeKeys(t *testing.T) {
	enc := func(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }
	sourceSecrets := map[string]map[string]string{
		"octogee-fleet-controller": {"private-key": enc("SUPER-SECRET-FLEET-PRIV"), "public-key": enc("fleet-pub")},
		"agent-control-router":     {"secret": enc("SUPER-SECRET-ROUTER-PRIV"), "public-key": enc("router-pub")},
		"byot-sync-internal":       {"secret": enc("SUPER-SECRET-BYOT-PRIV"), "public-key": enc("byot-pub")},
		"gateway-turn-capability":  {"public-key": enc("turn-pub"), "private-key": enc("turn-priv")},
	}
	written := map[string]map[string]any{}

	rt := stubRoundTripper(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			for name, data := range sourceSecrets {
				if r.URL.Path == "/api/v1/namespaces/octogee-test/secrets/"+name {
					rec.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(rec).Encode(map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": name, "namespace": "octogee-test"}, "data": data})
					return rec.Result(), nil
				}
			}
			rec.WriteHeader(http.StatusNotFound)
			_, _ = rec.Write([]byte(`{"message":"not found"}`))
			return rec.Result(), nil
		}
		if r.Method == http.MethodPatch {
			body, _ := io.ReadAll(r.Body)
			var doc map[string]any
			_ = json.Unmarshal(body, &doc)
			written[r.URL.Path] = doc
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
	ensurer := &SharedGatewaySecretsEnsurer{Client: NewClient("octogee-test", tr)}

	// Same namespace is a no-op.
	if err := ensurer.EnsureSharedGatewaySecrets(context.Background(), "octogee-test", "octogee-test"); err != nil {
		t.Fatalf("same-namespace EnsureSharedGatewaySecrets: %v", err)
	}
	if len(written) != 0 {
		t.Fatalf("expected zero writes for same namespace, got %v", written)
	}

	if err := ensurer.EnsureSharedGatewaySecrets(context.Background(), "octogee-test", "octogee-test-gateways"); err != nil {
		t.Fatalf("EnsureSharedGatewaySecrets: %v", err)
	}
	for name, wantKey := range map[string]string{
		"octogee-fleet-controller": "public-key",
		"agent-control-router":     "public-key",
		"byot-sync-internal":       "public-key",
		"gateway-turn-capability":  "private-key",
	} {
		path := "/api/v1/namespaces/octogee-test-gateways/secrets/" + name
		doc, ok := written[path]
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
}
