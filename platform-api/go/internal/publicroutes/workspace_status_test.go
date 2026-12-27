package publicroutes

import (
	"encoding/json"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWorkspaceGatewayStatusWire(t *testing.T) {
	s := newFakePublicStore()
	slug, id := "alice", "shared-test"
	u := &platformstate.PlatformUserRecord{UID: "owner", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: id}}
	s.users["owner"] = u
	s.workspaces[slug] = &platformstate.WorkspaceRecord{Slug: slug, OwnerUID: u.UID}
	s.workspaces["other"] = &platformstate.WorkspaceRecord{Slug: "other", OwnerUID: "another"}
	s.gateways[id] = &platformstate.GatewayRoot{GatewayID: id, GatewayClass: "shared"}
	const now int64 = 1000000
	h := NewUserGatewaysHandler(UserGatewaysDeps{Store: s, VerifyToken: testVerifier(map[string]middleware.AuthUser{"fixture": {UID: u.UID}}), Now: func() time.Time { return time.UnixMilli(now) }})
	verify := func(expected, activation string) {
		t.Helper()
		req := httptest.NewRequest("GET", "/workspaces/gateway-status?slugs=alice,other,alice", nil)
		req.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var body struct {
			Workspaces []struct {
				WorkspaceSlug, GatewayID, GatewayClass, RuntimeStatus string
				Activation                                            json.RawMessage
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Workspaces) != 1 {
			t.Fatal(w.Code, w.Body.String())
		}
		got := body.Workspaces[0]
		if got.WorkspaceSlug != slug || got.GatewayID != id || got.GatewayClass != s.gateways[id].GatewayClass || got.RuntimeStatus != expected || string(got.Activation) != activation {
			t.Errorf("%s: %s", expected, w.Body.String())
		}
	}
	for _, c := range []struct {
		phase, heartbeat, lifecycle string
		delta                       int64
		target                      any
		expected, activation        string
	}{
		{"requested", "ready", "serving", 0, nil, "ready", `{"status":"requested","targetGatewayId":null}`},
		{"active", "ready", "serving", -180001, "gw-a", "unreachable", `{"status":"active","targetGatewayId":"gw-a"}`},
		{"parked", "nonsense", "serving", 0, nil, "unknown", "null"},
		{"failed", "booting", "serving", 5001, nil, "unreachable", "null"},
		{"", "ready", "failed", 0, nil, "error", "null"},
		{"", "ready", "provisioning", 0, nil, "booting", "null"},
	} {
		u.ActivationLease = map[string]any{"status": c.phase, "targetGatewayId": c.target}
		s.registry[id] = platformstate.FleetRegistryRecord{GatewayID: id, Lifecycle: c.lifecycle, Heartbeat: map[string]any{"status": c.heartbeat, "lastHeartbeatAt": now + c.delta}}
		verify(c.expected, c.activation)
	}
	s.gateways[id].GatewayClass = "isolated"
	u.ActivationLease = nil
	const boot = now - 30000
	reg := platformstate.FleetRegistryRecord{GatewayID: id, Lifecycle: "serving", Runtime: new("gce-vm"),
		WakeAssignment: "fixture", VM: map[string]any{"status": "RUNNING", "startedAt": boot},
		Heartbeat: map[string]any{"status": "ready", "lastHeartbeatAt": now}}
	s.registry[id] = reg
	verify("ready", "null")
	reg.Heartbeat["coachObservedAt"] = now
	reg.Heartbeat["coachAssignment"] = "fixture"
	// Even a legacy guest must provide a post-resume heartbeat. Its only
	// exemption is the channel timestamp it cannot report.
	verify("ready", "null")
	reg.VM["startedAt"] = now + 1
	verify("booting", "null")
	reg.VM["startedAt"] = boot
	for _, ack := range []any{0, boot - 1, "invalid"} {
		reg.Heartbeat["coachReadyForBoot"] = ack
		verify("booting", "null")
	}
	reg.Heartbeat["coachReadyForBoot"] = boot
	verify("ready", "null")
	reg.VMHome = map[string]any{"parkRequestedAt": now - 1000}
	s.registry[id] = reg
	verify("booting", "null")
	reg.VMHome["returnOperationId"] = "move"
	verify("ready", "null")
	reg.VMHome = nil
	s.registry[id] = reg
	reg.WakeAssignment = "next-assignment"
	s.registry[id] = reg
	verify("booting", "null")
	reg.WakeAssignment = "fixture"
	s.registry[id] = reg
	reg.VM["status"] = "STAGING"
	verify("booting", "null")
	reg.VM["status"] = "RUNNING"
	reg.VM["startedAt"] = now + 1
	reg.Heartbeat["lastHeartbeatAt"] = now + 2
	verify("ready", "null")
	reg.Heartbeat["coachObservedAt"] = now + 2
	verify("booting", "null")
}

func TestWorkspaceBadgeAfterFleetRollback(t *testing.T) {
	reg := &platformstate.FleetRegistryRecord{
		GatewayID: "vm", Runtime: new("gce-vm"), Lifecycle: "serving", WakeAssignment: "fixture",
		VM: map[string]any{"status": "RUNNING", "startedAt": int64(3000)},
		Heartbeat: map[string]any{
			"status": "ready", "coachReadyForBoot": int64(1000), "coachAssignment": "fixture",
			"coachObservedAt": int64(3500), "lastHeartbeatAt": int64(3500),
		},
	}
	if got := workspaceRuntimeStatus(reg, "vm", 4100); got != "booting" {
		t.Fatalf("current writer accepted old boot receipt: %s", got)
	}
	// An older Fleet controller stamps only lastHeartbeatAt after reboot.
	reg.Heartbeat["lastHeartbeatAt"] = int64(4000)
	if got := workspaceRuntimeStatus(reg, "vm", 4100); got != "ready" {
		t.Fatalf("stale receipt survived writer rollback: %s", got)
	}
	// After another resume, the legacy writer still has to report this boot.
	reg.VM["startedAt"] = int64(5000)
	if got := workspaceRuntimeStatus(reg, "vm", 5100); got != "booting" {
		t.Fatalf("rollback accepted a heartbeat from the previous boot: %s", got)
	}
	reg.Heartbeat["lastHeartbeatAt"] = int64(5050)
	if got := workspaceRuntimeStatus(reg, "vm", 5100); got != "ready" {
		t.Fatalf("fresh legacy heartbeat did not restore readiness: %s", got)
	}
}
