package adminapi

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func TestPostgresRetryOperatorRebind(t *testing.T) {
	type row = map[string]any
	const uid, slug, source, target, prior, op = "u-ops", "ops", "shared-a", "gw-ops", "returned", "operator-move"
	const mid = "mig-" + op
	ctx, db := t.Context(), postgresAdminFixture(t)
	f := placementFixture{t: t, db: db, now: 50000}
	f.root(source, nil)
	f.runtime(source, f.ready(slug), nil)
	f.check(db.FleetRegistry.Patch(ctx, source, row{"kubernetes": row{"status": "ready", "readyPods": 1, "totalPods": 1, "observedAt": 49000}}, nil))
	f.isolated(target, uid, slug, row{"sizingProfile": "hobby", "allocation": row{"leaseId": "operator-new", "generation": 1, "claimedByUid": uid}})
	proof := row{"operatorMoveId": op, "sourceGatewayId": source, "sourceAssignmentEpoch": 1, "generation": 1, "leaseId": "operator-new", "sizingKey": "hobby", "bootDiskId": "77"}
	f.user(uid, slug, source, row{"openclaw": row{"managedBy": "operator", "status": "complete"}, "home": row{"homeDisk": row{"id": "33", "source": "disk"}, "homeMigration": row{"phase": "complete", "preparedFor": proof}}})
	f.operation(prior, row{"kind": "migrate-user", "inputUid": uid, "status": "succeeded", "createdAt": 1, "cutoverCommittedAt": 7, "completedAt": 8, "input": row{"uid": uid, "fromGatewayId": "old", "toGatewayId": source}, "schedulerHandoff": row{"uid": uid, "slug": slug, "migrationId": "old-mig", "fromGatewayId": "old", "toGatewayId": source}})
	receipt := row{"uid": uid, "slug": slug, "migrationId": "old-mig", "sourceGatewayId": "old", "sharedGatewayId": source, "returnOperationId": prior, "instanceId": "123", "instanceName": "name", "zone": "zone", "homeDiskId": "33", "homeDiskSource": "disk", "cutoverCommittedAt": 7, "completedAt": 8}
	f.check(db.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", receipt, "absent"))
	digest := "sha256:" + strings.Repeat("1", 64)
	tag := "aaaaaaa-oc2026.12.13@" + digest
	image := func(name string) row { return row{"imageRepository": "registry/" + name, "imageTag": tag} }
	container := func(name string) row {
		return row{"name": name, "running": true, "imageReference": "registry/" + name + ":" + tag, "digests": []any{"registry/" + name + "@" + digest}}
	}
	sha := strings.Repeat("b", 40)
	payload := row{"openclawSourceSha": sha, "profileImages": row{"isolated": image("gateway")}, "gatewayEdgeImage": image("gateway-edge")}
	f.check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: target, Release: 1, CreatedBy: "fixture", CreatedAt: 1, PayloadHash: helm.CanonicalFingerprint(payload), Payload: payload}))
	heartbeat := f.ready()
	heartbeat["configuredBuilder"] = row{"state": "claimed", "generation": 1}
	heartbeat["configStatus"] = row{"runtimeReady": true}
	heartbeat["openclawProcess"] = row{"state": "serving", "migrationId": nil}
	heartbeat["migratingIn"] = []any{}
	boot := row{"ready": true, "instanceId": "123", "observedAt": 49000, "bundleVersion": "v", "freeBytes": 4 << 30, "retainedPoints": 1, "currentPointId": "boot-" + strings.Repeat("a", 32)}
	f.check(db.FleetRegistry.Create(ctx, row{"gatewayId": target, "runtime": "gce-vm", "release": 1, "lifecycle": "serving", "createdAt": 1, "helm": row{}, "lastError": row{}, "heartbeat": heartbeat,
		"vm":         row{"instanceId": "123", "instanceName": "name", "zone": "zone", "status": "RUNNING", "startedAt": 500},
		"vmInstance": row{"ownerUid": uid, "builderSlug": slug, "replicas": 1}, "vmBootRecovery": boot, "openclawHealthyBuild": sha,
		"vmImages": row{"instanceId": "123", "observedAt": 49000, "containers": []any{container("gateway"), container("gateway-edge")}}}))
	user := func() *platformstate.PlatformUserRecord { u, e := db.Users.Get(ctx, uid); f.check(e); return u }
	plan, err := migration.ReadSchedulerRetirement(ctx, db, *user(), target, f.now)
	f.check(err)
	raw, err := json.Marshal(plan)
	f.check(err)
	var steps []any
	for i, name := range []string{"keys-sync-state", "pre-sync-state", "rollback:unmount-target"} {
		at := int64(1000 + i*100)
		step := row{"name": name, "status": "done", "startedAt": at, "completedAt": at + 100}
		steps = append(steps, step)
		if i == 2 {
			break
		}
		mode := []string{"keys", "pre"}[i]
		end := at + 50
		task := platformstate.MigrationTransferTask{ID: platformstate.MigrationTransferTaskID(mid, mode), Kind: "gateway-rsync-transfer", MigrationID: mid, Slug: slug, Mode: mode, SourceGatewayID: source, TargetGatewayID: target, Status: "succeeded", Attempt: 1, AttemptID: "attempt-" + mode, CreatedAt: at, UpdatedAt: end, StartedAt: at + 1, CompletedAt: &end}
		if i == 1 {
			msg := "staged import refused"
			task.Error = &msg
			task.Status = "failed"
			step["status"] = "failed"
		}
		f.check(db.MigrationTasks.Claim(ctx, task, "", true))
	}
	f.operation(op, row{"kind": "migrate-user", "status": "failed", "createdAt": 1, "startedAt": 1000, "completedAt": 1300, "rolledBack": true, "inputUid": uid, "gatewayId": target, "steps": steps,
		"input":                    row{"uid": uid, "userSlug": slug, "source": "operator-isolated-gateway", "fromGatewayId": source, "toGatewayId": target},
		"output":                   row{"sharedMoveVersion": "1", "targetPodUid": compute.GatewayVMPodName(target, "123"), "priorSchedulerDigest": fmt.Sprintf("%x", sha256.Sum256(raw))},
		"schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": 1300, "schedulerHandoff": row{"migrationId": mid + ":scheduler:1:claim:1000", "uid": uid, "slug": slug, "fromGatewayId": source, "toGatewayId": target, "scheduleTransfer": true}})
	clock := func() time.Time { return time.UnixMilli(f.now) }
	handler := handleMigrateUser(&ServerDeps{Store: db, Now: clock, Auditor: &MutationAuditor{Store: db, Now: clock}})
	request := func(key string, dry bool, want int) string {
		t.Helper()
		req := httptest.NewRequest("POST", fmt.Sprintf("/users/%s/migrate?dryRun=%t", uid, dry), strings.NewReader(`{"to":"gw-ops"}`))
		req.SetPathValue("uid", uid)
		req.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		handler(w, req.WithContext(WithActor(ctx, ActorInfo{UID: "operator"})))
		if w.Code != want {
			t.Fatalf("status %d, want %d: %s", w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	operation := func(id string) *platformstate.OperationRecord {
		v, e := db.Journal.GetOperation(ctx, id)
		f.check(e)
		return v
	}
	// A retry consumes the only eligible rollback. Reject mismatched releases
	// before superseding it, even if both runtimes individually look healthy.
	shared := func(build string, builder, edge row) {
		t.Helper()
		p := row{"openclawSourceSha": build, "profileImages": row{"isolated": builder}, "gatewayEdgeImage": edge}
		f.check(db.Gateways.ReplaceRelease(ctx, platformstate.GatewayRelease{GatewayID: source, Release: 1, CreatedBy: "fixture", CreatedAt: 1, PayloadHash: helm.CanonicalFingerprint(p), Payload: p}))
		f.check(db.FleetRegistry.Patch(ctx, source, row{"openclawHealthyBuild": build}, nil))
	}
	request("missing-source-release", true, 409)
	shared(strings.Repeat("a", 40), image("gateway"), image("gateway-edge"))
	request("wrong-openclaw", false, 409)
	shared(sha, image("other-builder"), image("gateway-edge"))
	request("wrong-builder", true, 409)
	shared(sha, image("gateway"), image("other-edge"))
	request("wrong-edge", true, 409)
	shared(sha, image("gateway"), image("gateway-edge"))
	f.check(db.FleetRegistry.Patch(ctx, source, row{"openclawHealthyBuild": strings.Repeat("c", 40)}, nil))
	request("stale-source", true, 409)
	f.check(db.FleetRegistry.Patch(ctx, source, row{"openclawHealthyBuild": sha}, nil))
	request("operator-preview", true, 200)
	// The product controller releases inactive operator holds on Shared.
	f.check(db.Users.Patch(ctx, uid, row{"openclaw": row{"managedBy": "cowboy"}}, nil))
	f.check(db.Journal.PatchOperation(ctx, op, row{"steps": steps[:2]}, nil))
	request("incomplete-rollback", false, 409)
	request("retry", true, 409)
	f.check(db.Journal.PatchOperation(ctx, op, row{"steps": steps}, nil))
	f.check(db.Journal.PatchOperation(ctx, prior, row{"status": "failed"}, nil))
	request("retry", true, 409)
	f.check(db.Journal.PatchOperation(ctx, prior, row{"status": "succeeded"}, nil))
	boot["instanceId"] = "other"
	f.check(db.FleetRegistry.Patch(ctx, target, row{"vmBootRecovery": boot}, nil))
	request("retry", true, 409)
	boot["instanceId"] = "123"
	f.check(db.FleetRegistry.Patch(ctx, target, row{"vmBootRecovery": boot}, nil))
	request("retry", true, 200)
	if operation(op).SupersededBy != nil || user().OpenClaw.ManagedBy != "cowboy" {
		t.Fatal("preview changed original move")
	}
	from, epoch := source, 1
	f.check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-coach", StoreID: "10000000-0000-4000-8000-000000000001", Schema: "agent_ops", GatewayID: &from, AssignmentEpoch: &epoch, RecordedAt: 2}))
	request("retry", false, 202)
	request("retry", false, 409)
	request("different", false, 409)
	id := asString(operation(op).SupersededBy["operationId"])
	current := user()
	if current.OpenClaw.ManagedBy != "operator" || current.Gateway.GatewayID != source || id == "" || id == op || rebuildMap(current.Home.HomeMigration["preparedFor"])["operatorMoveId"] != id || current.Fences.PendingNativeSchedulerRetirement["returnOperationId"] != prior {
		t.Fatal("retry lost ownership or scheduler evidence")
	}
	moves, e := db.Journal.ListOperationsForUID(ctx, uid, "migrate-user", []string{"pending", "running"})
	f.check(e)
	if len(moves) != 1 || moves[0].ID != id || moves[0].Input["previousManager"] != "cowboy" || moves[0].Input["retryOf"] != op || moves[0].Input["source"] != "operator-isolated-gateway" {
		t.Fatal("expected exactly one operator retry")
	}

	state, err := migration.ReadMove(ctx, db, moves[0])
	f.check(err)
	if state.Request.OperationID != id || state.Request.Epoch != epoch || state.Request.BuilderLease != "operator-new" || len(state.Request.Anchors) != 1 {
		t.Fatal("worker did not recover the prepared move")
	}

	// Once the active operation check no longer short-circuits the request,
	// the same intent must still identify the completed mutation.
	f.check(db.Journal.PatchOperation(ctx, id, row{"status": "failed", "completedAt": f.now + 1}, nil))
	if body := request("retry", false, 409); !strings.Contains(body, "is already completed") {
		t.Fatalf("replay changed the audit fingerprint: %s", body)
	}
	request("different", false, 409)
}
