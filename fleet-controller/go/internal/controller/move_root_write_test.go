package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestPostgresSharedMoveSurvivesUnrelatedGatewayWriteDuringTransfer(t *testing.T) {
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
	schema := fmt.Sprintf("go_fleet_root_write_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	now := time.Now()
	d := deploymentReconciler{store: db, now: func() time.Time { return now }, namespace: "ns", k8s: kube.NewClient("ns", &controllerPodObservation{status: 200, uid: "live", restart: 1})}
	artifact := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "build"}
	from, to := "shared-a", "shared-b"
	for _, id := range []string{from, to} {
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		replicas := 1
		opts := helm.UpsertInstanceOpts{GatewayID: id, ImageTag: "build", ImageRepository: "reg/octogee-gateway", Replicas: &replicas}
		check(d.recordDeployment(ctx, *root, opts, false))
		check(d.recordDeployment(ctx, *root, opts, true))
	}
	for _, mode := range []string{"keys", "pre"} {
		t.Run(mode, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			slug := "root-write-" + mode
			uid, epoch, agent := "user-"+slug, 0, "octogee-"+slug+"-coach"
			check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
			check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
			check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: epoch, CreatedAt: 100, UpdatedAt: 100}))
			check(db.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 100}}, nil))
			storeID := map[string]string{"keys": "1", "pre": "2"}[mode]
			check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &from, AssignmentEpoch: &epoch, StoreID: "12345678-1234-1234-1234-00000000000" + storeID, Schema: "agent_root_write_" + mode, RecordedAt: 100}))
			id, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "createdAt": 100, "createdBy": "fixture", "inputUid": uid, "gatewayId": to, "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}, "steps": []any{}})
			check(err)
			written := false
			client := &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t), Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
				var health map[string]any
				switch req.URL.Path {
				case "/health":
					health = map[string]any{"status": "ready", "podUid": "dst", "rsyncAttemptFencing": true}
				case "/surge-ready":
					health = map[string]any{"openclawUp": true, "handoffReleased": true}
				case heartbeat.FleetStatePath + "/" + to:
					health = map[string]any{"gatewayId": to, "podUid": "dst", "status": "ready", "version": "v1", "startedAt": 1, "customers": []string{}, "migratingIn": []string{}}
				}
				if health != nil {
					rec := httptest.NewRecorder()
					check(json.NewEncoder(rec).Encode(health))
					return rec.Result(), nil
				}
				var body map[string]any
				check(json.NewDecoder(req.Body).Decode(&body))
				action := strings.Split(req.URL.Path, "/")[1]
				rsp := map[string]any{"slug": slug, "migrationId": "mig-" + id}
				switch action {
				case "prepare-rsync-import", "push-rsync-state", "finish-rsync-import":
					rsp["imported"], rsp["certificatePem"], rsp["port"] = true, "fixture", 4321
					if action == "prepare-rsync-import" && body["mode"] == mode && !written {
						written = true
						check(db.Gateways.PatchRoot(ctx, from, map[string]any{"lastError": map[string]any{"slug": "another-user", "message": "provisioning failed", "at": platformstate.ServerNowMarker}}, nil))
					}
				case "quiesce":
					rsp["drained"], rsp["runningCount"] = true, 0
				case "schedules":
					rsp["op"] = body["op"]
					switch body["op"] {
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
					rsp["unmounted"] = true
				case "resume":
					rsp["resumed"] = true
				}
				rec := httptest.NewRecorder()
				check(json.NewEncoder(rec).Encode(rsp))
				return rec.Result(), nil
			})}
			d.surge = client
			sm := migration.SharedMove{
				Worker: migration.TransferWorker{DB: db, Client: client, Now: time.Now, Pod: platformstate.MigrationTransferLeasePod{Name: "fleet", UID: "live"}, RestartCount: 1, Recover: d.recoverTransfer,
					PrepareStores: func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) ([]migration.SourceAnchor, error) {
						return in.Anchors, verify(ctx)
					}},
				Source:    surge.SurgePod{UID: "src", PodIP: "10.0.0.1", GatewayContainerID: "src-gw"},
				Target:    surge.SurgePod{UID: "dst", PodIP: "10.0.0.2", GatewayContainerID: "dst-gw", Ready: true, GatewayContainerRunning: true},
				CheckPair: func(context.Context, migration.MoveState) error { return nil },
				Preflight: func(ctx context.Context, _ migration.HandoffRequest, verify func(context.Context) error) error {
					return verify(ctx)
				},
			}
			load := func() platformstate.OperationRecord {
				op, err := db.Journal.GetOperation(ctx, id)
				check(err)
				return *op
			}
			first := sm.Run(ctx, load())
			if !written {
				t.Fatal("the transfer never reached the unrelated write", first)
			}
			var errs []string
			for range 3 {
				op := load()
				if op.Status != "running" {
					break
				}
				if err := sm.Run(ctx, op); err != nil {
					errs = append(errs, err.Error())
				}
			}
			task, err := db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID("mig-"+id, mode))
			check(err)
			op := load()
			if task == nil || task.Status != "succeeded" || op.Status != "succeeded" {
				status := ""
				if task != nil {
					status = task.Status
				}
				t.Fatalf("move stalled after an unrelated gateway write: first=%v later=%q task=%s op=%s", first, errs, status, op.Status)
			}
		})
	}
}
