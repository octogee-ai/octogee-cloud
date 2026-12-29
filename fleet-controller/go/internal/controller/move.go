package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
	"maps"
	"net"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	errMovePodNotReady     = errors.New("waiting for a unique ready gateway pod")
	errMoveRosterMounting  = errors.New("shared migration roster not settled")
	errBuilderAckRecovered = errors.New("builder handoff acknowledgment recovered")
)

var (
	healthyBuildRE  = regexp.MustCompile("^[0-9a-f]{40}$")
	builderCommitRE = regexp.MustCompile("^[0-9a-f]{40,64}$")
)

func (d *deploymentReconciler) migrationWorker(ctx context.Context) (migration.TransferWorker, error) {
	w := migration.TransferWorker{DB: d.store, Client: d.surge, Now: d.now, Recover: d.recoverTransfer, Finished: d.useFinishedImport, PrepareStores: d.prepareStores}
	w.Pod = platformstate.MigrationTransferLeasePod{Name: d.env["POD_NAME"], UID: d.env["POD_UID"]}
	if d.k8s == nil || w.Client == nil || w.Client.PrivateKey == "" || w.Pod.Name == "" || w.Pod.UID == "" {
		return w, errors.New("controller identity unavailable")
	}
	obj, ok, err := d.k8s.GetResource(ctx, "v1", "Pod", d.namespace, w.Pod.Name)
	if err != nil {
		return w, err
	}
	meta, _ := obj["metadata"].(map[string]any)
	status, _ := obj["status"].(map[string]any)
	if !ok || meta["name"] != w.Pod.Name || meta["uid"] != w.Pod.UID || meta["deletionTimestamp"] != nil || status["phase"] != "Running" {
		return w, errors.New("controller pod changed")
	}
	statuses, _ := status["containerStatuses"].([]any)
	for _, v := range statuses {
		c, _ := v.(map[string]any)
		state, _ := c["state"].(map[string]any)
		n, ok := c["restartCount"].(float64)
		if c["name"] == "glm-controller" && state["running"] != nil && ok && n >= 0 && n == float64(int(n)) {
			w.RestartCount = int(n)
			return w, nil
		}
	}
	return w, errors.New("controller incarnation unavailable")
}
func (d *deploymentReconciler) movePod(ctx context.Context, id string) (surge.SurgePod, error) {
	return d.readMovePod(ctx, id, false)
}
func (d *deploymentReconciler) gatewayPodsAcrossNamespaces(ctx context.Context, id string) ([]kube.K8sObject, string, error) {
	if d.k8s == nil {
		return nil, "", errors.New("gateway namespace unavailable")
	}
	namespaces := d.gatewayNamespaces()
	if len(namespaces) == 0 {
		if ns := strings.TrimSpace(d.k8s.Namespace); ns != "" {
			namespaces = []string{ns}
		} else {
			return nil, "", errors.New("gateway namespace unavailable")
		}
	}
	var matched []kube.K8sObject
	matchedNS := ""
	for _, ns := range namespaces {
		list, err := d.k8s.ListResources(ctx, "v1", "Pod", ns, "app=octogee-gateway,gateway-id="+id)
		if err != nil {
			return nil, "", err
		}
		if list.Items == nil || list.Metadata.Continue != "" {
			return nil, "", errors.New("incomplete gateway pod observation")
		}
		if len(list.Items) == 0 {
			continue
		}
		if matchedNS != "" && matchedNS != ns {
			return nil, "", fmt.Errorf("gateway %s pods exist in multiple namespaces (%s and %s)", id, matchedNS, ns)
		}
		matchedNS = ns
		for _, item := range list.Items {
			if item.Metadata.Namespace == "" {
				item.Metadata.Namespace = ns
			}
			matched = append(matched, item)
		}
	}
	if matchedNS == "" {
		matchedNS = namespaces[0]
	}
	return matched, matchedNS, nil
}

func (d *deploymentReconciler) resolveGatewayNamespaceForMove(ctx context.Context, id string) (string, error) {
	namespaces := d.gatewayNamespaces()
	if len(namespaces) <= 1 {
		return d.gatewayNS(), nil
	}
	if d.k8s != nil {
		items, ns, err := d.gatewayPodsAcrossNamespaces(ctx, id)
		if err != nil {
			return "", err
		}
		if len(items) > 0 {
			return ns, nil
		}
	}
	if d.runner != nil {
		current, conflicts, err := d.readDeployedInstances(ctx)
		if err != nil {
			return "", err
		}
		if conflictErr := conflicts[id]; conflictErr != nil {
			return "", conflictErr
		}
		if inst, ok := current[id]; ok {
			return d.targetNamespaceFor(&inst), nil
		}
	}
	return d.gatewayNS(), nil
}

func (d *deploymentReconciler) readMovePod(ctx context.Context, id string, allowHeld bool) (surge.SurgePod, error) {
	items, _, err := d.gatewayPodsAcrossNamespaces(ctx, id)
	if err != nil {
		return surge.SurgePod{}, err
	}
	pods, err := observeSurgePods(id, items)
	if err != nil {
		return surge.SurgePod{}, err
	}
	if len(pods) == 0 {
		return surge.SurgePod{}, errMovePodNotReady
	}
	if len(pods) != 1 || pods[0].GatewayContainerID == "" || pods[0].EdgeContainerID == "" || !net.ParseIP(pods[0].PodIP).IsPrivate() {
		return surge.SurgePod{}, errors.New("ambiguous gateway pod identity")
	}
	if !allowHeld && !pods[0].Ready {
		return surge.SurgePod{}, errMovePodNotReady
	}
	return pods[0], nil
}

func (d *deploymentReconciler) podsHoldNothing(ctx context.Context, id string) (bool, error) {
	if d.k8s == nil {
		return false, errors.New("gateway namespace unavailable")
	}
	namespaces := d.gatewayNamespaces()
	if len(namespaces) == 0 {
		if ns := strings.TrimSpace(d.k8s.Namespace); ns != "" {
			namespaces = []string{ns}
		} else {
			return false, errors.New("gateway namespace unavailable")
		}
	}
	for _, ns := range namespaces {
		list, err := d.k8s.ListResources(ctx, "v1", "Pod", ns, "app=octogee-gateway,gateway-id="+id)
		if err != nil {
			return false, err
		}
		if list.Items == nil || list.Metadata.Continue != "" {
			return false, errors.New("incomplete gateway pod observation")
		}
		for _, p := range list.Items {
			if p.Metadata.Labels["gateway-id"] != id {
				return false, errors.New("ambiguous gateway pod identity")
			}
			switch p.Status["phase"] {
			case "Pending", "Failed", "Succeeded":
			default:
				return false, nil
			}
		}
	}
	return true, nil
}

func (d *deploymentReconciler) checkReturningPod(ctx context.Context, s migration.MoveState, expected surge.SurgePod) error {
	// A cluster source restarts prelaunch OpenClaw without waiting for
	// readiness on unmount. The acknowledged pod must still be running
	// with the same containers and images. ReadMove rechecks runtime and
	// custody in the transaction that records completion.
	var active surge.SurgePod
	var err error
	if s.UnmountedSourcePodUID == "" {
		active, err = d.isolatedMovePod(ctx, s.Source, false)
	} else {
		if s.UnmountedSourcePodUID != expected.UID || s.Operation.CutoverCommittedAt == nil ||
			s.Transfer == nil || s.Transfer.RestoredTo != s.Request.To {
			return errors.New("unmount acknowledgement outside committed return")
		}
		active, err = d.readMovePod(ctx, s.Request.From, true)
		active.Ready = expected.Ready
	}
	if err != nil {
		return err
	}
	if active != expected {
		return errors.New("isolated migration endpoint changed")
	}
	return nil
}

