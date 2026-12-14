package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type blockerSource struct {
	kube.HTTPTransport
	objects map[string]string
}

func (s blockerSource) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if req.Method != "GET" {
		return nil, context.Canceled
	}
	if req.Path == "/api/v1/nodes" && req.Query["labelSelector"] != "kubernetes.io/arch=amd64" {
		return nil, context.Canceled
	}
	if strings.HasSuffix(req.Path, "/events") && req.Query["fieldSelector"] != "involvedObject.kind=PersistentVolumeClaim,involvedObject.name=octogee-gateway-gw-pod-data" {
		return nil, context.Canceled
	}
	body, ok := s.objects[req.Path]
	if !ok {
		return nil, context.Canceled
	}
	if body == "missing" {
		return &kube.HTTPResponse{Status: 404, Body: []byte("{}")}, nil
	}
	return &kube.HTTPResponse{Status: 200, Body: []byte(body)}, nil
}

func testPodBlockers(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	const id = "gw-pod"
	const base = "/api/v1/namespaces/ns/"
	const pvc = base + "persistentvolumeclaims/octogee-gateway-gw-pod-data"
	source := blockerSource{objects: map[string]string{pvc: `{"metadata":{"creationTimestamp":"2026-01-01T00:00:00Z","uid":"current"},"status":{"phase":"Pending"}}`, base + "events": `{"items":[{"type":"Warning","reason":"Old","message":"orphan","involvedObject":{"uid":"old"}},{"type":"Warning","reason":"BindFailed","message":"volume\n unavailable","involvedObject":{"uid":"current"}}]}`}}
	now := func() time.Time { return time.Date(2026, 1, 1, 0, 7, 0, 0, time.UTC) }
	client := kube.NewClient("ns", source)
	d := deploymentReconciler{k8s: client, cache: kube.NewFleetInformerCache(client, now), now: now, store: db, namespace: "ns"}
	pod := kube.K8sObject{Metadata: kube.ObjectMeta{Name: "isolated", Labels: map[string]string{"gateway-id": id, "gateway-instance": id}}}
	set := func() { d.cache.ApplyWatchEvent("Pod", kube.WatchEvent[kube.K8sObject]{Type: "ADDED", Object: pod}) }
	set()
	record := initialRegistry(id, 1)
	record["runtime"] = "cluster"
	if err := db.FleetRegistry.Create(ctx, record); err != nil {
		t.Fatal(err)
	}
	check := func(want string, fail bool) string {
		t.Helper()
		err := d.observePodBlockers(ctx)
		if (err != nil) != fail {
			t.Fatalf("observer: %v", err)
		}
		rt, e := db.FleetRegistry.Get(ctx, id)
		if e != nil || rt == nil || !strings.HasSuffix(textField(rt.LastError, "message"), want) || want == "" && rt.LastError["message"] != nil {
			t.Fatalf("want %s, got %v %v", want, rt, e)
		}
		return rt.Revision
	}
	rev := check("BindFailed: volume unavailable", false)
	delete(source.objects, base+"events")
	if rev != check("BindFailed: volume unavailable", true) {
		t.Fatal("unreadable observation cleared condition")
	}
	source.objects[base+"events"] = `{"items":[]}`
	check("pending for 7 minutes", false)
	pod.Status = map[string]any{"conditions": []any{map[string]any{"type": "PodScheduled", "status": "False", "reason": "Unschedulable", "message": "insufficient memory"}}}
	set()
	source.objects["/api/v1/nodes"] = `{"items":[]}`
	check("no amd64 node", false)
	source.objects["/api/v1/nodes"] = `{"items":[{}]}`
	check("insufficient memory", false)
	source.objects[pvc] = "missing"
	check("is missing", false)
	source.objects[pvc] = `{"status":{"phase":"Bound"}}`
	pod.Status = nil
	set()
	if check("", false) != check("", false) {
		t.Fatal("duplicate status write")
	}
}
