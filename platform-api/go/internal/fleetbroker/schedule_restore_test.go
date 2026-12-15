package fleetbroker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func TestScheduleRestoreForReplacementPod(t *testing.T) {
	daily := writerJob("job-daily")
	daily["state"] = map[string]any{"nextRunAtMs": 900000}
	setup := func(t *testing.T) (*mockFleetStore, func(path, pod string, body string) checkpointReply) {
		s, b := snapshotFixture()
		clock := int64(1000000)
		deps := FleetDeps{Store: s, Now: func() time.Time { return time.UnixMilli(clock) }}
		post := func(path, pod, body string) checkpointReply {
			clock += 1000
			bound := b
			bound.PodUID, bound.PodName = pod, "octogee-gateway-gw1-"+pod
			s.fleet["gw1"].Kubernetes["observedAt"] = clock
			s.fleet["gw1"].Kubernetes["pods"] = []any{map[string]any{"uid": bound.PodUID, "name": bound.PodName}}
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			NewHandler(deps).ServeHTTP(res, req.WithContext(middleware.WithBoundTenant(req.Context(), bound)))
			var doc map[string]any
			_ = json.Unmarshal(res.Body.Bytes(), &doc)
			return checkpointReply{res.Code, doc}
		}
		if r := post("/schedule-checkpoint", "p1", scheduleReport(clock+1000, 2, daily)); r.code != 204 {
			t.Fatal(r)
		}
		return s, post
	}
	restore := `{"uid":"u1","assignmentEpoch":2}`
	refusedWith := func(t *testing.T, r checkpointReply, reason string) {
		t.Helper()
		if r.code != 409 || r.doc["error"] != "schedule_restore_refused" || r.doc["reason"] != reason {
			t.Fatal(r)
		}
	}
	t.Run("returns the recorded schedules with their ids and state to the replacement pod", func(t *testing.T) {
		s, post := setup(t)
		s.users["u1"].ScheduleCheckpoint["snapshot"].(map[string]any)["retainedJobIds"] = []any{"job-host"}
		r := post("/schedule-restore", "p2", restore)
		if r.code != 200 {
			t.Fatal(r)
		}
		snapshot := r.doc["snapshot"].(map[string]any)
		jobs := snapshot["jobs"].([]any)
		job := jobs[0].(map[string]any)
		if len(jobs) != 1 || job["id"] != "job-daily" || job["state"].(map[string]any)["nextRunAtMs"] != float64(900000) {
			t.Fatal(snapshot)
		}
		if _, retained := snapshot["retainedJobIds"]; retained {
			t.Fatal(snapshot)
		}
	})
	t.Run("does not replay a deletion from an unidentified writer", func(t *testing.T) {
		for _, writer := range []any{nil, "", "  ", 123} {
			s, post := setup(t)
			last := s.users["u1"].ScheduleCheckpoint
			if writer == nil {
				delete(last, "podUid")
			} else {
				last["podUid"] = writer
			}
			refusedWith(t, post("/schedule-restore", "p2", restore), "schedule_checkpoint_writer_unknown")
		}
	})
	t.Run("refuses the pod that recorded the schedules", func(t *testing.T) {
		_, post := setup(t)
		refusedWith(t, post("/schedule-restore", "p1", restore), "nothing_to_restore")
	})
	t.Run("refuses again once the replacement pod has reported every schedule", func(t *testing.T) {
		_, post := setup(t)
		if r := post("/schedule-restore", "p2", restore); r.code != 200 {
			t.Fatal(r)
		}
		if r := post("/schedule-checkpoint", "p2", scheduleReport(1004000, 2, daily)); r.code != 204 {
			t.Fatal(r)
		}
		refusedWith(t, post("/schedule-restore", "p2", restore), "nothing_to_restore")
	})
	t.Run("refuses an isolated gateway", func(t *testing.T) {
		s, post := setup(t)
		s.roots["gw1"].GatewayClass = "isolated"
		refusedWith(t, post("/schedule-restore", "p2", restore), "gateway_not_shared")
	})
	t.Run("refuses during a planned handoff", func(t *testing.T) {
		s, post := setup(t)
		s.assignments["gw1"][0].State = "quiescing"
		refusedWith(t, post("/schedule-restore", "p2", restore), "assignment_not_serving")
	})
	t.Run("refuses during a move or a restore fence", func(t *testing.T) {
		for _, fences := range []platformstate.UserFences{{Migration: map[string]any{"migrationId": "m1"}}, {RestoreFence: map[string]any{"at": 1}}} {
			s, post := setup(t)
			s.users["u1"].Fences = fences
			refusedWith(t, post("/schedule-restore", "p2", restore), "user_fenced")
		}
	})
	t.Run("refuses while a schedule transfer is unresolved", func(t *testing.T) {
		s, post := setup(t)
		s.transfers = []platformstate.ScheduleTransfer{{UID: "u1", MigrationID: "m1"}}
		refusedWith(t, post("/schedule-restore", "p2", restore), "schedule_transfer_unresolved")
	})
	t.Run("refuses another assignment epoch and an empty checkpoint", func(t *testing.T) {
		s, post := setup(t)
		refusedWith(t, post("/schedule-restore", "p2", `{"uid":"u1","assignmentEpoch":3}`), "assignment_not_owned")
		s.users["u1"].ScheduleCheckpoint["snapshot"].(map[string]any)["jobs"] = []any{}
		refusedWith(t, post("/schedule-restore", "p2", restore), "nothing_to_restore")
	})
	t.Run("refuses while the recording pod is still observed", func(t *testing.T) {
		s, post := setup(t)
		s.fleet["gw1"].Kubernetes["totalPods"] = 2
		refusedWith(t, post("/schedule-restore", "p2", restore), "kubernetes_writer_unobserved")
	})
}
