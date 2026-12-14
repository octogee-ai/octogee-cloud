package fleetbroker

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const checkpointCursorHeader = "X-Octogee-Checkpoint-Cursor"

func vmCheckpointSignal(home map[string]any) (any, any) {
	requested, hasRequest := integer(home["checkpointRequestedAt"])
	completed, hasCompletion := integer(asObject(home["lastCheckpoint"])["completedAt"])
	ack, acknowledged := integer(home["checkpointAcknowledgedAt"])
	var req, done any
	if hasRequest {
		req = requested
	}
	if hasCompletion && (!hasRequest || acknowledged && completed >= requested && ack >= requested) {
		done = completed
	}
	return req, done
}

func disposableCheckpoint(raw any) bool {
	cp := asObject(raw)
	size, ok := integer(cp["size"])
	_, completed := integer(cp["completedAt"])
	_, name := ValidVmHomeCheckpointName(cp["name"])
	_, sha := ValidSha256(cp["sha256"])
	if !ok || size < 1 || size > 4<<30 || !completed || !name || !sha || stringField(cp, "instanceId") == "" || !generationRe.MatchString(stringField(cp, "generation")) {
		return false
	}
	if coverage, set := cp["coverage"]; set && coverage != "builder-home-v2" {
		return false
	}
	if protocol, set := cp["writerProtocol"]; set && !sameInt(protocol, 2) && !sameInt(protocol, 3) {
		return false
	}
	return true
}

func holdBoot(b middleware.BoundTenant, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) bool {
	candidate := asObject(rt.VMHome["durableRebuildCandidate"])
	return root != nil && root.GatewayClass == "isolated" && root.RetirementClaim == nil && root.RuntimeRestartFence == nil && root.DesiredStatus == "running" && root.OwnerUID != nil && candidate["uid"] == *root.OwnerUID && (b.OwnerUID == "" || b.OwnerUID == *root.OwnerUID) && candidate["home"] != nil && candidate["instanceId"] == b.PodUID && candidate["sourceGatewayId"] != b.GatewayID && sameInt(asObject(candidate["targetRelease"])["release"], int64(root.DesiredRelease))
}

func deferVMCheckpoint(ctx context.Context, tx FleetBrokerStore, rt *platformstate.FleetRegistryRecord) (bool, error) {
	if rt.Lifecycle == "provisioning" {
		return true, nil
	}
	gw := rt.GatewayID
	root, err := tx.GetGatewayRoot(ctx, gw)
	if err != nil || root == nil || root.DesiredStatus != "running" || root.GatewayClass != "isolated" || root.OwnerUID == nil {
		return false, err
	}
	a := root.Allocation
	if a == nil || a.Kind != "disposable-builder" || a.ClaimedByUID != *root.OwnerUID {
		return false, nil
	}
	user, err := tx.GetUser(ctx, a.ClaimedByUID)
	if err != nil || user == nil || user.Gateway == nil || str(user.Slug) == "" || str(user.Slug) != str(root.BuilderSlug) {
		return false, err
	}
	lease := user.ActivationLease
	source := stringField(lease, "sourceGatewayId")
	if source == "" || source == gw || source != user.Gateway.GatewayID || lease["leaseId"] != a.LeaseID || !sameInt(lease["generation"], int64(a.Generation)) || lease["targetGatewayId"] != gw || lease["activeAt"] != nil {
		return false, nil
	}
	activating := lease["activationOperationId"] == fmt.Sprintf("builder-activate-%s-g%d", gw, a.Generation)
	if !(lease["status"] == "provisioning" && (lease["activationOperationId"] == nil || activating) || lease["status"] == "activating" && activating) {
		return false, nil
	}
	if slug, set := lease["builderSlug"]; set {
		return slug == *user.Slug, nil
	}
	row, err := tx.GetAssignment(ctx, source, user.UID)
	return row != nil && row.GatewayID == source && row.UID == user.UID && row.Slug == *user.Slug && row.State == "serving" && sameInt(lease["sourceAssignmentEpoch"], int64(row.Epoch)), err
}

