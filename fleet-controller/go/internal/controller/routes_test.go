package controller

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type routeTransport struct {
	mockKubeTransport
	t                 *testing.T
	meta              map[string]any
	data              string
	writes, refreshes int
	conflict          bool
}

func (r *routeTransport) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	const base = "/api/v1/namespaces/fixture/"
	var obj map[string]any
	if len(req.Body) > 0 && json.Unmarshal(req.Body, &obj) != nil {
		r.t.Fatal("bad request")
	}
	meta := nestedMap(obj, "metadata")
	switch req.Method + " " + req.Path {
	case "GET " + base + "configmaps/routes":
		if r.meta == nil {
			return &kube.HTTPResponse{Status: 404}, nil
		}
	case "POST " + base + "configmaps":
		if r.meta != nil || meta["name"] != "routes" || meta["namespace"] != "fixture" {
			r.t.Fatal("wrong create")
		}
		r.meta = meta
	case "PATCH " + base + "configmaps/routes":
		if req.Headers["Content-Type"] != "application/merge-patch+json" || len(obj) != 2 || len(meta) != 1 || meta["resourceVersion"] != r.meta["resourceVersion"] || len(nestedMap(obj, "data")) != 1 {
			r.t.Fatal("unfenced or broad patch")
		}
		if r.conflict {
			return &kube.HTTPResponse{Status: 409}, nil
		}
	case "GET " + base + "pods":
		r.refreshes++
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"items":[]}`)}, nil
	default:
		r.t.Fatalf("unexpected %s %s", req.Method, req.Path)
	}
	if req.Method != "GET" {
		r.writes++
		r.data = textField(nestedMap(obj, "data"), "routes.json")
		r.meta["resourceVersion"] = "7"
	}
	raw, err := json.Marshal(map[string]any{"metadata": r.meta, "data": map[string]any{"routes.json": r.data, "unrelated": "keep"}})
	return &kube.HTTPResponse{Status: 200, Body: raw}, err
}

func TestVMRouteTransition(t *testing.T) {
	r := &routeTransport{t: t}
	d := deploymentReconciler{namespace: "fixture", k8s: kube.NewClient("fixture", r)}
	check := func(data string, writes int, fail bool) {
		t.Helper()
		err := d.writeVMRoutes(t.Context(), "routes", data)
		if (err != nil) != fail || r.writes != writes || r.refreshes != writes || (!fail && r.data != data) {
			t.Fatalf("err=%v writes=%d refreshes=%d", err, r.writes, r.refreshes)
		}
	}
	check("{}", 1, false)
	check("{}", 1, false)
	r.meta["managedFields"] = []any{map[string]any{"manager": "kubectl-client-side-apply"}}
	const routes = `{"fixture":"10.0.0.9"}`
	r.conflict = true
	check(routes, 1, true)
	r.conflict = false
	check(routes, 2, false)
	r.meta["deletionTimestamp"] = "pending"
	check("{}", 2, true)
	delete(r.meta, "deletionTimestamp")
	nestedMap(r.meta, "labels")["octogee.ai/controller"] = "other"
	check("{}", 2, true)
}
