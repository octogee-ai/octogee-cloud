package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

var testVMTurnPrivateKeyPEM = func() string {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}()

type vmChartTransport struct{ mockKubeTransport }

func (m *vmChartTransport) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	if req.Method != "GET" {
		return nil, context.Canceled
	}
	if strings.Contains(req.Path, "/services/") {
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"status":{"loadBalancer":{"ingress":[{"ip":"10.0.0.1"}]}}}`)}, nil
	}
	if strings.Contains(req.Path, "/secrets/") {
		secName := req.Path[strings.LastIndex(req.Path, "/")+1:]
		gwID := "gw-alice"
		if id, ok := strings.CutPrefix(secName, "gateway-turn-capability-"); ok && id != "" {
			gwID = id
		}
		encoded := base64.StdEncoding.EncodeToString([]byte("fixture"))
		privEnc := base64.StdEncoding.EncodeToString([]byte(testVMTurnPrivateKeyPEM))
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"metadata":{"labels":{"octogee.io/gateway-id":"` + gwID + `"}},"data":{"token":"` + encoded + `","agent-store-dsn":"` + encoded + `","public-key":"` + encoded + `","private-key":"` + privEnc + `"}}`)}, nil
	}
	return nil, context.Canceled
}

type publishGateVM struct {
	warmVM
	publishErr error
}

func (v *publishGateVM) PublishGuestImage(ctx context.Context, expected compute.VmDescription, gateway, owner, image string) error {
	if v.publishErr != nil {
		return v.publishErr
	}
	return v.warmVM.PublishGuestImage(ctx, expected, gateway, owner, image)
}

