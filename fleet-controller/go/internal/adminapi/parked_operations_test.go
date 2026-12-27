package adminapi

import (
	"encoding/json"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestParkedOperationViewsMatchTheOperatorListingContract(t *testing.T) {
	waiting, parkedWait := "migration shared-a → shared-b", "parked; an operator resumes it"
	started := int64(900)
	park := func(queued ...any) map[string]any {
		return map[string]any{
			"reason": "repeated-failure", "repeatedError": "migrate-user failed (abc)", "lastError": "migrate-user failed (abc)",
			"attempts": json.Number("8"), "consecutiveFailures": json.Number("6"), "parkedAt": json.Number("1000"),
			"queuedBehind": queued, "auditId": "audit-park",
		}
	}
	resumed := park()
	resumed["resumedAt"] = json.Number("1500")
	active := []platformstate.OperationRecord{
		{ID: "placement-parked", Kind: "migrate-user", Status: "pending", WaitingOn: &parkedWait,
			Input:     map[string]any{"uid": "uid-1", "fromGatewayId": "shared-a", "toGatewayId": "shared-b"},
			StallPark: park("placement-queued", "placement-started", "placement-gone")},
		{ID: "placement-queued", Kind: "migrate-user", Status: "pending", WaitingOn: &waiting},
		{ID: "placement-started", Kind: "migrate-user", Status: "running", StartedAt: &started},
		{ID: "retire-parked", Kind: "retire-gateway", Status: "pending", WaitingOn: &parkedWait,
			Input: map[string]any{"gatewayId": "shared-a"}, StallPark: park()},
		{ID: "placement-resumed", Kind: "migrate-user", Status: "pending", StallPark: resumed},
		{ID: "placement-plain", Kind: "migrate-user", Status: "pending"},
	}

	raw, err := json.Marshal(map[string]any{"operations": parkedOperationViews(active, 61_000)})
	if err != nil {
		t.Fatal(err)
	}
	var listing struct {
		Operations []struct {
			OperationID   string  `json:"operationId"`
			Kind          string  `json:"kind"`
			UID           *string `json:"uid"`
			FromGatewayID *string `json:"fromGatewayId"`
			ToGatewayID   *string `json:"toGatewayId"`
			GatewayID     *string `json:"gatewayId"`
			ParkedForMs   int64   `json:"parkedForMs"`
			Park          struct {
				Reason              string  `json:"reason"`
				RepeatedError       *string `json:"repeatedError"`
				Attempts            int     `json:"attempts"`
				ConsecutiveFailures int     `json:"consecutiveFailures"`
			} `json:"park"`
			QueuedBehind []struct{ ID, Kind, WaitingOn string } `json:"queuedBehind"`
		} `json:"operations"`
	}
	if err := json.Unmarshal(raw, &listing); err != nil {
		t.Fatal(err)
	}
	if len(listing.Operations) != 2 {
		t.Fatalf("listed %d operations, want the two unresumed parks: %s", len(listing.Operations), raw)
	}
	move, retire := listing.Operations[0], listing.Operations[1]
	if move.OperationID != "placement-parked" || move.Kind != "migrate-user" || move.ParkedForMs != 60_000 ||
		move.UID == nil || *move.UID != "uid-1" || move.FromGatewayID == nil || *move.FromGatewayID != "shared-a" ||
		move.ToGatewayID == nil || *move.ToGatewayID != "shared-b" || move.GatewayID != nil {
		t.Fatalf("parked move summary = %s", raw)
	}
	if move.Park.Reason != "repeated-failure" || move.Park.Attempts != 8 || move.Park.ConsecutiveFailures != 6 ||
		move.Park.RepeatedError == nil || *move.Park.RepeatedError != "migrate-user failed (abc)" {
		t.Fatalf("park detail = %s", raw)
	}
	if len(move.QueuedBehind) != 1 || move.QueuedBehind[0].ID != "placement-queued" ||
		move.QueuedBehind[0].Kind != "migrate-user" || move.QueuedBehind[0].WaitingOn != waiting {
		t.Fatalf("queued behind = %s", raw)
	}
	if retire.OperationID != "retire-parked" || retire.GatewayID == nil || *retire.GatewayID != "shared-a" ||
		retire.FromGatewayID != nil || retire.QueuedBehind == nil || len(retire.QueuedBehind) != 0 {
		t.Fatalf("parked retire summary = %s", raw)
	}

	empty, err := json.Marshal(parkedOperationViews(nil, 61_000))
	if err != nil || string(empty) != "[]" {
		t.Fatalf("empty listing = %s, %v", empty, err)
	}
}
