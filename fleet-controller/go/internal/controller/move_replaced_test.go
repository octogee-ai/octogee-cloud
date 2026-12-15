package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

var errStopMove = errors.New("stop the move here")

func TestPostgresSharedMoveReplacedPod(t *testing.T) {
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
	schema := fmt.Sprintf("go_fleet_replaced_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	now := time.Now()
	d := deploymentReconciler{store: db, now: func() time.Time { return now }}
	artifact := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "build"}
	for _, id := range []string{"shared-a", "shared-b"} {
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		replicas := 1
		opts := helm.UpsertInstanceOpts{GatewayID: id, ImageTag: "build", ImageRepository: "reg/octogee-gateway", Replicas: &replicas}
		check(d.recordDeployment(ctx, *root, opts, false))
		check(d.recordDeployment(ctx, *root, opts, true))
	}
	source := surge.SurgePod{UID: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw"}
	target := surge.SurgePod{UID: "dst", PodIP: "10.0.0.2", GatewayContainerID: "dst-gw", Ready: true, GatewayContainerRunning: true}
	for i, tc := range []struct {
		name, stopAt                  string
		source, target                surge.SurgePod
		rollback, sourceHome, forward bool
		changedStore                  bool
	}{
		{"source replaced after quiesce", "flush-source", surge.SurgePod{UID: "src-2", PodIP: "10.0.0.3", GatewayContainerID: "src-2-gw"}, target, true, false, false, false},
		{"source replaced before quiesce", "wait-for-active-work", surge.SurgePod{UID: "src-2", PodIP: "10.0.0.3", GatewayContainerID: "src-2-gw"}, target, true, false, false, false},
		{"source gateway restarted", "flush-source", surge.SurgePod{UID: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw-2"}, target, true, true, false, false},
		{"target replaced before the final copy", "flush-source", source, surge.SurgePod{UID: "dst-2", PodIP: "10.0.0.4", GatewayContainerID: "dst-2-gw", Ready: true, GatewayContainerRunning: true}, true, true, false, false},
		{"source replaced after the source flush", "final-sync-state", surge.SurgePod{UID: "src-2", PodIP: "10.0.0.3", GatewayContainerID: "src-2-gw"}, target, false, false, false, false},
		{"source replaced after the commit", "restore-schedules", surge.SurgePod{UID: "src-2", PodIP: "10.0.0.3", GatewayContainerID: "src-2-gw"}, target, false, false, true, false},
		{"source gateway restarted after the source flush", "final-sync-state", surge.SurgePod{UID: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw-2"}, target, false, false, true, false},
		{"source gateway restarted after the commit", "restore-schedules", surge.SurgePod{UID: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw-2"}, target, false, false, true, false},
		{"target replaced after the commit", "restore-schedules", source, surge.SurgePod{UID: "dst-2", PodIP: "10.0.0.4", GatewayContainerID: "dst-2-gw", Ready: true, GatewayContainerRunning: true}, false, false, false, false},
		{"source edge restarted after the source flush", "final-sync-state", surge.SurgePod{UID: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw", EdgeContainerID: "src-edge-2"}, target, false, false, true, false},
		{"source replaced after the final copy", "final-copied", surge.SurgePod{UID: "src-2", PodIP: "10.0.0.3", GatewayContainerID: "src-2-gw"}, target, false, false, true, false},
		{"source gateway restarted after the final copy", "final-copied", surge.SurgePod{UID: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw-2"}, target, false, false, true, false},
		{"target replaced after the final copy", "final-copied", source, surge.SurgePod{UID: "dst-2", PodIP: "10.0.0.4", GatewayContainerID: "dst-2-gw", Ready: true, GatewayContainerRunning: true}, false, false, false, false},
		{"source gateway restarted after the source flush with a changed agent store", "final-sync-state", surge.SurgePod{UID: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw-2"}, target, false, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			slug := fmt.Sprintf("replaced-%d", i)
			uid, from, to, epoch := "user-"+slug, "shared-a", "shared-b", 0
			agent := "octogee-" + slug + "-coach"
			check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
			check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
			check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: epoch, CreatedAt: 100, UpdatedAt: 100}))
			check(db.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 100}}, nil))
			check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &from, AssignmentEpoch: &epoch, StoreID: fmt.Sprintf("12345678-1234-1234-1234-%012d", i), Schema: fmt.Sprintf("agent_replaced_%d", i), RecordedAt: 100}))
			id, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "createdAt": 100, "createdBy": "fixture", "inputUid": uid, "gatewayId": to, "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}, "steps": []any{}})
			check(err)
			sends := map[string]int{}
			client := &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t), Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
				var body map[string]any
				check(json.NewDecoder(req.Body).Decode(&body))
				action := strings.Split(req.URL.Path, "/")[1]
				rsp := map[string]any{"slug": slug, "migrationId": "mig-" + id}
				switch action {
				case "prepare-rsync-import", "push-rsync-state", "finish-rsync-import":
					rsp["imported"], rsp["certificatePem"], rsp["port"] = true, "fixture", 4321
				case "quiesce":
					rsp["drained"], rsp["runningCount"] = true, 0
				case "schedules":
					rsp["op"] = body["op"]
					action = fmt.Sprint(body["op"])
					switch action {
					case "snapshot":
						rsp["records"], rsp["skipped"] = []any{map[string]any{"agentId": agent, "job": map[string]any{"name": "daily", "enabled": true}, "sourceJobId": "j"}}, []any{}
					case "remove":
						rsp["removed"], rsp["failed"] = 1, []any{}
					case "restore":
						rsp["created"], rsp["existing"], rsp["failed"] = 1, 0, []any{}
					}
				case "flush":
					rsp["ok"] = true
				case "verify":
					rsp["ready"] = true
				case "unmount":
					rsp["unmounted"] = false
				case "resume":
					rsp["resumed"] = true
				}
				sends[action+"@"+req.URL.Hostname()]++
				rec := httptest.NewRecorder()
				check(json.NewEncoder(rec).Encode(rsp))
				return rec.Result(), nil
			})}
			stopAt := tc.stopAt
			sm := migration.SharedMove{
				Worker: migration.TransferWorker{DB: db, Client: client, Now: time.Now, Pod: platformstate.MigrationTransferLeasePod{Name: "fleet", UID: "pod-fleet"},
					PrepareStores: func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) ([]migration.SourceAnchor, error) {
						return in.Anchors, verify(ctx)
					}},
				Source: source, Target: target,
				CheckPair: func(_ context.Context, s migration.MoveState) error {
					if n := len(s.Operation.Steps); n > 0 {
						last, _ := s.Operation.Steps[n-1].(map[string]any)
						if last["name"] == stopAt && last["status"] == "running" {
							return errStopMove
						}
					}
					if stopAt == "final-copied" && s.Operation.CutoverCommittedAt == nil {
						task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+id, "final"))
						if err != nil {
							return err
						}
						if task != nil && task.Status == "succeeded" {
							return errStopMove
						}
					}
					return nil
				},
				Preflight: func(ctx context.Context, _ migration.HandoffRequest, verify func(context.Context) error) error {
					return verify(ctx)
				},
			}
			load := func() platformstate.OperationRecord {
				op, err := db.Journal.GetOperation(ctx, id)
				check(err)
				return *op
			}
			if err := sm.Run(ctx, load()); !errors.Is(err, errStopMove) {
				t.Fatal("move did not reach", tc.stopAt, err)
			}
			stopAt = ""
			clear(sends)
			if tc.changedStore {
				check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &from, AssignmentEpoch: &epoch, StoreID: fmt.Sprintf("12345678-1234-1234-1234-%012d", i+100), Schema: fmt.Sprintf("agent_changed_%d", i), RecordedAt: time.Now().UnixMilli()}))
			}
			sm.Source, sm.Target = tc.source, tc.target
			err = sm.Run(ctx, load())
			op := load()
			user, e := db.Users.Get(ctx, uid)
			check(e)
			a, e := db.Gateways.GetAssignment(ctx, from, uid)
			check(e)
			transfer, e := db.ScheduleTransfers.Get(ctx, uid, "mig-"+id)
			check(e)
			if tc.forward {
				check(err)
				b, e := db.Gateways.GetAssignment(ctx, to, uid)
				check(e)
				if op.Status != "succeeded" || op.CutoverCommittedAt == nil || op.RolledBack == nil || *op.RolledBack || user.Fences.Migration != nil || a != nil || b == nil || b.State != "serving" || transfer == nil || transfer.RestoredTo != to || sends["restore@"+target.PodIP] != 1 {
					t.Fatal("a committed move did not finish after its source pod was replaced", op.Status, sends, transfer)
				}
				copied := tc.stopAt != "final-sync-state"
				for call := range sends {
					onSource := strings.HasSuffix(call, "@"+source.PodIP) || strings.HasSuffix(call, "@"+tc.source.PodIP)
					if onSource && call != "unmount@"+tc.source.PodIP && (copied || strings.HasPrefix(call, "resume@") || strings.HasPrefix(call, "restore@")) {
						t.Fatal("the move expected more from the changed source than it still holds", sends)
					}
				}
				if !copied && sends["finish-rsync-import@"+target.PodIP] != 1 {
					t.Fatal("the restarted source did not send its final copy", sends)
				}
				if sends["unmount@"+tc.source.PodIP] != 1 {
					t.Fatal("the rebuilt source was not asked to release the user", sends)
				}
				return
			}
			if !tc.rollback && tc.stopAt == "restore-schedules" {
				if err == nil || err.Error() != "migration checkpoint mismatch" || op.Status != "running" || op.CutoverCommittedAt == nil || len(sends) != 0 {
					t.Fatal("a committed move changed behavior after its target was replaced", err, op.Status, sends)
				}
				return
			}
			if !tc.rollback {
				if err == nil || err.Error() != "migration checkpoint mismatch" || op.Status != "running" || user.Fences.Migration == nil {
					t.Fatal("a flushed source must not roll back", err, op.Status)
				}
				return
			}
			check(err)
			if op.Status != "failed" || op.RolledBack == nil || !*op.RolledBack || user.Fences.Migration != nil || a.State != "serving" {
				t.Fatal("move did not roll back to the source", op.Status, op.RolledBack, user.Fences.Migration, a.State)
			}
			if sends["unmount@"+tc.target.PodIP] != 1 {
				t.Fatal("rollback did not unmount the current target", sends)
			}
			for call := range sends {
				if !tc.sourceHome && strings.HasSuffix(call, "@"+tc.target.PodIP) && call != "unmount@"+tc.target.PodIP {
					t.Fatal("a rollback onto a replaced source must only discard the target's copy", sends)
				}
			}
			resumed := sends["resume@"+tc.source.PodIP] + sends["restore@"+tc.source.PodIP]
			if tc.sourceHome != (resumed == 2) || !tc.sourceHome && resumed != 0 {
				t.Fatal("source resume and schedule restore do not follow the source home", sends)
			}
			if tc.stopAt == "wait-for-active-work" {
				if transfer != nil {
					t.Fatal("unexpected schedule transfer", transfer)
				}
				return
			}
			if transfer == nil || tc.sourceHome != (transfer.RestoredTo == from) {
				t.Fatal("schedule transfer settled against the source home", transfer)
			}
			if tc.sourceHome {
				return
			}
			if transfer.RestoredTo != "" || len(transfer.Records) != 1 || op.Error == nil || !strings.Contains(*op.Error, "schedules") {
				t.Fatal("unrestored schedules must stay recorded and reported", transfer, op.Error)
			}
			restored := 0
			srv := adminapi.NewServer(adminapi.ServerDeps{Store: db, Now: time.Now,
				Identity: adminapi.IdentityProviderFunc{Fn: func(context.Context, string) (adminapi.VerifiedIdentity, error) {
					return adminapi.VerifiedIdentity{OwnerID: "fixture", Operator: true, OperatorOnly: true}, nil
				}},
				StrandedSourceRPC: func(_ context.Context, gateway, migrationID, user, action string, body map[string]any) (map[string]any, error) {
					if gateway != from || migrationID != "mig-"+id || user != slug || action != "schedules" || body["op"] != "restore" {
						t.Fatal("unexpected recovery call", gateway, action, body)
					}
					restored++
					return map[string]any{"migrationId": migrationID, "slug": user, "op": "restore", "created": 1, "existing": 0, "failed": []any{}}, nil
				}})
			defer func() { check(srv.Shutdown(ctx)) }()
			call := func(method, path, want string) {
				t.Helper()
				req := httptest.NewRequest(method, "/api/admin/users/"+uid+"/"+path, strings.NewReader("{}"))
				req.Header.Set("Authorization", "Bearer fixture")
				req.Header.Set("Content-Type", "application/json")
				out := httptest.NewRecorder()
				srv.Handler().ServeHTTP(out, req)
				if out.Code != 200 || !strings.Contains(out.Body.String(), want) {
					t.Fatal(path, out.Code, out.Body.String())
				}
			}
			call("GET", "schedule-restore", `"transfer":"unresolved"`)
			call("POST", "schedule-restore/retry", `"schedulesRestored":true`)
			transfer, e = db.ScheduleTransfers.Get(ctx, uid, "mig-"+id)
			check(e)
			if restored != 1 || transfer.RestoredTo != from {
				t.Fatal("the schedule restore retry did not settle the transfer", restored, transfer)
			}
		})
	}
}