func verifyPostgresVMRelease(t *testing.T, db *platformstate.Store, cold bool) {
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
	dir := t.TempDir()
	ca, values := filepath.Join(dir, "ca"), filepath.Join(dir, "values.yaml")
	check(os.WriteFile(ca, []byte("fixture"), 0600))
	check(os.WriteFile(values, []byte("gatewayEdge:\n  enabled: true\n  publicAppOrigins: [https://app.example.com]\n"), 0600))
	id, uid, slug := "gw-alice", "u-alice", "alice"
	a := map[string]any{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": "lease", "generation": 3, "claimedByUid": uid}
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 2, "desiredRelease": 2, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated", "sizingTier": "s", "sizingProfile": "retained", "ownerUid": uid, "builderSlug": slug, "allocation": a}))
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: int64(1)}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Alice"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "seed"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}); err != nil {
			return err
		}
		return tx.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": id, "gatewayAssignedAt": 1}}, nil)
	}))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "lease", "generation": 3, "targetGatewayId": id, "status": "active"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	digest := "sha256:" + strings.Repeat("1", 64)
	tag := "aaaaaaa-oc2026.12.13@" + digest
	build := strings.Repeat("e", 40)
	image := func(name string) map[string]any {
		return map[string]any{"imageRepository": "registry/" + name, "imageTag": tag}
	}
	payload := image("octogee-gateway")
	payload["profileImages"] = map[string]any{"isolated": image("octogee-gateway-builder")}
	payload["gatewayEdgeImage"] = image("gateway-edge")
	payload["openclawSourceSha"] = build
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 2, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	check(db.Gateways.PutVMRuntime(ctx, id, map[string]any{"gatewayId": id, "builderIdentity": map[string]any{"ownerUid": uid, "builderSlug": slug, "leaseId": "lease", "generation": 3}}))
	staleImage := "legacy/octogee-gateway-builder@" + digest
	desiredImage := "registry/octogee-gateway-builder@" + digest
	vm := testVM{state: compute.VmDescription{ID: "123", Name: "name", Zone: "zone", InternalIP: "10.1.1.2", Status: "RUNNING", Metadata: map[string]string{"gateway-id": id, "octogee-owner-uid": uid, "gateway-image": staleImage}}}
	guest := &publishGateVM{warmVM: warmVM{testVM: vm}}
	check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": id, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": 100}, "vm": map[string]any{"instanceName": "name", "zone": "zone", "instanceId": "123", "internalIp": "10.1.1.2", "status": "RUNNING", "startedAt": 10}, "vmInstance": map[string]any{"replicas": 1, "ownerUid": uid, "builderSlug": slug}}))
	d := deploymentReconciler{store: db, k8s: kube.NewClient("fixture", &vmChartTransport{}), vm: guest, chart: "../../../../charts/octogee-gateway", chartFP: strings.Repeat("1", 64), namespace: "fixture", now: func() time.Time { return time.UnixMilli(200) }, env: map[string]string{"GATEWAY_VALUES_FILE": values, "GATEWAY_VM_KUBERNETES_CA_PATH": ca, "GATEWAY_VM_KUBERNETES_API_HOST": "10.0.0.2", "GATEWAY_COMPUTE_PROJECT_ID": "project", "GATEWAY_VM_SPEC_JSON": `{"desktop":"omarchy","serviceAccountEmail":"fixture","zones":["zone"],"imageFamily":"family","subnetwork":"fixture"}`}}
	root, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	check(d.convergeVMRelease(ctx, *root, &guest.state))
	bundle, revision, err := db.Gateways.GetVMRuntime(ctx, id)
	check(err)
	if bundle["imageTag"] != tag {
		t.Fatal("bundle not published")
	}
	if len(guest.events) != 0 || guest.state.Metadata["gateway-image"] != staleImage {
		t.Fatalf("published guest image before verification: events=%v image=%q", guest.events, guest.state.Metadata["gateway-image"])
	}
	if err := d.convergeVMRelease(ctx, *root, &guest.state); err == nil {
		t.Fatal("guest evidence missing")
	}
	if len(guest.events) != 0 || guest.state.Metadata["gateway-image"] != staleImage {
		t.Fatalf("published guest image without vmImages: events=%v image=%q", guest.events, guest.state.Metadata["gateway-image"])
	}
	_, again, err := db.Gateways.GetVMRuntime(ctx, id)
	check(err)
	if again != revision {
		t.Fatal("bundle repeatedly rewritten")
	}
	container := func(name, repo string) map[string]any {
		return map[string]any{"name": name, "running": true, "imageReference": "registry/" + repo + ":" + tag, "digests": []any{"registry/" + repo + "@" + digest}}
	}
	checks := []any{container("gateway", "octogee-gateway-builder"), container("gateway-edge", "gateway-edge")}
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmImages": map[string]any{"instanceId": "123", "observedAt": 200, "containers": checks}, "openclawHealthyBuild": build}, nil))
	if err := d.convergeVMRelease(ctx, *root, &guest.state); err == nil {
		t.Fatal("stale heartbeat accepted")
	}
	if len(guest.events) != 0 || guest.state.Metadata["gateway-image"] != staleImage {
		t.Fatalf("published guest image with stale heartbeat: events=%v image=%q", guest.events, guest.state.Metadata["gateway-image"])
	}
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": 200}}, nil))
	check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"state": "quiescing"}, nil))
	if err := d.convergeVMRelease(ctx, *root, &guest.state); err == nil || len(guest.events) != 0 || guest.state.Metadata["gateway-image"] != staleImage {
		t.Fatalf("published guest image without serving authority: err=%v events=%v image=%q", err, guest.events, guest.state.Metadata["gateway-image"])
	}
	check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"state": "serving"}, nil))
	guest.publishErr = errors.New("metadata conflict")
	if err := d.convergeVMRelease(ctx, *root, &guest.state); err == nil || !strings.Contains(err.Error(), "metadata conflict") {
		t.Fatalf("expected publish error, got %v", err)
	}
	if afterErr, err := db.Gateways.GetRoot(ctx, id); err != nil || afterErr.LiveRelease == nil || *afterErr.LiveRelease != 1 {
		t.Fatalf("advanced liveRelease despite publish failure: err=%v live=%v", err, afterErr)
	}
	guest.publishErr = nil
	check(d.convergeVMRelease(ctx, *root, &guest.state))
	if strings.Join(guest.events, ",") != "publish" || guest.state.Metadata["gateway-image"] != desiredImage {
		t.Fatalf("serving rollout did not publish updated gateway-image: events=%v image=%q", guest.events, guest.state.Metadata["gateway-image"])
	}
	if beforeAdvance, err := db.Gateways.GetRoot(ctx, id); err != nil || beforeAdvance.LiveRelease == nil || *beforeAdvance.LiveRelease != 1 {
		t.Fatalf("advanced liveRelease before observing published gateway-image: err=%v live=%v", err, beforeAdvance)
	}
	check(d.convergeVMRelease(ctx, *root, &guest.state))
	if strings.Join(guest.events, ",") != "publish" {
		t.Fatalf("re-published matching gateway-image: events=%v", guest.events)
	}
	vm = guest.testVM
	d.vm = &vm
	after, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	rt, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	if after.LiveRelease == nil || *after.LiveRelease != 2 || rt.Release != 2 {
		t.Fatal("release did not advance")
	}
	if cold {
		testRetainedGuest(t, &d, payload, rt.VM, true)
		return
	}
	t.Run("OpenShell", func(t *testing.T) {
		// No gateway release change. A normal observation must stage opt-in and
		// withdrawal exactly once and leave unrelated VMs alone.
		t.Cleanup(func() {
			delete(d.env, builderOpenShellEnabledEnv)
			delete(d.env, builderOpenShellImageEnv)
			delete(d.env, builderOpenShellGatewaysEnv)
			if err := db.Gateways.PutVMRuntime(ctx, id, bundle); err != nil {
				t.Error(err)
			}
			if err := db.FleetRegistry.Patch(ctx, id, map[string]any{"vmInstance": rt.VMInstance}, nil); err != nil {
				t.Error(err)
			}
		})
		d.env[builderOpenShellEnabledEnv] = "true"
		d.env[builderOpenShellImageEnv] = "registry/sandbox@" + digest
		d.env[builderOpenShellGatewaysEnv] = id
		const qualified = "octogee-computer-0123456789abcdef01234567"
		d.env["OCTOGEE_BUILDER_OPENSHELL_RECEIPT_SHA256"] = strings.Repeat("a", 64)
		d.env["OCTOGEE_BUILDER_OPENSHELL_DESKTOP_IMAGE"] = qualified
		guest := &warmVM{testVM: vm, disks: compute.GuestDisks{BootImageName: "outdated", BootImageID: "77"}}
		d.vm = guest
		t.Cleanup(func() {
			d.vm = &vm
			delete(d.env, "OCTOGEE_BUILDER_OPENSHELL_RECEIPT_SHA256")
			delete(d.env, "OCTOGEE_BUILDER_OPENSHELL_DESKTOP_IMAGE")
		})
		if err := d.observeVM(ctx, *after, rt); err == nil {
			t.Fatal("canary installed on unqualified boot image")
		}
		guest.disks.BootImageName = qualified
		observe := func() (map[string]any, string) {
			t.Helper()
			current, err := db.FleetRegistry.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if err = d.observeVM(ctx, *after, current); err != nil {
				t.Fatal(err)
			}
			received, rev, err := db.Gateways.GetVMRuntime(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			return received, rev
		}
		enabled, rev := observe()
		if enabled["openshell"] == nil {
			t.Fatal("unchanged release skipped enable")
		}
		if _, again := observe(); again != rev {
			t.Fatal("no-op wrote runtime")
		}
		delete(d.env, builderOpenShellEnabledEnv)
		delete(d.env, builderOpenShellGatewaysEnv)
		delete(d.env, builderOpenShellImageEnv)
		disabled, rev := observe()
		if disabled["openshell"] != nil || disabled["openShellWithdrawal"] != true {
			t.Fatal("canary removal skipped withdrawal")
		}
		if _, again := observe(); again != rev {
			t.Fatal("withdrawal repeated")
		}
	})
	t.Run("preemption", func(t *testing.T) {
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		guest := vm
		d.vm = &guest
		defer func() { d.vm = &vm }()
		guest.state.Status = "TERMINATED"
		check(db.Journal.CreateOperation(ctx, map[string]any{"id": "pending-stop", "status": "pending", "kind": "gateway-vm", "createdAt": 150, "gatewayId": id, "input": map[string]any{"gatewayId": id, "action": "stop"}, "steps": []any{}}))
		if err := d.observeVM(ctx, *after, rt); err == nil || guest.writes != 0 {
			t.Fatal("operator stop superseded")
		}
		if stopped, err := db.FleetRegistry.Get(ctx, id); err != nil || stopped.VM["status"] != "TERMINATED" || stopped.VM["stopReason"] != nil {
			t.Fatal("refused restart hid the stopped guest", err, stopped.VM)
		}
		check(db.Journal.PatchOperation(ctx, "pending-stop", map[string]any{"status": "failed", "completedAt": 160}, nil))
		move := map[string]any{"id": "committed-move", "status": "running", "kind": "migrate-user", "createdAt": 150, "startedAt": 150, "cutoverCommittedAt": 155, "gatewayId": "shared-x", "inputUid": uid, "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": id, "toGatewayId": "shared-x"}, "steps": []any{}}
		check(db.Journal.CreateOperation(ctx, move))
		if err := d.observeVM(ctx, *after, rt); err == nil || guest.writes != 0 {
			t.Fatal("restarted a guest whose move already committed")
		}
		check(db.Journal.PatchOperation(ctx, "committed-move", map[string]any{"status": "failed", "completedAt": 160}, nil))
		move["id"], move["cutoverCommittedAt"] = "unreadable-move", nil
		check(db.Journal.CreateOperation(ctx, move))
		if err := d.observeVM(ctx, *after, rt); err == nil || guest.writes != 0 {
			t.Fatal("restarted a guest for a move whose state does not hold")
		}
		check(db.Journal.PatchOperation(ctx, "unreadable-move", map[string]any{"status": "failed", "completedAt": 160}, nil))
		check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"state": "quiescing"}, nil))
		if err := d.observeVM(ctx, *after, rt); err == nil || guest.writes != 0 {
			t.Fatal("restarted a quiescing owner with no move")
		}
		check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"state": "serving"}, nil))
		check(d.observeVM(ctx, *after, rt))
		live, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		if guest.writes != 1 || live.VM["status"] != "RUNNING" || live.VM["stopReason"] != nil {
			t.Fatal("failed to restart current VM")
		}
		check(d.observeVM(ctx, *after, live))
		if guest.writes != 1 {
			t.Fatal("repeated restart")
		}
	})
	t.Run("rebuild", func(t *testing.T) { testRebuild(t, &d, payload, checks) })
	t.Run("park-and-resume", func(t *testing.T) {
		disk := map[string]any{"id": "33", "source": "projects/project/zones/zone/disks/home", "sizeGb": 30}
		check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeDisk": disk}}, nil))
		guest := &warmVM{testVM: vm, disks: compute.GuestDisks{Home: disk, BootDiskID: "55", BootImageID: "77"}}
		d.vm = guest
		defer func() { d.vm = &vm }()
		observe := func() *platformstate.FleetRegistryRecord {
			current, err := db.Gateways.GetRoot(ctx, id)
			check(err)
			live, err := db.FleetRegistry.Get(ctx, id)
			check(err)
			check(d.observeVM(ctx, *current, live))
			live, err = db.FleetRegistry.Get(ctx, id)
			check(err)
			return live
		}
		// The controller advances independently of the ingress database clock.
		virtualNow := time.Now().UnixMilli()
		d.now = func() time.Time { return time.UnixMilli(virtualNow) }
		d.env["SLEEP_VM_GATEWAYS"] = id
		defer delete(d.env, "SLEEP_VM_GATEWAYS")
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		before, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		if err := d.observeVM(ctx, *root, before); err == nil {
			t.Fatal("idle serving VM did not require supervisor preparation")
		}
		hook := &idleVMHook{t: t, id: id, vm: guest}
		d.vmSleep = hook
		defer func() { d.vmSleep = nil }()
		t.Run("interleavings", func(t *testing.T) { verifyIdleVMInterleavings(t, &d, guest, root, &virtualNow) })
		root, err = db.Gateways.GetRoot(ctx, id)
		check(err)
		ageIdleVM(t, db, observe()) // Enroll the current VM for idle activity tracking.
		virtualNow += 1_000_000
		hook.busy = true
		if busy := observe(); busy.ParkUnsettled() || len(guest.events) != 0 {
			t.Fatal("interrupted busy Coach")
		}
		hook.busy = false
		virtualNow += 1_000_000
		begin := virtualNow
		checkpoint := observe()
		pauseAt := number(checkpoint.VMHome["parkRequestedAt"])
		if pauseAt == 0 || !checkpoint.ParkUnsettled() || hook.prepared != begin {
			t.Fatal("no durable pre-checkpoint sleep intent", checkpoint.VMHome)
		}
		checkpoint.VMHome["checkpointAcknowledgedAt"] = pauseAt
		checkpoint.VMHome["lastCheckpoint"] = map[string]any{"completedAt": pauseAt, "instanceId": guest.state.ID}
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmHome": checkpoint.VMHome}, nil))
		virtualNow += 100
		parked := observe()
		if parked.VM["status"] != "SUSPENDED" || !parked.ParkUnsettled() {
			t.Fatalf("idle suspend: %v %v", parked.VM, parked.VMHome)
		}
		if observe().VM["status"] != "SUSPENDED" {
			t.Fatal("spontaneously resumed an idle VM")
		}
		virtualNow += 500
		check(db.FleetRegistry.RequestIdleVMWake(ctx, id, virtualNow))
		observe()
		if guest.state.Status != "RUNNING" {
			t.Fatal("Mattermost post failed to wake the serving VM")
		}
		hook.fail = true
		pending, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		if err := d.observeVM(ctx, *root, pending); !errors.Is(err, errIdleVMWakeUnavailable) {
			t.Fatal("expected failed replay", err)
		}
		pending, err = db.FleetRegistry.Get(ctx, id)
		check(err)
		if !pending.ParkUnsettled() {
			t.Fatal("published before replay succeeded")
		}
		hook.fail = false
		virtualNow += 200
		owner, err := db.Users.Get(ctx, uid)
		check(err)
		replaced := maps.Clone(owner.ActivationLease)
		replaced["generation"] = 4
		check(db.Users.SetActivationLease(ctx, uid, replaced, platformstate.ActivationLeaseFence{}))
		if err := d.observeVM(ctx, *root, pending); !errors.Is(err, errIdleVMChanged) || hook.replays != 1 {
			t.Fatal("replayed after ownership generation changed")
		}
		check(db.Users.SetActivationLease(ctx, uid, owner.ActivationLease, platformstate.ActivationLeaseFence{}))
		ready := observe()
		if ready.ParkUnsettled() || hook.replays != 2 || strings.Join(guest.events, ",") != "suspend,resume" {
			t.Fatalf("recovery failed: %v %v", ready.VMHome, guest.events)
		}
		observe()
		if err := d.observeVM(ctx, *root, pending); err == nil || hook.replays != 2 {
			t.Fatal("stale observation repeated completed replay")
		}
		guest.events = nil
		ageIdleVM(t, db, ready)
		virtualNow += 1_000_000
		if observe().VMHome["checkpointRequestedAt"] == nil {
			t.Fatal("missing repeat sleep checkpoint")
		}
		check(db.FleetRegistry.RequestIdleVMWake(ctx, id, virtualNow))
		if cancelled := observe(); cancelled.VMHome["checkpointRequestedAt"] != nil || !cancelled.ParkUnsettled() {
			t.Fatal("wake during checkpoint did not release VM writers")
		}
		if recovered := observe(); recovered.ParkUnsettled() || hook.replays != 3 || len(guest.events) != 0 {
			t.Fatal("wake during checkpoint should replay without suspending")
		}
		virtualNow += 500
		// An explicit operator pause must never auto-wake on a post.
		check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused"}, nil))
		observe()
		held := observe()
		at := number(held.VMHome["parkRequestedAt"])
		if at <= 0 || len(guest.events) > 0 {
			t.Fatal("parked before checkpoint")
		}
		// The VM agent holds both writers from the requested checkpoint
		// until the request disappears. The gateway cannot answer surge-ready.
		recovery := map[string]any{"observedAt": at + 1, "instanceId": "123", "ready": false, "freeBytes": int64(3 << 30), "retainedPoints": 1, "currentPointId": "boot-" + strings.Repeat("a", 32), "bundleVersion": "unavailable"}
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmBootRecovery": recovery}, nil))
		observe()
		if len(guest.events) != 0 {
			t.Fatal("held guest suspended without ACK")
		}
		held.VMHome["checkpointAcknowledgedAt"] = at
		held.VMHome["lastCheckpoint"] = map[string]any{"completedAt": at, "instanceId": "123"}
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmHome": held.VMHome}, nil))
		guest.disks.Home = map[string]any{"id": "34", "source": disk["source"]}
		blocked, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		pausing, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		if err := d.observeVM(ctx, *pausing, blocked); err == nil || len(guest.events) != 0 {
			t.Fatal("suspended with a replaced home")
		}
		guest.disks.Home = disk
		paused := observe()
		if paused.VM["status"] != "SUSPENDED" || number(paused.VMInstance["replicas"]) != 0 || paused.VMHome["parkRequestedAt"] != nil {
			t.Fatal("VM parking incomplete")
		}
		check(db.FleetRegistry.RequestIdleVMWake(ctx, id, virtualNow))
		if observe().VM["status"] != "SUSPENDED" {
			t.Fatal("operator pause cancelled by chat")
		}
		check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "running"}, nil))
		awake := observe()
		delete(d.env, "SLEEP_VM_GATEWAYS")
		d.now = func() time.Time { return time.UnixMilli(200) }
		if awake.VM["status"] != "RUNNING" || number(awake.VMInstance["replicas"]) != 1 || strings.Join(guest.events, ",") != "suspend,resume" {
			t.Fatal("VM not resumed", guest.events)
		}
		recovery["ready"], recovery["bundleVersion"] = true, "installed"
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmBootRecovery": recovery}, nil))
		// A cold restart can lose the process marker even though the same
		// owner is already serving. No activation migration will release it.
		check(db.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete"}}, nil))
		gate := signedResumeGate(t, id, slug, "octogee-gateway-"+id+"-vm-123", "aaaaaaa-oc2026.12.13", 3)
		d.surge = gate.client
		defer func() { d.surge = nil }()
		report := map[string]any{"status": "booting", "lastHeartbeatAt": 200, "startedAt": 100, "openclawProcess": map[string]any{"state": "held"}, "mountedCustomers": []string{slug}, "configuredBuilder": map[string]any{"state": "claimed", "generation": 3}}
		evidence := func(instance string, at int, containers []any) {
			check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": report, "vmImages": map[string]any{"instanceId": instance, "observedAt": at, "containers": containers}}, nil))
		}
		evidence("999", 200, checks)
		observe()
		evidence("123", 9, checks)
		observe()
		evidence("123", 200, []any{checks[0], container("gateway-edge", "other")})
		observe()
		evidence("123", 200, checks)
		check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"state": "quiescing"}, nil))
		observe()
		check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"state": "serving"}, nil))
		report["configuredBuilder"] = map[string]any{"state": "claimed", "generation": 2}
		evidence("123", 200, checks)
		observe()
		report["configuredBuilder"] = map[string]any{"state": "claimed", "generation": 3}
		report["openclawProcess"] = map[string]any{"state": "hydrated", "migrationId": "mig-inbound"}
		evidence("123", 200, checks)
		observe()
		report["openclawProcess"] = map[string]any{"state": "held"}
		evidence("123", 200, checks)
		if gate.holds != 0 || gate.releases != 0 {
			t.Fatal("accepted stale or migrating guest")
		}
		current, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		reject := func(holds int) {
			t.Helper()
			live, err := db.FleetRegistry.Get(ctx, id)
			check(err)
			if err := d.observeVM(ctx, *current, live); err == nil || gate.holds != holds || gate.releases != 0 {
				t.Fatalf("expected refusal after reservation %d, got %d/%d: %v", holds, gate.holds, gate.releases, err)
			}
		}
		gate.afterHold = func() { guest.state.ID = "456" }
		reject(1)
		guest.state.ID = "123"
		gate.afterHold = func() { evidence("999", 200, checks) }
		reject(2)
		evidence("123", 200, checks)
		gate.afterHold = func() { check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"epoch": 2}, nil)) }
		reject(3)
		check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"epoch": 1}, nil))
		fence := map[string]any{"operationId": "move-away", "gatewayId": id, "assignmentEpoch": 1}
		gate.afterHold = func() { check(db.Users.SetFence(ctx, uid, "restoreFence", fence, "absent")) }
		reject(4)
		check(db.Users.SetFence(ctx, uid, "restoreFence", platformstate.Clear, fence))
		gate.afterHold = func() { guest.state.LastStartTimestamp = "2026-12-14T00:00:00Z" }
		reject(5)
		guest.state.LastStartTimestamp = ""
		gate.afterHold = nil
		observe()
		observe()
		if gate.holds != 6 || gate.releases != 1 || strings.Join(guest.events, ",") != "suspend,resume" {
			t.Fatalf("resume changed guest or repeated release: %d/%d", gate.holds, gate.releases)
		}

	})
	t.Run("admission", func(t *testing.T) { testDetachedAdmission(t, &d, payload) })
	t.Run("prewarm", func(t *testing.T) { testRetainedGuest(t, &d, payload, rt.VM, false) })
	for _, slug := range []string{"echo", "retained", "spot", "spotimage", "spotpulse", "spotboth", "spotrecovery", "requested", "detached", "rearmed", "replaced", "interruption", "expired", "expiredimage", "operator"} {
		t.Run(slug, func(t *testing.T) { verifyFirstBoot(t, &d, payload, checks, slug) })
	}
}

