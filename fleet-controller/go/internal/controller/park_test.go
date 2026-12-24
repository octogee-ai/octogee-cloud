package controller

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type parkTestVM struct {
	compute.VmClient
	state compute.VmDescription
	stops int
}

func (v *parkTestVM) Get(context.Context, string, string) (*compute.VmDescription, error) {
	d := v.state
	return &d, nil
}

func (v *parkTestVM) Stop(context.Context, string, string) error {
	v.stops++
	v.state.Status = "TERMINATED"
	return nil
}

func TestPostgresObserveUnassignedPausedVM(t *testing.T) {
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
	ctx := t.Context()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-park-test")
	check(err)
	defer pool.Close()

	seed := func(t *testing.T, name, vmStatus string, assignToIsolated, assignToShared bool, activeOp bool) (*platformstate.Store, *deploymentReconciler, *parkTestVM, string) {
		t.Helper()
		schema := fmt.Sprintf("go_park_%s_%d", strings.ReplaceAll(name, "-", "_"), time.Now().UnixNano())
		_, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
		check(err)
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		})
		db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
		now := time.Now().UnixMilli()
		const uid, slug, iso, shared = "u-iso", "alice", "gw-iso", "shared-home"
		const instanceID, instanceName, zone = "1234567890", "octogee-computer-u-iso", "us-central1-a"

		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: now}))
		check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: recoveryMap{"name": "Alice"}, CreatedAt: now, ProvisioningStartedAt: now}))
		artifact := guestArtifact()
		check(db.Gateways.CreateRoot(ctx, recoveryMap{
			"gatewayId": shared, "createdAt": now, "createdBy": "fixture",
			"updatedAt": now, "updatedBy": "fixture",
			"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1,
			"desiredStatus": "running", "configSchemaVersion": 1,
			"gatewayClass": "shared", "imageProfile": "standard",
		}))
		check(db.Gateways.CreateRoot(ctx, recoveryMap{
			"gatewayId": iso, "createdAt": now, "createdBy": "fixture",
			"updatedAt": now, "updatedBy": "operator:chris",
			"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1,
			"desiredStatus": "paused", "configSchemaVersion": 1,
			"gatewayClass": "isolated", "imageProfile": "isolated",
			"sizingTier": "m", "sizingProfile": "retained",
			"ownerUid": uid, "builderSlug": slug,
			"allocation": recoveryMap{"leaseId": "lease-1", "generation": 2, "claimedByUid": uid},
		}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
			GatewayID: iso, Release: 1, CreatedAt: now, CreatedBy: "fixture",
			Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact),
		}))
		if assignToShared {
			check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
				GatewayID: shared, UID: uid, Slug: slug, Epoch: 2, State: "serving", Source: "migrate-user", CreatedAt: now, UpdatedAt: now,
			}))
			check(db.Users.Patch(ctx, uid, recoveryMap{"openclaw": recoveryMap{"status": "complete"}, "gateway": recoveryMap{"gatewayId": shared, "gatewayAssignedAt": now}}, nil))
		}
		if assignToIsolated {
			check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
				GatewayID: iso, UID: uid, Slug: slug, Epoch: 2, State: "serving", Source: "migrate-user", CreatedAt: now, UpdatedAt: now,
			}))
			check(db.Users.Patch(ctx, uid, recoveryMap{"openclaw": recoveryMap{"status": "complete"}, "gateway": recoveryMap{"gatewayId": iso, "gatewayAssignedAt": now}}, nil))
		}
		if activeOp {
			check(db.Journal.CreateOperation(ctx, recoveryMap{
				"id": "active-mig", "kind": "migrate-user", "status": "running",
				"createdAt": now, "startedAt": now, "createdBy": "fixture",
				"inputUid": uid, "gatewayId": iso,
				"input": recoveryMap{"uid": uid, "userSlug": slug, "fromGatewayId": shared, "toGatewayId": iso},
				"steps": []any{},
			}))
		}
		check(db.FleetRegistry.Create(ctx, recoveryMap{
			"gatewayId": iso, "lifecycle": "serving", "runtime": "gce-vm", "release": 1,
			"createdAt": now, "helm": recoveryMap{}, "heartbeat": recoveryMap{"mountedCustomers": []any{}, "migratingIn": []any{}}, "lastError": recoveryMap{},
			"vm":         recoveryMap{"instanceId": instanceID, "instanceName": instanceName, "zone": zone, "status": "RUNNING", "internalIp": "10.0.0.7"},
			"vmInstance": recoveryMap{"ownerUid": uid, "builderSlug": slug, "gatewayId": iso, "replicas": 1},
			"vmHome":     recoveryMap{},
		}))
		vm := &parkTestVM{
			state: compute.VmDescription{
				ID: instanceID, Name: instanceName, Zone: zone, Status: vmStatus, InternalIP: "10.0.0.7",
				ProvisioningModel: compute.ProvisioningStandard,
				Metadata:          map[string]string{"gateway-id": iso, "octogee-owner-uid": uid},
			},
		}
		d := &deploymentReconciler{
			store: db, vm: vm, now: func() time.Time { return time.UnixMilli(now) },
		}
		return db, d, vm, iso
	}

	for _, tc := range []struct {
		name       string
		vmStatus   string
		wantStatus string
		wantStops  int
		wantStopBy string
	}{
		{"terminated-on-provider", "TERMINATED", "TERMINATED", 0, ""},
		{"suspended-on-provider", "SUSPENDED", "SUSPENDED", 0, ""},
		{"running-on-provider-stopped", "RUNNING", "TERMINATED", 1, "operator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, d, vm, iso := seed(t, tc.name, tc.vmStatus, false, true, false)
			root, err := db.Gateways.GetRoot(ctx, iso)
			check(err)
			rt, err := db.FleetRegistry.Get(ctx, iso)
			check(err)
			if err := d.observeVM(ctx, *root, rt); err != nil {
				t.Fatalf("unassigned paused VM livelocked: %v", err)
			}
			after, err := db.FleetRegistry.Get(ctx, iso)
			check(err)
			if after.VM["status"] != tc.wantStatus {
				t.Fatalf("expected fleet_registry vm.status=%s, got %v", tc.wantStatus, after.VM["status"])
			}
			if number(after.VMInstance["replicas"]) != 0 {
				t.Fatalf("expected fleet_registry vmInstance.replicas=0, got %v", after.VMInstance["replicas"])
			}
			if vm.stops != tc.wantStops {
				t.Fatalf("expected %d VM stop calls, got %d", tc.wantStops, vm.stops)
			}
			if tc.wantStopBy != "" && after.VM["stopReason"] != tc.wantStopBy {
				t.Fatalf("expected stopReason=%s, got %v", tc.wantStopBy, after.VM["stopReason"])
			}
			// Once observed as stopped/suspended, retirement admission must succeed.
			root, err = db.Gateways.GetRoot(ctx, iso)
			check(err)
			err = db.Transaction(ctx, platformstate.TransactionOptions{Label: "test.claim-retire"}, func(tx *platformstate.Store) error {
				return adminapi.ClaimRetirement(ctx, tx, root, "retire-"+iso, "operator", d.now().UnixMilli(), recoveryMap{})
			})
			if err != nil {
				t.Fatalf("expected ClaimRetirement to succeed after observing %s: %v", tc.wantStatus, err)
			}
		})
	}

	for _, tc := range []struct {
		name             string
		assignToIsolated bool
		assignToShared   bool
		activeOp         bool
	}{
		{"refuses-active-op-targeting-gateway", false, true, true},
		{"refuses-owner-not-serving-elsewhere", false, false, false},
		{"preserves-assigned-vm-invariants", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, d, vm, iso := seed(t, tc.name, "RUNNING", tc.assignToIsolated, tc.assignToShared, tc.activeOp)
			root, err := db.Gateways.GetRoot(ctx, iso)
			check(err)
			rt, err := db.FleetRegistry.Get(ctx, iso)
			check(err)
			if err := d.observeVM(ctx, *root, rt); err == nil {
				t.Fatalf("expected refusal for %s", tc.name)
			}
			if vm.stops != 0 {
				t.Fatalf("must not stop VM for %s (stops=%d)", tc.name, vm.stops)
			}
			after, err := db.FleetRegistry.Get(ctx, iso)
			check(err)
			if after.VM["status"] != "RUNNING" || number(after.VMInstance["replicas"]) != 1 {
				t.Fatalf("registry must remain unchanged on refusal: status=%v replicas=%v", after.VM["status"], after.VMInstance["replicas"])
			}
		})
	}
}
