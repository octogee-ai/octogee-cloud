package controller

import (
	"cmp"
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
	errMovePodNotReady     = convergenceWait("waiting for a unique ready gateway pod")
	errMoveRosterMounting  = errors.New("shared migration roster not settled")
	errBuilderAckRecovered = errors.New("builder handoff acknowledgment recovered")
)

var healthyBuildRE = regexp.MustCompile("^[0-9a-f]{40}$")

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
	if n, found := controllerRestart(status, true); found {
		w.RestartCount = n
		return w, nil
	}
	return w, errors.New("controller incarnation unavailable")
}

// A previous incarnation need not still be running to prove a restart.
func controllerRestart(status map[string]any, requireRunning bool) (int, bool) {
	statuses, _ := status["containerStatuses"].([]any)
	for _, v := range statuses {
		c, _ := v.(map[string]any)
		state, _ := c["state"].(map[string]any)
		n, ok := c["restartCount"].(float64)
		if c["name"] == "glm-controller" && ok && n >= 0 && n == float64(int(n)) && (!requireRunning || state["running"] != nil) {
			return int(n), true
		}
	}
	return 0, false
}

func (d *deploymentReconciler) movePod(ctx context.Context, id string) (surge.SurgePod, error) {
	return d.readMovePod(ctx, id, false)
}

// All namespace proofs must include legacy gateways and fail on partial lists.
func (d *deploymentReconciler) eachMoveNamespace(visit func(string) error) error {
	if d.k8s == nil {
		return errors.New("gateway namespace unavailable")
	}
	namespaces := d.gatewayNamespaces()
	if len(namespaces) == 0 {
		ns := strings.TrimSpace(d.k8s.Namespace)
		if ns == "" {
			return errors.New("gateway namespace unavailable")
		}
		namespaces = []string{ns}
	}
	for _, ns := range namespaces {
		if err := visit(ns); err != nil {
			return err
		}
	}
	return nil
}

func (d *deploymentReconciler) eachMovePodList(ctx context.Context, id string, visit func(string, []kube.K8sObject) error) error {
	return d.eachMoveNamespace(func(ns string) error {
		list, err := d.k8s.ListResources(ctx, "v1", "Pod", ns, "app=octogee-gateway,gateway-id="+id)
		if err != nil {
			return err
		}
		if list.Items == nil || list.Metadata.Continue != "" {
			return errors.New("incomplete gateway pod observation")
		}
		if len(list.Items) == 0 {
			return nil
		}
		return visit(ns, list.Items)
	})
}