func (d *deploymentReconciler) moveBuild(ctx context.Context, root platformstate.GatewayRoot, pod surge.SurgePod) (string, error) {
	return d.moveBuildFor(ctx, root, pod, false)
}
func (d *deploymentReconciler) moveBuildFor(ctx context.Context, root platformstate.GatewayRoot, pod surge.SurgePod, held bool) (string, error) {
	rel, err := d.store.Gateways.GetRelease(ctx, root.GatewayID, root.DesiredRelease)
	if err != nil {
		return "", err
	}
	rt, err := d.store.FleetRegistry.Get(ctx, root.GatewayID)
	if err != nil {
		return "", err
	}
	if rel == nil || rt == nil || rt.Release != root.DesiredRelease || root.GatewayClass == "shared" && value(rt.Runtime) == "gce-vm" || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) {
		return "", errors.New("shared release changed")
	}
	build, _ := rt.OpenClawHealthyBuild.(string)
	image := func(m map[string]any) string {
		return surge.ImmutableImage(textField(m, "imageRepository") + ":" + textField(m, "imageTag"))
	}
	edge, _ := rel.Payload["gatewayEdgeImage"].(map[string]any)
	gateway := rel.Payload
	if root.GatewayClass == "isolated" {
		gateway = isolatedReleaseImage(rel.Payload)
		if held {
			build = textField(rel.Payload, "openclawSourceSha")
		}
	}
	if !healthyBuildRE.MatchString(build) || rel.Payload["openclawSourceSha"] != build || image(gateway) == "" || image(edge) == "" || image(gateway) != surge.ImmutableImage(pod.ObservedGatewayImage) || image(edge) != surge.ImmutableImage(pod.ObservedEdgeImage) {
		return "", errors.New("installed shared release not verified")
	}
	return build, nil
}
func (d *deploymentReconciler) checkMoveRoster(ctx context.Context, id string, pod surge.SurgePod, source *migration.MoveState) error {
	return d.checkMoveEndpoint(ctx, id, pod, source, nil)
}

// A remount may be missing serving assignments. An unexpected or duplicate
// mount is a different failure and keeps the normal retry backoff.
func remountingRoster(rows []platformstate.GatewayAssignment, mounted []string) bool {
	if mounted == nil || len(mounted) >= len(rows) {
		return false
	}
	waiting := make(map[string]bool, len(rows))
	for _, a := range rows {
		if a.Slug == "" || waiting[a.Slug] || a.State != "serving" {
			return false
		}
		waiting[a.Slug] = true
	}
	for _, slug := range mounted {
		if !waiting[slug] {
			return false
		}
		delete(waiting, slug)
	}
	return true
}

func concurrentDrainRoster(rows []platformstate.GatewayAssignment, mounted []string, optionalState string) bool {
	required := make(map[string]bool, len(rows))
	optional := make(map[string]bool)
	for _, a := range rows {
		if a.Slug == "" || required[a.Slug] || optional[a.Slug] {
			return false
		}
		switch a.State {
		case "serving":
			required[a.Slug] = true
		case optionalState:
			optional[a.Slug] = true
		default:
			return false
		}
	}
	seen := make(map[string]bool, len(mounted))
	for _, slug := range mounted {
		if seen[slug] {
			return false
		}
		seen[slug] = true
		if required[slug] {
			delete(required, slug)
		} else if !optional[slug] {
			return false
		}
	}
	return len(required) == 0
}

func withoutOpenImport(rows []platformstate.GatewayAssignment, h *surge.SurgePodHealth) []string {
	mounted := h.MountedCustomers
	open := slices.DeleteFunc(slices.Clone(mounted), func(slug string) bool {
		return slices.ContainsFunc(rows, func(a platformstate.GatewayAssignment) bool { return a.Slug == slug })
	})
	if len(open) != 1 || h.FinishedImports[open[0]] == "" || !slices.Contains(h.MigratingIn, open[0]) {
		return mounted
	}
	return slices.DeleteFunc(slices.Clone(mounted), func(slug string) bool { return slug == open[0] })
}

func (d *deploymentReconciler) checkMoveEndpoint(ctx context.Context, id string, pod surge.SurgePod, source, incoming *migration.MoveState) error {
	rows, err := d.store.Gateways.ListAssignments(ctx, id, 0)
	if err != nil {
		return err
	}
	var h *surge.SurgePodHealth
	if source != nil && source.Request.From == id && source.Request.ReturnLease != "" && source.Source.Allocation != nil {
		h, err = d.surge.ReadReturningOwnerHealth(ctx, pod, id, source.Request.Slug, source.Source.Allocation.Generation)
	} else {
		h, err = d.surge.ReadPodHealth(ctx, pod, id)
	}
	if err != nil {
		return err
	}
	versionOK := reportedVersionMatchesImage(h.Version, pod.Image)
	if !versionOK && source != nil && source.Request.From == id && source.Source.DesiredStatus == "draining" && h.StartedAt > 0 {
		versionOK, err = d.drainingSourceVersion(ctx, source.Source, pod, h.Version)
		if err != nil {
			return err
		}
	}
	concurrentSharedDrain := incoming != nil && automaticSharedPolicy(*incoming) && (id == incoming.Request.From || id == incoming.Request.To)
	hasQuiescing := false
	hasMigrating := false
	unsettledRow := func(a platformstate.GatewayAssignment) bool {
		if a.State == "serving" {
			return false
		}
		if !concurrentSharedDrain || a.UID == incoming.Request.UID {
			return true
		}
		if id == incoming.Request.From && a.State == "quiescing" {
			hasQuiescing = true
			return false
		}
		if id == incoming.Request.To && a.State == "migrating" {
			hasMigrating = true
			return false
		}
		return true
	}
	if h.Status != "ready" || !h.HandoffReleased || !versionOK || slices.ContainsFunc(rows, unsettledRow) {
		return errSharedEndpointNotSettled
	}
	rosterOK := false
	if concurrentSharedDrain {
		optionalState, mounted := "quiescing", h.MountedCustomers
		if id == incoming.Request.To {
			optionalState, mounted = "migrating", withoutOpenImport(rows, h)
		}
		rosterOK = concurrentDrainRoster(rows, mounted, optionalState)
	} else {
		rosterOK = (&sharedSession{rows: rows}).exactRoster(h.MountedCustomers)
	}
	if !rosterOK {
		if strings.HasPrefix(id, "shared-") && len(h.MigratingIn) == 0 && h.TerminalTarget == nil && remountingRoster(rows, h.MountedCustomers) {
			return errMoveRosterMounting
		}
		return errors.New("shared migration roster mismatch")
	}
	if hasQuiescing {
		if err := d.checkConcurrentSourceQuiescing(ctx, id, incoming.Request.To, pod.UID, rows, incoming.Request.UID); err != nil {
			return err
		}
	}
	if len(h.MigratingIn) == 0 && h.TerminalTarget == nil && !hasMigrating {
		return nil
	}
	if incoming != nil && id == incoming.Request.To && pod.Ready {
		if automaticSharedPolicy(*incoming) && (h.BoundImportPins() || hasMigrating && h.BoundReady()) ||
			operatorSharedMovePolicy(*incoming) && h.BoundImportPins() {
			return d.checkCompletedImports(ctx, id, pod.UID, rows, h.MigratingIn, h.FinishedImports, incoming.Request.UID, incoming.Request.From)
		}
		if h.BoundImportPins() && incoming.Operation.Status == "pending" && incoming.Request.ReturnLease != "" && incoming.Source.GatewayClass == "isolated" && incoming.Target.GatewayClass == "shared" {
			return d.checkCompletedImports(ctx, id, pod.UID, rows, h.MigratingIn, h.FinishedImports, incoming.Request.UID, "")
		}
	}
	// A successful import leaves a timed eviction guard, and an isolated
	// resume retains a completed receipt. Only the serving owner can
	// carry this evidence into an isolated return or
	// the next move out of Shared. Peer guards require separate proof.
	unsettled := errors.New("migration source has unverified handoff evidence")
	if source == nil || source.Request.From != id || source.Operation.Status != "pending" ||
		(!h.OnlyOwnerImportPin(source.Request.Slug) && !h.BoundImportPins()) || !pod.Ready || source.Assignment.Revision == "" {
		return unsettled
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.confirm-source-pin", ReadOnly: true}, func(tx *platformstate.Store) error {
		live, err := migration.ReadMove(ctx, tx, source.Operation)
		if err != nil {
			return err
		}
		current, err := tx.Gateways.ListAssignments(ctx, id, 0)
		if err != nil {
			return err
		}
		if !slices.EqualFunc(rows, current, func(a, b platformstate.GatewayAssignment) bool { return a.UID == b.UID && a.Revision == b.Revision }) {
			return unsettled
		}
		a := live.Assignment
		activating := live.Request.BuilderLease != "" && live.Request.ReturnLease == "" && live.Source.GatewayClass == "shared" && live.Target.GatewayClass == "isolated" && h.BoundImportPins()
		sharedDrain := live.Request.BuilderLease == "" && live.Request.ReturnLease == "" && live.Source.GatewayClass == "shared" && live.Target.GatewayClass == "shared" && h.BoundImportPins()
		if !activating && !sharedDrain && !h.OnlyOwnerImportPin(live.Request.Slug) {
			return unsettled
		}
		imported := a.Source == "migrate-user" && a.Epoch >= 1
		if !imported && !((activating || sharedDrain) && a.Source == "onboarding" && a.Epoch >= 0 && !slices.Contains(h.MigratingIn, a.Slug)) {
			return unsettled
		}
		if live.Request.From != id || !sharedDrain && live.Request.ReturnLease == "" && live.Request.BuilderLease == "" ||
			!migration.SameGateway(live.Source, source.Source) || !migration.SameGateway(live.Target, source.Target) ||
			a.Epoch != source.Assignment.Epoch || a.State != "serving" || a.GatewayID != id ||
			a.Slug != source.Request.Slug || a.UID != source.Request.UID || a.Revision != source.Assignment.Revision ||
			live.Source.GatewayClass == "isolated" && len(rows) != 1 ||
			!slices.ContainsFunc(rows, func(r platformstate.GatewayAssignment) bool { return r.UID == a.UID && r.Revision == a.Revision }) {
			return unsettled
		}
		if activating || sharedDrain {
			return confirmImportPins(ctx, tx, id, pod.UID, current, h.MigratingIn, nil, "", "", &live)
		}
		if h.TerminalTarget != nil && *h.TerminalTarget != "surge-"+id+"-"+pod.UID {
			if err := migration.VerifyPreviousBuilderDelivery(ctx, tx, live, pod.UID, *h.TerminalTarget); err != nil {
				return err
			}
		}
		return excludeCompetingTransfers(ctx, tx, a, live.Operation.ID)
	})
}

