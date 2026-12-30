package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func TestPostgresOperationAndSharedCutover(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_fleet_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	t.Run("retired Builder logins", func(t *testing.T) { testRetiredBuilderLogins(t, db) })
	t.Run("expired rebuild login", func(t *testing.T) { testExpiredRebuildLogin(t, db) })
	t.Run("telemetry", func(t *testing.T) { testFleetTelemetry(t, db) })
	t.Run("stall", func(t *testing.T) { testStallObserver(t, db) })
	t.Run("vm-git-holders", func(t *testing.T) { testLiveVMGitHolders(t, db) })
	t.Run("account-erasure", func(t *testing.T) { testAccountErasure(t, db) })
	t.Run("retired-vm", func(t *testing.T) { testEraseRetiredVM(t, db) })
	t.Run("retirement", func(t *testing.T) { testRetirement(t, db) })
	t.Run("expired-rebuild-candidate", func(t *testing.T) { testExpiredRebuildCandidate(t, db) })
	t.Run("vm", func(t *testing.T) { verifyPostgresVMRelease(t, db, false) })
	t.Run("cold-vm", func(t *testing.T) {
		cold := schema + "_cold"
		_, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: cold, DeploymentTargetID: "fleet-fixture"})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, err := pool.Exec(ctx, "DROP SCHEMA "+cold+" CASCADE")
			if err != nil {
				t.Fatal(err)
			}
		}()
		verifyPostgresVMRelease(t, platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: cold}), true)
	})
	now := time.Now()
	d := deploymentReconciler{store: db, now: func() time.Time { return now }}
	from, to := "shared-a", "shared-b"
	artifact := guestArtifact()
	for id, status := range map[string]string{from: "draining", to: "running"} {
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": status, "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		replicas := 1
		opts := helm.UpsertInstanceOpts{GatewayID: id, ImageTag: "build", ImageRepository: "reg/octogee-gateway", Replicas: &replicas}
		check(d.recordDeployment(ctx, *root, opts, false))
		check(d.recordDeployment(ctx, *root, opts, true))
	}
	t.Run("pod-loss", func(t *testing.T) {
		var emitted []string
		observer := deploymentReconciler{store: db, now: d.now, emit: func(body string) { emitted = append(emitted, body) }}
		get := func() *platformstate.FleetRegistryRecord {
			rt, err := db.FleetRegistry.Get(ctx, from)
			if err != nil || rt == nil {
				t.Fatal(err)
			}
			return rt
		}
		rs, uid, instance := "live", "lost", "111"
		diag := kube.GatewayPodDiagnostics{Pods: []kube.GatewayPodDiagnostic{{Name: "spot", UID: &uid, ReplicaSetUID: &rs, InstanceID: &instance}}, TotalPods: 1, ReplicaSets: []kube.GatewayReplicaSetSummary{{UID: rs, DesiredReplicas: 1, ObservedReplicas: 1}}}
		check(observer.recordPodPlacements(ctx, get(), "ready", 1, diag))
		diag.Pods = nil
		diag.TotalPods = 0
		check(observer.recordPodPlacements(ctx, get(), "missing", 0, diag))
		stale := get()
		if len(emitted) != 0 || stale.PodReplacements != nil {
			t.Fatal("premature replacement")
		}
		diag.ReplicaSets[0].ObservedReplicas = 0
		check(observer.recordPodPlacements(ctx, stale, "missing", 0, diag))
		if err := observer.recordPodPlacements(ctx, stale, "missing", 0, diag); err == nil {
			t.Fatal("stale observation overwrote newer placement")
		}
		rt := get()
		check(observer.recordPodPlacements(ctx, rt, "missing", 0, diag))
		if rt.PodReplacements["lastVacatedInstanceId"] != instance || number(rt.PodReplacements["total"]) != 1 || len(emitted) != 1 || !strings.Contains(emitted[0], `"vacatedPodUid":"lost"`) || rt.Revision != get().Revision {
			t.Fatalf("loss evidence %+v %v", rt.PodReplacements, emitted)
		}
	})
	t.Run("pending-helm", func(t *testing.T) { testPendingRecovery(t, db, to) })
	t.Run("store-publication", func(t *testing.T) { verifyGatewayStorePublication(t, db, to) })
	opID, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "add-gateway", "status": "pending", "createdBy": "fixture", "createdAt": 100, "gatewayId": to, "input": map[string]any{"gatewayId": to, "imageTag": "build"}, "steps": []any{}})
	check(err)
	check(d.operationTick(ctx))
	op, err := db.Journal.GetOperation(ctx, opID)
	check(err)
	if op == nil || op.Status != "running" {
		t.Fatalf("missing heartbeat accepted: %+v", op)
	}
	// Leadership changed while waiting for a heartbeat. The journal worker
	// resumes the original claim, including its resource locks.
	oldClaim := *op.StartedAt
	leaderAt := oldClaim + 1
	_, err = loops.ResumeOrphanedOperations(ctx, loops.ResumeOrphanedDeps{Store: db, ControllerStartedAt: leaderAt})
	check(err)
	_, err = loops.RunStuckOpReaperTick(ctx, loops.ReaperDeps{Store: db, Now: func() time.Time { return time.UnixMilli(leaderAt).Add(14 * time.Minute) }})
	check(err)
	op, err = db.Journal.GetOperation(ctx, opID)
	check(err)
	if op.Status != "running" || op.StartedAt == nil || *op.StartedAt != oldClaim {
		t.Fatal("lost add-gateway claim on takeover")
	}
	check(db.FleetRegistry.RecordHeartbeat(ctx, to, map[string]any{"version": "build", "status": "ready"}))
	now = time.Now().Add(time.Second)
	check(d.operationTick(ctx))
	op, err = db.Journal.GetOperation(ctx, opID)
	check(err)
	if op.Status != "succeeded" || op.CompletedAt == nil || len(op.Steps) != 1 {
		t.Fatalf("missing terminal result: %+v", op)
	}
	t.Run("process-restart", func(t *testing.T) { testProcessRestart(t, db, to) })
	// Kind installs just a sizing profile before the first operator move.
	check(db.Config.PatchOrchestrator(ctx, map[string]any{"sizingProfiles": map[string]any{"small": map[string]any{"isolation": "isolated", "sizingTier": "s", "computer": map[string]any{"runtime": "cluster", "homeSizeGiB": 2}}}}, ""))
	t.Run("pod-home", func(t *testing.T) { testPodHome(t, db) })
	t.Run("assignment", func(t *testing.T) {
		user := "new-user"
		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: user, CreatedAt: int64(1)}))
		check(db.Users.Admit(ctx, user, platformstate.AdmitUserInput{Slug: "new-user", Persona: map[string]any{"name": "New User"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
		handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: d.now}).Handler()
		api := func(path, body string, want int) {
			t.Helper()
			req := httptest.NewRequest("POST", "/api/admin/users/"+user+"/"+path, strings.NewReader(body))
			req.Header.Set("X-Internal-Service-Key", "fixture")
			req.Header.Set("Content-Type", "application/json")
			if path == "assign" && body == `{"gatewayId":"shared-b"}` {
				req.Header.Set("Idempotency-Key", "placement-fixture")
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != want {
				t.Fatalf("%s got %d want %d: %s", path, rec.Code, want, rec.Body.String())
			}
		}
		body := `{"gatewayId":"shared-b","slug":"new-user","expectedTargetUsersAtMost":0}`
		api("first-placement", body, 409)
		rt, err := db.FleetRegistry.Get(ctx, to)
		check(err)
		check(d.recordClusterObservation(ctx, rt, []kube.K8sObject{{Status: map[string]any{"phase": "Running", "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}}))
		api("first-placement", body, 202)
		api("first-placement", body, 200)
		a, err := db.Gateways.GetAssignment(ctx, to, user)
		check(err)
		if a == nil || a.Source != "onboarding" || a.Epoch != 0 {
			t.Fatal("wrong initial placement")
		}
		api("assign", `{"gatewayId":"shared-b"}`, 200)
		api("assign", `{"gatewayId":"shared-b"}`, 409)
		api("assign", `{"gatewayId":"shared-a"}`, 409)
		audit, err := db.Journal.GetAuditByIdempotencyKey(ctx, "placement-fixture:assign user to gateway")
		check(err)
		if audit["status"] != "completed" || audit["lifecycle_stage"] != "action-completed" || audit["completed_at"] == nil || audit["expire_at"] == nil {
			t.Fatal("assignment audit incomplete")
		}
		api("activation-lease/return/retry", `{"operationId":"unrelated"}`, 409)
		same, err := db.Gateways.GetAssignment(ctx, to, user)
		check(err)
		if same == nil || same.Revision != a.Revision {
			t.Fatal("repair overwrote current assignment")
		}
		api("isolated-gateway", `{"sizingProfile":"unknown"}`, 400)
		api("isolated-gateway?dryRun=true", `{"sizingProfile":"small"}`, 200)
		api("isolated-gateway", `{"sizingProfile":"small"}`, 202)
		api("isolated-gateway", `{"sizingProfile":"small"}`, 409)
		ops, err := db.Journal.ListOperationsForUID(ctx, user, "migrate-user", []string{"pending"})
		check(err)
		if len(ops) != 1 || ops[0].Input["fromGatewayId"] != to || ops[0].Input["source"] != "operator-isolated-gateway" || ops[0].GatewayID == nil {
			t.Fatal("missing isolated migration")
		}
		target, err := db.Gateways.GetRoot(ctx, *ops[0].GatewayID)
		check(err)
		if target == nil || target.Allocation == nil || target.Allocation.ClaimedByUID != user || !strings.HasPrefix(target.Allocation.LeaseID, "operator-") {
			t.Fatal("missing isolated allocation")
		}
		d.env = map[string]string{"GATEWAY_VM_SPEC_JSON": "{}"}
		record, err := d.stampRuntime(ctx, *target, false)
		check(err)
		if record == nil || value(record.Runtime) != "cluster" || record.VMSpec != nil {
			t.Fatal("named cluster profile was treated as a VM")
		}
		stamped, err := d.stampRuntime(ctx, *target, false)
		check(err)
		if stamped.Revision != record.Revision {
			t.Fatal("repeated runtime stamp")
		}
		// This test stops before the Builder goes live. Release its pending
		// move so later Shared tests encounter only their own queued peers.
		check(db.Journal.DeleteOperation(ctx, ops[0].ID))
		d.env = nil
	})
	uid, slug, epoch := "u-test", "fixture", 0
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: int64(1)}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: epoch, CreatedAt: 100, UpdatedAt: 100}); err != nil {
			return err
		}
		return tx.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 100}}, nil)
	}))
	store := platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-fixture-coach", GatewayID: &from, AssignmentEpoch: &epoch, StoreID: "12345678-1234-1234-1234-123456789012", Schema: "agent_fixture", RecordedAt: 100}
	check(db.AgentStores.Put(ctx, uid, store))
	sourceRoot, err := db.Gateways.GetRoot(ctx, from)
	check(err)
	sourceRows, err := db.Gateways.ListAssignments(ctx, from, 0)
	check(err)
	session := sharedSession{db: db, root: *sourceRoot, rows: sourceRows, target: "replacement", now: d.now}
	check(session.change(ctx, "reserve", ""))
	if err := session.change(ctx, "activate", ""); err == nil {
		t.Fatal("activated before forward proof")
	}
	check(session.change(ctx, "forward", slug))
	wrong := session
	wrong.target = "stale"
	if err := wrong.change(ctx, "activate", ""); err == nil {
		t.Fatal("other target activated")
	}
	check(session.change(ctx, "activate", ""))
	if session.rows[0].State != "serving" || session.rows[0].SharedSurgeForwardRecovery != nil {
		t.Fatal("scheduler handoff failed to return ownership")
	}
	anchors := []migration.SourceAnchor{{UID: uid, Slug: slug, Epoch: epoch, AgentID: store.AgentID, StoreID: store.StoreID, Schema: store.Schema}}
	moveID, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "running", "createdAt": 100, "startedAt": 101, "createdBy": "fixture", "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}, "steps": []any{}})
	check(err)
	check(db.Journal.PatchOperation(ctx, moveID, map[string]any{"schedulerHandoff": map[string]any{"migrationId": "mig-" + moveID, "scheduleTransfer": true}, "output": map[string]any{"sharedMoveVersion": "1"}}, nil))
	check(db.Users.SetFence(ctx, uid, "migration", map[string]any{"operationId": moveID, "state": "moving"}, "absent"))
	check(db.Gateways.PatchAssignment(ctx, from, uid, map[string]any{"updatedByOperationId": moveID, "state": "quiescing"}, &platformstate.GatewayAssignmentFence{Epoch: &epoch}))
	move := migration.HandoffRequest{UID: uid, Slug: slug, OperationID: moveID, MigrationID: "mig-" + moveID, From: from, To: to, Epoch: epoch, ClaimStartedAt: 101, FromRelease: 1, ToRelease: 1, Anchors: anchors}
	snapshot := platformstate.ScheduleTransfer{UID: uid, MigrationID: move.MigrationID, Slug: slug, SourceGatewayID: from, TargetGatewayID: to, SnapshotAt: 102, Records: []any{map[string]any{"sourceJobId": "job", "agentId": store.AgentID, "job": map[string]any{"name": "test"}}}, Skipped: []any{}}
	check(db.ScheduleTransfers.Create(ctx, snapshot))
	_, key, err := ed25519.GenerateKey(rand.Reader)
	check(err)
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	check(err)
	calls, prepared := 0, 0
	worker := migration.TransferWorker{DB: db, Pod: platformstate.MigrationTransferLeasePod{Name: "controller", UID: "controller-uid"}, Now: d.now, Check: func(context.Context, migration.HandoffRequest) error { return nil }, PrepareStores: func(ctx context.Context, in migration.HandoffRequest, checkClaim func(context.Context) error) ([]migration.SourceAnchor, error) {
		check(checkClaim(ctx))
		d.env = map[string]string{"OPENCLAW_AGENT_STORE_ADMIN_DSN": dsn, "OPENCLAW_AGENT_STORE_CLIENT_DSN": dsn}
		bound, _, err := d.resolveHandoff(ctx, in, storeTransfer)
		check(err)
		if bound.Source.Gateway != from || bound.Target.Gateway != to || len(bound.Anchors) != 1 {
			t.Fatal("store binding mismatch")
		}
		stale := in
		stale.Epoch++
		if _, _, err := d.resolveHandoff(ctx, stale, storeTransfer); err == nil {
			t.Fatal("stale handoff allowed")
		}
		prepared++
		return anchors, nil
	},
		Client: &surge.SurgeRuntimeClient{PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw})), Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			r := httptest.NewRecorder()
			check(json.NewEncoder(r).Encode(map[string]any{"migrationId": move.MigrationID, "slug": slug, "imported": true, "port": 4321, "certificatePem": "fixture", "ready": true}))
			return r.Result(), nil
		})}}
	source, target := surge.SurgePod{UID: "src", PodIP: "10.1.0.1"}, surge.SurgePod{UID: "dst", PodIP: "10.1.0.2"}
	if err := worker.Run(ctx, move, source, target, "final"); err == nil || calls != 0 {
		t.Fatal("final transfer without keys")
	}
	for _, mode := range []string{"keys", "pre", "final"} {
		check(worker.Run(ctx, move, source, target, mode))
		task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(move.MigrationID, mode))
		check(err)
		if task == nil || task.Attempt != 1 || task.Status != "succeeded" || task.LeaseOwner != nil || task.CompletedAt == nil {
			t.Fatalf("incomplete task: %+v", task)
		}
		if err := worker.Run(ctx, move, source, target, mode); err == nil {
			t.Fatal("duplicate transfer allowed")
		}
		if mode == "keys" {
			before := calls
			if err := worker.Run(ctx, move, source, target, "final"); err == nil || calls != before {
				t.Fatal("final transfer skipped the pre-copy")
			}
			prior := *task
			prior.Kind = "unrelated-task"
			check(db.MigrationTasks.Claim(ctx, prior, task.Revision, false))
			if err := worker.Run(ctx, move, source, target, "pre"); err == nil || calls != before {
				t.Fatal("unrelated keys receipt authorized pre-copy")
			}
			live, err := db.MigrationTasks.Get(ctx, task.ID)
			check(err)
			check(db.MigrationTasks.Claim(ctx, *task, live.Revision, false))
		}
	}
	if calls != 10 || prepared != 1 {
		t.Fatalf("calls=%d prepared=%d", calls, prepared)
	}
	t.Run("transfer leadership loss", func(t *testing.T) {
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		handoverID, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "running", "createdAt": 100, "startedAt": 101, "createdBy": "fixture", "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}, "steps": []any{}})
		check(err)
		handover := move
		handover.OperationID, handover.MigrationID = handoverID, "mig-"+handoverID
		leader, stepDown := context.WithCancel(ctx)
		former := worker
		former.Client = &surge.SurgeRuntimeClient{PrivateKey: worker.Client.PrivateKey, Transport: registryTransport(func(*http.Request) (*http.Response, error) {
			stepDown()
			return nil, leader.Err()
		})}
		if err := former.Run(leader, handover, source, target, "keys"); err == nil {
			t.Fatal("transfer survived step-down")
		}
		next := worker
		next.Pod = platformstate.MigrationTransferLeasePod{Name: "controller-2", UID: "controller-2-uid"}
		next.Client = &surge.SurgeRuntimeClient{PrivateKey: worker.Client.PrivateKey, Transport: registryTransport(func(*http.Request) (*http.Response, error) {
			r := httptest.NewRecorder()
			check(json.NewEncoder(r).Encode(map[string]any{"migrationId": handover.MigrationID, "slug": slug, "imported": true, "port": 4321, "certificatePem": "fixture"}))
			return r.Result(), nil
		})}
		next.Recover = func(_ context.Context, prior platformstate.MigrationTransferTask, _ surge.SurgePod) error {
			if prior.Status == "running" {
				return errors.New("previous controller still owns transfer")
			}
			return nil
		}
		check(next.Run(ctx, handover, source, target, "keys"))
		task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(handover.MigrationID, "keys"))
		check(err)
		if task.Attempt != 2 || task.Status != "succeeded" || task.LeaseOwner != nil {
			t.Fatalf("transfer not reclaimed: %+v", task)
		}
		op, err := db.Journal.GetOperation(ctx, handoverID)
		check(err)
		check(db.Journal.PatchOperation(ctx, handoverID, map[string]any{"status": "succeeded", "completedAt": 105}, &platformstate.OperationFence{Revision: op.Revision}))
	})
	pending, err := db.ScheduleTransfers.ListUnrestored(ctx)
	check(err)
	if len(pending) != 1 || len(pending[0].Records) != 1 {
		t.Fatalf("snapshot was not durable: %+v", pending)
	}
	checkpoint, err := db.Journal.GetOperation(ctx, move.OperationID)
	check(err)
	stale := move
	stale.Epoch++
	if err := migration.CommitSharedCutover(ctx, db, stale, 103, checkpoint.Revision); err == nil {
		t.Fatal("stale cutover committed")
	}
	check(migration.CommitSharedCutover(ctx, db, move, 104, checkpoint.Revision))
	user, err := db.Users.Get(ctx, uid)
	check(err)
	assignments, err := db.Gateways.ListAssignmentsForUID(ctx, uid)
	check(err)
	stores, err := db.AgentStores.List(ctx, uid)
	check(err)
	moveOp, err := db.Journal.GetOperation(ctx, moveID)
	check(err)
	if moveOp.CutoverCommittedAt == nil || *moveOp.CutoverCommittedAt != 104 || user.Fences.Migration != nil || user.Gateway.GatewayID != to || len(assignments) != 1 || assignments[0].GatewayID != to || assignments[0].State != "serving" || assignments[0].Epoch != epoch+1 || len(stores) != 1 || *stores[0].GatewayID != to || *stores[0].AssignmentEpoch != epoch+1 || stores[0].StoreID != store.StoreID || stores[0].Schema != store.Schema {
		t.Fatal("atomic cutover lost custody")
	}
	check(db.ScheduleTransfers.Patch(ctx, uid, move.MigrationID, map[string]any{"restoredTo": to, "restoredAt": 105, "restoreFailures": []any{}}, pending[0].Revision))
	pending, err = db.ScheduleTransfers.ListUnrestored(ctx)
	check(err)
	if len(pending) > 0 {
		t.Fatal("schedule marked for repeated restoration")
	}
	check(db.Journal.PatchOperation(ctx, moveID, map[string]any{"status": "succeeded", "completedAt": 105}, &platformstate.OperationFence{Revision: moveOp.Revision}))
	t.Run("lease transitions", func(t *testing.T) { verifyPostgresLeases(t, &d, uid) })
	t.Run("shared-moves", func(t *testing.T) { testSharedMoves(t, db, false) })
	t.Run("legacy-builder", func(t *testing.T) { testSharedMoves(t, db, true) })
	t.Run("deletion-during-move", func(t *testing.T) { testDeletionDuringMove(t, db) })
	t.Run("deletion-with-queued-move", func(t *testing.T) { testDeletionWithQueuedMove(t, db) })
	check(db.Config.PatchOrchestrator(ctx, map[string]any{"sharedGatewayAutoscaling": map[string]any{"enabled": true, "buildersPerGateway": 8}}, ""))
	t.Run("shared-scaler", func(t *testing.T) { testSharedScaler(t, db) })
	t.Run("shared-admin", func(t *testing.T) { testSharedAdmin(t, db) })
	t.Run("disruption", func(t *testing.T) { testDisruption(t, db) })
	t.Run("shared-roll", func(t *testing.T) { testSharedRoll(t, db) })
	t.Run("restore-recovery", func(t *testing.T) { testRestoreRecovery(t, db) })
	t.Run("source-recovery", func(t *testing.T) { testSourceRecovery(t, db) })
	t.Run("automatic-shared", func(t *testing.T) { testAutomaticShared(t, db, false) })
}

