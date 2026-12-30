package provisioner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

type transferCron struct {
	GatewayRPCClient
	jobs    []scheduleRow
	last    scheduleRow
	writes  []string
	scratch map[string]string
}

func (c *transferCron) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: scheduleRow{"agents": scheduleRow{"entries": scheduleRow{"octogee-alice-proj-web-coach": scheduleRow{}, "octogee-other-coach": scheduleRow{}}}}}, nil
}
func (c *transferCron) SchedulerMigration(_ context.Context, b map[string]any) (map[string]any, error) {
	c.last = b
	return scheduleRow{"phase": b["phase"], "operationId": b["operationId"], "drained": true, "agentIds": b["agentIds"]}, nil
}
func (c *transferCron) CronRequest(_ context.Context, method string, b map[string]any) (any, error) {
	id := jobText(b, "id")
	if method == "cron.list" {
		jobs := []any{}
		offset := b["offset"].(int)
		for _, j := range c.jobs[offset:] {
			jobs = append(jobs, maps.Clone(j))
			break
		}
		return scheduleRow{"jobs": jobs, "hasMore": offset+1 < len(c.jobs), "nextOffset": offset + 1}, nil
	}
	if method == "cron.scratch.get" {
		if text, ok := c.scratch[id]; ok {
			return scheduleRow{"scratch": scheduleRow{"content": text, "revision": 1}}, nil
		}
		return scheduleRow{"scratch": nil}, nil
	}
	c.writes = append(c.writes, method+":"+id)
	switch method {
	case "cron.update":
		for _, j := range c.jobs {
			if j["id"] == id {
				maps.Copy(j, asMap(b["patch"]))
			}
		}
	case "cron.scratch.set":
		if b["expectedRevision"] != float64(0) {
			return nil, fmt.Errorf("bad scratch revision")
		}
		c.scratch[id] = jobText(b, "content")
	case "cron.remove":
		c.jobs = slices.DeleteFunc(c.jobs, func(j scheduleRow) bool { return j["id"] == id })
	case "cron.add":
		if b["enabled"] != false || b["id"] != nil || b["state"] != nil || !carriedScheduleKey(jobText(b, "declarationKey")) {
			return nil, fmt.Errorf("unfiltered restore")
		}
		row := maps.Clone(b)
		row["id"] = "new"
		c.jobs = append(c.jobs, row)
		return scheduleRow{"job": row, "created": true}, nil
	default:
		return nil, fmt.Errorf("unexpected %s", method)
	}
	return scheduleRow{"ok": true}, nil
}
func TestSignedScheduleTransfer(t *testing.T) {
	pub, key := testEd25519Pair(t)
	c := &transferCron{jobs: []scheduleRow{
		{"name": "other", "id": "foreign", "agentId": "octogee-other-coach"},
		{"name": "mine", "id": "job", "agentId": "octogee-alice-coach", "enabled": true, "state": scheduleRow{}, "payload": scheduleRow{"kind": "agentTurn"}},
		{"name": "local", "id": "host", "agentId": "octogee-alice-coach", "payload": scheduleRow{"kind": "script"}},
	}, scratch: map[string]string{"job": "state"}}
	m := &MigrationHTTPState{GatewayID: "gw", OpenClawDir: t.TempDir(), RPC: c, PublicKey: pub}
	send := func(route string, b scheduleRow, status int) scheduleRow {
		t.Helper()
		b["migrationId"], b["slug"] = "mig-fleet", "alice"
		data, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		path := "/" + route + "/gw"
		req := httptest.NewRequest("POST", path, bytes.NewReader(data))
		req.Header.Set("X-Fleet-Controller-Signature", SignFleetHTTPRequest(key, FleetHTTPRequest{Method: "POST", Path: path, JobID: "mig-fleet@gw", RawBody: string(data)}, time.Now().UnixMilli()))
		w := httptest.NewRecorder()
		if route == "scheduler" {
			m.HandleScheduler(w, req, "gw")
		} else {
			m.HandleSchedulesTransfer(w, req, "gw")
		}
		var out scheduleRow
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		if route == "schedules" && status == 200 && (out["slug"] != "alice" || out["migrationId"] != "mig-fleet" || out["op"] != b["op"]) {
			t.Fatalf("wrong acknowledgement %v", out)
		}
		return out
	}
	if !m.tryLockSlug("alice") {
		t.Fatal("could not reserve source")
	}
	send("schedules", scheduleRow{"op": "remove", "jobIds": []string{"job"}}, 409)
	send("schedules", scheduleRow{"op": "restore", "records": []any{}}, 409)
	m.unlockSlug("alice")
	if len(c.writes) != 0 {
		t.Fatal("schedule mutation escaped source lock", c.writes)
	}
	send("scheduler", scheduleRow{"phase": "stage"}, 400)
	send("scheduler", scheduleRow{"phase": "hold", "agentIds": []any{"octogee-other-coach"}}, 400)
	send("scheduler", scheduleRow{"phase": "export", "resolveAgentScope": true}, 200)
	if c.last["resolveAgentScope"] != nil || !slices.Equal(c.last["agentIds"].([]string), []string{"octogee-alice-coach", "octogee-alice-proj-web-coach"}) {
		t.Fatalf("wrong scope %v", c.last)
	}
	send("schedules", scheduleRow{"op": "restore", "records": []any{false}}, 400)
	snapshot := send("schedules", scheduleRow{"op": "snapshot"}, 200)
	records := snapshot["records"].([]any)
	if len(records) != 1 || len(snapshot["skipped"].([]any)) != 1 || asMap(records[0])["scratch"] != "state" || c.jobs[1]["enabled"] != false {
		t.Fatal(snapshot)
	}
	// A skipped job blocks the move before removal. Retrying rollback must
	// lift the original fence in place without creating a second job.
	for i := 0; i < 2; i++ {
		restored := send("schedules", scheduleRow{"op": "restore", "records": records}, 200)
		if restored["existing"] != float64(1) || restored["created"] != float64(0) || len(restored["failed"].([]any)) != 0 || c.jobs[1]["id"] != "job" || c.jobs[1]["enabled"] != true || c.scratch["job"] != "state" || !slices.Equal(c.writes, []string{"cron.update:job", "cron.update:job"}) {
			t.Fatal("rollback did not resume original schedule", restored, c.writes)
		}
	}
	c.writes = nil
	snapshot = send("schedules", scheduleRow{"op": "snapshot"}, 200)
	records = snapshot["records"].([]any)
	result := send("schedules", scheduleRow{"op": "remove", "jobIds": []string{"foreign", "job", "gone"}}, 200)
	if result["removed"] != float64(2) || len(result["failed"].([]any)) != 1 || c.jobs[0]["id"] != "foreign" {
		t.Fatal(result)
	}
	send("schedules", scheduleRow{"op": "check", "records": records}, 200)
	for i := 0; i < 2; i++ {
		// Simulate losing the acknowledgement before the controller commits.
		// Even a fresh supervisor must deduplicate against persisted cron state.
		m = &MigrationHTTPState{GatewayID: "gw", OpenClawDir: t.TempDir(), RPC: c, PublicKey: pub}
		result = send("schedules", scheduleRow{"op": "restore", "records": records}, 200)
		if result["created"] != float64(1-i) || result["existing"] != float64(i) || len(result["failed"].([]any)) != 0 || c.scratch["new"] != "state" || c.jobs[2]["enabled"] != true {
			t.Fatal(result)
		}
	}
	if !slices.Equal(c.writes, []string{"cron.update:job", "cron.remove:job", "cron.add:", "cron.scratch.set:new", "cron.update:new"}) {
		t.Fatal(c.writes)
	}
}
