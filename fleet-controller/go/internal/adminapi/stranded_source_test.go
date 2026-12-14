package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func testStrandedSource(t *testing.T, db *platformstate.Store) {
	type rec = map[string]any
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const uid, from, to, slug = "u-stuck", "shared-stuck", "shared-copy", "stuck"
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, CreatedAt: 1, ProvisioningStartedAt: 2}))
	for _, id := range []string{from, to} {
		check(db.Gateways.CreateRoot(ctx, rec{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	}
	move := "bad-move"
	a := platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "onboarding", State: "quiescing", Epoch: 1, CreatedAt: 1, UpdatedAt: 2, UpdatedByOperationID: &move}
	check(db.Gateways.CreateAssignment(ctx, a))
	check(db.Users.Patch(ctx, uid, rec{"gateway": rec{"gatewayId": from, "gatewayAssignedAt": 1}}, nil))
	check(db.Users.SetFence(ctx, uid, "migration", rec{"operationId": move, "state": "moving", "startedAt": 10}, "absent"))
	input := rec{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}
	step := func(name, status string) rec { return rec{"name": name, "status": status} }
	steps := []any{step("quiesce-source", "done"), step("flush-source", "failed"), step("rollback:unmount-target", "done"), step("rollback:resume-ingress", "failed")}
	check(db.Journal.CreateOperation(ctx, rec{"id": move, "kind": "migrate-user", "status": "failed", "createdAt": 1, "createdBy": "fixture", "startedAt": 10, "completedAt": 20, "input": input, "inputUid": uid, "steps": steps}))
	transfer := platformstate.ScheduleTransfer{UID: uid, MigrationID: "mig-" + move, Slug: slug, SourceGatewayID: from, TargetGatewayID: to, SnapshotAt: 15, Skipped: []any{}, Records: []any{rec{"sourceJobId": "j1", "agentId": "a1", "job": rec{"name": "daily"}}}}
	check(db.ScheduleTransfers.Create(ctx, transfer))
	var calls []string
	state := "refuse"
	var beforeResume func()
	srv := NewServer(ServerDeps{Store: db, Now: func() time.Time { return time.UnixMilli(800) },
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "fixture", Operator: true, OperatorOnly: true}, nil
		}},
		StrandedSourceRPC: func(_ context.Context, id, migration, user, action string, b rec) (rec, error) {
			if migration != "mig-"+move || user != slug {
				t.Fatal("unexpected migration request")
			}
			if (action == "abort-rsync-import" || action == "unmount") != (id == to) {
				t.Fatalf("wrong gateway %s for %s", id, action)
			}
			calls = append(calls, action)
			ack := rec{"slug": slug, "migrationId": migration}
			switch action {
			case "resume":
				if beforeResume != nil {
					beforeResume()
				}
				if state == "refuse" {
					return nil, &surge.SchedulerError{Status: 409}
				}
				ack["resumed"] = true
			case "schedules":
				if b["op"] != "restore" || len(b["records"].([]any)) != 1 {
					t.Fatal("wrong restore request")
				}
				if state == "lost" {
					return nil, errors.New("unavailable")
				}
				if state == "partial" {
					return nil, &surge.SchedulerError{Status: 503}
				}
				ack["op"], ack["failed"], ack["created"], ack["existing"] = "restore", []any{}, 1, 0
			case "export-paths":
				ack["sources"] = []any{}
				if state == "partial-home" && b["mode"] == "keys" {
					ack["sources"] = []any{rec{"path": "customer-keys/" + slug}}
				}
			case "abort-rsync-import":
				ack["imported"] = false
			case "unmount":
				ack["unmounted"] = false
			default:
				t.Fatal("unexpected call", action)
			}
			return ack, nil
		}})
	defer srv.Shutdown(ctx)
	request := func(method, path, body string, status int, piece string) rec {
		t.Helper()
		req := httptest.NewRequest(method, "/api/admin/users/"+uid+"/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		srv.Handler().ServeHTTP(out, req)
		if out.Code != status || !strings.Contains(out.Body.String(), piece) {
			t.Fatalf("%s want %d %q got %d %s", path, status, piece, out.Code, out.Body.String())
		}
		var result rec
		check(json.Unmarshal(out.Body.Bytes(), &result))
		return result
	}
	const restore, inspect, retry, release = "restore-serving", "schedule-restore", "schedule-restore/retry", "schedule-restore/release"
	request("GET", inspect, "", 409, "fleet-state-changed")
	request("POST", restore+"?dryRun=true", "{}", 200, "dryRun")
	if len(calls) != 0 {
		t.Fatal("dry run issued RPC")
	}
	clock := time.UnixMilli(800)
	recovery := ServerDeps{Store: db, Now: func() time.Time { return clock }, StrandedSourceRPC: srv.deps.StrandedSourceRPC}
	tick := recovery.RetryStrandedSources(loops.NewStrandedSourceTracker())
	if err := tick(ctx); err == nil || len(calls) != 1 {
		t.Fatal("automatic retry failed to invoke source", calls, err)
	}
	check(tick(ctx))
	if len(calls) != 1 {
		t.Fatal("automatic retry ignored backoff", calls)
	}
	request("POST", restore, "{}", 502, "source-resume-failed")
	state = "partial"
	beforeResume = func() { check(db.Gateways.PatchAssignment(ctx, from, uid, rec{"updatedAt": 4}, nil)) }
	request("POST", restore, "{}", 409, "fleet-state-changed")
	beforeResume = nil
	request("POST", restore, "{}", 200, `"schedulesRestored":false`)
	owner, err := db.Users.Get(ctx, uid)
	check(err)
	if owner.Fences.Migration != nil {
		t.Fatal("retained stale migration marker")
	}
	request("POST", restore, "{}", 409, "source-not-stranded")
	request("GET", inspect, "", 200, `"transfer":"unresolved"`)
	state = "lost"
	unknown := request("POST", retry, "{}", 200, "held-outcome-unknown")
	audit := asString(unknown["operationId"])
	if audit == "" {
		t.Fatal("missing audit id")
	}
	request("GET", inspect, "", 200, audit)
	request("POST", retry, "{}", 409, "fleet-state-changed")
	request("POST", release, `{"expectedAuditId":"stale"}`, 409, "fleet-state-changed")
	releaseBody := fmt.Sprintf(`{"expectedAuditId":%q}`, audit)
	request("POST", release+"?dryRun=true", releaseBody, 200, "dryRun")
	request("POST", release, releaseBody, 200, "releasedAuditId")
	state = "success"
	request("POST", retry, "{}", 200, `"schedulesRestored":true`)
	count := len(calls)
	request("POST", retry, "{}", 200, `"alreadyRestored":true`)
	request("GET", inspect, "", 200, `"transfer":"restored"`)
	if len(calls) != count {
		t.Fatal("already restored schedules sent twice")
	}

	check(db.Gateways.PutAssignment(ctx, a))
	clock = clock.Add(time.Minute)
	check(tick(ctx))
	fixed, err := db.Gateways.GetAssignment(ctx, from, uid)
	check(err)
	if fixed == nil || fixed.State != "serving" {
		t.Fatal("stranded source was not restored", fixed)
	}
	count = len(calls)
	check(tick(ctx))
	if len(calls) != count {
		t.Fatal("already settled operation retried")
	}
	// A draining Shared source can advance the assignment epoch only after
	// proving no copy is mounted on the target and clearing the old move.
	move = "failed-copy"
	a.UpdatedAt = 900
	check(db.Gateways.PutAssignment(ctx, a))
	check(db.Gateways.PatchRoot(ctx, from, rec{"desiredStatus": "draining"}, nil))
	check(db.Users.Patch(ctx, uid, rec{"workspaceCheckpoint": rec{"assignmentEpoch": 1, "gatewayId": from}, "scheduleCheckpoint": rec{"assignmentEpoch": 1, "gatewayId": from}}, nil))
	check(db.Users.SetActivationLease(ctx, uid, rec{"leaseId": "waiting", "status": "requested", "generation": 1, "sourceGatewayId": from, "sourceAssignmentEpoch": 1}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	steps = []any{step("quiesce-source", "done"), step("flush-source", "done"), step("final-sync-state", "failed")}
	handoff := rec{"uid": uid, "slug": slug, "fromGatewayId": from, "toGatewayId": to, "forwardRecovery": rec{"phase": "source-flushed", "schemaVersion": 1, "sourceEpoch": 1}}
	check(db.Journal.CreateOperation(ctx, rec{"id": move, "kind": "migrate-user", "status": "pending", "createdBy": "fixture", "createdAt": 1, "input": input, "inputUid": uid, "steps": []any{}, "attemptHistory": []any{rec{"startedAt": 10, "attempt": 1, "steps": steps}}, "schedulerHandoff": handoff}))
	request("POST", restore, "{}", 409, "rollback-not-proven")
	check(db.FleetRegistry.Create(ctx, rec{"gatewayId": to, "runtime": "cluster", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": rec{}, "lastError": rec{}, "heartbeat": rec{"lastHeartbeatAt": 700, "mountedCustomers": []any{}, "migratingIn": []any{}}}))
	state = "partial-home"
	request("POST", restore, "{}", 409, "fleet-state-changed")
	state = "empty"
	calls = nil
	final := request("POST", restore, "{}", 200, "remounts-from-durable-state")
	if final["endedPendingMove"] != true || final["newMoveEpoch"] != float64(2) || strings.Join(calls, ",") != "export-paths,export-paths,abort-rsync-import,abort-rsync-import,abort-rsync-import,unmount" {
		t.Fatalf("unexpected repair %+v %+v", final, calls)
	}
	owner, err = db.Users.Get(ctx, uid)
	check(err)
	row, err := db.Gateways.GetAssignment(ctx, from, uid)
	check(err)
	op, err := db.Journal.GetOperation(ctx, move)
	check(err)
	if row.State != "serving" || row.Epoch != 2 || row.UpdatedAt != 901 || op.Status != "failed" || rollbackNumber(owner.ActivationLease["sourceAssignmentEpoch"]) != 2 || rollbackNumber(owner.WorkspaceCheckpoint["assignmentEpoch"]) != 2 || rollbackNumber(owner.ScheduleCheckpoint["assignmentEpoch"]) != 2 {
		t.Fatal("custody not advanced")
	}
}
