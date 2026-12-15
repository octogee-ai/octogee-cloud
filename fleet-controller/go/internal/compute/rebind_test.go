package compute

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
)

func TestRebindParked(t *testing.T) {
	for _, tc := range []struct {
		kind                    string
		labelWrites, metaWrites int
		ok                      bool
	}{
		{"resume", 1, 1, true}, {"retry", 0, 1, true}, {"replaced", 0, 0, false}, {"claim-lost", 1, 0, false}, {"relabelled", 0, 0, false}, {"drift", 1, 0, false}, {"running", 0, 0, false},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			labels := map[string]string{"octogee-owner-uid": "owner", "octogee-gateway-id": "old", "purpose": "octogee-computer", "octogee-environment": "test", "preserve": "yes"}
			if tc.kind == "retry" {
				labels["octogee-gateway-id"] = "new"
			}
			instance := VmDescription{Name: "guest", Zone: "z", ID: "889", Status: "TERMINATED", MetadataFingerprint: "metadata", LabelFingerprint: "labels", Metadata: map[string]string{"gateway-id": "old", "octogee-owner-uid": "owner"}, Labels: maps.Clone(labels)}
			var lab, meta int
			api := NewGCEVmClient(NewComputeHTTPClient("project", nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				type M = map[string]any
				if r.Method == "GET" {
					id, fp, status, lf := "889", "metadata", "TERMINATED", "labels"
					if tc.kind == "replaced" {
						id = "890"
					}
					if tc.kind == "running" {
						status = "RUNNING"
					}
					if tc.kind == "relabelled" {
						lf = "newer"
					}
					if tc.kind == "drift" && lab > 0 {
						fp = "newer"
					}
					return jsonResp(200, M{"id": id, "zone": "z", "name": "guest", "status": status, "labels": labels, "labelFingerprint": lf, "metadata": M{"fingerprint": fp, "items": []M{{"key": "gateway-id", "value": "old"}, {"key": "octogee-owner-uid", "value": "owner"}, {"key": "keep", "value": "preserve"}}}}), nil
				}
				var req struct {
					Labels                        map[string]string
					LabelFingerprint, Fingerprint string
					Items                         []struct{ Key, Value string }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				switch {
				case strings.HasSuffix(r.URL.Path, "/setLabels"):
					lab++
					labels["octogee-gateway-id"] = "new"
					if req.LabelFingerprint != "labels" || !maps.Equal(req.Labels, labels) {
						t.Fatal("labels not preserved")
					}
				case strings.HasSuffix(r.URL.Path, "/setMetadata"):
					meta++
					values := map[string]string{}
					for _, v := range req.Items {
						values[v.Key] = v.Value
					}
					if req.Fingerprint != "metadata" || values["gateway-id"] != "new" || values["keep"] != "preserve" {
						t.Fatal("metadata not preserved")
					}
				default:
					t.Fatal("unexpected operation")
				}
				return jsonResp(200, M{}), nil
			})))
			err := api.RebindParked(t.Context(), instance, map[string]string{"octogee-owner-uid": "owner", "octogee-environment": "test", "gateway-id": "new"}, func() error {
				if tc.kind == "claim-lost" && lab > 0 {
					return context.Canceled
				}
				return nil
			})
			if (err == nil) != tc.ok || tc.labelWrites != lab || tc.metaWrites != meta {
				t.Fatal(err, lab, meta)
			}
		})
	}
}
