package internalroutes

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type ledgerStore struct{ *mockPlatformStore }

func (s *ledgerStore) ListUsersByGateway(_ context.Context, _ string) ([]platformstate.PlatformUserRecord, error) {
	return []platformstate.PlatformUserRecord{*s.users["u1"]}, nil
}
func (s *ledgerStore) ConsumeVmApproval(ctx context.Context, r VerifyVmApprovalInput) (map[string]any, error) {
	return consumeApproval(ctx, s, r)
}
func TestOwnerLedger(t *testing.T) {
	const agent = "octogee-alice-coach"
	slug, uid, mm, runtime := "alice", "u1", "abcdefghijklmnopqrstuvwxyz", "gce-vm"
	active := true
	owner := &platformstate.PlatformUserRecord{UID: uid, Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1"}, MattermostUserID: &mm, Agents: platformstate.UserAgentRoster{AgentIDs: []string{agent, "octogee-alice-proj-app-coach"}}}
	s := &ledgerStore{&mockPlatformStore{
		users:    map[string]*platformstate.PlatformUserRecord{uid: owner},
		gateways: map[string]*platformstate.GatewayRoot{"gw1": {GatewayID: "gw1", OwnerUID: &uid, BuilderSlug: &slug, DesiredStatus: "running"}},
		ws:       map[string]*platformstate.WorkspaceRecord{slug: {Slug: slug, OwnerUID: uid, OwnerActive: &active}},
		fleet:    &platformstate.FleetRegistryRecord{Runtime: &runtime, VM: map[string]any{"status": "RUNNING", "instanceId": "123"}},
	}}
	now := int64(2000)
	clock := func() time.Time { return time.UnixMilli(now) }
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: s, Now: clock})
	for _, tc := range []struct {
		path string
		code int
	}{
		{"/users/by-agent/" + agent, 200}, {"/users/by-agent/gw1/" + agent, 200}, {"/users/by-agent/gw2/" + agent, 404},
		{"/users/by-agent/octogee-alice-proj-app-coach", 200}, {"/users/by-agent/octogee-alice-proj-unknown-coach", 404}, {"/agents/" + agent, 200},
	} {
		r := productCall(h, "GET", tc.path, "")
		if r.Code != tc.code {
			t.Errorf("%s: %d", tc.path, r.Code)
		}
	}
	check := func(path string, b map[string]any, status int, contains string) {
		t.Helper()
		data, _ := json.Marshal(b)
		r := productCall(h, "POST", path, string(data))
		if r.Code != status || !strings.Contains(r.Body.String(), contains) {
			t.Fatalf("%s got %d %s", path, r.Code, r.Body)
		}
	}
	schedule := map[string]any{"agentId": agent, "ownerUid": uid, "gatewayId": "gw1", "jobId": "daily", "accountId": "alice-coach", "routeKind": "user", "routeId": mm}
	check("/schedules/verify", schedule, 200, "schedule_not_registered")
	check("/schedules/register", schedule, 200, `"registered":true`)
	check("/schedules/verify", schedule, 200, `"authorized":true`)
	schedule["requesterSenderId"] = strings.Repeat("z", 26)
	check("/schedules/verify", schedule, 200, "requester_not_owner")
	schedule["requesterSenderId"] = mm
	s.schedule.Grant["accountId"] = "other"
	check("/schedules/verify", schedule, 200, "schedule_ledger_mismatch")
	// Omitting jobId (even with valid requesterSenderId) must be rejected 400 and never bypass GatewayTicket verification.
	noJob := map[string]any{"agentId": agent, "ownerUid": uid, "gatewayId": "gw1", "accountId": "alice-coach", "routeKind": "user", "routeId": mm, "requesterSenderId": mm}
	check("/schedules/verify", noJob, 400, "invalid_schedule_verification_input")
	noJob["jobId"] = ""
	check("/schedules/verify", noJob, 400, "invalid_schedule_verification_input")
	for i := 0; i < 2; i++ {
		if r := productCall(h, "DELETE", "/schedules/gw1/"+agent+"/daily", ""); r.Code != 204 {
			t.Fatal(r.Body)
		}
	}
	check("/schedules/verify", schedule, 200, "schedule_not_registered")
	owner.AccountLifecycle = &platformstate.AccountLifecycle{Status: "suspended"}
	check("/schedules/register", schedule, 200, "owner_not_assigned")
	owner.AccountLifecycle = nil
	a := map[string]any{"gatewayId": "gw1", "agentId": agent, "expectedOwnerUid": uid, "expectedAgentAccountId": "alice-coach", "expectedComputerInstanceId": "gce-vm:123", "expectedOwnerMattermostUserId": mm, "toolName": "browser", "approvalId": "fixture-approval-1", "ttlMs": 1000, "reviewer": map[string]any{"userId": "other"}}
	check("/approvals/verify-vm-reviewer", a, 200, "reviewer_not_owner")
	check("/approvals/vm", a, 200, `"recorded":false`)
	a["reviewer"] = map[string]any{"channel": map[string]any{"channel": "mattermost", "accountId": "alice-coach", "senderId": mm}}
	check("/approvals/verify-vm-reviewer", a, 200, `"authorized":true`)
	check("/approvals/vm", a, 201, `"recorded":true`)
	check("/approvals/vm", a, 409, "approval_already_exists")
	gateway := NewGatewayVmContextHandler(GatewayVmContextDeps{Store: s, Now: clock})
	consume := func(tool, contains string) {
		t.Helper()
		ctx := middleware.WithBoundTenant(context.Background(), middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1"})
		data, _ := json.Marshal(map[string]any{"agentId": agent, "toolName": tool, "approvalId": a["approvalId"], "expectedComputerInstanceId": "gce-vm:123"})
		req := httptest.NewRequest("POST", "/verify-approval", strings.NewReader(string(data))).WithContext(ctx)
		rec := httptest.NewRecorder()
		gateway.ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), contains) {
			t.Fatalf("consume got %d %s", rec.Code, rec.Body)
		}
	}
	consume("nodes", "approval_scope_mismatch")
	s.fleet.VM["instanceId"] = "124"
	consume("browser", "vm_instance_changed")
	s.fleet.VM["instanceId"] = "123"
	consume("browser", `"authorized":true`)
	consume("browser", "approval_already_used")
	a["approvalId"] = "fixture-approval-2"
	check("/approvals/vm", a, 201, `"recorded":true`)
	now += 1000
	consume("browser", "approval_expired")
}
