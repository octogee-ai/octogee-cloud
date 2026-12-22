package fleetbroker

import (
	"context"
	"encoding/json"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

type anchorFixture struct {
	*recoveryFixture
	rows    []agentRow
	patches int
	retired map[string]bool
}

func (f *anchorFixture) Transaction(_ context.Context, _ string, fn func(FleetBrokerStore) error) error {
	return fn(f)
}
func (f *anchorFixture) ReadTransaction(_ context.Context, _ string, fn func(FleetBrokerStore) error) error {
	return fn(f)
}
func (f *anchorFixture) anchors(context.Context, string) ([]agentRow, error) {
	return slices.Clone(f.rows), nil
}
func (f *anchorFixture) retiredProjectStores(context.Context, string, []string) (map[string]bool, error) {
	return f.retired, nil
}
func (f *anchorFixture) allAssignments(_ context.Context, uid string) (out []platformstate.GatewayAssignment, err error) {
	for _, rows := range f.assignments {
		for _, a := range rows {
			if a.UID == uid {
				out = append(out, a)
			}
		}
	}
	return
}
func (f *anchorFixture) recordAnchor(_ context.Context, _ string, row agentRow) error {
	f.deleteAnchor(nil, "", anchorKey(row))
	f.rows = append(f.rows, row)
	return nil
}
func (f *anchorFixture) deleteAnchor(_ context.Context, _ string, key string) error {
	f.rows = slices.DeleteFunc(f.rows, func(row agentRow) bool { return anchorKey(row) == key })
	return nil
}
func (f *anchorFixture) patchReceipt(_ context.Context, op *platformstate.OperationRecord, r recoveryObject) error {
	var wire recoveryObject
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &wire); err != nil {
		return err
	}
	op.RestoreAttempt["freshRuntimeStoreReceipt"] = wire
	f.patches++
	return nil
}
func testAnchor(id, schema string) recoveryObject {
	return recoveryObject{"agentId": "octogee-alice-coach", "storeId": strings.Repeat(id, 8) + "-aaaa-bbbb-cccc-dddddddddddd", "schema": schema}
}
func TestAgentAnchorRoundtrip(t *testing.T) {
	store, b := snapshotFixture()
	f := &anchorFixture{recoveryFixture: &recoveryFixture{mockFleetStore: store}}
	d := FleetDeps{Store: f, Now: func() time.Time { return time.UnixMilli(1000000) }}
	row := testAnchor("1", "abc")
	body := recoveryObject{"revisionId": "gw1", "slug": "alice", "uid": "u1", "assignmentEpoch": 2, "assignmentState": "serving", "configuredAgentIds": []string{"octogee-alice-coach"}, "anchors": []any{row}}
	call := func(route string, status int) recoveryObject {
		t.Helper()
		raw, _ := json.Marshal(body)
		return postFleet(t, d, b, "/agent-anchors/"+route, string(raw), status)
	}
	call("report", 204)
	call("report", 204)
	read := call("read", 200)
	if !sameRecoveryValue(read["anchors"], body["anchors"]) || !sameInt(asObject(read["assignment"])["epoch"], 2) || len(f.rows) != 1 {
		t.Fatal(read)
	}
	row["schema"] = "other"
	call("report", 409)
	row["agentId"] = "octogee-bob-coach"
	call("report", 400)
	body["assignmentEpoch"] = 1
	call("report", 403)
	body["slug"] = "bob"
	call("read", 403)
}
func freshFixture(t *testing.T, shared bool) (*anchorFixture, middleware.BoundTenant, FleetDeps, recoveryObject) {
	base, b, request := preflightFixture(t)
	f := &anchorFixture{recoveryFixture: base}
	root, rt, user := f.roots["gw2"], f.fleet["gw2"], f.users["u1"]
	pin := asObject(request["targetRelease"])
	automatic, from, epoch, started := "automatic", "gw1", 2, int64(800000)
	input := recoveryObject{"uid": "u1", "userSlug": "alice", "fromGatewayId": from, "toGatewayId": "gw2", "durableRebuild": true, "targetRelease": pin, "expectedSourceEpoch": epoch}
	intent := recoveryObject{"uid": "u1", "slug": "alice", "operationId": "test", "gatewayId": "gw2", "fromGatewayId": from, "claimStartedAt": started, "phase": "dispatched", "dispatchedAt": 900000, "assignmentEpoch": 3, "attemptId": "a", "freshRuntimeStores": true, "targetRelease": pin, "expectedSystemConfigCommit": request["expectedSystemConfigCommit"], "rebuildActivationScope": nil}
	op := &platformstate.OperationRecord{ID: "test", Kind: "migrate-user", Status: "running", Origin: &automatic, StartedAt: &started, Input: input, RestoreAttempt: intent, SchedulerHandoff: recoveryObject{"uid": "u1", "slug": "alice", "fromGatewayId": from, "toGatewayId": "gw2"}}
	f.operation = op
	if shared {
		cluster := "cluster"
		b.OwnerUID = ""
		b.PodUID = "p2"
		b.PodName = "octogee-gateway-gw2-0"
		root.GatewayClass = "shared"
		root.OwnerUID = nil
		root.BuilderSlug = nil
		root.Allocation = nil
		rt.Runtime = &cluster
		rt.OpenClawHealthyBuild = pin["openclawSourceSha"]
		rt.VMHome = nil
		rt.Kubernetes = recoveryObject{"status": "ready", "totalPods": 1, "readyPods": 1, "observedAt": 1000000, "pods": []any{recoveryObject{"uid": b.PodUID, "name": b.PodName}}}
		input["source"] = "continuous-placement-policy"
		input["sourcePodUid"] = "p1"
		input["plannedSharedRestore"] = recoveryObject{"targetPodUid": b.PodUID, "targetPodName": b.PodName}
		intent["plannedSharedRestore"] = input["plannedSharedRestore"]
		intent["sharedSourceExclusion"] = recoveryObject{"podUid": "p1", "excludedAgentIds": []string{"octogee-alice-coach"}}
	} else {
		input["targetInstanceId"] = "42"
		home := recoveryObject{"volume": "new"}
		asObject(rt.VMHome["durableRebuildCandidate"])["home"] = home
		intent["durableRebuildHomePromotion"] = recoveryObject{"targetHome": home}
		rt.VM["status"] = "RUNNING"
		rt.VM["startedAt"] = 850000
		payload := f.release["gw2"].Payload
		payload["gatewayEdgeImage"] = recoveryObject{"imageRepository": "test/edge", "imageTag": payload["imageTag"]}
		pin["payloadHash"] = artifactDigest(payload)
		rows := []any{}
		for name, repo := range map[string]string{"gateway": "gw2", "gateway-edge": "edge"} {
			ref := "test/" + repo + "@sha256:" + strings.Repeat("a", 64)
			rows = append(rows, recoveryObject{"name": name, "running": true, "imageReference": ref, "digests": []any{ref}})
		}
		rt.VMImages = recoveryObject{"observedAt": 900000, "instanceId": "42", "containers": rows}
	}
	user.Fences.Migration = recoveryObject{"operationId": "test"}
	user.Fences.RestoreFence = maps.Clone(intent)
	src := &f.assignments[from][0]
	src.State = "quiescing"
	src.UpdatedByOperationID = &op.ID
	f.assignments["gw2"] = []platformstate.GatewayAssignment{{UID: "u1", Slug: "alice", GatewayID: "gw2", Epoch: 3, State: "migrating", UpdatedByOperationID: &op.ID}}
	f.rows = []agentRow{{Kind: "agent", AgentID: "octogee-alice-coach", GatewayID: &from, AssignmentEpoch: &epoch, StoreID: stringField(testAnchor("1", "old"), "storeId"), Schema: "old", RecordedAt: 800000}}
	return f, b, FleetDeps{Store: f, Now: func() time.Time { return time.UnixMilli(1000000) }}, recoveryObject{"revisionId": "gw2", "uid": "u1", "slug": "alice", "configuredAgentIds": []string{"octogee-alice-coach"}, "freshRuntimeStoreRestore": recoveryObject{"attemptId": "a", "assignmentEpoch": 3, "migrationId": "mig-test"}}
}
func TestFreshAgentAnchors(t *testing.T) {
	for _, kind := range []string{"shared", "isolated"} {
		t.Run(kind, func(t *testing.T) {
			f, b, d, body := freshFixture(t, kind == "shared")
			call := func(route string, status int) recoveryObject {
				t.Helper()
				raw, _ := json.Marshal(body)
				return postFleet(t, d, b, "/agent-anchors/"+route, string(raw), status)
			}
			user := asObject(postFleet(t, d, b, "/user-snapshot", `{"uid":"u1"}`, 200)["user"])
			if user["gatewayId"] != "gw2" || user["runtimeMutationFenced"] != true || asObject(user["restoreAuthority"])["migrationId"] != "mig-test" {
				t.Fatalf("bad restore snapshot")
			}
			call("report", 409)
			for _, state := range []string{"new", "staging"} {
				result := call("read", 200)
				if result["freshRuntimeStoreState"] != state || len(result["transcriptSources"].([]any)) != 1 || len(result["sourceAnchorFingerprints"].([]any)) != 2 {
					t.Fatal(result)
				}
			}
			if kind == "isolated" {
				state := testAnchor("3", "state")
				delete(state, "agentId")
				body["state"] = state
				f.fleet["gw2"].VMImages["observedAt"] = 1
				call("read", 403)
				f.fleet["gw2"].VMImages["observedAt"] = 900000
			} else {
				f.assignments["gw1"][0].State = "serving"
				call("read", 403)
				f.assignments["gw1"][0].State = "quiescing"
			}
			body["anchors"] = []any{testAnchor("2", "old")}
			call("report", 409)
			body["anchors"] = []any{testAnchor("1", "fresh")}
			call("report", 409)
			body["anchors"] = []any{testAnchor("2", "fresh")}
			f.rows[0].RecordedAt++
			call("report", 409)
			f.rows[0].RecordedAt--
			call("report", 204)
			call("report", 204)
			result := call("read", 200)
			if result["freshRuntimeStoreState"] != "bound" || !sameRecoveryValue(result["anchors"], body["anchors"]) || len(result["transcriptSources"].([]any)) != 0 || f.patches != 2 || str(f.rows[0].GatewayID) != "gw2" {
				t.Fatal(result)
			}
			body["anchors"] = []any{testAnchor("4", "different")}
			call("report", 409)
			f.operation.RestoreAttempt["attemptId"] = "other"
			call("read", 403)
			postFleet(t, d, b, "/user-snapshot", `{"uid":"u1"}`, 403)
		})
	}
}

