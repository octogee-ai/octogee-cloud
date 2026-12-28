package adminapi

import (
	"context"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type recoveryBuild map[string]any

func (b recoveryBuild) ResolveBySourceSHA(_ context.Context, sha string) (*ResolvedGatewayRelease, error) {
	return &ResolvedGatewayRelease{SourceSHA: sha, OpenClawSourceSHA: strings.Repeat("d", 40), Payload: b, PayloadHash: helm.CanonicalFingerprint(map[string]any(b))}, nil
}

type recoveryPort struct {
	*placementFixture
	build recoveryBuild
}

func newRecoveryPort(t *testing.T) *recoveryPort {
	t.Helper()
	image := func(name, digit string) map[string]any {
		return map[string]any{"imageRepository": "registry.example/" + name, "imageTag": "next@sha256:" + strings.Repeat(digit, 64)}
	}
	build := recoveryBuild(image("gateway", "1"))
	build["gatewayEdgeImage"] = image("edge", "2")
	return &recoveryPort{placementFixture: &placementFixture{t: t, db: postgresAdminFixture(t), now: 9_000_000}, build: build}
}

func (p *recoveryPort) recover(gateway, kind, body string) (int, string, []platformstate.OperationRecord) {
	p.t.Helper()
	server := NewServer(ServerDeps{Store: p.db, InternalServiceKey: "fixture", ReleaseAuthority: p.build, Now: func() time.Time { return time.UnixMilli(p.now) }})
	defer server.Shutdown(context.Background())
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/admin/gateways/"+gateway+"/recover-"+kind, strings.NewReader(body))
	req.Header.Set("X-Internal-Service-Key", "fixture")
	req.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(w, req)
	ops, err := p.db.Journal.ListOperationsByStatus(p.t.Context(), []string{"pending"})
	p.check(err)
	return w.Code, w.Body.String(), slices.DeleteFunc(ops, func(op platformstate.OperationRecord) bool { return op.Kind != "restart-gateway" })
}

func TestPostgresRestoreRecoveryFollowsOnlyItsOwnFailedPredecessor(t *testing.T) {
	const id, move, failed = "shared-home", "return-1", "recovery-1"
	build := `{"sourceSha":"` + strings.Repeat("a", 40) + `","operationId":`
	images := placementRow{"gateway": "old-gateway", "gateway-edge": "old-edge"}
	attempt := placementRow{"uid": "uid-ada", "attemptId": "attempt-1", "gatewayId": id, "assignmentEpoch": 3, "claimStartedAt": 200, "dispatchedAt": 100}

	type state struct{ move, recovery, fence placementRow }
	for _, tc := range []struct {
		name   string
		want   int
		change func(*state)
	}{
		{"failed predecessor", 202, func(*state) {}},
		{"still running", 409, func(s *state) { s.recovery["status"] = "running"; delete(s.recovery, "completedAt") }},
		{"succeeded", 409, func(s *state) { s.recovery["status"] = "succeeded" }},
		{"already recovered", 409, func(s *state) { s.recovery["restoreRuntimeRecovery"] = placementRow{"completedAt": 500} }},
		{"unknown", 409, func(s *state) { s.recovery = nil }},
		{"of another gateway", 409, func(s *state) { s.recovery["input"].(placementRow)["gatewayId"] = "shared-other" }},
		{"no fence", 409, func(s *state) { s.fence = nil }},
		{"fence of another recovery", 409, func(s *state) { s.fence["attemptId"] = "foreign" }},
		{"fence for other images", 409, func(s *state) { s.fence["target"].(placementRow)["images"] = placementRow{"gateway": "x"} }},
		{"changed restore attempt", 409, func(s *state) {
			changed := maps.Clone(attempt)
			changed["claimStartedAt"] = 201
			s.move["restoreAttempt"] = changed
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newRecoveryPort(t)
			s := state{
				move: placementRow{"kind": "migrate-user", "status": "failed", "createdAt": 1, "completedAt": 2, "restoreAttempt": attempt},
				recovery: placementRow{"kind": "restart-gateway", "status": "failed", "createdAt": 3, "completedAt": 500, "gatewayId": id,
					"input": placementRow{"gatewayId": id, "restoreRecovery": placementRow{"operationId": move, "sourceSha": strings.Repeat("b", 40), "images": images, "reauthorize": attempt}}},
				fence: placementRow{"kind": "restore-recovery", "attemptId": failed, "gatewayId": id, "phase": "dispatched",
					"target": placementRow{"podUid": "pod-1", "restoreOperationId": move, "images": images}},
			}
			tc.change(&s)
			root := placementRow{}
			if s.fence != nil {
				root["runtimeRestartFence"] = s.fence
			}
			p.root(id, root)
			p.operation(move, s.move)
			if s.recovery != nil {
				p.operation(failed, s.recovery)
			}
			before, err := p.db.Gateways.GetRoot(t.Context(), id)
			p.check(err)
			status, out, queued := p.recover(id, "restore", build+`"`+move+`","reauthorizeAttemptId":"attempt-1","supersedeRecoveryId":"`+failed+`"}`)
			after, err := p.db.Gateways.GetRoot(t.Context(), id)
			p.check(err)
			if status != tc.want || (len(queued) == 1) != (tc.want == 202) || after.Revision != before.Revision {
				t.Fatalf("%d %s, queued %+v", status, out, queued)
			}
			if tc.want != 202 {
				return
			}
			recovery := rebuildMap(queued[0].Input["restoreRecovery"])
			previous := rebuildMap(recovery["supersede"])
			if previous["operationId"] != failed || previous["completedAt"] != float64(500) || rebuildMap(previous["fence"])["attemptId"] != failed ||
				rebuildMap(recovery["reauthorize"])["attemptId"] != "attempt-1" || !strings.HasPrefix(asString(rebuildMap(recovery["images"])["gateway-edge"]), "registry.example/edge:next@sha256:") {
				t.Errorf("queued %v", recovery)
			}
		})
	}

	p := newRecoveryPort(t)
	p.root(id, nil)
	for _, body := range []string{
		`{"sourceSha":"short","operationId":"return-1"}`, build + `"foreign/path"}`, build + `"return-1","images":{}}`,
		build + `"return-1","supersedeRecoveryId":"recovery-1"}`, build + `"return-1","reauthorizeAttemptId":"attempt-1","supersedeRecoveryId":"foreign/path"}`,
	} {
		if status, out, queued := p.recover(id, "restore", body); status != 400 || len(queued) != 0 {
			t.Errorf("%s: %d %s", body, status, out)
		}
	}
}

func TestPostgresSourceRecoveryNeedsUnchangedCustody(t *testing.T) {
	const id, uid, coach = "shared-home", "uid-ada", "octogee-ada-coach"
	sha := strings.Repeat("a", 40)
	withPair := `,"pairedSourceSha":"` + strings.Repeat("b", 40) + `"`
	pair := func(p *recoveryPort, live map[string]any, readyPods int) {
		p.root("shared-next", nil)
		p.check(p.db.FleetRegistry.Create(t.Context(), placementRow{"gatewayId": "shared-next", "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": placementRow{}, "lastError": placementRow{},
			"heartbeat": p.ready(), "kubernetes": placementRow{"status": "ready", "observedAt": p.now - 1000, "totalPods": 1, "readyPods": readyPods}}))
		p.check(p.db.Gateways.CreateInitialRelease(t.Context(), platformstate.GatewayRelease{GatewayID: "shared-next", Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: live, PayloadHash: helm.CanonicalFingerprint(live)}))
		p.check(p.db.ControllerState.PutSharedPoolScaler(t.Context(), platformstate.SharedPoolScalerState{SchemaVersion: 1, ActionSequence: 1,
			Replacements: []map[string]any{{"sourceGatewayId": id, "targetGatewayId": "shared-next", "updatedAt": p.now}}}, true, nil))
	}
	for _, tc := range []struct {
		name, extra string
		want, epoch int
		change      func(*recoveryPort)
	}{
		{"complete custody", "", 202, 1, func(*recoveryPort) {}},
		{"no agent store", "", 409, 0, func(*recoveryPort) {}},
		{"store of another assignment", "", 409, 2, func(*recoveryPort) {}},
		{"user being moved", "", 409, 1, func(p *recoveryPort) {
			p.check(p.db.Users.SetFence(t.Context(), uid, "migration", placementRow{"operationId": "move-1"}, "absent"))
		}},
		{"operation for one of its users", "", 409, 1, func(p *recoveryPort) {
			pair(p, p.build, 1)
			p.operation("other-1", placementRow{"kind": "prewarm-gateway", "status": "running", "createdAt": 1, "startedAt": 2, "inputUid": uid, "input": placementRow{"uid": uid, "gatewayId": "builder-next"}})
		}},
		{"replacement on the named build", withPair, 202, 1, func(p *recoveryPort) { pair(p, p.build, 1) }},
		{"replacement not ready", withPair, 409, 1, func(p *recoveryPort) { pair(p, p.build, 0) }},
		{"replacement on another build", withPair, 409, 1, func(p *recoveryPort) { pair(p, placementRow{"imageTag": "other"}, 1) }},
		{"no replacement", withPair, 409, 1, func(*recoveryPort) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newRecoveryPort(t)
			p.root(id, placementRow{"desiredStatus": "draining"})
			p.user(uid, "ada", id, placementRow{"openclaw": placementRow{"status": "complete"}})
			if tc.epoch != 0 {
				p.check(p.db.AgentStores.Put(t.Context(), uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: coach, GatewayID: new(id), AssignmentEpoch: &tc.epoch, StoreID: "11111111-1111-1111-1111-111111111111", Schema: "agent_ada", RecordedAt: 1}))
			}
			tc.change(p)
			status, out, queued := p.recover(id, "source", `{"sourceSha":"`+sha+`"`+tc.extra+`}`)
			if status != tc.want || (len(queued) == 1) != (tc.want == 202) {
				t.Fatalf("%d %s, queued %d", status, out, len(queued))
			}
			if tc.want != 202 {
				return
			}
			recovery := rebuildMap(queued[0].Input["sourceRecovery"])
			stores, _ := recovery["postgresAgentStores"].([]any)
			if len(stores) != 1 || rebuildMap(stores[0])["agentId"] != coach || (recovery["pairedRelease"] != nil) != (tc.extra != "") {
				t.Errorf("queued %v", recovery)
			}
		})
	}

	p := newRecoveryPort(t)
	for _, body := range []string{`{"sourceSha":"short"}`, `{"sourceSha":"` + sha + `","restoreAttempt":{}}`, `{"sourceSha":"` + sha + `","pairedSourceSha":"` + sha + `"}`} {
		if status, out, _ := p.recover(id, "source", body); status != 400 {
			t.Errorf("%s: %d %s", body, status, out)
		}
	}
}