func checkMigrationWake(ctx context.Context, tx *platformstate.Store, initial migration.MoveState, gateway platformstate.GatewayRoot, excluded bool) error {
	read := migration.ReadMove
	if excluded {
		read = migration.ReadLostMove
	}
	expected := initial.Operation
	// A successful source recovery may have moved this same claim to
	// rollback and restored the original assignment to serving.
	recovering := initial.TargetPodBacked && initial.Assignment.State == "quiescing" && gateway.GatewayID == initial.Request.To
	if recovering {
		current, err := tx.Journal.GetOperation(ctx, expected.ID)
		if err != nil {
			return err
		}
		if current == nil {
			return errors.New("migration disappeared before wake")
		}
		expected = *current
	}
	live, err := read(ctx, tx, expected)
	if err != nil {
		return err
	}
	restored := recovering && live.Assignment.State == "serving" && live.Assignment.GatewayID == initial.Request.From &&
		live.Assignment.Epoch == initial.Assignment.Epoch && live.Operation.CutoverCommittedAt == nil &&
		reflect.DeepEqual(live.Request, initial.Request)
	if (!restored && (live.Assignment.Revision != initial.Assignment.Revision || live.Operation.Revision != initial.Operation.Revision)) ||
		live.TargetPodBacked != initial.TargetPodBacked || !migration.SameGateway(live.Source, initial.Source) || !migration.SameGateway(live.Target, initial.Target) ||
		gateway.GatewayID != live.Source.GatewayID && gateway.GatewayID != live.Target.GatewayID {
		return errors.New("migration placement changed before wake")
	}
	return nil
}

func (d *deploymentReconciler) requestVMWakeForMigration(ctx context.Context, initial migration.MoveState, gateway platformstate.GatewayRoot, excluded bool) error {
	if gateway.GatewayClass != "isolated" || gateway.DesiredStatus != "running" {
		return nil
	}
	// A worker can pause during controller discovery. A current registry
	// revision alone does not authorize waking a reassigned guest.
	pending := false
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.request-vm-wake"}, func(tx *platformstate.Store) error {
		pending = false
		rt, err := tx.FleetRegistry.Get(ctx, gateway.GatewayID)
		if err != nil || rt == nil || rt.VMHome["idleSleep"] == nil {
			return err
		}
		if err := checkMigrationWake(ctx, tx, initial, gateway, excluded); err != nil {
			return err
		}
		pending = true
		receipt, ok := rt.VMHome["idleSleep"].(map[string]any)
		if !ok || receipt["wakeRequestedAt"] != nil {
			return nil
		}
		home, intent := maps.Clone(rt.VMHome), maps.Clone(receipt)
		intent["wakeRequestedAt"] = d.now().UnixMilli()
		home["idleSleep"] = intent
		return tx.FleetRegistry.Patch(ctx, gateway.GatewayID, map[string]any{"vmHome": home}, &platformstate.FleetRegistryFence{Revision: rt.Revision})
	})
	if err == nil && pending {
		return dependencyWaitError{err: migration.ErrWakePending}
	}
	return err
}

func (d *deploymentReconciler) ensurePodAwakeForMigration(ctx context.Context, source platformstate.GatewayRoot) error {
	if source.GatewayClass != "isolated" {
		return nil
	}
	ss, err := d.readSleepState(ctx, source.GatewayID)
	if err != nil || ss == nil || ss.SleepState == platformstate.SleepStateAwake {
		return err
	}
	switch ss.SleepState {
	case platformstate.SleepStateSleeping, platformstate.SleepStateWaking:
		if d.wakeGateway == nil {
			return errors.New("sleeping source builder cannot be woken: sleep wake orchestrator unavailable")
		}
		return d.wakeGateway(ctx, source.GatewayID, "migration")
	case platformstate.SleepStateSleepingPrep:
		return errors.New("source builder is preparing to sleep; retrying migration")
	default:
		return nil
	}
}