func TestProjectAnchorCustodyAcrossRosterRefresh(t *testing.T) {
	for _, class := range []string{"shared", "isolated"} {
		t.Run(class, func(t *testing.T) {
			store, bound := snapshotFixture()
			f := &anchorFixture{recoveryFixture: &recoveryFixture{mockFleetStore: store}}
			if class == "isolated" {
				f, bound = isolatedAnchorFixture()
			}
			project := &f.projects["alice"][0]
			project.OwnerUID, project.Agent = "u1", recoveryObject{"status": "provisioning"}
			coach := testAnchor("1", "coach")
			app := testAnchor("2", "project")
			app["agentId"] = "octogee-alice-proj-app1-coach"
			proofs := recoveryObject{}
			report := func(code int, rows ...recoveryObject) {
				t.Helper()
				var ids []any
				for _, row := range rows {
					ids = append(ids, row["agentId"])
				}
				anchorCall(t, f, bound, recoveryObject{"uid": "u1", "assignmentEpoch": 2, "assignmentState": "serving", "configuredAgentIds": ids, "anchors": rows, "projectStoreBirths": proofs}, code)
			}
			read := func(want ...recoveryObject) {
				t.Helper()
				got := anchorCall(t, f, bound, recoveryObject{"uid": "u1"}, 200)
				if !sameRecoveryValue(got["anchors"], want) {
					t.Fatalf("read anchors %v, want %v", got["anchors"], want)
				}
			}
			report(204, coach, app)
			report(204, app)
			read(coach, app)
			project.Agent["status"] = "error"
			report(204, coach)
			read(coach, app)
			project.Agent["status"] = "ready"
			changed := maps.Clone(app)
			changed["schema"] = "replacement"
			report(409, coach, changed)
			archived := "archived"
			project.CommercialLifecycleStatus = &archived
			report(204, coach)
			read(coach, app)
			f.projects["alice"] = nil
			report(204, coach)
			read(coach)
			if class == "shared" {
				report(409, coach, app)
			} else {
				// A Builder can still have the detached agent on disk. Do not let
				// its report recreate the project store or block a healthy coach.
				report(204, coach, app)
			}
			read(coach)
			f.projects["alice"] = []platformstate.WorkspaceProject{{ProjectSlug: "app1", OwnerUID: "u1", Agent: recoveryObject{}}}
			if class == "isolated" {
				f.retired = map[string]bool{app["storeId"].(string): true}
				report(204, coach, app)
				read(coach)
			}
			report(204, coach)
			replacement := testAnchor("3", "new_project")
			replacement["agentId"] = app["agentId"]
			f.projects["alice"][0].StoreGeneration = "current"
			proofs[replacement["storeId"].(string)] = "previous"
			if class == "isolated" {
				report(204, coach, replacement)
			} else {
				report(409, coach, replacement)
			}
			read(coach)
			proofs[replacement["storeId"].(string)] = "current"
			report(204, coach, replacement)
			clear(proofs)
			report(204, coach, replacement)
			read(coach, replacement)
		})
	}
}

