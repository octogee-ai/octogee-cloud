package fleetbroker

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func custodyFixture() (*mockFleetStore, middleware.BoundTenant, FleetDeps) {
	s, b := snapshotFixture()
	return s, b, FleetDeps{Store: s, Now: func() time.Time { return time.UnixMilli(1000000) }}
}

func workspaceReport(at int64, commit int) string {
	return fmt.Sprintf(`{"uid":"u1","assignmentEpoch":2,"observedAt":%d,"commits":{"workspace":"%040d"}}`, at, commit)
}

func TestDelayedEarlierCaptureKeepsTheNewerCheckpoint(t *testing.T) {
	s, b, deps := custodyFixture()
	postFleet(t, deps, b, "/workspace-checkpoint", workspaceReport(999000, 1), 204)
	postFleet(t, deps, b, "/schedule-checkpoint", scheduleReport(999000, 2, writerJob("job-new")), 204)
	workspace, schedule := s.users["u1"].WorkspaceCheckpoint, s.users["u1"].ScheduleCheckpoint
	for _, at := range []int64{998000, 999000} {
		postFleet(t, deps, b, "/workspace-checkpoint", workspaceReport(at, 2), 204)
		postFleet(t, deps, b, "/schedule-checkpoint", scheduleReport(at, 2, writerJob("job-old")), 204)
		if !reflect.DeepEqual(s.users["u1"].WorkspaceCheckpoint, workspace) || !reflect.DeepEqual(s.users["u1"].ScheduleCheckpoint, schedule) {
			t.Fatalf("a capture from %d replaced the one from 999000: %v %v", at, s.users["u1"].WorkspaceCheckpoint, s.users["u1"].ScheduleCheckpoint)
		}
	}
	postFleet(t, deps, b, "/workspace-checkpoint", workspaceReport(999500, 3), 204)
	if at := s.users["u1"].WorkspaceCheckpoint["observedAt"]; !sameInt(at, 999500) {
		t.Fatalf("a later capture was not recorded: %v", at)
	}
}

func TestOnlyTheRecordedEphemeralWriterCheckpoints(t *testing.T) {
	size := 20
	for _, tc := range []struct {
		name     string
		writer   func(middleware.BoundTenant) recoveryObject
		accepted bool
	}{
		{"the recorded pod", func(b middleware.BoundTenant) recoveryObject {
			return recoveryObject{"podUid": b.PodUID, "podName": b.PodName}
		}, true},
		{"a replacement pod with the same name", func(b middleware.BoundTenant) recoveryObject {
			return recoveryObject{"podUid": "earlier", "podName": b.PodName}
		}, false},
		{"another pod name with the same identity", func(b middleware.BoundTenant) recoveryObject {
			return recoveryObject{"podUid": b.PodUID, "podName": "octogee-gateway-gw1-1"}
		}, false},
		{"a pod that was excluded", func(b middleware.BoundTenant) recoveryObject {
			return recoveryObject{"podUid": b.PodUID, "podName": b.PodName, "exclusion": recoveryObject{"operationId": "op"}}
		}, false},
		{"a pod before any writer is recorded", func(middleware.BoundTenant) recoveryObject { return nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, b, deps := custodyFixture()
			s.roots["gw1"].Allocation = &platformstate.IsolatedGatewayAllocation{LeaseID: "lease", Generation: 1, ClaimedByUID: "u1", EphemeralHomeGiB: &size}
			s.roots["gw1"].EphemeralWriter = tc.writer(b)
			status := 409
			if tc.accepted {
				status = 204
			}
			for path, body := range map[string]string{"/workspace-checkpoint": workspaceReport(999000, 1), "/schedule-checkpoint": scheduleReport(999000, 2)} {
				if doc := postFleet(t, deps, b, path, body, status); !tc.accepted && doc["reason"] != "ephemeral_writer_mismatch" {
					t.Errorf("%s: %v", path, doc)
				}
			}
			if u := s.users["u1"]; (u.WorkspaceCheckpoint != nil) != tc.accepted || (u.ScheduleCheckpoint != nil) != tc.accepted {
				t.Errorf("stored %v %v", u.WorkspaceCheckpoint, u.ScheduleCheckpoint)
			}
		})
	}
}

func TestQuiescingSourceSavesItsWorkspaceButNotItsSchedules(t *testing.T) {
	for state, workspace := range map[string]bool{"serving": true, "quiescing": true, "migrating": false} {
		s, b, deps := custodyFixture()
		s.assignments["gw1"][0].State = state
		save := func(path, body string, accepted bool) {
			t.Helper()
			status := 409
			if accepted {
				status = 204
			}
			if doc := postFleet(t, deps, b, path, body, status); !accepted && doc["reason"] != "assignment_not_serving" {
				t.Errorf("%s %s: %v", state, path, doc)
			}
		}
		save("/workspace-checkpoint", workspaceReport(999000, 1), workspace)
		save("/schedule-checkpoint", scheduleReport(999000, 2), state == "serving")
		if u := s.users["u1"]; (u.WorkspaceCheckpoint != nil) != workspace || (u.ScheduleCheckpoint != nil) != (state == "serving") {
			t.Errorf("%s stored %v %v", state, u.WorkspaceCheckpoint, u.ScheduleCheckpoint)
		}
	}
}
