package fleetbroker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

const writerAgent = "octogee-alice-coach"

func scheduleReport(at int64, epoch int, jobs ...map[string]any) string {
	if jobs == nil {
		jobs = []map[string]any{}
	}
	body, _ := json.Marshal(map[string]any{"uid": "u1", "assignmentEpoch": epoch, "observedAt": at, "snapshot": map[string]any{
		"version": 1, "operationId": "op", "agentIds": []string{writerAgent, "octogee-alice-proj-p1-coach"}, "jobs": jobs, "scratch": []any{},
	}})
	return string(body)
}

func writerJob(id string, extra ...string) map[string]any {
	job := map[string]any{"id": id, "agentId": writerAgent}
	for i := 0; i+1 < len(extra); i += 2 {
		job[extra[i]] = extra[i+1]
	}
	return job
}

type checkpointReply struct {
	code int
	doc  map[string]any
}

func storedJobIDs(t *testing.T, s *mockFleetStore) []string {
	t.Helper()
	jobs, _ := s.users["u1"].ScheduleCheckpoint["snapshot"].(map[string]any)["jobs"].([]any)
	ids := []string{}
	for _, raw := range jobs {
		job, _ := raw.(map[string]any)
		ids = append(ids, fmt.Sprint(job["id"]))
	}
	return ids
}

