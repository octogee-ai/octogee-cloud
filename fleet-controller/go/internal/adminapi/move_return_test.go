package adminapi

import (
	"strconv"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresLiveReturnAdmission(t *testing.T) {
	ctx := t.Context()
	db := postgresAdminFixture(t)
	for i, scenario := range []string{"idle", "admin", "legacy-admin", "advance-first", "prepared", "prepared-explicit", "unrequested", "wrong-actor", "wrong-epoch", "wrong-operation", "missing-activation", "wrong-generation", "wrong-target", "target-unready"} {
		t.Run(scenario, func(t *testing.T) {
			suffix := strconv.Itoa(i)
			uid, slug, from, to := "u-ret-"+suffix, "bob"+suffix, "builder-bob"+suffix, "shared-blue"+suffix
			activation := "builder-activate-" + from + "-g19"
			m := PlacementMove{UID: uid, Slug: slug, From: from, To: to, ID: "builder-return-" + from + "-g19", Source: leaseSource}
			f := placementFixture{t: t, db: db, now: 50000}
			f.root(to, nil)
			f.runtime(to, f.ready(), nil)
			if scenario != "target-unready" {
				f.check(f.db.FleetRegistry.Patch(ctx, to, placementRow{"kubernetes": placementRow{"status": "ready", "readyPods": 1, "totalPods": 1, "observedAt": 49000}}, nil))
			}
			f.user(uid, slug, "", placementRow{"openclaw": placementRow{"status": "complete"}})
			f.isolated(from, uid, slug, placementRow{"allocation": placementRow{"leaseId": "lease", "generation": 19, "claimedByUid": uid}})
			f.check(f.db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 27, CreatedAt: 1000, UpdatedAt: 1000}))
			f.mirror(uid, from)
			l := placementRow{"leaseId": "lease", "generation": 19, "status": "active", "builderSlug": slug, "sourceGatewayId": "shared-old", "sourceAssignmentEpoch": 26, "targetGatewayId": from, "activationOperationId": activation, "activeAt": 1200, "pendingDemand": placementRow{"eventKey": "demand"}}
			if scenario == "prepared" || scenario == "prepared-explicit" {
				f.isolated("gw-preparing"+suffix, uid, slug, nil)
				f.runtime("gw-preparing"+suffix, f.ready(), nil)
				f.check(f.db.FleetRegistry.Patch(ctx, "gw-preparing"+suffix, placementRow{"vmHome": placementRow{"durableRebuildCandidate": placementRow{"phase": "preparing"}}}, nil))
			}
			switch scenario {
			case "admin", "prepared-explicit":
				l["returnRequestedAt"] = 1500
			case "advance-first":
				l["status"], l["returningAt"], l["returnOperationId"] = "returning", 1500, m.ID
			case "legacy-admin", "unrequested", "wrong-actor", "wrong-epoch", "wrong-operation", "missing-activation":
				meta := placementRow{"returnRequestedBy": "admin", "returnRequestedAt": 1500}
				l["status"], l["reason"], l["metadata"] = "returning", "admin-return", meta
				if scenario == "wrong-actor" {
					meta["returnRequestedBy"] = ""
				}
				if scenario == "wrong-epoch" {
					l["sourceAssignmentEpoch"] = 27
				}
				if scenario == "wrong-operation" {
					l["returnOperationId"] = "builder-return-" + from + "-g18"
				}
				if scenario == "unrequested" {
					delete(l, "metadata")
				}
				if scenario != "missing-activation" {
					f.operation(activation, placementRow{"kind": "migrate-user", "origin": "automatic", "status": "succeeded", "createdAt": 1, "startedAt": 10, "completedAt": 1300, "rolledBack": false, "cutoverCommittedAt": 1000, "schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": 1300, "inputUid": uid, "gatewayId": from, "input": placementRow{"uid": uid, "userSlug": slug, "fromGatewayId": "shared-old", "toGatewayId": from, "source": leaseSource}})
				}
			case "wrong-generation":
				l["generation"] = 20
			case "wrong-target":
				l["targetGatewayId"] = "builder-other"
			}
			f.lease(uid, l)
			user := func() *platformstate.PlatformUserRecord { u, e := f.db.Users.Get(ctx, uid); f.check(e); return u }
			before := user()
			assertUnchanged := func() {
				t.Helper()
				op, e := f.db.Journal.GetOperation(ctx, m.ID)
				f.check(e)
				if op != nil || user().Revision != before.Revision {
					t.Fatal("changed state on refusal or preview")
				}
			}
			success := scenario == "idle" || scenario == "admin" || scenario == "legacy-admin" || scenario == "advance-first" || scenario == "prepared-explicit"
			_, err := m.Enqueue(ctx, f.db, f.now, true)
			if success != (err == nil) {
				t.Fatal("dry-run", err)
			}
			assertUnchanged()
			out, err := m.Enqueue(ctx, f.db, f.now, false)
			if !success {
				if err == nil {
					t.Fatal("unsafe return accepted")
				}
				assertUnchanged()
				return
			}
			f.check(err)
			after := user()
			next := after.ActivationLease
			if out["outcome"] != "created" || next["status"] != "returning" || next["returnOperationId"] != m.ID || next["returningAt"] == nil || next["pendingDemand"] == nil {
				t.Fatal("incomplete atomic return", next)
			}
			if scenario == "legacy-admin" && (next["returnRequestedAt"] != float64(1500) || next["returnRequestedBy"] != "admin" || next["metadata"] == nil) {
				t.Fatal("request evidence lost", next)
			}
			again, err := m.Enqueue(ctx, f.db, f.now+1, false)
			f.check(err)
			q := leaseCommand{uid: uid, id: "lease", from: "active", to: "returning", operation: m.ID, generation: 19}
			_, err = q.apply(ctx, &ServerDeps{Store: f.db, Now: time.Now}, false)
			f.check(err)
			if again["outcome"] != "already-enqueued" || user().Revision != after.Revision {
				t.Fatal("replay changed lease")
			}
		})
	}
}
