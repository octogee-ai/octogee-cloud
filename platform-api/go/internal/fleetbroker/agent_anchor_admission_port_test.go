package fleetbroker

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func isolatedAnchorFixture() (*anchorFixture, middleware.BoundTenant) {
	store, b := snapshotFixture()
	owner, slug := "u1", "alice"
	root := store.roots["gw1"]
	root.GatewayClass, root.OwnerUID, root.BuilderSlug = "isolated", &owner, &slug
	return &anchorFixture{recoveryFixture: &recoveryFixture{mockFleetStore: store}}, b
}

func TestIsolatedAgentAnchorsAdmitOnlyTheObservedWriterOfTheServingAssignment(t *testing.T) {
	base := func() recoveryObject {
		return recoveryObject{"revisionId": "gw1", "slug": "alice", "uid": "u1", "assignmentEpoch": 2, "assignmentState": "serving",
			"configuredAgentIds": []string{"octogee-alice-coach"}, "anchors": []any{testAnchor("1", "abc")}}
	}
	t.Run("the observed writer reads and reports", func(t *testing.T) {
		f, b := isolatedAnchorFixture()
		raw, _ := json.Marshal(base())
		d := FleetDeps{Store: f, Now: func() time.Time { return time.UnixMilli(1000000) }}
		postFleet(t, d, b, "/agent-anchors/report", string(raw), 204)
		if read := postFleet(t, d, b, "/agent-anchors/read", string(raw), 200); len(read["anchors"].([]any)) != 1 || len(f.rows) != 1 {
			t.Fatalf("read %v rows %v", read, f.rows)
		}
	})
	for _, tc := range []struct {
		name   string
		change func(*anchorFixture, *recoveryObject, *string)
	}{
		{"another authenticated pod", func(_ *anchorFixture, _ *recoveryObject, pod *string) { *pod = "p9" }},
		{"a replaced pod", func(f *anchorFixture, _ *recoveryObject, _ *string) {
			f.fleet["gw1"].Kubernetes["pods"] = []any{map[string]any{"uid": "p9", "name": "octogee-gateway-gw1-1"}}
		}},
		{"a stale pod observation", func(f *anchorFixture, _ *recoveryObject, _ *string) {
			f.fleet["gw1"].Kubernetes["observedAt"] = 1000000 - 180001
		}},
		{"a retired gateway", func(f *anchorFixture, _ *recoveryObject, _ *string) { f.roots["gw1"].DesiredStatus = "retired" }},
		{"a user mirrored on another gateway", func(f *anchorFixture, _ *recoveryObject, _ *string) {
			f.users["u1"].Gateway = &platformstate.IsolatedGatewayMirror{GatewayID: "other-gateway"}
		}},
		{"a stale assignment epoch", func(_ *anchorFixture, body *recoveryObject, _ *string) { (*body)["assignmentEpoch"] = 1 }},
		{"another user", func(_ *anchorFixture, body *recoveryObject, _ *string) { (*body)["uid"] = "uid-other" }},
		{"a user in a move", func(f *anchorFixture, _ *recoveryObject, _ *string) {
			f.users["u1"].Fences.Migration = map[string]any{"migrationId": "m1"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, route := range []string{"read", "report"} {
				f, b := isolatedAnchorFixture()
				body := base()
				pod := b.PodUID
				tc.change(f, &body, &pod)
				b.PodUID = pod
				raw, _ := json.Marshal(body)
				postFleet(t, FleetDeps{Store: f, Now: func() time.Time { return time.UnixMilli(1000000) }}, b, "/agent-anchors/"+route, string(raw), 403)
				if len(f.rows) != 0 {
					t.Fatalf("%s wrote %v", route, f.rows)
				}
			}
		})
	}
}

func TestIsolatedAgentAnchorsNeverServeOrReplaceAnAnchorFromAnOlderAssignment(t *testing.T) {
	f, b := isolatedAnchorFixture()
	gw, epoch := "gw1", 1
	stale := agentRow{Kind: "agent", AgentID: "octogee-alice-coach", GatewayID: &gw, AssignmentEpoch: &epoch, StoreID: stringField(testAnchor("1", "abc"), "storeId"), Schema: "abc", RecordedAt: 900000}
	f.rows = []agentRow{stale}
	body := recoveryObject{"revisionId": "gw1", "slug": "alice", "uid": "u1", "assignmentEpoch": 2, "assignmentState": "serving",
		"configuredAgentIds": []string{"octogee-alice-coach"}, "anchors": []any{testAnchor("1", "abc")}}
	raw, _ := json.Marshal(body)
	d := FleetDeps{Store: f, Now: func() time.Time { return time.UnixMilli(1000000) }}
	read := postFleet(t, d, b, "/agent-anchors/read", string(raw), 200)
	if anchors, _ := read["anchors"].([]any); len(anchors) != 0 {
		t.Fatalf("served an older assignment's anchor: %v", read)
	}
	postFleet(t, d, b, "/agent-anchors/report", string(raw), 409)
	if !reflect.DeepEqual(f.rows, []agentRow{stale}) {
		t.Fatalf("older anchor replaced: %+v", f.rows)
	}
}

func TestIsolatedSourceAnchorReadsFollowTheExactRunningMove(t *testing.T) {
	setup := func() (*anchorFixture, middleware.BoundTenant) {
		f, src, _ := migrationFixture()
		root, rt, user := f.roots[src.GatewayID], f.fleet[src.GatewayID], f.users["u1"]
		root.GatewayClass, root.OwnerUID, root.BuilderSlug, root.LiveRelease = "isolated", &user.UID, user.Slug, &root.DesiredRelease
		cluster := "cluster"
		rt.Runtime = &cluster
		rt.Kubernetes = recoveryObject{"status": "not-ready", "totalPods": 1, "observedAt": 990000, "pods": []any{recoveryObject{"name": src.PodName, "uid": src.PodUID}}}
		return f, src
	}
	read := func() recoveryObject { return recoveryObject{"migrationId": "mig-test", "uid": "u1"} }
	f, src := setup()
	anchorCall(t, f, src, read(), 200)
	report := read()
	report["anchors"] = []any{testAnchor("1", "abc")}
	rows := len(f.rows)
	anchorCall(t, f, src, report, 403)
	if len(f.rows) != rows {
		t.Fatalf("a move granted an anchor report: %v", f.rows)
	}
	for _, tc := range []struct {
		name   string
		change func(*anchorFixture, *middleware.BoundTenant, recoveryObject)
	}{
		{"another pod", func(_ *anchorFixture, b *middleware.BoundTenant, _ recoveryObject) { b.PodUID = "p9" }},
		{"another owner", func(_ *anchorFixture, _ *middleware.BoundTenant, body recoveryObject) { body["uid"] = "uid-other" }},
		{"another assignment epoch", func(_ *anchorFixture, _ *middleware.BoundTenant, body recoveryObject) { body["assignmentEpoch"] = 1 }},
		{"another operation", func(_ *anchorFixture, _ *middleware.BoundTenant, body recoveryObject) {
			body["migrationId"] = "mig-some-other-operation"
		}},
		{"a claim not yet started", func(f *anchorFixture, _ *middleware.BoundTenant, _ recoveryObject) {
			f.operation.Status, f.operation.StartedAt = "pending", nil
		}},
		{"a committed cutover", func(f *anchorFixture, _ *middleware.BoundTenant, _ recoveryObject) {
			at := int64(999999)
			f.operation.CutoverCommittedAt = &at
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, src := setup()
			body := read()
			tc.change(f, &src, body)
			anchorCall(t, f, src, body, 403)
		})
	}
}

func TestSharedSourceAnchorReadsAfterAFailedMoveOnlyWhileStranded(t *testing.T) {
	stranded := func() (*anchorFixture, middleware.BoundTenant) {
		f, src, _ := migrationFixture()
		rolledBack := false
		f.operation.Status, f.operation.RolledBack = "failed", &rolledBack
		return f, src
	}
	f, src := stranded()
	got := anchorCall(t, f, src, recoveryObject{"migrationId": "mig-test"}, 200)
	if !sameInt(asObject(got["migration"])["claimStartedAt"], 800000) {
		t.Fatalf("stranded read %v", got)
	}
	f, src, _ = migrationFixture()
	f.assignments["shared-a"][0].State = "serving"
	anchorCall(t, f, src, recoveryObject{"migrationId": "mig-test"}, 403)
	for _, tc := range []struct {
		name   string
		change func(*platformstate.OperationRecord)
	}{
		{"rolled back", func(op *platformstate.OperationRecord) { yes := true; op.RolledBack = &yes }},
		{"failed without a recorded rollback outcome", func(op *platformstate.OperationRecord) { op.RolledBack = nil }},
		{"failed with the scheduler handoff released", func(op *platformstate.OperationRecord) { yes := true; op.SchedulerHandoffReleased = &yes }},
		{"failed with no claim start", func(op *platformstate.OperationRecord) { op.StartedAt, op.AttemptHistory = nil, nil }},
		{"failed after a committed cutover", func(op *platformstate.OperationRecord) { at := int64(999985); op.CutoverCommittedAt = &at }},
		{"pending", func(op *platformstate.OperationRecord) { op.Status, op.StartedAt, op.RolledBack = "pending", nil, nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, src := stranded()
			tc.change(f.operation)
			anchorCall(t, f, src, recoveryObject{"migrationId": "mig-test"}, 403)
		})
	}
}
