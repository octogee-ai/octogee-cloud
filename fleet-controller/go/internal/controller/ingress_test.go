package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type ingressTransport struct {
	mockKubeTransport
	routes string
	live   map[string]any
	writes int
}

func (i *ingressTransport) Request(_ context.Context, r kube.HTTPRequest) (*kube.HTTPResponse, error) {
	var out any
	switch r.Path {
	case "/api/v1/namespaces/fixture/configmaps/table":
		if i.routes == "" {
			return &kube.HTTPResponse{Status: 404}, nil
		}
		out = map[string]any{"data": map[string]any{"routes.json": i.routes}}
	case "/apis/networking.k8s.io/v1/namespaces/fixture/ingresses/edge":
		if i.live == nil {
			return &kube.HTTPResponse{Status: 404}, nil
		}
		if r.Method == "PATCH" {
			var obj map[string]any
			if json.Unmarshal(r.Body, &obj) != nil || nestedMap(obj, "metadata")["resourceVersion"] != "7" || len(nestedMap(obj, "spec")) != 1 || r.Query["fieldManager"] != "cowboy-fleet-ingress" || r.Query["force"] != "true" {
				return nil, errors.New("ingress field ownership changed")
			}
			i.writes++
			nestedMap(i.live, "metadata")["managedFields"] = []any{map[string]any{"manager": r.Query["fieldManager"], "operation": "Apply"}}
			nestedMap(i.live, "spec")["rules"] = nestedMap(obj, "spec")["rules"]
		}
		out = i.live
	default:
		return nil, errors.New("unexpected Kubernetes resource")
	}
	raw, err := json.Marshal(out)
	return &kube.HTTPResponse{Status: 200, Body: raw}, err
}
func TestEdgeRoutes(t *testing.T) {
	i := &ingressTransport{}
	d := deploymentReconciler{namespace: "fixture", k8s: kube.NewClient("fixture", i), env: map[string]string{"EDGE_ROUTES_CONFIGMAP": "table", "GATEWAY_EDGE_INGRESS_NAME": "edge"}}
	probe := func(fail bool, writes int) {
		t.Helper()
		err := d.syncEdgeIngress(t.Context())
		if (err != nil) != fail || i.writes != writes {
			t.Fatalf("sync error %v writes %d", err, i.writes)
		}
	}
	probe(false, 0)
	for _, bad := range []string{"broken", "[]", `[{"host":"example.test","http":{"paths":[{}]}}]`} {
		i.routes = bad
		probe(true, 0)
	}
	i.routes = `[{"host":"example.test","http":{"paths":[{"path":"/api/*","pathType":"ImplementationSpecific","backend":{"service":{"name":"octogee-api","port":{"number":3001}}}}]}}]`
	probe(false, 0)
	i.live = map[string]any{"metadata": map[string]any{"name": "edge", "resourceVersion": "7"}, "spec": map[string]any{"tls": []any{}}}
	probe(false, 1)
	probe(false, 1)
	delete(nestedMap(i.live, "metadata"), "managedFields")
	probe(false, 2)
	nestedMap(i.live, "spec")["rules"] = []any{}
	probe(false, 3)
}
