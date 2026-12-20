package fleetbroker

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func handleBuilderIdentity(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	if !gatewayPod(b) {
		server.WriteError(w, 403, "forbidden")
		return
	}
	var identity map[string]any
	err := deps.Store.ReadTransaction(r.Context(), "fleet-broker.builder-identity", func(tx FleetBrokerStore) error {
		var err error
		identity, err = builderIdentity(r.Context(), tx, b, body)
		return err
	})
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	if identity == nil {
		server.WriteError(w, 403, "forbidden")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	server.WriteJSON(w, 200, map[string]any{"identity": identity})
}

func builderIdentity(ctx context.Context, tx FleetBrokerStore, b middleware.BoundTenant, body map[string]any) (map[string]any, error) {
	gw := b.GatewayID
	root, err := tx.GetGatewayRoot(ctx, gw)
	if err != nil || root == nil || root.GatewayID != gw {
		return nil, err
	}
	rt, err := tx.GetFleetRegistry(ctx, gw)
	if err != nil {
		return nil, err
	}
	computer := numericID.MatchString(b.PodUID) && b.PodName == "octogee-gateway-"+gw+"-vm-"+b.PodUID
	native := body["nativeBoot"] == true
	if native && !computer && (b.PodUID == "" || rt == nil || str(rt.Runtime) != "cluster") {
		return nil, nil
	}
	reason := ""
	switch {
	case root.GatewayClass != "isolated":
		reason = "not-builder"
	case root.DesiredStatus == "retired":
		reason = "retired"
	case root.RetireAfter != nil || root.RetirementClaim != nil:
		reason = "retiring"
	}
	if reason != "" {
		return map[string]any{"gatewayId": gw, "state": "unavailable", "reason": reason}, nil
	}
	uid, slug := str(root.OwnerUID), str(root.BuilderSlug)
	if uid == "" || slug == "" || b.OwnerUID != "" && b.OwnerUID != uid {
		return nil, nil
	}
	id := map[string]any{"gatewayId": gw, "state": "claimed", "ownerUid": uid, "builderSlug": slug, "leaseId": nil, "generation": nil}
	if a := root.Allocation; a != nil {
		id["leaseId"], id["generation"] = a.LeaseID, a.Generation
	}
	if candidatePreparing(rt) {
		candidate := asObject(rt.VMHome["durableRebuildCandidate"])
		if body["durableRebuildHeld"] != true || !computer || candidate["home"] == nil || candidate["instanceId"] != b.PodUID || str(rt.Runtime) != "gce-vm" || rt.VM["instanceId"] != b.PodUID || candidate["uid"] != uid || candidate["sourceGatewayId"] == gw || root.DesiredStatus != "running" || root.RuntimeRestartFence != nil || !sameInt(asObject(candidate["targetRelease"])["release"], int64(root.DesiredRelease)) {
			return nil, nil
		}
		id["bootMode"] = "durable-rebuild-held"
	} else if native {
		mode, migration, err := isolatedBoot(ctx, tx, root, uid, slug)
		if err != nil || mode == "" {
			return nil, err
		}
		id["bootMode"] = mode
		if mode == "prelaunch" && computer {
			previous, _ := body["completedTargetMigrationId"].(string)
			rolledBack, _ := body["rolledBackTargetMigrationId"].(string)
			if previous != "" && rolledBack == "" {
				verified, err := retiredBuilderTarget(ctx, tx, b, root, rt, previous, false)
				if err != nil {
					return nil, err
				}
				if verified {
					id["retiredTargetMigrationId"] = previous
				}
			} else if rolledBack != "" && previous == "" {
				verified, err := retiredBuilderTarget(ctx, tx, b, root, rt, rolledBack, true)
				if err != nil {
					return nil, err
				}
				if verified {
					id["retiredTargetMigrationId"] = rolledBack
				}
			}
		}
		if migration != "" {
			id["activationMigrationId"] = migration
		}
	}
	return id, nil
}

func isolatedBoot(ctx context.Context, tx FleetBrokerStore, root *platformstate.GatewayRoot, uid, slug string) (string, string, error) {
	a, gw := root.Allocation, root.GatewayID
	if a == nil || a.Kind != "disposable-builder" {
		return "normal", "", nil
	}
	u, err := tx.GetUser(ctx, uid)
	if err != nil || u == nil {
		return "", "", err
	}
	source := ""
	if u.Gateway != nil {
		source = u.Gateway.GatewayID
	}
	assigned, err := tx.ListAssignments(ctx, gw)
	if err != nil {
		return "", "", err
	}
	if source == gw && slices.ContainsFunc(assigned, func(as platformstate.GatewayAssignment) bool { return as.UID == uid && as.State == "serving" }) {
		return "normal", "", nil
	}
	l := u.ActivationLease
	op := fmt.Sprintf("builder-activate-%s-g%d", gw, a.Generation)
	operator := strings.HasPrefix(a.LeaseID, "operator-")
	match := l["leaseId"] == a.LeaseID && sameInt(l["generation"], int64(a.Generation)) && l["targetGatewayId"] == gw && a.ClaimedByUID == uid
	prelaunch := l["status"] == "provisioning" && l["activatingAt"] == nil && l["activationOperationId"] == nil
	activating := (l["status"] == "activating" || l["status"] == "provisioning") && l["activationOperationId"] == op
	if source != "" && source != gw && root.DesiredStatus == "running" && a.ClaimedByUID == uid && str(u.Slug) == slug && len(assigned) == 0 && (u.AccountLifecycle == nil || u.AccountLifecycle.Status == "active") {
		epoch, ok := integer(l["sourceAssignmentEpoch"])
		reserved := match && ok && l["sourceGatewayId"] == source && (l["builderSlug"] == slug || l["builderSlug"] == nil) && l["activeAt"] == nil && (prelaunch || activating)
		if !operator && !reserved {
			ops, err := tx.ListOperationsForUID(ctx, uid, "prewarm-gateway", []string{"pending", "running"})
			if err != nil {
				return "", "", err
			}
			for _, o := range ops {
				release := o.Output["release"]
				if o.Output["prewarmState"] == "repairing" {
					release = o.Output["previousRelease"]
				}
				if str(o.GatewayID) == gw && o.Input["uid"] == uid && sameInt(o.Input["generation"], int64(a.Generation)) && o.Output["sourceGatewayId"] == source && sameInt(release, int64(root.DesiredRelease)) {
					epoch, reserved = integer(o.Output["sourceAssignmentEpoch"])
					break
				}
			}
		}
		if operator || reserved {
			src, err := tx.GetGatewayRoot(ctx, source)
			if err != nil {
				return "", "", err
			}
			as, err := tx.GetAssignment(ctx, source, uid)
			if err != nil {
				return "", "", err
			}
			if src != nil && src.GatewayClass == "shared" && as != nil && as.GatewayID == source && as.UID == uid && as.Slug == slug && as.State == "serving" && (operator || int64(as.Epoch) == epoch) {
				return "prelaunch", "", nil
			}
		}
	}
	if operator && len(assigned) > 0 {
		return "normal", "", nil
	}
	if !match || l["builderSlug"] != slug {
		return "", "", nil
	}
	if activating {
		return "activating", "mig-" + op, nil
	}
	switch l["status"] {
	case "active", "returning", "failed":
		return "normal", "", nil
	}
	return "", "", nil
}

func handleUIDForSlug(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, b, ok := readFleetCall(w, r)
	if !ok {
		return
	}
	slug, _ := body["slug"].(string)
	if !isValidSlug(slug) {
		server.WriteError(w, 400, "invalid_slug")
		return
	}
	user, err := deps.Store.FindUserBySlug(r.Context(), slug)
	if err != nil {
		snapshotFailure(w, err)
		return
	}
	if user == nil || user.Gateway == nil || user.Gateway.GatewayID != b.GatewayID {
		root, err := deps.Store.GetGatewayRoot(r.Context(), b.GatewayID)
		if err != nil {
			snapshotFailure(w, err)
			return
		}
		if root == nil || root.OwnerUID == nil || !configuredOwner(root, b, *root.OwnerUID, slug) {
			server.WriteError(w, 404, "not_found")
			return
		}
		user, err = deps.Store.GetUser(r.Context(), *root.OwnerUID)
		if err != nil {
			snapshotFailure(w, err)
			return
		}
		if user == nil || str(user.Slug) != slug {
			server.WriteError(w, 404, "not_found")
			return
		}
	}
	server.WriteJSON(w, 200, map[string]any{"uid": user.UID})
}