type firstVMFixture struct {
	testVM
	home              map[string]any
	retained, changed bool
	verified          int
}

func (v *firstVMFixture) ReadFamilyImage(_ context.Context, project, family string) (*compute.BootImageConfig, error) {
	return &compute.BootImageConfig{Project: project, Family: family, Image: "sample", Status: "READY", ID: "101", HomeAdmission: true}, nil
}
func (v *firstVMFixture) VerifyDetachedOwnerHome(_ context.Context, home map[string]any, uid string) error {
	if !v.retained || home["id"] != v.home["id"] || uid != "u-retained" {
		return context.Canceled
	}
	v.verified++
	return nil
}
func (v *firstVMFixture) ReadImage(ctx context.Context, project, name string) (*compute.BootImageConfig, error) {
	image, err := v.ReadFamilyImage(ctx, project, "family")
	if v.changed {
		image.ID = "unexpected"
	}
	return image, err
}
func (v *firstVMFixture) List(context.Context, string, map[string]string) ([]compute.VmDescription, error) {
	if v.writes != 0 {
		return []compute.VmDescription{v.state}, nil
	}
	return nil, nil
}
func (v *firstVMFixture) VerifiedGuestDisks(context.Context, compute.VmDescription, string, string) (compute.GuestDisks, error) {
	return compute.GuestDisks{Home: v.home, BootImageID: "101", BootDiskID: "102"}, nil
}
func (v *firstVMFixture) PlaceAcrossZones(_ context.Context, zones []string, opts compute.VmCreateOpts, allow bool) (*compute.VmDescription, error) {
	if v.retained {
		if opts.HomeDiskSizeGiB != 0 || opts.HomeDiskSource != v.home["source"] || v.verified < 2 {
			return nil, context.Canceled
		}
	} else if opts.HomeDiskSizeGiB != 30 {
		return nil, context.Canceled
	}
	if allow || len(zones) != 1 || opts.BootImage != "projects/project/global/images/sample" || opts.Subnetwork != "fixture" || opts.Name != "octogee-computer-test-"+opts.Metadata["octogee-owner-uid"] || opts.Metadata["gateway-id"] != "gw-"+strings.TrimPrefix(opts.Metadata["octogee-owner-uid"], "u-") {
		return nil, context.Canceled
	}
	v.writes++
	at := time.UnixMilli(10).UTC().Format(time.RFC3339Nano)
	v.state = compute.VmDescription{ID: map[bool]string{true: "457", false: "456"}[v.retained], Name: opts.Name, Zone: zones[0], InternalIP: "10.1.1.3", Status: "RUNNING", LastStartTimestamp: at, CreationTimestamp: at, Metadata: opts.Metadata, Labels: opts.Labels, MachineType: opts.MachineType, ProvisioningModel: opts.ProvisioningModel, ServiceAccounts: []compute.ServiceAccount{{Email: opts.ServiceAccount, Scopes: []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}}}}
	if opts.ProvisioningModel == compute.ProvisioningSpot {
		v.state.ID = map[string]string{"gw-spot": "458", "gw-spotimage": "459", "gw-spotpulse": "460", "gw-spotboth": "461", "gw-spotrecovery": "462", "gw-requested": "463"}[opts.Metadata["gateway-id"]]
	}
	return &v.state, nil
}
func verifyFirstBoot(t *testing.T, d *deploymentReconciler, payload map[string]any, checks []any, slug string) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, db := t.Context(), d.store
	id, uid, from := "gw-"+slug, "u-"+slug, "shared-"+slug
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: int64(1)}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Echo"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": from, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}))
	check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": from, "gatewayAssignedAt": 1}}, nil))
	operator := slug == "operator"
	detached := operator || slug == "detached" || slug == "rearmed" || slug == "replaced" || slug == "interruption" || slug == "expired" || slug == "expiredimage"
	generation := 1
	if detached && !operator || slug == "requested" {
		generation = 3
	}
	lease := map[string]any{"leaseId": "lease", "generation": generation, "sourceGatewayId": from, "sourceAssignmentEpoch": 0, "targetGatewayId": id, "status": "provisioning", "provisionedAt": 1}
	spot, requested := strings.HasPrefix(slug, "spot"), slug == "requested"
	model, leaseID := "STANDARD", "lease"
	if requested {
		model = "SPOT"
	}
	if spot || operator {
		leaseID = "operator-" + slug
		if spot {
			model = "SPOT"
		}
		check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "previous", "generation": 1, "status": "parked"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
		check(db.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"managedBy": "operator"}}, nil))
	} else {
		check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	}
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": uid, "builderSlug": slug, "sizingTier": "s", "sizingProfile": "small", "allocation": map[string]any{"kind": "disposable-builder", "schemaVersion": 1, "leaseId": leaseID, "generation": generation, "claimedByUid": uid}}))
	check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
	fields := initialRegistry(id, 1)
	fields["runtime"] = "gce-vm"
	fields["vmSpec"] = map[string]any{"zones": []string{"zone"}, "machineType": "e2-standard-4", "provisioningModel": model, "diskSizeGb": 40, "bootDiskType": "pd-balanced", "homeDiskSizeGb": 30, "subnetwork": "fixture", "imageFamily": "family", "desktop": "x11", "serviceAccountEmail": "fixture"}
	check(db.FleetRegistry.Create(ctx, fields))
	root, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	rt, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	machine := &firstVMFixture{home: map[string]any{"name": "octogee-computer-test-u-echo-home", "id": "11", "source": "projects/project/zones/zone/disks/octogee-computer-test-u-echo-home", "sizeGb": 30}}
	if slug == "retained" || detached {
		machine.retained = true
		machine.home = map[string]any{"id": "11", "projectId": "project", "zone": "zone", "name": "original", "source": "projects/project/zones/zone/disks/original", "sizeGb": float64(30)}
		home := map[string]any{"homeDisk": machine.home}
		if !operator {
			home["homeMigration"] = map[string]any{"phase": "complete", "preparedFor": map[string]any{"leaseId": "lease", "generation": generation, "sizingKey": "small"}}
		}
		check(db.Users.Patch(ctx, uid, map[string]any{"home": home}, nil))
	}
	if spot || requested {
		machine.home["name"] = computerName("test", uid) + "-home"
		machine.home["source"] = "projects/project/zones/zone/disks/" + textField(machine.home, "name")
	}
	d.vm = machine
	d.releaseEnvironment = "test"
	d.beforeWrite = d.checkWrite
	if err := d.observeVM(ctx, *root, rt); err == nil || machine.writes != 0 {
		t.Fatal("created a VM with stale source assignment")
	}
	if spot || operator {
		move := slug + "-move"
		defer func() {
			check(db.Journal.PatchOperation(ctx, move, map[string]any{"status": "failed", "completedAt": 201, "error": "end of test"}, nil))
		}()
		check(db.Journal.CreateOperation(ctx, map[string]any{"id": move, "kind": "migrate-user", "status": "pending", "createdBy": "fixture", "createdAt": 1, "steps": []any{}, "gatewayId": id, "inputUid": uid, "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": id, "source": "operator-isolated-gateway"}}))
	} else {
		lease["sourceAssignmentEpoch"] = 1
		check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{Statuses: []string{"provisioning"}}))
	}
	if detached {
		testDetachedBoot(t, d, *root, rt, machine)
		return
	}
	if machine.retained || spot {
		// A mismatched release pin cannot interfere with retained disk custody.
		d.env["OCTOGEE_FRESH_BUILDER_IMAGE"] = testBuilderPin("sha256:"+strings.Repeat("2", 64), "sha256:"+strings.Repeat("1", 64))
		defer delete(d.env, "OCTOGEE_FRESH_BUILDER_IMAGE")
		if spot {
			if err := d.observeVM(ctx, *root, rt); err == nil || !strings.Contains(err.Error(), "fresh Builder image") || machine.writes != 0 {
				t.Fatalf("unexpected fresh VM selection: %v, writes=%d", err, machine.writes)
			}
			delete(d.env, "OCTOGEE_FRESH_BUILDER_IMAGE")
		}
	}
	if machine.retained {
		machine.changed = true
		if err := d.observeVM(ctx, *root, rt); err == nil || machine.writes != 0 {
			t.Fatal("changed boot image selected")
		}
		machine.changed = false
	}
	check(d.observeVM(ctx, *root, rt))
	staged, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	user, err := db.Users.Get(ctx, uid)
	check(err)
	if user.Home.HomeDisk["id"] != "11" || staged.VM["instanceId"] != machine.state.ID || machine.retained && user.Home.HomeDisk["bootImage"] == nil || staged.Lifecycle != "provisioning" || staged.VMInstance["ownerUid"] != uid {
		t.Fatal("first boot did not persist the protected home and VM binding")
	}
	first := nestedMap(staged.VMInstance, "firstOperatorHome")
	if spot {
		if first["operationId"] != slug+"-move" || first["leaseId"] != leaseID || first["sourceGatewayId"] != from ||
			first["sourceEpoch"] != float64(1) || first["instanceId"] != machine.state.ID ||
			first["homeDiskId"] != "11" || first["homeDiskSource"] != machine.home["source"] || first["bootDiskId"] != "102" || first["bootImageId"] != "101" {
			t.Fatal("first operator VM did not bind the new home to the original move")
		}
	} else if first != nil {
		t.Fatal("issued a first operator receipt on a different boot path")
	}
	if err := d.observeVM(ctx, *root, staged); err == nil {
		t.Fatal("admitted VM before healthy boot")
	}
	if err := d.firstBoot(ctx, *root, rt); err == nil || machine.writes != 1 {
		t.Fatal("recreated a retained computer")
	}
	writes := 1
	if spot || requested {
		if slug == "spot" || requested {
			testInterruptedFirstBoot(t, d, *root, machine, requested)
		} else {
			original := d.now
			defer func() { d.now = original }()
			writes++ // Repeat preemption before admission.
			testPartialSpot(t, d, *root, machine, checks, payload["openclawSourceSha"])
		}
		writes++
		root, err = db.Gateways.GetRoot(ctx, id)
		check(err)
		staged, err = db.FleetRegistry.Get(ctx, id)
		check(err)
	}
	if !machine.retained {
		at := d.now().UnixMilli()
		for _, claimed := range []int{generation + 1, generation} {
			check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmImages": map[string]any{"instanceId": machine.state.ID, "observedAt": at, "containers": checks}, "heartbeat": map[string]any{"status": "booting", "lastHeartbeatAt": at, "startedAt": at, "mountedCustomers": []string{}, "openclawProcess": map[string]any{"state": "held"}, "configuredBuilder": map[string]any{"state": "claimed", "generation": claimed}}}, nil))
			if claimed != generation && d.observeVM(ctx, *root, staged) == nil {
				t.Fatal("held guest admitted under a different allocation")
			}
		}
	} else {
		check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vmImages": map[string]any{"instanceId": machine.state.ID, "observedAt": 200, "containers": checks}, "openclawHealthyBuild": payload["openclawSourceSha"], "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": 200}}, nil))
	}
	check(d.observeVM(ctx, *root, staged))
	live, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	running, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	if live.LiveRelease == nil || *live.LiveRelease != 1 || running.Release != 1 || running.Lifecycle != "serving" || machine.writes != writes {
		t.Fatal("VM never admitted")
	}
	if machine.retained {
		t.Run("archive", func(t *testing.T) { testArchivedGuest(t, d, machine) })
	}
}

