package fleetbroker

import (
	"context"
	"encoding/json"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

type anchorFixture struct {
	running []platformstate.OperationRecord
	*recoveryFixture
	rows    []agentRow
	patches int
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
	const added = "octogee-alice-proj-new-coach"
	body["configuredAgentIds"] = []string{"octogee-alice-coach", added}
	body["anchors"] = []any{row, recoveryObject{"agentId": added, "storeId": testAnchor("2", "new")["storeId"], "schema": "new"}}
	f.assignments["gw1"][0].State, body["assignmentState"] = "quiescing", "quiescing"
	call("report", 409)
	if len(f.rows) != 1 {
		t.Fatalf("quiescing gateway recorded a new agent store: %v", f.rows)
	}
	f.assignments["gw1"][0].State, body["assignmentState"] = "serving", "serving"
	row["schema"] = "other"
	call("report", 409)
	row["agentId"] = "octogee-bob-coach"
	call("report", 400)
	body["assignmentEpoch"] = 1
	call("report", 403)
	body["slug"] = "bob"
	call("read", 403)
}
func (f *anchorFixture) ListOperationsForUID(context.Context, string, string, []string) ([]platformstate.OperationRecord, error) {
	return f.running, nil
}

func TestSharedReportCleansUpUnlessTheUserIsBusy(t *testing.T) {
	const gone, archived, added = "octogee-alice-proj-gone-coach", "octogee-alice-proj-archived-coach", "octogee-alice-proj-added-coach"
	cutover := int64(10)
	returned := func(status string) *platformstate.OperationRecord {
		return &platformstate.OperationRecord{ID: "return", Kind: "migrate-user", Status: status, CutoverCommittedAt: &cutover, Input: recoveryObject{"uid": "u1", "fromGatewayId": "alice-s-12345678", "toGatewayId": "gw1"}}
	}
	receipt := recoveryObject{"uid": "u1", "slug": "alice", "sourceGatewayId": "alice-s-12345678", "sharedGatewayId": "gw1", "returnOperationId": "return", "cutoverCommittedAt": cutover, "completedAt": 20}
	for name, tc := range map[string]struct {
		fences platformstate.UserFences
		op     *platformstate.OperationRecord
		moving bool
		cleans bool
	}{
		"no fence":                     {cleans: true},
		"finished return":              {fences: platformstate.UserFences{PendingNativeSchedulerRetirement: receipt}, op: returned("succeeded"), cleans: true},
		"expired return":               {fences: platformstate.UserFences{PendingNativeSchedulerRetirement: receipt}, cleans: true},
		"later move after its cutover": {fences: platformstate.UserFences{PendingNativeSchedulerRetirement: receipt}, op: returned("succeeded"), moving: true},
		"return still runs":            {fences: platformstate.UserFences{PendingNativeSchedulerRetirement: receipt}, op: returned("running")},
		"move starts":                  {fences: platformstate.UserFences{Migration: recoveryObject{"operationId": "move"}}},
		"computer recovering":          {fences: platformstate.UserFences{ComputerRecovery: recoveryObject{"operationId": "recovery"}}},
	} {
		t.Run(name, func(t *testing.T) {
			store, b := snapshotFixture()
			store.users["u1"].Fences = tc.fences
			status := "archived"
			store.projects = map[string][]platformstate.WorkspaceProject{"alice": {
				{WorkspaceSlug: "alice", ProjectSlug: "archived", OwnerUID: "u1", Agent: recoveryObject{"enabled": true}, Status: &status},
				{WorkspaceSlug: "alice", ProjectSlug: "added", OwnerUID: "u1", Agent: recoveryObject{"enabled": true}},
			}}
			f := &anchorFixture{recoveryFixture: &recoveryFixture{mockFleetStore: store, operation: tc.op}}
			if tc.moving {
				f.running = []platformstate.OperationRecord{{ID: "later", Kind: "migrate-user", Status: "running", CutoverCommittedAt: &cutover}}
			}
			gateway, epoch := "gw1", 2
			for i, id := range []string{gone, archived} {
				f.rows = append(f.rows, agentRow{Kind: "agent", AgentID: id, StoreID: asObject(testAnchor(strconv.Itoa(i+3), ""))["storeId"].(string), Schema: "kept", GatewayID: &gateway, AssignmentEpoch: &epoch})
			}
			coach, project := testAnchor("1", "abc"), testAnchor("2", "added")
			project["agentId"] = added
			body, err := json.Marshal(recoveryObject{"revisionId": "gw1", "slug": "alice", "uid": "u1", "assignmentEpoch": epoch, "assignmentState": "serving", "configuredAgentIds": []any{coach["agentId"], added}, "anchors": []any{coach, project}})
			if err != nil {
				t.Fatal(err)
			}
			postFleet(t, FleetDeps{Store: f, Now: func() time.Time { return time.UnixMilli(1000000) }}, b, "/agent-anchors/report", string(body), 204)
			want := []string{coach["agentId"].(string), added, archived}
			if !tc.cleans {
				want = append(want, gone)
			}
			var got []string
			for _, row := range f.rows {
				got = append(got, row.AgentID)
			}
			slices.Sort(want)
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("recorded %v; want %v", got, want)
			}
		})
	}
}

func TestOwnComputerCanReadBackEveryAgentItReports(t *testing.T) {
	f, b := isolatedAnchorFixture()
	coach, project := testAnchor("1", "abc"), testAnchor("2", "project")
	project["agentId"] = "octogee-alice-proj-gone-coach"
	body, err := json.Marshal(recoveryObject{"revisionId": "gw1", "slug": "alice", "uid": "u1", "assignmentEpoch": 2, "assignmentState": "serving", "configuredAgentIds": []any{coach["agentId"], project["agentId"]}, "anchors": []any{coach, project}})
	if err != nil {
		t.Fatal(err)
	}
	d := FleetDeps{Store: f, Now: func() time.Time { return time.UnixMilli(1000000) }}
	postFleet(t, d, b, "/agent-anchors/report", string(body), 204)
	if read := postFleet(t, d, b, "/agent-anchors/read", string(body), 200); !sameRecoveryValue(read["anchors"], []any{coach, project}) {
		t.Fatalf("read back %v", read["anchors"])
	}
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
	for _, kind := range []string{"shared", "operator", "isolated"} {
		t.Run(kind, func(t *testing.T) {
			f, b, d, body := freshFixture(t, kind != "isolated")
			call := func(route string, status int) recoveryObject {
				t.Helper()
				raw, _ := json.Marshal(body)
				return postFleet(t, d, b, "/agent-anchors/"+route, string(raw), status)
			}
			if kind == "operator" {
				operatorRebuildFixture(f.operation, "saved")
				call("read", 403)
				f.operation.Output["phase"] = "holding"
				f.operation.Input["source"] = "continuous-placement-policy"
				call("read", 403)
				delete(f.operation.Input, "source")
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
				image := asObject(f.fleet["gw2"].VMImages["containers"].([]any)[0])
				image["digests"] = []any{"test/previous@sha256:" + strings.Repeat("b", 64)}
				call("read", 403)
				image["digests"] = []any{"test/previous@sha256:" + strings.Repeat("a", 64)}
				call("read", 200)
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
