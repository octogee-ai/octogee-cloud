package kube

import (
	"context"
	"net/http"
	"testing"
)

func TestObserveGatewayPods(t *testing.T) {
	pod := func(labels map[string]string) K8sObject {
		return K8sObject{Metadata: ObjectMeta{Name: "gw-pod", Labels: labels}}
	}
	chart := pod(map[string]string{"gateway-id": "gw"})
	legacy := pod(map[string]string{"octogee.io/gateway-id": "gw"})
	neighbor := pod(map[string]string{"gateway-id": "peer"})
	for _, tc := range []struct {
		name, version, cursor string
		pods                  []K8sObject
		count                 int
	}{
		{"current", "1", "", []K8sObject{chart, neighbor}, 1},
		{"ignores warm standby pod", "8", "", []K8sObject{chart, pod(map[string]string{"app": "octogee-gateway", "octogee.ai/pool-state": "standby"})}, 1},
		{"legacy", "2", "", []K8sObject{legacy}, 1},
		{"empty", "3", "", []K8sObject{}, 0},
		{"ambiguous", "4", "", []K8sObject{pod(map[string]string{"gateway-id": "peer", "octogee.io/gateway-id": "gw"})}, -1},
		{"missing identity", "5", "", []K8sObject{pod(nil)}, -1},
		{"missing items", "6", "", nil, -1},
		{"missing revision", "", "", []K8sObject{}, -1},
		{"partial", "7", "next", []K8sObject{}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, err := NewRoundTripperTransport(testK8sBaseURL(), "tok", roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/api/v1/namespaces/octogee/pods" || req.URL.Query().Get("labelSelector") != "app=octogee-gateway" {
					t.Fatalf("observation scope: %v", req.URL)
				}
				return makeJSONResponse(200, map[string]any{"metadata": map[string]string{"resourceVersion": tc.version, "continue": tc.cursor}, "items": tc.pods}), nil
			}), nil)
			if err != nil {
				t.Fatal(err)
			}
			diag, err := NewClient("octogee", tr).ObserveGatewayPods(context.Background(), "gw")
			if tc.count < 0 {
				if err == nil || diag.Status != PodStatusUnknown {
					t.Fatalf("uncertain data accepted: %+v %v", diag, err)
				}
				return
			}
			if err != nil || diag.TotalPods != tc.count || (diag.Status == PodStatusMissing) != (tc.count == 0) {
				t.Fatalf("observation: %+v %v", diag, err)
			}
		})
	}
}