func (d *deploymentReconciler) sharedMove(ctx context.Context, op platformstate.OperationRecord) error {
	var initial migration.MoveState
	excluded := false
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "migration.prepare-shared"}, func(tx *platformstate.Store) error {
		var e error
		if initial, e = migration.ReadMove(ctx, tx, op); e == nil {
			return nil
		}
		lost, lostErr := migration.ReadLostMove(ctx, tx, op)
		if lostErr != nil {
			return e
		}
		initial, excluded = lost, true
		return nil
	})
	if err != nil {
		return d.finishExcludedActivation(ctx, op, err)
	}
	w, err := d.migrationWorker(ctx)
	if err != nil {
		return err
	}
	from, to := initial.Request.From, initial.Request.To
	building := initial.Request.BuilderLease != ""
	// An absent pod cannot help a cancellation. Only skip wake for a
	// rollback with positive proof. The pair check repeats that proof
	// before each effect, including the source-only schedule restore.
	writer, uncommittedDiskless := initial.DisklessTarget()
	targetGone := false
	if building && migration.RollingBack(op) && initial.TargetPodBacked {
		if uncommittedDiskless {
			e := d.provePriorDestinationPodGone(ctx, writer)
			if e != nil && !errors.Is(e, errOldDestinationPodPresent) {
				return e
			}
			targetGone = e == nil
		} else {
			targetGone, err = d.podsHoldNothing(ctx, to)
			if err != nil {
				return err
			}
		}
	}
	var wakeErr error
	if building && !targetGone {
		// Demand survives a missing or replaced Shared pod. Defer returning the
		// wait until the original source has had a chance to resume ingress.
		wakeErr = d.requestVMWakeForMigration(ctx, initial, initial.Target, excluded)
		if wakeErr != nil && !errors.Is(wakeErr, migration.ErrWakePending) {
			return wakeErr
		}
	}
	returning := initial.Request.ReturnLease != ""
	var src surge.SurgePod
	if returning && initial.Request.ReturnInstance != "" && op.CutoverCommittedAt != nil {
		raw, _ := json.Marshal(op.Output["sourceEndpoint"])
		if json.Unmarshal(raw, &src) != nil || src.UID != compute.GatewayVMPodName(from, initial.Request.ReturnInstance) {
			return errors.New("committed guest identity unavailable")
		}
	} else {
		if err := d.requestVMWakeForMigration(ctx, initial, initial.Source, excluded); err != nil {
			return err
		}
		if err := d.ensurePodAwakeForMigration(ctx, initial.Source); err != nil {
			return err
		}
		if returning {
			src, err = d.isolatedMovePod(ctx, initial.Source, true)
		} else {
			src, err = d.movePod(ctx, from)
		}
	}
	if err == nil && building && !targetGone {
		// Restore Shared before any synchronous pod wake can block ingress.
		err = migration.RecoverDrainedBuilder(ctx, w, initial, src, func(ctx context.Context, _ migration.MoveState) error {
			_, err := d.freshPods(ctx, from, []surge.SurgePod{src})
			return err
		})
	}
	// A missing or replaced Shared pod cannot be resumed. Still wake its
	// target for rollback. Revalidate in either case after source discovery.
	if building && !targetGone && wakeErr == nil && (err == nil || initial.TargetPodBacked) {
		if initial.TargetPodBacked {
			wakeErr = d.store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "migration.recheck-pod-wake"}, func(tx *platformstate.Store) error {
				return checkMigrationWake(ctx, tx, initial, initial.Target, excluded)
			})
		}
		if wakeErr == nil {
			wakeErr = d.ensurePodAwakeForMigration(ctx, initial.Target)
		}
		if err != nil && wakeErr != nil {
			err = errors.Join(err, wakeErr)
		}
	}
	if err != nil {
		if errors.Is(err, migration.ErrWakePending) {
			return dependencyWaitError{err: err}
		}
		return err
	}
	var dst surge.SurgePod
	if building && !targetGone {
		if wakeErr != nil {
			return wakeErr
		}
		dst, err = d.isolatedEndpoint(ctx, initial.Target, true, initial.Request.MigrationID)
	} else if !targetGone {
		dst, err = d.movePod(ctx, to)
	}
	if !targetGone && uncommittedDiskless && (excluded || err != nil || dst.UID != writer.UID) {
		// Its home was on that pod only. A replacement holds nothing and cannot
		// claim the home, so the move returns to the source without it.
		switch e := d.provePriorDestinationPodGone(ctx, writer); {
		case e == nil:
			dst, err, targetGone = surge.SurgePod{}, nil, true
		case err == nil || !errors.Is(e, errOldDestinationPodPresent):
			err = errors.Join(err, e)
		}
	}
	if err != nil && !uncommittedDiskless && !returning && migration.RollingBack(op) && (initial.Target.GatewayClass == "shared" || initial.TargetPodBacked) {
		gone, e := d.podsHoldNothing(ctx, to)
		if e != nil {
			return errors.Join(err, e)
		}
		if gone {
			dst, err, targetGone = surge.SurgePod{}, nil, true
		}
	}
	if err != nil {
		return err
	}
	if src.UID == dst.UID || src.PodIP == dst.PodIP || src.GatewayContainerID == dst.GatewayContainerID {
		return errors.New("shared endpoints overlap")
	}
	repaired := op.Input["sharedSourceRepairId"] != nil
	measured := false
	lastVMRevision := ""
	held := false
	check := func(ctx context.Context, s migration.MoveState) error {
		if targetGone {
			if !uncommittedDiskless && !migration.RollingBack(s.Operation) {
				return errors.New("target gateway has no pod outside a rollback")
			}
			if _, err := d.freshPods(ctx, from, []surge.SurgePod{src}); err != nil {
				return err
			}
			if uncommittedDiskless {
				return d.provePriorDestinationPodGone(ctx, writer)
			}
			gone, err := d.podsHoldNothing(ctx, to)
			if err != nil {
				return err
			}
			if !gone {
				return errors.New("target gateway pod returned during rollback")
			}
			return nil
		}
		var family string
		different := surge.ImmutableImage(src.ObservedGatewayImage) != surge.ImmutableImage(dst.ObservedGatewayImage)
		var sha, targetBuild string
		for _, pair := range []struct {
			root platformstate.GatewayRoot
			pod  surge.SurgePod
		}{{s.Source, src}, {s.Target, dst}} {
			if s.Request.ReturnInstance != "" && pair.root.GatewayID == from && s.Operation.CutoverCommittedAt != nil {
				rt, err := d.store.FleetRegistry.Get(ctx, from)
				if err != nil {
					return err
				}
				if rt == nil || rt.VM["instanceId"] != s.Request.ReturnInstance || rt.VM["internalIp"] != src.PodIP || rt.VMInstance["ownerUid"] != s.Request.UID || rt.VMInstance["builderSlug"] != s.Request.Slug {
					return errors.New("committed guest changed")
				}
				if s.Source.DesiredStatus == "paused" && !vmhealth.ReturnParkMatches(rt, &s.Operation, &s.User) {
					return errors.New("native return writer still running")
				}
			} else if s.Request.ReturnLease != "" && s.Request.ReturnInstance == "" && pair.root.GatewayID == from {
				if err := d.checkReturningPod(ctx, s, pair.pod); err != nil {
					return err
				}
			} else if pair.root.GatewayClass == "isolated" {
				migrationID := ""
				if building {
					migrationID = s.Request.MigrationID
				}
				// The pre-drain can wait 30s without changing the journal. Recheck
				// the isolated endpoint before taking the Shared Coach offline.
				probe := lastVMRevision != s.Operation.Revision || building && s.Assignment.State == "serving" && s.User.Fences.Migration["phase"] == "waiting"
				active, e := d.isolatedEndpoint(ctx, pair.root, probe, migrationID)
				if e != nil {
					return e
				}
				ready := active.Ready
				if building {
					active.Ready = pair.pod.Ready
				}
				if !reflect.DeepEqual(active, pair.pod) {
					return errors.New("isolated migration endpoint changed")
				}
				if building && probe {
					h, e := d.readBuilderTargetHealth(ctx, active, s)
					if e != nil {
						return e
					}
					scope := migrationID
					if s.Operation.Status == "pending" {
						scope = ""
					}
					held = validPrelaunch(pair.root, active, h, scope)
					if !held && (h.Status != "ready" || !h.HandoffReleased || !ready) {
						return errIsolatedActivationAuthority
					}
				}
				lastVMRevision = s.Operation.Revision
			} else if _, err := d.freshPods(ctx, pair.root.GatewayID, []surge.SurgePod{pair.pod}); err != nil {
				return err
			}
			if !migration.RollingBack(s.Operation) {
				build, err := d.moveBuildFor(ctx, pair.root, pair.pod, held && building && pair.root.GatewayID == to)
				if err != nil {
					return err
				}
				if sha != "" && sha != build {
					allowed := false
					if building || (returning && s.Request.Diskless) {
						var rErr error
						allowed, rErr = d.builderReleasesCompatible(ctx, s, building, returning, sha, build, true)
						if rErr != nil {
							return rErr
						}
					}
					if !allowed {
						return migration.ErrRuntimeDifferent
					}
				}
				if sha == "" {
					sha = build
				} else {
					targetBuild = build
				}
				if !measured {
					rel, err := d.store.Gateways.GetRelease(ctx, pair.root.GatewayID, pair.root.DesiredRelease)
					if err != nil {
						return err
					}
					if rel == nil {
						return errors.New("missing live gateway release")
					}
					profiles := nestedMap(rel.Payload, "profileImages")
					isolated := nestedMap(profiles, "isolated")
					if isolated == nil {
						isolated = nestedMap(profiles, "builder")
					}
					liveFamily := "none"
					if profiles != nil {
						_, digest, _ := strings.Cut(textField(isolated, "imageTag"), "@")
						if !digestPattern.MatchString(digest) {
							return errors.New("unverified builder image family")
						}
						liveFamily = digest
					}
					if family != "" && family != liveFamily {
						different = true
					}
					family = liveFamily
				}
			}

		}
		if !migration.RollingBack(s.Operation) {
			if (building || returning) && !measured {
				ok, err := d.builderReleasesCompatible(ctx, s, building, returning, sha, targetBuild, false)
				if err != nil {
					return err
				}
				if !ok {
					return errors.New("isolated release differs from shared guest family")
				}
			} else if (different || repaired && s.Operation.Status == "pending") && !measured {
				if err := d.measureSharedPair(ctx, s, src, dst); err != nil {
					return err
				}
			}
			measured = true
		}
		return nil
	}
	if op.Status == "pending" {
		// Only a verified recover-source child may switch from a durable
		// rebuild to a live handoff. Never fall back on a failed comparison.
		retry := op.Input["sharedRebuildRetryOf"] != nil || op.Input["sharedRebuildRetryAuditId"] != nil
		if repaired {
			if err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.verify-repaired-retry", ReadOnly: true}, func(tx *platformstate.Store) error {
				return verifyRepairedRetry(ctx, tx, initial, src, dst, d.now().UnixMilli())
			}); err != nil {
				return err
			}
		}
		if err := check(ctx, initial); err != nil {
			if repaired {
				return err
			}
			if !sharedRebuildPlanPolicy(initial) || (!errors.Is(err, migration.ErrRuntimeDifferent) && !errors.Is(err, migration.ErrRuntimeBudget)) {
				return err
			}
			return d.armSharedPlan(ctx, initial, src, dst, func() error {
				for _, end := range []struct {
					id     string
					pod    surge.SurgePod
					source *migration.MoveState
				}{{from, src, &initial}, {to, dst, nil}} {
					if e := d.checkMoveEndpoint(ctx, end.id, end.pod, end.source, &initial); e != nil {
						return e
					}
					if _, e := d.freshPods(ctx, end.id, []surge.SurgePod{end.pod}); e != nil {
						return e
					}
				}
				return nil
			})
		}
		if retry && !repaired {
			return errSharedSelection
		}
		if automaticSharedPolicy(initial) {
			if err := d.checkMoveEndpoint(ctx, from, src, &initial, &initial); err != nil {
				return err
			}
		} else if err := d.checkMoveRoster(ctx, from, src, &initial); err != nil {
			return err
		}
		if !held {
			if err := d.checkMoveEndpoint(ctx, to, dst, nil, &initial); err != nil {
				return err
			}
		}
	}
	if !targetGone && !migration.RollingBack(op) {
		if err := d.privateCoachCompatibility(ctx, initial, src, dst); err != nil {
			return err
		}
	}
	phaseOp := op
	if initial.Request.ReturnInstance != "" && phaseOp.Output["returnInstance"] == nil {
		out := maps.Clone(phaseOp.Output)
		if out == nil {
			out = map[string]any{}
		}
		out["returnInstance"] = initial.Request.ReturnInstance
		phaseOp.Output = out
	}
	sm := migration.SharedMove{VM: d.vm, VerifyRetry: func(ctx context.Context, tx *platformstate.Store, s migration.MoveState, now int64) error {
		return verifyRepairedRetry(ctx, tx, s, src, dst, now)
	}, ProveReplacement: func(ctx context.Context, state migration.MoveState, prior surge.SurgePod) error {
		if state.Request.To != to || state.Target.GatewayClass != "shared" {
			return errors.New("invalid old destination")
		}
		if err := d.provePriorDestinationPodGone(ctx, prior); err != nil {
			return err
		}
		return d.checkMoveRoster(ctx, to, dst, nil)
	}, Worker: w, Park: d.parkReturnedVM, Source: src, Target: dst, TargetGone: targetGone, TargetHeld: func() bool { return held }, CheckPair: check, Preflight: d.rehearseStores, RevertStores: d.revertStores, OnPhase: func(phase, status string, durationMs int64) {
		d.recordMigrationPhase(phaseOp, normalizeSharedMovePhase(phase), status, durationMs)
	}}
	err = sm.Run(ctx, op)
	if errors.Is(err, migration.ErrWakePending) {
		return dependencyWaitError{err: err}
	}
	return err
}

