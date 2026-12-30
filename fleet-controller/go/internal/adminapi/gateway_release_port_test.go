package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type gatewayReleasePort struct {
	*placementFixture
	beforeAudit func()
	build       fixedBuild
}

func newGatewayReleasePort(t *testing.T) *gatewayReleasePort {
	t.Helper()
	return &gatewayReleasePort{placementFixture: &placementFixture{t: t, db: postgresAdminFixture(t), now: 9_000_000}, build: fixedBuild{"imageRepository": "reg/octogee-gateway", "imageTag": "next"}}
}

func (p *gatewayReleasePort) call(method, path, body string) (int, map[string]any) {
	p.t.Helper()
	server := NewServer(ServerDeps{Store: p.db, Now: func() time.Time { return time.UnixMilli(p.now) },
		ReleaseAuthority: p.build,
		Auditor: &MutationAuditor{Store: p.db, Now: func() time.Time {
			if fn := p.beforeAudit; fn != nil {
				p.beforeAudit = nil
				fn()
			}
			return time.UnixMilli(p.now)
		}},
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
	})
	defer server.Shutdown(context.Background())
	w := httptest.NewRecorder()
	req := httptest.NewRequest(method, "/api/admin"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer operator")
	req.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (p *gatewayReleasePort) appendRelease(id string, latest int, imageTag string) {
	p.t.Helper()
	note := "bump"
	_, err := p.db.Gateways.AppendRelease(p.t.Context(), platformstate.AppendGatewayReleaseInput{GatewayID: id, ExpectedLatestRelease: latest, CreatedAt: 2000, CreatedBy: "fixture", Note: &note,
		Payload: placementRow{"imageRepository": "registry.example/gateway", "imageTag": imageTag}, PayloadHash: "hash-" + imageTag, Activate: true, UpdatedBy: "fixture"})
	p.check(err)
}

func (p *gatewayReleasePort) gateway(id string) *platformstate.GatewayRoot {
	p.t.Helper()
	root, err := p.db.Gateways.GetRoot(p.t.Context(), id)
	p.check(err)
	return root
}

func (p *gatewayReleasePort) rollouts(id string) int {
	p.t.Helper()
	ops, err := p.db.Journal.ListOperationsByStatus(p.t.Context(), []string{"pending", "running"})
	p.check(err)
	n := 0
	for _, op := range ops {
		if op.Kind == "rollout" && ptrStringValue(op.GatewayID) == id {
			n++
		}
	}
	return n
}

func TestPostgresGatewayRollbackCutsANewReleaseAndNeverRewritesHistory(t *testing.T) {
	p := newGatewayReleasePort(t)
	p.user("uid-gamma", "gamma", "", nil)
	p.isolated("builder-gamma", "uid-gamma", "gamma", nil)
	p.release("builder-gamma", 1, "abc1234")
	p.appendRelease("builder-gamma", 1, "deadbee")

	status, body := p.call("GET", "/gateways/builder-gamma/releases", "")
	releases, _ := body["releases"].([]any)
	if status != 200 || body["latestRelease"] != float64(2) || body["desiredRelease"] != float64(2) || len(releases) != 2 ||
		releases[0].(map[string]any)["release"] != float64(2) || releases[0].(map[string]any)["note"] != "bump" || releases[1].(map[string]any)["release"] != float64(1) {
		t.Fatalf("releases: %d %v", status, body)
	}
	if status, _ := p.call("GET", "/gateways/builder-missing/releases", ""); status != 404 {
		t.Fatalf("missing gateway releases: %d", status)
	}
	if status, _ := p.call("POST", "/gateways/builder-gamma/releases/9/rollback", "{}"); status != 404 || p.gateway("builder-gamma").LatestRelease != 2 || p.rollouts("builder-gamma") != 0 {
		t.Fatalf("unknown release: %d", status)
	}

	status, body = p.call("POST", "/gateways/builder-gamma/releases/1/rollback", "{}")
	if status != 202 || body["release"] != float64(3) || body["rolledBackFrom"] != float64(1) {
		t.Fatalf("rollback: %d %v", status, body)
	}
	third, err := p.db.Gateways.GetRelease(t.Context(), "builder-gamma", 3)
	p.check(err)
	if third == nil || third.Payload["imageTag"] != "abc1234" || ptrIntValue(third.SourceRelease) != 1 || !strings.Contains(ptrStringValue(third.Note), "rollback to release 1") {
		t.Fatalf("release 3 %+v", third)
	}
	for release, tag := range map[int]string{1: "abc1234", 2: "deadbee"} {
		old, err := p.db.Gateways.GetRelease(t.Context(), "builder-gamma", release)
		p.check(err)
		if old.Payload["imageTag"] != tag {
			t.Fatalf("release %d rewritten: %v", release, old.Payload)
		}
	}
	if root := p.gateway("builder-gamma"); root.LatestRelease != 3 {
		t.Fatalf("root %+v", root)
	}
	op, err := p.db.Journal.GetOperation(t.Context(), asString(body["operationId"]))
	p.check(err)
	if op == nil || op.Kind != "rollout" || op.Input["gatewayId"] != "builder-gamma" || op.Input["targetRelease"] != float64(3) || p.rollouts("builder-gamma") != 1 {
		t.Fatalf("rollout %+v", op)
	}
}

func TestPostgresRetirementWaitsForTheDesiredReleaseToGoLive(t *testing.T) {
	p := newGatewayReleasePort(t)
	p.root("shared-zeta", nil)
	p.release("shared-zeta", 1, "abc1234")
	p.appendRelease("shared-zeta", 1, "deadbee")
	p.check(p.db.FleetRegistry.Create(t.Context(), placementRow{"gatewayId": "shared-zeta", "runtime": "cluster", "createdAt": 1, "release": 2, "lifecycle": "serving", "helm": placementRow{}, "lastError": placementRow{}, "heartbeat": p.ready()}))
	if root := p.gateway("shared-zeta"); root.DesiredRelease != 2 || ptrIntValue(root.LiveRelease) != 1 {
		t.Fatalf("fixture %+v", root)
	}
	status, body := p.call("DELETE", "/gateways/shared-zeta", "")
	if status != 409 {
		t.Fatalf("%d %v", status, body)
	}
	root := p.gateway("shared-zeta")
	if root.DesiredStatus != "running" || root.RetirementClaim != nil || p.rollouts("shared-zeta") != 0 {
		t.Fatalf("refused retirement claimed %+v", root)
	}
	ops, err := p.db.Journal.ListOperationsByStatus(t.Context(), []string{"pending"})
	p.check(err)
	for _, op := range ops {
		if op.Kind == "retire-gateway" {
			t.Fatalf("refused retirement queued %s", op.ID)
		}
	}
}

func TestPostgresGatewayReleaseLocksRootUntilCommit(t *testing.T) {
	const id = "shared-canary"
	p := newGatewayReleasePort(t)
	p.root(id, nil)
	ctx := t.Context()
	// Probe from another connection after the recheck but before AppendRelease.
	probe := func() error {
		query := platformstate.Qualify("SELECT 1 FROM $schema.gateways WHERE gateway_id=$1 FOR UPDATE NOWAIT", p.db.Schema())
		var one int
		return p.db.Pool().QueryRow(ctx, query, id).Scan(&one)
	}
	p.check(p.db.Transaction(ctx, platformstate.TransactionOptions{Label: "test.gateway-release-lock"}, func(tx *platformstate.Store) error {
		if err := checkGatewayReleaseAppend(ctx, tx, id, 0); err != nil {
			return err
		}
		if err := probe(); platformstate.SQLState(err) != "55P03" {
			t.Errorf("competing gateway claim should be locked out, got %v", err)
		}
		return nil
	}))
	p.check(probe())
}

func TestPostgresGatewayReleaseRechecksRestartAndRetirement(t *testing.T) {
	const id = "shared-canary"
	for _, request := range []struct{ path, body string }{
		{"/deploy", `{"sourceSha":"` + strings.Repeat("a", 40) + `"}`},
		{"/releases/1/rollback", "{}"},
	} {
		for _, reason := range []string{"runtime-restart-in-flight", "gateway-retired"} {
			t.Run(request.path[1:]+"/"+reason, func(t *testing.T) {
				p := newGatewayReleasePort(t)
				p.root(id, nil)
				p.runtime(id, p.ready(), nil)
				p.release(id, 1, "abc1234")
				// Both handlers enter the audit after reading the gateway and
				// before the release transaction. Neither claim bumps latestRelease.
				p.beforeAudit = func() {
					if reason == "gateway-retired" {
						if status, body := p.call("DELETE", "/gateways/"+id, ""); status != 202 {
							t.Fatalf("retire: %d %v", status, body)
						}
						return
					}
					p.check(p.db.Journal.CreateOperation(t.Context(), placementRow{
						"id": "restart-1", "kind": "restart-gateway", "status": "running", "createdBy": "fixture", "createdAt": 1, "startedAt": 2,
						"gatewayId": id, "input": placementRow{"gatewayId": id, "release": 1}, "steps": []any{},
					}))
					p.check(p.db.Gateways.CompareAndSetRuntimeRestartFence(t.Context(), id, nil, placementRow{
						"gatewayId": id, "kind": "process", "attemptId": "restart-1", "phase": "dispatched",
					}))
				}
				status, body := p.call("POST", "/gateways/"+id+request.path, request.body)
				if p.beforeAudit != nil || status != 409 || body["code"] != "precondition-failed" || body["reasonCode"] != reason {
					t.Errorf("%s: %d %v", request.path, status, body)
				}
				if root := p.gateway(id); root.LatestRelease != 1 || root.DesiredRelease != 1 || p.rollouts(id) != 0 {
					t.Errorf("%s changed release: latest %d desired %d rollouts %d", request.path, root.LatestRelease, root.DesiredRelease, p.rollouts(id))
				}
			})
		}
	}
}

func TestPostgresGatewayReleaseWaitsForARunningComputer(t *testing.T) {
	const id, uid = "builder-gamma", "uid-gamma"
	deploy := `{"sourceSha":"` + strings.Repeat("a", 40) + `"}`
	for _, tc := range []struct {
		name, desired, power  string
		home                  placementRow
		newRelease, reinstall bool
		reason                string
	}{
		{"paused", "paused", "SUSPENDED", placementRow{}, false, true, "computer-not-running"},
		{"waking", "running", "SUSPENDED", placementRow{}, false, false, "computer-not-running"},
		{"paused before its computer stopped", "paused", "RUNNING", placementRow{}, false, false, "computer-park-unsettled"},
		{"suspended before its park settled", "paused", "SUSPENDED", placementRow{"checkpointRequestedAt": 7, "parkRequestedAt": 7}, false, false, "computer-park-unsettled"},
		{"resumed before its park settled", "running", "RUNNING", placementRow{"checkpointRequestedAt": 7, "parkRequestedAt": 7}, false, false, "computer-park-unsettled"},
		{"running", "running", "RUNNING", placementRow{}, true, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newGatewayReleasePort(t)
			p.user(uid, "gamma", "", nil)
			p.isolated(id, uid, "gamma", placementRow{"desiredStatus": tc.desired})
			p.release(id, 1, "abc1234")
			p.appendRelease(id, 1, "deadbee")
			p.check(p.db.FleetRegistry.Create(t.Context(), placementRow{"gatewayId": id, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": placementRow{}, "lastError": placementRow{}, "heartbeat": p.ready(), "vmHome": tc.home,
				"vm": placementRow{"instanceName": "name", "zone": "zone", "instanceId": "123", "status": tc.power, "startedAt": 5}}))

			for _, change := range []struct {
				method, path, body string
				accepted           bool
			}{
				{"POST", "/deploy", deploy, tc.newRelease},
				{"POST", "/releases/2/rollback", "{}", tc.newRelease},
				{"PATCH", "", `{"desiredRelease":2}`, tc.newRelease},
				{"POST", "/releases/1/rollback", "{}", tc.reinstall},
				{"PATCH", "", `{"desiredRelease":1}`, true},
			} {
				before, queued := p.gateway(id), p.rollouts(id)
				status, body := p.call(change.method, "/gateways/"+id+change.path, change.body)
				if change.accepted {
					if status != 202 {
						t.Fatalf("%s %s: %d %v", change.method, change.path, status, body)
					}
					continue
				}
				after := p.gateway(id)
				if status != 409 || body["reasonCode"] != tc.reason || after.LatestRelease != before.LatestRelease || after.DesiredRelease != before.DesiredRelease || p.rollouts(id) != queued {
					t.Fatalf("%s %s: %d %v, release %d/%d", change.method, change.path, status, body, after.DesiredRelease, after.LatestRelease)
				}
			}
			if after := p.gateway(id); after.DesiredRelease != 1 {
				t.Fatalf("desired release %d after returning to the installed release", after.DesiredRelease)
			}
			if tc.name == "running" {
				status, body := p.call("PATCH", "/gateways/"+id, `{"desiredStatus":"paused","desiredRelease":2}`)
				after := p.gateway(id)
				if status != 409 || body["reasonCode"] != "computer-park-unsettled" || after.DesiredStatus != "running" || after.DesiredRelease != 1 {
					t.Fatalf("combined pause+release PATCH on running computer: %d %v, status=%s desired=%d", status, body, after.DesiredStatus, after.DesiredRelease)
				}
			}
		})
	}
}

func TestPostgresDeployAcceptsOnlyABuildAndItsOwner(t *testing.T) {
	const id = "shared-canary"
	sha := strings.Repeat("a", 40)
	p := newGatewayReleasePort(t)
	p.root(id, nil)
	p.release(id, 1, "abc1234")
	for _, body := range []string{
		`{}`, `{"sourceSha":"deadbeef"}`, `{"sourceSha":"` + strings.ToUpper(sha) + `"}`,
		`{"sourceSha":"` + sha + `","version":"v1.2.3"}`,
		`{"sourceSha":"` + sha + `","environmentBuilderOwnerUid":""}`,
		`{"sourceSha":"` + sha + `","environmentBuilderOwnerUid":"a/b"}`,
		`{"sourceSha":"` + sha + `","environmentBuilderOwnerUid":7}`,
	} {
		if status, out := p.call("POST", "/gateways/"+id+"/deploy", body); status != 400 {
			t.Errorf("%s: %d %v", body, status, out)
		}
	}
	if root := p.gateway(id); root.LatestRelease != 1 || p.rollouts(id) != 0 {
		t.Errorf("a refused deploy changed release %d", root.LatestRelease)
	}
}

func TestPostgresAutomaticDeployYieldsToADurableRebuild(t *testing.T) {
	const id, uid = "builder-gamma", "u-gamma"
	build := `{"sourceSha":"` + strings.Repeat("a", 40) + `"`
	deploy := func(p *gatewayReleasePort, owner string) (int, map[string]any) {
		return p.call("POST", "/gateways/"+id+"/deploy", build+`,"environmentBuilderOwnerUid":"`+owner+`"}`)
	}
	prepare := func(p *gatewayReleasePort, gateway string) {
		p.check(p.db.FleetRegistry.Patch(t.Context(), gateway, placementRow{"vmHome": placementRow{"durableRebuildCandidate": placementRow{"phase": "preparing", "uid": uid}}}, nil))
	}
	sql := func(p *gatewayReleasePort, query string) {
		_, err := p.db.Pool().Exec(t.Context(), platformstate.Qualify(query, p.db.Schema()), id)
		p.check(err)
	}
	rebuild := func(p *gatewayReleasePort, origin, status string) {
		p.operation("rebuild-1", placementRow{"kind": "migrate-user", "status": status, "origin": origin, "createdAt": 1, "inputUid": uid,
			"input": placementRow{"uid": uid, "source": rebuildSource, "durableRebuild": true}})
	}
	for _, test := range []struct {
		name, owner string
		change      func(*gatewayReleasePort)
		status      int
	}{
		{"its owner", uid, func(*gatewayReleasePort) {}, 202},
		{"another owner", "u-delta", func(*gatewayReleasePort) {}, 409},
		{"operator rebuild finished", uid, func(p *gatewayReleasePort) { rebuild(p, "operator", "succeeded") }, 409},
		{"rebuild running", uid, func(p *gatewayReleasePort) { rebuild(p, "automatic", "running") }, 409},
		{"earlier automatic rebuild", uid, func(p *gatewayReleasePort) { rebuild(p, "automatic", "succeeded") }, 202},
		{"destination in preparation", uid, func(p *gatewayReleasePort) {
			p.isolated("builder-next", uid, "gamma", placementRow{"createdAt": p.now - 1000})
			p.runtime("builder-next", p.ready(), nil)
			prepare(p, "builder-next")
		}, 409},
		{"itself the destination in preparation", uid, func(p *gatewayReleasePort) { prepare(p, id) }, 409},
		{"live release altered", uid, func(p *gatewayReleasePort) {
			sql(p, "UPDATE $schema.gateway_releases SET payload_hash=repeat('f',64) WHERE gateway_id=$1")
		}, 409},
		{"live release missing", uid, func(p *gatewayReleasePort) {
			sql(p, "DELETE FROM $schema.gateway_releases WHERE gateway_id=$1")
		}, 409},
		{"live release altered and no OpenClaw build", uid, func(p *gatewayReleasePort) {
			delete(p.build, "openclawSourceSha")
			sql(p, "UPDATE $schema.gateway_releases SET payload_hash=repeat('f',64) WHERE gateway_id=$1")
		}, 409},
		{"another OpenClaw build", uid, func(p *gatewayReleasePort) { p.build["openclawSourceSha"] = strings.Repeat("e", 40) }, 409},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := newGatewayReleasePort(t)
			p.build["openclawSourceSha"] = strings.Repeat("d", 40)
			p.user(uid, "gamma", "", nil)
			p.isolated(id, uid, "gamma", placementRow{"createdAt": p.now - 1000})
			p.runtime(id, p.ready(), nil)
			live := placementRow{"imageRepository": "reg/octogee-gateway", "imageTag": "live", "openclawSourceSha": strings.Repeat("d", 40)}
			p.check(p.db.Gateways.CreateInitialRelease(t.Context(), platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: live, PayloadHash: helm.CanonicalFingerprint(live)}))
			p.beforeAudit = func() { test.change(p) }
			if strings.HasSuffix(test.name, "OpenClaw build") {
				p.beforeAudit = nil
				test.change(p)
			}
			status, out := deploy(p, test.owner)
			if status != test.status {
				t.Fatalf("deploy: %d %v", status, out)
			}
			if status != 202 {
				if p.gateway(id).LatestRelease != 1 || p.rollouts(id) != 0 {
					t.Error("a refused deploy added a release")
				}
				if status, out := p.call("POST", "/gateways/"+id+"/deploy", build+"}"); status != 202 {
					t.Errorf("an operator deploy was refused: %d %v", status, out)
				}
				return
			}
			op, err := p.db.Journal.GetOperation(t.Context(), asString(out["operationId"]))
			p.check(err)
			if ptrStringValue(op.InputUID) != uid || op.Input["environmentRollout"] != true || ptrStringValue(op.Origin) != "automatic" {
				t.Errorf("a rebuild cannot see this rollout: %+v", op)
			}
		})
	}
}