func verifyPostgresLeases(t *testing.T, d *deploymentReconciler, uid string) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db := d.store
	meta := adminapi.NewResolvedUserAccountStore()
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: d.now, AccountMeta: meta}).Handler()
	api := func(path, body string, want int) map[string]any {
		t.Helper()
		method := "POST"
		if body == "" {
			method = "GET"
		}
		req := httptest.NewRequest(method, "/api/admin/"+path, strings.NewReader(body))
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s got %d want %d: %s", path, rec.Code, want, rec.Body.String())
		}
		var out map[string]any
		check(json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}
	advance := "users/" + uid + "/activation-lease/advance"
	active := `{"leaseId":"lease","generation":2,"fromStatus":"provisioning","toStatus":"active"}`
	t.Run("retry return and resize", func(t *testing.T) {
		id, owner, slug := "gw-resize", "u-resize", "resize"
		op := "builder-return-gw-resize-g3"
		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: owner, CreatedAt: int64(1)}))
		check(db.Users.Admit(ctx, owner, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Resize"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "sizingTier": "s", "ownerUid": owner, "builderSlug": slug, "allocation": map[string]any{"kind": "disposable-builder", "leaseId": "lease", "generation": 3, "claimedByUid": owner}}))
		check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: owner, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}))
		check(db.Users.Patch(ctx, owner, map[string]any{"gateway": map[string]any{"gatewayId": id, "gatewayAssignedAt": 1}}, nil))
		check(db.Users.SetActivationLease(ctx, owner, map[string]any{"leaseId": "lease", "generation": 3, "targetGatewayId": id, "status": "active"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
		key := "small"
		meta.Set(owner, adminapi.ResolvedAccountMetadata{SizingKey: &key})
		prefix := "users/" + owner + "/activation-lease/"
		body := `{"leaseId":"lease","generation":3,"targetGatewayId":"gw-resize","sizingKey":"small"}`
		api(prefix+"sizing-transition", strings.Replace(body, "small", "large", 1), 409)
		api(prefix+"sizing-transition", body, 200)
		user, err := db.Users.Get(ctx, owner)
		check(err)
		lease := user.ActivationLease
		pending, _ := lease["pendingDemand"].(map[string]any)
		if pending["eventKey"] != "tier:lease:3:small" || lease["status"] != "active" || lease["returnReason"] != "tier-change" {
			t.Fatal("lost pending demand")
		}
		lease["status"], lease["returnOperationId"] = "returning", op
		check(db.Users.SetActivationLease(ctx, owner, lease, platformstate.ActivationLeaseFence{Statuses: []string{"active"}}))
		check(db.Journal.CreateOperation(ctx, map[string]any{"id": op, "kind": "migrate-user", "status": "failed", "rolledBack": true, "inputUid": owner, "origin": "automatic", "createdBy": "glm-controller-placement-policy", "createdAt": 100, "gatewayId": "shared-b", "steps": []any{}, "input": map[string]any{"uid": owner, "fromGatewayId": id, "toGatewayId": "shared-b", "source": "builder-activation-lease"}}))
		api(prefix+"return/retry", `{"operationId":"builder-return-gw-resize-g3"}`, 202)
		retry, err := db.Journal.GetOperation(ctx, op)
		check(err)
		if retry.Status != "failed" || retry.RetryRequestedAt == nil || retry.RetryRequestedBy == nil {
			t.Fatal("retry did not preserve terminal operation and journal request")
		}
	})
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "lease", "generation": 2, "status": "provisioning", "targetGatewayId": "gw-test", "requestedAt": 1, "pendingDemand": map[string]any{"cause": "chat", "eventKey": "wake", "observedAt": 5}}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	api(advance, strings.Replace(active, ":2", ":1", 1), 409)
	api(advance+"?dryRun=true", active, 200)
	api(advance, active, 200)
	api(advance, active, 200)
	api(advance, `{"leaseId":"lease","generation":2,"fromStatus":"active","toStatus":"returning"}`, 200)
	complete := "users/" + uid + "/activation-lease/complete"
	body := `{"leaseId":"lease","generation":2,"targetGatewayId":"gw-test"}`
	api(complete, body, 409)
	calls := 0
	handler = adminapi.NewServer(adminapi.ServerDeps{Store: db, InternalServiceKey: "fixture", Now: d.now, ReadSizingKey: func(ctx context.Context, id string) (string, error) {
		calls++
		if id != uid {
			t.Fatal("unexpected sizing lookup")
		}
		if calls == 1 {
			u, err := db.Users.Get(ctx, uid)
			check(err)
			check(db.Users.SetActivationLease(ctx, uid, u.ActivationLease, platformstate.ActivationLeaseFence{Statuses: []string{"returning"}}))
			return "", nil
		}
		return "small", nil
	}}).Handler()
	api(complete, body, 200)
	if calls < 2 {
		t.Fatal("used sizing from an obsolete user revision")
	}
	api(complete, body, 409)
	u, err := db.Users.Get(ctx, uid)
	check(err)
	if u.ActivationLease["status"] != "requested" || number(u.ActivationLease["generation"]) != 3 || number(u.ActivationLease["sourceAssignmentEpoch"]) != 1 || u.ActivationLease["eventKey"] != "wake" {
		t.Fatal("pending wake did not cross return")
	}
	allocate := "users/" + uid + "/isolated-gateway/allocate"
	request := fmt.Sprintf(`{"leaseId":%q,"generation":3,"sourceGatewayId":"shared-b","sourceAssignmentEpoch":1,"sizingKey":"small","sizingTier":"s"}`, u.ActivationLease["leaseId"])
	api(allocate, strings.Replace(request, `Epoch":1`, `Epoch":0`, 1), 409)
	if api(allocate, strings.TrimSuffix(request, "}")+`,"refreshOnly":true}`, 200)["outcome"] != "already-current" {
		t.Fatal("unexpected allocation refresh")
	}
	api(allocate+"?dryRun=true", request, 200)
	first := api(allocate, request, 200)
	again := api(allocate, request, 200)
	if first["outcome"] != "allocated" || first["gatewayId"] == nil || first["gatewayId"] != again["gatewayId"] {
		t.Fatal("allocation replay did not converge")
	}
	target, err := db.Gateways.GetRoot(ctx, first["gatewayId"].(string))
	check(err)
	user, err := db.Users.Get(ctx, uid)
	check(err)
	if target == nil || target.Allocation == nil || target.Allocation.Generation != 3 || user.ActivationLease["status"] != "provisioning" || user.ActivationLease["targetGatewayId"] != target.GatewayID || user.Gateway.GatewayID != "shared-b" {
		t.Fatal("lease allocation lost source or target")
	}
	history := api("users/"+uid+"/placements?limit=1", "", 200)
	if history["hasMore"] != true || len(history["items"].([]any)) != 1 {
		t.Fatal("missing placement pagination")
	}
	records, more, err := db.Users.ListPlacementReceipts(ctx, uid, 10)
	check(err)
	if more || len(records) != 2 || records[0]["kind"] != "returned" || records[1]["kind"] != "activated" {
		t.Fatalf("bad placement receipts %+v", records)
	}
}

