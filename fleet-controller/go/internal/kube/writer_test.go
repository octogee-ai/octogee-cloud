package kube

import (
	"net/http"
	"testing"
	"time"
)

func TestWriterTerminalProof(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	exit := func(name string, at time.Time, id string) map[string]any {
		return map[string]any{"name": name, "state": map[string]any{"terminated": map[string]any{"containerID": id, "finishedAt": at.Format(time.RFC3339Nano)}}}
	}
	gateway := exit("gateway", now, "cri://1")
	edge := exit("gateway-edge", now, "cri://2")
	for _, tc := range []struct {
		name, phase string
		statuses    []any
		want        bool
	}{
		{"failed", "Failed", []any{gateway, edge}, true},
		{"succeeded", "Succeeded", []any{edge, gateway}, true},
		{"restarting", "Running", []any{gateway, edge}, false},
		{"no edge", "Failed", []any{gateway}, false},
		{"no gateway", "Failed", []any{edge}, false},
		{"missing ID", "Failed", []any{gateway, exit("gateway-edge", now, "")}, false},
		{"invalid timestamp", "Failed", []any{edge, map[string]any{"name": "gateway", "state": map[string]any{"terminated": map[string]any{"finishedAt": "invalid", "containerID": "x"}}}}, false},
		{"previous allocation", "Failed", []any{edge, exit("gateway", now.Add(-2*time.Hour), "id")}, false},
		{"future", "Failed", []any{edge, exit("gateway", now.Add(time.Second), "id")}, false},
		{"duplicate", "Failed", []any{gateway, gateway, edge}, false},
		{"overlap", "Failed", []any{edge, map[string]any{"name": "gateway", "state": map[string]any{"running": map[string]any{}, "terminated": gateway["state"].(map[string]any)["terminated"]}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := writerTerminated(map[string]any{"phase": tc.phase, "containerStatuses": tc.statuses}, now.Add(-time.Hour).UnixMilli(), now.UnixMilli()); got != tc.want {
				t.Fatal(got)
			}
		})
	}
}

func TestWriterPlacementAndLoss(t *testing.T) {
	const provider = "gce://demo/us-central1-a/gke-node"
	const started = "2026-12-15T00:00:00Z"
	now, _ := time.Parse(time.RFC3339, started)
	for _, kind := range []string{"match", "no annotations", "node reused", "wrong node", "no start", "bad instance", "wrong gateway", "conflict", "wrong name", "wrong namespace", "replacement", "unbound gone", "missing", "empty UID", "no version", "partial", "nil pods", "error", "terminal"} {
		t.Run(kind, func(t *testing.T) {
			pod := K8sObject{Metadata: ObjectMeta{Namespace: "ns", Name: "pod", UID: "uid", Labels: map[string]string{"app": "octogee-gateway", "gateway-id": "gw"}}, Spec: map[string]any{"nodeName": "node"}, Status: map[string]any{"startTime": started, "phase": "Running"}}
			node := K8sObject{Metadata: ObjectMeta{Name: "node", UID: "node-1", CreationTimestamp: started, Annotations: map[string]string{"container.googleapis.com/instance_id": "123"}}, Spec: map[string]any{"providerID": provider}}
			need := true
			var list K8sList[K8sObject]
			list.Metadata.ResourceVersion = "99"
			switch kind {
			case "no annotations":
				node.Metadata.Annotations = nil
			case "node reused":
				node.Metadata.CreationTimestamp = "2026-12-15T00:00:01Z"
			case "wrong node":
				node.Metadata.Name = "other"
			case "no start":
				delete(pod.Status, "startTime")
			case "bad instance":
				node.Metadata.Annotations["container.googleapis.com/instance_id"] = "gke-node"
			case "wrong gateway":
				pod.Metadata.Labels["gateway-id"] = "other"
			case "conflict":
				pod.Metadata.Labels["octogee.io/gateway-id"] = "other"
			case "wrong name":
				pod.Metadata.Name = "other"
			case "wrong namespace":
				pod.Metadata.Namespace = "other"
			case "replacement":
				pod.Metadata.UID = "new"
			case "missing", "empty UID", "no version", "partial", "nil pods", "error":
				need = false
			case "terminal":
				pod.Status["phase"] = "Failed"
				states := []any{}
				for _, name := range []string{"gateway", "gateway-edge"} {
					states = append(states, map[string]any{"name": name, "state": map[string]any{"terminated": map[string]any{"containerID": "cri://" + name, "finishedAt": started}}})
				}
				pod.Status["containerStatuses"] = states
			}
			list.Items = []K8sObject{pod}
			switch kind {
			case "missing", "unbound gone":
				list.Items = []K8sObject{}
			case "empty UID":
				list.Items[0].Metadata.UID = ""
			case "no version":
				list.Items = []K8sObject{}
				list.Metadata.ResourceVersion = ""
			case "partial":
				list.Items = []K8sObject{}
				list.Metadata.Continue = "next"
			case "nil pods":
				list.Items = nil
			}
			tr, err := NewRoundTripperTransport(testK8sBaseURL(), "tok", roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != "GET" {
					t.Fatal("unexpected write")
				}
				if req.URL.Path == "/api/v1/nodes" {
					if req.URL.Query().Get("fieldSelector") != "metadata.name=node" {
						t.Fatal(req.URL)
					}
					return makeJSONResponse(200, map[string]any{"metadata": map[string]any{"resourceVersion": "2"}, "items": []K8sObject{node}}), nil
				}
				if req.URL.Path != "/api/v1/namespaces/ns/pods" || !need && req.URL.RawQuery != "" {
					t.Fatal(req.URL)
				}
				if kind == "error" {
					return makeJSONResponse(503, nil), nil
				}
				return makeJSONResponse(200, list), nil
			}), nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := NewClient("ns", tr).ObserveWriter(t.Context(), "gw", "pod", "uid", now.UnixMilli()-10000, now.UnixMilli()+10000, need)
			want := WriterObservation{}
			switch kind {
			case "match":
				want = WriterObservation{ProviderID: provider, InstanceID: "123"}
			case "missing":
				want.Missing = true
			case "terminal":
				want.Terminal = true
			}
			if got != want || want != (WriterObservation{}) && err != nil {
				t.Fatalf("got %+v, err %v", got, err)
			}
		})
	}
}
