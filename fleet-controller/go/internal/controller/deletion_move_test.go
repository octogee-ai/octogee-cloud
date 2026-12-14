package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func testDeletionDuringMove(t *testing.T, db *platformstate.Store) {
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	slug, from, to, epoch := "move-deletion", "shared-a", "shared-b", 0
	uid, agent := "user-"+slug, "octogee-"+slug+"-coach"
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: epoch, CreatedAt: 100, UpdatedAt: 100}))
	check(db.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 100}}, nil))
	check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &from, AssignmentEpoch: &epoch, StoreID: "12345678-1234-1234-1234-0000000000de", Schema: "agent_fixture_deletion", RecordedAt: 100}))
	id, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "createdAt": 100, "createdBy": "fixture", "inputUid": uid, "gatewayId": to, "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}, "steps": []any{}})
	check(err)
	client := &surge.SurgeRuntimeClient{PrivateKey: testFleetKey(t), Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		var body map[string]any
		check(json.NewDecoder(req.Body).Decode(&body))
		rsp := map[string]any{"slug": slug, "migrationId": "mig-" + id}
		switch strings.Split(req.URL.Path, "/")[1] {
		case "prepare-rsync-import", "push-rsync-state", "finish-rsync-import":
			rsp["imported"], rsp["certificatePem"], rsp["port"] = true, "fixture", 4321
		case "quiesce":
			rsp["drained"], rsp["runningCount"] = true, 0
		case "schedules":
			rsp["op"] = body["op"]
			switch body["op"] {
			case "snapshot":
				rsp["records"] = []any{map[string]any{"agentId": agent, "job": map[string]any{"name": "daily", "enabled": true}, "sourceJobId": "j"}}
				rsp["skipped"] = []any{}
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
	errPaused := errors.New("paused before final sync")
	paused := true
	sm := migration.SharedMove{
		Worker: migration.TransferWorker{DB: db, Client: client, Now: time.Now, Pod: platformstate.MigrationTransferLeasePod{Name: "fleet", UID: "pod-fleet"},
			Recover: func(context.Context, platformstate.MigrationTransferTask, surge.SurgePod) error { return nil },
			PrepareStores: func(ctx context.Context, in migration.HandoffRequest, verify func(context.Context) error) ([]migration.SourceAnchor, error) {
				return in.Anchors, verify(ctx)
			}},
		Source: surge.SurgePod{UID: "src", PodIP: "10.0.0.1"}, Target: surge.SurgePod{UID: "dst", PodIP: "10.0.0.2", Ready: true, GatewayContainerRunning: true},
		CheckPair: func(_ context.Context, s migration.MoveState) error {
			if n := len(s.Operation.Steps); paused && n > 0 {
				if last, _ := s.Operation.Steps[n-1].(map[string]any); last["name"] == "flush-source" && last["status"] == "running" {
					return errPaused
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
	if err := sm.Run(ctx, load()); !errors.Is(err, errPaused) {
		t.Fatalf("move did not pause before final sync: %v", err)
	}
	if op := load(); op.Status != "running" || op.MigrationCancellationDeferred() {
		t.Fatalf("fixture is not a running pre-cutover move: %s", op.Status)
	}
	request := platformstate.DeletionRequest{UID: uid, Actor: "operator", Now: time.Now().UnixMilli()}
	if _, err := db.ScheduleCustomerDeletion(ctx, request); !errors.Is(err, platformstate.ErrDeletionConflict) {
		t.Fatalf("deletion admitted during a running move: %v", err)
	}
	user, err := db.Users.Get(ctx, uid)
	check(err)
	if user.Gateway == nil || user.Gateway.GatewayID != from || user.AccountLifecycle != nil && user.AccountLifecycle.Status != "active" {
		t.Fatal("refused deletion changed the user")
	}
	paused = false
	check(sm.Run(ctx, load()))
	if op := load(); op.Status != "succeeded" {
		t.Fatalf("move did not finish after refused deletion: %s", op.Status)
	}
	request.Now = time.Now().UnixMilli()
	plan, err := db.ScheduleCustomerDeletion(ctx, request)
	check(err)
	user, err = db.Users.Get(ctx, uid)
	check(err)
	rows, err := db.Gateways.ListAssignmentsForUID(ctx, uid)
	check(err)
	if plan.Status != "deletion_scheduled" || user.Gateway != nil || user.Fences.Migration != nil || len(rows) != 0 {
		t.Fatalf("deletion after the move did not detach the user: %+v", plan)
	}
}
