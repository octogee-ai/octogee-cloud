package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/convergence"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestHeartbeatTargetsVmAndCluster(t *testing.T) {
	vm := "gce-vm"
	rec := platformstate.FleetRegistryRecord{GatewayID: "a"}
	if got := fleetURL(rec, "test", "3003"); got != "http://octogee-gateway-a.test.svc.cluster.local:3003" {
		t.Fatal(got)
	}
	rec.Runtime = &vm
	rec.VM = map[string]any{"instanceName": "vm", "internalIp": "10.0.0.1"}
	if got := fleetURL(rec, "test", "3003"); got != "http://10.0.0.1:3003" {
		t.Fatal(got)
	}
	hb := heartbeatReport("a", "test", heartbeat.GatewayHeartbeatRecord{Status: "ready", Version: "build"})
	hb["lastHeartbeatAt"] = float64(1)
	if !sameHeartbeat(hb, heartbeatReport("a", "test", heartbeat.GatewayHeartbeatRecord{Status: "ready", Version: "build"}), 45000) {
		t.Fatal("unchanged report was rewritten")
	}
	if sameHeartbeat(hb, hb, 45001) {
		t.Fatal("stale report skipped")
	}
	if sameHeartbeat(hb, heartbeatReport("a", "test", heartbeat.GatewayHeartbeatRecord{Status: "ready", Version: "different"}), 2) {
		t.Fatal("changed report skipped")
	}
}

type captureHelm struct {
	helm.Runner
	writes []helm.UpsertInstanceOpts
}

func (r *captureHelm) UpsertInstance(_ context.Context, o helm.UpsertInstanceOpts) error {
	r.writes = append(r.writes, o)
	return nil
}
func TestReconcileUsesVerifiedImageAndGuardsInFlightCutover(t *testing.T) {
	runner := &captureHelm{}
	root := platformstate.GatewayRoot{GatewayID: "shared-a", GatewayClass: "shared", ImageProfile: "standard", DesiredStatus: "running", DesiredRelease: 2, LatestRelease: 2, Revision: "1"}
	tag := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	payload := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": tag, "gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tag}}
	rel := &platformstate.GatewayRelease{GatewayID: root.GatewayID, Release: 2, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}
	d := deploymentReconciler{runner: runner, namespace: "ns", chart: "/test", chartFP: "fingerprint", beforeWrite: func(context.Context, platformstate.GatewayRoot) error { return nil }, record: func(context.Context, platformstate.GatewayRoot, helm.UpsertInstanceOpts, bool) error { return nil }}
	if err := d.reconcilePod(context.Background(), root, rel, nil, nil, false); err != nil || len(runner.writes) != 1 {
		t.Fatalf("new gateway: %v", err)
	}
	o := runner.writes[0]
	if o.GatewayID != "shared-a" || o.GatewayRootRevision != "1" || o.ImageTag != tag || o.GatewayEdgeImageTag != tag || o.Namespace != "ns" || o.DeploymentIntentFingerprint == "" {
		t.Fatalf("incomplete upsert %+v", o)
	}
	root.RuntimeRestartFence = map[string]any{"operationId": "custodian"}
	if err := d.reconcilePod(context.Background(), root, rel, nil, nil, false); err != nil || len(runner.writes) != 1 {
		t.Fatalf("restart fence ignored: %v", err)
	}
	root.RuntimeRestartFence = nil
	rel.PayloadHash = "other"
	if err := d.reconcilePod(context.Background(), root, rel, nil, nil, false); err == nil || len(runner.writes) != 1 {
		t.Fatal("invalid release hash admitted")
	}
}

