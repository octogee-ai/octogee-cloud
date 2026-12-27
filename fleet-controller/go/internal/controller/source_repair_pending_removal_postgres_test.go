package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func TestPostgresSourceRepairKeepsAPendingProjectRemoval(t *testing.T) {
	t.Parallel()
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
	schema := fmt.Sprintf("go_fleet_repair_pending_removal_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	gw, epoch, sha := "shared-a", 0, strings.Repeat("a", 40)
	payload := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "build"}
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": gw, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: gw, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	check(db.Gateways.PatchRoot(ctx, gw, map[string]any{"liveRelease": 1}, nil))
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "u1", CreatedAt: 1}))
	check(db.Users.Admit(ctx, "u1", platformstate.AdmitUserInput{Slug: "alice", Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: gw, UID: "u1", Slug: "alice", Source: "onboarding", State: "serving", Epoch: epoch, CreatedAt: 100, UpdatedAt: 100}))
	check(db.Users.Patch(ctx, "u1", map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": gw, "gatewayAssignedAt": 100}}, nil))
	check(db.Workspaces.Put(ctx, map[string]any{"slug": "alice", "id": "ws1", "ownerUid": "u1", "ownerActive": true, "giteaOrgName": "alice"}))
	check(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": "alice", "projectSlug": "app", "ownerUid": "u1", "ownerActive": true, "giteaRepoName": "app", "visibility": "private", "provisioningState": "active", "agent": map[string]any{"enabled": true}}))
	project := "octogee-alice-proj-app-coach"
	for i, agent := range []string{"octogee-alice-coach", project} {
		check(db.AgentStores.Put(ctx, "u1", platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &gw, AssignmentEpoch: &epoch, StoreID: fmt.Sprintf("fedcba98-1234-1234-1234-12345678901%d", i), Schema: fmt.Sprintf("agent_alice_%d", i), RecordedAt: 100}))
	}

	input := map[string]any{"sourceSha": sha, "payload": payload}
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
		root, err := tx.Gateways.GetRoot(ctx, gw)
		if err != nil {
			return err
		}
		a, err := sourcerecovery.CaptureFor(ctx, tx, root, "", "")
		input["root"], input["assignments"], input["postgresAgentStores"], input["schedulerStateRecovery"] = a.Root, a.Assignments, a.Stores, true
		return err
	}))
	check(db.Journal.CreateOperation(ctx, map[string]any{"id": "repair", "kind": "restart-gateway", "status": "running", "createdBy": "operator", "createdAt": 200, "startedAt": 201, "gatewayId": gw, "input": map[string]any{"gatewayId": gw, "sourceRecovery": input}, "steps": []any{}}))
	op, err := db.Journal.GetOperation(ctx, "repair")
	check(err)
	d := deploymentReconciler{store: db, now: time.Now, env: map[string]string{"BUILD_SHA": sha}}
	r := sourceRepair{d: &d, op: *op, gw: gw, input: input, payload: payload}
	check(r.check(ctx))

	p, err := db.Workspaces.GetProject(ctx, "alice", "app")
	check(err)
	check(db.Workspaces.PatchProject(ctx, "alice", "app", map[string]any{"pendingDeletion": true}, p.Revision))
	for range 3 {
		check(r.check(ctx))
	}
	p, err = db.Workspaces.GetProject(ctx, "alice", "app")
	check(err)
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.project.delete"}, func(tx *platformstate.Store) error {
		if err := tx.Users.RemoveAgents(ctx, "u1", []string{project}); err != nil {
			return err
		}
		if err := tx.AgentStores.Delete(ctx, "u1", project); err != nil {
			return err
		}
		return tx.Workspaces.DeleteProjectRevision(ctx, p)
	}))
	if err := r.check(ctx); !errors.Is(err, sourcerecovery.ErrConflict) {
		t.Fatalf("source repair check after the project records were deleted: %v", err)
	}
}
