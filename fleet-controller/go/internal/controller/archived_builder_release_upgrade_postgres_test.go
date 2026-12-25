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
	uid, id         string
	vmID, diskID    string
	snapshot        map[string]any
	gone            bool
	starts, stops   int
	publishedImages []string
}

func (v *archivedUpgradeVM) Get(context.Context, string, string) (*compute.VmDescription, error) {
	if v.gone {
		return nil, nil
	}
	return &v.state, nil
}

func (v *archivedUpgradeVM) Stop(_ context.Context, zone, name string) error {
	if v.gone || zone != v.state.Zone || name != v.state.Name {
		return errComputerChanged
	}
	v.stops++
	v.state.Status = "TERMINATED"
	return nil
}

func (v *archivedUpgradeVM) Start(_ context.Context, zone, name string) error {
	if v.gone || zone != v.state.Zone || name != v.state.Name {
		return errComputerChanged
	}
	v.starts++
	v.state.Status = "RUNNING"
	v.state.LastStartTimestamp = time.UnixMilli(250).UTC().Format(time.RFC3339Nano)
	return nil
}

func (v *archivedUpgradeVM) PublishGuestImage(_ context.Context, vm compute.VmDescription, gatewayID, ownerUID, image string) error {
	if v.gone || vm.ID != v.state.ID || gatewayID != v.id || ownerUID != v.uid {
		return errComputerChanged
	}
	v.state.Metadata["gateway-image"] = image
	v.publishedImages = append(v.publishedImages, image)
	return nil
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
		"name": n, "id": v.diskID,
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
		ID: v.vmID, Name: opts.Name, Zone: zones[0], InternalIP: "10.1.1.3", Status: "RUNNING",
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

	runCase := func(t *testing.T, suffix, vmID, diskID string, parkedPayload, sharedPayload map[string]any, wantRelease int, wantImage string) {
		t.Helper()
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		type rec = map[string]any
		uid, slug := "u-archup-"+suffix, "archup"+suffix
		id, from := "gw-archup-"+suffix, "shared-archup"+suffix
		archiveOp := "archive-" + suffix
		now := int64(200)

		origDisk := rec{
			"id": "11" + vmID, "projectId": "project", "zone": "zone", "name": "original-" + suffix,
			"source": "projects/project/zones/zone/disks/original-" + suffix, "sizeGb": float64(30), "diskType": "pd-balanced",
		}
		snap := rec{
			"projectId": "project", "name": "home-archive-" + archiveOp,
			"sourceDisk": origDisk["source"], "sourceDiskId": origDisk["id"], "id": "246" + vmID, "sizeGb": 30,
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
			vmID:           vmID,
			diskID:         diskID,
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
		if owner.Home.HomeArchive["phase"] != "restored" || owner.Home.HomeArchive["restoredInstanceId"] != vmID || owner.Home.HomeDisk["id"] != diskID {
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
				"vmImages": rec{"instanceId": vmID, "observedAt": now, "containers": guestContainerChecks(legacyRepo, legacyTag, legacyDigest)},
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
			"vmImages":             rec{"instanceId": vmID, "observedAt": now, "containers": guestContainerChecks(runtimeRepo, runtimeTag, runtimeDigest)},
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
		runCase(t, "stale", "731", "717", legacyPayload, runtimePayload, 2, runtimeRepo+"/octogee-gateway-builder:"+runtimeTag+"@"+runtimeDigest)
	})

	t.Run("already matching archived builder stays unchanged and passes activation", func(t *testing.T) {
		runCase(t, "match", "732", "718", runtimePayload, runtimePayload, 1, runtimeRepo+"/octogee-gateway-builder:"+runtimeTag+"@"+runtimeDigest)
	})

	t.Run("failed activation after restored VM creation recovers on next generation", func(t *testing.T) {
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		type rec = map[string]any
		const (
			uid, slug = "u-archup-rec", "archuprec"
			id, from  = "gw-archup-rec", "shared-archuprec"
			vmID      = "733"
			diskID    = "719"
			archiveOp = "archive-rec"
			v3Tag     = "9255fd2-oc2026.12.26"
		)
		v3Digest := "sha256:" + strings.Repeat("3", 64)
		v3SHA := strings.Repeat("c", 40)
		runtimeV3Payload := archivedBuilderPayload(runtimeRepo, v3Tag, v3Digest, v3SHA)

		now := int64(200)
		origDisk := rec{
			"id": "11", "projectId": "project", "zone": "zone", "name": "original-rec",
			"source": "projects/project/zones/zone/disks/original-rec", "sizeGb": float64(30), "diskType": "pd-balanced",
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
			Payload: runtimePayload, PayloadHash: helm.CanonicalFingerprint(runtimePayload),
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
			Payload: legacyPayload, PayloadHash: helm.CanonicalFingerprint(legacyPayload),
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
		check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: rec{"name": "Rec"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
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
			vmID:           vmID,
			diskID:         diskID,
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

		alloc := func(lease string, gen int) {
			t.Helper()
			req := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/isolated-gateway/allocate", strings.NewReader(fmt.Sprintf(
				`{"leaseId":%q,"generation":%d,"sourceGatewayId":%q,"sourceAssignmentEpoch":1,"sizingKey":"small","sizingTier":"s"}`, lease, gen, from,
			)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Internal-Service-Key", "fixture")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"outcome":"resumed"`) {
				t.Fatalf("allocate %s g%d failed: %d %s", lease, gen, w.Code, w.Body.String())
			}
		}

		// 1. Lease 2 appends release 2 and firstBoot creates VM 731 (homeArchive phase -> restored), but activation fails before admission.
		alloc("lease-2", 2)
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		rt, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		check(d.observeVM(ctx, *root, rt))
		if vm.writes != 1 {
			t.Fatalf("expected 1 VM creation, got %d", vm.writes)
		}

		// Pause gateway (leaving VM RUNNING with replicas=1, just as recover-unreachable does) and let observeVM park it.
		check(db.Gateways.PatchRoot(ctx, id, rec{"desiredStatus": "paused"}, nil))
		check(db.Users.CreatePlacementReceipt(ctx, uid, rec{
			"leaseId": "lease-2", "generation": 2, "kind": "activation-failed", "at": 210,
			"builderSlug": slug, "cause": "activity", "sizingTier": "s", "entitlementTier": "small",
			"gatewayId": id, "sharedGatewayId": from, "requestedAt": 200, "wakeDurationMs": 10,
			"operatorTerminated": false,
		}))

		// An active operation targeting the gateway must block parking the un-admitted VM.
		check(db.Journal.CreateOperation(ctx, rec{
			"id": "pending-op-" + id, "kind": "prewarm-gateway", "status": "pending", "createdAt": 211, "createdBy": "fixture",
			"gatewayId": id, "inputUid": uid, "steps": []any{}, "input": rec{"gatewayId": id, "uid": uid},
		}))
		root, err = db.Gateways.GetRoot(ctx, id)
		check(err)
		rt, err = db.FleetRegistry.Get(ctx, id)
		check(err)
		if err := d.observeVM(ctx, *root, rt); err == nil || vm.stops != 0 {
			t.Fatalf("expected active operation to block parking un-admitted archived VM: err=%v stops=%d", err, vm.stops)
		}
		check(db.Journal.PatchOperation(ctx, "pending-op-"+id, rec{"status": "failed", "completedAt": 212, "error": "fixture"}, nil))

		// A transient store error during verifiedDisposal must propagate rather than collapse into a domain refusal.
		_, err = pool.Exec(ctx, "ALTER TABLE "+schema+".operations RENAME TO operations_hidden")
		check(err)
		root, err = db.Gateways.GetRoot(ctx, id)
		check(err)
		rt, err = db.FleetRegistry.Get(ctx, id)
		check(err)
		storeErr := d.observeVM(ctx, *root, rt)
		_, restoreErr := pool.Exec(ctx, "ALTER TABLE "+schema+".operations_hidden RENAME TO operations")
		check(restoreErr)
		if storeErr == nil || strings.Contains(storeErr.Error(), "assigned VM parking authority changed") || vm.stops != 0 {
			t.Fatalf("expected disposal store error to propagate during park, got err=%v stops=%d", storeErr, vm.stops)
		}

		// Once clear, observeVM parks the running un-admitted VM cleanly via parkUnassignedPausedVM.
		root, err = db.Gateways.GetRoot(ctx, id)
		check(err)
		rt, err = db.FleetRegistry.Get(ctx, id)
		check(err)
		check(d.observeVM(ctx, *root, rt))
		rt, err = db.FleetRegistry.Get(ctx, id)
		check(err)
		if vm.stops != 1 || vm.state.Status != "TERMINATED" || rt.VM["status"] != "TERMINATED" || rt.VM["stopReason"] != "operator" || number(rt.VMInstance["replicas"]) != 0 {
			t.Fatalf("observeVM did not park un-admitted archived VM: stops=%d vm=%+v rt.VM=%+v rt.VMInstance=%+v", vm.stops, vm.state.Status, rt.VM, rt.VMInstance)
		}

		// A transient store error during steady-state paused disposal verification must propagate instead of falling through to convergeVMRelease.
		_, err = pool.Exec(ctx, "ALTER TABLE "+schema+".operations RENAME TO operations_hidden")
		check(err)
		steadyErr := d.observeVM(ctx, *root, rt)
		_, restoreErr = pool.Exec(ctx, "ALTER TABLE "+schema+".operations_hidden RENAME TO operations")
		check(restoreErr)
		if steadyErr == nil || strings.Contains(steadyErr.Error(), "VM release waiting for an active owned runtime") {
			t.Fatalf("expected steady-state paused disposal store error to propagate, got err=%v", steadyErr)
		}

		// Subsequent steady-state observeVM while still paused must succeed cleanly without looping into convergeVMRelease.
		check(d.observeVM(ctx, *root, rt))
		if vm.stops != 1 {
			t.Fatalf("steady-state paused observeVM unexpectedly stopped VM again: stops=%d", vm.stops)
		}

		// Retirement dry-run now succeeds because the paused un-admitted VM is stopped.
		retireReq := httptest.NewRequest("POST", "/api/admin/isolated-gateways/"+id+"/retire-owned?dryRun=true", strings.NewReader(fmt.Sprintf(
			`{"ownerUid":%q,"leaseId":"lease-2","generation":2,"reason":"provisioning-timeout"}`, uid,
		)))
		retireReq.Header.Set("Content-Type", "application/json")
		retireReq.Header.Set("X-Internal-Service-Key", "fixture")
		retireW := httptest.NewRecorder()
		srv.Handler().ServeHTTP(retireW, retireReq)
		if retireW.Code != 200 {
			t.Fatalf("retire-owned dryRun failed after parking un-admitted archived VM: %d %s", retireW.Code, retireW.Body.String())
		}

		// Roll Shared to v3 before generation 3 wakes onto the parked restored VM.
		_, err = db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{
			GatewayID: from, ExpectedLatestRelease: 1, CreatedAt: 220, CreatedBy: "fixture",
			Payload: runtimeV3Payload, PayloadHash: helm.CanonicalFingerprint(runtimeV3Payload),
			Activate: true, UpdatedBy: "fixture",
		})
		check(err)
		check(db.Gateways.PatchRoot(ctx, from, rec{"liveRelease": 2}, nil))
		check(db.Users.Patch(ctx, uid, rec{"home": rec{
			"homeMigration": rec{"phase": "complete", "preparedFor": rec{"leaseId": "lease-3", "generation": 3, "sizingKey": "small"}},
		}}, nil))
		check(db.Users.SetActivationLease(ctx, uid, rec{
			"leaseId": "lease-3", "generation": 3, "status": "requested", "builderSlug": slug,
			"sourceGatewayId": from, "sourceAssignmentEpoch": 1, "entitlementTier": "small", "sizingTier": "s",
		}, platformstate.ActivationLeaseFence{Statuses: []string{"provisioning"}}))

		// 2. Lease 3 allocates cleanly onto the same restored VM, appending release 3.
		now = 240
		alloc("lease-3", 3)
		// Idempotent replay of lease 3 must also succeed.
		alloc("lease-3", 3)
		root, err = db.Gateways.GetRoot(ctx, id)
		check(err)
		if root.DesiredRelease != 3 || root.LatestRelease != 3 || root.LiveRelease == nil || *root.LiveRelease != 1 {
			t.Fatalf("expected desired/latest=3 live=1 after restored-upgrade retry, got %+v", root)
		}

		// 3. First observeVM starts the stopped VM, updates gateway-image metadata to v3, and restages VMRuntime for lease 3 / release 3.
		rt, err = db.FleetRegistry.Get(ctx, id)
		check(err)
		if err := d.observeVM(ctx, *root, rt); err == nil || !strings.Contains(err.Error(), "waiting for first guest boot proof") {
			t.Fatalf("expected waiting for first guest boot proof after restaging, got %v", err)
		}
		wantV3Ref := runtimeRepo + "/octogee-gateway-builder@" + v3Digest
		if vm.starts != 1 || vm.writes != 1 || len(vm.publishedImages) != 1 || vm.publishedImages[0] != wantV3Ref {
			t.Fatalf("expected restored VM restart + metadata publish without recreating VM: starts=%d writes=%d published=%v", vm.starts, vm.writes, vm.publishedImages)
		}

		// 4. Guest reports v3 images + held prelaunch for generation 3 -> observeVM admits release 3.
		now = 260
		check(db.FleetRegistry.Patch(ctx, id, rec{
			"vmImages":             rec{"instanceId": vmID, "observedAt": now, "containers": guestContainerChecks(runtimeRepo, v3Tag, v3Digest)},
			"openclawHealthyBuild": v3SHA,
			"heartbeat": rec{
				"status": "booting", "startedAt": now, "lastHeartbeatAt": now, "mountedCustomers": []any{},
				"configuredBuilder": rec{"state": "claimed", "generation": 3},
				"openclawProcess":   rec{"state": "held"},
			},
		}, nil))
		root, err = db.Gateways.GetRoot(ctx, id)
		check(err)
		rt, err = db.FleetRegistry.Get(ctx, id)
		check(err)
		check(d.observeVM(ctx, *root, rt))

		root, err = db.Gateways.GetRoot(ctx, id)
		check(err)
		rt, err = db.FleetRegistry.Get(ctx, id)
		check(err)
		if root.LiveRelease == nil || *root.LiveRelease != 3 || rt.Release != 3 || rt.Lifecycle != "serving" {
			t.Fatalf("restored-upgrade retry was not admitted: live=%v desired=%d rt.Release=%d lifecycle=%s", root.LiveRelease, root.DesiredRelease, rt.Release, rt.Lifecycle)
		}

		// 5. Activation checks pass for generation 3.
		activationID := fmt.Sprintf("builder-activate-%s-g3", id)
		pod, err := d.isolatedEndpoint(ctx, *root, true, "mig-"+activationID)
		check(err)
		if pod.ObservedGatewayImage != wantV3Ref || pod.ObservedEdgeImage != runtimeRepo+"/gateway-edge@"+v3Digest {
			t.Fatalf("unexpected isolatedEndpoint images after restored-upgrade recovery: %+v", pod)
		}
		move := adminapi.PlacementMove{
			UID: uid, Slug: slug, From: from, To: id, ID: activationID, Source: "builder-activation-lease",
		}
		if _, err := move.Enqueue(ctx, db, now, false); err != nil {
			t.Fatalf("activation move admission failed after restored-upgrade recovery: %v", err)
		}
	})
}
