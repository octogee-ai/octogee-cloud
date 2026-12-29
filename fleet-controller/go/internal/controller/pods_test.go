package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type sharedTopologyTransport struct {
	dep        *kube.K8sObject
	rss        []kube.K8sObject
	pods       []kube.K8sObject
	rsContinue string
}

func (s *sharedTopologyTransport) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if req.Method != http.MethodGet {
		return nil, context.Canceled
	}
	encode := func(v any) (*kube.HTTPResponse, error) {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return &kube.HTTPResponse{Status: http.StatusOK, Body: b}, nil
	}
	if s.dep != nil && req.Path == "/apis/apps/v1/namespaces/ns/deployments/"+s.dep.Metadata.Name {
		return encode(s.dep)
	}
	switch req.Path {
	case "/apis/apps/v1/namespaces/ns/deployments":
		var items []kube.K8sObject
		if s.dep != nil {
			items = []kube.K8sObject{*s.dep}
		}
		return encode(kube.K8sList[kube.K8sObject]{Items: items})
	case "/apis/apps/v1/namespaces/ns/replicasets":
		list := kube.K8sList[kube.K8sObject]{Items: s.rss}
		list.Metadata.Continue = s.rsContinue
		return encode(list)
	case "/api/v1/namespaces/ns/pods":
		return encode(kube.K8sList[kube.K8sObject]{Items: s.pods})
	case "/api/v1/namespaces/ns/secrets":
		return encode(kube.K8sList[kube.K8sObject]{})
	case "/api/v1/nodes":
		return encode(kube.K8sList[kube.K8sObject]{})
	default:
		return &kube.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{}`)}, nil
	}
}

func boolPtr(v bool) *bool { return &v }

func sharedFixtureDeployment(gw, uid, rev string, gen, obsGen int64) kube.K8sObject {
	return kube.K8sObject{
		Metadata: kube.ObjectMeta{
			Name:        "octogee-gateway-" + gw,
			Namespace:   "ns",
			UID:         uid,
			Generation:  gen,
			Annotations: map[string]string{"deployment.kubernetes.io/revision": rev},
		},
		Spec: map[string]any{
			"replicas": 1,
			"strategy": map[string]any{
				"type": "RollingUpdate",
				"rollingUpdate": map[string]any{
					"maxSurge":       1,
					"maxUnavailable": 0,
				},
			},
		},
		Status: map[string]any{
			"observedGeneration": obsGen,
		},
	}
}

func sharedFixtureRS(gw, name, uid, depUID, rev, hash string) kube.K8sObject {
	return kube.K8sObject{
		Metadata: kube.ObjectMeta{
			Name:        name,
			Namespace:   "ns",
			UID:         uid,
			Labels:      map[string]string{"app": "octogee-gateway", "gateway-id": gw, "pod-template-hash": hash},
			Annotations: map[string]string{"deployment.kubernetes.io/revision": rev},
			OwnerReferences: []kube.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "Deployment",
				Name:       "octogee-gateway-" + gw,
				UID:        depUID,
				Controller: boolPtr(true),
			}},
		},
		Spec: map[string]any{"replicas": 1},
	}
}

func sharedFixturePod(gw, name, uid, podIP, rsName, rsUID, hash, tag, edgeTag string, ready bool) kube.K8sObject {
	readyStatus := "False"
	if ready {
		readyStatus = "True"
	}
	return kube.K8sObject{
		Metadata: kube.ObjectMeta{
			Name:      name,
			Namespace: "ns",
			UID:       uid,
			Labels:    map[string]string{"app": "octogee-gateway", "gateway-id": gw, "pod-template-hash": hash},
			OwnerReferences: []kube.OwnerReference{{
				APIVersion: "apps/v1",
				Kind:       "ReplicaSet",
				Name:       rsName,
				UID:        rsUID,
				Controller: boolPtr(true),
			}},
		},
		Spec: map[string]any{
			"containers": []any{
				map[string]any{"name": "gateway", "image": "reg/octogee-gateway:" + tag},
				map[string]any{"name": "gateway-edge", "image": "reg/gateway-edge:" + edgeTag},
			},
		},
		Status: map[string]any{
			"phase":      "Running",
			"podIP":      podIP,
			"conditions": []any{map[string]any{"type": "Ready", "status": readyStatus}},
			"containerStatuses": []any{
				map[string]any{
					"name":    "gateway",
					"imageID": "reg/octogee-gateway@" + strings.Split(tag, "@")[1],
					"state":   map[string]any{"running": map[string]any{}},
				},
				map[string]any{
					"name":    "gateway-edge",
					"imageID": "reg/gateway-edge@" + strings.Split(edgeTag, "@")[1],
					"state":   map[string]any{"running": map[string]any{}},
				},
			},
		},
	}
}

func TestCurrentSharedTargetPodAndSelection(t *testing.T) {
	const gw = "shared-a"
	tag := "876d077-oc2026.12.16@sha256:" + strings.Repeat("1", 64)
	oldTag := "765c000-oc2026.12.15@sha256:" + strings.Repeat("2", 64)
	edgeTag := "876d077@sha256:" + strings.Repeat("3", 64)
	oldEdgeTag := "765c000@sha256:" + strings.Repeat("4", 64)
	image := "reg/octogee-gateway:" + tag
	edgeImage := "reg/gateway-edge:" + edgeTag

	dep := sharedFixtureDeployment(gw, "dep-uid", "2", 2, 2)
	rs1 := sharedFixtureRS(gw, "rs-1", "rs-1-uid", "dep-uid", "1", "hash-1")
	rs2 := sharedFixtureRS(gw, "rs-2", "rs-2-uid", "dep-uid", "2", "hash-2")
	pod1Unready := sharedFixturePod(gw, "pod-1", "uid-1", "10.0.0.1", "rs-1", "rs-1-uid", "hash-1", tag, edgeTag, false)
	pod2Unready := sharedFixturePod(gw, "pod-2", "uid-2", "10.0.0.2", "rs-2", "rs-2-uid", "hash-2", tag, edgeTag, false)
	pod1OldImgUnready := sharedFixturePod(gw, "pod-1", "uid-1", "10.0.0.1", "rs-1", "rs-1-uid", "hash-1", oldTag, oldEdgeTag, false)
	pod1Ready := sharedFixturePod(gw, "pod-1", "uid-1", "10.0.0.1", "rs-1", "rs-1-uid", "hash-1", tag, edgeTag, true)
	pod2Ready := sharedFixturePod(gw, "pod-2", "uid-2", "10.0.0.2", "rs-2", "rs-2-uid", "hash-2", tag, edgeTag, true)

	tr := &sharedTopologyTransport{dep: &dep, rss: []kube.K8sObject{rs1, rs2}, pods: []kube.K8sObject{pod1Unready, pod2Unready}}
	k8s := kube.NewClient("ns", tr)
	cache := kube.NewFleetInformerCache(k8s, time.Now)
	if err := cache.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	d := &deploymentReconciler{
		namespace: "ns",
		k8s:       k8s,
		cache:     cache,
		surge:     &surge.SurgeRuntimeClient{},
		now:       time.Now,
	}

	// PROD deadlock: two unready pods with identical target images across rev-1 and rev-2 RSes.
	pods := []kube.K8sObject{pod1Unready, pod2Unready}
	observed, err := observeSurgePods(gw, pods)
	if err != nil {
		t.Fatal(err)
	}
	currentUID, err := d.currentSharedTargetPod(t.Context(), gw, pods)
	if err != nil || currentUID != "uid-2" {
		t.Fatalf("expected uid-2, got %q err=%v", currentUID, err)
	}
	source, target, err := selectSharedSurgePods(observed, currentUID, image, edgeImage)
	if err != nil || source != nil || target == nil || target.UID != "uid-2" {
		t.Fatalf("expected sourceless handoff to rev-2 pod uid-2, got source=%v target=%v err=%v", source, target, err)
	}

	// Superseded unready rev-1 pod with older image does not block rev-2 standby selection.
	stalePair, err := observeSurgePods(gw, []kube.K8sObject{pod1OldImgUnready, pod2Unready})
	if err != nil {
		t.Fatal(err)
	}
	source, target, err = selectSharedSurgePods(stalePair, "uid-2", image, edgeImage)
	if err != nil || source != nil || target == nil || target.UID != "uid-2" {
		t.Fatalf("superseded image blocked current RS target: source=%v target=%v err=%v", source, target, err)
	}

	// Single unready stale rev-1 pod while Deployment is already at rev 2 is rejected.
	if _, err := d.currentSharedTargetPod(t.Context(), gw, []kube.K8sObject{pod1Unready}); err == nil {
		t.Fatal("accepted stale rev-1 pod before rev-2 pod appeared")
	}

	// Post-handoff reverse protection: rev-2 is Ready while rev-1 unready has not yet terminated.
	tr.pods = []kube.K8sObject{pod1Unready, pod2Ready}
	if err := cache.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := d.sharedReadiness(t.Context(), platformstate.GatewayRoot{GatewayID: gw, GatewayClass: "shared"}, map[string]any{
		"imageRepository":  "reg/octogee-gateway",
		"imageTag":         tag,
		"gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": edgeTag},
	}); err != nil {
		t.Fatalf("expected wait without error when current rev-2 pod is Ready, got %v", err)
	}
	revObs, err := observeSurgePods(gw, tr.pods)
	if err != nil {
		t.Fatal(err)
	}
	source, target, err = selectSharedSurgePods(revObs, "uid-2", image, edgeImage)
	if err != nil || source == nil || source.UID != "uid-2" || target != nil {
		t.Fatalf("reverse handoff must never select superseded pod: source=%v target=%v err=%v", source, target, err)
	}

	// Both pods Ready fails in sharedReadiness without touching DB.
	tr.pods = []kube.K8sObject{pod1Ready, pod2Ready}
	if err := cache.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := d.sharedReadiness(t.Context(), platformstate.GatewayRoot{GatewayID: gw}, map[string]any{}); err == nil || !strings.Contains(err.Error(), "multiple ready pods") {
		t.Fatalf("expected multiple ready pods error, got %v", err)
	}

	// Three pods fail with ambiguous surge roster.
	pod3 := sharedFixturePod(gw, "pod-3", "uid-3", "10.0.0.3", "rs-2", "rs-2-uid", "hash-2", tag, edgeTag, false)
	tr.pods = []kube.K8sObject{pod1Unready, pod2Unready, pod3}
	if err := cache.SyncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := d.sharedReadiness(t.Context(), platformstate.GatewayRoot{GatewayID: gw}, map[string]any{}); err == nil || !strings.Contains(err.Error(), "ambiguous surge roster") {
		t.Fatalf("expected ambiguous surge roster error, got %v", err)
	}

	// Ambiguity & topology safety checks in currentSharedTargetPod.
	badCases := map[string]func(){
		"duplicate pod in current RS": func() {
			tr.pods = []kube.K8sObject{pod2Unready, pod3}
		},
		"pod template hash mismatch": func() {
			badPod := pod2Unready
			badPod.Metadata.Labels = map[string]string{"app": "octogee-gateway", "gateway-id": gw, "pod-template-hash": "wrong"}
			tr.pods = []kube.K8sObject{pod1Unready, badPod}
		},
		"pod missing RS owner": func() {
			badPod := pod2Unready
			badPod.Metadata.OwnerReferences = nil
			tr.pods = []kube.K8sObject{pod1Unready, badPod}
		},
		"observedGeneration behind": func() {
			d := dep
			d.Status = map[string]any{"observedGeneration": int64(1)}
			tr.dep = &d
		},
		"deployment deleted": func() {
			d := dep
			d.Metadata.DeletionTimestamp = "2026-12-18T00:00:00Z"
			tr.dep = &d
		},
		"deployment scaled to 0": func() {
			d := dep
			d.Spec = map[string]any{"replicas": 0}
			tr.dep = &d
		},
		"current RS deleting": func() {
			r := rs2
			r.Metadata.DeletionTimestamp = "2026-12-18T00:00:00Z"
			tr.rss = []kube.K8sObject{rs1, r}
		},
		"rs revision ahead of deployment": func() {
			r := rs2
			r.Metadata.Annotations = map[string]string{"deployment.kubernetes.io/revision": "3"}
			tr.rss = []kube.K8sObject{rs1, r}
		},
		"truncated rs list": func() {
			tr.rsContinue = "token"
		},
	}
	for name, mutate := range badCases {
		t.Run(name, func(t *testing.T) {
			dCopy := dep
			tr.dep = &dCopy
			tr.rss = []kube.K8sObject{rs1, rs2}
			tr.pods = []kube.K8sObject{pod1Unready, pod2Unready}
			tr.rsContinue = ""
			mutate()
			if _, err := d.currentSharedTargetPod(t.Context(), gw, tr.pods); err == nil {
				t.Fatalf("%s: expected error, got nil", name)
			}
		})
	}
}

func TestPodObservationOutsideTheWatchedNamespaceDropsDeletedPods(t *testing.T) {
	const gw = "shared-a"
	tag := "876d077-oc2026.12.16@sha256:" + strings.Repeat("1", 64)
	edgeTag := "876d077@sha256:" + strings.Repeat("3", 64)
	replaced := sharedFixtureRS(gw, "rs-1", "rs-1-uid", "dep-uid", "1", "hash-1")
	replaced.Spec = map[string]any{"replicas": 0}
	current := sharedFixtureRS(gw, "rs-2", "rs-2-uid", "dep-uid", "2", "hash-2")
	current.Status = map[string]any{"replicas": 1}
	running := sharedFixturePod(gw, "pod-2", "uid-2", "10.0.0.2", "rs-2", "rs-2-uid", "hash-2", tag, edgeTag, true)
	recorded := []kube.GatewayPodPlacement{
		{UID: "uid-1", Name: "pod-1", ReplicaSetUID: &replaced.Metadata.UID},
		{UID: "uid-2", Name: "pod-2", ReplicaSetUID: &current.Metadata.UID},
	}
	for _, tc := range []struct {
		name, rsContinue string
		recordedPods     int
	}{
		{"replica sets listed", "", 1},
		{"replica set list incomplete", "next-page", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &sharedTopologyTransport{rss: []kube.K8sObject{replaced, current}, pods: []kube.K8sObject{running}, rsContinue: tc.rsContinue}
			d := &deploymentReconciler{namespace: "watched", k8s: kube.NewClient("ns", tr), now: time.Now}
			diag := d.podDiagnosticsOutsideCache(t.Context(), "ns", gw, []kube.K8sObject{running})
			pods, _, losses := kube.NewPodReplacementTracker(0).Reconcile(recorded, nil, diag, time.Now().UnixMilli())
			if len(pods) != tc.recordedPods || len(losses) != 0 {
				t.Fatalf("recorded pods %+v, losses %+v", pods, losses)
			}
		})
	}
}
