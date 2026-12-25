package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type archivedUpgradeVM struct {
	*firstVMFixture
	uid, id  string
	snapshot map[string]any
	gone     bool
}

func (v *archivedUpgradeVM) Get(context.Context, string, string) (*compute.VmDescription, error) {
	if v.gone {
		return nil, nil
	}
	return &v.state, nil
}

func (v *archivedUpgradeVM) VerifiedGuestDisks(context.Context, compute.VmDescription, string, string) (compute.GuestDisks, error) {
	return compute.GuestDisks{Home: v.home, BootImageID: "101", BootImageName: "sample", BootDiskID: "88"}, nil
}

func (v *archivedUpgradeVM) VerifyDetachedOwnerHome(_ context.Context, home map[string]any, uid string) error {
	if home["id"] != v.home["id"] || uid != v.uid {
		return errComputerChanged
	}
	return nil
}

func (v *archivedUpgradeVM) VerifyOwnedSnapshot(_ context.Context, uid string, s map[string]any) error {
	if uid != v.uid || s["id"] != v.snapshot["id"] || s["sourceDisk"] != v.snapshot["sourceDisk"] {
		return errComputerChanged
	}
	return nil
}

func (v *archivedUpgradeVM) RestoreOwnedSnapshot(_ context.Context, uid string, s map[string]any, z, n string, minimum int64, check func() error) (map[string]any, error) {
	if err := v.VerifyOwnedSnapshot(context.Background(), uid, s); err != nil {
		return nil, err
	}
	if err := check(); err != nil {
		return nil, err
	}
	if !v.gone || minimum != 30 || !strings.HasPrefix(n, "home-restore-") {
		return nil, errComputerChanged
	}
	v.home = map[string]any{
		"name": n, "id": "717",
		"source":    "projects/project/zones/" + z + "/disks/" + n,
		"sizeGb":    float64(30),
		"zone":      z,
		"projectId": "project",
		"diskType":  "pd-balanced",
	}
	return v.home, nil
}

func (v *archivedUpgradeVM) PlaceAcrossZones(_ context.Context, zones []string, opts compute.VmCreateOpts, allow bool) (*compute.VmDescription, error) {
	if allow || len(zones) != 1 || opts.HomeDiskSizeGiB != 0 || opts.HomeDiskSource != v.home["source"] || opts.Metadata["gateway-id"] != v.id {
		return nil, errComputerChanged
	}
	v.writes++
	at := time.UnixMilli(100).UTC().Format(time.RFC3339Nano)
	v.state = compute.VmDescription{
		ID: "731", Name: opts.Name, Zone: zones[0], InternalIP: "10.1.1.3", Status: "RUNNING",
		LastStartTimestamp: at, CreationTimestamp: at, Metadata: opts.Metadata, Labels: opts.Labels,
		MachineType: opts.MachineType, ProvisioningModel: opts.ProvisioningModel,
		ServiceAccounts: []compute.ServiceAccount{{Email: opts.ServiceAccount, Scopes: []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}}},
		Disks: []compute.AttachedGuestDisk{
			{Source: "projects/project/zones/" + zones[0] + "/disks/boot", Boot: true, AutoDelete: true},
			{Source: textField(v.home, "source"), DeviceName: "octogee-home"},
		},
	}
	v.gone = false
	return &v.state, nil
}

func archivedBuilderPayload(repoPrefix, tag, digest, sha string) map[string]any {
	image := func(name string) map[string]any {
		return map[string]any{
			"imageRepository": repoPrefix + "/" + name,
			"imageTag":        tag + "@" + digest,
		}
	}
	payload := image("octogee-gateway")
	payload["profileImages"] = map[string]any{
		"isolated": image("octogee-gateway-builder"),
	}
	payload["gatewayEdgeImage"] = image("gateway-edge")
	payload["openclawSourceSha"] = sha
	return payload
}

func guestContainerChecks(repoPrefix, tag, digest string) []any {
	item := func(name, repo string) map[string]any {
		return map[string]any{
			"name":           name,
			"running":        true,
			"imageReference": repoPrefix + "/" + repo + ":" + tag + "@" + digest,
			"digests":        []any{repoPrefix + "/" + repo + "@" + digest},
		}
	}
	return []any{
		item("gateway", "octogee-gateway-builder"),
		item("gateway-edge", "gateway-edge"),
	}
}

