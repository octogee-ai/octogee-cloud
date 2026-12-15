package compute

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestWriterNodeGone(t *testing.T) {
	const project = "writer-fixture"
	const zone = "us-central1-a"
	const provider = "gce://writer-fixture/us-central1-a/test-node"
	const logPrefix = "projects/writer-fixture/logs/cloudaudit.googleapis.com%2F"
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for _, kind := range []string{"preemption", "deletion", "numeric resource", "replacement and proof", "replacement alone", "same ID", "bad current ID", "wrong instance", "wrong node", "wrong zone", "wrong project", "wrong resource project", "wrong service", "wrong resource", "wrong log", "delete pending", "wrong method", "failed", "old", "future", "invalid time", "lookup failed", "absent without proof", "logging failed", "malformed provider", "foreign provider", "invalid numeric ID", "invalid window"} {
		t.Run(kind, func(t *testing.T) {
			providerID, id, since := provider, "123", now.Add(-time.Hour).UnixMilli()
			labels := map[string]string{"project_id": project, "zone": zone, "instance_id": "123"}
			audit := map[string]any{"resourceName": "projects/writer-fixture/zones/us-central1-a/instances/test-node", "serviceName": "compute.googleapis.com", "methodName": preemptedMethod}
			entry := map[string]any{"logName": logPrefix + "system_event", "timestamp": now.Format(time.RFC3339Nano), "protoPayload": audit, "resource": map[string]any{"type": "gce_instance", "labels": labels}}
			want, n := false, 2
			switch kind {
			case "preemption", "replacement and proof":
				want = true
			case "numeric resource":
				audit["resourceName"] = "projects/12345/zones/us-central1-a/instances/test-node"
				want = true
			case "deletion", "delete pending":
				audit["methodName"] = deleteMethod
				entry["logName"] = logPrefix + "activity"
				entry["operation"] = map[string]any{"last": kind == "deletion"}
				want = kind == "deletion"
			case "same ID", "bad current ID", "lookup failed":
				n = 1
			case "wrong instance":
				labels["instance_id"] = "234"
			case "wrong node":
				audit["resourceName"] = "projects/writer-fixture/zones/us-central1-a/instances/other"
			case "wrong zone":
				labels["zone"] = "us-west1-b"
			case "wrong project":
				labels["project_id"] = "other"
			case "wrong resource project":
				audit["resourceName"] = "projects/other/zones/us-central1-a/instances/test-node"
			case "wrong service":
				audit["serviceName"] = "other"
			case "wrong resource":
				entry["resource"] = map[string]any{"type": "other", "labels": labels}
			case "wrong log":
				entry["logName"] = logPrefix + "activity"
			case "wrong method":
				audit["methodName"] = "v1.compute.instances.stop"
			case "failed":
				audit["status"] = map[string]any{"code": 13}
			case "old":
				entry["timestamp"] = now.Add(-2 * time.Hour)
			case "future":
				entry["timestamp"] = now.Add(time.Second)
			case "invalid time":
				entry["timestamp"] = "invalid"
			case "foreign provider":
				providerID = "gce://other/us-central1-a/test-node"
				n = 0
			case "malformed provider":
				providerID += "/extra"
				n = 0
			case "invalid numeric ID":
				id = "test-node"
				n = 0
			case "invalid window":
				since = now.UnixMilli() + 1
				n = 0
			}
			calls := 0
			client := NewGCEVmClient(NewComputeHTTPClient(project, nil, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					if r.Method != "GET" || r.URL.String() != "https://compute.googleapis.com/compute/v1/projects/writer-fixture/zones/us-central1-a/instances/test-node" {
						t.Fatal(r.URL)
					}
					switch kind {
					case "same ID", "bad current ID", "replacement and proof", "replacement alone":
						current := "789"
						if kind == "same ID" {
							current = "123"
						} else if kind == "bad current ID" {
							current = "name"
						}
						return jsonResp(200, map[string]string{"id": current, "zone": zone, "name": "test-node"}), nil
					case "lookup failed":
						return jsonResp(403, nil), nil
					}
					return jsonResp(404, nil), nil
				}
				if r.Method != "POST" || r.URL.String() != "https://logging.googleapis.com/v2/entries:list" {
					t.Fatal(r.URL)
				}
				var q struct {
					Filter        string
					ResourceNames []string
				}
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil || len(q.ResourceNames) != 1 || q.ResourceNames[0] != "projects/writer-fixture" {
					t.Fatal(q, err)
				}
				for _, v := range []string{`resource.labels.instance_id="123"`, `timestamp>="2026-12-14T23:00:00Z"`, `timestamp<="2026-12-15T00:00:00Z"`} {
					if !strings.Contains(q.Filter, v) {
						t.Fatal(q.Filter)
					}
				}
				switch kind {
				case "logging failed":
					return jsonResp(403, nil), nil
				case "absent without proof", "replacement alone":
					return jsonResp(200, map[string]any{}), nil
				}
				return jsonResp(200, map[string]any{"entries": []any{entry}}), nil
			})))
			got, err := client.WriterNodeGone(t.Context(), providerID, id, since, now.UnixMilli())
			if got != want || calls != n || (err != nil) != (kind == "lookup failed" || kind == "logging failed") {
				t.Fatal(got, err, calls)
			}
		})
	}
}