type spotVerification struct {
	*firstVMFixture
	afterDisks func()
	startTime  string
}

func (s *spotVerification) VerifiedGuestDisks(ctx context.Context, vm compute.VmDescription, uid, id string) (compute.GuestDisks, error) {
	disks, err := s.firstVMFixture.VerifiedGuestDisks(ctx, vm, uid, id)
	if s.afterDisks != nil {
		s.afterDisks()
	}
	return disks, err
}
func testInterruptedFirstBoot(t *testing.T, d *deploymentReconciler, root platformstate.GatewayRoot, m *firstVMFixture, requested bool) {
	t.Helper()
	ctx, db, id := t.Context(), d.store, root.GatewayID
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	vm := &spotVerification{firstVMFixture: m, startTime: time.UnixMilli(100).UTC().Format(time.RFC3339Nano)}
	d.vm = vm
	defer func() { d.vm = m }()
	observe := func() error { rt, e := db.FleetRegistry.Get(ctx, id); check(e); return d.observeVM(ctx, root, rt) }
	reject := func(reason string) {
		t.Helper()
		if observe() == nil || m.writes != 1 {
			t.Fatalf("started unproven guest: %s", reason)
		}
	}
	desire := func(status string) {
		t.Helper()
		check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": status}, nil))
		current, e := db.Gateways.GetRoot(ctx, id)
		check(e)
		root = *current
	}
	if requested {
		desire("paused")
		reject("paused computer still running")
		desire("running")
	}
	m.state.Status = "TERMINATED"
	check(observe())
	rt, e := db.FleetRegistry.Get(ctx, id)
	check(e)
	if rt.VM["status"] != "TERMINATED" || m.writes != 1 {
		t.Fatal("did not record the interruption before restarting")
	}
	uid, slug := *root.OwnerUID, *root.BuilderSlug
	source := "shared-" + slug
	check(db.Gateways.PatchAssignment(ctx, source, uid, map[string]any{"state": "quiescing"}, nil))
	reject("source not serving")
	check(db.Gateways.PatchAssignment(ctx, source, uid, map[string]any{"state": "serving"}, nil))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: uid, Slug: slug, State: "serving", Source: "onboarding", Epoch: 2, CreatedAt: 1, UpdatedAt: 1}))
	reject("target occupied")
	check(db.Gateways.DeleteAssignment(ctx, id, uid, nil))
	vm.afterDisks = func() { check(db.Gateways.PatchAssignment(ctx, source, uid, map[string]any{"epoch": 2}, nil)) }
	reject("source epoch changed during verification")
	vm.afterDisks = nil
	check(db.Gateways.PatchAssignment(ctx, source, uid, map[string]any{"epoch": 1}, nil))
	m.state.ProvisioningModel = compute.ProvisioningStandard
	reject("not Spot")
	m.state.ProvisioningModel = compute.ProvisioningSpot
	m.home["id"] = "12"
	reject("wrong disk")
	m.home["id"] = "11"
	m.state.Labels["purpose"] = "other"
	reject("incorrect owner labels")
	m.state.Labels["purpose"] = "octogee-computer"
	instance := m.state.ID
	vm.afterDisks = func() { m.state.ID = "999" }
	reject("replacement during observation")
	m.state.ID, vm.afterDisks = instance, nil
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": map[string]any{"lastHeartbeatAt": 100}}, nil))
	reject("previous heartbeat")
	check(db.FleetRegistry.Patch(ctx, id, map[string]any{"heartbeat": initialRegistry(id, 1)["heartbeat"]}, nil))
	owner, e := db.Users.Get(ctx, uid)
	check(e)
	original := owner.ActivationLease
	request := func(fields map[string]any) {
		t.Helper()
		lease := maps.Clone(original)
		maps.Copy(lease, fields)
		check(db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{}))
	}
	refused := func(reason string) {
		t.Helper()
		if e := observe(); e == nil || !strings.Contains(e.Error(), reason) || strings.Contains(e.Error(), uid) || m.writes != 1 {
			t.Fatalf("refusal must name %q without the owner: %v", reason, e)
		}
	}
	if requested {
		for _, fields := range []map[string]any{
			{"status": "requested"},
			{"status": "activating"},
			{"status": "active"},
			{"status": "failed"},
			{"leaseId": "newer"},
			{"generation": 2},
			{"generation": 4},
			{"targetGatewayId": "gw-other"},
			{"sourceAssignmentEpoch": 2},
		} {
			request(fields)
			refused("activation changed")
		}
		desire("paused")
		refused("not eligible for restart")
		desire("running")
		request(map[string]any{"provisionedAt": 0})
		refused("computer request is too old")
		request(nil)
		now := d.now
		d.now = func() time.Time { return time.UnixMilli(1).Add(31 * time.Minute) }
		refused("computer request is too old")
		d.now = now
		vm.afterDisks = func() { request(map[string]any{"status": "failed"}) }
		refused("activation changed")
		vm.afterDisks = nil
		request(nil)
		check(db.Journal.CreateOperation(ctx, map[string]any{"id": slug + "-move", "kind": "migrate-user", "status": "pending", "createdBy": "fixture", "createdAt": 1, "steps": []any{}, "gatewayId": id, "inputUid": uid, "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": source, "toGatewayId": id, "source": "operator-isolated-gateway"}}))
		refused("conflicting operation")
		check(db.Journal.PatchOperation(ctx, slug+"-move", map[string]any{"status": "failed", "completedAt": 201, "error": "end of test"}, nil))
	} else {
		vm.afterDisks = func() {
			check(db.Journal.PatchOperation(ctx, "spot-move", map[string]any{"cancellationRequestedAt": int64(100)}, nil))
		}
		reject("cancel during proof")
		vm.afterDisks = nil
		check(db.Journal.PatchOperation(ctx, "spot-move", map[string]any{"cancellationRequestedAt": platformstate.Clear}, nil))
		for _, fields := range []map[string]any{
			{"status": "requested"},
			{"status": "provisioning", "targetGatewayId": id},
			{"status": "active", "targetGatewayId": "gw-other"},
			{"pendingDemand": map[string]any{"cause": "manual", "observedAt": 100, "eventKey": "wake"}},
		} {
			request(fields)
			refused("computer request is not settled")
		}
		request(nil)
	}
	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"computer": map[string]any{"gatewayId": "gw-other", "instanceId": "77"}}}, nil))
	refused("another computer is on file")
	check(db.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"computer": platformstate.Clear}}, nil))
	check(observe())
	if m.writes != 2 || m.state.Status != "RUNNING" {
		t.Fatal("terminated first boot did not restart exactly once")
	}
	if observe() == nil || m.writes != 2 {
		t.Fatal("retried running start or admitted before fresh proof")
	}
	live, e := db.Gateways.GetRoot(ctx, id)
	check(e)
	if live.LiveRelease != nil {
		t.Fatal("restart admitted the guest")
	}
	if !requested {
		op, e := db.Journal.GetOperation(ctx, "spot-move")
		check(e)
		if op.Status != "pending" || len(op.Steps) > 0 {
			t.Fatal("restart advanced authority")
		}
	}
}