func (d *deploymentReconciler) provePriorDestinationPodGone(ctx context.Context, prior surge.SurgePod) error {
	if !controllerName.MatchString(prior.Name) || strings.TrimSpace(prior.UID) == "" {
		return errors.New("invalid old destination")
	}
	if d.k8s == nil {
		return errors.New("gateway namespace unavailable")
	}
	namespaces := d.gatewayNamespaces()
	if len(namespaces) == 0 {
		if ns := strings.TrimSpace(d.k8s.Namespace); ns != "" {
			namespaces = []string{ns}
		} else {
			return errors.New("gateway namespace unavailable")
		}
	}
	for _, ns := range namespaces {
		obj, found, err := d.k8s.GetResource(ctx, "v1", "Pod", ns, prior.Name)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		meta, _ := obj["metadata"].(map[string]any)
		uid := textField(meta, "uid")
		if meta["name"] != prior.Name || uid == "" {
			return errOldDestinationPodPresent
		}
		if uid == prior.UID && !priorPodVerifiedTerminal(obj) {
			return errOldDestinationPodPresent
		}
	}
	return nil
}

func containerStatusVerifiedTerminal(raw any) (string, bool) {
	c, _ := raw.(map[string]any)
	name := textField(c, "name")
	if name == "" {
		return "", false
	}
	state, _ := c["state"].(map[string]any)
	term, _ := state["terminated"].(map[string]any)
	if len(state) != 1 || strings.TrimSpace(textField(term, "containerID")) == "" {
		return "", false
	}
	finishedAt, err := time.Parse(time.RFC3339Nano, textField(term, "finishedAt"))
	if err != nil || finishedAt.IsZero() {
		return "", false
	}
	return name, true
}

func priorPodVerifiedTerminal(obj map[string]any) bool {
	status, _ := obj["status"].(map[string]any)
	phase := textField(status, "phase")
	if phase != "Failed" && phase != "Succeeded" {
		return false
	}
	statuses, _ := status["containerStatuses"].([]any)
	seen := map[string]bool{}
	for _, raw := range statuses {
		name, ok := containerStatusVerifiedTerminal(raw)
		if !ok || seen[name] {
			return false
		}
		seen[name] = true
	}
	if !seen["gateway"] || !seen["gateway-edge"] {
		return false
	}
	initStatuses, _ := status["initContainerStatuses"].([]any)
	seenInit := map[string]bool{}
	for _, raw := range initStatuses {
		name, ok := containerStatusVerifiedTerminal(raw)
		if !ok || seenInit[name] {
			return false
		}
		seenInit[name] = true
	}
	return true
}

var controllerName = regexp.MustCompile("^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$")

func (d *deploymentReconciler) priorControllerGone(ctx context.Context, task platformstate.MigrationTransferTask) (bool, error) {
	old := task.LeasePod
	if old == nil || !controllerName.MatchString(old.Name) || old.UID == "" {
		return false, errors.New("controller lease identity missing")
	}
	obj, ok, err := d.k8s.GetResource(ctx, "v1", "Pod", d.namespace, old.Name)
	if err != nil || !ok {
		return !ok && err == nil, err
	}
	meta, _ := obj["metadata"].(map[string]any)
	if meta["name"] != old.Name || textField(meta, "uid") == "" {
		return false, errors.New("invalid previous controller observation")
	}
	if meta["uid"] != old.UID {
		return true, nil
	}
	status, _ := obj["status"].(map[string]any)
	statuses, _ := status["containerStatuses"].([]any)
	for _, raw := range statuses {
		c, _ := raw.(map[string]any)
		n, ok := c["restartCount"].(float64)
		if c["name"] == "glm-controller" && ok && n >= 0 && n == float64(int(n)) && task.LeaseRestartCount != nil && *task.LeaseRestartCount >= 0 {
			return int(n) > *task.LeaseRestartCount, nil
		}
	}
	return false, nil
}
func (d *deploymentReconciler) reclaimableTransfer(ctx context.Context, task platformstate.MigrationTransferTask) error {
	if task.Status != "running" {
		return nil
	}
	gone, err := d.priorControllerGone(ctx, task)
	if err != nil {
		return err
	}
	own := task.LeasePod != nil && task.LeasePod.UID == d.env["POD_UID"] && task.LeasePod.Name == d.env["POD_NAME"]
	if !gone && !own {
		return errors.New("previous controller still owns transfer")
	}
	return nil
}

func validRecoveredBuilderAck(ack map[string]any, in migration.HandoffRequest, pod, attempt string) bool {
	commit, _ := ack["systemConfigCommit"].(string)
	return pod != "" && attempt != "" && ack["migrationId"] == in.MigrationID && ack["slug"] == in.Slug && ack["uid"] == in.UID && ack["gatewayId"] == in.To && ack["sourceGatewayId"] == in.From && ack["sourceEpoch"] == float64(in.Epoch) && ack["claimStartedAt"] == float64(in.ClaimStartedAt) && ack["targetPodUid"] == pod && ack["transferAttemptId"] == attempt && builderCommitRE.MatchString(commit)
}