func (d *deploymentReconciler) gatewayPodsAcrossNamespaces(ctx context.Context, id string) ([]kube.K8sObject, string, error) {
	var matched []kube.K8sObject
	matchedNS := ""
	err := d.eachMovePodList(ctx, id, func(ns string, items []kube.K8sObject) error {
		if matchedNS != "" {
			return fmt.Errorf("gateway %s pods exist in multiple namespaces (%s and %s)", id, matchedNS, ns)
		}
		matchedNS, matched = ns, items
		for i := range matched {
			meta := &matched[i].Metadata
			meta.Namespace = cmp.Or(meta.Namespace, ns)
		}
		return nil
	})
	if err != nil {
		return nil, "", err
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
		if err != nil || len(items) > 0 {
			return ns, err
		}
	}
	if d.runner != nil {
		current, conflicts, err := d.readDeployedInstances(ctx)
		if err := cmp.Or(err, conflicts[id]); err != nil {
			return "", err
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
	if err != nil || len(pods) == 0 {
		return surge.SurgePod{}, cmp.Or(err, errMovePodNotReady)
	}
	if len(pods) != 1 || pods[0].GatewayContainerID == "" || pods[0].EdgeContainerID == "" || !net.ParseIP(pods[0].PodIP).IsPrivate() {
		return surge.SurgePod{}, errors.New("ambiguous gateway pod identity")
	}
	if !allowHeld && !pods[0].Ready {
		return surge.SurgePod{}, errMovePodNotReady
	}
	return pods[0], nil
}

var errRollbackPodPresent = errors.New("target gateway pod returned during rollback")

func (d *deploymentReconciler) provePodsEmpty(ctx context.Context, id string) error {
	return d.eachMovePodList(ctx, id, func(_ string, pods []kube.K8sObject) error {
		for _, p := range pods {
			if p.Metadata.Labels["gateway-id"] != id {
				return errors.New("ambiguous gateway pod identity")
			}
			switch p.Status["phase"] {
			case "Pending", "Failed", "Succeeded":
			default:
				return errRollbackPodPresent
			}
		}
		return nil
	})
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
	rel, err := d.verifiedMoveRelease(ctx, root, pod, false)
	if err != nil {
		return "", err
	}
	return textField(rel.Payload, "openclawSourceSha"), nil
}

func (d *deploymentReconciler) verifiedMoveRelease(ctx context.Context, root platformstate.GatewayRoot, pod surge.SurgePod, held bool) (*platformstate.GatewayRelease, error) {
	rel, err := d.store.Gateways.GetRelease(ctx, root.GatewayID, root.DesiredRelease)
	if err != nil {
		return nil, err
	}
	rt, err := d.store.FleetRegistry.Get(ctx, root.GatewayID)
	if err != nil {
		return nil, err
	}
	if rel == nil || rt == nil || rt.Release != root.DesiredRelease || root.GatewayClass == "shared" && value(rt.Runtime) == "gce-vm" || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) {
		return nil, errors.New("shared release changed")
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
	gw, edgeImage := image(gateway), image(edge)
	if !healthyBuildRE.MatchString(build) || rel.Payload["openclawSourceSha"] != build || gw == "" || edgeImage == "" || gw != surge.ImmutableImage(pod.ObservedGatewayImage) || edgeImage != surge.ImmutableImage(pod.ObservedEdgeImage) {
		return nil, errors.New("installed shared release not verified")
	}
	return rel, nil
}

func (d *deploymentReconciler) checkMoveRoster(ctx context.Context, id string, pod surge.SurgePod, source *migration.MoveState) error {
	return d.checkMoveEndpoint(ctx, id, pod, source, nil)
}

// A remount may be missing serving assignments. An unexpected or duplicate
// mount is a different failure and keeps the normal retry backoff.
func remountingRoster(rows []platformstate.GatewayAssignment, mounted []string) bool {
	return mounted != nil && len(mounted) < len(rows) && concurrentDrainRoster(rows, mounted, "serving")
}

func concurrentDrainRoster(rows []platformstate.GatewayAssignment, mounted []string, optionalState string) bool {
	return moveRosterMatches(rows, &surge.SurgePodHealth{MountedCustomers: mounted}, optionalState)
}

// Each assignment and mount occurs once. Only optionalState can be absent.
// A migrating target can also have one finished import awaiting assignment.
func moveRosterMatches(rows []platformstate.GatewayAssignment, h *surge.SurgePodHealth, optionalState string) bool {
	remaining := make(map[string]string, len(rows))
	required := 0
	for _, a := range rows {
		if _, seen := remaining[a.Slug]; seen || a.Slug == "" || a.State != "serving" && a.State != optionalState {
			return false
		}
		remaining[a.Slug] = a.State
		if a.State != optionalState {
			required++
		}
	}
	open := false
	for _, slug := range h.MountedCustomers {
		state, assigned := remaining[slug]
		if !assigned {
			if optionalState != "migrating" || open || h.FinishedImports[slug] == "" || !slices.Contains(h.MigratingIn, slug) {
				return false
			}
			open = true
			continue
		}
		if state == "" {
			return false
		}
		if state != optionalState {
			required--
		}
		remaining[slug] = ""
	}
	return required == 0
}

func (d *deploymentReconciler) checkMoveEndpoint(ctx context.Context, id string, pod surge.SurgePod, source, incoming *migration.MoveState) error {
	rows, err := d.store.Gateways.ListAssignments(ctx, id, 0)
	if err != nil {
		return err
	}
	var h *surge.SurgePodHealth
	isSource := source != nil && source.Request.From == id
	if isSource && source.Request.ReturnLease != "" && source.Source.Allocation != nil {
		h, err = d.surge.ReadReturningOwnerHealth(ctx, pod, id, source.Request.Slug, source.Source.Allocation.Generation)
	} else {
		h, err = d.surge.ReadPodHealth(ctx, pod, id)
	}
	if err != nil {
		return err
	}
	versionOK := reportedVersionMatchesImage(h.Version, pod.Image)
	if !versionOK && isSource && source.Source.DesiredStatus == "draining" && h.StartedAt > 0 {
		versionOK, err = d.drainingSourceVersion(ctx, source.Source, pod, h.Version)
		if err != nil {
			return err
		}
	}
	if h.Status != "ready" || !h.HandoffReleased || !versionOK {
		return errSharedEndpointNotSettled
	}
	optionalState := ""
	if incoming != nil && automaticSharedPolicy(*incoming) {
		switch id {
		case incoming.Request.From:
			optionalState = "quiescing"
		case incoming.Request.To:
			optionalState = "migrating"
		}
	}
	hasPeer := false
	for _, a := range rows {
		if a.State != "serving" {
			if optionalState == "" || a.State != optionalState || a.UID == incoming.Request.UID {
				return errSharedEndpointNotSettled
			}
			hasPeer = true
		}
	}
	if !moveRosterMatches(rows, h, optionalState) {
		if strings.HasPrefix(id, "shared-") && len(h.MigratingIn) == 0 && h.TerminalTarget == nil && remountingRoster(rows, h.MountedCustomers) {
			return errMoveRosterMounting
		}
		return errors.New("shared migration roster mismatch")
	}
	if hasPeer && optionalState == "quiescing" {
		if err := d.checkConcurrentSourceQuiescing(ctx, id, incoming.Request.To, pod.UID, rows, incoming.Request.UID); err != nil {
			return err
		}
	}
	if len(h.MigratingIn) == 0 && h.TerminalTarget == nil && !(hasPeer && optionalState == "migrating") {
		return nil
	}
	if incoming != nil && id == incoming.Request.To && pod.Ready && h.BoundReady() {
		if optionalState == "migrating" || operatorSharedMovePolicy(*incoming) {
			return d.checkCompletedImports(ctx, id, pod.UID, rows, h.MigratingIn, h.FinishedImports, incoming.Request.UID, incoming.Request.From)
		}
		if incoming.Operation.Status == "pending" && incoming.Request.ReturnLease != "" {
			return d.checkCompletedImports(ctx, id, pod.UID, rows, h.MigratingIn, h.FinishedImports, incoming.Request.UID, "")
		}
	}
	// A successful import leaves a timed eviction guard, and an isolated
	// resume retains a completed receipt. Only the serving owner can
	// carry this evidence into an isolated return or
	// the next move out of Shared. Peer guards require separate proof.
	unsettled := errors.New("migration source has unverified handoff evidence")
	if !isSource || source.Operation.Status != "pending" ||
		!pod.Ready {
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
		// ReadMove binds the pending assignment to this source. The unlimited
		// roster in this same snapshot therefore already contains its revision.
		sharedPins := live.Source.GatewayClass == "shared" && h.BoundImportPins()
		if !sharedPins && (!h.OnlyOwnerImportPin(live.Request.Slug) || live.Request.BuilderLease == "" && live.Request.ReturnLease == "") {
			return unsettled
		}
		if !(a.Source == "migrate-user" && a.Epoch >= 1) && !(sharedPins && a.Source == "onboarding" && !slices.Contains(h.MigratingIn, a.Slug)) {
			return unsettled
		}
		if !migration.SameGateway(live.Source, source.Source) || !migration.SameGateway(live.Target, source.Target) ||
			a.Revision != source.Assignment.Revision ||
			live.Source.GatewayClass == "isolated" && len(rows) != 1 {
			return unsettled
		}
		if sharedPins {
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

func checkMigrationWake(ctx context.Context, tx *platformstate.Store, initial migration.MoveState, gateway platformstate.GatewayRoot) error {
	// Recovery may have reopened the source under a newer journal revision.
	current, err := tx.Journal.GetOperation(ctx, initial.Operation.ID)
	if err != nil {
		return err
	}
	if current == nil {
		return errors.New("migration disappeared before wake")
	}
	live, err := migration.ReadMoveState(ctx, tx, current, initial.TargetExcluded)
	if err != nil {
		return err
	}
	recovering := initial.TargetPodBacked && initial.Assignment.State == "quiescing" && gateway.GatewayID == initial.Request.To
	// Before cutover ReadMove binds the assignment to Request.From and Request.Epoch.
	restored := recovering && live.Operation.CutoverCommittedAt == nil && live.Assignment.State == "serving" &&
		reflect.DeepEqual(live.Request, initial.Request)
	if (!restored && (live.Assignment.Revision != initial.Assignment.Revision || live.Operation.Revision != initial.Operation.Revision)) ||
		live.TargetPodBacked != initial.TargetPodBacked || !migration.SameGateway(live.Source, initial.Source) || !migration.SameGateway(live.Target, initial.Target) ||
		gateway.GatewayID != live.Source.GatewayID && gateway.GatewayID != live.Target.GatewayID {
		return errors.New("migration placement changed before wake")
	}
	return nil
}

func (d *deploymentReconciler) requestVMWakeForMigration(ctx context.Context, initial migration.MoveState, gateway platformstate.GatewayRoot) error {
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
		if err := checkMigrationWake(ctx, tx, initial, gateway); err != nil {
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
	if err != nil || ss == nil {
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
	// Read once. A recorded exclusion permits rollback only. Database
	// failures must never be retried as evidence of a lost writer.
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "migration.prepare-shared"}, func(tx *platformstate.Store) error {
		var e error
		initial, e = migration.ReadLostMove(ctx, tx, op)
		return e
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
	// Every absence check, including revalidation before effects, uses the
	// same proof. A diskless move must identify the original writer.
	present := errRollbackPodPresent
	proveGone := func(ctx context.Context) error { return d.provePodsEmpty(ctx, to) }
	if uncommittedDiskless {
		present = errOldDestinationPodPresent
		proveGone = func(ctx context.Context) error { return d.provePriorDestinationPodGone(ctx, writer) }
	}
	rollback := migration.RollingBack(op)
	targetGone := false
	if initial.TargetPodBacked && rollback {
		e := proveGone(ctx)
		if e != nil && !errors.Is(e, present) {
			return e
		}
		targetGone = e == nil
	}
	var wakeErr error
	activeTarget := building && !targetGone
	if activeTarget {
		// Demand survives a missing or replaced Shared pod. Defer returning the
		// wait until the original source has had a chance to resume ingress.
		wakeErr = d.requestVMWakeForMigration(ctx, initial, initial.Target)
		if wakeErr != nil && !errors.Is(wakeErr, migration.ErrWakePending) {
			return wakeErr
		}
	}
	returning := initial.Request.ReturnLease != ""
	var src surge.SurgePod
	if initial.Request.ReturnInstance != "" && op.CutoverCommittedAt != nil {
		raw, _ := json.Marshal(op.Output["sourceEndpoint"])
		if json.Unmarshal(raw, &src) != nil || src.UID != compute.GatewayVMPodName(from, initial.Request.ReturnInstance) {
			return errors.New("committed guest identity unavailable")
		}
	} else if returning {
		if err := d.requestVMWakeForMigration(ctx, initial, initial.Source); err != nil {
			return err
		}
		if err := d.ensurePodAwakeForMigration(ctx, initial.Source); err != nil {
			return err
		}
		src, err = d.isolatedMovePod(ctx, initial.Source, true)
	} else {
		src, err = d.movePod(ctx, from)
	}
	if err == nil && activeTarget {
		// Restore Shared before any synchronous pod wake can block ingress.
		err = migration.RecoverDrainedBuilder(ctx, w, initial, src, func(ctx context.Context, _ migration.MoveState) error {
			_, err := d.freshPods(ctx, from, []surge.SurgePod{src})
			return err
		})
	}
	// A missing or replaced Shared pod cannot be resumed. Still wake its
	// target for rollback. Revalidate in either case after source discovery.
	if activeTarget && wakeErr == nil && (err == nil || initial.TargetPodBacked) {
		if initial.TargetPodBacked {
			wakeErr = d.store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "migration.recheck-pod-wake"}, func(tx *platformstate.Store) error {
				return checkMigrationWake(ctx, tx, initial, initial.Target)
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
		return migrationWait(err)
	}
	if wakeErr != nil {
		return wakeErr
	}
	var dst surge.SurgePod
	if activeTarget {
		dst, err = d.isolatedEndpoint(ctx, initial.Target, true, initial.Request.MigrationID)
	} else if !targetGone {
		dst, err = d.movePod(ctx, to)
	}
	// A replacement cannot inherit the diskless writer's home. Other pod
	// targets may disappear only on rollback after discovery failed.
	lostWriter := uncommittedDiskless && (initial.TargetExcluded || err != nil || dst.UID != writer.UID)
	failedRollback := err != nil && rollback && !returning && (initial.Target.GatewayClass == "shared" || initial.TargetPodBacked)
	if !targetGone && (lostWriter || failedRollback) {
		switch e := proveGone(ctx); {
		case e == nil:
			dst, err, targetGone = surge.SurgePod{}, nil, true
		case err == nil || !errors.Is(e, present):
			return errors.Join(err, e)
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
			return proveGone(ctx)
		}
		var families [2]string
		rollback := migration.RollingBack(s.Operation)
		var releases [2]*platformstate.GatewayRelease
		for i, pair := range []struct {
			root platformstate.GatewayRoot
			pod  surge.SurgePod
		}{{s.Source, src}, {s.Target, dst}} {
			if i == 0 && s.Request.ReturnInstance != "" && s.Operation.CutoverCommittedAt != nil {
				rt, err := d.store.FleetRegistry.Get(ctx, from)
				if err != nil {
					return err
				}
				if rt == nil || rt.VM["instanceId"] != s.Request.ReturnInstance || rt.VM["internalIp"] != src.PodIP || !rt.VMOwnedBy(s.Request.UID, s.Request.Slug) {
					return errors.New("committed guest changed")
				}
				if s.Source.DesiredStatus == "paused" && !vmhealth.ReturnParkMatches(rt, &s.Operation, &s.User) {
					return errors.New("native return writer still running")
				}
			} else if i == 0 && returning && s.Request.ReturnInstance == "" {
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
				if active != pair.pod {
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
			if rollback {
				continue
			}
			rel, err := d.verifiedMoveRelease(ctx, pair.root, pair.pod, held && i == 1)
			if err != nil {
				return err
			}
			releases[i] = rel
			if !measured && nestedMap(rel.Payload, "profileImages") != nil {
				_, digest, _ := strings.Cut(textField(isolatedReleaseImage(rel.Payload), "imageTag"), "@")
				if !digestPattern.MatchString(digest) {
					return errors.New("unverified builder image family")
				}
				families[i] = digest
			}
		}
		if rollback {
			return nil
		}
		source, target := releases[0], releases[1]
		buildChanged := source.Payload["openclawSourceSha"] != target.Payload["openclawSourceSha"]
		isolated := building || returning
		// This policy handles same-family activations as well. Its only
		// exception is a return from an ephemeral isolated source.
		if (buildChanged || !measured && isolated) && !adminapi.ReturnReleasesCompatible(s.Source, s.Target, source.Payload, target.Payload) {
			ok, err := d.upgradedParkedBuilderFamily(ctx, s, source.Payload, target)
			if err != nil {
				return err
			}
			if !ok {
				if buildChanged {
					return migration.ErrRuntimeDifferent
				}
				return errors.New("isolated release differs from shared guest family")
			}
		}
		if !measured && !isolated && (families[0] != families[1] || repaired && s.Operation.Status == "pending" ||
			surge.ImmutableImage(src.ObservedGatewayImage) != surge.ImmutableImage(dst.ObservedGatewayImage)) {
			if err := d.measureSharedPair(ctx, s, src, dst); err != nil {
				return err
			}
		}
		measured = true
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
		admit := func(refresh bool) error {
			endpoint := func(id string, pod surge.SurgePod, source *migration.MoveState) error {
				err := d.checkMoveEndpoint(ctx, id, pod, source, &initial)
				if err == nil && refresh {
					_, err = d.freshPods(ctx, id, []surge.SurgePod{pod})
				}
				return err
			}
			// A held target already passed prelaunch. Rebuild rechecks both pods.
			if err := endpoint(from, src, &initial); err != nil || held && !refresh {
				return err
			}
			return endpoint(to, dst, nil)
		}
		if err := check(ctx, initial); err != nil {
			if repaired || !sharedRebuildPlanPolicy(initial) || (!errors.Is(err, migration.ErrRuntimeDifferent) && !errors.Is(err, migration.ErrRuntimeBudget)) {
				return err
			}
			return d.armSharedPlan(ctx, initial, src, dst, func() error { return admit(true) })
		}
		if retry && !repaired {
			return errSharedSelection
		}
		if err := admit(false); err != nil {
			return err
		}
	}
	if !targetGone && !rollback {
		if err := d.privateCoachCompatibility(ctx, initial, src, dst); err != nil {
			return err
		}
	}
	phaseOp := initial.Operation
	if phaseOp.Status == "pending" && initial.Request.ReturnInstance != "" {
		phaseOp.Output = map[string]any{"returnInstance": initial.Request.ReturnInstance}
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
	return migrationWait(sm.Run(ctx, op))
}

func migrationWait(err error) error {
	if errors.Is(err, migration.ErrWakePending) {
		return dependencyWaitError{err: err}
	}
	return err
}

// A missing or replaced pod cannot own its previous lease. A malformed
// observation never proves absence.
func (d *deploymentReconciler) priorPod(ctx context.Context, ns, name, uid string, invalid error) (map[string]any, error) {
	obj, found, err := d.k8s.GetResource(ctx, "v1", "Pod", ns, name)
	if err != nil || !found {
		return nil, err
	}
	meta, _ := obj["metadata"].(map[string]any)
	if meta["name"] != name || textField(meta, "uid") == "" {
		return nil, invalid
	}
	if meta["uid"] != uid {
		return nil, nil
	}
	return obj, nil
}

func (d *deploymentReconciler) provePriorDestinationPodGone(ctx context.Context, prior surge.SurgePod) error {
	if !controllerName.MatchString(prior.Name) || strings.TrimSpace(prior.UID) == "" {
		return errors.New("invalid old destination")
	}
	return d.eachMoveNamespace(func(ns string) error {
		obj, err := d.priorPod(ctx, ns, prior.Name, prior.UID, errOldDestinationPodPresent)
		if obj != nil && !priorPodVerifiedTerminal(obj) {
			return errOldDestinationPodPresent
		}
		return err
	})
}

func priorPodVerifiedTerminal(obj map[string]any) bool {
	status, _ := obj["status"].(map[string]any)
	phase := textField(status, "phase")
	if phase != "Failed" && phase != "Succeeded" {
		return false
	}
	for _, key := range []string{"containerStatuses", "initContainerStatuses"} {
		statuses, _ := status[key].([]any)
		seen := map[string]bool{}
		for _, raw := range statuses {
			c, _ := raw.(map[string]any)
			name := textField(c, "name")
			state := nestedMap(c, "state")
			term := nestedMap(state, "terminated")
			finished, err := time.Parse(time.RFC3339Nano, textField(term, "finishedAt"))
			if name == "" || seen[name] || len(state) != 1 || strings.TrimSpace(textField(term, "containerID")) == "" || err != nil || finished.IsZero() {
				return false
			}
			seen[name] = true
		}
		if key == "containerStatuses" && (!seen["gateway"] || !seen["gateway-edge"]) {
			return false
		}
	}
	return true
}

var controllerName = regexp.MustCompile("^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$")

func (d *deploymentReconciler) priorControllerGone(ctx context.Context, task platformstate.MigrationTransferTask) (bool, error) {
	old := task.LeasePod
	if old == nil || !controllerName.MatchString(old.Name) || old.UID == "" {
		return false, errors.New("controller lease identity missing")
	}
	obj, err := d.priorPod(ctx, d.namespace, old.Name, old.UID, errors.New("invalid previous controller observation"))
	if err != nil || obj == nil {
		return err == nil, err
	}
	status, _ := obj["status"].(map[string]any)
	n, found := controllerRestart(status, false)
	prior := task.LeaseRestartCount
	return found && prior != nil && *prior >= 0 && n > *prior, nil
}

func (d *deploymentReconciler) reclaimableTransfer(ctx context.Context, task platformstate.MigrationTransferTask) error {
	if task.Status != "running" {
		return nil
	}
	gone, err := d.priorControllerGone(ctx, task)
	if err != nil {
		return err
	}
	own := task.LeasePod.UID == d.env["POD_UID"] && task.LeasePod.Name == d.env["POD_NAME"]
	if !gone && !own {
		return errors.New("previous controller still owns transfer")
	}
	return nil
}

func (d *deploymentReconciler) readBuilderMoveState(ctx context.Context, task platformstate.MigrationTransferTask) (migration.MoveState, bool, error) {
	var state migration.MoveState
	opID, ok := strings.CutPrefix(task.MigrationID, "mig-")
	if !ok || opID == "" {
		return state, false, nil
	}
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.read-builder-recovery", ReadOnly: true}, func(tx *platformstate.Store) error {
		op, err := tx.Journal.GetOperation(ctx, opID)
		if err != nil || op == nil || op.Status != "running" || op.CutoverCommittedAt != nil || op.SchedulerHandoff["builderAcknowledgment"] != nil {
			return err
		}
		state, err = migration.ReadMoveState(ctx, tx, op, false)
		return err
	})
	return state, err == nil && state.Request.BuilderLease != "" && state.Assignment.State == "quiescing", err
}

// Both target admission and worker retry can encounter a terminal before
// the acknowledgment is journaled. Retry already holds a specific attempt.
func (d *deploymentReconciler) recoverReleasedBuilder(ctx context.Context, s migration.MoveState, at surge.MoveEndpoint, task *platformstate.MigrationTransferTask, unavailable error) error {
	released, err := d.surge.ReadReleasedOwnerHealth(ctx, at, s.Target.Allocation.Generation)
	if err != nil || released.TerminalTarget == nil {
		return unavailable
	}
	if task == nil {
		task, err = d.store.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(at.MigrationID, "final"))
		if err != nil || task == nil || task.Status != "running" && task.Status != "failed" || d.reclaimableTransfer(ctx, *task) != nil {
			return unavailable
		}
	}
	return d.recordBuilderReceipt(ctx, *task, at.Pod, s, 15*time.Second)
}

func (d *deploymentReconciler) readBuilderReceipt(ctx context.Context, at surge.MoveEndpoint, attemptID string, timeout time.Duration) (map[string]any, error) {
	return d.surge.RebuildRequest(ctx, at, "finish-rsync-import", map[string]any{
		"mode":                      "final",
		"rpcPhase":                  "finish-rsync-import",
		"transferAttemptId":         attemptID,
		"acknowledgeBuilderHandoff": true,
		"readBuilderHandoffOnly":    true,
	}, timeout)
}

func (d *deploymentReconciler) recordBuilderReceipt(ctx context.Context, task platformstate.MigrationTransferTask, pod surge.SurgePod, s migration.MoveState, timeout time.Duration) error {
	in := s.Request
	// Both discovery paths select an unacknowledged, uncommitted running
	// Builder. CommitBuilderAck rereads that authority after the RPC.
	if !in.RecoverableTransfer(&task, "final") ||
		s.Assignment.State != "quiescing" || s.Operation.Output["targetPodUid"] != pod.UID || pod.UID == "" {
		return errors.New("builder handoff recovery scope changed")
	}
	at := surge.MoveEndpoint{Pod: pod, GatewayID: in.To, Slug: in.Slug, MigrationID: in.MigrationID}
	resp, err := d.readBuilderReceipt(ctx, at, task.AttemptID, timeout)
	if err != nil {
		return err
	}
	imported, _ := resp["imported"].(bool)
	ack, _ := resp["builderHandoff"].(map[string]any)
	if !imported || resp["migrationId"] != in.MigrationID || resp["slug"] != in.Slug || textField(resp, "verificationPending") != "" || !migration.ValidBuilderAck(ack, in, pod.UID, task.AttemptID) {
		return errors.New("builder handoff receipt did not match active claim")
	}
	err = in.CommitBuilderAck(ctx, d.store, pod.UID, ack, true, func(tx *platformstate.Store) error {
		liveTask, err := tx.MigrationTasks.Get(ctx, task.ID)
		if err != nil {
			return err
		}
		// Every claim and status change assigns a fresh task revision.
		if liveTask == nil || liveTask.Revision != task.Revision {
			return errors.New("builder transfer claim changed")
		}
		if liveTask.Status == "failed" {
			// Reopen the same attempt so its receipt finishes it like any other.
			owner := d.env["POD_UID"] + ":receipt"
			liveTask.Status, liveTask.LeaseOwner, liveTask.CompletedAt, liveTask.Error = "running", &owner, nil, nil
			if err := tx.MigrationTasks.Claim(ctx, *liveTask, liveTask.Revision, false); err != nil {
				return err
			}
		}
		claim := platformstate.MigrationTransferClaim{Attempt: liveTask.Attempt, AttemptID: liveTask.AttemptID, LeaseOwner: *liveTask.LeaseOwner}
		return tx.MigrationTasks.Finish(ctx, liveTask.ID, claim, d.now().UnixMilli(), nil)
	})
	return cmp.Or(err, errBuilderAckRecovered)
}

func (d *deploymentReconciler) recoverTransfer(ctx context.Context, task platformstate.MigrationTransferTask, pod surge.SurgePod) error {
	if err := d.reclaimableTransfer(ctx, task); err != nil {
		return err
	}
	if pod == (surge.SurgePod{}) {
		return nil
	}
	h, err := d.surge.ReadPodHealth(ctx, pod, task.TargetGatewayID)
	if err == nil {
		// Ordinary pod health rejects a terminal receipt. Only released owner
		// health, scoped to this move and generation, can return one.
		if !h.AttemptFencing {
			return errors.New("transfer attempt fencing unavailable")
		}
		return nil
	}
	if task.Mode != "final" {
		return err
	}
	s, ok, readErr := d.readBuilderMoveState(ctx, task)
	if readErr != nil || !ok || s.Operation.Output["targetPodUid"] != pod.UID {
		return err
	}
	at := surge.MoveEndpoint{Pod: pod, GatewayID: s.Request.To, Slug: s.Request.Slug, MigrationID: s.Request.MigrationID}
	return d.recoverReleasedBuilder(ctx, s, at, &task, err)
}

// useFinishedImport settles a final attempt whose reply was lost. The target
// refuses every later attempt, so its import has to be used first.
func (d *deploymentReconciler) useFinishedImport(ctx context.Context, task platformstate.MigrationTransferTask, pod surge.SurgePod) error {
	s, ok, err := d.readBuilderMoveState(ctx, task)
	if err != nil || !ok || migration.RollingBack(s.Operation) || s.Operation.Output["targetPodUid"] != pod.UID {
		return err
	}
	err = d.recordBuilderReceipt(ctx, task, pod, s, 330*time.Second)
	if noBuilderReceipt(err) {
		return nil
	}
	return err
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
	if err != nil || rt == nil {
		return empty, cmp.Or(err, errIsolatedTargetNotDeployed)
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
	if rel == nil || !guestID.MatchString(instance) || !net.ParseIP(ip).IsPrivate() || rt.Release != root.DesiredRelease || recoveryBlocked || rt.VMStopOnPark != nil || !rt.VMOwnedBy(value(root.OwnerUID), value(root.BuilderSlug)) || number(rt.VMInstance["replicas"]) != 1 || !guestReady(root, rt, rel, bundle, now) && !held {
		return empty, invalid
	}
	if provider {
		vm, err := operateVM(ctx, d.vm, root, *rt, "observe", nil)
		if err != nil {
			return empty, err
		}
		if rt.Lifecycle != "serving" || !currentOwnerVMIdentity(root, rt, vm) {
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
	// Only the committed native path calls Park. ReadMove has
	// already bound its serving assignment and return instance.
	if s.Source.DesiredStatus != "running" {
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
	if !rt.VMOwnedBy(in.UID, in.Slug) || number(rt.VMInstance["replicas"]) != 1 || rt.VMStopOnPark != nil || !adminapi.CurrentBuilderHome(&s.Source, rt, &s.User) || !d.promotedInstance(rt, vm) {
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
	if stop != nil && (!guestID.MatchString(proof.BootDiskID) || !guestID.MatchString(proof.BootImageID)) {
		return refuse
	}
	if stop != nil && vm.Status != "TERMINATED" {
		err = d.vm.Stop(ctx, vm.Zone, vm.Name)
	} else if vm.Status == "RUNNING" {
		err = d.vm.Suspend(ctx, vm.Zone, vm.Name)
	}
	if err != nil {
		return err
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
	bound := a != nil && in.BuilderLease != "" && a.LeaseID == in.BuilderLease
	acked := op.SchedulerHandoff["builderAcknowledgment"] != nil
	at := surge.MoveEndpoint{Pod: pod, GatewayID: in.To, Slug: in.Slug, MigrationID: in.MigrationID}
	active := op.Status == "running" && bound
	if !active || !acked {
		h, err := d.surge.ReadPodHealth(ctx, pod, in.To)
		if err == nil || !active || op.CutoverCommittedAt != nil {
			return h, err
		}
		if !migration.RollingBack(op) {
			return nil, d.recoverReleasedBuilder(ctx, s, at, nil, err)
		}
		if unreserved, uErr := d.surge.ReadUnreservedHeldOwnerHealth(ctx, at, a.Generation); uErr == nil {
			return unreserved, nil
		}
		return h, err
	}
	h, err := d.surge.ReadReleasedOwnerHealth(ctx, at, a.Generation)
	if err != nil || h.TerminalTarget == nil {
		return h, err
	}
	err = d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "migration.verify-terminal-receipt", ReadOnly: true}, func(tx *platformstate.Store) error {
		current, err := migration.ReadMove(ctx, tx, op)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(current.Request, in) || !migration.SameGateway(current.Target, s.Target) || current.Assignment.Revision != s.Assignment.Revision {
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
	if err != nil || pod.UID != expectedPodUID {
		return unverified("the target endpoint could not be verified before rolling back the final copy")
	}
	at := surge.MoveEndpoint{GatewayID: gatewayID, Pod: pod, MigrationID: migrationID, Slug: slug}
	h, err := d.surge.ReadPodHealth(ctx, pod, gatewayID)
	if err != nil {
		if _, uErr := d.surge.ReadUnreservedHeldOwnerHealth(ctx, at, root.Allocation.Generation); uErr != nil {
			if released, rErr := d.surge.ReadReleasedOwnerHealth(ctx, at, root.Allocation.Generation); rErr == nil && released.TerminalTarget != nil {
				return committed("the target already released the Builder handoff; the move can only finish forward")
			}
			return unverified("the target readiness could not be verified as uncommitted")
		}
	} else if slices.Contains(h.MountedCustomers, slug) {
		return committed("the target already mounted the user; the move can only finish forward")
	}
	if attemptID != "" {
		_, ackErr := d.readBuilderReceipt(ctx, at, attemptID, 15*time.Second)
		if ackErr == nil {
			return committed("the target has already acknowledged the Builder handoff; the move can only finish forward")
		}
		if !noBuilderReceipt(ackErr) {
			return unverified("the target Builder handoff state could not be verified as uncommitted")
		}
	}
	return nil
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
	// verifiedMoveRelease fetched this exact gateway/release key.
	// A pod-backed target includes every diskless Builder.
	op, in := s.Operation, s.Request
	if in.BuilderLease == "" || s.TargetPodBacked ||
		op.Input["source"] != "builder-activation-lease" ||
		!sameUpgradedParkedOpenClaw(sharedPayload, isolated.Payload) {
		return false, nil
	}
	if op.StallPark != nil && op.StallPark["claimStartedAt"] == nil {
		return d.verifiedPreclaimUpgrade(ctx, s, sharedPayload, isolated)
	}
	if op.CutoverCommittedAt != nil && number(op.Output["reboundTargetRelease"]) != int64(isolated.Release) {
		return false, nil
	}
	return s.HasBuilderAncestor(ctx, d.store, func(rel *platformstate.GatewayRelease) bool {
		return adminapi.SameGuestImages(sharedPayload, rel.Payload)
	})
}

// A repair before the first claim is already part of the identity pinned by
// that claim. It cannot rebind an endpoint. Require a single operator deploy
// from the Shared family, entirely inside the audited park, with no OpenClaw change.
func (d *deploymentReconciler) verifiedPreclaimUpgrade(ctx context.Context, s migration.MoveState, shared map[string]any, target *platformstate.GatewayRelease) (bool, error) {
	op, in := s.Operation, s.Request
	park, resume := number(op.StallPark["parkedAt"]), number(op.StallPark["resumedAt"])
	a := s.Target.Allocation
	if a == nil || a.EphemeralHomeGiB != nil || a.ClaimedByUID != in.UID || a.LeaseID != in.BuilderLease || strings.HasPrefix(a.LeaseID, "operator-") ||
		value(op.Origin) != "automatic" || value(op.CreatedBy) != "glm-controller-placement-policy" ||
		op.ID != fmt.Sprintf("builder-activate-%s-g%d", in.To, a.Generation) || value(op.GatewayID) != in.To || value(op.InputUID) != in.UID ||
		!strings.HasPrefix(in.From, "shared-") || op.CancellationRequestedAt != nil || op.SupersededBy != nil {
		return false, nil
	}
	if park < op.CreatedAt || park <= 0 || resume < park || textField(op.StallPark, "auditId") == "" || textField(op.StallPark, "resumeAuditId") == "" ||
		shared["openclawSourceSha"] != target.Payload["openclawSourceSha"] ||
		target.GatewayID != in.To || target.Release != in.ToRelease || target.SourceRelease == nil || *target.SourceRelease < 1 || *target.SourceRelease != target.Release-1 ||
		target.CreatedAt < park || target.CreatedAt > resume || target.PayloadHash != helm.CanonicalFingerprint(target.Payload) {
		return false, nil
	}
	switch op.Status {
	case "pending":
		// Queued retries require two Shared peers (migration.sharedHandoffScope).
		// A Builder retries its first claim in running state.
		if op.FirstStartedAt != nil || op.StartedAt != nil || s.QueuedRetry || op.CutoverCommittedAt != nil {
			return false, nil
		}
	case "running":
		if op.FirstStartedAt == nil || *op.FirstStartedAt != in.ClaimStartedAt || in.ClaimStartedAt < resume || op.Output["reboundTargetRelease"] != nil {
			return false, nil
		}
	default:
		return false, nil
	}
	parent, err := d.store.Gateways.GetRelease(ctx, in.To, *target.SourceRelease)
	if err != nil || parent == nil || parent.PayloadHash != helm.CanonicalFingerprint(parent.Payload) || !adminapi.SameGuestImages(shared, parent.Payload) {
		return false, err
	}
	ops, err := d.store.Journal.ListReleaseRollouts(ctx, *target)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(ops, func(roll platformstate.OperationRecord) bool {
		return completedPreclaimDeploy(roll, target, resume)
	}), nil
}

func completedPreclaimDeploy(roll platformstate.OperationRecord, target *platformstate.GatewayRelease, resume int64) bool {
	return roll.Kind == "rollout" && roll.Status == "succeeded" && value(roll.Origin) == "operator" &&
		value(roll.GatewayID) == target.GatewayID && roll.Input["gatewayId"] == target.GatewayID && number(roll.Input["targetRelease"]) == int64(target.Release) &&
		textField(roll.Input, "sourceSha") != "" && value(target.Note) == "operator deployment of "+textField(roll.Input, "sourceSha") &&
		value(roll.CreatedBy) == target.CreatedBy && roll.CreatedAt == target.CreatedAt &&
		roll.StartedAt != nil && *roll.StartedAt >= roll.CreatedAt && roll.CompletedAt != nil && *roll.CompletedAt >= *roll.StartedAt && *roll.CompletedAt <= resume &&
		roll.CancellationRequestedAt == nil && roll.SupersededBy == nil &&
		roll.Output["gatewayId"] == target.GatewayID && number(roll.Output["release"]) == int64(target.Release) &&
		roll.Output["imageTag"] == isolatedReleaseImage(target.Payload)["imageTag"]
}