func TestPostgresGatewayDeployRefusesEphemeralHome(t *testing.T) {
	p := newGatewayReleasePort(t)
	ctx := t.Context()
	const uid, slug = "uid-ephem", "ephem"
	const ephemeralID, persistentID = "builder-ephem-s-1", "builder-persist-m-1"
	p.user(uid, slug, "", nil)
	p.isolated(ephemeralID, uid, slug, placementRow{
		"allocation": placementRow{"leaseId": "lease-ephem", "generation": 1, "claimedByUid": uid, "ephemeralHomeGiB": 4},
	})
	p.release(ephemeralID, 1, "abc1234")
	p.isolated(persistentID, uid, slug, nil)
	p.release(persistentID, 1, "abc1234")

	sha := strings.Repeat("b", 40)
	for _, tc := range []struct {
		name, method, path, body string
	}{
		{"operator deploy", "POST", "/gateways/" + ephemeralID + "/deploy", `{"sourceSha":"` + sha + `"}`},
		{"automatic deploy", "POST", "/gateways/" + ephemeralID + "/deploy", `{"sourceSha":"` + sha + `","environmentBuilderOwnerUid":"` + uid + `"}`},
		{"rollback", "POST", "/gateways/" + ephemeralID + "/releases/1/rollback", `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := p.call(tc.method, tc.path, tc.body)
			if status != 409 || !strings.Contains(asString(body["error"]), "return this builder to a shared gateway") {
				t.Fatalf("%s on ephemeral home: status=%d body=%v", tc.name, status, body)
			}
			if root := p.gateway(ephemeralID); root.LatestRelease != 1 || root.DesiredRelease != 1 || p.rollouts(ephemeralID) != 0 {
				t.Fatalf("%s mutated ephemeral home release: latest=%d desired=%d rollouts=%d", tc.name, root.LatestRelease, root.DesiredRelease, p.rollouts(ephemeralID))
			}
		})
	}

	// Persistent-home gateway deploy still succeeds.
	status, body := p.call("POST", "/gateways/"+persistentID+"/deploy", `{"sourceSha":"`+sha+`"}`)
	if status != 202 || body["release"] != float64(2) || p.rollouts(persistentID) != 1 {
		t.Fatalf("persistent home deploy: status=%d body=%v rollouts=%d", status, body, p.rollouts(persistentID))
	}

	// Transactional append guard rejects ephemeral-home gateways with the
	// specific refusal code, and accepts persistent-home gateways as a control.
	err := p.db.Transaction(ctx, platformstate.TransactionOptions{Label: "test.ephemeral-append-guard"}, func(tx *platformstate.Store) error {
		return checkGatewayReleaseAppend(ctx, tx, ephemeralID, 0)
	})
	var refusal *HTTPRefusalError
	if !errors.As(err, &refusal) || refusal.Status != 409 || refusal.Body["reasonCode"] != "ephemeral-home-in-place-deploy" || !strings.Contains(asString(refusal.Body["error"]), "return this builder to a shared gateway") {
		t.Fatalf("checkGatewayReleaseAppend on ephemeral home: got %v, want 409 ephemeral-home-in-place-deploy", err)
	}
	err = p.db.Transaction(ctx, platformstate.TransactionOptions{Label: "test.persistent-append-control"}, func(tx *platformstate.Store) error {
		return checkGatewayReleaseAppend(ctx, tx, persistentID, 0)
	})
	if err != nil {
		t.Fatalf("checkGatewayReleaseAppend on persistent home control failed: %v", err)
	}
}