func (d *deploymentReconciler) readBuilderMoveState(ctx context.Context, task platformstate.MigrationTransferTask) (migration.MoveState, bool, error) {
	var state migration.MoveState
	opID, ok := strings.CutPrefix(task.MigrationID, "mig-")
	if !ok || opID == "" {
		return state, false, nil
	}
	found := false
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.read-builder-recovery", ReadOnly: true}, func(tx *platformstate.Store) error {
		op, err := tx.Journal.GetOperation(ctx, opID)
		if err != nil || op == nil || op.Status != "running" || op.CutoverCommittedAt != nil || op.SchedulerHandoff["builderAcknowledgment"] != nil {
			return err
		}
		s, err := migration.ReadMove(ctx, tx, *op)
		if err != nil {
			return err
		}
		if s.Request.BuilderLease != "" && s.Assignment.State == "quiescing" && s.Target.Allocation != nil && s.Target.Allocation.LeaseID == s.Request.BuilderLease {
			state = s
			found = true
		}
		return nil
	})
	return state, found, err
}

func (d *deploymentReconciler) recoverBuilderHandoff(ctx context.Context, task platformstate.MigrationTransferTask, pod surge.SurgePod, s migration.MoveState, terminalTarget string) error {
	if terminalTarget != s.Request.MigrationID || task.Status == "running" && (task.LeaseOwner == nil || *task.LeaseOwner == "") {
		return errors.New("builder handoff recovery scope changed")
	}
	return d.recordBuilderReceipt(ctx, task, pod, s, 15*time.Second)
}

func (d *deploymentReconciler) recordBuilderReceipt(ctx context.Context, task platformstate.MigrationTransferTask, pod surge.SurgePod, s migration.MoveState, timeout time.Duration) error {
	in := s.Request
	if task.Kind != "gateway-rsync-transfer" || task.Mode != "final" || task.Status != "running" && task.Status != "failed" ||
		task.MigrationID != in.MigrationID || task.Slug != in.Slug || task.SourceGatewayID != in.From || task.TargetGatewayID != in.To ||
		task.StartedAt < in.ClaimStartedAt || task.Attempt < 1 || task.AttemptID == "" || task.Revision == "" ||
		in.BuilderLease == "" || s.Operation.Status != "running" || s.Operation.CutoverCommittedAt != nil || s.Operation.SchedulerHandoff["builderAcknowledgment"] != nil ||
		s.Assignment.State != "quiescing" || s.Operation.Output["targetPodUid"] != pod.UID || pod.UID == "" {
		return errors.New("builder handoff recovery scope changed")
	}
	at := surge.MoveEndpoint{Pod: pod, GatewayID: in.To, Slug: in.Slug, MigrationID: in.MigrationID}
	resp, err := d.surge.RebuildRequest(ctx, at, "finish-rsync-import", map[string]any{
		"mode":                      "final",
		"rpcPhase":                  "finish-rsync-import",
		"transferAttemptId":         task.AttemptID,
		"acknowledgeBuilderHandoff": true,
		"readBuilderHandoffOnly":    true,
	}, timeout)
	if err != nil {
		return err
	}
	imported, _ := resp["imported"].(bool)
	ack, _ := resp["builderHandoff"].(map[string]any)
	if !imported || resp["migrationId"] != in.MigrationID || resp["slug"] != in.Slug || textField(resp, "verificationPending") != "" || !validRecoveredBuilderAck(ack, in, pod.UID, task.AttemptID) {
		return errors.New("builder handoff receipt did not match active claim")
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.recover-builder-ack"}, func(tx *platformstate.Store) error {
		op, err := tx.Journal.GetOperation(ctx, in.OperationID)
		if err != nil {
			return err
		}
		if op == nil || op.StartedAt == nil || *op.StartedAt != in.ClaimStartedAt || op.Status != "running" || op.CutoverCommittedAt != nil || op.SchedulerHandoff == nil || op.SchedulerHandoff["builderAcknowledgment"] != nil || op.Output["targetPodUid"] != pod.UID {
			return errors.New("builder claim changed")
		}
		liveState, err := migration.ReadMove(ctx, tx, *op)
		if err != nil {
			return err
		}
		if migration.RollingBack(*op) {
			return errors.New("builder claim changed")
		}
		if liveState.Request.BuilderLease != in.BuilderLease || liveState.Request.Epoch != in.Epoch || liveState.Assignment.State != "quiescing" {
			return errors.New("builder custody changed")
		}
		liveTask, err := tx.MigrationTasks.Get(ctx, task.ID)
		if err != nil {
			return err
		}
		if liveTask == nil || liveTask.Revision != task.Revision || liveTask.Status != task.Status || liveTask.Attempt != task.Attempt || liveTask.AttemptID != task.AttemptID {
			return errors.New("builder transfer claim changed")
		}
		if liveTask.Status == "failed" {
			// Reopen the same attempt so its receipt finishes it like any other.
			owner := d.env["POD_UID"] + ":receipt"
			reopened := *liveTask
			reopened.Status, reopened.LeaseOwner, reopened.CompletedAt, reopened.Error = "running", &owner, nil, nil
			if err := tx.MigrationTasks.Claim(ctx, reopened, liveTask.Revision, false); err != nil {
				return err
			}
			liveTask = &reopened
		}
		if liveTask.LeaseOwner == nil || *liveTask.LeaseOwner == "" {
			return errors.New("builder transfer claim changed")
		}
		claim := platformstate.MigrationTransferClaim{Attempt: liveTask.Attempt, AttemptID: liveTask.AttemptID, LeaseOwner: *liveTask.LeaseOwner}
		if err := tx.MigrationTasks.Finish(ctx, liveTask.ID, claim, d.now().UnixMilli(), nil); err != nil {
			return err
		}
		handoff := maps.Clone(op.SchedulerHandoff)
		handoff["builderAcknowledgment"] = ack
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"schedulerHandoff": handoff}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt})
	})
}

func (d *deploymentReconciler) recoverTransfer(ctx context.Context, task platformstate.MigrationTransferTask, pod surge.SurgePod) error {
	if err := d.reclaimableTransfer(ctx, task); err != nil {
		return err
	}
	if pod == (surge.SurgePod{}) {
		return nil
	}
	h, err := d.surge.ReadPodHealth(ctx, pod, task.TargetGatewayID)
	if (err != nil || h.TerminalTarget != nil) && task.Mode == "final" && (task.Status == "running" || task.Status == "failed") {
		if s, ok, sErr := d.readBuilderMoveState(ctx, task); sErr == nil && ok && s.Target.Allocation != nil && s.Target.Allocation.LeaseID == s.Request.BuilderLease && s.Operation.Output["targetPodUid"] == pod.UID {
			terminal := ""
			if err == nil && h.TerminalTarget != nil {
				terminal = *h.TerminalTarget
			} else if err != nil {
				at := surge.MoveEndpoint{Pod: pod, GatewayID: s.Request.To, Slug: s.Request.Slug, MigrationID: s.Request.MigrationID}
				if released, rErr := d.surge.ReadReleasedOwnerHealth(ctx, at, s.Target.Allocation.Generation); rErr == nil && released != nil && released.TerminalTarget != nil {
					terminal = *released.TerminalTarget
				}
			}
			if terminal != "" {
				if recErr := d.recoverBuilderHandoff(ctx, task, pod, s, terminal); recErr != nil {
					return recErr
				}
				return errBuilderAckRecovered
			}
		}
	}
	if err != nil {
		return err
	}
	if !h.AttemptFencing || h.TerminalTarget != nil {
		return errors.New("transfer attempt fencing unavailable")
	}
	return nil
}

// useFinishedImport settles a final attempt whose reply was lost. The target
// refuses every later attempt, so its import has to be used first.
func (d *deploymentReconciler) useFinishedImport(ctx context.Context, task platformstate.MigrationTransferTask, pod surge.SurgePod) error {
	s, ok, err := d.readBuilderMoveState(ctx, task)
	if err != nil {
		return err
	}
	if !ok || migration.RollingBack(s.Operation) || s.Operation.Output["targetPodUid"] != pod.UID {
		return nil
	}
	if err := d.recordBuilderReceipt(ctx, task, pod, s, 330*time.Second); err != nil {
		if noBuilderReceipt(err) {
			return nil
		}
		return err
	}
	return errBuilderAckRecovered
}

func noBuilderReceipt(err error) bool {
	var se *surge.SchedulerError
	return errors.As(err, &se) && se.Status == 404 && (se.Code == "Builder handoff acknowledgment unavailable" || se.Code == "superseded transfer attempt")
}

func isolatedReleaseImage(payload map[string]any) map[string]any {
	profiles := nestedMap(payload, "profileImages")
	if img := nestedMap(profiles, "isolated"); img != nil {
		return img
	}
	return nestedMap(profiles, "builder")
}

