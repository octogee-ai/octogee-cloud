package controller

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

var errDependencyWait = errors.New("dependency wait")

type dependencyWaitError struct{ err error }

func (e dependencyWaitError) Error() string        { return e.err.Error() }
func (e dependencyWaitError) Unwrap() error        { return e.err }
func (e dependencyWaitError) Is(target error) bool { return target == errDependencyWait }

func dependencyWait(msg string) error {
	return dependencyWaitError{err: errors.New(msg)}
}

func isDependencyWait(err error) bool {
	return errors.Is(err, errDependencyWait)
}

var (
	errIsolatedTargetNotDeployed       = dependencyWait("isolated migration target not deployed")
	errIsolatedGuestNotCurrent         = dependencyWait("isolated migration guest not current")
	errIsolatedActivationAuthority     = dependencyWait("waiting for isolated activation authority")
	errSharedEndpointNotSettled        = dependencyWait("shared migration endpoint not settled")
	errOldDestinationPodPresent        = dependencyWait("waiting for old destination pod to disappear")
	errWaitingForVMStop                = dependencyWait("waiting for VM stop")
	errWaitingForVMSuspension          = dependencyWait("waiting for VM suspension")
	errWaitingForParkedGuest           = dependencyWait("waiting for parked guest")
	errWaitingForColdPrewarmStop       = dependencyWait("waiting for cold prewarm stop")
	errSuspendedGuestReleaseUnverified = dependencyWait("suspended guest release is unverified")
	errArtifactWorkersDraining         = dependencyWait("waiting for artifact worker leases")
)

type gatewayRootWakeKey struct {
	hasLiveRelease      bool
	liveRelease         int64
	desiredRelease      int64
	desiredStatus       string
	restartFenceHash    string
	retirementClaimHash string
}

type heartbeatWakeState struct {
	status        string
	version       string
	processState  string
	processMigID  string
	mountedHash   string
	coachBootHash string
}

type gatewayRuntimeWakeKey struct {
	lifecycle        string
	release          int64
	heartbeat        heartbeatWakeState
	vmStatus         string
	vmStopReason     string
	vmImagesObsAt    int64
	vmBootReady      string
	vmBootInstanceID string
	k8sStatus        string
	k8sReadyPods     int64
}

func wakeInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int32:
		return int64(n), true
	case int16:
		return int64(n), true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	default:
		return 0, false
	}
}

func wakeHash(v any) string {
	if v == nil {
		return ""
	}
	return helm.CanonicalFingerprint(v)
}

func heartbeatWakeKey(hb map[string]any) heartbeatWakeState {
	if hb == nil {
		return heartbeatWakeState{}
	}
	proc := nestedMap(hb, "openclawProcess")
	return heartbeatWakeState{
		status:        textField(hb, "status"),
		version:       textField(hb, "version"),
		processState:  textField(proc, "state"),
		processMigID:  textField(proc, "migrationId"),
		mountedHash:   wakeHash(hb["mountedCustomers"]),
		coachBootHash: wakeHash(hb["coachReadyForBoot"]),
	}
}

func extractGatewayRootWakeKey(rec map[string]any) gatewayRootWakeKey {
	live, hasLive := wakeInt64(rec["live_release"])
	desired, _ := wakeInt64(rec["desired_release"])
	status, _ := rec["desired_status"].(string)
	return gatewayRootWakeKey{
		hasLiveRelease:      hasLive,
		liveRelease:         live,
		desiredRelease:      desired,
		desiredStatus:       status,
		restartFenceHash:    wakeHash(rec["runtime_restart_fence"]),
		retirementClaimHash: wakeHash(rec["retirement_claim"]),
	}
}

func extractGatewayRuntimeWakeKey(rec map[string]any) gatewayRuntimeWakeKey {
	lifecycle, _ := rec["lifecycle"].(string)
	release, _ := wakeInt64(rec["release"])
	hb, _ := rec["heartbeat"].(map[string]any)
	vm, _ := rec["vm"].(map[string]any)
	vmImages, _ := rec["vm_images"].(map[string]any)
	vmBoot, _ := rec["vm_boot_recovery"].(map[string]any)
	k8s, _ := rec["kubernetes"].(map[string]any)
	imagesObs, _ := wakeInt64(vmImages["observedAt"])
	bootReady := ""
	if b, ok := vmBoot["ready"].(bool); ok {
		if b {
			bootReady = "true"
		} else {
			bootReady = "false"
		}
	}
	readyPods, _ := wakeInt64(k8s["readyPods"])
	return gatewayRuntimeWakeKey{
		lifecycle:        lifecycle,
		release:          release,
		heartbeat:        heartbeatWakeKey(hb),
		vmStatus:         textField(vm, "status"),
		vmStopReason:     textField(vm, "stopReason"),
		vmImagesObsAt:    imagesObs,
		vmBootReady:      bootReady,
		vmBootInstanceID: textField(vmBoot, "instanceId"),
		k8sStatus:        textField(k8s, "status"),
		k8sReadyPods:     readyPods,
	}
}

