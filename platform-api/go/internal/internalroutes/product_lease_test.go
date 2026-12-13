package internalroutes

import (
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"strings"
	"testing"
	"time"
)

func TestProductLeaseRequestsAndActivity(t *testing.T) {
	slug := "alice"
	user := &platformstate.PlatformUserRecord{UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw-source"}}
	store := &mockPlatformStore{users: map[string]*platformstate.PlatformUserRecord{"u1": user}, accounts: map[string]*platformstate.UserAccountRecord{}}
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store, Now: func() time.Time { return time.UnixMilli(500) }})
	check := func(method, action, b string, status int, contains string) {
		t.Helper()
		rec := productCall(h, method, "/users/u1/"+action, b)
		if rec.Code != status || !strings.Contains(rec.Body.String(), contains) {
			t.Fatalf("%s %s got %d %s", action, b, rec.Code, rec.Body)
		}
	}
	check("POST", "runtime-activity", `{}`, 200, `"recorded":false`)
	const lease = "activation-lease"
	check("POST", lease, `{"leaseId":"l1","generation":1,"expectedLeaseId":null,"expectedGeneration":null,"metadata":{"eventKey":"e1","cause":"chat","createdBy":"u1"},"sizingKey":"pro","sizingTier":"m"}`, 200, `"requestedAt":500`)
	first := user.ActivationLease
	if first["cause"] != "chat" || first["requestedBy"] != "u1" || first["entitlementTier"] != "pro" || first["builderSlug"] != "alice" {
		t.Fatal(first)
	}
	check("POST", lease, `{"expectedLeaseId":null}`, 409, "fence_mismatch")
	check("POST", lease, `{"expectedGeneration":3}`, 409, "fence_mismatch")
	check("POST", lease, `{"expectedStatuses":["parked"]}`, 409, "fence_mismatch")
	check("POST", lease, `{"generation":1.5}`, 400, "invalid_activation_lease")
	check("POST", lease, `{"status":"active","leaseId":"l1","generation":1,"targetGatewayId":"gw-target","sourceGatewayId":"gw-source","sourceAssignmentEpoch":3}`, 200, `"eventKey":"e1"`)
	check("POST", lease, `{"lastActiveAt":900}`, 200, `"status":"active"`)
	check("POST", "runtime-activity", `{"activeAt":899}`, 200, `"activeAt":900`)
	check("POST", "runtime-activity", `{"activeAt":950,"source":"chat"}`, 200, `"activeAt":950`)
	user.ActivationLease["status"] = "returning"
	user.ActivationLease["returnOperationId"] = "return-1"
	check("POST", lease, `{"metadata":{"cause":"chat","eventKey":"new","observedAt":955}}`, 200, `"pendingDemand":{`)
	check("POST", lease, `{"metadata":{"cause":"manual","eventKey":"old","observedAt":901}}`, 200, `"eventKey":"new"`)
	returning := user.ActivationLease
	if returning["returnOperationId"] != "return-1" || returning["targetGatewayId"] != "gw-target" || returning["sourceGatewayId"] != "gw-source" || agentNumber(returning["sourceAssignmentEpoch"]) != 3 || returning["lastActivitySource"] != "chat" || returning["leaseId"] != "l1" || agentNumber(returning["generation"]) != 1 {
		t.Fatal(returning)
	}
	user.ActivationLease["status"] = "parked"
	check("POST", lease, `{}`, 200, `"sourceAssignmentEpoch":7`)
	if user.ActivationLease["leaseId"] == "l1" || agentNumber(user.ActivationLease["generation"]) != 2 || user.ActivationLease["status"] != "requested" {
		t.Fatal(user.ActivationLease)
	}
	check("PUT", "account", `{"name":"Alice","email":"user@example.test"}`, 201, `"createdAt":500`)
	check("PUT", "account", `{"name":"Ignored","email":"other@example.test"}`, 200, `"name":"Alice"`)
	check("PATCH", "account", `{"displayName":" Alice A "}`, 200, `"displayName":"Alice A"`)
	check("PATCH", "account", `{"avatarObjectPath":"a/../b"}`, 400, "invalid_account_input")
	check("PUT", "agent-identity", `{"name":"Coach","syncMattermost":false}`, 200, `"mattermostDisplayNameSynced":false`)
}
func TestModelSummary(t *testing.T) {
	links := []map[string]any{{"provider": "openai", "status": "disconnected", "updatedAt": 20}, {"provider": "anthropic", "status": "connected", "updatedAt": 10}}
	summary := publicCredential("u1", nil, links)
	if summary["provider"] != "anthropic" || summary["mode"] != "oauth" || summary["connected"] != true || summary["updatedAt"] != 20 {
		t.Fatal(summary)
	}
}