func (d *deploymentReconciler) isolatedMovePod(ctx context.Context, root platformstate.GatewayRoot, provider bool) (surge.SurgePod, error) {
	return d.isolatedEndpoint(ctx, root, provider, "")
}
func (d *deploymentReconciler) isolatedEndpoint(ctx context.Context, root platformstate.GatewayRoot, provider bool, migrationID string) (surge.SurgePod, error) {
	var empty surge.SurgePod
	id := root.GatewayID
	rt, err := d.store.FleetRegistry.Get(ctx, id)
	if err != nil {
		return empty, err
	}
	if rt == nil {
		return empty, errIsolatedTargetNotDeployed
	}
	if value(rt.Runtime) == "cluster" && rt.VM == nil && rt.VMInstance == nil {
		return d.readMovePod(ctx, id, migrationID != "")
	}
	if value(rt.Runtime) != "gce-vm" {
		return empty, errors.New("isolated runtime changed")
	}
	invalid := errIsolatedGuestNotCurrent
	rel, err := d.store.Gateways.GetRelease(ctx, id, root.DesiredRelease)
	if err != nil {
		return empty, err
	}
	bundle, _, err := d.store.Gateways.GetVMRuntime(ctx, id)
	if err != nil {
		return empty, err
	}
	now := d.now().UnixMilli()
	held := migrationID != "" && heldGuest(root, rt, rel, bundle, now, migrationID)
	recoveryBlocked := vmhealth.BootRecoveryBlocked(rt) && !(held && vmhealth.UnavailableBootSample(rt, now))
	ip, instance := textField(rt.VM, "internalIp"), textField(rt.VM, "instanceId")
	if rel == nil || !guestID.MatchString(instance) || !net.ParseIP(ip).IsPrivate() || rt.Release != root.DesiredRelease || recoveryBlocked || rt.VMStopOnPark != nil || rt.VMInstance["ownerUid"] != value(root.OwnerUID) || rt.VMInstance["builderSlug"] != value(root.BuilderSlug) || number(rt.VMInstance["replicas"]) != 1 || !guestReady(root, rt, rel, bundle, now) && !held {
		return empty, invalid
	}
	if provider {
		vm, err := operateVM(ctx, d.vm, root, *rt, "observe", nil)
		if err != nil {
			return empty, err
		}
		if recoveryBlocked || rt.Lifecycle != "serving" || !currentOwnerVMIdentity(root, rt, vm) {
			return empty, invalid
		}
		bridge, err := d.bridgeIP(ctx)
		if err != nil {
			return empty, err
		}
		if err := verifyPinnedBundle(root, bundle, rel, bridge); err != nil {
			return empty, err
		}
	}
	name := compute.GatewayVMPodName(id, instance)
	gateway, edge := adminapi.GuestImageRefs(rel.Payload)
	image := isolatedReleaseImage(rel.Payload)
	return surge.SurgePod{UID: name, Name: name, PodIP: ip, Ready: true, GatewayContainerRunning: true, Image: textField(image, "imageRepository") + ":" + textField(image, "imageTag"), ObservedGatewayImage: gateway, ObservedEdgeImage: edge, GatewayContainerID: name + "/gateway", EdgeContainerID: name + "/gateway-edge"}, nil
}

func (d *deploymentReconciler) parkReturnedVM(ctx context.Context, s migration.MoveState, stop *compute.GuestDisks, check func(context.Context) error) error {
	in := s.Request
	refuse := errors.New("native return guest authority changed")
	if in.ReturnLease == "" || in.ReturnInstance == "" || s.Operation.CutoverCommittedAt == nil || s.Source.DesiredStatus != "running" || s.Assignment.State != "serving" || s.Assignment.GatewayID != in.To || check == nil {
		return refuse
	}
	rt, err := d.store.FleetRegistry.Get(ctx, in.From)
	if err != nil {
		return err
	}
	if !vmhealth.ReleasedReturnCheckpoint(rt, &s.Operation) || rt.VM["instanceId"] != in.ReturnInstance {
		return refuse
	}
	vm, err := operateVM(ctx, d.vm, s.Source, *rt, "observe", nil)
	if err != nil {
		return err
	}
	if rt.VMInstance["ownerUid"] != in.UID || rt.VMInstance["builderSlug"] != in.Slug || number(rt.VMInstance["replicas"]) != 1 || rt.VMStopOnPark != nil || !adminapi.CurrentBuilderHome(&s.Source, rt, &s.User) || !d.promotedInstance(rt, vm) {
		return refuse
	}
	if vm.Status != "SUSPENDED" && vm.Status != "RUNNING" && !(stop != nil && vm.Status == "TERMINATED") || vm.Status != "TERMINATED" && vmhealth.ReturnCheckpointMissed(rt, &s.Operation) {
		return refuse
	}
	verifier, ok := d.vm.(diskVerifier)
	if !ok || checkVMStorage(s.Source, &s.User) != nil {
		return refuse
	}
	proof, err := verifier.VerifiedGuestDisks(ctx, *vm, in.UID, in.From)
	if err != nil {
		return err
	}
	if !guestID.MatchString(textField(proof.Home, "id")) || textField(proof.Home, "source") == "" || proof.Home["id"] != s.User.Home.HomeDisk["id"] || proof.Home["source"] != s.User.Home.HomeDisk["source"] {
		return refuse
	}
	if err := check(ctx); err != nil {
		return err
	}
	if stop != nil {
		if !guestID.MatchString(proof.BootDiskID) || !guestID.MatchString(proof.BootImageID) {
			return refuse
		}
		if vm.Status != "TERMINATED" {
			if err := d.vm.Stop(ctx, vm.Zone, vm.Name); err != nil {
				return err
			}
		}
	} else if vm.Status == "RUNNING" {
		if err := d.vm.Suspend(ctx, vm.Zone, vm.Name); err != nil {
			return err
		}
	}
	vm, err = operateVM(ctx, d.vm, s.Source, *rt, "observe", nil)
	if err != nil {
		return err
	}
	if stop != nil {
		if vm.Status != "TERMINATED" {
			return errWaitingForVMStop
		}
		after, err := verifier.VerifiedGuestDisks(ctx, *vm, in.UID, in.From)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(after, proof) {
			return refuse
		}
		*stop = after
	} else if vm.Status != "SUSPENDED" {
		return errWaitingForVMSuspension
	}
	return check(ctx)
}

// The native guest settles the process gate before it acknowledges the
// final import. A running migration may use that receipt after the ACK and
// completed transfer were persisted together. Active transfers stay strict.
func (d *deploymentReconciler) readBuilderTargetHealth(ctx context.Context, pod surge.SurgePod, s migration.MoveState) (*surge.SurgePodHealth, error) {
	in, op, a := s.Request, s.Operation, s.Target.Allocation
	if op.Status != "running" || op.SchedulerHandoff["builderAcknowledgment"] == nil || a == nil || in.BuilderLease == "" || a.LeaseID != in.BuilderLease {
		h, err := d.surge.ReadPodHealth(ctx, pod, in.To)
		if err != nil && op.SchedulerHandoff["builderAcknowledgment"] == nil && a != nil && in.BuilderLease != "" && a.LeaseID == in.BuilderLease {
			at := surge.MoveEndpoint{Pod: pod, GatewayID: in.To, Slug: in.Slug, MigrationID: in.MigrationID}
			if migration.RollingBack(op) {
				if unreserved, uErr := d.surge.ReadUnreservedHeldOwnerHealth(ctx, at, a.Generation); uErr == nil {
					return unreserved, nil
				}
			} else if op.Status == "running" && op.CutoverCommittedAt == nil {
				if released, rErr := d.surge.ReadReleasedOwnerHealth(ctx, at, a.Generation); rErr == nil && released != nil && released.TerminalTarget != nil {
					task, tErr := d.store.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(in.MigrationID, "final"))
					if tErr == nil && task != nil && (task.Status == "running" || task.Status == "failed") && d.reclaimableTransfer(ctx, *task) == nil {
						if recErr := d.recoverBuilderHandoff(ctx, *task, pod, s, *released.TerminalTarget); recErr != nil {
							return nil, recErr
						}
						return nil, errBuilderAckRecovered
					}
				}
			}
		}
		return h, err
	}
	at := surge.MoveEndpoint{Pod: pod, GatewayID: in.To, Slug: in.Slug, MigrationID: in.MigrationID}
	h, err := d.surge.ReadReleasedOwnerHealth(ctx, at, a.Generation)
	if err != nil || h.TerminalTarget == nil {
		return h, err
	}
	err = d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.verify-terminal-receipt", ReadOnly: true}, func(tx *platformstate.Store) error {
		current, err := migration.ReadMove(ctx, tx, op)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(current.Request, in) || !migration.SameGateway(current.Target, s.Target) || current.Assignment.Revision != s.Assignment.Revision || !reflect.DeepEqual(current.Operation.SchedulerHandoff, op.SchedulerHandoff) {
			return errors.New("builder terminal handoff changed")
		}
		return migration.VerifyBuilderDelivery(ctx, tx, current.Operation, in, pod.UID)
	})
	if err != nil {
		return nil, err
	}
	return h, nil
}