func TestReadinessChecksInstalledPair(t *testing.T) {
	tag := "release@sha256:" + strings.Repeat("1", 64)
	release := map[string]any{"imageRepository": "registry/gateway", "imageTag": tag, "gatewayEdgeImage": map[string]any{"imageRepository": "registry/gateway-edge", "imageTag": tag}}
	p := kube.K8sObject{Metadata: kube.ObjectMeta{UID: "uid", Name: "pod", Labels: map[string]string{"gateway-id": "g"}}, Status: map[string]any{"podIP": "10.0.0.1", "phase": "Running", "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}
	var spec, status []any
	for _, name := range []string{"gateway", "gateway-edge"} {
		spec = append(spec, map[string]any{"name": name, "image": "registry/" + name + ":" + tag})
		status = append(status, map[string]any{"name": name, "imageID": "registry/" + name + "@sha256:" + strings.Repeat("1", 64), "state": map[string]any{"running": map[string]any{}}})
	}
	p.Spec = map[string]any{"containers": spec}
	p.Status["containerStatuses"] = status
	if !podReady("g", p, release) || podReady("other", p, release) {
		t.Fatal("incorrect assignment")
	}
	for _, item := range status {
		c := item.(map[string]any)
		expected := c["imageID"]
		c["imageID"] = "registry/old@sha256:" + strings.Repeat("0", 64)
		if podReady("g", p, release) {
			t.Fatal("accepted stale installed image", c["name"])
		}
		c["imageID"] = expected
	}
}

func TestReleaseOptionsIsolatedEgressAndServiceAccount(t *testing.T) {
	tag := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	isoTag := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("2", 64)
	payload := map[string]any{
		"imageRepository":  "reg/octogee-gateway",
		"imageTag":         tag,
		"gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tag},
		"profileImages": map[string]any{
			"builder": map[string]any{"imageRepository": "reg/octogee-gateway-builder", "imageTag": isoTag},
		},
	}
	rel := &platformstate.GatewayRelease{GatewayID: "iso-a", Release: 1, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}
	root := platformstate.GatewayRoot{
		GatewayID:      "iso-a",
		GatewayClass:   "isolated",
		ImageProfile:   "isolated",
		DesiredStatus:  "running",
		DesiredRelease: 1,
		LatestRelease:  1,
		ServiceAccount: map[string]any{
			"create": true,
			"annotations": map[string]any{
				kube.WorkloadIdentityAnnotation: "sa@example.invalid",
				"octogee.ai/purpose":            "personal-gateway",
			},
		},
		BuilderAccess: map[string]any{"controlUiEnabled": true},
	}

	dNoCIDRs := deploymentReconciler{
		namespace: "ns",
		chart:     "/test",
		chartFP:   "fp-1",
		apiEgress: func(context.Context) ([]string, error) { return nil, errors.New("resolver offline") },
	}
	if _, _, err := dNoCIDRs.releaseOptions(context.Background(), root, rel); err == nil {
		t.Fatal("expected isolated gateway without API-server egress CIDRs to fail")
	}

	rootFallback := root
	rootFallback.BuilderAccess = map[string]any{"controlUiEnabled": true, "kubeApiServerEgressCidrs": []string{"10.0.0.1/32"}}
	optsFallback, _, err := dNoCIDRs.releaseOptions(context.Background(), rootFallback, rel)
	if err != nil {
		t.Fatalf("expected fallback to persisted egress CIDRs: %v", err)
	}
	if optsFallback.RollStrategy != "recreate" || optsFallback.ImageTag != isoTag {
		t.Fatalf("unexpected isolated release options: %+v", optsFallback)
	}
	if optsFallback.ServiceAccount == nil || optsFallback.ServiceAccount.Annotations[kube.WorkloadIdentityAnnotation] != "" || optsFallback.ServiceAccount.Annotations["octogee.ai/purpose"] != "personal-gateway" {
		t.Fatalf("workload identity annotation was not stripped cleanly: %+v", optsFallback.ServiceAccount)
	}

	dWithCIDRs := deploymentReconciler{
		namespace: "ns",
		chart:     "/test",
		chartFP:   "fp-1",
		apiEgress: func(context.Context) ([]string, error) { return []string{"34.118.224.1/32"}, nil },
	}
	optsResolved, _, err := dWithCIDRs.releaseOptions(context.Background(), root, rel)
	if err != nil {
		t.Fatalf("expected resolved egress CIDRs to succeed: %v", err)
	}
	cidrs, _ := optsResolved.UserAccess["kubeApiServerEgressCidrs"].([]string)
	if len(cidrs) != 1 || cidrs[0] != "34.118.224.1/32" {
		t.Fatalf("unexpected injected egress CIDRs: %+v", optsResolved.UserAccess)
	}
}

func TestReconcilePodChartDriftAndPausedLifecycle(t *testing.T) {
	tag := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	payload := map[string]any{
		"imageRepository":  "reg/octogee-gateway",
		"imageTag":         tag,
		"gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tag},
	}
	rel := &platformstate.GatewayRelease{GatewayID: "shared-a", Release: 2, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}
	live := 2
	root := platformstate.GatewayRoot{
		GatewayID: "shared-a", GatewayClass: "shared", ImageProfile: "standard",
		DesiredStatus: "running", DesiredRelease: 2, LatestRelease: 2, LiveRelease: &live, Revision: "1",
	}

	runner := &captureHelm{}
	var recorded []bool
	d := deploymentReconciler{
		runner: runner, namespace: "ns", chart: "/test", chartFP: "chart-v2",
		beforeWrite: func(context.Context, platformstate.GatewayRoot) error { return nil },
		record: func(_ context.Context, _ platformstate.GatewayRoot, _ helm.UpsertInstanceOpts, isLive bool) error {
			recorded = append(recorded, isLive)
			return nil
		},
	}

	baseOpts, _, err := d.releaseOptions(context.Background(), root, rel)
	if err != nil {
		t.Fatalf("releaseOptions failed: %v", err)
	}
	ambientOpts := baseOpts
	ambientOpts.ChartFingerprint = "chart-v1"
	observed := &helm.HelmInstance{
		Image:                       helm.ImageSpec{Repository: baseOpts.ImageRepository, Tag: baseOpts.ImageTag},
		GatewayEdgeImage:            &helm.GatewayEdgeImageSpec{ImageRepository: baseOpts.GatewayEdgeImageRepository, ImageTag: baseOpts.GatewayEdgeImageTag},
		Replicas:                    baseOpts.Replicas,
		ChartFingerprint:            "chart-v1",
		DeploymentIntentFingerprint: convergence.GatewayDeploymentIntentFingerprint(ambientOpts),
	}
	rt := &platformstate.FleetRegistryRecord{GatewayID: "shared-a", Lifecycle: "serving", Release: 2}
	if err := d.reconcilePod(context.Background(), root, rel, observed, rt, true); err != nil {
		t.Fatalf("expected ambient chart drift to stay steady: %v", err)
	}
	if len(runner.writes) != 0 {
		t.Fatalf("ambient chart drift triggered unexpected upsert: %+v", runner.writes)
	}

	rootRoll := root
	prev := 1
	rootRoll.LiveRelease = &prev
	if err := d.reconcilePod(context.Background(), rootRoll, rel, observed, rt, true); err != nil {
		t.Fatalf("expected journaled release to authorize chart drift: %v", err)
	}
	if len(runner.writes) != 1 {
		t.Fatalf("expected upsert for journaled release chart drift, got %d writes", len(runner.writes))
	}

	pausedRoot := rootRoll
	pausedRoot.DesiredStatus = "paused"
	pausedZero := 0
	pausedOpts, _, err := d.releaseOptions(context.Background(), pausedRoot, rel)
	if err != nil {
		t.Fatalf("paused releaseOptions failed: %v", err)
	}
	pausedObserved := &helm.HelmInstance{
		Image:                       helm.ImageSpec{Repository: pausedOpts.ImageRepository, Tag: pausedOpts.ImageTag},
		GatewayEdgeImage:            &helm.GatewayEdgeImageSpec{ImageRepository: pausedOpts.GatewayEdgeImageRepository, ImageTag: pausedOpts.GatewayEdgeImageTag},
		Replicas:                    &pausedZero,
		ChartFingerprint:            "chart-v2",
		DeploymentIntentFingerprint: pausedOpts.DeploymentIntentFingerprint,
	}
	recorded = nil
	if err := d.reconcilePod(context.Background(), pausedRoot, rel, pausedObserved, rt, false); err != nil {
		t.Fatalf("expected paused zero-pod release to mark live without ready pod: %v", err)
	}
	if len(recorded) != 1 || !recorded[0] {
		t.Fatalf("expected paused mark-live record call, got %v", recorded)
	}
}

func TestReconcilePodResumesParkedIsolatedGatewayAcrossAmbientChartDrift(t *testing.T) {
	tag := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	payload := map[string]any{
		"imageRepository":  "ghcr.io/octogee-ai/octogee-gateway",
		"imageTag":         tag,
		"profileImages":    map[string]any{"isolated": map[string]any{"imageRepository": "ghcr.io/octogee-ai/octogee-gateway-builder", "imageTag": tag}},
		"gatewayEdgeImage": map[string]any{"imageRepository": "ghcr.io/octogee-ai/gateway-edge", "imageTag": tag},
	}
	rel := &platformstate.GatewayRelease{
		GatewayID: "ada-s-1", Release: 1, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload),
	}
	live := 1
	ephemeralGiB := 2
	pausedRoot := platformstate.GatewayRoot{
		GatewayID: "ada-s-1", GatewayClass: "isolated", ImageProfile: "isolated",
		DesiredStatus: "paused", DesiredRelease: 1, LatestRelease: 1, LiveRelease: &live, Revision: "1",
		Allocation: &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: "u-ada", Generation: 1, EphemeralHomeGiB: &ephemeralGiB},
	}
	runner := &captureHelm{}
	d := deploymentReconciler{
		runner: runner, namespace: "ns", chart: "/test", chartFP: "chart-v2",
		beforeWrite: func(context.Context, platformstate.GatewayRoot) error { return nil },
		record:      func(context.Context, platformstate.GatewayRoot, helm.UpsertInstanceOpts, bool) error { return nil },
	}

	parkedOpts, _, err := d.releaseOptions(context.Background(), pausedRoot, rel)
	if err != nil {
		t.Fatalf("releaseOptions failed: %v", err)
	}
	parkedOpts.ChartFingerprint = "chart-v1"
	parkedZero := 0
	parkedObserved := &helm.HelmInstance{
		Image:                       helm.ImageSpec{Repository: parkedOpts.ImageRepository, Tag: parkedOpts.ImageTag},
		GatewayEdgeImage:            &helm.GatewayEdgeImageSpec{ImageRepository: parkedOpts.GatewayEdgeImageRepository, ImageTag: parkedOpts.GatewayEdgeImageTag},
		Replicas:                    &parkedZero,
		ChartFingerprint:            "chart-v1",
		DeploymentIntentFingerprint: convergence.GatewayDeploymentIntentFingerprint(parkedOpts),
	}
	rt := &platformstate.FleetRegistryRecord{GatewayID: "ada-s-1", Lifecycle: "paused", Release: 1}

	resumedRoot := pausedRoot
	resumedRoot.DesiredStatus = "running"
	if err := d.reconcilePod(context.Background(), resumedRoot, rel, parkedObserved, rt, false); err != nil {
		t.Fatalf("expected parked isolated gateway resume to succeed across ambient chart drift: %v", err)
	}
	if len(runner.writes) != 1 || runner.writes[0].Replicas == nil || *runner.writes[0].Replicas != 1 {
		t.Fatalf("expected single upsert with replicas=1, got %+v", runner.writes)
	}

	// Changing a non-replica intent field (builderAccess) alongside resume must still hold for a journaled release.
	driftedRoot := resumedRoot
	driftedRoot.BuilderAccess = map[string]any{"controlUiEnabled": true}
	runner.writes = nil
	if err := d.reconcilePod(context.Background(), driftedRoot, rel, parkedObserved, rt, false); err == nil {
		t.Fatal("expected non-replica intent drift alongside resume to hold for unreleased chart")
	}
	if len(runner.writes) != 0 {
		t.Fatalf("expected no upsert on non-replica intent drift, got %+v", runner.writes)
	}
}

