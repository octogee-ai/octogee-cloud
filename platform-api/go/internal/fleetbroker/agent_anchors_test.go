package fleetbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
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
			report(204) // Legacy report commits only the workspace coach.
			id := app["storeId"].(string)
			request["projectStoreBirths"] = recoveryObject{id: p.StoreGeneration}
			// A retired UUID stays retired even when its schema and proof change.
			f.retired = map[string]bool{id: true}
			if class == "shared" {
				report(409)
			} else {
				report(204)
			}
			f.retired = nil
			store.rollback = true
			report(503)
			if logs.Len() != 0 || len(f.rows) != 1 {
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
