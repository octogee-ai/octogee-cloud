package adminapi

import (
	"strings"
	"testing"
)

func TestRebuildApprovalGolden(t *testing.T) {
	const agent = "octogee-alice-coach"
	jobs := []any{map[string]any{"id": "b", "agentId": agent}, map[string]any{"id": "a", "agentId": agent}}
	scratch := map[string]any{"jobId": "b", "content": "a&b", "revision": 1, "updatedAtMs": 1, "sourceSha256": nil}
	snapshot := map[string]any{"version": 1, "operationId": "checkpoint", "jobs": jobs, "scratch": []any{scratch}, "agentIds": []any{agent}, "retainedJobIds": []any{"c"}}
	digest := func() string {
		p := RebuildPlan{Snapshot: snapshot}
		if !p.parseSchedule("alice", "", "") {
			return ""
		}
		if strings.Join(p.HeldIDs(), ",") != "a,b,c" {
			t.Fatal(p.Held)
		}
		return p.ScheduleHash
	}
	const expected = "422dfe1846040f217dc2db81c3a89605377d4f2db5d639ad630aa618cf6d3f30"
	if got := digest(); got != expected {
		t.Fatal(got)
	}
	jobs[0], jobs[1] = jobs[1], jobs[0]
	scratch["updatedAtMs"] = 2
	snapshot["operationId"] = "mig-next"
	if got := digest(); got != expected {
		t.Fatal(got)
	}
	scratch["content"] = "different"
	if got := digest(); got == "" || got == expected {
		t.Fatal(got)
	}
	jobs[0].(map[string]any)["agentId"] = "octogee-other-coach"
	if digest() != "" {
		t.Fatal("accepted foreign scheduler job")
	}
}
func TestRebuildScheduleReauthorization(t *testing.T) {
	const agent = "octogee-alice-coach"
	channel := strings.Repeat("a", 26)
	job := map[string]any{"agentId": agent, "declarationKey": "octogee:coach-monitor:" + agent, "enabled": false, "delivery": map[string]any{"to": "channel:wrong"}}
	if restoreDeclaration(job, "alice", "", "") != nil {
		t.Fatal("missing delivery authority")
	}
	def := restoreDeclaration(job, "alice", channel, "")
	if def["enabled"] != false || rebuildMap(def["delivery"])["to"] != "channel:"+channel {
		t.Fatal(def)
	}
	job["declarationKey"] = "octogee:owner-automation:" + agent + ":custom"
	if restoreDeclaration(job, "alice", channel, "sender") != nil {
		t.Fatal("unverified owner declaration")
	}
}