func (v *spotVerification) Start(ctx context.Context, zone, name string) error {
	if err := v.firstVMFixture.Start(ctx, zone, name); err != nil {
		return err
	}
	v.state.LastStartTimestamp = v.startTime
	return nil
}

func testPartialSpot(t *testing.T, d *deploymentReconciler, root platformstate.GatewayRoot, m *firstVMFixture, checks []any, build any) {
	t.Helper()
	ctx, db, id := t.Context(), d.store, root.GatewayID
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	vm := &spotVerification{firstVMFixture: m}
	d.vm = vm
	defer func() { d.vm = m }()
	d.now = time.Now
	read := func() *platformstate.FleetRegistryRecord {
		rt, err := db.FleetRegistry.Get(ctx, id)
		check(err)
		return rt
	}
	observe := func() error { return d.observeVM(ctx, root, read()) }
	patch := func(fields map[string]any) { t.Helper(); check(db.FleetRegistry.Patch(ctx, id, fields, nil)) }
	image := func(at int64) {
		patch(map[string]any{"vmImages": map[string]any{"instanceId": m.state.ID, "containers": checks, "observedAt": at}})
	}
	deny := func(reason string) {
		t.Helper()
		if err := observe(); err == nil || m.writes != 1 {
			t.Fatalf("restarted despite %s: %v", reason, err)
		}
	}
	// With no assignment the stored mount list is empty even if the guest reports
	// customers. Exercise the real parser, assignment intersection and DB writer.
	reply := map[string]any{"status": "booting", "startedAt": time.Now().UnixMilli() - 1000, "customers": []string{}, "migratingIn": []string{},
		"configuredBuilder": map[string]any{"state": "claimed", "generation": 1}, "openclawProcess": map[string]any{"state": "held"}}
	deps := d.heartbeatDeps(nil)
	deps.FetchFleetState = func(_ context.Context, gateway string) (*heartbeat.GatewayFleetState, error) {
		if gateway != id {
			return nil, nil
		}
		raw, err := json.Marshal(reply)
		return heartbeat.ParseFleetStateResponse(raw), err
	}
	poller := heartbeat.NewPoller(deps)
	poll := func() {
		t.Helper()
		check(poller.PollOnce(ctx))
		if read().Heartbeat["status"] != "booting" {
			t.Fatal("no held heartbeat recorded")
		}
	}
	prior := time.Now().Add(-time.Minute)
	recovery := map[string]any{"instanceId": m.state.ID, "bundleVersion": "original", "ready": true, "observedAt": prior.UnixMilli(), "currentPointId": "boot-" + strings.Repeat("a", 32), "retainedPoints": 1, "freeBytes": int64(4 << 30)}
	if id == "gw-spotrecovery" {
		patch(map[string]any{"vmBootRecovery": recovery})
	}
	if id != "gw-spotpulse" && id != "gw-spotrecovery" {
		image(prior.UnixMilli())
	}
	if id != "gw-spotimage" && id != "gw-spotrecovery" {
		poll()
	}
	m.state.Status = "TERMINATED"
	check(observe()) // persist preemption
	if id == "gw-spotpulse" {
		// An older controller writes the filtered empty list even for an
		// occupied target. Its deep merge leaves new-only properties in place.
		d.now = func() time.Time { return time.Now().Add(250 * time.Millisecond) }
		h := read().Heartbeat
		h["lastHeartbeatAt"] = number(h["lastHeartbeatAt"]) + 1
		h["coachObservedAt"] = h["lastHeartbeatAt"]
		h["coachGeneration"] = ""
		patch(map[string]any{"heartbeat": h})
		deny("filtered heartbeat from an older poller")
		poll()
		h = read().Heartbeat
		h["coachGeneration"] = ""
		patch(map[string]any{"heartbeat": h})
		deny("older writer in the same millisecond")
		poll()
	}
	if id == "gw-spotboth" {
		// Pause after reading the registry, on either side of observing
		// the guest. Each controller owns its own poll snapshot.
		pausePoll := func(beforeGuest bool) func() {
			slow := d.heartbeatDeps(nil)
			captured, resume := make(chan struct{}), make(chan struct{})
			pause := func() { close(captured); <-resume }
			slow.FetchFleetState = func(ctx context.Context, gateway string) (*heartbeat.GatewayFleetState, error) {
				if gateway != id {
					return nil, nil
				}
				if beforeGuest {
					pause()
				}
				state, err := deps.FetchFleetState(ctx, gateway)
				if !beforeGuest {
					pause()
				}
				return state, err
			}
			done := make(chan error, 1)
			go func() { done <- heartbeat.NewPoller(slow).PollOnce(ctx) }()
			select {
			case <-captured:
			case err := <-done:
				t.Fatalf("delayed poll missed VM: %v", err)
			}
			finish := sync.OnceFunc(func() { close(resume); check(<-done) })
			t.Cleanup(finish)
			return finish
		}
		occupied := []string{"unexpected"}
		// Each conflicting report must revoke an overlapping proof, even
		// when the two roster arrays themselves are both empty.
		valid := maps.Clone(reply)
		for _, conflict := range []struct {
			reason, field string
			value         any
		}{
			{"wrong generation", "configuredBuilder", map[string]any{"state": "claimed", "generation": 2}},
			{"missing generation", "configuredBuilder", map[string]any{"state": "claimed"}},
			{"wrong state", "configuredBuilder", map[string]any{"state": "pending", "generation": 1}},
			{"stale supervisor", "startedAt", 1},
			{"future supervisor", "startedAt", time.Now().Add(time.Hour).UnixMilli()},
			{"invalid time", "startedAt", 100.5},
			{"unexpected status", "status", "ready"},
			{"mount marker", "coachMount", strings.Repeat("a", 64)},
			{"malformed marker", "coachMount", "invalid"},
			{"unexpected authentication", "coachConfirmedAt", 123},
			{"occupant", "customers", occupied},
			{"transfer", "migratingIn", occupied},
			{"missing process", "openclawProcess", nil},
			{"running process", "openclawProcess", map[string]any{"state": "serving"}},
			{"pending migration", "openclawProcess", map[string]any{"state": "held", "migrationId": "mig-other"}},
		} {
			for _, delayConflict := range []bool{true, false} {
				reply = maps.Clone(valid)
				reply["version"] = "initial"
				poll()
				reply["version"] = "delayed"
				if delayConflict {
					reply[conflict.field] = conflict.value
				}
				finish := pausePoll(false)
				reply = maps.Clone(valid)
				reply["version"] = "newer"
				if !delayConflict {
					reply[conflict.field] = conflict.value
				}
				check(poller.PollOnce(ctx))
				finish()
				deny(conflict.reason)
				if read().Heartbeat["version"] != "newer" {
					t.Fatal("late observation replaced newer guest health")
				}
			}
		}
		// Even an unchanged negative must bypass deduplication.
		reply = maps.Clone(valid)
		reply["customers"] = occupied
		poll()
		finish := pausePoll(false)
		reply["customers"] = []string{}
		poll()
		finish()
		deny("delayed unchanged occupied roster")
		// A reads the registry. B records occupancy. C observes empty.
		// Then A sees a new occupant, while C has yet to commit.
		finishA := pausePoll(true)
		reply["version"], reply["customers"] = "committed", occupied
		poll()
		committed := read().Heartbeat
		reply["version"], reply["customers"] = "empty", []string{}
		finishC := pausePoll(false)
		reply["version"], reply["customers"] = "occupied again", occupied
		finishA()
		finishC()
		deny("an empty observation overtaken by another negative")
		if latest := read().Heartbeat; latest["version"] != "committed" || latest["lastHeartbeatAt"] != committed["lastHeartbeatAt"] {
			t.Fatal("late polls replaced current heartbeat data")
		}
		reply["customers"] = []string{}
		delete(reply, "version")
		poll()
		originalProcess := reply["openclawProcess"]
		delete(reply, "openclawProcess")
		poll()
		deny("missing process report")
		reply["openclawProcess"] = originalProcess
		poll()
		vm.afterDisks = func() { reply["customers"] = []string{"unexpected"}; poll() }
		deny("new occupant during disk verification")
		vm.afterDisks = nil
		reply["customers"] = []string{}
		poll()
		reply["migratingIn"] = nil
		poll()
		deny("malformed raw roster")
		reply["migratingIn"] = []string{}
		poll()
		instance := read().VMInstance
		receipt := nestedMap(instance, "firstOperatorHome")
		for _, key := range []string{"bootDiskId", "sourceEpoch", "operationId"} {
			original := receipt[key]
			receipt[key] = "888"
			patch(map[string]any{"vmInstance": instance})
			deny(key)
			receipt[key] = original
		}
		patch(map[string]any{"vmInstance": instance})
		patch(map[string]any{"openclawHealthyBuild": build})
		deny("guest already ran OpenClaw")
		patch(map[string]any{"openclawHealthyBuild": platformstate.Clear})
	}
	started := time.Now().Add(time.Second)
	// A successful provider start may be visible before its new timestamp.
	old := m.state.LastStartTimestamp
	if observe() == nil {
		t.Fatal("accepted missing provider timestamp")
	}
	for _, timestamp := range []string{old, ""} {
		m.state.LastStartTimestamp = timestamp
		if observe() == nil || read().VM["status"] != "TERMINATED" {
			t.Fatal("promoted a stale boot on retry")
		}
	}
	if id == "gw-spotimage" {
		// A new guest reports before Fleet records the boot boundary.
		// Its first incomplete report must not discard the verified old image.
		started = time.Now().Add(-time.Second)
		reply["startedAt"] = started.UnixMilli()
		configured := reply["configuredBuilder"]
		delete(reply, "configuredBuilder")
		poll()
		reply["configuredBuilder"] = configured
	}
	m.state.LastStartTimestamp = started.UTC().Format(time.RFC3339Nano)
	if m.writes != 2 || m.state.Status != "RUNNING" {
		t.Fatal("did not start interrupted Spot guest exactly once")
	}
	now := started.Add(30 * time.Second)
	d.now = func() time.Time { return now }
	expectedWrites := 2
	wait := func(reason string) {
		t.Helper()
		if e := observe(); e == nil || m.writes != expectedWrites {
			t.Fatalf("admitted or restarted with %s", reason)
		}
	}
	if id == "gw-spotpulse" || id == "gw-spotrecovery" {
		// The provider started the VM, but Fleet never recorded RUNNING.
		// A pause saves the newer boot timestamp while both states are off.
		setDesired := func(status string) {
			check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": status}, nil))
			current, err := db.Gateways.GetRoot(ctx, id)
			check(err)
			root = *current
		}
		m.state.Status = "TERMINATED"
		if id == "gw-spotpulse" {
			setDesired("paused")
		}
		check(observe())
		if m.writes != 2 || number(read().VM["startedAt"]) != started.UnixMilli() {
			t.Fatal("missed the interrupted start or retried before recording it")
		}
		if id == "gw-spotpulse" {
			setDesired("running")
		}
	} else {
		wait("pre-restart observations")
		if id == "gw-spotboth" {
			image(now.UnixMilli()) // Only one sample refreshed.
		}
		m.state.Status = "TERMINATED"
		check(observe())
	}
	if id == "gw-spotboth" {
		old := read().Heartbeat
		modified := maps.Clone(old)
		modified["version"] = "changed"
		patch(map[string]any{"heartbeat": modified})
		wait("a different stale heartbeat")
		patch(map[string]any{"heartbeat": old})
	}
	if id == "gw-spotimage" {
		wait("incomplete heartbeat after restart")
		poll() // Complete the held report, while the earlier image is still stored.
		oldImage := read().VMImages
		image(prior.UnixMilli() + 1)
		wait("a different stale image sample")
		patch(map[string]any{"vmImages": oldImage})
	}
	if id == "gw-spotrecovery" {
		recovery["ready"] = false
		patch(map[string]any{"vmBootRecovery": recovery})
		wait("invalid recovery sample")
		recovery["ready"] = true
		recovery["bundleVersion"] = "different"
		patch(map[string]any{"vmBootRecovery": recovery})
		wait("changed stale recovery sample")
		recovery["bundleVersion"] = "original"
		patch(map[string]any{"vmBootRecovery": recovery})
	}
	vm.startTime = now.Add(time.Second).UTC().Format(time.RFC3339Nano)
	check(observe())
	if m.writes != 3 || m.state.Status != "RUNNING" {
		t.Fatal("a second preemption stranded the guest")
	}
	now = now.Add(2 * time.Second)
	if id == "gw-spotrecovery" {
		recovery["observedAt"] = now.UnixMilli()
		patch(map[string]any{"vmBootRecovery": recovery})
	}
	expectedWrites = 3
	wait("reports preceding second restart")
	if id == "gw-spotimage" {
		patch(map[string]any{"heartbeat": map[string]any{"status": "ready", "startedAt": now.UnixMilli(), "lastHeartbeatAt": now.UnixMilli()}, "openclawHealthyBuild": build})
		wait("old images and a fresh heartbeat")
		patch(map[string]any{"openclawHealthyBuild": platformstate.Clear})
	}
	if id == "gw-spotboth" {
		image(now.UnixMilli())
		wait("old held heartbeat")
		patch(map[string]any{"heartbeat": map[string]any{"status": "ready", "startedAt": now.UnixMilli() - 3100, "lastHeartbeatAt": now.UnixMilli() - 3000}, "openclawHealthyBuild": build})
		wait("old ready heartbeat")
		patch(map[string]any{"heartbeat": map[string]any{"status": "ready", "startedAt": now.UnixMilli() - 3100, "lastHeartbeatAt": now.UnixMilli()}})
		wait("delayed ready heartbeat from the previous supervisor")
		patch(map[string]any{"openclawHealthyBuild": platformstate.Clear})
	}
	op, err := db.Journal.GetOperation(ctx, *root.BuilderSlug+"-move")
	check(err)
	live, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	if live.LiveRelease != nil || op.Status != "pending" || len(op.Steps) > 0 || read().Release != 0 {
		t.Fatal("restart advanced authority")
	}
}