func TestPostgresArchivedBuilderReleaseUpgradeEndToEnd(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("requires Helm")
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
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-archived-upgrade")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_fleet_arch_up_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() {
		_, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		check(err)
	}()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	const (
		legacyRepo  = "us-central1-docker.pkg.dev/octogee/octogee"
		runtimeRepo = "us-central1-docker.pkg.dev/octogee/octogee-gateway-runtime"
		legacyTag   = "7ac36ca-oc2026.12.19"
		runtimeTag  = "8144ec1-oc2026.12.25"
	)
	legacyDigest := "sha256:" + strings.Repeat("1", 64)
	runtimeDigest := "sha256:" + strings.Repeat("2", 64)
	legacySHA := strings.Repeat("a", 40)
	runtimeSHA := strings.Repeat("b", 40)

	legacyPayload := archivedBuilderPayload(legacyRepo, legacyTag, legacyDigest, legacySHA)
	runtimePayload := archivedBuilderPayload(runtimeRepo, runtimeTag, runtimeDigest, runtimeSHA)

	dir := t.TempDir()
	ca, values := filepath.Join(dir, "ca"), filepath.Join(dir, "values.yaml")
	check(os.WriteFile(ca, []byte("fixture"), 0600))
	check(os.WriteFile(values, []byte("gatewayEdge:\n  enabled: true\n  publicAppOrigins: [https://app.example.com]\n"), 0600))

	check(db.Config.PatchOrchestrator(ctx, map[string]any{
		"sizingProfiles": map[string]any{
			"small": map[string]any{
				"isolation":  "isolated",
				"sizingTier": "s",
				"computer": map[string]any{
					"runtime":           "gce-vm",
					"desktop":           "x11",
					"machineType":       "e2-standard-4",
					"provisioningModel": "STANDARD",
					"homeSizeGiB":       30,
					"bootDisk":          map[string]any{"type": "pd-balanced", "sizeGb": 40},
				},
			},
		},
	}, ""))

	runCase := func(t *testing.T, suffix string, parkedPayload, sharedPayload map[string]any, wantRelease int, wantImage string) {
		t.Helper()
		type rec = map[string]any
		uid, slug := "u-archup-"+suffix, "archup"+suffix
		id, from := "gw-archup-"+suffix, "shared-archup-"+suffix
		archiveOp := "archive-" + suffix
		now := int64(200)

		origDisk := rec{
			"id": "11", "projectId": "project", "zone": "zone", "name": "original-" + suffix,
			"source": "projects/project/zones/zone/disks/original-" + suffix, "sizeGb": float64(30), "diskType": "pd-balanced",
		}
		snap := rec{
			"projectId": "project", "name": "home-archive-" + archiveOp,
			"sourceDisk": origDisk["source"], "sourceDiskId": origDisk["id"], "id": "246", "sizeGb": 30,
		}
		vmSpec := rec{
			"zones": []any{"zone"}, "machineType": "e2-standard-4", "provisioningModel": "STANDARD",
			"diskSizeGb": 40, "bootDiskType": "pd-balanced", "homeDiskSizeGb": 30,
			"subnetwork": "fixture", "imageFamily": "family", "desktop": "x11", "serviceAccountEmail": "fixture",
		}

		check(db.Gateways.CreateRoot(ctx, rec{
			"gatewayId": from, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
			"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running",
			"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
		}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
			GatewayID: from, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
			Payload: sharedPayload, PayloadHash: helm.CanonicalFingerprint(sharedPayload),
		}))

		check(db.Gateways.CreateRoot(ctx, rec{
			"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture",
			"latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "paused",
			"configSchemaVersion": 1, "gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated",
			"sizingTier": "s", "sizingProfile": "small", "ownerUid": uid, "builderSlug": slug,
			"allocation": rec{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "lease-1", "generation": 1, "claimedByUid": uid},
		}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{
			GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture",
			Payload: parkedPayload, PayloadHash: helm.CanonicalFingerprint(parkedPayload),
		}))
		check(db.Gateways.PutVMRuntime(ctx, id, rec{
			"gatewayId": id, "builderIdentity": rec{"ownerUid": uid, "builderSlug": slug, "leaseId": "lease-1", "generation": 1},
		}))
		check(db.FleetRegistry.Create(ctx, rec{
			"gatewayId": id, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving",
			"helm": rec{}, "lastError": rec{}, "heartbeat": rec{}, "vmSpec": vmSpec,
		}))
		check(db.Journal.CreateOperation(ctx, rec{
			"id": archiveOp, "kind": "gateway-vm", "status": "succeeded", "createdAt": 10, "createdBy": "fixture",
			"gatewayId": id, "inputUid": uid, "steps": []any{},
			"input":  rec{"action": "archive", "uid": uid, "gatewayId": id},
			"output": rec{"zeroProvisionedDisks": true},
		}))

		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
		check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: rec{"name": "Arch"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
		check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
			GatewayID: from, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1,
		}))
		check(db.Users.Patch(ctx, uid, rec{
			"gateway":  rec{"gatewayId": from, "gatewayAssignedAt": 1},
			"openclaw": rec{"status": "complete"},
			"home": rec{
				"homeDisk": origDisk,
				"homeArchive": rec{
					"phase": "archived", "operationId": archiveOp, "gatewayId": id, "desktop": "x11",
					"snapshot": snap,
				},
				"homeMigration": rec{
					"phase":       "complete",
					"preparedFor": rec{"leaseId": "lease-2", "generation": 2, "sizingKey": "small"},
				},
			},
		}, nil))
		check(db.Users.SetActivationLease(ctx, uid, rec{
			"leaseId": "lease-2", "generation": 2, "status": "requested", "builderSlug": slug,
			"sourceGatewayId": from, "sourceAssignmentEpoch": 1, "entitlementTier": "small", "sizingTier": "s",
		}, platformstate.ActivationLeaseFence{HasLeaseID: true}))

		vm := &archivedUpgradeVM{
			firstVMFixture: &firstVMFixture{home: origDisk, retained: true},
			uid:            uid,
			id:             id,
			snapshot:       snap,
			gone:           true,
		}
		d := &deploymentReconciler{
			store:              db,
			k8s:                kube.NewClient("fixture", &vmChartTransport{}),
			vm:                 vm,
			chart:              "../../../../charts/octogee-gateway",
			chartFP:            strings.Repeat("1", 64),
			namespace:          "fixture",
			releaseEnvironment: "test",
			now:                func() time.Time { return time.UnixMilli(now) },
			env: map[string]string{
				"GATEWAY_VALUES_FILE":            values,
				"GATEWAY_VM_KUBERNETES_CA_PATH":  ca,
				"GATEWAY_VM_KUBERNETES_API_HOST": "10.0.0.2",
				"GATEWAY_COMPUTE_PROJECT_ID":     "project",
				"GATEWAY_VM_SPEC_JSON":           `{"desktop":"x11","serviceAccountEmail":"fixture","zones":["zone"],"imageFamily":"family","subnetwork":"fixture"}`,
			},
		}
		d.beforeWrite = d.checkWrite

		srv := adminapi.NewServer(adminapi.ServerDeps{
			Store:              db,
			InternalServiceKey: "fixture",
			Now:                func() time.Time { return time.UnixMilli(now) },
			ReadSizingKey:      func(context.Context, string) (string, error) { return "small", nil },
		})
		defer srv.Shutdown(context.Background())

		// 1. Allocate/wake the archived parked Builder.
		allocReq := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/isolated-gateway/allocate", strings.NewReader(fmt.Sprintf(
			`{"leaseId":"lease-2","generation":2,"sourceGatewayId":%q,"sourceAssignmentEpoch":1,"sizingKey":"small","sizingTier":"s"}`, from,
		)))
		allocReq.Header.Set("Content-Type", "application/json")
		allocReq.Header.Set("X-Internal-Service-Key", "fixture")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, allocReq)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"outcome":"resumed"`) {
			t.Fatalf("allocate failed: %d %s", w.Code, w.Body.String())
		}

		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		if root.DesiredRelease != wantRelease || root.LatestRelease != wantRelease {
			t.Fatalf("expected desired/latest release %d, got desired=%d latest=%d", wantRelease, root.DesiredRelease, root.LatestRelease)
		}
		if wantRelease > 1 && (root.LiveRelease == nil || *root.LiveRelease != 1) {
			t.Fatalf("upgraded archived gateway must keep liveRelease=1 until first boot proves release %d, got %v", wantRelease, root.LiveRelease)
		}

		// 2. Reconcile VM: firstBoot restores snapshot and creates GCE VM with the desired runtime image.
		rt, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		check(d.observeVM(ctx, *root, rt))
		if vm.writes != 1 {
			t.Fatalf("expected 1 VM creation, got %d", vm.writes)
		}
		if got := vm.state.Metadata["gateway-image"]; got != wantImage {
			t.Fatalf("new VM booted wrong gateway-image metadata: got %q, want %q", got, wantImage)
		}
		owner, err := db.Users.Get(ctx, uid)
		check(err)
		if owner.Home.HomeArchive["phase"] != "restored" || owner.Home.HomeArchive["restoredInstanceId"] != "731" || owner.Home.HomeDisk["id"] != "717" {
			t.Fatalf("archived home not restored cleanly: archive=%+v disk=%+v", owner.Home.HomeArchive, owner.Home.HomeDisk)
		}

		activationID := fmt.Sprintf("builder-activate-%s-g2", id)
		migrationID := "mig-" + activationID
		move := adminapi.PlacementMove{
			UID: uid, Slug: slug, From: from, To: id, ID: activationID, Source: "builder-activation-lease",
		}

		if wantRelease > 1 {
			// 3. Before guest reports the new release, observeVM must wait for first guest boot proof
			//    and activation migration enqueue must be refused because LiveRelease != DesiredRelease.
			rt, err = db.FleetRegistry.Get(ctx, id)
			check(err)
			if err := d.observeVM(ctx, *root, rt); err == nil || !strings.Contains(err.Error(), "waiting for first guest boot proof") {
				t.Fatalf("expected waiting for first guest boot proof, got %v", err)
			}
			if _, err := move.Enqueue(ctx, db, now, false); err == nil {
				t.Fatal("activation move enqueued before upgraded archived builder admitted its release")
			}

			// Reporting stale legacy images must still not admit release 2.
			check(db.FleetRegistry.Patch(ctx, id, rec{
				"vmImages": rec{"instanceId": "731", "observedAt": now, "containers": guestContainerChecks(legacyRepo, legacyTag, legacyDigest)},
				"heartbeat": rec{
					"status": "booting", "startedAt": now, "lastHeartbeatAt": now, "mountedCustomers": []any{},
					"configuredBuilder": rec{"state": "claimed", "generation": 2},
					"openclawProcess":   rec{"state": "held"},
				},
			}, nil))
			rt, err = db.FleetRegistry.Get(ctx, id)
			check(err)
			if err := d.observeVM(ctx, *root, rt); err == nil || !strings.Contains(err.Error(), "waiting for first guest boot proof") {
				t.Fatalf("stale legacy images admitted release 2: %v", err)
			}
		}

		// 4. Guest reports the target runtime images and held prelaunch heartbeat.
		now = 210
		check(db.FleetRegistry.Patch(ctx, id, rec{
			"vmImages":             rec{"instanceId": "731", "observedAt": now, "containers": guestContainerChecks(runtimeRepo, runtimeTag, runtimeDigest)},
			"openclawHealthyBuild": runtimeSHA,
			"heartbeat": rec{
				"status": "booting", "startedAt": now, "lastHeartbeatAt": now, "mountedCustomers": []any{},
				"configuredBuilder": rec{"state": "claimed", "generation": 2},
				"openclawProcess":   rec{"state": "held"},
			},
		}, nil))
		if wantRelease > 1 {
			root, err = db.Gateways.GetRoot(ctx, id)
			check(err)
			rt, err = db.FleetRegistry.Get(ctx, id)
			check(err)
			check(d.observeVM(ctx, *root, rt))
		}

		root, err = db.Gateways.GetRoot(ctx, id)
		check(err)
		rt, err = db.FleetRegistry.Get(ctx, id)
		check(err)
		if root.LiveRelease == nil || *root.LiveRelease != wantRelease || rt.Release != wantRelease || rt.Lifecycle != "serving" {
			t.Fatalf("upgraded archived builder was not admitted: live=%v desired=%d rt.Release=%d lifecycle=%s", root.LiveRelease, root.DesiredRelease, rt.Release, rt.Lifecycle)
		}

		// 5. Activation checks: isolatedEndpoint, SameGuestImages (controller/move.go:648), and PlacementMove admission all pass.
		pod, err := d.isolatedEndpoint(ctx, *root, true, migrationID)
		check(err)
		wantGatewayRef := runtimeRepo + "/octogee-gateway-builder@" + runtimeDigest
		wantEdgeRef := runtimeRepo + "/gateway-edge@" + runtimeDigest
		if pod.ObservedGatewayImage != wantGatewayRef || pod.ObservedEdgeImage != wantEdgeRef {
			t.Fatalf("unexpected isolatedEndpoint images: gw=%s edge=%s", pod.ObservedGatewayImage, pod.ObservedEdgeImage)
		}
		sharedRel, err := db.Gateways.GetRelease(ctx, from, 1)
		check(err)
		isoRel, err := db.Gateways.GetRelease(ctx, id, root.DesiredRelease)
		check(err)
		if !adminapi.SameGuestImages(sharedRel.Payload, isoRel.Payload) {
			rawS, _ := json.Marshal(sharedRel.Payload)
			rawI, _ := json.Marshal(isoRel.Payload)
			t.Fatalf("isolated release still differs from shared guest family: shared=%s isolated=%s", rawS, rawI)
		}
		if _, err := move.Enqueue(ctx, db, now, false); err != nil {
			t.Fatalf("activation move admission failed after archived release upgrade: %v", err)
		}
	}

	t.Run("stale legacy archived builder upgrades on wake and passes activation", func(t *testing.T) {
		runCase(t, "stale", legacyPayload, runtimePayload, 2, runtimeRepo+"/octogee-gateway-builder:"+runtimeTag+"@"+runtimeDigest)
	})

	t.Run("already matching archived builder stays unchanged and passes activation", func(t *testing.T) {
		runCase(t, "match", runtimePayload, runtimePayload, 1, runtimeRepo+"/octogee-gateway-builder:"+runtimeTag+"@"+runtimeDigest)
	})
}
