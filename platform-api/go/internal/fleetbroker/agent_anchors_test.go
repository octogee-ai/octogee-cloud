package fleetbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type anchorFixture struct {
	running []platformstate.OperationRecord
	*recoveryFixture
	rows    []agentRow
	patches int
	retired map[string]bool
	removed map[string]bool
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
func (f *anchorFixture) removedProjectAgents(context.Context, string, []string) (map[string]bool, error) {
	return f.removed, nil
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

func TestIsolatedReportDuringRemoval(t *testing.T) {
	for _, scenario := range []string{"pending", "detached", "deleted"} {
		t.Run(scenario, func(t *testing.T) {
			f, b := isolatedAnchorFixture()
			project := &f.projects["alice"][0]
			project.OwnerUID, project.Agent = "u1", recoveryObject{"status": "ready"}
			id := "octogee-alice-proj-app1-coach"
			coach, app := testAnchor("1", "coach"), testAnchor("2", "app")
			app["agentId"] = id
			ids := []any{coach["agentId"], id}
			report := func(want int) {
				t.Helper()
				anchorCall(t, f, b, recoveryObject{"supportsRemovedProjectAgentIds": true, "uid": "u1", "assignmentEpoch": 2, "assignmentState": "serving", "configuredAgentIds": ids, "anchors": []any{coach, app}}, want)
			}
			read := func() recoveryObject {
				return anchorCall(t, f, b, recoveryObject{"uid": "u1", "configuredAgentIds": ids}, 200)
			}
			switch scenario {
			case "pending":
				pending := true
				project.PendingDeletion = &pending
				report(409)
				if len(f.rows) != 0 {
					t.Fatal("nonretryable partial write")
				}
				pending = false
				report(204)
			case "detached":
				report(204)
				project.Agent = nil
				report(204)
			case "deleted":
				f.projects["alice"] = nil
				f.removed = map[string]bool{id: true}
				report(204)
				got := read()
				if !sameRecoveryValue(got["anchors"], []any{coach}) || !sameRecoveryValue(got["removedProjectAgentIds"], []any{id}) {
					t.Fatalf("missing authoritative exclusion: %v", got)
				}
				f.projects["alice"] = []platformstate.WorkspaceProject{*project}
				if read()["removedProjectAgentIds"] != nil {
					t.Fatal("reused slug was still excluded")
				}
				return
			}
			if !sameRecoveryValue(read()["anchors"], []any{coach, app}) {
				t.Fatal("missing registered store after retry or detachment")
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
				anchorCall(t, f, bound, recoveryObject{"supportsRemovedProjectAgentIds": true, "uid": "u1", "assignmentEpoch": 2, "assignmentState": "serving", "configuredAgentIds": ids, "anchors": rows, "projectStoreBirths": proofs}, code)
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
			oldAgent := project.Agent
			project.Agent = nil
			report(204, coach, app)
			read(coach, app)
			report(409, coach, changed)
			project.Agent = oldAgent
			archived := "archived"
			project.CommercialLifecycleStatus = &archived
			report(204, coach)
			read(coach, app)
			f.projects["alice"] = nil
			f.removed = map[string]bool{app["agentId"].(string): true}
			report(204, coach)
			read(coach)
			// Detached projects must not block a valid coach on either gateway.
			report(204, coach, app)
			read(coach)
			unreported := maps.Clone(app)
			unreported["storeId"] = testAnchor("7", "another")["storeId"]
			report(204, coach, unreported)
			read(coach)
			f.projects["alice"] = []platformstate.WorkspaceProject{{ProjectSlug: "app1", OwnerUID: "u1", Agent: recoveryObject{}}}
			if class == "isolated" {
				f.retired = map[string]bool{app["storeId"].(string): true}
				report(409, coach, app)
				read(coach)
			}
			report(204, coach)
			replacement := testAnchor("3", "new_project")
			replacement["agentId"] = app["agentId"]
			f.projects["alice"][0].StoreGeneration = "current"
			proofs[replacement["storeId"].(string)] = "previous"
			report(409, coach, replacement)
			read(coach)
			proofs[replacement["storeId"].(string)] = "current"
			report(204, coach, replacement)
			clear(proofs)
			report(204, coach, replacement)
			read(coach, replacement)
			f.retired = map[string]bool{app["storeId"].(string): true}
			report(409, coach, app)
			read(coach, replacement)
			generation := anchorCall(t, f, bound, recoveryObject{"uid": "u1", "configuredAgentIds": []any{app["agentId"]}}, 200)
			if !sameRecoveryValue(generation["projectStoreGenerations"], recoveryObject{app["agentId"].(string): "current"}) {
				t.Fatal("missing current generation")
			}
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
			want := 409
			if tc.pending != nil || tc.owner == "" {
				want = 204
			}
			anchorCall(t, f, bound, recoveryObject{"uid": "u1", "assignmentEpoch": 2, "assignmentState": "serving",
				"configuredAgentIds": []any{coach["agentId"], app["agentId"]}, "anchors": []any{coach, app}}, want)
			got := anchorCall(t, f, bound, recoveryObject{"uid": "u1"}, 200)
			if want == 204 {
				rows := got["anchors"].([]any)
				if len(rows) != 1 || asObject(rows[0])["agentId"] != coach["agentId"] {
					t.Fatalf("expected just the workspace coach, got %v", got)
				}
				return
			}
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

// Exercise a completed callback whose commit fails or is retried. The first
// attempt runs against a disposable copy just as a rolled-back transaction does.
type retryingBirthStore struct {
	*anchorFixture
	rollback bool
}

func (s *retryingBirthStore) Transaction(_ context.Context, _ string, fn func(FleetBrokerStore) error) error {
	discarded := *s.anchorFixture
	discarded.rows = slices.Clone(discarded.rows)
	if err := fn(&discarded); err != nil {
		return err
	}
	if s.rollback {
		return errors.New("commit failed")
	}
	return fn(s.anchorFixture)
}

func TestProjectBirthLogOnlyAfterCommit(t *testing.T) {
	for _, class := range []string{"shared", "isolated"} {
		t.Run(class, func(t *testing.T) {
			base, bound := snapshotFixture()
			f := &anchorFixture{recoveryFixture: &recoveryFixture{mockFleetStore: base}}
			if class == "isolated" {
				f, bound = isolatedAnchorFixture()
			}
			p := &f.projects["alice"][0]
			p.OwnerUID, p.Agent, p.StoreGeneration = "u1", recoveryObject{"status": "ready"}, "replacement"
			store := &retryingBirthStore{anchorFixture: f}
			var logs bytes.Buffer
			deps := FleetDeps{Store: store, Now: func() time.Time { return time.UnixMilli(1000000) }, Logger: servicelogger.New("platform", servicelogger.WithWriter(&logs), servicelogger.WithEnvLookup(func(string) string { return "" }))}
			coach, app := testAnchor("1", "coach"), testAnchor("2", "new_schema")
			app["agentId"] = "octogee-alice-proj-app1-coach"
			request := recoveryObject{"slug": "alice", "uid": "u1", "assignmentEpoch": 2, "assignmentState": "serving", "configuredAgentIds": []any{coach["agentId"], app["agentId"]}, "anchors": []any{coach, app}}
			report := func(status int) {
				t.Helper()
				raw, err := json.Marshal(request)
				if err != nil {
					t.Fatal(err)
				}
				postFleet(t, deps, bound, "/agent-anchors/report", string(raw), status)
			}
			if class == "isolated" {
				report(409)
			} else {
				report(204) // A partial Shared report can commit the coach alone.
			}
			before := len(f.rows)
			id := app["storeId"].(string)
			request["projectStoreBirths"] = recoveryObject{id: p.StoreGeneration}
			// A retired UUID stays retired even when its schema and proof change.
			f.retired = map[string]bool{id: true}
			report(409)
			f.retired = nil
			store.rollback = true
			report(503)
			if logs.Len() != 0 || len(f.rows) != before {
				t.Fatal("published an uncommitted or unproven replacement")
			}
			store.rollback = false
			report(204)
			report(204) // Idempotent replay cannot count twice.
			var event map[string]any
			if err := json.Unmarshal(logs.Bytes(), &event); err != nil || event["message"] != "Project store registration committed" || event["gatewayClass"] != class || event["count"] != float64(1) || len(event) != 6 {
				t.Fatalf("expected one redacted committed event, got %q", logs.String())
			}
		})
	}
}

func TestMissingProjectProofCannotBypassAssignmentConflict(t *testing.T) {
	for _, class := range []string{"shared", "isolated"} {
		t.Run(class, func(t *testing.T) {
			store, bound := snapshotFixture()
			f := &anchorFixture{recoveryFixture: &recoveryFixture{mockFleetStore: store}}
			app := testAnchor("2", "replacement")
			const id = "octogee-alice-proj-app1-coach"
			app["agentId"] = id
			if class == "isolated" {
				f, bound = isolatedAnchorFixture()
				foreign := "gw-other"
				f.rows = []agentRow{{AgentID: id, Kind: "agent", StoreID: app["storeId"].(string), Schema: "replacement", GatewayID: &foreign}}
			} else {
				f.assignments["gw1"][0].State = "quiescing"
			}
			pr := &f.projects["alice"][0]
			pr.OwnerUID, pr.Agent, pr.StoreGeneration = "u1", recoveryObject{}, "current"
			anchorCall(t, f, bound, recoveryObject{"uid": "u1", "assignmentEpoch": 2, "assignmentState": f.assignments["gw1"][0].State,
				"configuredAgentIds": []string{id}, "anchors": []any{app}}, 409)
		})
	}
}

func TestIsolatedCheckpointRequiresProjectProof(t *testing.T) {
	f, b := isolatedAnchorFixture()
	p := &f.projects["alice"][0]
	p.OwnerUID, p.Agent, p.StoreGeneration = "u1", recoveryObject{"status": "ready"}, "current"
	coach, app := testAnchor("1", "coach"), testAnchor("2", "app")
	app["agentId"] = "octogee-alice-proj-app1-coach"
	ids := []any{coach["agentId"], app["agentId"]}
	req := recoveryObject{"uid": "u1", "assignmentEpoch": 2, "assignmentState": "serving", "configuredAgentIds": ids, "anchors": []any{coach, app}}
	anchorCall(t, f, b, req, 409)
	if len(f.rows) != 0 {
		t.Fatal("incomplete checkpoint had side effects")
	}
	req["projectStoreBirths"] = recoveryObject{app["storeId"].(string): p.StoreGeneration}
	anchorCall(t, f, b, req, 204)
	got := anchorCall(t, f, b, recoveryObject{"uid": "u1", "configuredAgentIds": ids}, 200)
	if !sameRecoveryValue(got["anchors"], []any{coach, app}) {
		t.Fatal("checkpoint retry incomplete", got)
	}
}

func TestLegacyIsolatedRemovalCheckpoint(t *testing.T) {
	f, b := isolatedAnchorFixture()
	f.projects["alice"] = nil
	coach, app := testAnchor("1", "coach"), testAnchor("2", "app")
	id := "octogee-alice-proj-app1-coach"
	app["agentId"] = id
	f.removed = map[string]bool{id: true}
	ids := []any{coach["agentId"], id}
	report := recoveryObject{"uid": "u1", "assignmentEpoch": 2, "assignmentState": "serving", "anchors": []any{coach, app}, "configuredAgentIds": ids}
	for _, value := range []any{nil, false, "true"} {
		if value != nil {
			report["supportsRemovedProjectAgentIds"] = value
		}
		anchorCall(t, f, b, report, 409)
		got := anchorCall(t, f, b, recoveryObject{"uid": "u1"}, 200)
		if len(f.rows) != 0 || got["removedProjectAgentIds"] != nil {
			t.Fatal("legacy checkpoint committed a partial roster")
		}
	}
	report["supportsRemovedProjectAgentIds"] = true
	anchorCall(t, f, b, report, 204)
	got := anchorCall(t, f, b, recoveryObject{"uid": "u1", "configuredAgentIds": ids}, 200)
	if !sameRecoveryValue(got["anchors"], []any{coach}) || !sameRecoveryValue(got["removedProjectAgentIds"], []string{id}) {
		t.Fatal("missing removal evidence")
	}
}