func TestRecordGatewayConvergenceErrorLogsTransientWaitsAtDebugAndFailuresAtWarn(t *testing.T) {
	_, unstablePodErr := observeSurgePods("gw-wait", []kube.K8sObject{{
		Metadata: kube.ObjectMeta{UID: "u-1", Name: "pod-1", Labels: map[string]string{"gateway-id": "gw-wait"}},
		Status:   map[string]any{"phase": "Pending"},
	}})
	if unstablePodErr == nil || unstablePodErr.Error() != "waiting for a stable pod set" {
		t.Fatalf("observeSurgePods err = %v, want waiting for a stable pod set", unstablePodErr)
	}

	waitErrors := []struct {
		id  string
		err error
	}{
		{"gw-wait-pod", unstablePodErr},
		{"gw-wait-ready", errMovePodNotReady},
		{"gw-wait-prelaunch", convergenceWait("waiting for claimed isolated prelaunch")},
	}

	var infoOut, infoErr bytes.Buffer
	infoLogger := servicelogger.New("glm-controller", servicelogger.WithWriters(&infoOut, &infoErr), servicelogger.WithLevel(servicelogger.LevelInfo))
	var failedIDs []string
	for _, tc := range waitErrors {
		recordGatewayConvergenceError(infoLogger, &failedIDs, tc.id, "gateway", tc.err)
	}
	if infoOut.Len() != 0 || infoErr.Len() != 0 {
		t.Fatalf("expected transient convergence waits to stay off INFO/WARN, got stdout=%q stderr=%q", infoOut.String(), infoErr.String())
	}

	recordGatewayConvergenceError(infoLogger, &failedIDs, "gw-broken", "gateway", convergence.ErrMissingReleasePayload)
	var warnRow map[string]any
	if err := json.Unmarshal(infoErr.Bytes(), &warnRow); err != nil {
		t.Fatalf("expected WARN log for real failure, got %q (%v)", infoErr.String(), err)
	}
	if warnRow["severity"] != "WARN" || warnRow["message"] != "gateway convergence failed" || warnRow["gatewayId"] != "gw-broken" {
		t.Fatalf("unexpected WARN row: %+v", warnRow)
	}

	// Metrics must still track waited gateways so 15m stuck-wait alerts fire.
	metrics := adminapi.NewMetricsRegistry()
	metrics.RecordGatewayFailures(failedIDs)
	rendered := metrics.Render()
	for _, id := range []string{"gw-wait-pod", "gw-wait-ready", "gw-wait-prelaunch", "gw-broken"} {
		want := `glm_gateway_reconcile_failed{gateway_id="` + id + `"} 1`
		if !strings.Contains(rendered, want) {
			t.Fatalf("metrics missing %s:\n%s", want, rendered)
		}
	}

	// At DEBUG level, transient waits emit structured DEBUG logs.
	var dbgOut, dbgErr bytes.Buffer
	dbgLogger := servicelogger.New("glm-controller", servicelogger.WithWriters(&dbgOut, &dbgErr), servicelogger.WithLevel(servicelogger.LevelDebug))
	var dbgIDs []string
	recordGatewayConvergenceError(dbgLogger, &dbgIDs, "gw-wait-pod", "gateway", unstablePodErr)
	var dbgRow map[string]any
	if err := json.Unmarshal(dbgOut.Bytes(), &dbgRow); err != nil {
		t.Fatalf("expected DEBUG log for transient wait, got %q (%v)", dbgOut.String(), err)
	}
	if dbgRow["severity"] != "DEBUG" || dbgRow["gatewayId"] != "gw-wait-pod" || dbgRow["error"] != "waiting for a stable pod set" {
		t.Fatalf("unexpected DEBUG row: %+v", dbgRow)
	}

	// Missing VM release prerequisites (empty/unknown chart fingerprint or missing owner)
	// are configuration/ownership failures, not transient guest waits, so they must log at WARN.
	ownerUID := "u-owner"
	for _, tc := range []struct {
		name    string
		chartFP string
		owner   *string
	}{
		{"unknown chart fingerprint", "unknown", &ownerUID},
		{"empty chart fingerprint", "", &ownerUID},
		{"missing owner", "chart-fp-1", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &deploymentReconciler{chartFP: tc.chartFP}
			err := d.convergeVMRelease(context.Background(), platformstate.GatewayRoot{
				GatewayID: "gw-vm-prereq",
				OwnerUID:  tc.owner,
			}, nil)
			if err == nil {
				t.Fatal("expected prerequisite error from convergeVMRelease")
			}
			var out, errBuf bytes.Buffer
			l := servicelogger.New("glm-controller", servicelogger.WithWriters(&out, &errBuf), servicelogger.WithLevel(servicelogger.LevelInfo))
			var ids []string
			recordGatewayConvergenceError(l, &ids, "gw-vm-prereq", "gateway", err)
			var row map[string]any
			if uerr := json.Unmarshal(errBuf.Bytes(), &row); uerr != nil {
				t.Fatalf("expected WARN log for %s, got stderr=%q stdout=%q (%v)", tc.name, errBuf.String(), out.String(), uerr)
			}
			if row["severity"] != "WARN" || row["message"] != "gateway convergence failed" || row["gatewayId"] != "gw-vm-prereq" {
				t.Fatalf("unexpected WARN row for %s: %+v", tc.name, row)
			}
		})
	}

	// Terminal pod failures, identity/label mismatches, and stale Pending pods must log at WARN.
	for _, tc := range []struct {
		name string
		pod  kube.K8sObject
	}{
		{
			name: "failed pod phase",
			pod: kube.K8sObject{
				Metadata: kube.ObjectMeta{UID: "u-fail", Name: "pod-fail", Labels: map[string]string{"gateway-id": "gw-pod"}},
				Status:   map[string]any{"phase": "Failed"},
			},
		},
		{
			name: "mismatched gateway-id label",
			pod: kube.K8sObject{
				Metadata: kube.ObjectMeta{UID: "u-mis", Name: "pod-mis", Labels: map[string]string{"gateway-id": "gw-other"}},
				Status:   map[string]any{"phase": "Running"},
			},
		},
		{
			name: "missing pod uid",
			pod: kube.K8sObject{
				Metadata: kube.ObjectMeta{Name: "pod-nouid", Labels: map[string]string{"gateway-id": "gw-pod"}},
				Status:   map[string]any{"phase": "Running"},
			},
		},
		{
			name: "stale pending pod past wait window",
			pod: kube.K8sObject{
				Metadata: kube.ObjectMeta{
					UID:               "u-stale",
					Name:              "pod-stale",
					CreationTimestamp: time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339),
					Labels:            map[string]string{"gateway-id": "gw-pod"},
				},
				Status: map[string]any{"phase": "Pending"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := observeSurgePods("gw-pod", []kube.K8sObject{tc.pod})
			if err == nil {
				t.Fatal("expected observeSurgePods error")
			}
			var out, errBuf bytes.Buffer
			l := servicelogger.New("glm-controller", servicelogger.WithWriters(&out, &errBuf), servicelogger.WithLevel(servicelogger.LevelInfo))
			var ids []string
			recordGatewayConvergenceError(l, &ids, "gw-pod", "gateway", err)
			var row map[string]any
			if uerr := json.Unmarshal(errBuf.Bytes(), &row); uerr != nil {
				t.Fatalf("expected WARN log for %s, got stderr=%q stdout=%q (%v)", tc.name, errBuf.String(), out.String(), uerr)
			}
			if row["severity"] != "WARN" || row["message"] != "gateway convergence failed" {
				t.Fatalf("unexpected WARN row for %s: %+v", tc.name, row)
			}
		})
	}

	// Higher-priority WARN failures in a pod set must not be masked by an earlier fresh Pending pod.
	freshPending := kube.K8sObject{
		Metadata: kube.ObjectMeta{
			UID:               "u-fresh",
			Name:              "pod-fresh",
			CreationTimestamp: time.Now().Add(-10 * time.Second).UTC().Format(time.RFC3339),
			Labels:            map[string]string{"gateway-id": "gw-pod"},
		},
		Status: map[string]any{"phase": "Pending"},
	}
	failedPod := kube.K8sObject{
		Metadata: kube.ObjectMeta{UID: "u-fail", Name: "pod-fail", Labels: map[string]string{"gateway-id": "gw-pod"}},
		Status:   map[string]any{"phase": "Failed"},
	}
	overduePending := kube.K8sObject{
		Metadata: kube.ObjectMeta{
			UID:               "u-overdue",
			Name:              "pod-overdue",
			CreationTimestamp: time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339),
			Labels:            map[string]string{"gateway-id": "gw-pod"},
		},
		Status: map[string]any{"phase": "Pending"},
	}
	for _, tc := range []struct {
		name string
		pods []kube.K8sObject
	}{
		{"fresh pending before failed pod", []kube.K8sObject{freshPending, failedPod}},
		{"failed pod before fresh pending", []kube.K8sObject{failedPod, freshPending}},
		{"fresh pending before overdue pending pod", []kube.K8sObject{freshPending, overduePending}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := observeSurgePods("gw-pod", tc.pods)
			if err == nil {
				t.Fatal("expected observeSurgePods error")
			}
			var out, errBuf bytes.Buffer
			l := servicelogger.New("glm-controller", servicelogger.WithWriters(&out, &errBuf), servicelogger.WithLevel(servicelogger.LevelInfo))
			var ids []string
			recordGatewayConvergenceError(l, &ids, "gw-pod", "gateway", err)
			var row map[string]any
			if uerr := json.Unmarshal(errBuf.Bytes(), &row); uerr != nil {
				t.Fatalf("expected WARN log for %s, got stderr=%q stdout=%q (%v)", tc.name, errBuf.String(), out.String(), uerr)
			}
			if row["severity"] != "WARN" || row["message"] != "gateway convergence failed" {
				t.Fatalf("unexpected WARN row for %s: %+v", tc.name, row)
			}
		})
	}

	// Missing surge client on a held guest release must log at WARN, while an unavailable
	// guest IP with a configured surge client stays a transient DEBUG wait.
	t.Run("held guest release missing surge client logs WARN", func(t *testing.T) {
		d := &deploymentReconciler{}
		err := d.verifyHeldGuestRelease(context.Background(), platformstate.GatewayRoot{GatewayID: "gw-held"}, nil, &compute.VmDescription{InternalIP: "10.0.0.5"}, "mig-1")
		if err == nil {
			t.Fatal("expected error when surge client is nil")
		}
		var out, errBuf bytes.Buffer
		l := servicelogger.New("glm-controller", servicelogger.WithWriters(&out, &errBuf), servicelogger.WithLevel(servicelogger.LevelInfo))
		var ids []string
		recordGatewayConvergenceError(l, &ids, "gw-held", "gateway", err)
		var row map[string]any
		if uerr := json.Unmarshal(errBuf.Bytes(), &row); uerr != nil {
			t.Fatalf("expected WARN log for missing surge client, got stderr=%q stdout=%q (%v)", errBuf.String(), out.String(), uerr)
		}
		if row["severity"] != "WARN" || row["message"] != "gateway convergence failed" {
			t.Fatalf("unexpected WARN row: %+v", row)
		}
	})

	t.Run("held guest release without private IP stays DEBUG wait", func(t *testing.T) {
		d := &deploymentReconciler{surge: &surge.SurgeRuntimeClient{}}
		err := d.verifyHeldGuestRelease(context.Background(), platformstate.GatewayRoot{GatewayID: "gw-held"}, nil, &compute.VmDescription{InternalIP: ""}, "mig-1")
		if err == nil {
			t.Fatal("expected wait error when guest IP is not yet private")
		}
		var out, errBuf bytes.Buffer
		l := servicelogger.New("glm-controller", servicelogger.WithWriters(&out, &errBuf), servicelogger.WithLevel(servicelogger.LevelInfo))
		var ids []string
		recordGatewayConvergenceError(l, &ids, "gw-held", "gateway", err)
		if out.Len() != 0 || errBuf.Len() != 0 {
			t.Fatalf("expected unavailable guest IP to stay off INFO/WARN, got stdout=%q stderr=%q", out.String(), errBuf.String())
		}
	})

	// Persistently ineligible VM release runtimes (missing record, owner mismatch,
	// overdue non-serving runtime) must log at WARN, while a fresh provisioning VM
	// with matching owner identity stays a DEBUG wait.
	vmRuntime := "gce-vm"
	builderSlug := "alice"
	baseRoot := platformstate.GatewayRoot{
		GatewayID:    "gw-vm",
		GatewayClass: "isolated",
		OwnerUID:     &ownerUID,
		BuilderSlug:  &builderSlug,
		UpdatedAt:    1_000_000,
	}
	matchingVM := &compute.VmDescription{
		ID:       "vm-1",
		Status:   "PROVISIONING",
		Metadata: map[string]string{"gateway-id": "gw-vm", "octogee-owner-uid": ownerUID},
	}
	matchingRT := &platformstate.FleetRegistryRecord{
		GatewayID:  "gw-vm",
		Runtime:    &vmRuntime,
		Lifecycle:  "provisioning",
		VM:         map[string]any{"instanceId": "vm-1", "status": "PROVISIONING", "updatedAt": int64(1_000_000)},
		VMInstance: map[string]any{"ownerUid": ownerUID, "builderSlug": builderSlug},
	}
	for _, tc := range []struct {
		name     string
		rt       *platformstate.FleetRegistryRecord
		vm       *compute.VmDescription
		now      int64
		wantWarn bool
	}{
		{"missing runtime record", nil, matchingVM, 1_010_000, true},
		{"owner metadata mismatch", matchingRT, &compute.VmDescription{ID: "vm-1", Status: "RUNNING", Metadata: map[string]string{"gateway-id": "gw-vm", "octogee-owner-uid": "u-other"}}, 1_010_000, true},
		{"overdue ineligible runtime past wait window", matchingRT, matchingVM, 1_000_000 + (6 * time.Minute).Milliseconds(), true},
		{"fresh provisioning owned runtime stays DEBUG", matchingRT, matchingVM, 1_000_000 + (30 * time.Second).Milliseconds(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := vmReleaseRuntimeError(baseRoot, tc.rt, tc.vm, tc.now)
			var out, errBuf bytes.Buffer
			l := servicelogger.New("glm-controller", servicelogger.WithWriters(&out, &errBuf), servicelogger.WithLevel(servicelogger.LevelInfo))
			var ids []string
			recordGatewayConvergenceError(l, &ids, "gw-vm", "gateway", err)
			if tc.wantWarn {
				var row map[string]any
				if uerr := json.Unmarshal(errBuf.Bytes(), &row); uerr != nil {
					t.Fatalf("expected WARN log for %s, got stderr=%q stdout=%q (%v)", tc.name, errBuf.String(), out.String(), uerr)
				}
				if row["severity"] != "WARN" || row["message"] != "gateway convergence failed" {
					t.Fatalf("unexpected WARN row for %s: %+v", tc.name, row)
				}
			} else if out.Len() != 0 || errBuf.Len() != 0 {
				t.Fatalf("expected %s to stay off INFO/WARN, got stdout=%q stderr=%q", tc.name, out.String(), errBuf.String())
			}
		})
	}
}
