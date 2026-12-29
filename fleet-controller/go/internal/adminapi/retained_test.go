package adminapi

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestRetainedPrewarmLatestAttemptWins(t *testing.T) {
	gw := "g"
	op := platformstate.OperationRecord{Kind: "prewarm-gateway", GatewayID: &gw, Status: "succeeded", CreatedAt: 10, Input: map[string]any{"mode": "guest-release", "environmentRollout": true}, Output: map[string]any{"prewarmState": "parked", "release": 3}}
	if lastPrewarm([]platformstate.OperationRecord{op}, gw)["release"] != 3 {
		t.Fatal("missing prewarm")
	}
	next := op
	next.Status = "failed"
	next.CreatedAt++
	if lastPrewarm([]platformstate.OperationRecord{next, op}, gw) != nil {
		t.Fatal("stale prewarm")
	}
}

func TestRetainedCustomerOptionalManager(t *testing.T) {
	for _, manager := range []string{"", "cowboy", "operator", "unexpected"} {
		user := &platformstate.PlatformUserRecord{UID: "fixture"}
		user.OpenClaw.ManagedBy = manager
		for _, pinned := range []bool{true, false} {
			got := retainedCustomer(user, pinned)
			value, present := got["managedBy"]
			if present != (manager != "") || present && value != manager || got["durableSelection"] != pinned {
				t.Errorf("manager %q, pinned %t: got manager %v (present %t), pinned %v", manager, pinned, value, present, got["durableSelection"])
			}
		}
	}
}