type recordingVMChartTransport struct {
	mu    sync.Mutex
	paths []string
}

func (m *recordingVMChartTransport) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	m.mu.Lock()
	m.paths = append(m.paths, req.Method+" "+req.Path)
	m.mu.Unlock()
	if req.Method != "GET" {
		return nil, context.Canceled
	}
	if strings.Contains(req.Path, "/services/") {
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"status":{"loadBalancer":{"ingress":[{"ip":"10.0.0.1"}]}}}`)}, nil
	}
	if strings.Contains(req.Path, "/secrets/") {
		secName := req.Path[strings.LastIndex(req.Path, "/")+1:]
		gwID := "gw-alice"
		if id, ok := strings.CutPrefix(secName, "gateway-turn-capability-"); ok && id != "" {
			gwID = id
		}
		encoded := base64.StdEncoding.EncodeToString([]byte("fixture"))
		privEnc := base64.StdEncoding.EncodeToString([]byte(testVMTurnPrivateKeyPEM))
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"metadata":{"labels":{"octogee.io/gateway-id":"` + gwID + `"}},"data":{"token":"` + encoded + `","agent-store-dsn":"` + encoded + `","public-key":"` + encoded + `","private-key":"` + privEnc + `"}}`)}, nil
	}
	return nil, context.Canceled
}

