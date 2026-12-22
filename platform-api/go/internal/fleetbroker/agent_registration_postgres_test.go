package fleetbroker

import (
	"slices"
	"testing"
)

func TestPostgresGatewayCannotAddAgentsWhileAMoveHoldsTheUser(t *testing.T) {
	f := newPostgresScheduleFixture(t)
	b := f.observe(t, 1000000, "p1")
	report := func(id string, status int) {
		t.Helper()
		body := postFleet(t, f.deps, b, "/set-agent-ids", `{"uid":"u1","agentIds":["`+id+`"]}`, status)
		if status == 409 && body["error"] != "owner_moving" {
			t.Fatal(body)
		}
	}
	report("octogee-alice-coach", 204)
	if err := f.db.Users.SetFence(t.Context(), "u1", "migration", map[string]any{"operationId": "parked-move", "state": "preparing", "startedAt": 1}, "absent"); err != nil {
		t.Fatal(err)
	}
	report("octogee-alice-coach", 204)
	report("octogee-alice-proj-new-coach", 409)
	u, err := f.db.Users.Get(t.Context(), "u1")
	if err != nil || !slices.Equal(u.Agents.AgentIDs, []string{"octogee-alice-coach"}) {
		t.Fatalf("agents=%v err=%v", u.Agents.AgentIDs, err)
	}
}
