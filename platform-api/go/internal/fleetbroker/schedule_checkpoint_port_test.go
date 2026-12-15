package fleetbroker

import (
	"reflect"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestScheduleCheckpointNamesTheReasonItRefusesAWriter(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fences platformstate.UserFences
	}{
		{"scheduler retirement pending", platformstate.UserFences{PendingNativeSchedulerRetirement: map[string]any{"uid": "u1", "slug": "alice"}}},
		{"move in progress", platformstate.UserFences{Migration: map[string]any{"migrationId": "m1"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, b := snapshotFixture()
			s.users["u1"].Fences = tc.fences
			s.fleet["gw1"].Kubernetes["observedAt"] = 1000000
			deps := FleetDeps{Store: s, Now: func() time.Time { return time.UnixMilli(1001000) }}
			got := postFleet(t, deps, b, "/schedule-checkpoint", scheduleReport(1000500, 2, writerJob("job-daily")), 409)
			if !reflect.DeepEqual(got, map[string]any{"error": "schedule_checkpoint_writer_conflict", "reason": "user_fenced"}) || s.users["u1"].ScheduleCheckpoint != nil {
				t.Fatalf("checkpoint = %v, stored %v", got, s.users["u1"].ScheduleCheckpoint)
			}
		})
	}
}