func waitVMCheckpoint(w http.ResponseWriter, r *http.Request, d FleetDeps, b middleware.BoundTenant, cursor string) {
	if !sha256HexRe.MatchString(cursor) {
		server.WriteError(w, 400, "invalid_checkpoint_cursor")
		return
	}
	changes, cancel, err := d.vmWatches.subscribe(b.GatewayID)
	if err != nil {
		server.WriteError(w, 503, "checkpoint_watch_unavailable")
		return
	}
	defer cancel()
	timeout := time.NewTimer(24 * time.Second)
	defer timeout.Stop()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(checkpointCursorHeader, cursor)
	for {
		select {
		case <-r.Context().Done():
			return
		case <-timeout.C:
			w.WriteHeader(204)
			return
		case _, ok := <-changes:
			if !ok {
				server.WriteError(w, 503, "checkpoint_watch_unavailable")
				return
			}
			rt, err := d.Store.GetFleetRegistry(r.Context(), b.GatewayID)
			if err != nil {
				server.WriteError(w, 503, "store_unavailable")
				return
			}
			current := VmCheckpointCursor(rt, b.PodUID)
			if current == "" {
				server.WriteError(w, 403, "forbidden")
				return
			}
			if current != cursor {
				w.WriteHeader(200)
				return
			}
		}
	}
}

func handleVmRuntime(w http.ResponseWriter, r *http.Request, d FleetDeps) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	if !numericID.MatchString(b.PodUID) || b.PodName != "octogee-gateway-"+b.GatewayID+"-vm-"+b.PodUID {
		server.WriteError(w, 403, "forbidden")
		return
	}
	if _, set := r.Header[checkpointCursorHeader]; set {
		waitVMCheckpoint(w, r, d, b, r.Header.Get(checkpointCursorHeader))
		return
	}
	ctx := r.Context()
	now := time.Now().UnixMilli()
	if d.Now != nil {
		now = d.Now().UnixMilli()
	}
	var cursor, reason string
	var code int
	var result map[string]any
	err := d.Store.Transaction(ctx, "computer-runtime.observe", func(tx FleetBrokerStore) error {
		stored, err := tx.GetVMRuntime(ctx, b.GatewayID)
		if err != nil {
			return err
		}
		if stored == nil {
			code, reason = 404, "vm_runtime_not_rendered"
			return nil
		}
		rt, err := tx.GetFleetRegistry(ctx, b.GatewayID)
		if err != nil {
			return err
		}
		cursor = VmCheckpointCursor(rt, b.PodUID)
		if cursor == "" || rt.GatewayID != b.GatewayID || stored["gatewayId"] != b.GatewayID {
			code, reason = 403, "forbidden"
			return nil
		}
		patch, invalid := vmReports(body, rt, b.PodUID, stored, now)
		if invalid != "" {
			code, reason = 400, invalid
			return nil
		}
		bundle := maps.Clone(stored)
		delete(bundle, "revision")
		requested, completed := vmCheckpointSignal(rt.VMHome)
		signal := map[string]any{"requestedAt": requested, "completedAt": completed}
		if candidatePreparing(rt) {
			root, err := tx.GetGatewayRoot(ctx, b.GatewayID)
			if err != nil {
				return err
			}
			if !holdBoot(b, root, rt) {
				code, reason = 403, "forbidden"
				return nil
			}
			if rt.VMHome["restoreCheckpoint"] != nil || bundle["homeRestoreCheckpoint"] != nil {
				code, reason = 409, "unexpected_rebuild_home_restore_checkpoint"
				return nil
			}
			signal = map[string]any{"requestedAt": nil, "completedAt": nil, "deferScheduled": true}
		} else {
			if restore, set := rt.VMHome["restoreCheckpoint"]; set {
				if !disposableCheckpoint(restore) {
					code, reason = 409, "home_restore_checkpoint_invalid"
					return nil
				}
				bundle["homeRestoreCheckpoint"] = restore
			}
			if body["checkScheduledHomeCheckpoint"] == true && (requested == nil || completed != nil) {
				deferScheduled, err := deferVMCheckpoint(ctx, tx, rt)
				if err != nil {
					return err
				}
				if deferScheduled {
					signal["deferScheduled"] = true
				}
			}
		}
		result = map[string]any{"bundle": bundle, "homeCheckpoint": signal}
		if len(patch) == 0 {
			return nil
		}
		return tx.PatchFleetRegistry(ctx, b.GatewayID, patch, rt.Revision)
	})
	if err != nil {
		server.WriteError(w, 503, "vm_runtime_unavailable")
		return
	}
	if reason != "" {
		server.WriteError(w, code, reason)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(checkpointCursorHeader, cursor)
	server.WriteJSON(w, 200, result)
}