func TestProjectAnchorReportRequiresOwnedProjectAgent(t *testing.T) {
	deleting := true
	for _, tc := range []struct {
		name, owner string
		agent       recoveryObject
		pending     *bool
	}{
		{"deleted", "", nil, nil},
		{"foreign owner", "u2", recoveryObject{}, nil},
		{"no project coach", "u1", nil, nil},
		{"pending deletion", "u1", recoveryObject{}, &deleting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, bound := snapshotFixture()
			f := &anchorFixture{recoveryFixture: &recoveryFixture{mockFleetStore: store}}
			if tc.owner == "" {
				f.projects["alice"] = nil
			} else {
				project := &f.projects["alice"][0]
				project.OwnerUID, project.Agent, project.PendingDeletion = tc.owner, tc.agent, tc.pending
			}
			coach, app := testAnchor("1", "coach"), testAnchor("2", "project")
			app["agentId"] = "octogee-alice-proj-app1-coach"
			anchorCall(t, f, bound, recoveryObject{"uid": "u1", "assignmentEpoch": 2, "assignmentState": "serving",
				"configuredAgentIds": []any{coach["agentId"], app["agentId"]}, "anchors": []any{coach, app}}, 409)
			got := anchorCall(t, f, bound, recoveryObject{"uid": "u1"}, 200)
			if len(got["anchors"].([]any)) != 0 {
				t.Fatalf("partial report persisted: %v", got)
			}
		})
	}
}

func TestIsolatedAnchorReportKeepsServiceStoresSeparateFromProjects(t *testing.T) {
	f, bound := isolatedAnchorFixture()
	f.projects["alice"] = nil
	coach, router := testAnchor("1", "coach"), testAnchor("2", "router")
	router["agentId"] = "octogee-unmatched-route"
	state, board := testAnchor("3", "state"), testAnchor("4", "workboard")
	delete(state, "agentId")
	delete(board, "agentId")
	board["family"] = "workboard"
	anchorCall(t, f, bound, recoveryObject{
		"uid": "u1", "assignmentEpoch": 2, "assignmentState": "serving",
		"configuredAgentIds": []any{coach["agentId"], router["agentId"]},
		"anchors":            []any{coach, router}, "state": state, "auxiliary": []any{board},
	}, 204)
	got := anchorCall(t, f, bound, recoveryObject{"uid": "u1"}, 200)
	if !sameRecoveryValue(got["anchors"], []any{coach, router}) || !sameRecoveryValue(got["state"], state) || !sameRecoveryValue(got["auxiliary"], []any{board}) {
		t.Fatalf("missing service stores: %v", got)
	}
}