func TestScheduleCheckpointReplacementPod(t *testing.T) {
	daily, weekly := writerJob("job-daily"), writerJob("job-weekly")
	setup := func(t *testing.T) (*mockFleetStore, func(at int64, epoch int, pod string, jobs ...map[string]any) checkpointReply) {
		s, b := snapshotFixture()
		clock := int64(1000000)
		deps := FleetDeps{Store: s, Now: func() time.Time { return time.UnixMilli(clock) }}
		post := func(at int64, epoch int, pod string, jobs ...map[string]any) checkpointReply {
			clock = at
			bound := b
			bound.PodUID, bound.PodName = pod, "octogee-gateway-gw1-"+pod
			s.fleet["gw1"].Kubernetes["observedAt"] = at
			s.fleet["gw1"].Kubernetes["pods"] = []any{map[string]any{"uid": bound.PodUID, "name": bound.PodName}}
			req := httptest.NewRequest(http.MethodPost, "/schedule-checkpoint", strings.NewReader(scheduleReport(at, epoch, jobs...)))
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			NewHandler(deps).ServeHTTP(res, req.WithContext(middleware.WithBoundTenant(req.Context(), bound)))
			var doc map[string]any
			_ = json.Unmarshal(res.Body.Bytes(), &doc)
			return checkpointReply{res.Code, doc}
		}
		return s, post
	}
	refused := func(t *testing.T, r checkpointReply) {
		t.Helper()
		if r.code != 409 || r.doc["reason"] != "schedule_checkpoint_missing_jobs" {
			t.Fatal(r)
		}
	}
	accepted := func(t *testing.T, r checkpointReply) {
		t.Helper()
		if r.code != 204 {
			t.Fatal(r)
		}
	}
	t.Run("keeps the recorded schedules when a replacement pod's first report is missing them", func(t *testing.T) {
		s, post := setup(t)
		accepted(t, post(1001000, 2, "p1", daily))
		refused(t, post(1002000, 2, "p2"))
		if ids := storedJobIDs(t, s); len(ids) != 1 || ids[0] != "job-daily" || s.users["u1"].ScheduleCheckpoint["podUid"] != "p1" {
			t.Fatal(s.users["u1"].ScheduleCheckpoint)
		}
	})
	t.Run("lets the recording pod update and delete its own schedules", func(t *testing.T) {
		s, post := setup(t)
		accepted(t, post(1001000, 2, "p1", daily, weekly))
		accepted(t, post(1002000, 2, "p1", weekly))
		accepted(t, post(1003000, 2, "p1"))
		if ids := storedJobIDs(t, s); len(ids) != 0 {
			t.Fatal(ids)
		}
	})
	t.Run("makes a replacement pod the writer once it reports every recorded schedule", func(t *testing.T) {
		s, post := setup(t)
		accepted(t, post(1001000, 2, "p1", daily))
		accepted(t, post(1002000, 2, "p2", daily, weekly))
		accepted(t, post(1003000, 2, "p2", weekly))
		if ids := storedJobIDs(t, s); len(ids) != 1 || ids[0] != "job-weekly" || s.users["u1"].ScheduleCheckpoint["podUid"] != "p2" {
			t.Fatal(s.users["u1"].ScheduleCheckpoint)
		}
	})
	t.Run("matches a restored schedule by its transfer declaration and a carried declaration by its key", func(t *testing.T) {
		_, post := setup(t)
		monitor := writerJob("job-monitor", "declarationKey", "octogee:coach-monitor:"+writerAgent)
		accepted(t, post(1001000, 2, "p1", daily, monitor))
		body, _ := json.Marshal([]string{writerAgent, "job-daily"})
		sum := sha256.Sum256(body)
		restored := writerJob("new-daily", "declarationKey", "octogee:transfer:"+hex.EncodeToString(sum[:]))
		accepted(t, post(1002000, 2, "p2", restored, writerJob("new-monitor", "declarationKey", "octogee:coach-monitor:"+writerAgent)))
	})
	t.Run("does not count a schedule of another agent with the same id", func(t *testing.T) {
		_, post := setup(t)
		accepted(t, post(1001000, 2, "p1", daily))
		refused(t, post(1002000, 2, "p2", map[string]any{"id": "job-daily", "agentId": "octogee-alice-proj-p1-coach"}))
	})
	t.Run("replaces a checkpoint from another assignment epoch or gateway", func(t *testing.T) {
		s, post := setup(t)
		s.users["u1"].ScheduleCheckpoint = map[string]any{"gatewayId": "gw1", "assignmentEpoch": 1, "observedAt": 1000000, "podUid": "p1",
			"snapshot": map[string]any{"version": 1, "operationId": "op", "agentIds": []any{writerAgent}, "jobs": []any{daily}, "scratch": []any{}}}
		accepted(t, post(1001000, 2, "p2"))
		s.users["u1"].ScheduleCheckpoint["gatewayId"], s.users["u1"].ScheduleCheckpoint["podUid"] = "gw0", "p1"
		s.users["u1"].ScheduleCheckpoint["snapshot"] = map[string]any{"version": 1, "operationId": "op", "agentIds": []any{writerAgent}, "jobs": []any{daily}, "scratch": []any{}}
		accepted(t, post(1002000, 2, "p2"))
		if s.users["u1"].ScheduleCheckpoint["gatewayId"] != "gw1" || len(storedJobIDs(t, s)) != 0 {
			t.Fatal(s.users["u1"].ScheduleCheckpoint)
		}
	})
	t.Run("accepts a report that drops a job from a checkpoint with no recorded pod, and records the reporting pod", func(t *testing.T) {
		s, post := setup(t)
		s.users["u1"].ScheduleCheckpoint = map[string]any{"gatewayId": "gw1", "assignmentEpoch": 2, "observedAt": 1000000,
			"snapshot": map[string]any{"version": 1, "operationId": "op", "agentIds": []any{writerAgent}, "jobs": []any{daily, weekly}, "scratch": []any{}}}
		accepted(t, post(1001000, 2, "p1", daily))
		if ids := storedJobIDs(t, s); len(ids) != 1 || ids[0] != "job-daily" || s.users["u1"].ScheduleCheckpoint["podUid"] != "p1" {
			t.Fatal(s.users["u1"].ScheduleCheckpoint)
		}
		refused(t, post(1002000, 2, "p2"))
		if ids := storedJobIDs(t, s); len(ids) != 1 || s.users["u1"].ScheduleCheckpoint["podUid"] != "p1" {
			t.Fatal(s.users["u1"].ScheduleCheckpoint)
		}
	})
	t.Run("treats a malformed stored checkpoint as nothing recorded", func(t *testing.T) {
		for _, stored := range []any{
			"not a snapshot",
			map[string]any{"version": 1, "operationId": "op", "agentIds": []any{writerAgent}, "jobs": []any{"job-daily"}, "scratch": []any{}},
			map[string]any{"version": 1, "operationId": "op", "agentIds": []any{writerAgent}, "jobs": []any{map[string]any{"id": 7, "agentId": writerAgent}}, "scratch": []any{}},
			map[string]any{"version": 1, "operationId": "op", "agentIds": []any{writerAgent}, "jobs": []any{map[string]any{"id": "job-daily"}}, "scratch": []any{}},
		} {
			s, post := setup(t)
			s.users["u1"].ScheduleCheckpoint = map[string]any{"gatewayId": "gw1", "assignmentEpoch": 2, "observedAt": 1000000, "podUid": "p1", "snapshot": stored}
			accepted(t, post(1001000, 2, "p2"))
			if s.users["u1"].ScheduleCheckpoint["podUid"] != "p2" {
				t.Fatal(s.users["u1"].ScheduleCheckpoint)
			}
		}
	})
	t.Run("lets any eligible pod replace a checkpoint without schedules", func(t *testing.T) {
		s, post := setup(t)
		accepted(t, post(1001000, 2, "p1"))
		accepted(t, post(1002000, 2, "p2"))
		if s.users["u1"].ScheduleCheckpoint["podUid"] != "p2" {
			t.Fatal(s.users["u1"].ScheduleCheckpoint)
		}
	})
	t.Run("records no pod on a workspace checkpoint", func(t *testing.T) {
		s, b := snapshotFixture()
		deps := FleetDeps{Store: s, Now: func() time.Time { return time.UnixMilli(1000000) }}
		postFleet(t, deps, b, "/workspace-checkpoint", `{"uid":"u1","assignmentEpoch":2,"observedAt":999999,"commits":{"workspace":"`+fmt.Sprintf("%040d", 0)+`"}}`, 204)
		if _, has := s.users["u1"].WorkspaceCheckpoint["podUid"]; has {
			t.Fatal(s.users["u1"].WorkspaceCheckpoint)
		}
	})
}
