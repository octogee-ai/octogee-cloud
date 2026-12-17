package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type eventSource struct {
	kube.HTTPTransport
	pages map[string]string
}

func (s eventSource) Request(_ context.Context, r kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if r.Path != "/api/v1/events" || r.Method != "GET" || r.Query["limit"] != "500" {
		return nil, context.Canceled
	}
	return &kube.HTTPResponse{Status: 200, Body: []byte(s.pages[r.Query["continue"]])}, nil
}

func testDisruption(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const id = "shared-disruption"
	check(db.Gateways.CreateRoot(ctx, recoveryMap{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Journal.CreateOperation(ctx, recoveryMap{"id": "roll-disruption", "kind": "rollout", "status": "pending", "createdAt": 1, "gatewayId": id, "input": recoveryMap{"gatewayId": id, "targetRelease": 1}, "steps": []any{}}))
	source := eventSource{pages: map[string]string{"": `{"items":[]}`}}
	client := kube.NewClient("fixture", source)
	now := time.Now()
	clock := func() time.Time { return now }
	cache := kube.NewFleetInformerCache(client, clock)
	d := deploymentReconciler{store: db, k8s: client, now: clock, cache: cache, namespace: "fixture", releaseEnvironment: "local"}
	metrics := adminapi.NewMetricsRegistry()
	var emitted []string
	observer := newDisruptionObserver(&d, metrics, "kind", func(s string) { emitted = append(emitted, s) })
	node := kube.K8sObject{Metadata: kube.ObjectMeta{UID: "node-id", Name: "node", Labels: map[string]string{"cloud.google.com/gke-spot": "true"}, Annotations: map[string]string{"container.googleapis.com/instance_id": "97"}}, Spec: recoveryMap{"providerID": "gce://project/z/instance"}}
	pod := kube.K8sObject{Metadata: kube.ObjectMeta{UID: "pod-id", Name: "pod", Labels: map[string]string{"gateway-id": id}}, Spec: recoveryMap{"nodeName": "node"}, Status: recoveryMap{"phase": "Pending"}}
	observe := func(action string) {
		cache.ApplyWatchEvent("Node", kube.WatchEvent[kube.K8sObject]{Type: action, Object: node})
		cache.ApplyWatchEvent("Pod", kube.WatchEvent[kube.K8sObject]{Type: action, Object: pod})
	}
	observe("ADDED")
	check(observer.tick(ctx))
	if !strings.Contains(metrics.Render(), "glm_disruption_pending_gateway_pods 1") {
		t.Fatal("gateway visibility missing")
	}
	observe("DELETED")
	source.pages[""] = `{"metadata":{"continue":"page"},"items":[{"metadata":{"uid":"elsewhere"},"reason":"Preempting","involvedObject":{"kind":"Pod","namespace":"other","uid":"pod-id","name":"pod"}}]}`
	source.pages["page"] = `{"items":[{"metadata":{"uid":"evict"},"reason":"Preempting","involvedObject":{"kind":"Pod","namespace":"fixture","uid":"pod-id","name":"pod"}},{"metadata":{"uid":"shutdown"},"reason":"NodeShutdown","involvedObject":{"kind":"Node","uid":"node-id","name":"node"}}]}`
	check(observer.tick(ctx))
	check(observer.tick(ctx))
	if len(emitted) != 2 || !strings.Contains(emitted[1], `"confidence":"unconfirmed"`) {
		t.Fatalf("namespace or event deduplication failed %v", emitted)
	}
	var event map[string]any
	check(json.Unmarshal([]byte(emitted[0]), &event))
	if event["schema"] != "octogee.disruption.v1" || event["zone"] != "z" || event["gceInstanceId"] != "97" || event["capacityClass"] != "spot" || !strings.Contains(emitted[0], "roll-disruption") {
		t.Fatalf("lost node or gateway context %v", event)
	}
	if !strings.Contains(metrics.Render(), `glm_disruption_observations_total{cause="kubelet_critical_preemption",source="kubernetes_event",capacity_class="spot",namespace="fixture"} 1`) {
		t.Fatal("preemption counter mismatch")
	}
	now = now.Add(2 * time.Hour)
	check(observer.tick(ctx))
	if len(emitted) != 2 || len(observer.pods)+len(observer.nodes)+len(observer.seen) != 0 {
		t.Fatal("expired disruption evidence reused")
	}
}

func TestEvictionDisruptionReasonsWakeLoops(t *testing.T) {
	for _, reason := range []string{"Preempting", "NodeShutdown", "Killing", "TaintManagerEviction", "Evicted"} {
		if !isEvictionDisruptionReason(reason) {
			t.Fatalf("expected %s to trigger wakeup", reason)
		}
	}
	for _, reason := range []string{"FailedScheduling", "FailedPreStopHook", "Other"} {
		if isEvictionDisruptionReason(reason) {
			t.Fatalf("unexpected wakeup for %s", reason)
		}
	}
}