func TestRenderVMReleaseUsesCustomTurnCapabilitySecretName(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("requires Helm")
	}
	dir := t.TempDir()
	ca, values := filepath.Join(dir, "ca"), filepath.Join(dir, "values.yaml")
	if err := os.WriteFile(ca, []byte("fixture-ca"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(values, []byte("gatewayEdge:\n  enabled: true\n  publicAppOrigins: [https://app.example.com]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	const (
		ns           = "fixture"
		gatewayID    = "gw-alice"
		customSecret = "custom-turn-cap-secret"
	)
	defaultSecret := kube.DefaultGatewayTurnCapabilitySecretName(gatewayID)
	digest := "sha256:" + strings.Repeat("1", 64)
	tag := "aaaaaaa-oc2026.12.13@" + digest
	ownerUID, slug := "u-alice", "alice"
	root := platformstate.GatewayRoot{
		GatewayID:      gatewayID,
		GatewayClass:   "isolated",
		DesiredRelease: 1,
		OwnerUID:       &ownerUID,
		BuilderSlug:    &slug,
		Allocation:     &platformstate.IsolatedGatewayAllocation{LeaseID: "lease-1", Generation: 2},
	}
	rt := &platformstate.FleetRegistryRecord{GatewayID: gatewayID, VMSpec: map[string]any{"desktop": "omarchy"}}
	user := &platformstate.PlatformUserRecord{
		UID:  ownerUID,
		Home: platformstate.UserHomeState{HomeStorage: map[string]any{"disk": map[string]any{"id": "123"}}},
	}
	opts := helm.UpsertInstanceOpts{
		Namespace:                  ns,
		GatewayID:                  gatewayID,
		ImageRepository:            "registry/octogee-gateway-builder",
		ImageTag:                   tag,
		GatewayEdgeImageRepository: "registry/gateway-edge",
		GatewayEdgeImageTag:        tag,
		ChartPath:                  "../../../../charts/octogee-gateway",
		ValuesFile:                 values,
		GatewayClass:               "isolated",
		Profile:                    "isolated",
		ImageProfile:               "isolated",
		SizingTier:                 "s",
		TurnCapabilitySecretName:   "  " + customSecret + "  ",
	}

	tr := &recordingVMChartTransport{}
	d := deploymentReconciler{
		k8s:       kube.NewClient(ns, tr),
		namespace: ns,
		now:       func() time.Time { return time.UnixMilli(1700000000000) },
		env: map[string]string{
			"GATEWAY_VM_KUBERNETES_CA_PATH":  ca,
			"GATEWAY_VM_KUBERNETES_API_HOST": "10.0.0.2",
			"GATEWAY_COMPUTE_PROJECT_ID":     "project",
			"GATEWAY_VM_SPEC_JSON":           `{"desktop":"omarchy","serviceAccountEmail":"fixture"}`,
		},
	}

	if _, err := d.renderVMRelease(t.Context(), root, rt, user, opts, "10.0.0.4", nil); err != nil {
		t.Fatalf("unexpected renderVMRelease error: %v", err)
	}

	tr.mu.Lock()
	paths := append([]string(nil), tr.paths...)
	tr.mu.Unlock()

	wantCustom := "GET /api/v1/namespaces/" + ns + "/secrets/" + customSecret
	foundCustom := false
	for _, p := range paths {
		if p == wantCustom {
			foundCustom = true
		}
		if strings.Contains(p, defaultSecret) {
			t.Fatalf("renderVMRelease touched default secret %q when custom override was set: %v", defaultSecret, paths)
		}
	}
	if !foundCustom {
		t.Fatalf("renderVMRelease did not look up custom secret %q: %v", wantCustom, paths)
	}
}

type vmTurnSecretRaceTransport struct {
	mu             sync.Mutex
	secrets        map[string]map[string]any
	nextUID        int
	deletePreconds []string
}

func (t *vmTurnSecretRaceTransport) Request(_ context.Context, req kube.HTTPRequest) (*kube.HTTPResponse, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.secrets == nil {
		t.secrets = map[string]map[string]any{}
	}
	switch req.Method {
	case "GET":
		if strings.HasSuffix(req.Path, "/secrets") {
			selector := req.Query["labelSelector"]
			wantLabels := map[string]string{}
			for _, part := range strings.Split(selector, ",") {
				if k, v, ok := strings.Cut(strings.TrimSpace(part), "="); ok {
					wantLabels[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}
			var items []map[string]any
			prefix := req.Path + "/"
			for p, doc := range t.secrets {
				if !strings.HasPrefix(p, prefix) {
					continue
				}
				meta, _ := doc["metadata"].(map[string]any)
				labels, _ := meta["labels"].(map[string]any)
				matched := true
				for k, v := range wantLabels {
					got, _ := labels[k].(string)
					if got != v {
						matched = false
						break
					}
				}
				if matched {
					items = append(items, doc)
				}
			}
			raw, _ := json.Marshal(map[string]any{"items": items})
			return &kube.HTTPResponse{Status: 200, Body: raw}, nil
		}
		if doc, ok := t.secrets[req.Path]; ok {
			raw, _ := json.Marshal(doc)
			return &kube.HTTPResponse{Status: 200, Body: raw}, nil
		}
		return &kube.HTTPResponse{Status: 404, Body: []byte(`{"kind":"Status","status":"Failure","reason":"NotFound"}`)}, nil
	case "PATCH":
		doc, ok := t.secrets[req.Path]
		if !ok {
			return &kube.HTTPResponse{Status: 404, Body: []byte(`{"kind":"Status","status":"Failure","reason":"NotFound"}`)}, nil
		}
		var patch map[string]any
		_ = json.Unmarshal(req.Body, &patch)
		exMeta, _ := doc["metadata"].(map[string]any)
		pMeta, _ := patch["metadata"].(map[string]any)
		if pAnn, _ := pMeta["annotations"].(map[string]any); pAnn != nil {
			exAnn, _ := exMeta["annotations"].(map[string]any)
			if exAnn == nil {
				exAnn = map[string]any{}
			}
			for k, v := range pAnn {
				if v == nil {
					delete(exAnn, k)
				} else {
					exAnn[k] = v
				}
			}
			exMeta["annotations"] = exAnn
		}
		t.nextUID++
		exMeta["resourceVersion"] = fmt.Sprintf("%d", t.nextUID*10)
		raw, _ := json.Marshal(doc)
		return &kube.HTTPResponse{Status: 200, Body: raw}, nil
	case "POST":
		var body map[string]any
		_ = json.Unmarshal(req.Body, &body)
		meta, _ := body["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		path := req.Path + "/" + name
		if _, exists := t.secrets[path]; exists {
			return &kube.HTTPResponse{Status: 409, Body: []byte(`{"kind":"Status","status":"Failure","reason":"AlreadyExists"}`)}, nil
		}
		t.nextUID++
		meta["uid"] = fmt.Sprintf("vm-turn-uid-%d", t.nextUID)
		meta["resourceVersion"] = fmt.Sprintf("%d", t.nextUID*10)
		t.secrets[path] = body
		raw, _ := json.Marshal(body)
		return &kube.HTTPResponse{Status: 201, Body: raw}, nil
	case "DELETE":
		var opts map[string]any
		if len(req.Body) > 0 {
			_ = json.Unmarshal(req.Body, &opts)
		}
		existing, ok := t.secrets[req.Path]
		if !ok {
			return &kube.HTTPResponse{Status: 404, Body: []byte(`{"kind":"Status","status":"Failure","reason":"NotFound"}`)}, nil
		}
		if pre, _ := opts["preconditions"].(map[string]any); pre != nil {
			wantUID, _ := pre["uid"].(string)
			wantRV, _ := pre["resourceVersion"].(string)
			t.deletePreconds = append(t.deletePreconds, wantUID+"@"+wantRV)
			meta, _ := existing["metadata"].(map[string]any)
			if meta["uid"] != wantUID || meta["resourceVersion"] != wantRV {
				return &kube.HTTPResponse{Status: 409, Body: []byte(`{"kind":"Status","status":"Failure","reason":"Conflict"}`)}, nil
			}
		}
		delete(t.secrets, req.Path)
		return &kube.HTTPResponse{Status: 200, Body: []byte(`{"kind":"Status","status":"Success"}`)}, nil
	default:
		return &kube.HTTPResponse{Status: 405}, nil
	}
}

func TestRenderVMReleaseTurnCapabilityRetirementRaceCleanup(t *testing.T) {
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca")
	if err := os.WriteFile(ca, []byte("fixture-ca"), 0o600); err != nil {
		t.Fatal(err)
	}
	const (
		ns        = "fixture"
		gatewayID = "gw-vm-race"
	)
	secretName := kube.DefaultGatewayTurnCapabilitySecretName(gatewayID)
	secretPath := "/api/v1/namespaces/" + ns + "/secrets/" + secretName
	ownerUID, slug := "u-vm", "vmuser"
	root := platformstate.GatewayRoot{
		GatewayID:      gatewayID,
		Revision:       "rev-1",
		GatewayClass:   "isolated",
		DesiredRelease: 1,
		OwnerUID:       &ownerUID,
		BuilderSlug:    &slug,
		Allocation:     &platformstate.IsolatedGatewayAllocation{LeaseID: "lease-1", Generation: 1},
	}
	rt := &platformstate.FleetRegistryRecord{GatewayID: gatewayID, VMSpec: map[string]any{"desktop": "omarchy"}}
	user := &platformstate.PlatformUserRecord{
		UID:  ownerUID,
		Home: platformstate.UserHomeState{HomeStorage: map[string]any{"disk": map[string]any{"id": "123"}}},
	}
	opts := helm.UpsertInstanceOpts{Namespace: ns, GatewayID: gatewayID}
	env := map[string]string{
		"GATEWAY_VM_KUBERNETES_CA_PATH":  ca,
		"GATEWAY_VM_KUBERNETES_API_HOST": "10.0.0.2",
		"GATEWAY_COMPUTE_PROJECT_ID":     "project",
		"GATEWAY_VM_SPEC_JSON":           `{"desktop":"omarchy","serviceAccountEmail":"fixture"}`,
	}

	t.Run("stale VM release racing with retirement cleans up newly created turn Secret on MissingRecordError", func(t *testing.T) {
		tr := &vmTurnSecretRaceTransport{}
		errMissing := fmt.Errorf("gateway changed: %w", &platformstate.MissingRecordError{
			Record: platformstate.RecordKey{Aggregate: "gateways", Key: gatewayID},
		})
		d := deploymentReconciler{
			k8s:       kube.NewClient(ns, tr),
			namespace: ns,
			now:       func() time.Time { return time.UnixMilli(1700000000000) },
			env:       env,
			registerTurnKey: func(_ context.Context, _, _, _, _ string) error {
				return errMissing
			},
			inspectTurnState: func(_ context.Context, _ string) (helm.TurnCapabilityGatewayState, error) {
				return helm.TurnCapabilityGatewayState{GatewayExists: false}, nil
			},
		}
		if _, err := d.renderVMRelease(t.Context(), root, rt, user, opts, "10.0.0.4", nil); !errors.Is(err, errMissing) {
			t.Fatalf("expected MissingRecordError, got %v", err)
		}
		tr.mu.Lock()
		defer tr.mu.Unlock()
		if _, exists := tr.secrets[secretPath]; exists {
			t.Fatal("stale VM release left orphaned turn capability Secret after retirement")
		}
		if len(tr.deletePreconds) != 1 || tr.deletePreconds[0] != "vm-turn-uid-1@10" {
			t.Fatalf("expected UID+RV preconditioned cleanup vm-turn-uid-1@10, got %v", tr.deletePreconds)
		}
	})

	t.Run("stale VM release preserves turn Secret adopted by overlapping release on FenceMismatchError", func(t *testing.T) {
		tr := &vmTurnSecretRaceTransport{}
		errFence := fmt.Errorf("gateway changed: %w", &platformstate.FenceMismatchError{
			Record:   platformstate.RecordKey{Aggregate: "gateways", Key: gatewayID},
			Fence:    "revision",
			Expected: "rev-1",
			Actual:   "rev-2",
		})
		var adoptedKID string
		d := deploymentReconciler{
			k8s:       kube.NewClient(ns, tr),
			namespace: ns,
			now:       func() time.Time { return time.UnixMilli(1700000000000) },
			env:       env,
			registerTurnKey: func(_ context.Context, _, _, _, kid string) error {
				adoptedKID = kid
				return errFence
			},
			inspectTurnState: func(_ context.Context, _ string) (helm.TurnCapabilityGatewayState, error) {
				return helm.TurnCapabilityGatewayState{
					GatewayExists:   true,
					GatewayRetiring: false,
					RegisteredKeyID: adoptedKID,
				}, nil
			},
		}
		if _, err := d.renderVMRelease(t.Context(), root, rt, user, opts, "10.0.0.4", nil); !errors.Is(err, errFence) {
			t.Fatalf("expected FenceMismatchError, got %v", err)
		}
		tr.mu.Lock()
		defer tr.mu.Unlock()
		if _, exists := tr.secrets[secretPath]; !exists {
			t.Fatal("adopted turn capability Secret must remain intact")
		}
		if len(tr.deletePreconds) != 0 {
			t.Fatalf("expected zero delete calls for adopted Secret, got %v", tr.deletePreconds)
		}
	})

	t.Run("stale VM release cleans up un-adopted turn Secret on FenceMismatchError during retirement", func(t *testing.T) {
		tr := &vmTurnSecretRaceTransport{}
		errFence := fmt.Errorf("gateway changed: %w", &platformstate.FenceMismatchError{
			Record:   platformstate.RecordKey{Aggregate: "gateways", Key: gatewayID},
			Fence:    "revision",
			Expected: "rev-1",
			Actual:   "rev-2",
		})
		d := deploymentReconciler{
			k8s:       kube.NewClient(ns, tr),
			namespace: ns,
			now:       func() time.Time { return time.UnixMilli(1700000000000) },
			env:       env,
			registerTurnKey: func(_ context.Context, _, _, _, _ string) error {
				return errFence
			},
			inspectTurnState: func(_ context.Context, _ string) (helm.TurnCapabilityGatewayState, error) {
				return helm.TurnCapabilityGatewayState{
					GatewayExists:   true,
					GatewayRetiring: true,
				}, nil
			},
		}
		if _, err := d.renderVMRelease(t.Context(), root, rt, user, opts, "10.0.0.4", nil); !errors.Is(err, errFence) {
			t.Fatalf("expected FenceMismatchError, got %v", err)
		}
		tr.mu.Lock()
		defer tr.mu.Unlock()
		if _, exists := tr.secrets[secretPath]; exists {
			t.Fatal("stale VM release left orphaned turn capability Secret during retirement")
		}
		if len(tr.deletePreconds) != 1 || tr.deletePreconds[0] != "vm-turn-uid-1@10" {
			t.Fatalf("expected UID+RV preconditioned cleanup vm-turn-uid-1@10, got %v", tr.deletePreconds)
		}
	})
}
