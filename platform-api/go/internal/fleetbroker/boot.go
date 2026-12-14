package fleetbroker

import (
	"errors"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/sourcerecovery"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"net/http"
	"strings"
)

func handleOpenClawBoot(w http.ResponseWriter, r *http.Request, d FleetDeps, action string) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	releaseKey := strings.TrimSpace(stringField(body, "releaseKey"))
	build, _ := body["openclawBuild"].(string)
	_, hasBuild := body["openclawBuild"]
	if b.PodUID == "" || !gatewayPod(b) || body["revisionId"] != b.GatewayID || releaseKey == "" || len(releaseKey) > 512 || hasBuild && !commitSHA.MatchString(build) {
		server.WriteError(w, 403, "forbidden")
		return
	}
	if strings.HasPrefix(action, "doctor-") {
		id := stringField(body, "requestId")
		agents, _ := body["verifiedAgentIds"].([]any)
		if id == "" || strings.Contains(id, "/") || action == "doctor-complete" && (len(agents) == 0 || !validIDs(agents)) {
			server.WriteError(w, 403, "forbidden")
			return
		}
	}
	ctx := r.Context()
	result := map[string]any{"action": "start"}
	var denied string
	err := d.Store.Transaction(ctx, "openclaw-boot."+action, func(tx FleetBrokerStore) error {
		rt, err := tx.GetFleetRegistry(ctx, b.GatewayID)
		if err != nil {
			return err
		}
		if rt == nil {
			denied = "gateway_runtime_missing"
			return nil
		}
		if str(rt.Runtime) == "gce-vm" && (rt.VM["instanceId"] != b.PodUID || !numericID.MatchString(b.PodUID) || b.PodName != "octogee-gateway-"+b.GatewayID+"-vm-"+b.PodUID) {
			denied = "gateway_runtime_changed"
			return nil
		}
		root, err := tx.GetGatewayRoot(ctx, b.GatewayID)
		if err != nil {
			return err
		}
		if root == nil {
			denied = "gateway_runtime_missing"
			return nil
		}
		if fence := root.RuntimeRestartFence; fence["kind"] == "source-recovery" {
			store, ok := tx.(*PlatformStateFleetStore)
			if !ok {
				return sourcerecovery.ErrConflict
			}
			id := stringField(asObject(fence["doctor"]), "requestId")
			if id == "" || strings.Contains(id, "/") {
				return sourcerecovery.ErrConflict
			}
			op, e := tx.GetOperation(ctx, id)
			if e != nil {
				return e
			}
			if op == nil || op.Kind != "restart-gateway" || op.Input["gatewayId"] != b.GatewayID || op.Status != "running" && op.Status != "pending" || op.CompletedAt != nil || op.CancellationRequestedAt != nil || op.Input["restoreRecovery"] != nil {
				return sourcerecovery.ErrConflict
			}
			authority, e := sourcerecovery.Capture(ctx, store.Store, root, id)
			if e != nil {
				return e
			}
			now := d.Now
			if now == nil {
				now = time.Now
			}
			boot := sourcerecovery.Boot{Gateway: b.GatewayID, Pod: b.PodName, UID: b.PodUID, Release: releaseKey, Action: action, Request: stringField(body, "requestId"), Verified: body["verifiedAgentIds"], Now: now().UnixMilli()}
			reply, next, e := authority.Doctor(fence, asObject(op.Input["sourceRecovery"]), boot)
			if e != nil {
				return e
			}
			result = reply
			if next != nil {
				return store.Store.Gateways.CompareAndSetRuntimeRestartFence(ctx, b.GatewayID, fence, next)
			}
		} else if strings.HasPrefix(action, "doctor-") {
			denied = "doctor_authority_required"
			return nil
		}
		if action == "healthy" && hasBuild {
			return tx.PatchFleetRegistry(ctx, b.GatewayID, map[string]any{"openclawHealthyBuild": build}, rt.Revision)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, sourcerecovery.ErrConflict) {
			server.WriteError(w, 409, "doctor_authority_required")
			return
		}
		if errors.Is(err, ctx.Err()) {
			return
		}
		server.WriteError(w, 503, "boot_sentinel_unavailable")
		return
	}
	if denied != "" {
		server.WriteError(w, 409, denied)
		return
	}
	if action == "claim" {
		server.WriteJSON(w, 200, result)
		return
	}
	w.WriteHeader(204)
}