func testSharedScaler(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	now := time.Now()
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, Now: func() time.Time { return now }, InternalServiceKey: "fixture", ControllerStartedAt: now.UnixMilli() + 1, PlatformArtifact: map[string]any{"imageRepository": "reg/demo", "imageTag": "abcd1234"}}).Handler()
	const source = "shared-aaaaaabbbbbb"
	const slot = "shared-aaaaaacccccc"
	const departed = "shared-ddddddcccccc"
	const pair = `[{"sourceGatewayId":"` + source + `","targetGatewayId":"` + slot + `","updatedAt":100}]`
	post := func(path, body string, want int) map[string]any {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/shared-gateways"+path, strings.NewReader(body))
		req.Header.Set("X-Internal-Service-Key", "fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out map[string]any
		if rec.Code != want || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("%s: wanted %d, received %d %s", path, want, rec.Code, rec.Body.String())
		}
		return out
	}
	for _, id := range []string{source, departed} {
		if err := db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdBy": "fixture", "updatedBy": "fixture", "createdAt": 100, "updatedAt": 100, "configSchemaVersion": 1, "gatewayClass": "shared", "desiredStatus": "running", "latestRelease": 1, "desiredRelease": 1, "imageProfile": "standard", "agentStoreShardId": "agent_store_03"}); err != nil {
			t.Fatal(err)
		}
	}
	const request = `{"reason":"platform-replacement","gatewayId":"` + slot + `","replacesGatewayId":"` + source + `","automationState":{"expectedSequence":null,"replacements":` + pair + `}}`
	post("", strings.Replace(request, pair, "[]", 1), 409)
	post("", strings.Replace(request, "{", `{"agentStoreShardId":"agent_store_01",`, 1), 409)
	added := post("", request, 202)
	op, err := db.Journal.GetOperation(ctx, added["operationId"].(string))
	if err != nil || op == nil || op.Input["replacesGatewayId"] != source || op.Input["source"] != "shared-pool-scaler" || value(op.CreatedBy) != "glm-controller-shared-pool-scaler" {
		t.Fatalf("operation %+v %v", op, err)
	}
	root, err := db.Gateways.GetRoot(ctx, slot)
	if err != nil || root == nil || value(root.AgentStoreShardID) != "agent_store_03" {
		t.Fatalf("replacement %+v %v", root, err)
	}
	complete := "/" + slot + "/add-operations/" + op.ID + "/complete"
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(db.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "running", "startedAt": now.UnixMilli(), "steps": []any{map[string]any{"status": "running", "name": "mint"}}}, opFence(*op)))
	d := deploymentReconciler{now: time.Now, store: db}
	replicas := 1
	check(d.recordDeployment(ctx, *root, helm.UpsertInstanceOpts{Replicas: &replicas, GatewayID: slot, ImageTag: "abcd1234", ImageRepository: "reg/demo"}, true))
	for _, ver := range []string{"wrong", "abcd1234"} {
		check(db.FleetRegistry.RecordHeartbeat(ctx, slot, map[string]any{"version": ver, "status": "ready"}))
		if ver == "wrong" {
			post(complete, "{}", 409)
		} else {
			post(complete, "{}", 200)
		}
	}
	op, err = db.Journal.GetOperation(ctx, op.ID)
	if err != nil || op.Status != "succeeded" || op.Output["mintRecovery"] != "healthy-slot-runtime" || op.Steps[0].(map[string]any)["status"] != "done" {
		t.Fatalf("missing mint recovery %+v %v", op, err)
	}
	const drain = `{"decision":"begin-drain","expectedUpdatedAt":100,"expectedAssignmentCount":0,"automationState":{"expectedSequence":1,"replacements":` + pair + `}}`
	post("/"+source+"/desired-status", strings.Replace(drain, "Count\":0", "Count\":1", 1), 409)
	post("/"+source+"/desired-status", drain, 200)
	post("/"+departed+"/retire", `{"expectedUpdatedAt":100}`, 400)
	post("/"+departed+"/retire", `{"expectedUpdatedAt":100,"expectedAutomationSequence":1}`, 409)
	post("/"+departed+"/retire", `{"expectedUpdatedAt":100,"expectedAutomationSequence":2,"expectedAssignmentCount":0}`, 202)
	const finish = `{"departedGatewayId":"` + source + `","expectedAutomationSequence":2}`
	path := "/replacements/" + source + "/finish"
	post(path, finish, 409)
	if err := db.Gateways.DeleteRoot(ctx, source, nil); err != nil {
		t.Fatal(err)
	}
	post(path, finish, 200)
	post(path, finish, 409)
	state, err := db.ControllerState.GetSharedPoolScaler(ctx)
	if err != nil || state == nil || state.ActionSequence != 3 || len(state.Replacements) != 0 || state.LastAction["gatewayId"] != source {
		t.Fatalf("bad scaler state %+v %v", state, err)
	}
	payload := map[string]any{"imageRepository": "reg/demo", "imageTag": "abcd1234"}
	target := adminapi.ResolvedGatewayRelease{Payload: payload, Artifact: payload, SourceSHA: strings.Repeat("a", 40), PayloadHash: helm.CanonicalFingerprint(payload)}
	installed := adminapi.SharedInstallationUnknown
	handler = adminapi.NewServer(adminapi.ServerDeps{Store: db, Now: time.Now, ControllerStartedAt: 100, InternalServiceKey: "fixture", PlatformArtifact: payload, ReleaseAuthority: fixtureAuthority{target}, InstalledSharedRelease: func(_ context.Context, root platformstate.GatewayRoot, release platformstate.GatewayRelease) adminapi.SharedInstallationStatus {
		if root.GatewayID != slot || release.PayloadHash != target.PayloadHash {
			return adminapi.SharedInstallationUnknown
		}
		return installed
	}}).Handler()
	readAdmin := func(query string, status int) map[string]any {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/admin/"+query, nil)
		req.Header.Set("X-Internal-Service-Key", "fixture")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out map[string]any
		if rec.Code != status || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("fleet state %s: got %d: %.220s", query, rec.Code, rec.Body.String())
		}
		return out
	}
	read := func(query string, status int) map[string]any {
		t.Helper()
		return readAdmin("fleet/state?"+query, status)
	}
	readAdmin("release-status?targetSourceSha=bad", 400)
	status := readAdmin("release-status", 200)
	found := false
	for _, gateway := range status["gateways"].([]any) {
		row := gateway.(map[string]any)
		if row["gatewayId"] == slot {
			found = true
			if row["desiredImageTag"] != "abcd1234" || row["observation"] != "converged" || row["runtimeRelease"] != float64(1) || row["heartbeatVersion"] != "abcd1234" {
				t.Fatalf("slot release observation %+v", row)
			}
		}
	}
	if !found || nestedMap(status, "summary")["blockers"] == nil || status["defaultSelection"] != "selected" {
		t.Fatal("incomplete fleet release summary", status)
	}
	read("sections=users&targetSourceSha="+target.SourceSHA, 400)
	read("sections=unknown", 400)
	scoped := read("sections=config,placementAutomation,migrations,sharedPoolAutomation,runtimes", 200)
	if scoped["users"] != nil || scoped["gateways"] != nil || scoped["runtimes"] == nil || scoped["migrations"] == nil || nestedMap(scoped, "sharedPoolAutomation")["actionSequence"] != float64(3) {
		t.Fatalf("scope mismatch: %v", scoped)
	}
	rt, err := db.FleetRegistry.Get(ctx, slot)
	check(err)
	check(d.recordClusterObservation(ctx, rt, []kube.K8sObject{{Status: map[string]any{"phase": "Running", "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}}))
	for _, tc := range []struct {
		status  adminapi.SharedInstallationStatus
		want    string
		present bool
		hash    any
	}{
		{adminapi.SharedInstallationUnknown, "blocked", false, nil},
		{adminapi.SharedInstallationDrifted, "blocked", true, nil},
		{adminapi.SharedInstallationVerified, "current", true, target.PayloadHash},
	} {
		installed = tc.status
		want := tc.want
		snap := read("sections=releases&targetSourceSha="+target.SourceSHA, 200)
		assessment := readAdmin("release-status?targetSourceSha="+target.SourceSHA, 200)
		if len(assessment) != 1 || !reflect.DeepEqual(assessment["gatewayReleaseAssessment"], snap["gatewayReleaseAssessment"]) {
			t.Fatal("inconsistent release assessments", assessment)
		}
		got := nestedMap(nestedMap(snap, "gatewayReleases"), slot)
		if hash, present := got["installedPayloadHash"]; present != tc.present || hash != tc.hash {
			t.Fatalf("bad installation observation for %v: hash %v, present %t", installed, hash, present)
		}
		decision := nestedMap(nestedMap(nestedMap(snap, "gatewayReleaseAssessment"), "gateways"), slot)
		if snap["gateways"] != nil || snap["users"] != nil || got["latestPayloadHash"] != target.PayloadHash || got["livePayloadHash"] != target.PayloadHash || decision["state"] != want {
			t.Fatalf("bad release summary %+v %+v", got, decision)
		}
	}
	// The desired release may be neither the latest nor the live release.
	for i, tag := range []string{"desired", "latest"} {
		payload := map[string]any{"imageRepository": "reg/demo", "imageTag": tag}
		_, e := db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{GatewayID: slot, ExpectedLatestRelease: i + 1, CreatedBy: "fixture", UpdatedBy: "fixture", CreatedAt: time.Now().UnixMilli(), Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload), Activate: i == 0})
		check(e)
	}
	found = false
	for _, gateway := range readAdmin("release-status", 200)["gateways"].([]any) {
		row := gateway.(map[string]any)
		if row["gatewayId"] == slot {
			found = true
			if row["desiredImageTag"] != "desired" || row["observation"] != "rolling" || row["liveRelease"] != float64(1) || row["desiredRelease"] != float64(2) {
				t.Fatal("incorrect rolling release", row)
			}
		}
	}
	if !found {
		t.Fatal("missing rolling slot")
	}
	all := read("", 200)
	userRows, _ := all["users"].([]any)
	for _, raw := range userRows {
		u := raw.(map[string]any)
		if u["activationLease"] != nil || u["persona"] != nil || u["home"] != nil {
			t.Fatal("private user metadata exposed in legacy view")
		}
	}

}
