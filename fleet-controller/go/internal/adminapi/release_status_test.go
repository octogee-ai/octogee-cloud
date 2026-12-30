package adminapi

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func releaseRoot(id, status string) platformstate.GatewayRoot {
	n := 4
	return platformstate.GatewayRoot{GatewayID: id, GatewayClass: "shared", ConfigSchemaVersion: 1, ImageProfile: "standard", LiveRelease: &n, DesiredRelease: n, LatestRelease: 5, DesiredStatus: status}
}

func TestReleaseStatusObservations(t *testing.T) {
	type root = platformstate.GatewayRoot
	type runtime = platformstate.FleetRegistryRecord
	const now = int64(900000)
	for _, tc := range []struct {
		name, want string
		change     func(*root, *runtime, map[string]string)
	}{
		{"fresh at cutoff with digest", "converged", func(*root, *runtime, map[string]string) {}},
		{"rolling", "rolling", func(r *root, _ *runtime, _ map[string]string) { r.LiveRelease = nil }},
		{"missing payload", "missing-release", func(_ *root, _ *runtime, tags map[string]string) { delete(tags, "shared-a") }},
		{"no heartbeat", "missing-runtime", func(_ *root, rt *runtime, _ map[string]string) { rt.Heartbeat = nil }},
		{"malformed timestamp", "missing-runtime", func(_ *root, rt *runtime, _ map[string]string) { rt.Heartbeat["lastHeartbeatAt"] = "bad" }},
		{"malformed version", "missing-runtime", func(_ *root, rt *runtime, _ map[string]string) { rt.Heartbeat["version"] = 4 }},
		{"wrong release", "runtime-stale", func(_ *root, rt *runtime, _ map[string]string) { rt.Release = 3 }},
		{"starting", "not-serving", func(_ *root, rt *runtime, _ map[string]string) { rt.Lifecycle = "provisioning" }},
		{"failed probe", "unhealthy", func(_ *root, rt *runtime, _ map[string]string) { rt.Heartbeat["status"] = "error" }},
		{"stale by 1ms", "heartbeat-stale", func(_ *root, rt *runtime, _ map[string]string) { rt.Heartbeat["lastHeartbeatAt"] = now - 180001 }},
		{"wrong build", "version-drift", func(_ *root, rt *runtime, _ map[string]string) { rt.Heartbeat["version"] = "old" }},
		{"missing version", "version-drift", func(_ *root, rt *runtime, _ map[string]string) { delete(rt.Heartbeat, "version") }},
		{"draining", "converged", func(r *root, _ *runtime, _ map[string]string) { r.DesiredStatus = "draining" }},
		{"bad config", "invalid-root", func(r *root, _ *runtime, _ map[string]string) { r.ConfigSchemaVersion = 0 }},
		{"bad ownership", "invalid-root", func(r *root, _ *runtime, _ map[string]string) {
			r.GatewayClass = "isolated"
			r.ImageProfile = "isolated"
		}},
		{"bad override", "invalid-root", func(r *root, _ *runtime, _ map[string]string) { r.BuilderAccess = map[string]any{"unknown": true} }},
		{"revision as gateway ID", "invalid-root", func(r *root, _ *runtime, _ map[string]string) { r.GatewayID = "shared-a-r2" }},
		{"own service account", "converged", func(r *root, _ *runtime, _ map[string]string) {
			name := "octogee-gw-shared-a"
			r.ServiceAccountName = &name
		}},
		{"custom service account", "converged", func(r *root, _ *runtime, _ map[string]string) {
			name := "custom-operator"
			r.ServiceAccountName = &name
		}},
		{"service account of another gateway", "invalid-root", func(r *root, _ *runtime, _ map[string]string) {
			name := "octogee-gw-shared-b"
			r.ServiceAccountName = &name
		}},
		{"service account of the platform", "invalid-root", func(r *root, _ *runtime, _ map[string]string) { name := "octogee-api"; r.ServiceAccountName = &name }},
		{"malformed service account", "invalid-root", func(r *root, _ *runtime, _ map[string]string) { name := "invalid_name"; r.ServiceAccountName = &name }},
		{"negative spend limit", "invalid-root", func(r *root, _ *runtime, _ map[string]string) {
			r.ModelBrokerLimits = map[string]any{"spendWeekUsd": -1.0}
		}},
		{"allowPasswordlessSudo bool", "converged", func(r *root, _ *runtime, _ map[string]string) {
			r.BuilderAccess = map[string]any{"allowPasswordlessSudo": true}
		}},
		{"bad allowPasswordlessSudo type", "invalid-root", func(r *root, _ *runtime, _ map[string]string) {
			r.BuilderAccess = map[string]any{"allowPasswordlessSudo": "yes"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := releaseRoot("shared-a", "running")
			rt := runtime{GatewayID: r.GatewayID, Release: 4, Lifecycle: "serving", Heartbeat: map[string]any{"status": "ready", "version": "tag@sha256:abc", "lastHeartbeatAt": now - 180000}}
			tags := map[string]string{r.GatewayID: "tag"}
			tc.change(&r, &rt, tags)
			got := projectReleaseStatus([]root{r}, []runtime{rt}, tags, now)
			row := got.Gateways[0]
			if row.Observation != tc.want || row.IsDefault != (tc.want != "invalid-root") || (got.Summary.Status == "converged") != (tc.want == "converged") {
				t.Fatal(got)
			}
			if tc.want == "missing-runtime" && (row.HeartbeatVersion != nil || row.RuntimeRelease != nil || row.LastHeartbeatAt != nil) {
				t.Fatal("partial observation escaped", row)
			}
			if tc.want == "invalid-root" && (got.DefaultSelection == "selected" || got.Summary.Serving != 0 || row.DesiredStatus != nil) {
				t.Fatal("invalid gateway was counted", got)
			}
		})
	}
}

func TestReleaseStatusSummary(t *testing.T) {
	running := releaseRoot("shared-b", "running")
	got := projectReleaseStatus([]platformstate.GatewayRoot{releaseRoot("shared-c", "retired"), running, releaseRoot("shared-a", "paused")}, nil, nil, 1)
	if *got.DefaultGatewayID != "shared-b" || got.DefaultSelection != "selected" || !got.Gateways[1].IsDefault || !reflect.DeepEqual(got.Summary, releaseCounts{"incomplete", 1, 0, 2, []string{"shared-b: missing-release"}}) {
		t.Fatal(got)
	}
	invalid := releaseRoot("shared-d", "running")
	invalid.ConfigSchemaVersion = 0
	none := projectReleaseStatus([]platformstate.GatewayRoot{releaseRoot("shared-a", "paused"), invalid}, nil, nil, 1)
	if !reflect.DeepEqual(none.Summary.Blockers, []string{"default gateway: invalid", "shared-d: invalid-root", "no serving gateways"}) {
		t.Fatal(none)
	}
	empty := projectReleaseStatus(nil, nil, nil, 1)
	raw, _ := json.Marshal(empty)
	if string(raw) != `{"defaultGatewayId":null,"defaultSelection":"unconfigured","gateways":[],"summary":{"status":"incomplete","serving":0,"converged":0,"excluded":0,"blockers":["default gateway: unconfigured","no serving gateways"]}}` {
		t.Fatal(string(raw))
	}
}
