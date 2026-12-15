package controller

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestPrivateCoachCompatibility(t *testing.T) {
	key := testFleetKey(t)
	src := surge.SurgePod{PodIP: "10.0.0.1", UID: "a"}
	dst := surge.SurgePod{PodIP: "10.0.0.2", UID: "b"}
	for _, tc := range []struct {
		name           string
		from, to       any
		eligible, wait bool
		calls          int
	}{
		{"legacy source", nil, nil, true, false, 1},
		{"ordinary coach", false, nil, false, false, 1},
		{"adopting private workspace", false, nil, true, true, 2},
		{"older target", true, nil, false, true, 2},
		{"supported empty target", true, false, false, false, 2},
		{"supported target", true, true, false, false, 2},
		{"unreadable source", "bad", false, false, true, 1},
		{"malformed target", true, "bad", false, true, 2},
		{"null is not an older source", json.RawMessage("null"), nil, false, true, 1},
		{"replaced target", true, false, false, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &surge.SurgeRuntimeClient{PrivateKey: key, Transport: registryTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				var body map[string]any
				if json.NewDecoder(r.Body).Decode(&body) != nil || body["privateProjectCoachSlug"] != "alice" || r.Header.Get("X-Fleet-Controller-Signature") == "" {
					t.Fatal("missing scoped fleet request")
				}
				id, capability, pod := "shared", tc.from, src
				if calls == 2 {
					id, capability, pod = "builder", tc.to, dst
				}
				if r.URL.Hostname() != pod.PodIP || r.URL.Path != "/fleet-state/"+id || body["gatewayId"] != id {
					t.Fatal("wrong endpoint")
				}
				data := map[string]any{"gatewayId": id, "podUid": pod.UID}
				if calls == 2 && tc.name == "replaced target" {
					data["podUid"] = "new"
				}
				if capability != nil {
					data["privateProjectCoachWorkspace"] = capability
				}
				rec := httptest.NewRecorder()
				_ = json.NewEncoder(rec).Encode(data)
				return rec.Result(), nil
			})}
			state := migration.MoveState{Request: migration.HandoffRequest{UID: "uid", Slug: "alice", From: "shared", To: "builder"}}
			err := checkPrivateCoach(t.Context(), client, state, src, dst, func() (bool, error) { return tc.eligible, nil })
			if err != nil && tc.wait && tc.to == nil && tc.calls == 2 && failureMessage("migrate-user", err) != errPrivateCoachLegacyTarget.Error() {
				t.Fatal("missing legacy target diagnostic")
			}
			if (err != nil) != tc.wait || err != nil && !errors.Is(err, errPrivateCoachPending) || calls != tc.calls {
				t.Fatalf("got %d calls and %v", calls, err)
			}
		})
	}
}

func TestPrivateCoachAdoption(t *testing.T) {
	req := migration.HandoffRequest{UID: "uid", Slug: "alice", From: "shared"}
	agent := map[string]any{"enabled": true, "githubBacked": true, "status": "provisioning", "token": "fixture"}
	snapshot := map[string]any{"uid": "uid", "slug": "alice", "gatewayId": "shared", "projectAgents": []map[string]any{agent}}
	if eligible, err := privateCoachEligible(req, snapshot); !eligible || err != nil {
		t.Fatal("expected eligible", err)
	}
	for k, v := range map[string]any{"status": "error", "enabled": false, "githubBacked": false, "token": nil} {
		old := agent[k]
		agent[k] = v
		if eligible, err := privateCoachEligible(req, snapshot); eligible || err != nil {
			t.Errorf("%s: %v %v", k, eligible, err)
		}
		agent[k] = old
	}
	snapshot["gatewayId"] = "other"
	if _, err := privateCoachEligible(req, snapshot); err == nil {
		t.Fatal("accepted changed source")
	}
}
