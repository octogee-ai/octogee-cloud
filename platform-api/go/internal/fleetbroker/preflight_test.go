package fleetbroker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type recoveryFixture struct {
	*mockFleetStore
	release     map[string]*platformstate.GatewayRelease
	transfer    recoveryObject
	scheduleErr error
	operation   *platformstate.OperationRecord
}

func (f *recoveryFixture) Transaction(_ context.Context, _ string, fn func(FleetBrokerStore) error) error {
	return fn(f)
}
func (f *recoveryFixture) ReadTransaction(_ context.Context, _ string, fn func(FleetBrokerStore) error) error {
	return fn(f)
}
func (f *recoveryFixture) recoveryRelease(_ context.Context, id string, _ int) (*platformstate.GatewayRelease, error) {
	return f.release[id], nil
}
func (f *recoveryFixture) recoverySchedule(context.Context, string, string) (recoveryObject, error) {
	return f.transfer, f.scheduleErr
}
func (f *recoveryFixture) GetOperation(_ context.Context, id string) (*platformstate.OperationRecord, error) {
	if f.operation != nil && id == f.operation.ID {
		return f.operation, nil
	}
	return nil, nil
}

func preflightFixture(t *testing.T) (*recoveryFixture, middleware.BoundTenant, recoveryObject) {
	t.Helper()
	store, _ := snapshotFixture()
	uid, slug, vm := "u1", "alice", "gce-vm"
	from, to := "gw1", "gw2"
	rev := 1
	release := map[string]*platformstate.GatewayRelease{}
	for _, id := range []string{from, to} {
		release[id] = &platformstate.GatewayRelease{GatewayID: id, Release: 1, Payload: recoveryObject{"imageRepository": "test/" + id, "imageTag": "release@sha256:" + strings.Repeat("a", 64), "openclawSourceSha": strings.Repeat("a", 40)}}
	}
	pin := recoveryObject{"release": 1, "payloadHash": artifactDigest(release[to].Payload), "openclawSourceSha": release[to].Payload["openclawSourceSha"]}
	req := recoveryObject{"uid": uid, "slug": slug, "fromGatewayId": from, "expectedSystemConfigCommit": strings.Repeat("b", 40), "sourceAssignmentEpoch": 2, "targetInstanceId": "42", "targetRelease": pin}
	store.roots[to] = &platformstate.GatewayRoot{GatewayID: to, GatewayClass: "isolated", OwnerUID: &uid, BuilderSlug: &slug, DesiredStatus: "running", DesiredRelease: rev, LiveRelease: &rev, Allocation: &platformstate.IsolatedGatewayAllocation{ClaimedByUID: uid}}
	store.fleet[from].Runtime = &vm
	store.fleet[from].Heartbeat = recoveryObject{"configStatus": recoveryObject{"state": "clean", "acceptedCommit": req["expectedSystemConfigCommit"]}}
	store.fleet[to] = &platformstate.FleetRegistryRecord{GatewayID: to, Release: rev, Runtime: &vm, VM: recoveryObject{"instanceId": "42"}, Heartbeat: recoveryObject{"openclawProcess": recoveryObject{"state": "held", "migrationId": nil}, "mountedCustomers": []any{}}, VMHome: recoveryObject{"durableRebuildCandidate": recoveryObject{"phase": "preparing", "uid": uid, "instanceId": "42", "sourceGatewayId": from, "sourceAssignmentEpoch": 2, "targetRelease": pin}}}
	b := middleware.BoundTenant{Kind: "gateway", GatewayID: to, OwnerUID: uid, PodUID: "42", PodName: "octogee-gateway-gw2-vm-42"}
	return &recoveryFixture{mockFleetStore: store, release: release}, b, req
}
func TestIsolatedConfigPreflight(t *testing.T) {
	f, b, req := preflightFixture(t)
	config := `{"agents":{"entries":{"octogee-alice-coach":{"name":"Alice","identity":{"name":"Bot","token":"omit"},"provider":"omit"},"other":{"name":"omit"}},"defaults":{"timeoutSeconds":60,"verboseDefault":"omit"}},"channels":{"key":"omit"}}`
	var consulted atomic.Int32
	var moved atomic.Bool
	git := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		consulted.Add(1)
		switch r.URL.Path {
		case "/api/v1/repos/alice/system_config/branches/main":
			commit := req["expectedSystemConfigCommit"]
			if moved.Load() {
				commit = "changed"
			}
			json.NewEncoder(w).Encode(recoveryObject{"commit": recoveryObject{"id": commit}})
		case "/api/v1/repos/alice/system_config/contents/openclaw.json":
			if r.URL.Query().Get("ref") != req["expectedSystemConfigCommit"] {
				t.Error("wrong commit")
			}
			json.NewEncoder(w).Encode(recoveryObject{"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(config))})
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer git.Close()
	host, err := hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: git.URL + "/api/v1", HTTPClient: git.Client(), Token: func() string { return "fixture" }})
	if err != nil {
		t.Fatal(err)
	}
	d := FleetDeps{Store: f, GitHost: host}
	body, _ := json.Marshal(recoveryObject{"isolatedConfigPreflight": req})
	result := postFleet(t, d, b, "/user-snapshot", string(body), 200)
	raw, _ := json.Marshal(result)
	if strings.Contains(string(raw), "omit") || !strings.Contains(string(raw), "timeoutSeconds") || !strings.Contains(string(raw), "Alice") || consulted.Load() != 3 {
		t.Fatal("unexpected preferences", string(raw))
	}
	moved.Store(true)
	postFleet(t, d, b, "/user-snapshot", string(body), 409)
	moved.Store(false)
	f.assignments["gw1"][0].Epoch++
	postFleet(t, d, b, "/user-snapshot", string(body), 403)
	f.assignments["gw1"][0].Epoch--
	f.fleet["gw2"].Heartbeat["mountedCustomers"] = []any{"alice"}
	postFleet(t, d, b, "/user-snapshot", string(body), 403)
	if consulted.Load() != 4 {
		t.Error("rejected gateway read Gitea")
	}
}

func operatorRebuildFixture(op *platformstate.OperationRecord, phase string) {
	origin, actor, uid, to := "operator", "admin", "u1", "gw2"
	op.Origin, op.CreatedBy, op.InputUID, op.GatewayID = &origin, &actor, &uid, &to
	op.Output = recoveryObject{"sharedRebuildVersion": "1", "phase": phase}
	delete(op.Input, "source")
}

func TestSharedConfigPreflights(t *testing.T) {
	for _, scenario := range []string{"automatic", "operator", "diskless"} {
		t.Run(scenario, func(t *testing.T) {
			diskless := scenario == "diskless"
			f, b, req := preflightFixture(t)
			cluster, automatic := "cluster", "automatic"
			started := int64(900000)
			b.OwnerUID = ""
			b.PodUID = "p2"
			b.PodName = "octogee-gateway-gw2-0"
			rev := 1
			root := f.roots["gw2"]
			root.GatewayClass = "shared"
			root.OwnerUID = nil
			root.BuilderSlug = nil
			root.Allocation = nil
			rt := f.fleet["gw2"]
			rt.Runtime = &cluster
			rt.OpenClawHealthyBuild = strings.Repeat("a", 40)
			rt.Kubernetes = recoveryObject{"status": "ready", "totalPods": 1, "readyPods": 1, "observedAt": 1000000, "pods": []any{recoveryObject{"uid": b.PodUID, "name": b.PodName}}}
			src := f.roots["gw1"]
			src.LiveRelease = &rev
			from := f.fleet["gw1"]
			from.Release = 1
			from.OpenClawHealthyBuild = rt.OpenClawHealthyBuild
			from.Runtime = &cluster
			user := f.users["u1"]
			pin := asObject(req["targetRelease"])
			input := recoveryObject{"uid": "u1", "userSlug": "alice", "fromGatewayId": "gw1", "toGatewayId": "gw2"}
			op := &platformstate.OperationRecord{ID: "test", Kind: "migrate-user", Status: "running", Origin: &automatic, StartedAt: &started, Input: input}
			f.operation = op
			kind := "plannedSharedConfigPreflight"
			commit := stringField(req, "expectedSystemConfigCommit")
			if diskless {
				kind = "disklessConfigPreflight"
				op.ID = "builder-return-gw1-g1"
				input["durableRecovery"] = true
				size := 8
				src.GatewayClass = "isolated"
				src.BuilderSlug = user.Slug
				src.OwnerUID = &user.UID
				src.Allocation = &platformstate.IsolatedGatewayAllocation{ClaimedByUID: "u1", Generation: 1, LeaseID: "lease", EphemeralHomeGiB: &size}
				src.EphemeralWriter = recoveryObject{"podUid": "src", "exclusion": recoveryObject{}}
				user.ActivationLease = platformstate.UserActivationLease{"status": "returning", "leaseId": "lease", "generation": 1, "targetGatewayId": "gw1"}
				from.Heartbeat = recoveryObject{"configStatus": recoveryObject{"acceptedCheckpoint": recoveryObject{"podUid": "src", "uid": "u1", "assignmentEpoch": 2, "observedAt": 900000, "commit": commit}}}
				rt.Heartbeat = recoveryObject{"status": "ready", "lastHeartbeatAt": 1000000}
				rt.Lifecycle = "serving"
			} else {
				input["source"] = "continuous-placement-policy"
				input["durableRebuild"] = true
				input["expectedSourceEpoch"] = 2
				input["sourcePodUid"] = "p1"
				input["sourcePodName"] = "octogee-gateway-gw1-0"
				input["targetRelease"] = pin
				input["sourceRelease"] = recoveryObject{"release": 1, "openclawSourceSha": from.OpenClawHealthyBuild, "payloadHash": artifactDigest(f.release["gw1"].Payload)}
				input["plannedSharedRestore"] = recoveryObject{"targetPodUid": b.PodUID, "targetPodName": b.PodName}
				a := &f.assignments["gw1"][0]
				a.State = "quiescing"
				a.UpdatedByOperationID = &op.ID
				user.Fences.Migration = recoveryObject{"operationId": op.ID}
				commits := recoveryObject{"workspace": commit}
				user.WorkspaceCheckpoint = recoveryObject{"gatewayId": "gw1", "assignmentEpoch": 2, "commits": commits, "observedAt": 910000}
				op.SourceRuntimeRecovery = recoveryObject{"kind": "durable-rebuild", "savedAt": 950000, "expectedSystemConfigCommit": commit, "sourceEpoch": 2, "flushStartedAt": 900000, "workspaceCommits": commits}
				f.transfer = recoveryObject{"migrationId": "mig-test", "slug": "alice", "sourceGatewayId": "gw1", "targetGatewayId": "gw2", "nativeExport": recoveryObject{}, "snapshotAt": 950000}
			}
			s := preflightScope{kind: kind, bound: b, source: "gw1", uid: "u1", slug: "alice", migration: "mig-" + op.ID, commit: commit, pin: pin, started: started, now: 1000000}
			if scenario == "operator" {
				operatorRebuildFixture(op, "saved")
			}
			if ok, err := s.authorized(t.Context(), f); err != nil || !ok {
				t.Fatalf("preflight rejected %v", err)
			}
			if scenario == "operator" {
				for _, key := range []string{"source", "builderLease", "returnLease", "durableRecovery", "sharedRebuildRetryOf", "sharedRebuildRetryAuditId"} {
					input[key] = "unexpected"
					if ok, _ := s.authorized(t.Context(), f); ok {
						t.Fatalf("accepted operator with %s", key)
					}
					delete(input, key)
				}
				for name, field := range map[string]*string{"InputUID": op.InputUID, "GatewayID": op.GatewayID} {
					prev := *field
					*field = "other"
					if ok, _ := s.authorized(t.Context(), f); ok {
						t.Fatalf("accepted mismatched %s", name)
					}
					*field = prev
				}
				for _, field := range []**string{&op.CreatedBy, &op.GatewayID, &op.InputUID} {
					prev := *field
					*field = nil
					if ok, _ := s.authorized(t.Context(), f); ok {
						t.Fatal("accepted incomplete operator identity")
					}
					*field = prev
				}
			} else if diskless {
				op.Origin = new(string)
				*op.Origin = "operator"
				f.scheduleErr = context.DeadlineExceeded
				if ok, err := s.authorized(t.Context(), f); err != nil || ok {
					t.Fatalf("operator diskless preflight allowed=%v err=%v", ok, err)
				}
				f.scheduleErr = nil
				op.Origin = &automatic
			}
			rt.Kubernetes["observedAt"] = 1
			if ok, _ := s.authorized(t.Context(), f); ok {
				t.Fatal("stale pod accepted")
			}
			rt.Kubernetes["observedAt"] = 1000000
			s.commit = strings.Repeat("c", 40)
			if ok, _ := s.authorized(t.Context(), f); ok {
				t.Fatal("stale commit accepted")
			}
		})
	}
}
func TestConfigStatusAssignmentEpoch(t *testing.T) {
	f, _, req := preflightFixture(t)
	d := FleetDeps{Store: f, Now: func() time.Time { return time.UnixMilli(1000000) }}
	b := middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1", PodUID: "writer", PodName: "octogee-gateway-gw1-0"}
	src := f.roots[b.GatewayID]
	src.GatewayClass = "isolated"
	src.OwnerUID = &b.OwnerUID
	src.BuilderSlug = f.users["u1"].Slug
	src.EphemeralWriter = recoveryObject{"podUid": b.PodUID, "podName": b.PodName}
	body := `{"revisionId":"gw1","status":{"state":"clean","acceptedCommit":"` + stringField(req, "expectedSystemConfigCommit") + `","acceptedCheckpoint":{"assignmentEpoch":7}}}`
	postFleet(t, d, b, "/system-config-status", body, 204)
	current := func() recoveryObject {
		return asObject(asObject(f.fleet["gw1"].Heartbeat["configStatus"])["acceptedCheckpoint"])
	}
	if !sameInt(current()["assignmentEpoch"], 2) {
		t.Fatal("writer was not scoped to assignment")
	}
	src.EphemeralWriter["exclusion"] = recoveryObject{}
	f.assignments["gw1"][0].Epoch = 3
	postFleet(t, d, b, "/system-config-status", body, 204)
	if !sameInt(current()["assignmentEpoch"], 2) {
		t.Fatal("excluded writer updated epoch")
	}
}