func (d *deploymentReconciler) wakeOperationsForGateway(ctx context.Context, gatewayID string) (int, error) {
	if gatewayID == "" || d.store == nil || d.store.Pool() == nil {
		return 0, nil
	}
	ops, err := d.store.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return 0, err
	}
	now := d.now().UnixMilli()
	targetKey := "g:" + gatewayID
	woke := 0
	var errs []error
	for _, op := range ops {
		if op.Kind != "migrate-user" && op.Kind != "prewarm-gateway" {
			continue
		}
		if isParked(op) || op.CancellationRequestedAt != nil || op.SupersededBy != nil {
			continue
		}
		if op.NextAttemptAt == nil || *op.NextAttemptAt <= now {
			continue
		}
		if d.isOperationInFlight(op.ID) {
			continue
		}
		if !slices.Contains(resources(op), targetKey) {
			continue
		}
		err := d.store.Journal.PatchOperation(ctx, op.ID, map[string]any{"nextAttemptAt": platformstate.Clear}, opFence(op))
		if err != nil {
			var stale *platformstate.FenceMismatchError
			if errors.As(err, &stale) {
				continue
			}
			errs = append(errs, err)
			continue
		}
		woke++
	}
	if woke > 0 && d.wakeOperations != nil {
		d.wakeOperations()
	}
	return woke, errors.Join(errs...)
}

func (d *deploymentReconciler) notifyGatewayTransition(ctx context.Context, gatewayID string) {
	if gatewayID == "" || ctx.Err() != nil {
		return
	}
	woke, err := d.wakeOperationsForGateway(ctx, gatewayID)
	if err != nil && ctx.Err() == nil && d.logger != nil {
		d.logger.Warn("failed to wake operations for gateway transition", servicelogger.Fields{
			"gatewayId": gatewayID,
			"error":     err.Error(),
		})
	}
	if woke == 0 && d.wakeOperations != nil {
		d.wakeOperations()
	}
}

func (d *deploymentReconciler) startGatewayWakeWatcher(parent context.Context, opts platformstate.WatchOptions) (func(), error) {
	if d.store == nil || d.store.Pool() == nil {
		return func() {}, nil
	}
	ctx, cancel := context.WithCancel(parent)
	rootSub, err := d.store.Watch(ctx, platformstate.WatchRequest{Aggregate: "gateways"}, opts)
	if err != nil {
		cancel()
		return nil, err
	}
	rtSub, err := d.store.Watch(ctx, platformstate.WatchRequest{Aggregate: "fleetRegistry"}, opts)
	if err != nil {
		cancel()
		rootSub.Close()
		return nil, err
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		known := map[string]gatewayRootWakeKey{}
		for {
			select {
			case <-ctx.Done():
				return
			case err, ok := <-rootSub.Errors:
				if !ok {
					return
				}
				if d.logger != nil && ctx.Err() == nil {
					d.logger.Warn("gateway wake watch error", servicelogger.Fields{"aggregate": "gateways", "error": err.Error()})
				}
			case ev, ok := <-rootSub.Events:
				if !ok {
					return
				}
				switch ev.Kind {
				case platformstate.WatchEventSnapshot:
					next := make(map[string]gatewayRootWakeKey, len(ev.Records))
					for _, rec := range ev.Records {
						if id, ok := rec["gateway_id"].(string); ok && id != "" {
							next[id] = extractGatewayRootWakeKey(rec)
						}
					}
					known = next
				case platformstate.WatchEventChanges:
					for _, c := range ev.Changes {
						if c.Key == "" {
							continue
						}
						if c.Type == platformstate.WatchChangeRemoved {
							delete(known, c.Key)
							continue
						}
						next := extractGatewayRootWakeKey(c.Record)
						prev, existed := known[c.Key]
						known[c.Key] = next
						if c.Type == platformstate.WatchChangeAdded || !existed || prev != next {
							d.notifyGatewayTransition(ctx, c.Key)
						}
					}
				}
			}
		}
	}()

	go func() {
		defer wg.Done()
		known := map[string]gatewayRuntimeWakeKey{}
		for {
			select {
			case <-ctx.Done():
				return
			case err, ok := <-rtSub.Errors:
				if !ok {
					return
				}
				if d.logger != nil && ctx.Err() == nil {
					d.logger.Warn("gateway wake watch error", servicelogger.Fields{"aggregate": "fleetRegistry", "error": err.Error()})
				}
			case ev, ok := <-rtSub.Events:
				if !ok {
					return
				}
				switch ev.Kind {
				case platformstate.WatchEventSnapshot:
					next := make(map[string]gatewayRuntimeWakeKey, len(ev.Records))
					for _, rec := range ev.Records {
						if id, ok := rec["gateway_id"].(string); ok && id != "" {
							next[id] = extractGatewayRuntimeWakeKey(rec)
						}
					}
					known = next
				case platformstate.WatchEventChanges:
					for _, c := range ev.Changes {
						if c.Key == "" {
							continue
						}
						if c.Type == platformstate.WatchChangeRemoved {
							delete(known, c.Key)
							continue
						}
						next := extractGatewayRuntimeWakeKey(c.Record)
						prev, existed := known[c.Key]
						known[c.Key] = next
						if c.Type == platformstate.WatchChangeAdded || !existed || prev != next {
							d.notifyGatewayTransition(ctx, c.Key)
						}
					}
				}
			}
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			rootSub.Close()
			rtSub.Close()
			wg.Wait()
		})
	}, nil
}
