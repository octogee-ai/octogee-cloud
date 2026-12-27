package fleetbroker

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestFleetRosterServesOnlyTheGatewaysOwnDeploymentPods(t *testing.T) {
	for _, tc := range []struct {
		name, pod, revision string
		dropRoot            bool
		status              int
	}{
		{"the gateway's deployment pod", "octogee-gateway-gw1-5bc5949d46-p946t", "gw1", false, 200},
		{"a pod name without a replica suffix", "octogee-gateway-gw1", "gw1", false, 400},
		{"another gateway's revision pod", "octogee-gateway-other-r27-5bc5949d46-p946t", "gw1", false, 400},
		{"a revision-suffixed identity", "octogee-gateway-gw1-0", "gw1-r13", false, 400},
		{"a routing roster without a durable root", "octogee-gateway-gw1-0", "gw1", true, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, b := snapshotFixture()
			b.PodName = tc.pod
			if tc.dropRoot {
				delete(s.roots, "gw1")
			}
			postFleet(t, FleetDeps{Store: s}, b, "/assignment-roster", `{"revisionId":"`+tc.revision+`"}`, tc.status)
		})
	}
	s, b := snapshotFixture()
	delete(s.roots, "gw1")
	postFleet(t, FleetDeps{Store: s}, b, "/assigned-users", `{}`, 200)
}

func TestSystemConfigStatusStoresOnlyTheRedactedBoundedProjection(t *testing.T) {
	post := func(t *testing.T, status map[string]any, revision, pod string, want int) map[string]any {
		t.Helper()
		s, b := snapshotFixture()
		if pod != "" {
			b.PodName = pod
		}
		raw, _ := json.Marshal(map[string]any{"revisionId": revision, "status": status})
		postFleet(t, FleetDeps{Store: s, Now: func() time.Time { return time.UnixMilli(5000) }}, b, "/system-config-status", string(raw), want)
		return asObject(s.fleet["gw1"].Heartbeat["configStatus"])
	}
	projection := map[string]any{
		"state": "error", "acceptedCommit": strings.Repeat("a", 40), "configHash": "sha256:" + strings.Repeat("b", 64),
		"lastErrorCode": "non-fast-forward-conflict", "rejectedCount": float64(2), "recoveryCount": float64(1), "runtimeReady": true,
		"runtimeHealth": "healthy", "runtimeHealthCheckedAt": "2026-07-14T20:00:01.000Z", "openclawVersion": "2026.7.1", "openclawForkSha": "abc1234",
		"dashboardControlState": "ready", "dashboardControlProtocol": map[string]any{"protocol": "openclaw-dashboard-bridge", "version": float64(1)},
		"dashboardControlObservedAt": "2026-07-14T20:00:00.000Z",
	}
	t.Run("keeps the bounded projection and drops unknown fields", func(t *testing.T) {
		in := map[string]any{"unknown": "drop-me", "token": "must-not-pass"}
		for k, v := range projection {
			in[k] = v
		}
		stored := post(t, in, "gw1", "", 204)
		raw, _ := json.Marshal(stored)
		var got map[string]any
		_ = json.Unmarshal(raw, &got)
		want := map[string]any{"observedAt": float64(5000)}
		for k, v := range projection {
			want[k] = v
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("stored %v", got)
		}
	})
	t.Run("drops retired roll ownership fields", func(t *testing.T) {
		stored := post(t, map[string]any{"state": "clean", "openclawVersion": "2026.7.1", "freezeState": "frozen", "bootRole": "source-frozen",
			"controlProtocol":  map[string]any{"protocol": "durable-openclaw-config", "version": 2},
			"controlOwner":     map[string]any{"migrationId": "roll-1", "sourceRevisionId": "gw1-r1", "targetRevisionId": "gw1-r2"},
			"checkpointCommit": strings.Repeat("1", 40), "candidateCommit": strings.Repeat("3", 40), "candidateHash": strings.Repeat("b", 64)}, "gw1", "", 204)
		if len(stored) != 3 || stored["state"] != "clean" || stored["openclawVersion"] != "2026.7.1" {
			t.Fatalf("stored %v", stored)
		}
	})
	for _, tc := range []struct {
		name   string
		status map[string]any
	}{
		{"unknown state", map[string]any{"state": "bogus"}},
		{"accepted commit that is not a hash", map[string]any{"state": "clean", "acceptedCommit": "not-a-sha"}},
		{"oversized error code", map[string]any{"state": "error", "lastErrorCode": strings.Repeat("x", 81)}},
		{"unknown dashboard protocol version", map[string]any{"state": "clean", "dashboardControlState": "ready",
			"dashboardControlProtocol": map[string]any{"protocol": "openclaw-dashboard-bridge", "version": 2}, "dashboardControlObservedAt": "2026-07-14T20:00:00.000Z"}},
		{"ready dashboard without its protocol", map[string]any{"state": "clean", "dashboardControlState": "ready"}},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			if stored := post(t, tc.status, "gw1", "", 400); stored != nil {
				t.Fatalf("stored %v", stored)
			}
		})
	}
	for _, tc := range []struct{ name, revision, pod string }{
		{"a revision-suffixed identity", "gw1-r13", ""},
		{"a pod outside the gateway deployment", "gw1", "octogee-gateway-gw1"},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			if stored := post(t, map[string]any{"state": "clean"}, tc.revision, tc.pod, 403); stored != nil {
				t.Fatalf("stored %v", stored)
			}
		})
	}
}