func (d *deploymentReconciler) checkUncommittedBuilderTarget(ctx context.Context, gatewayID, migrationID, slug, expectedPodUID, attemptID string) error {
	unverified := func(reason string) error {
		return &migration.CancelRefusal{Code: "target-unverified", Reason: reason}
	}
	committed := func(reason string) error {
		return &migration.CancelRefusal{Code: "move-committed", Reason: reason}
	}
	if d.surge == nil || d.store == nil {
		return unverified("this controller cannot query the isolated target")
	}
	root, err := d.store.Gateways.GetRoot(ctx, gatewayID)
	if err != nil {
		return err
	}
	if root == nil || root.GatewayClass != "isolated" || root.DesiredStatus != "running" || root.Allocation == nil || value(root.BuilderSlug) != slug {
		return unverified("the isolated target changed before its uncommitted state could be verified")
	}
	pod, err := d.isolatedEndpoint(ctx, *root, true, migrationID)
	if err != nil || pod.UID == "" || pod.UID != expectedPodUID {
		return unverified("the target endpoint could not be verified before rolling back the final copy")
	}
	at := surge.MoveEndpoint{GatewayID: gatewayID, Pod: pod, MigrationID: migrationID, Slug: slug}
	h, err := d.surge.ReadPodHealth(ctx, pod, gatewayID)
	if err != nil {
		unreserved, uErr := d.surge.ReadUnreservedHeldOwnerHealth(ctx, at, root.Allocation.Generation)
		if uErr != nil {
			if released, rErr := d.surge.ReadReleasedOwnerHealth(ctx, at, root.Allocation.Generation); rErr == nil && released != nil && released.TerminalTarget != nil {
				return committed("the target already released the Builder handoff; the move can only finish forward")
			}
			return unverified("the target readiness could not be verified as uncommitted")
		}
		h = unreserved
	}
	if h == nil {
		return unverified("the target readiness could not be verified as uncommitted")
	}
	if h.TerminalTarget != nil || slices.Contains(h.MountedCustomers, slug) {
		return committed("the target already mounted the user; the move can only finish forward")
	}
	if attemptID != "" {
		_, ackErr := d.surge.RebuildRequest(ctx, at, "finish-rsync-import", map[string]any{
			"mode":                      "final",
			"rpcPhase":                  "finish-rsync-import",
			"transferAttemptId":         attemptID,
			"acknowledgeBuilderHandoff": true,
			"readBuilderHandoffOnly":    true,
		}, 15*time.Second)
		if ackErr == nil {
			return committed("the target has already acknowledged the Builder handoff; the move can only finish forward")
		}
		if !noBuilderReceipt(ackErr) {
			return unverified("the target Builder handoff state could not be verified as uncommitted")
		}
	}
	return nil
}

func (d *deploymentReconciler) builderReleasesCompatible(ctx context.Context, s migration.MoveState, building, returning bool, sourceBuild, targetBuild string, liveBuildMismatch bool) (bool, error) {
	fromRel, err := d.store.Gateways.GetRelease(ctx, s.Request.From, s.Source.DesiredRelease)
	if err != nil {
		return false, err
	}
	toRel, err := d.store.Gateways.GetRelease(ctx, s.Request.To, s.Target.DesiredRelease)
	if err != nil {
		return false, err
	}
	if fromRel == nil || toRel == nil {
		return false, nil
	}
	if !liveBuildMismatch && adminapi.SameGuestImages(fromRel.Payload, toRel.Payload) {
		return true, nil
	}
	if returning && s.Request.Diskless && adminapi.EphemeralHomeReturn(s.Source, s.Target) &&
		adminapi.SameGuestImages(fromRel.Payload, fromRel.Payload) && adminapi.SameGuestImages(toRel.Payload, toRel.Payload) &&
		sourceBuild != "" && targetBuild != "" &&
		fromRel.Payload["openclawSourceSha"] == sourceBuild && toRel.Payload["openclawSourceSha"] == targetBuild &&
		(!liveBuildMismatch || sourceBuild != targetBuild) {
		return true, nil
	}
	if building {
		return d.upgradedParkedBuilderFamily(ctx, s, fromRel.Payload, toRel)
	}
	return false, nil
}

func sameUpgradedParkedOpenClaw(sharedPayload, isolatedPayload map[string]any) bool {
	if !adminapi.SameGuestImages(isolatedPayload, isolatedPayload) || !adminapi.SameGuestImages(sharedPayload, sharedPayload) {
		return false
	}
	if isolatedPayload["openclawSourceSha"] == sharedPayload["openclawSourceSha"] {
		return true
	}
	v := adminapi.PayloadOpenClawVersion(isolatedPayload)
	return v != "" && v == adminapi.PayloadOpenClawVersion(sharedPayload)
}

func (d *deploymentReconciler) upgradedParkedBuilderFamily(ctx context.Context, s migration.MoveState, sharedPayload map[string]any, isolated *platformstate.GatewayRelease) (bool, error) {
	op, in := s.Operation, s.Request
	if op.Status != "running" || in.BuilderLease == "" || s.TargetPodBacked || in.Diskless ||
		in.ReturnLease != "" || in.ReturnInstance != "" || op.Input["source"] != "builder-activation-lease" ||
		s.Target.GatewayClass != "isolated" || s.Target.LiveRelease == nil || *s.Target.LiveRelease != s.Target.DesiredRelease ||
		isolated == nil || isolated.GatewayID != in.To || isolated.Release != s.Target.DesiredRelease || isolated.Release <= 1 ||
		isolated.PayloadHash != helm.CanonicalFingerprint(isolated.Payload) ||
		!sameUpgradedParkedOpenClaw(sharedPayload, isolated.Payload) {
		return false, nil
	}
	if op.CutoverCommittedAt != nil && number(op.Output["reboundTargetRelease"]) != int64(isolated.Release) {
		return false, nil
	}
	claimAt := number(op.StallPark["claimStartedAt"])
	parkedAt := number(op.StallPark["parkedAt"])
	resumedAt := number(op.StallPark["resumedAt"])
	if op.StallPark == nil || claimAt <= 0 || claimAt != in.ClaimStartedAt || parkedAt < claimAt || resumedAt < parkedAt {
		return false, nil
	}
	ops, err := d.store.Journal.ListOperationsByGateway(ctx, in.To, 50)
	if err != nil {
		return false, err
	}
	cur := isolated
	for range 16 {
		if cur.SourceRelease == nil {
			return false, nil
		}
		prevRel := *cur.SourceRelease
		if prevRel < 1 || prevRel >= cur.Release {
			return false, nil
		}
		rolled := false
		for _, roll := range ops {
			if roll.Kind != "rollout" || (roll.GatewayID != nil && *roll.GatewayID != in.To) ||
				roll.Input["gatewayId"] != in.To || number(roll.Input["targetRelease"]) != int64(cur.Release) ||
				roll.CreatedAt < in.ClaimStartedAt {
				continue
			}
			if cur.Release == isolated.Release && (roll.Status != "succeeded" || roll.CompletedAt == nil ||
				roll.CancellationRequestedAt != nil || roll.SupersededBy != nil) {
				continue
			}
			rolled = true
			break
		}
		if !rolled {
			return false, nil
		}
		prev, err := d.store.Gateways.GetRelease(ctx, in.To, prevRel)
		if err != nil {
			return false, err
		}
		if prev == nil || prev.GatewayID != in.To || prev.Release != prevRel || prev.PayloadHash != helm.CanonicalFingerprint(prev.Payload) {
			return false, nil
		}
		if adminapi.SameGuestImages(sharedPayload, prev.Payload) {
			return true, nil
		}
		if prevRel == 1 {
			return false, nil
		}
		cur = prev
	}
	return false, nil
}
